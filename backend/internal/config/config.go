// Package config holds the persistent state of relume-tv: the stable
// fake bridge identity (towards the TV), the pairing tokens issued by the TV
// and the pairing data for the real Hue Bridge Pro.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/trick77/ship/kit/fsx"

	"github.com/trick77/relume-tv/internal/netutil"
)

// Identity is the stable identity with which relume-tv presents itself to the TV
// as a Gen 2 bridge (BSB002). It is generated once and persisted,
// because the TV caches bridge identities.
type Identity struct {
	// Serial is the 12-digit hex MAC without separators, lowercase (e.g. "2c4d54ea2832").
	// Corresponds to serialNumber in description.xml and the UUID suffix.
	Serial string `json:"serial"`
}

// MAC returns the serial in colon format (e.g. "2c:4d:54:ea:28:32").
func (i Identity) MAC() string {
	s := i.Serial
	var parts []string
	for j := 0; j+2 <= len(s); j += 2 {
		parts = append(parts, s[j:j+2])
	}
	return strings.Join(parts, ":")
}

// BridgeID is the 16-digit bridgeid (mac[:6] + FFFE + mac[6:], uppercase),
// as the TV expects it in /config and in the hue-bridgeid SSDP header.
func (i Identity) BridgeID() string {
	s := i.Serial
	return strings.ToUpper(s[:6] + "fffe" + s[6:])
}

// UUID is the UPnP UUID; must be identical in the SSDP USN and the description.xml UDN.
func (i Identity) UUID() string {
	return "2f402f80-da50-11e1-9b23-" + i.Serial
}

// APIUser is a client paired by the TV.
type APIUser struct {
	Username   string `json:"username"`
	DeviceType string `json:"deviceType"`
	// ClientKey is the DTLS PSK for the entertainment path (only with generateclientkey).
	ClientKey string `json:"clientKey,omitempty"`
}

// BridgePro holds the pairing data for the real Hue Bridge Pro.
type BridgePro struct {
	Host string `json:"host"`
	// AppKey is the application key (CLIP v2 hue-application-key).
	AppKey string `json:"appKey"`
	// ClientKey is the DTLS PSK for the entertainment client to the Pro.
	ClientKey string `json:"clientKey"`
	// CertSHA256 is the pinned SHA-256 fingerprint of the Pro leaf certificate (hex).
	CertSHA256 string `json:"certSha256,omitempty"`
	// SkipTLSVerify disables TLS verification (fallback instead of pinning).
	SkipTLSVerify bool `json:"skipTlsVerify"`
	// Name is the Hue Bridge Pro's user-set name, captured at pairing (best-effort).
	// Used purely as a human-friendly reference in logs.
	Name string `json:"name,omitempty"`
	// BridgeID is the Hue Bridge Pro's bridge id, captured at pairing (best-effort).
	// A stable reference in logs, independent of the IP.
	BridgeID string `json:"bridgeId,omitempty"`
	// DiscoveryID is the Pro's discovery id, captured at pairing, so a later
	// re-discovery can pick THIS bridge rather than bridges[0] on a multi-bridge LAN.
	DiscoveryID string `json:"discoveryId,omitempty"`
}

// LogValue renders the Hue Bridge Pro as inlined log attributes: its name and bridge
// id when known, always its host. Attach under an EMPTY key so the fields appear
// at top level without a redundant "pro." prefix (the upstream bridge is always a
// Pro), e.g. log.Warn("...", "", cfg.Pro). Renders pro=<none> when unpaired.
func (p *BridgePro) LogValue() slog.Value {
	if p == nil {
		return slog.GroupValue(slog.String("pro", "<none>"))
	}
	attrs := make([]slog.Attr, 0, 3)
	if p.Name != "" {
		attrs = append(attrs, slog.String("pro_name", p.Name))
	}
	if p.BridgeID != "" {
		attrs = append(attrs, slog.String("pro_id", p.BridgeID))
	}
	attrs = append(attrs, slog.String("host", p.Host))
	return slog.GroupValue(attrs...)
}

// MaskToken shortens a Hue username or application key for the log: either one alone
// controls the lights, and the web UI shows the log without a login. The first
// characters stay, enough to tell two clients apart.
func MaskToken(token string) string {
	if len(token) < 16 {
		return "…"
	}
	return token[:4] + "…"
}

// CurrentSchemaVersion is the schema version this binary writes. Bump it whenever a
// breaking change to the on-disk layout needs an explicit migration. A loaded config
// with a higher version than this is refused (the binary is too old to understand it).
const CurrentSchemaVersion = 1

