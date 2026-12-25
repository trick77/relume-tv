package bridgepro

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/mdns"
)

// proHost strips the scheme from a TLS test server URL, yielding the host:port that
// FetchModelID expects (it prepends https:// itself).
func proHost(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	return strings.TrimPrefix(srv.URL, "https://")
}

func TestFetchModelID_ParsesBSB003(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/0/config" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"name":"Hue","modelid":"BSB003","swversion":"x"}`))
	}))
	defer srv.Close()

	got, err := FetchModelID(proHost(t, srv))
	if err != nil {
		t.Fatalf("FetchModelID: %v", err)
	}
	if got != ModelHueBridgePro {
		t.Fatalf("modelid = %q, want %q", got, ModelHueBridgePro)
	}
}

// The mDNS library delivers every complete record set it sees during the query,
// whatever the service: only _hue._tcp instances are bridges.
func TestBridgesFrom_keepsOnlyHueInstances(t *testing.T) {
	entries := make(chan *mdns.ServiceEntry, 8)
	entries <- &mdns.ServiceEntry{
		Name:   `Philips\ Hue\ -\ AABBCC._hue._tcp.local.`,
		AddrV4: net.IPv4(192, 0, 2, 10), Port: 443,
		InfoFields: []string{"bridgeid=001788FFFEAABBCC", "modelid=BSB003"},
	}
	entries <- &mdns.ServiceEntry{Name: "Living Room._airplay._tcp.local.", AddrV4: net.IPv4(192, 0, 2, 20), Port: 7000}
	entries <- &mdns.ServiceEntry{Name: "Printer._ipp._tcp.local.", AddrV4: net.IPv4(192, 0, 2, 21), Port: 631}
	// relume-tv's own announcement and a Hue answer without an address.
	entries <- &mdns.ServiceEntry{
		Name: `Philips\ Hue\ -\ 112233._HUE._TCP.local.`, AddrV4: net.IPv4(192, 0, 2, 5),
		InfoFields: []string{"bridgeid=2C4D54FFFE112233", "modelid=BSB002"},
	}
	entries <- &mdns.ServiceEntry{Name: `Philips\ Hue\ -\ DDEEFF._hue._tcp.local.`}
	close(entries)

	got := bridgesFrom(entries, "2c4d54fffe112233")

	if len(got) != 1 || got[0].InternalIPAddress != "192.0.2.10" || got[0].ModelID != "BSB003" {
		t.Fatalf("bridges = %+v, want only the Hue bridge at 192.0.2.10", got)
	}
}

func TestParseHueTXT(t *testing.T) {
	bid, mid := parseHueTXT([]string{"bridgeid=001788FFFEAABBCC", "modelid=BSB003", "other=x"})
	if bid != "001788FFFEAABBCC" {
		t.Errorf("bridgeid = %q", bid)
	}
	if mid != "BSB003" {
		t.Errorf("modelid = %q", mid)
	}
}
