package clipv1

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trick77/ship/kit/waittest"

	"github.com/trick77/relume-tv/internal/config"
)

func mustGet(t *testing.T, url string) *http.Response {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

func mustPost(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func mustPostUA(t *testing.T, url, body, userAgent string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request %s: %v", url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func mustPut(t *testing.T, url, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", url, err)
	}
	return resp
}

func mustGetUA(t *testing.T, url, userAgent string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request %s: %v", url, err)
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

// tvUserAgent is the Android/Dalvik User-Agent a Philips Ambilight TV uses for
// CLIP v1 pairing.
const tvUserAgent = "Dalvik/2.1.0 (Linux; U; Android 11; 2021/22 Philips UHD Android TV Build/RTT2.211108.001)"

// Observed from a Philips 65PUS8535/12 (Android 12); it omits both "Philips"
// and "TV", which the original matcher required.
const pus8535UserAgent = "Dalvik/2.1.0 (Linux; U; Android 12; TPM191E Build/STT2.230526.001)"

func newTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	cfg, err := config.Load(filepath.Join(t.TempDir(), "c.json"))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	s := New(cfg, "10.0.0.5", 80, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

// pairTV pairs the Ambilight TV and returns the issued username.
func pairTV(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	resp := mustPostUA(t, ts.URL+"/api", `{"devicetype":"Philips_TV#Ambilight","generateclientkey":true}`, tvUserAgent)
	defer resp.Body.Close()
	var paired []map[string]map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&paired); err != nil {
		t.Fatalf("decode pairing: %v", err)
	}
	if len(paired) == 0 || paired[0]["success"] == nil {
		t.Fatalf("pairing failed: %v", paired)
	}
	return paired[0]["success"]["username"]
}

func TestPairing_fromNonTVRequest_thenFails(t *testing.T) {
	// Given: auto-pair is the default, but only for the TV
	_, ts := newTestServer(t)

	// When: a non-TV client (default Go User-Agent) tries to pair
	resp := mustPost(t, ts.URL+"/api", `{"devicetype":"tv"}`)
	defer resp.Body.Close()
	var out []map[string]map[string]any
	json.NewDecoder(resp.Body).Decode(&out)

	// Then: rejected with error 101 — arbitrary LAN devices must not auto-pair
	if len(out) != 1 || out[0]["error"] == nil {
		t.Fatalf("expected error response, got %v", out)
	}
	if out[0]["error"]["type"].(float64) != 101 {
		t.Errorf("expected type 101, got %v", out[0]["error"]["type"])
	}
}

func TestPairing_fromTVUserAgent_thenReturnsUsernameAndClientKey(t *testing.T) {
	// Given: auto-pair default, request carries the TV's Android/Dalvik User-Agent
	_, ts := newTestServer(t)

	// When
	resp := mustPostUA(t, ts.URL+"/api", `{"devicetype":"65OLED806/12","generateclientkey":true}`, tvUserAgent)
	defer resp.Body.Close()
	var out []map[string]map[string]any
	json.NewDecoder(resp.Body).Decode(&out)

	// Then
	if len(out) != 1 || out[0]["success"] == nil {
		t.Fatalf("expected success, got %v", out)
	}
	username, _ := out[0]["success"]["username"].(string)
	clientkey, _ := out[0]["success"]["clientkey"].(string)
	if len(username) != 32 {
		t.Errorf("username length = %d (%q)", len(username), username)
	}
	if len(clientkey) != 32 || clientkey != strings.ToUpper(clientkey) {
		t.Errorf("clientkey invalid: %q", clientkey)
	}

	// Then: paired user can fetch config
	cfgResp := mustGet(t, ts.URL+"/api/"+username+"/config")
	defer cfgResp.Body.Close()
	var cfg map[string]any
	json.NewDecoder(cfgResp.Body).Decode(&cfg)
	if cfg["modelid"] != "BSB002" {
		t.Errorf("modelid = %v, expected BSB002", cfg["modelid"])
	}
}

// TP Vision platforms like the 65PUS8535 leave "Philips" and "TV" out of the
// User-Agent; a lookalike token or a phone still fails.
func TestIsTVRequest_tpmPlatformCodes(t *testing.T) {
	srv, _ := newTestServer(t)
	for ua, want := range map[string]bool{
		"Dalvik/2.1.0 (Linux; U; Android 11; TPM211HE Build/RTT2.211108.001)": true,
		"Dalvik/2.1.0 (Linux; U; Android 12; XTPM191E Build/ABC)":             false,
		pus8535UserAgent: true,
		"Dalvik/2.1.0 (Linux; U; Android 12; Pixel 8 Build/ABC)": false,
	} {
		r := httptest.NewRequest(http.MethodPost, "/api", nil)
		r.Header.Set("User-Agent", ua)
		if got := srv.isTVRequest(r); got != want {
			t.Errorf("isTVRequest(%q) = %v, want %v", ua, got, want)
		}
	}
}

func TestPairing_OnPair_firesOnFirstPairingOnly(t *testing.T) {
	srv, ts := newTestServer(t)
	fired := 0
	srv.OnPair = func() { fired++ }
	for range 2 { // the TV polls POST /api: the second call returns the existing user
		resp := mustPostUA(t, ts.URL+"/api", `{"devicetype":"65PUS8535/12"}`, pus8535UserAgent)
		resp.Body.Close()
	}
	if fired != 1 {
		t.Fatalf("OnPair fired %d times, want 1", fired)
	}
	resp := mustPostUA(t, ts.URL+"/api", `{"devicetype":"phone"}`, "Dalvik/2.1.0 (Linux; U; Android 12; Pixel 8 Build/ABC)")
	resp.Body.Close()
	if fired != 1 {
		t.Fatalf("OnPair fired for a refused pairing")
	}
}

func TestPairing_fromConfiguredTVIP_succeeds(t *testing.T) {
	// Given: TV IP set to the loopback the test client connects from
	s, ts := newTestServer(t)
	s.TVIP = "127.0.0.1"

	// When: a non-TV User-Agent, but the source IP matches the configured TV
	resp := mustPost(t, ts.URL+"/api", `{"devicetype":"65OLED806/12"}`)
	defer resp.Body.Close()
	var out []map[string]map[string]any
	json.NewDecoder(resp.Body).Decode(&out)

	// Then: authorized by IP
	if len(out) != 1 || out[0]["success"] == nil {
		t.Fatalf("expected success for configured TV IP, got %v", out)
	}
}

// Real Hue bridges and the confirmed-working ha-hue-entertainment emulator serve
// description.xml as text/xml; application/xml makes the TV reject the descriptor.
func TestDescriptionXML_containsBSB002AsTextXML(t *testing.T) {
	_, ts := newTestServer(t)

	resp := mustGet(t, ts.URL+"/description.xml")
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if got := resp.Header.Get("Content-Type"); got != "text/xml" {
		t.Errorf("Content-Type = %q, expected text/xml", got)
	}
	xml := string(body)
	for _, want := range []string{"<modelNumber>BSB002</modelNumber>", "Philips hue bridge 2015", "uuid:2f402f80-da50-11e1-9b23-"} {
		if !strings.Contains(xml, want) {
			t.Errorf("description.xml does not contain %q:\n%s", want, xml)
		}
	}
}

func TestShortConfig_unauthenticated(t *testing.T) {
	// Given
	_, ts := newTestServer(t)

	// When
	resp := mustGet(t, ts.URL+"/api/config")
	defer resp.Body.Close()
	var cfg map[string]any

	// Then
	json.NewDecoder(resp.Body).Decode(&cfg)
	if cfg["modelid"] != "BSB002" {
		t.Errorf("modelid = %v", cfg["modelid"])
	}
	if cfg["factorynew"] != false {
		t.Errorf("factorynew = %v", cfg["factorynew"])
	}
	// The TV-visible name carries the bridge-id suffix so it is identifiable in the
	// Ambilight+Hue picker (not a bare "relume-tv").
	bridgeID, _ := cfg["bridgeid"].(string)
	wantName := "relume-tv-" + bridgeID[len(bridgeID)-6:]
	if cfg["name"] != wantName {
		t.Errorf("name = %v, expected %q", cfg["name"], wantName)
	}
}

func TestCapabilities_streaming(t *testing.T) {
	_, ts := newTestServer(t)
	username := pairTV(t, ts)

	capResp := mustGet(t, ts.URL+"/api/"+username+"/capabilities")
	defer capResp.Body.Close()
	var caps map[string]any
	json.NewDecoder(capResp.Body).Decode(&caps)

	streaming, ok := caps["streaming"].(map[string]any)
	if !ok {
		t.Fatalf("streaming capabilities missing: %v", caps)
	}
	if streaming["available"].(float64) != 1 || streaming["channels"].(float64) != 20 {
		t.Errorf("streaming capabilities = %v", streaming)
	}

	// Collections the bridge does not model answer empty, not 404.
	sensors := mustGet(t, ts.URL+"/api/"+username+"/sensors")
	defer sensors.Body.Close()
	var got map[string]any
	if err := json.NewDecoder(sensors.Body).Decode(&got); err != nil || sensors.StatusCode != http.StatusOK || len(got) != 0 {
		t.Errorf("sensors = %d %v %v, want 200 {}", sensors.StatusCode, got, err)
	}
}

type fakeLightProvider struct{ lights map[string]any }

func (f fakeLightProvider) LightsV1() (map[string]any, error)       { return f.lights, nil }
func (f fakeLightProvider) SetLightV1(string, map[string]any) error { return nil }

// closingProvider is a provider with a write queue to close (bridge.LightProvider's shape).
type closingProvider struct {
	fakeLightProvider
	closes int
	busy   bool // a write still in flight: Close reports false
}

func (p *closingProvider) Close(time.Duration) bool { p.closes++; return !p.busy }

func TestCloseLightWrites(t *testing.T) {
	// The current provider is closed; one still writing reports it.
	s, _ := newTestServer(t)
	cur := &closingProvider{busy: true}
	s.SetLightProvider(cur)
	if s.CloseLightWrites(10 * time.Millisecond) {
		t.Error("CloseLightWrites = true while a write is still in flight")
	}
	if cur.closes != 1 {
		t.Errorf("current provider closed %d times, want 1", cur.closes)
	}
}

// The TV reads the bulbs from the full datastore (GET /api/{user}), not from a
// separate /lights call — so the datastore MUST surface the paired Pro's lights,
// otherwise the TV reports "no hue color bulbs found".
func TestDatastore_includesLightsFromProvider(t *testing.T) {
	// Given
	s, ts := newTestServer(t)
	s.SetLightProvider(fakeLightProvider{lights: map[string]any{
		"1": map[string]any{"name": "Lamp", "type": "Extended color light"},
	}})
	username := pairTV(t, ts)

	// When
	dsResp := mustGet(t, ts.URL+"/api/"+username)
	defer dsResp.Body.Close()
	var ds map[string]any
	json.NewDecoder(dsResp.Body).Decode(&ds)

	// Then
	lights, ok := ds["lights"].(map[string]any)
	if !ok || len(lights) != 1 {
		t.Fatalf("datastore lights = %v, want one light", ds["lights"])
	}
	if _, ok := lights["1"]; !ok {
		t.Fatalf("datastore lights missing id 1: %v", lights)
	}

	// And: /lights serves the same list, /lights/1 the single light
	listResp := mustGet(t, ts.URL+"/api/"+username+"/lights")
	defer listResp.Body.Close()
	var list map[string]any
	json.NewDecoder(listResp.Body).Decode(&list)
	if _, ok := list["1"]; !ok {
		t.Fatalf("/lights = %v, want id 1", list)
	}
	oneResp := mustGet(t, ts.URL+"/api/"+username+"/lights/1")
	defer oneResp.Body.Close()
	var light map[string]any
	json.NewDecoder(oneResp.Body).Decode(&light)
	if oneResp.StatusCode != http.StatusOK || light["name"] != "Lamp" {
		t.Fatalf("light 1 = %d %v, want 200 Lamp", oneResp.StatusCode, light)
	}
}

type fanoutProvider struct {
	lights map[string]any
	got    map[string]map[string]any
}

func (p *fanoutProvider) LightsV1() (map[string]any, error) { return p.lights, nil }
func (p *fanoutProvider) SetLightV1(id string, state map[string]any) error {
	if p.got == nil {
		p.got = map[string]map[string]any{}
	}
	p.got[id] = state
	return nil
}

// The group action fans out to every offered light, but only to the TV's
// requested Ambilight subset once one is declared.
func TestGroupAction_fansOutToRequestedSubset(t *testing.T) {
	s, ts := newTestServer(t)
	p := &fanoutProvider{lights: map[string]any{
		"1": map[string]any{}, "2": map[string]any{}, "3": map[string]any{},
	}}
	s.SetLightProvider(p)
	user := pairTV(t, ts)

	// When: no subset yet → every light is driven
	mustPut(t, ts.URL+"/api/"+user+"/groups/1/action", `{"on":true,"bri":200}`).Body.Close()
	if len(p.got) != 3 {
		t.Fatalf("forwarded to %d lights, want 3: %v", len(p.got), p.got)
	}
	if p.got["2"]["bri"] != float64(200) {
		t.Errorf("light 2 state = %v, want bri 200", p.got["2"])
	}

	// When: the TV restricts its Ambilight zone to light 3 only
	p.got = nil
	s.setRequestedMembers([]uint16{3})
	mustPut(t, ts.URL+"/api/"+user+"/groups/1/action", `{"on":true,"bri":200}`).Body.Close()

	// Then: only light 3 is forwarded, not the off-zone lights 1 and 2
	if _, ok := p.got["3"]; !ok || len(p.got) != 1 {
		t.Fatalf("forwarded %v, want only the subset light 3", p.got)
	}
}

func TestActivitySummary_accumulatesDistinctLightsAndResets(t *testing.T) {
	s, _ := newTestServer(t)
	for _, id := range []string{"1", "1", "2", "3", "3", "3"} {
		s.recordLightWrite(id)
	}
	s.ControlledLights = func() []string { return []string{"uuid-1"} }
	var buf strings.Builder
	s.log = slog.New(slog.NewTextHandler(&buf, nil))

	s.flushActivity(30 * time.Second)
	if out := buf.String(); !strings.Contains(out, "light_state_writes=6") || !strings.Contains(out, "lights=3") || !strings.Contains(out, "active_lights=1") {
		t.Fatalf("summary = %q", out)
	}
	buf.Reset()
	s.flushActivity(30 * time.Second) // nothing accumulated since reset
	if buf.Len() != 0 {
		t.Fatalf("expected no summary after reset, got %q", buf.String())
	}
}

func TestRequestLog_tvLightPoll_thenAccumulatedNotLogged(t *testing.T) {
	// Given: a non-debug server with a captured log
	s, ts := newTestServer(t)
	var buf strings.Builder
	s.log = slog.New(slog.NewTextHandler(&buf, nil))

	// When: the TV polls a single light's state via GET /lights/{id}
	mustGetUA(t, ts.URL+"/api/abc/lights/1", tvUserAgent).Body.Close()

	// Then: the per-request line is suppressed, but the poll is accumulated
	if strings.Contains(buf.String(), "msg=http") {
		t.Fatalf("light poll should not be logged per request: %s", buf.String())
	}
	buf.Reset()
	s.flushActivity(time.Second)
	if out := buf.String(); !strings.Contains(out, "ambilight activity") || !strings.Contains(out, "light_reads=1") {
		t.Fatalf("expected light_reads=1 in activity rollup, got %q", out)
	}
}

// Outside debug only the TV's requests are logged; other LAN devices stay quiet.
func TestRequestLog_onlyTVTrafficLoggedInNonDebug(t *testing.T) {
	s, ts := newTestServer(t)
	var buf strings.Builder
	s.log = slog.New(slog.NewTextHandler(&buf, nil))

	mustGet(t, ts.URL+"/api/abc/lights").Body.Close()
	if strings.Contains(buf.String(), "msg=http") {
		t.Fatalf("non-TV request logged: %s", buf.String())
	}
	mustGetUA(t, ts.URL+"/api/abc/lights", tvUserAgent).Body.Close()
	if !strings.Contains(buf.String(), "msg=http") {
		t.Fatalf("TV request not logged: %s", buf.String())
	}
}

// The username in a CLIP v1 path is the TV's credential, and the web UI shows the log
// without a login.
func TestRequestLog_neverShowsTheUsername(t *testing.T) {
	// Given: a debug server, which logs every request in full
	s, ts := newTestServer(t)
	var buf strings.Builder
	s.log = slog.New(slog.NewTextHandler(&buf, nil))
	s.Debug = true
	s.EntertainmentMode = true

	// When: a TV pairs, reads its config and activates the stream
	username := pairTV(t, ts)
	mustGet(t, ts.URL+"/api/"+username+"/config").Body.Close()
	mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`).Body.Close()

	// Then
	out := buf.String()
	if strings.Contains(out, username) {
		t.Fatalf("username in the log:\n%s", out)
	}
	for _, want := range []string{"TV paired", "uri=/api/" + username[:4] + "…/config", "stream activation requested"} {
		if !strings.Contains(out, want) {
			t.Errorf("log misses %q:\n%s", want, out)
		}
	}
}

// failingProvider is a Hue Bridge Pro that answers nothing.
type failingProvider struct{}

func (failingProvider) LightsV1() (map[string]any, error) { return nil, errors.New("pro unreachable") }
func (failingProvider) SetLightV1(string, map[string]any) error {
	return errors.New("pro unreachable")
}

func TestLog_entertainmentSessionAndProFailures(t *testing.T) {
	// Given: a paired TV in entertainment mode, and a Pro that fails every call
	s, ts := newTestServer(t)
	s.EntertainmentMode = true
	s.SetLightProvider(failingProvider{})
	api := ts.URL + "/api/" + pairTV(t, ts)
	var buf strings.Builder
	s.log = slog.New(slog.NewTextHandler(&buf, nil))

	for _, step := range []struct {
		name string
		do   func()
		want string
	}{
		{"group create", func() {
			mustPost(t, api+"/groups", `{"lights":["3"],"type":"Entertainment","name":"Zone"}`).Body.Close()
		}, "group_type=Entertainment group_name=Zone"},
		{"group update", func() { mustPut(t, api+"/groups/1", `{"lights":["3","4"]}`).Body.Close() }, `light_ids="[3 4]"`},
		{"light list", func() { mustGet(t, api+"/lights").Body.Close() }, `err="pro unreachable"`},
		{"single light", func() { mustGet(t, api+"/lights/3").Body.Close() }, `err="pro unreachable"`},
		{"light write", func() { mustPut(t, api+"/lights/3/state", `{"on":true}`).Body.Close() }, `light_id=3 err="pro unreachable"`},
		{"rollup", func() { s.flushActivity(30 * time.Second) }, "window=30s"},
		{"rollup pause", func() { s.recordLightWrite("3"); s.flushActivity(time.Second) }, "since_last_write="},
		{"stream up", s.MarkDTLSStreamUp, "control_path=entertainment"},
		{"stream down", s.MarkDTLSStreamDown, "control_path=rest"},
	} {
		buf.Reset()
		step.do()
		if out := buf.String(); !strings.Contains(out, step.want) {
			t.Errorf("%s: log = %q, want %q in it", step.name, out, step.want)
		}
	}
}

func TestMaskUsername(t *testing.T) {
	const (
		user  = "0123456789abcdef0123456789abcdef"
		other = "fedcba9876543210fedcba9876543210"
	)
	for in, want := range map[string]string{
		"/api/" + user:                                          "/api/0123…",
		"/api/" + user + "/lights?x=1":                          "/api/0123…/lights?x=1",
		"//api//" + user + "/lights":                            "//api//0123…/lights",
		"/api/" + user + "/config/whitelist/" + other + "?x=1":  "/api/0123…/config/whitelist/fedc…?x=1",
		"/api/" + user + "//config//whitelist//" + other + "/x": "/api/0123…//config//whitelist//fedc…/x",
		"/api/" + user + "/config/whitelist":                    "/api/0123…/config/whitelist",
		"/api/" + user + "/config":                              "/api/0123…/config",
		"/api/config":                                           "/api/config",
		"/api":                                                  "/api",
		"/description.xml":                                      "/description.xml",
	} {
		if got := maskUsername(in); got != want {
			t.Errorf("maskUsername(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStreamActivation_entertainmentMode_confirms(t *testing.T) {
	// Given: entertainment mode is on and the TV is paired
	s, ts := newTestServer(t)
	s.EntertainmentMode = true
	username := pairTV(t, ts)

	// When: the TV activates the entertainment stream
	actResp := mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`)
	defer actResp.Body.Close()
	var act []map[string]map[string]any
	json.NewDecoder(actResp.Body).Decode(&act)

	// Then: it is confirmed with the real v1 success shape (not a generic "ok")
	if got := act[0]["success"]["/groups/1/stream/active"]; got != true {
		t.Fatalf("activation response = %v", act)
	}

	// And: GET /groups/1 reflects the live stream with the owner set
	groupResp := mustGet(t, ts.URL+"/api/"+username+"/groups/1")
	defer groupResp.Body.Close()
	var group map[string]any
	json.NewDecoder(groupResp.Body).Decode(&group)
	stream := group["stream"].(map[string]any)
	if stream["active"] != true || stream["owner"] != username {
		t.Fatalf("stream = %v, want active with owner %s", stream, username)
	}
}

