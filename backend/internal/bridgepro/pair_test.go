package bridgepro

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/trick77/relume-tv/internal/config"
)

func TestPair_returnsAppKeyAndClientKey(t *testing.T) {
	// Given: a Pro whose link button has been pressed
	var gotBody map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`[{"success":{"username":"app-key-123","clientkey":"DEADBEEF"}}]`))
	}))
	defer srv.Close()
	client := HTTPClientFor(&config.BridgePro{SkipTLSVerify: true})

	// When
	res, err := Pair(client, proHost(t, srv), "relume-tv#host")

	// Then
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if res.AppKey != "app-key-123" {
		t.Errorf("AppKey = %q", res.AppKey)
	}
	// The clientkey is the DTLS PSK; without it entertainment streaming is impossible.
	if res.ClientKey != "DEADBEEF" {
		t.Errorf("ClientKey = %q", res.ClientKey)
	}
	if gotBody["devicetype"] != "relume-tv#host" {
		t.Errorf("devicetype = %v", gotBody["devicetype"])
	}
	// Omitting generateclientkey would pair successfully but yield no PSK.
	if gotBody["generateclientkey"] != true {
		t.Errorf("generateclientkey = %v, want true", gotBody["generateclientkey"])
	}
}

// A reply that is neither success nor error must fail pairing, not store empty keys.
func TestPair_unusableResponseIsAnError(t *testing.T) {
	for _, body := range []string{`not json`, `[]`, `[{}]`} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		res, err := Pair(HTTPClientFor(&config.BridgePro{SkipTLSVerify: true}), proHost(t, srv), "relume-tv#host")
		srv.Close()
		if err == nil || res != nil {
			t.Errorf("body %q: res=%+v err=%v, want an error", body, res, err)
		}
	}
}

func TestPair_linkButtonNotPressed(t *testing.T) {
	// Given: the canonical Hue "link button not pressed" rejection
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"error":{"type":101,"address":"","description":"link button not pressed"}}]`))
	}))
	defer srv.Close()

	// When
	res, err := Pair(HTTPClientFor(&config.BridgePro{SkipTLSVerify: true}), proHost(t, srv), "relume-tv#host")

	// Then: the bridge's own wording must reach the user, since it tells them
	// exactly what to do next
	if err == nil {
		t.Fatal("expected an error when the link button was not pressed")
	}
	if !strings.Contains(err.Error(), "link button not pressed") {
		t.Errorf("error should carry the bridge description, got %v", err)
	}
	// And it is told apart from every other failure: only this one means "wait".
	if !errors.Is(err, ErrLinkButton) {
		t.Errorf("error 101 is not ErrLinkButton: %v", err)
	}
	if res != nil {
		t.Errorf("no result expected on failure, got %+v", res)
	}
}