// Config is the entire persistent state.
type Config struct {
	// SchemaVersion is the on-disk layout version. See CurrentSchemaVersion.
	SchemaVersion int                 `json:"schemaVersion"`
	Identity      Identity            `json:"identity"`
	APIUsers      map[string]*APIUser `json:"apiUsers"`
	Pro           *BridgePro          `json:"bridgePro,omitempty"`
	// EntConfigID is the id of relume-tv's own entertainment_configuration on the Pro,
	// persisted so the entertainment streamer can reuse it across restarts instead of
	// re-finding (or recreating) it on each stream. Top-level rather than inside Pro
	// so SetPro's copy-on-write reconnect never clobbers it. Access via
	// LoadEntConfigID / SaveEntConfigID (mutex-guarded).
	EntConfigID string `json:"entConfigId,omitempty"`
	// EntGroupLights is the light subset the TV put in its entertainment group, sorted.
	// The TV sends it only when the group changes, not on every stream, so without the
	// file a restart would drive every colour light again. Empty = never declared.
	// Stored as the v1 ids the TV sent, not as UUIDs: they are positional over the Pro's
	// colour lights, but so are the channel ids the TV keeps streaming, and the two must
	// match. Access via LoadEntGroupLights / SaveEntGroupLights (mutex-guarded).
	EntGroupLights []uint16 `json:"entGroupLights,omitempty"`

	mu   sync.Mutex `json:"-"`
	path string     `json:"-"`
	// persist gates whether save() actually writes to disk. It is false during a
	// fresh setup (no config file existed at Load): the whole config — including the
	// generated identity, the Pro pairing and the TV credentials — stays in memory
	// until Commit() flips it true and writes the file once. The file's existence
	// therefore marks "setup complete": a restart mid-setup finds no file and starts
	// a fresh wizard. An existing file at Load sets persist=true, so runtime updates
	// (Pro reconnect, etc.) keep writing as before.
	persist bool
	// firstRun records that no config file existed at Load — i.e. this process began
	// a fresh setup. Drives the UI's "first run" label and the avahi-service hint.
	firstRun bool
}

// Load reads the config from path. If the file exists, the config is loaded and
// persistence is enabled (runtime updates write through). If it does NOT exist, a
// new config is built IN MEMORY and NOT written: persistence stays off until
// Commit() is called at the end of a successful setup. This makes the file's
// existence mean "setup complete" — a restart mid-setup finds no file and reruns
// the wizard. The identity is derived from the host's primary MAC, so it is the
// same on every such restart (and on every restart of a container without a
// volume) as long as the same interface is up at start: the bridge the TV already
// knows keeps its bridgeid/UUID; only the TV credentials are lost, so the TV
// re-pairs against a bridge that did not change identity under it. A random
// serial is used only when no MAC can be found.
func Load(path string) (*Config, error) {
	c := &Config{path: path, APIUsers: map[string]*APIUser{}}

	// Clean up orphaned temp files from a previous crashed save so they never linger
	// as garbage next to the real config. Best-effort.
	removeTempFiles(path)

	// G304: path is the config location, chosen by the operator via flag or
	// the default under the user's home. No request data reaches it.
	data, err := os.ReadFile(path) //nolint:gosec // G304
	switch {
	case os.IsNotExist(err):
		serial, gerr := deriveSerial()
		if gerr != nil {
			return nil, gerr
		}
		c.SchemaVersion = CurrentSchemaVersion
		c.Identity = Identity{Serial: serial}
		// Deferred persistence: do NOT write the file here. It is created once by
		// Commit() when the setup completes (TV data flowing). persist stays false so
		// SetPro/AddAPIUser/SaveEntConfigID only update memory until then.
		c.firstRun = true
		return c, nil
	case err != nil:
		return nil, fmt.Errorf("read config: %w", err)
	}

	if err := json.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if c.SchemaVersion > CurrentSchemaVersion {
		return nil, fmt.Errorf("config schema version %d is newer than this build supports (%d); upgrade relume-tv", c.SchemaVersion, CurrentSchemaVersion)
	}
	// BridgeID slices the serial and every discovery path embeds it, so a short or
	// non-hex one must fail here with a message, not panic later.
	if b, herr := hex.DecodeString(c.Identity.Serial); herr != nil || len(b) != 6 {
		return nil, fmt.Errorf("config %s: identity.serial %q is not 12 hex digits", path, c.Identity.Serial)
	}
	if c.APIUsers == nil {
		c.APIUsers = map[string]*APIUser{}
	}
	// A null entry would be dereferenced by every lookup.
	for name, u := range c.APIUsers {
		if u == nil {
			delete(c.APIUsers, name)
		}
	}
	// The v1 ids count over the lights of the Pro they were declared against. Without
	// one the next pairing may be a different Pro, where they name other lights. Without
	// a TV the next one paired may drive other lights, whose writes would be dropped.
	if c.Pro == nil || len(c.APIUsers) == 0 {
		c.EntGroupLights = nil
	}
	c.path = path
	// The file already existed: this is a committed install. Persist runtime updates.
	c.persist = true
	return c, nil
}