func TestStreamActivation_entertainmentMode_fallsBackToRESTOnDTLSTimeout(t *testing.T) {
	// Given: entertainment mode with a short DTLS watchdog and a paired TV
	s, ts := newTestServer(t)
	s.EntertainmentMode = true
	s.stream.fallbackTimeout = 30 * time.Millisecond
	username := pairTV(t, ts)

	// When: the TV activates the stream — relume-tv confirms it for real (arms the watchdog)
	actResp := mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`)
	var act []map[string]map[string]any
	json.NewDecoder(actResp.Body).Decode(&act)
	actResp.Body.Close()
	if got := act[0]["success"]["/groups/1/stream/active"]; got != true {
		t.Fatalf("first activation should be confirmed, got %v", act)
	}

	// And: the TV never opens the DTLS stream → the watchdog fires
	waittest.For(t, "watchdog fallback", s.stream.inFallback)

	// Then: relume-tv has fallen back to REST — a further activation gets the generic ack
	actResp2 := mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`)
	var act2 []map[string]map[string]any
	json.NewDecoder(actResp2.Body).Decode(&act2)
	actResp2.Body.Close()
	if got := act2[0]["success"]["/groups/1"]; got != "ok" {
		t.Fatalf("after fallback the activation should get the legacy REST ack, got %v", act2)
	}
}

