package bridgepro

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/mdns"
	"github.com/trick77/relume-tv/internal/netutil"
)

// ModelHueBridgePro is the modelid a real Hue Bridge Pro reports — in its mDNS TXT
// record (modelid=...) and in /api/0/config. relume-tv only drives a Pro, so a discovered
// bridge whose modelid differs is rejected as "not a Hue Bridge Pro". NOTE: this string
// is matched against the real hardware — if it is wrong, EVERY Pro is rejected, so any
// mismatch must surface the actual observed modelid loudly (see the selection callers).
const ModelHueBridgePro = "BSB003"

const (
	hueServiceName  = "_hue._tcp"
	mdnsDomain      = "local"
	discoverTimeout = 3 * time.Second
)

// DiscoveredBridge is a Hue bridge found on the local network via mDNS, with the
// bridgeid and modelid it advertises in its TXT record.
type DiscoveredBridge struct {
	ID                string
	InternalIPAddress string
	Port              int
	ModelID           string
}

// Discover browses the local network via mDNS (_hue._tcp.local.) for Hue bridges and
// returns each one's IPv4 plus the bridgeid and modelid from its TXT record. This is
// purely local — no Philips cloud, so no rate limits and no internet dependency. A
// powered-off bridge simply does not answer (empty result).
//
// excludeBridgeID drops relume-tv's OWN announcement: relume-tv advertises itself as a Hue
// bridge (_hue._tcp, modelid BSB002) to the TV, so without this filter a setup with no
// real bridge present would "discover" relume-tv and mislabel it as a non-Pro bridge.
//
// iface is the interface owning the advertise IP: the query is multicast out of it
// instead of the system default, which on a multi-NIC host may face the wrong LAN.
// nil keeps the system default.
func Discover(excludeBridgeID string, iface *net.Interface, log *slog.Logger) ([]DiscoveredBridge, error) {
	// Drained only after Query returns, and the library drops an entry it cannot
	// buffer: room for every _hue._tcp answerer a LAN plus a reflector can produce.
	entries := make(chan *mdns.ServiceEntry, 64)
	params := mdns.DefaultParams(hueServiceName)
	params.Domain = mdnsDomain
	params.Timeout = discoverTimeout
	params.Entries = entries
	params.DisableIPv6 = true
	params.Interface = iface
	// iface only steers the outgoing query (IP_MULTICAST_IF); the library joins
	// the multicast group on the system-default interface, so a multicast reply
	// on the advertise interface could be missed. The QU bit asks the bridge to
	// answer unicast, which lands on the client's unicast socket regardless.
	params.WantUnicastResponse = true
	params.Logger = netutil.MDNSLogger(log.With("area", "mdns"))

	if err := mdns.Query(params); err != nil {
		return nil, fmt.Errorf("mdns query: %w", err)
	}
	// Query() has returned, so nothing sends on entries anymore — safe to close
	// and drain whatever is buffered.
	close(entries)
	return bridgesFrom(entries, excludeBridgeID), nil
}

// hueInstanceSuffix ends the instance name of every _hue._tcp answer.
const hueInstanceSuffix = "." + hueServiceName + "." + mdnsDomain + "."

// bridgesFrom turns the drained mDNS entries into bridges, one per bridgeid. The
// library hands over every complete record set it sees on the socket during the
// query window, whatever the service (an AirPlay device, a printer), so anything
// that is not a _hue._tcp instance is dropped: counted as a bridge it would cost a
// model lookup with its timeout and turn "no bridge found" into "bridge unreachable".
func bridgesFrom(entries <-chan *mdns.ServiceEntry, excludeBridgeID string) []DiscoveredBridge {
	seen := map[string]bool{}
	var out []DiscoveredBridge
	for e := range entries {
		if e.AddrV4 == nil {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(e.Name), hueInstanceSuffix) {
			continue
		}
		ip := e.AddrV4.String()
		bridgeID, modelID := parseHueTXT(e.InfoFields)
		if excludeBridgeID != "" && strings.EqualFold(bridgeID, excludeBridgeID) {
			continue // relume-tv's own announcement
		}
		key := bridgeID
		if key == "" {
			key = ip
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, DiscoveredBridge{ID: bridgeID, InternalIPAddress: ip, Port: e.Port, ModelID: modelID})
	}
	return out
}

// parseHueTXT extracts the bridgeid and modelid from a Hue bridge's mDNS TXT record
// (entries like "bridgeid=001788FFFE..." and "modelid=BSB003"). Missing keys yield "".
func parseHueTXT(txt []string) (bridgeID, modelID string) {
	for _, kv := range txt {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "bridgeid":
			bridgeID = strings.TrimSpace(v)
		case "modelid":
			modelID = strings.TrimSpace(v)
		}
	}
	return bridgeID, modelID
}

// FetchModelID reads the unauthenticated short config (GET https://<host>/api/0/config)
// and returns the bridge's modelid. Used as a fallback to confirm the model when a
// discovered bridge did not advertise modelid in its mDNS TXT record. No app key is
// needed (this endpoint is open) and no certificate is pinned yet at discovery time, so
// TLS verification is skipped — the same posture as FetchLeafFingerprint.
func FetchModelID(host string) (string, error) {
	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // pre-pairing discovery, no cert pinned yet
		},
	}
	resp, err := client.Get("https://" + host + "/api/0/config")
	if err != nil {
		return "", fmt.Errorf("fetch modelid from %s: %w", host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch modelid from %s: status %d", host, resp.StatusCode)
	}
	var cfg struct {
		ModelID string `json:"modelid"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		return "", fmt.Errorf("parse modelid from %s: %w", host, err)
	}
	return cfg.ModelID, nil
}