// Commit enables persistence and writes the config to disk exactly once, called when
// the setup completes (the first TV data flows). It is safe to call repeatedly: after
// the first commit persist is already true and saves behave normally. Callers must
// not hold any external lock that save() would need. A failed write leaves
// persistence off, so Committed stays false and the caller can commit again.
func (c *Config) Commit() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.persist
	c.persist = true
	if err := c.save(); err != nil {
		c.persist = was
		return err
	}
	return nil
}

// Committed reports whether the config is being persisted to disk — true for an
// install loaded from an existing file, or after Commit() during a fresh setup.
// While false the setup is still in progress (nothing written yet).
func (c *Config) Committed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.persist
}

// FirstRun reports whether no config file existed at Load (a fresh install). Used
// for the UI's "first run" label and the avahi-service completeness hint.
func (c *Config) FirstRun() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.firstRun
}

// AddAPIUser creates a new paired TV client and persists it.
func (c *Config) AddAPIUser(u *APIUser) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.APIUsers[u.Username] = u
	return c.save()
}

// PairedDeviceTypes returns the devicetypes of all paired clients (no secrets),
// sorted — for a startup config summary.
func (c *Config) PairedDeviceTypes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.APIUsers))
	for _, u := range c.APIUsers {
		out = append(out, u.DeviceType)
	}
	sort.Strings(out)
	return out
}

// APIUsersSnapshot returns the paired clients (username + devicetype, no clientkey),
// sorted by username — for the whitelist in the authenticated /config.
func (c *Config) APIUsersSnapshot() []APIUser {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]APIUser, 0, len(c.APIUsers))
	for _, u := range c.APIUsers {
		out = append(out, APIUser{Username: u.Username, DeviceType: u.DeviceType})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

// PSKForUser returns the DTLS pre-shared key (the hex-decoded clientkey) for a
// paired client identity (username), for the entertainment DTLS handshake.
func (c *Config) PSKForUser(username string) ([]byte, bool) {
	c.mu.Lock()
	u, ok := c.APIUsers[username]
	c.mu.Unlock()
	if !ok || u.ClientKey == "" {
		return nil, false
	}
	key, err := hex.DecodeString(u.ClientKey)
	if err != nil {
		return nil, false
	}
	return key, true
}

// HasAPIUser checks whether a username is known (paired).
func (c *Config) HasAPIUser(username string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.APIUsers[username]
	return ok
}

// EnsureAPIUser returns the paired user for a devicetype, creating it when there is
// none: pairing is idempotent because the TV polls POST /api repeatedly. Lookup and
// insert share one lock section, so concurrent polls cannot mint two users. A user
// paired without a clientkey gets one when wantClientKey asks for it; without it the
// entertainment handshake could never succeed. newUsername and newClientKey mint the
// credentials. created reports a new user, and the returned value is a copy.
func (c *Config) EnsureAPIUser(deviceType string, wantClientKey bool, newUsername, newClientKey func() string) (user APIUser, created bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Lowest username wins, so a file that already holds duplicates answers every
	// poll with the same credentials.
	var existing *APIUser
	for _, u := range c.APIUsers {
		if u.DeviceType == deviceType && (existing == nil || u.Username < existing.Username) {
			existing = u
		}
	}
	if existing != nil {
		if wantClientKey && existing.ClientKey == "" {
			// A stored user is never changed in place: readers hold the pointer
			// outside the lock. The entry is replaced by a copy with the key.
			keyed := *existing
			keyed.ClientKey = newClientKey()
			c.APIUsers[keyed.Username] = &keyed
			if err := c.save(); err != nil {
				c.APIUsers[existing.Username] = existing
				return APIUser{}, false, err
			}
			return keyed, false, nil
		}
		return *existing, false, nil
	}
	u := &APIUser{Username: newUsername(), DeviceType: deviceType}
	if wantClientKey {
		u.ClientKey = newClientKey()
	}
	c.APIUsers[u.Username] = u
	if err := c.save(); err != nil {
		delete(c.APIUsers, u.Username)
		return APIUser{}, false, err
	}
	return *u, true, nil
}

// GetPro returns the current Hue Bridge Pro pairing data (nil if unpaired). Safe to
// call concurrently with SetPro, which autoPairPro/watchPro invoke from their own
// goroutines. SetPro replaces the pointer with a fresh *BridgePro rather than
// mutating fields in place, so the returned value stays immutable for the caller.
func (c *Config) GetPro() *BridgePro {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Pro
}

// SetPro stores the Hue Bridge Pro pairing data and persists it.
func (c *Config) SetPro(p *BridgePro) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Pro = p
	return c.save()
}