// End-to-end via handleGroupUpdate: once a fallback has latched, an activation
// before the recovery cooldown still gets the legacy REST ack, but an activation
// after the cooldown recovers entertainment and is confirmed for real. This locks
// in that the recovery check runs BEFORE confirmsEntertainment() — a reorder would
// make recovery silently never fire.
func TestStreamActivation_entertainmentMode_recoversFromFallbackAfterCooldown(t *testing.T) {
	// Given: entertainment mode, a paired TV, a controllable clock and a latched fallback
	s, ts := newTestServer(t)
	s.EntertainmentMode = true
	clk := time.Unix(1_000, 0)
	s.stream.now = func() time.Time { return clk }
	s.SetDTLSFallbackRecovery(90 * time.Second)
	username := pairTV(t, ts)

	s.stream.watchdogFired(s.stream.gen, s.log) // latch fallback, stamping fallbackAt at the test clock
	if !s.stream.inFallback() {
		t.Fatal("precondition: should be in fallback")
	}

	// When: the TV re-activates BEFORE the cooldown elapses → still the legacy REST ack
	before := mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`)
	var b []map[string]map[string]any
	json.NewDecoder(before.Body).Decode(&b)
	before.Body.Close()
	if got := b[0]["success"]["/groups/1"]; got != "ok" {
		t.Fatalf("before cooldown: activation must still get the legacy REST ack, got %v", b)
	}

	// When: the cooldown has elapsed and the TV re-activates → recovered + confirmed for real
	clk = clk.Add(91 * time.Second)
	after := mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`)
	var a []map[string]map[string]any
	json.NewDecoder(after.Body).Decode(&a)
	after.Body.Close()
	if got := a[0]["success"]["/groups/1/stream/active"]; got != true {
		t.Fatalf("after cooldown: activation must be confirmed for real (recovered), got %v", a)
	}
}

