package bridgepro

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// clipMux serves the given path->body map as a CLIP v2 bridge would, recording
// the hue-application-key header of the last request for auth assertions.
func clipMux(t *testing.T, routes map[string]string, gotKey *string) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotKey != nil {
			*gotKey = r.Header.Get(appKeyHeader)
		}
		body, ok := routes[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"description":"not found"}]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
}

func TestBridgeInfo_ReadsNameFromOwningDevice(t *testing.T) {
	// Given: a bridge resource whose owner rid resolves to a named device
	var key string
	srv := clipMux(t, map[string]string{
		"/clip/v2/resource/bridge": `{"data":[{"id":"br-1","bridge_id":"001788FFFE123456",
			"owner":{"rid":"dev-9"}}]}`,
		"/clip/v2/resource/device/dev-9": `{"data":[{"id":"dev-9","metadata":{"name":"Wohnzimmer Bridge"}}]}`,
	}, &key)
	defer srv.Close()

	// When
	name, bridgeID, err := pinnedClient(t, srv, pinOf(t, srv)).BridgeInfo()

	// Then
	if err != nil {
		t.Fatalf("BridgeInfo: %v", err)
	}
	if name != "Wohnzimmer Bridge" {
		t.Errorf("name = %q, want %q", name, "Wohnzimmer Bridge")
	}
	if bridgeID != "001788FFFE123456" {
		t.Errorf("bridgeID = %q", bridgeID)
	}
	// The app key must be sent on the CLIP v2 read, or the Pro answers 401.
	if key != "test-app-key" {
		t.Errorf("app key header = %q", key)
	}
}

func TestLights_DecodesCapabilitiesAndSortsByID(t *testing.T) {
	// Given: three lights out of order with differing capability sub-objects
	srv := clipMux(t, map[string]string{
		"/clip/v2/resource/light": `{"errors":[],"data":[
			{"id":"c-ct","metadata":{"name":"CT only"},"on":{"on":false},
			 "dimming":{"brightness":40.5},"color_temperature":{"mirek":250}},
			{"id":"a-color","metadata":{"name":"Colour"},"on":{"on":true},
			 "dimming":{"brightness":100},"color":{"xy":{"x":0.4,"y":0.35}}},
			{"id":"b-plain","metadata":{"name":"Plug"},"on":{"on":true}}
		]}`,
	}, nil)
	defer srv.Close()

	// When
	lights, err := pinnedClient(t, srv, pinOf(t, srv)).Lights()

	// Then: stable sort by ID, so the UI ordering does not jump between polls
	if err != nil {
		t.Fatalf("Lights: %v", err)
	}
	if len(lights) != 3 || lights[0].ID != "a-color" || lights[1].ID != "b-plain" || lights[2].ID != "c-ct" {
		t.Fatalf("lights = %+v, want sorted a-color, b-plain, c-ct", lights)
	}
	if col := lights[0]; !col.HasColor() || col.HasColorTemperature() {
		t.Errorf("colour light: color=%v ct=%v", col.HasColor(), col.HasColorTemperature())
	}
	// The plug: an absent key must stay nil, not decode as a zero value — that is
	// how relume-tv tells "cannot do colour" from "colour is currently 0,0".
	if plug := lights[1]; plug.HasColor() || plug.HasDimming() || plug.HasColorTemperature() {
		t.Errorf("plug should have no capabilities, got %+v", plug)
	}
	if ct := lights[2]; ct.HasColor() || !ct.HasColorTemperature() {
		t.Errorf("CT-only light: color=%v ct=%v", ct.HasColor(), ct.HasColorTemperature())
	}
}

func TestEntertainmentConfigs_DecodesStatusAndSortsByID(t *testing.T) {
	// Given: two configs out of order, one active
	srv := clipMux(t, map[string]string{
		"/clip/v2/resource/entertainment_configuration": `{"errors":[],"data":[
			{"id":"zz","metadata":{"name":"Other app"},"status":"active"},
			{"id":"aa","metadata":{"name":"relume-tv"},"status":"inactive"}
		]}`,
	}, nil)
	defer srv.Close()

	// When
	cfgs, err := pinnedClient(t, srv, pinOf(t, srv)).EntertainmentConfigs()

	// Then
	if err != nil {
		t.Fatalf("EntertainmentConfigs: %v", err)
	}
	if len(cfgs) != 2 || cfgs[0].ID != "aa" || cfgs[1].ID != "zz" {
		t.Fatalf("configs = %+v, want sorted aa, zz", cfgs)
	}
	// A config already streamed by another app reports "active" — the streamer
	// relies on this to detect that it must take the channel over.
	if cfgs[1].Status != "active" {
		t.Errorf("config 1 status = %q, want active", cfgs[1].Status)
	}
}

// The watcher polls Lights(): a busy Pro (503) must read as ErrQueueFull, never as
// unreachable, or it would re-discover a bridge that is merely saturated.
func TestLights_QueueFullIsNotUnreachable(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	_, err := pinnedClient(t, srv, pinOf(t, srv)).Lights()
	if !errors.Is(err, ErrQueueFull) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v, want ErrQueueFull and not ErrUnreachable", err)
	}
}

func TestLights_CertificatePinMismatchIsUnreachable(t *testing.T) {
	// Given: a client pinned to the wrong leaf fingerprint. A mismatched pin is a
	// TLS handshake failure, which the taxonomy classes as unreachable.
	srv := clipMux(t, map[string]string{
		"/clip/v2/resource/light": `{"data":[]}`,
	}, nil)
	defer srv.Close()
	wrongPin := strings.Repeat("ab", 32)

	// When
	_, err := pinnedClient(t, srv, wrongPin).Lights()

	// Then
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("expected ErrUnreachable for a pin mismatch, got %v", err)
	}
	if !strings.Contains(err.Error(), "fingerprint does not match") {
		t.Errorf("error should explain the pin mismatch, got %v", err)
	}
}