// LoadEntConfigID returns the persisted relume-tv entertainment_configuration id (empty
// if none). The streamer uses it as the first candidate to reuse across restarts.
func (c *Config) LoadEntConfigID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.EntConfigID
}

// SaveEntConfigID persists the relume-tv entertainment_configuration id (an empty id
// clears it, e.g. when the streamer deleted a stale config). A no-op write when the
// id is unchanged, so the streamer can call it freely without churning the file.
func (c *Config) SaveEntConfigID(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.EntConfigID == id {
		return nil
	}
	c.EntConfigID = id
	return c.save()
}

// LoadEntGroupLights returns the persisted entertainment-group light subset (v1 ids),
// nil when the TV has not declared one.
func (c *Config) LoadEntGroupLights() []uint16 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.EntGroupLights)
}

// SaveEntGroupLights persists the entertainment-group light subset. The order the TV
// lists the lights in carries no meaning, so the same set again is a no-op write.
func (c *Config) SaveEntGroupLights(v1ids []uint16) error {
	ids := slices.Clone(v1ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.Equal(c.EntGroupLights, ids) {
		return nil
	}
	c.EntGroupLights = ids
	return c.save()
}

// save writes the config atomically and durably to c.path. The caller may hold the
// lock. The temp file is fsync'd before the rename and the directory is fsync'd after,
// so a crash/power loss leaves either the old or the new file intact, never a partial
// one. A failed rename removes the temp file so no garbage lingers.
func (c *Config) save() error {
	if c.path == "" {
		return nil
	}
	// Deferred persistence: during a fresh setup nothing is written to disk until
	// Commit() flips persist true. So SetPro/AddAPIUser/SaveEntConfigID called mid-setup
	// only mutate the in-memory config; the file appears in one atomic write at Commit().
	if !c.persist {
		return nil
	}
	// A fresh config is stamped with CurrentSchemaVersion by Load; an existing file is
	// written back with whatever version it carried (the >CurrentSchemaVersion case is
	// already refused in Load). No defensive re-stamp needed here.
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("serialize config: %w", err)
	}
	// 0750, matching the 0600 on the file itself: the config carries the Hue
	// app key and the DTLS pre-shared key, so the directory has no reason to
	// be world-readable either.
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return fsx.WriteFileAtomic(c.path, data, 0o600)
}

// removeTempFiles deletes the temp files a crashed save can leave beside path:
// fsx.WriteFileAtomic's ".<name>.tmp-*" and the "<name>.tmp" of earlier releases.
func removeTempFiles(path string) {
	_ = os.Remove(path + ".tmp")
	dir, base := filepath.Split(path)
	entries, _ := os.ReadDir(filepath.Clean(dir))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "."+base+".tmp-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// hostMAC is the primary-MAC lookup used by deriveSerial; a package variable so
// tests can pin or remove it.
var hostMAC = netutil.PrimaryMAC

// deriveSerial returns the 12-digit hex serial for a fresh (file-less) install: the
// host's primary MAC, so the identity is stable across restarts without any
// persisted state — like a real bridge, whose bridgeid is its MAC. Falls back to
// a random serial when no usable interface exists.
func deriveSerial() (string, error) {
	if mac, ok := hostMAC(); ok && len(mac) == 6 {
		return hex.EncodeToString(mac), nil
	}
	return generateSerial()
}

// generateSerial generates a random 12-digit hex serial (6 bytes).
func generateSerial() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate serial: %w", err)
	}
	return hex.EncodeToString(b), nil
}
