package bridgepro

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

func TestParseHueTXT(t *testing.T) {
	bid, mid := parseHueTXT([]string{"bridgeid=001788FFFEAABBCC", "modelid=BSB003", "other=x"})
	if bid != "001788FFFEAABBCC" {
		t.Errorf("bridgeid = %q", bid)
	}
	if mid != "BSB003" {
		t.Errorf("modelid = %q", mid)
	}
}
