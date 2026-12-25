package webui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type fakeSource struct {
	driven  []string
	live    map[string]LiveColor
	fwdErrs int
	proOff  bool // when true, the Pro's REST state for light "1" reports on:false
}

func (f fakeSource) Version() string      { return "1.4.2" }
func (f fakeSource) StartedAt() time.Time { return time.Unix(1000, 0).UTC() }
func (f fakeSource) ProInfo() (bool, string, string, string, bool) {
	return true, "Living Room Pro", "192.168.178.40", "ECB5FAFFFE1A2B3C", true
}
func (f fakeSource) TVClients() []string            { return []string{"Ambilight#65OLED806"} }
func (f fakeSource) ModeInfo() (string, bool, bool) { return "entertainment", true, false }
func (f fakeSource) ForwardPath() string            { return "dtls" }
func (f fakeSource) BridgeName() string             { return "Philips Hue - 2C4D54" }
func (f fakeSource) LastActivity() time.Time        { return time.Time{} }

// The state carries the types translate.LightsV1 produces (bri int, xy []float64),
// which is what the provider hands the UI.
func (f fakeSource) LightsV1() (map[string]any, bool) {
	return map[string]any{
		"1": map[string]any{
			"name":  "Sofa",
			"state": map[string]any{"on": !f.proOff, "bri": 200, "xy": []float64{0.5, 0.4}},
		},
	}, true
}
func (f fakeSource) DrivenV1IDs() []string            { return f.driven }
func (f fakeSource) LiveColors() map[string]LiveColor { return f.live }
func (f fakeSource) Active() bool                     { return true }
func (f fakeSource) StreamFPS() int                   { return 25 }
func (f fakeSource) ProSendFPS() int                  { return 50 }
func (f fakeSource) ProWriteRate() int                { return 0 }
func (f fakeSource) RestRecvRate() int                { return 0 }
func (f fakeSource) CoalesceRate() int                { return 0 }
func (f fakeSource) ForwardErrors() int               { return f.fwdErrs }
func (f fakeSource) LastForwardErr() time.Time        { return time.Time{} }
func (f fakeSource) SmoothingTauMs() int              { return 40 }
func (f fakeSource) Jitter() (int, int, bool)         { return 8000, 1600, true }
func (f fakeSource) MedianWindow() int                { return 3 }
func (f fakeSource) MedianThreshold() int             { return 8000 }
func (f fakeSource) SpikesSuppressed() int            { return 5 }
func (f fakeSource) SetupComplete() bool              { return true }
func (f fakeSource) CurrentStep() int                 { return stepDoneSnap }
func (f fakeSource) FirstRun() bool                   { return false }
func (f fakeSource) SetupInfo() (string, bool, bool, bool, bool, string) {
	return "10.0.0.5", true, true, true, true, ""
}
func (f fakeSource) PowerCycleSkipped() bool { return true }

// stepDoneSnap mirrors cmd/relume-tv's stepDone sentinel for the webui test fakes
// (kept local so the webui package stays independent of cmd).
const stepDoneSnap = 7

func TestBuildSnapshot_MapsLightsAndDriven(t *testing.T) {
	s := BuildSnapshot(fakeSource{driven: []string{"1"}})
	if !s.ProPaired || s.ProName != "Living Room Pro" || !s.CertPinned {
		t.Fatalf("pro fields = %+v", s)
	}
	if s.Health != "streaming-pro" {
		t.Fatalf("health = %q, want streaming-pro", s.Health)
	}
	if len(s.Lights) != 1 {
		t.Fatalf("lights = %+v", s.Lights)
	}
	l := s.Lights[0]
	if l.Name != "Sofa" || !l.On || l.Bri != 200 || l.X != 0.5 || !l.Driven {
		t.Fatalf("light = %+v", l)
	}
}

// LiveColors overrides the swatch colour (the Pro's REST state is stale during DTLS
// passthrough) but does NOT mark a light driven — that is DrivenV1IDs' job, a windowed
// signal. A driven light trusts the live on-state; a non-driven one the Pro's REST
// on/off (idle-off turned it off while the sticky LiveColor still says On).
func TestBuildSnapshot_LightOnState(t *testing.T) {
	live := map[string]LiveColor{"1": {X: 0.1, Y: 0.2, Bri: 99, On: true}}
	for _, tc := range []struct {
		name           string
		src            fakeSource
		wantOn, driven bool
	}{
		{"live colour without driven reads the Pro's on", fakeSource{live: live}, true, false},
		{"off state wins when not driven", fakeSource{live: live, proOff: true}, false, false},
		{"driven trusts the live on-state", fakeSource{live: live, proOff: true, driven: []string{"1"}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := BuildSnapshot(tc.src).Lights[0]
			if l.On != tc.wantOn || l.Driven != tc.driven {
				t.Fatalf("light = %+v, want On=%v Driven=%v", l, tc.wantOn, tc.driven)
			}
			if l.X != 0.1 || l.Y != 0.2 || l.Bri != 99 {
				t.Fatalf("live colour should override Pro REST state, got %+v", l)
			}
		})
	}
}

type recentSource struct {
	fakeSource
	at time.Time
}

func (s recentSource) LastActivity() time.Time { return s.at }