func TestStreamActivation_entertainmentMode_dtlsUpCancelsWatchdog(t *testing.T) {
	// Given: entertainment mode with a watchdog and a paired TV
	s, ts := newTestServer(t)
	s.EntertainmentMode = true
	s.stream.fallbackTimeout = time.Minute // the real timer never fires; the test fires it by hand
	username := pairTV(t, ts)

	// When: the TV activates the stream, opens its DTLS stream before the timeout, then
	// re-activates while the stream is healthy (must not arm a watchdog that falsely fires)
	mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`).Body.Close()
	s.stream.mu.Lock()
	armedGen := s.stream.gen
	s.stream.mu.Unlock()
	s.MarkDTLSStreamUp()
	mustPut(t, ts.URL+"/api/"+username+"/groups/1", `{"stream":{"active":true}}`).Body.Close()

	// Then: the watchdog armed by the activation fires late and does not fall back
	s.stream.watchdogFired(armedGen, s.log)
	if s.stream.inFallback() {
		t.Fatal("watchdog fired after the DTLS stream came up and fell back to REST")
	}
}

// A watchdog callback carrying a stale generation token (one that fired just
// before a disarm/re-arm superseded it) must no-op, even though the stream never
// came up (streamUp stays false). This isolates the generation-token guard.
func TestStreamState_supersededWatchdogNoOps(t *testing.T) {
	ss := newStreamState(time.Minute) // long timeout: the real timer won't fire during the test
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	ss.armWatchdog(true, log) // gen -> 1
	ss.disarmWatchdog()       // gen -> 2, supersedes the gen=1 callback

	// When: the stale (gen=1) callback fires after being superseded — streamUp is
	// false, so ONLY the generation guard can stop the fallback.
	ss.watchdogFired(1, log)
	if ss.inFallback() {
		t.Fatal("a superseded (stale-generation) watchdog must not fall back")
	}

	// Control: a current-generation callback DOES fall back, proving the guard keys
	// on the gen value rather than blanket no-op'ing.
	ss.watchdogFired(ss.gen, log)
	if !ss.inFallback() {
		t.Fatal("current-generation watchdog should fall back")
	}
}

func TestParseGroupLights_streamActivationIsNotASubset(t *testing.T) {
	// A stream-activation PUT carries no lights — it must NOT be read as a subset
	// (which would clear an already-known one).
	if ids, ok := parseGroupLights([]byte(`{"stream":{"active":true}}`)); ok {
		t.Fatalf("ok=true ids=%v, want ok=false", ids)
	}
}

// A LightGroup POST (entertainment stickiness — the TV re-creates its group as a
// plain LightGroup) must NOT replace the Entertainment subset.
// This guards the type=="Entertainment" gate in handleCreateGroup.
func TestCreateGroup_lightGroupPOSTDoesNotClobberEntertainmentSubset(t *testing.T) {
	s, ts := newTestServer(t)
	var got [][]uint16
	s.OnGroupMembers = func(v1ids []uint16) { got = append(got, v1ids) }
	user := pairTV(t, ts)

	// Given: the TV declared its Ambilight subset via an Entertainment group create.
	mustPost(t, ts.URL+"/api/"+user+"/groups", `{"lights":["3","4"],"type":"Entertainment","class":"TV"}`).Body.Close()
	if !s.AllowsMember(3) || s.AllowsMember(9) {
		t.Fatalf("after Entertainment create: AllowsMember(3)=%v AllowsMember(9)=%v, want true/false",
			s.AllowsMember(3), s.AllowsMember(9))
	}

	// When: a LightGroup naming a different light is posted.
	mustPost(t, ts.URL+"/api/"+user+"/groups", `{"lights":["9"],"type":"LightGroup"}`).Body.Close()

	// Then: the entertainment subset is untouched and the hook fired once, with [3 4].
	if !s.AllowsMember(3) || !s.AllowsMember(4) || s.AllowsMember(9) {
		t.Fatalf("LightGroup create clobbered the subset: 3=%v 4=%v 9=%v, want true/true/false",
			s.AllowsMember(3), s.AllowsMember(4), s.AllowsMember(9))
	}
	if fmt.Sprint(got) != "[[3 4]]" {
		t.Fatalf("OnGroupMembers calls = %v, want [[3 4]]", got)
	}
}

// The TV declares its subset once and afterwards only re-activates the stream, so a
// restarted server must still know it.
func TestCreateGroup_subsetSurvivesARestart(t *testing.T) {
	s, ts := newTestServer(t)
	user := pairTV(t, ts)
	mustPost(t, ts.URL+"/api/"+user+"/groups", `{"lights":["4","3"],"type":"Entertainment","class":"TV"}`).Body.Close()

	restarted := New(s.cfg, "10.0.0.5", 80, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if !restarted.AllowsMember(3) || !restarted.AllowsMember(4) || restarted.AllowsMember(9) {
		t.Fatalf("after a restart: 3=%v 4=%v 9=%v, want true/true/false",
			restarted.AllowsMember(3), restarted.AllowsMember(4), restarted.AllowsMember(9))
	}
}

// A per-light REST write to an off-zone light must be dropped: it must neither reach
// the Pro (so the light stays dark) nor taint the ControlledSet the restart/idle turn-off
// targets, nor advance LastActivity (else the idle-off never fires). The TV still gets a
// v1 success so it does not retry.
func TestSetLightState_offZoneLightIsNotForwarded(t *testing.T) {
	s, ts := newTestServer(t)
	p := &fanoutProvider{lights: map[string]any{
		"3": map[string]any{}, "9": map[string]any{},
	}}
	s.SetLightProvider(p)
	user := pairTV(t, ts)

	// Given: the TV restricts its Ambilight zone to light 3 only.
	s.setRequestedMembers([]uint16{3})

	// When: the TV writes per-light to the off-zone light 9.
	r := mustPut(t, ts.URL+"/api/"+user+"/lights/9/state", `{"on":true,"bri":200}`)
	defer r.Body.Close()

	// Then: dropped, no activity, but still acked as success.
	if _, ok := p.got["9"]; ok {
		t.Fatalf("off-zone light 9 was forwarded, want dropped: %v", p.got)
	}
	if !s.LastActivity().IsZero() {
		t.Fatalf("LastActivity advanced on an off-zone write = %v, want zero", s.LastActivity())
	}
	var ack []map[string]map[string]any
	json.NewDecoder(r.Body).Decode(&ack)
	if len(ack) == 0 || ack[0]["success"] == nil {
		t.Fatalf("off-zone write did not ack success: %v", ack)
	}

	// When: the TV writes to the in-zone light 3 → forwarded and counted as activity.
	mustPut(t, ts.URL+"/api/"+user+"/lights/3/state", `{"on":true,"bri":200}`).Body.Close()
	if _, ok := p.got["3"]; !ok {
		t.Fatalf("in-zone light 3 not forwarded: %v", p.got)
	}
	if s.LastActivity().IsZero() {
		t.Fatal("LastActivity still zero after an in-zone light-state write")
	}
}

func TestDescriptor_OnDescriptorFetch_firesOnlyForTVRequest(t *testing.T) {
	// Given: a server with the descriptor hook wired
	s, ts := newTestServer(t)
	fired := 0
	s.OnDescriptorFetch = func() { fired++ }

	// When: a non-TV client (default Go UA) fetches the descriptor
	mustGetUA(t, ts.URL+"/description.xml", "").Body.Close()

	// Then: the hook does NOT fire for an arbitrary LAN probe
	if fired != 0 {
		t.Fatalf("OnDescriptorFetch fired for a non-TV request (count = %d)", fired)
	}

	// When: the TV (its Android/Dalvik UA) fetches the descriptor
	mustGetUA(t, ts.URL+"/description.xml", tvUserAgent).Body.Close()

	// Then: the hook fires exactly once
	if fired != 1 {
		t.Fatalf("OnDescriptorFetch fired %d times for a TV request, want 1", fired)
	}
}

// An unrouted POST from the TV must not mint a whitelist user.
func TestUnroutedPOST_fromTV_doesNotPair(t *testing.T) {
	s, ts := newTestServer(t)
	user := pairTV(t, ts)
	before := len(s.cfg.APIUsersSnapshot())

	mustPostUA(t, ts.URL+"/api/"+user+"/sensors", `{}`, tvUserAgent).Body.Close()

	if got := len(s.cfg.APIUsersSnapshot()); got != before {
		t.Fatalf("whitelist grew from %d to %d users", before, got)
	}
}

// The trailing-slash form some clients send still pairs.
func TestPairing_trailingSlash(t *testing.T) {
	_, ts := newTestServer(t)
	resp := mustPostUA(t, ts.URL+"/api/", `{"devicetype":"65OLED806/12"}`, tvUserAgent)
	defer resp.Body.Close()
	var out []map[string]map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	if len(out) != 1 || out[0]["success"] == nil {
		t.Fatalf("expected success, got %v", out)
	}
}

// A client first paired without a clientkey gets one when it asks later; without
// it the entertainment handshake has no PSK.
func TestPairing_existingUserGetsClientKeyOnRequest(t *testing.T) {
	s, ts := newTestServer(t)
	pair := func(body string) map[string]string {
		resp := mustPostUA(t, ts.URL+"/api", body, tvUserAgent)
		defer resp.Body.Close()
		var out []map[string]map[string]string
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out) != 1 || out[0]["success"] == nil {
			t.Fatalf("pairing %s failed: %v %v", body, err, out)
		}
		return out[0]["success"]
	}

	plain := pair(`{"devicetype":"65OLED806/12"}`)
	if plain["clientkey"] != "" {
		t.Fatalf("clientkey issued unasked: %v", plain)
	}
	keyed := pair(`{"devicetype":"65OLED806/12","generateclientkey":true}`)

	if keyed["username"] != plain["username"] {
		t.Fatalf("username changed: %q then %q", plain["username"], keyed["username"])
	}
	if len(keyed["clientkey"]) != 32 {
		t.Fatalf("no clientkey for the existing user: %v", keyed)
	}
	if _, ok := s.cfg.PSKForUser(keyed["username"]); !ok {
		t.Fatal("no PSK stored for the user")
	}
}

// The TV polls POST /api rapidly: concurrent polls must end with one user.
func TestPairing_concurrentPollsMintOneUser(t *testing.T) {
	s, ts := newTestServer(t)
	const polls = 16
	names := make(chan string, polls)
	for range polls {
		go func() {
			// No t.Fatal off the test goroutine: a failed poll reports "".
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api", strings.NewReader(`{"devicetype":"65OLED806/12","generateclientkey":true}`))
			req.Header.Set("User-Agent", tvUserAgent)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				names <- ""
				return
			}
			defer resp.Body.Close()
			var out []map[string]map[string]string
			if json.NewDecoder(resp.Body).Decode(&out) != nil || len(out) != 1 {
				names <- ""
				return
			}
			names <- out[0]["success"]["username"]
		}()
	}
	first := <-names
	if first == "" {
		t.Fatal("a pairing poll failed")
	}
	for range polls - 1 {
		if got := <-names; got != first {
			t.Errorf("poll answered with user %q, another with %q", got, first)
		}
	}
	if got := len(s.cfg.APIUsersSnapshot()); got != 1 {
		t.Fatalf("%d users minted, want 1", got)
	}
}

// Debug logging reads the body to log it; the handler must still get all of it.
func TestDebugLog_passesTheWholeBodyOn(t *testing.T) {
	s, ts := newTestServer(t)
	s.Debug = true
	p := &fanoutProvider{lights: map[string]any{"1": map[string]any{}}}
	s.SetLightProvider(p)
	user := pairTV(t, ts)

	// Valid JSON whose closing brace sits past the 4096 bytes the log keeps.
	body := `{"bri":200,"pad":"` + strings.Repeat("x", 5000) + `"}`
	mustPut(t, ts.URL+"/api/"+user+"/groups/1/action", body).Body.Close()

	if p.got["1"]["bri"] != float64(200) {
		t.Fatalf("light 1 state = %v, want bri 200 from the untruncated body", p.got["1"])
	}
}

// A group action that drives lights counts as Ambilight activity, so the idle-off
// monitor arms for a TV that never writes per light.
func TestGroupAction_stampsActivity(t *testing.T) {
	s, ts := newTestServer(t)
	s.SetLightProvider(&fanoutProvider{lights: map[string]any{"1": map[string]any{}}})
	user := pairTV(t, ts)
	if !s.LastActivity().IsZero() {
		t.Fatalf("activity stamped before any write: %v", s.LastActivity())
	}

	mustPut(t, ts.URL+"/api/"+user+"/groups/1/action", `{"on":true}`).Body.Close()

	if s.LastActivity().IsZero() {
		t.Fatal("group action did not stamp the activity time")
	}
}

// A Hue client parses every body as JSON, so an unrouted /api path, an
// unsupported method or an unknown user must produce a CLIP error, never Go's
// plain-text 404/405.
func TestUnknownAPIPath_returnsCLIPErrorJSON(t *testing.T) {
	_, ts := newTestServer(t)
	user := pairTV(t, ts)

	cases := []struct {
		method, path string
		wantType     float64
		wantAddress  string
	}{
		{http.MethodGet, "/api/" + user + "/nosuchthing", 3, "/nosuchthing"},
		{http.MethodDelete, "/api/" + user + "/lights/1", 4, "/lights/1"},
		{http.MethodGet, "/api/not-paired/config", 1, "/not-paired/config"},
		// An unrouted POST is no pairing request.
		{http.MethodPost, "/api/" + user + "/lights", 4, "/lights"},
		{http.MethodPost, "/api/" + user + "/scenes", 4, "/scenes"},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, ts.URL+c.path, strings.NewReader("{}"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", c.method, c.path, err)
		}
		var body []map[string]map[string]any
		decodeErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if decodeErr != nil || len(body) != 1 || body[0]["error"] == nil {
			t.Fatalf("%s %s: not a CLIP error array (decode err %v): %v", c.method, c.path, decodeErr, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s %s: Content-Type = %q", c.method, c.path, ct)
		}
		e := body[0]["error"]
		if e["type"] != c.wantType || e["address"] != c.wantAddress {
			t.Errorf("%s %s: error = %v, want type %v address %q", c.method, c.path, e, c.wantType, c.wantAddress)
		}
	}
}

// The authenticated /config carries the fields a real bridge returns and a client
// may dereference unguarded: its own whitelist entry and the clock.
func TestFullConfig_carriesWhitelistAndClock(t *testing.T) {
	_, ts := newTestServer(t)
	user := pairTV(t, ts)

	resp := mustGet(t, ts.URL+"/api/"+user+"/config")
	defer resp.Body.Close()
	var cfg map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, key := range []string{"whitelist", "UTC", "localtime", "timezone", "linkbutton", "zigbeechannel",
		"swupdate2", "portalstate", "internetservices", "backup", "name", "bridgeid", "modelid", "apiversion"} {
		if _, ok := cfg[key]; !ok {
			t.Errorf("full config missing %q", key)
		}
	}
	wl, _ := cfg["whitelist"].(map[string]any)
	entry, _ := wl[user].(map[string]any)
	if entry == nil || entry["name"] != "Philips_TV#Ambilight" {
		t.Errorf("whitelist[%s] = %v; want the TV's devicetype as name", user, entry)
	}

	// The short, unauthenticated config stays minimal (no whitelist leak).
	short := mustGet(t, ts.URL+"/api/config")
	defer short.Body.Close()
	var sc map[string]any
	json.NewDecoder(short.Body).Decode(&sc)
	if _, ok := sc["whitelist"]; ok {
		t.Error("short config must not expose the whitelist")
	}
}

// Group 1 is the Entertainment group and echoes the TV's declared membership (a
// client that reads back `lights: []` may loop re-creating its group); group 0
// lists every light; the datastore carries the same groups as GET /groups.
func TestGroups_reflectMembershipAndAppearInDatastore(t *testing.T) {
	s, ts := newTestServer(t)
	s.SetLightProvider(fakeLightProvider{lights: map[string]any{
		"1": map[string]any{"state": map[string]any{"on": true}},
		"2": map[string]any{"state": map[string]any{"on": false}},
		"3": map[string]any{"state": map[string]any{"on": true}},
	}})
	user := pairTV(t, ts)

	// Given: the TV creates its entertainment group with lights 3 and 1
	mustPost(t, ts.URL+"/api/"+user+"/groups", `{"type":"Entertainment","name":"TV","lights":["3","1"],"class":"TV"}`).Body.Close()

	// When
	resp := mustGet(t, ts.URL+"/api/"+user+"/groups/1")
	defer resp.Body.Close()
	var g1 map[string]any
	json.NewDecoder(resp.Body).Decode(&g1)

	// Then: Entertainment type, membership echoed in order, positions per member, the bridge extras
	if g1["type"] != "Entertainment" {
		t.Errorf("group 1 type = %v, want Entertainment", g1["type"])
	}
	if stream, ok := g1["stream"].(map[string]any); !ok || stream["proxymode"] != "auto" {
		t.Errorf("group 1 stream = %v, want proxymode auto", g1["stream"])
	}
	if got := fmt.Sprint(g1["lights"]); got != "[1 3]" {
		t.Errorf("group 1 lights = %v, want [1 3]", g1["lights"])
	}
	locs, _ := g1["locations"].(map[string]any)
	if len(locs) != 2 || locs["1"] == nil || locs["3"] == nil {
		t.Errorf("group 1 locations = %v, want one per member", g1["locations"])
	}
	if g1["class"] != "TV" || g1["recycle"] != false {
		t.Errorf("group 1 class/recycle = %v/%v", g1["class"], g1["recycle"])
	}
	st, _ := g1["state"].(map[string]any)
	if st["any_on"] != true || st["all_on"] != true {
		t.Errorf("group 1 state = %v, want any_on and all_on (1 and 3 are on)", st)
	}
	action, _ := g1["action"].(map[string]any)
	if action["on"] != true || action["xy"] == nil {
		t.Errorf("group 1 action = %v, want a populated action", action)
	}

	// Group 0 spans every light and the datastore agrees with /groups
	ds := mustGet(t, ts.URL+"/api/"+user)
	defer ds.Body.Close()
	var store map[string]any
	json.NewDecoder(ds.Body).Decode(&store)
	groups, _ := store["groups"].(map[string]any)
	g0, _ := groups["0"].(map[string]any)
	if got := fmt.Sprint(g0["lights"]); got != "[1 2 3]" {
		t.Errorf("datastore group 0 lights = %v, want [1 2 3]", g0["lights"])
	}
	gr := mustGet(t, ts.URL+"/api/"+user+"/groups")
	defer gr.Body.Close()
	var listed map[string]any
	json.NewDecoder(gr.Body).Decode(&listed)
	if groups["1"] == nil || listed["1"] == nil {
		t.Errorf("datastore groups = %v, /groups = %v, want group 1 in both", groups, listed)
	}
	g0st, _ := g0["state"].(map[string]any)
	if g0st["any_on"] != true || g0st["all_on"] != false {
		t.Errorf("group 0 state = %v, want any_on, not all_on (2 is off)", g0st)
	}
}