// The UI measures ages against the server's clock, in the same precision as the
// timestamps it subtracts from it.
func TestBuildSnapshot_CarriesTheServerTime(t *testing.T) {
	before := time.Now().Truncate(time.Millisecond)
	at := before.Add(-1234 * time.Millisecond)
	s := BuildSnapshot(recentSource{at: at})
	after := time.Now()

	now, err := time.Parse(time.RFC3339, s.Now)
	if err != nil || now.Before(before) || now.After(after) {
		t.Fatalf("now = %q (err %v), want between %v and %v", s.Now, err, before, after)
	}
	if last, err := time.Parse(time.RFC3339, s.LastActivity); err != nil || !last.Equal(at) {
		t.Fatalf("lastActivity = %q (err %v), want %v to the millisecond", s.LastActivity, err, at)
	}
}

// forwardErrors must always serialize (no omitempty) so the UI can
// distinguish "0 errors" from a missing field.
func TestBuildSnapshot_BackpressureFieldsFlowThrough(t *testing.T) {
	b, err := json.Marshal(BuildSnapshot(fakeSource{driven: []string{"1"}, fwdErrs: 3}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"forwardErrors":3`) {
		t.Fatalf("expected forwardErrors in JSON, got %s", b)
	}
}

// emptySource models a fresh, unpaired install: no provider, no TV clients.
type emptySource struct{}

func (emptySource) Version() string      { return "dev" }
func (emptySource) StartedAt() time.Time { return time.Time{} }
func (emptySource) ProInfo() (bool, string, string, string, bool) {
	return false, "", "", "", false
}
func (emptySource) TVClients() []string              { return nil }
func (emptySource) ModeInfo() (string, bool, bool)   { return "rest", false, false }
func (emptySource) ForwardPath() string              { return "rest" }
func (emptySource) BridgeName() string               { return "Philips Hue - ABCDEF" }
func (emptySource) LastActivity() time.Time          { return time.Time{} }
func (emptySource) LightsV1() (map[string]any, bool) { return nil, false }
func (emptySource) DrivenV1IDs() []string            { return nil }
func (emptySource) LiveColors() map[string]LiveColor { return nil }
func (emptySource) Active() bool                     { return false }
func (emptySource) StreamFPS() int                   { return 0 }
func (emptySource) ProSendFPS() int                  { return 0 }
func (emptySource) ProWriteRate() int                { return 0 }
func (emptySource) RestRecvRate() int                { return 0 }
func (emptySource) CoalesceRate() int                { return 0 }
func (emptySource) ForwardErrors() int               { return 0 }
func (emptySource) LastForwardErr() time.Time        { return time.Time{} }
func (emptySource) SmoothingTauMs() int              { return 40 }
func (emptySource) Jitter() (int, int, bool)         { return 0, 0, false }
func (emptySource) MedianWindow() int                { return 1 }
func (emptySource) MedianThreshold() int             { return 8000 }
func (emptySource) SpikesSuppressed() int            { return 0 }
func (emptySource) SetupComplete() bool              { return false }
func (emptySource) CurrentStep() int                 { return 1 }
func (emptySource) FirstRun() bool                   { return true }
func (emptySource) SetupInfo() (string, bool, bool, bool, bool, string) {
	return "", false, true, false, false, ""
}
func (emptySource) PowerCycleSkipped() bool { return false }

// Lights and TVClients must marshal as [] (never null), or the frontend's .length
// access crashes the setup wizard on a fresh install.
func TestBuildSnapshot_EmptyArraysNotNil(t *testing.T) {
	b, err := json.Marshal(BuildSnapshot(emptySource{}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"lights":[]`) || !strings.Contains(string(b), `"tvClients":[]`) {
		t.Fatalf("expected empty arrays in JSON, got %s", b)
	}
}

// idleSource: Pro paired, TV paired, but the TV is not currently driving.
type idleSource struct{ fakeSource }

func (idleSource) ModeInfo() (string, bool, bool) { return "rest", false, false }
func (idleSource) Active() bool                   { return false }

// restFallbackSource: the TV activated a stream but never opened its DTLS connection
// to relume-tv, so it went back to per-light REST writes.
type restFallbackSource struct{ fakeSource }

func (restFallbackSource) ModeInfo() (string, bool, bool) { return "entertainment", false, true }

// restForwardSource: the TV streams DTLS to relume-tv, which reaches the Pro over REST.
type restForwardSource struct{ fakeSource }

func (restForwardSource) ForwardPath() string { return "rest" }

func TestBuildSnapshot_Health(t *testing.T) {
	for _, tc := range []struct {
		name     string
		src      StateSource
		health   string
		fallback bool
	}{
		{"idle when the TV is not driving", idleSource{}, "idle", false},
		// A degraded fallback must read distinctly from a plain REST-follow so the UI can flag it.
		{"failed DTLS degrades to fallback", restFallbackSource{}, "entertainment-fallback", true},
		{"streaming only when the Pro side is DTLS too", fakeSource{}, "streaming-pro", false},
		{"TV on DTLS but the Pro on REST is not streaming", restForwardSource{}, "entertainment-fallback", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := BuildSnapshot(tc.src)
			if s.Health != tc.health || s.Fallback != tc.fallback {
				t.Fatalf("health = %q fallback = %v, want %q / %v", s.Health, s.Fallback, tc.health, tc.fallback)
			}
		})
	}
}
