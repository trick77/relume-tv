package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/trick77/relume-tv/internal/bridgepro"
	"github.com/trick77/relume-tv/internal/config"
)

// fakeMembership implements zoneMembership: uuids resolves a UUID to its v1 id (a
// missing entry means "unknown"), zone is the set of v1 ids currently in the zone.
type fakeMembership struct {
	uuids map[string]string
	zone  map[uint16]bool
}

func (f fakeMembership) V1ForUUID(uuid string) (string, bool) {
	v1, ok := f.uuids[uuid]
	return v1, ok
}

func (f fakeMembership) AllowsMember(v1id uint16) bool { return f.zone[v1id] }

func TestInZoneUUIDs_dropsOffZoneKeepsInZoneAndUnknown(t *testing.T) {
	m := fakeMembership{
		uuids: map[string]string{"uuid-3": "3", "uuid-9": "9"}, // uuid-x is unknown
		zone:  map[uint16]bool{3: true},                        // only light 3 in zone
	}
	got := inZoneUUIDs(m, []string{"uuid-3", "uuid-9", "uuid-x"})

	// In-zone kept, off-zone dropped, unresolved kept (defensive — never flash nothing).
	want := map[string]bool{"uuid-3": true, "uuid-x": true}
	if len(got) != len(want) {
		t.Fatalf("inZoneUUIDs = %v, want keys %v", got, want)
	}
	for _, u := range got {
		if !want[u] {
			t.Fatalf("inZoneUUIDs kept %q, not wanted; got %v", u, got)
		}
	}
}

func TestIdleShouldFire(t *testing.T) {
	const timeout = 30 * time.Second
	active := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name     string
		now      time.Time
		lastSeen time.Time
		fired    bool
		want     bool
	}{
		{"never active → never fires", active.Add(time.Hour), time.Time{}, false, false},
		{"active and idle past timeout", active.Add(31 * time.Second), active, false, true},
		{"already fired this transition", active.Add(time.Hour), active, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := idleShouldFire(tc.now, tc.lastSeen, tc.fired, timeout); got != tc.want {
				t.Fatalf("idleShouldFire = %v, want %v", got, tc.want)
			}
		})
	}
}

// A TV that vanishes without closing its session leaves relume-tv's stream to the Pro
// running past the idle-off timeout. The turn-off waits for it to end, then fires once.
func TestMonitorIdle_waitsForTheProStreamToEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var streaming atomic.Bool
		streaming.Store(true)
		var mu sync.Mutex
		var fired []time.Duration
		ctx, cancel := context.WithCancel(t.Context())
		go monitorIdle(ctx,
			func() time.Time { return start.Add(time.Second) },
			func() time.Duration { return 5 * time.Second },
			streaming.Load,
			func(idleFor time.Duration) {
				mu.Lock()
				fired = append(fired, idleFor)
				mu.Unlock()
			})

		time.Sleep(11 * time.Second) // past the timeout, the stream still up
		synctest.Wait()
		mu.Lock()
		early := len(fired)
		mu.Unlock()
		if early != 0 {
			t.Errorf("turned off %d times while the stream was up", early)
		}

		streaming.Store(false)
		time.Sleep(20 * time.Second)
		cancel()
		synctest.Wait()
		if len(fired) != 1 || fired[0] != 11*time.Second {
			t.Fatalf("turn-offs after the stream ended = %v, want one, on the tick at 12 s", fired)
		}
	})
}

// testWatcher builds a proWatcher backed by a real (temp-path) config holding the
// given Pro, with the network seams replaced by the supplied fakes. Seams left nil
// are wired to harmless defaults so a test only overrides what it asserts on.
func testWatcher(t *testing.T, pro *config.BridgePro,
	healthCheck func(*config.BridgePro) error,
	discover func() ([]bridgepro.DiscoveredBridge, error),
	fetchFingerprint func(string) (string, error),
	applyProvider func(*config.BridgePro),
) (*proWatcher, *config.Config) {
	t.Helper()
	cfg, err := config.Load(filepath.Join(t.TempDir(), "relume-tv.json"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if err := cfg.SetPro(pro); err != nil {
		t.Fatalf("SetPro: %v", err)
	}
	if fetchFingerprint == nil {
		fetchFingerprint = func(string) (string, error) { return "fp", nil }
	}
	if applyProvider == nil {
		applyProvider = func(*config.BridgePro) {}
	}
	w := &proWatcher{
		cfg:              cfg,
		skipTLS:          true, // skip cert fetch in tests unless a test overrides
		log:              slog.New(slog.NewTextHandler(testWriter{t}, nil)),
		healthCheck:      healthCheck,
		discover:         discover,
		fetchFingerprint: fetchFingerprint,
		applyProvider:    applyProvider,
	}
	return w, cfg
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) { w.t.Logf("%s", p); return len(p), nil }

func TestProWatcherTick_queueFullDoesNotReconnect(t *testing.T) {
	discoverCalled := false
	applyCalled := false
	w, cfg := testWatcher(t,
		&config.BridgePro{Host: "192.0.2.1", AppKey: "a"},
		func(*config.BridgePro) error {
			return fmt.Errorf("PUT /x: status 503: busy: %w", bridgepro.ErrQueueFull)
		},
		func() ([]bridgepro.DiscoveredBridge, error) { discoverCalled = true; return nil, nil },
		nil,
		func(*config.BridgePro) { applyCalled = true },
	)

	if w.tick() {
		t.Fatal("tick reported a reconnect on a 503 (queue full) — must NOT re-discover")
	}
	if discoverCalled {
		t.Fatal("discover called on a 503 (queue full): the Pro is reachable, just busy")
	}
	if applyCalled {
		t.Fatal("applyProvider called on a 503: the stored Pro must be untouched")
	}
	if cfg.GetPro().Host != "192.0.2.1" {
		t.Errorf("stored Pro changed on a 503: %q", cfg.GetPro().Host)
	}
}

func TestProWatcherTick_unreachableReconnects(t *testing.T) {
	calls := 0
	healthCheck := func(*config.BridgePro) error {
		calls++
		if calls == 1 {
			return fmt.Errorf("GET /light: %w", bridgepro.ErrUnreachable)
		}
		return nil // the post-reconnect validation succeeds
	}
	fetchCalled := false
	applied := (*config.BridgePro)(nil)
	w, cfg := testWatcher(t,
		// Stored DiscoveryID matches the SECOND discovered bridge.
		&config.BridgePro{Host: "192.0.2.1", AppKey: "a", ClientKey: "ck", DiscoveryID: "b2"},
		healthCheck,
		func() ([]bridgepro.DiscoveredBridge, error) {
			return []bridgepro.DiscoveredBridge{
				{ID: "b1", InternalIPAddress: "192.0.2.10"},
				{ID: "b2", InternalIPAddress: "192.0.2.20"},
			}, nil
		},
		func(string) (string, error) { fetchCalled = true; return "newfp", nil },
		func(p *config.BridgePro) { applied = p },
	)
	w.skipTLS = false // exercise the cert-fetch path

	if !w.tick() {
		t.Fatal("tick did not report a reconnect for an unreachable Pro")
	}
	if !fetchCalled {
		t.Fatal("fetchFingerprint not called during reconnect")
	}
	if applied == nil {
		t.Fatal("applyProvider not invoked on a committed reconnect")
	}
	got := cfg.GetPro()
	if got.Host != "192.0.2.20" {
		t.Errorf("reconnect targeted %q, want the Discovery-id-matched bridge 192.0.2.20 (not bridges[0])", got.Host)
	}
	if got.AppKey != "a" || got.ClientKey != "ck" {
		t.Error("credentials lost across reconnect")
	}
	if got.DiscoveryID != "b2" {
		t.Errorf("DiscoveryID = %q, want b2", got.DiscoveryID)
	}
}

func TestProWatcherTick_storedDiscoveryIDNotFoundDoesNotReconnect(t *testing.T) {
	// The whole point of DiscoveryID: when the stored bridge is NOT among the
	// discovered ones, never reconnect to a DIFFERENT bridge (bridges[0]).
	discoverCalled := false
	applied := false
	w, cfg := testWatcher(t,
		&config.BridgePro{Host: "192.0.2.1", AppKey: "a", DiscoveryID: "b2"},
		func(*config.BridgePro) error { return fmt.Errorf("GET /light: %w", bridgepro.ErrUnreachable) },
		func() ([]bridgepro.DiscoveredBridge, error) {
			discoverCalled = true
			return []bridgepro.DiscoveredBridge{
				{ID: "b1", InternalIPAddress: "192.0.2.10"},
				{ID: "b3", InternalIPAddress: "192.0.2.30"},
			}, nil
		},
		nil,
		func(*config.BridgePro) { applied = true },
	)

	if w.tick() {
		t.Fatal("tick reconnected despite the stored DiscoveryID not matching any discovered bridge")
	}
	if !discoverCalled {
		t.Fatal("discover should have been called (the Pro was unreachable)")
	}
	if applied {
		t.Fatal("applyProvider invoked — must not retarget a different bridge")
	}
	if got := cfg.GetPro().Host; got != "192.0.2.1" {
		t.Errorf("Pro host changed to %q — must stay 192.0.2.1 (no wrong-bridge retarget)", got)
	}
}

func TestParseServeOptions_DefaultModeIsEntertainment(t *testing.T) {
	opts, err := parseServeOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if opts.mode != "entertainment" {
		t.Fatalf("default mode = %q, want entertainment (REST is the explicit fallback)", opts.mode)
	}
}

func TestDeriveServeConfig(t *testing.T) {
	base := serveOptions{
		mode:                  "entertainment",
		httpPort:              80,
		controlledLightWindow: time.Minute,
		idleOffRest:           defaultIdleOffRest,
		idleOffEntertainment:  defaultIdleOffEntertainment,
	}

	t.Run("invalid mode is rejected", func(t *testing.T) {
		o := base
		o.mode = "bogus"
		if _, err := deriveServeConfig(o); err == nil {
			t.Fatal("expected error for invalid mode")
		}
	})

	t.Run("entertainment mode keeps the rest idle-off for the REST fallback", func(t *testing.T) {
		o := base
		o.idleOffEntertainment = 5 * time.Second
		o.idleOffRest = 30 * time.Second
		sc, err := deriveServeConfig(o)
		if err != nil {
			t.Fatal(err)
		}
		if !sc.entertainmentMode || sc.activityWindow != 10*time.Second {
			t.Fatalf("got %+v", sc)
		}
		if sc.idleOff != 5*time.Second || sc.idleOffFallback != 30*time.Second {
			t.Fatalf("idleOff = %v, idleOffFallback = %v; want 5s / 30s", sc.idleOff, sc.idleOffFallback)
		}
	})

	t.Run("controlled window is sized against the larger of both idle-offs", func(t *testing.T) {
		o := base
		o.idleOffEntertainment = 5 * time.Second
		o.idleOffRest = 50 * time.Second // window 60s < 50+15=65s → raise
		sc, _ := deriveServeConfig(o)
		if !sc.windowRaised || sc.controlledWindow != 65*time.Second {
			t.Fatalf("expected raised window 65s, got %+v", sc)
		}
	})
}

// discardLogger is a logger that drops everything, for the selection tests.
func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestSelectProForPairing_picksFirstBSB003(t *testing.T) {
	// Given: a multi-bridge LAN where bridges[0] is NOT a Pro and the second one is.
	discover := func() ([]bridgepro.DiscoveredBridge, error) {
		return []bridgepro.DiscoveredBridge{
			{ID: "b1", InternalIPAddress: "192.0.2.10"},
			{ID: "b2", InternalIPAddress: "192.0.2.20"},
		}, nil
	}
	fetchModel := func(host string) (string, error) {
		if host == "192.0.2.20" {
			return bridgepro.ModelHueBridgePro, nil
		}
		return "BSB002", nil
	}

	// When
	host, id, model, err := selectProForPairing(discover, fetchModel, discardLogger())

	// Then: the Pro (second bridge) is chosen, never bridges[0].
	if err != nil {
		t.Fatalf("selectProForPairing: %v", err)
	}
	if host != "192.0.2.20" || id != "b2" {
		t.Fatalf("selected host=%q id=%q, want 192.0.2.20/b2 (the BSB003), not bridges[0]", host, id)
	}
	if model != bridgepro.ModelHueBridgePro {
		t.Fatalf("model = %q, want %q", model, bridgepro.ModelHueBridgePro)
	}
}

func TestSelectProForPairing_noProAmongBridges(t *testing.T) {
	// Given: bridges exist but none is a Pro.
	discover := func() ([]bridgepro.DiscoveredBridge, error) {
		return []bridgepro.DiscoveredBridge{{ID: "b1", InternalIPAddress: "192.0.2.10"}}, nil
	}
	fetchModel := func(string) (string, error) { return "BSB002", nil }

	// When
	host, _, _, err := selectProForPairing(discover, fetchModel, discardLogger())

	// Then: precondition (b) — ErrNoProBridge, no host.
	if host != "" {
		t.Fatalf("host = %q, want empty (no Pro)", host)
	}
	if !errors.Is(err, ErrNoProBridge) {
		t.Fatalf("err = %v, want ErrNoProBridge", err)
	}
}

func TestNewTVServer_boundsStalledConnectionsButNeverTruncatesResponses(t *testing.T) {
	srv := newTVServer(80, http.NotFoundHandler())

	// A read deadline bounds stalled clients; no write deadline (Pro round-trip may take 10 s).
	if srv.ReadTimeout <= 0 {
		t.Errorf("ReadTimeout = %s; want > 0", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %s; want 0 (a deadline would truncate a Pro-bound response)", srv.WriteTimeout)
	}
}

func TestTVHandler_servesProbesAndPassesTheRestToClip(t *testing.T) {
	// Given
	clip := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := tvHandler(clip, discardLogger())

	for path, want := range map[string]int{
		"/healthz":         http.StatusOK,
		"/description.xml": http.StatusTeapot,
	} {
		// When: from this host, as -healthcheck probes (kit answers the probes to loopback only)
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		// Then
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
	}
}

func TestServeTV_takenPortLogsNoStarted(t *testing.T) {
	// Given
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	srv := newTVServer(0, http.NotFoundHandler())
	srv.Addr = taken.Addr().String()
	var buf bytes.Buffer

	// When
	err = serveTV(t.Context(), srv, slog.New(slog.NewTextHandler(&buf, nil)))

	// Then
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("err = %v, want EADDRINUSE", err)
	}
	if strings.Contains(buf.String(), "started") {
		t.Errorf("logged started without a bound port: %s", buf.String())
	}
}

func TestTVServeError_drainTimeoutIsNotFatal(t *testing.T) {
	// Given
	log := discardLogger()
	bind := errors.New("listen tcp :80: bind: address already in use")

	// When / Then: a drain past its budget still lets the shutdown run, a bind failure does not
	if err := tvServeError(fmt.Errorf("shutdown: %w", context.DeadlineExceeded), log); err != nil {
		t.Errorf("drain timeout = %v, want nil", err)
	}
	if err := tvServeError(bind, log); !errors.Is(err, bind) {
		t.Errorf("bind failure = %v, want it kept", err)
	}
	if err := tvServeError(nil, log); err != nil {
		t.Errorf("clean stop = %v, want nil", err)
	}
}

func TestTVHandler_skipsSuccessfulTVLightTrafficInTheAccessLog(t *testing.T) {
	// Given: clip answers with the status the test sets per request
	status := http.StatusOK
	clip := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	var buf bytes.Buffer
	h := tvHandler(clip, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	for _, tc := range []struct {
		method, path string
		status       int
		logged       bool
	}{
		{http.MethodPut, "/api/tv/lights/1/state", http.StatusOK, false},
		{http.MethodPut, "/api/tv/lights/1/state", http.StatusBadGateway, true},
		{http.MethodGet, "/api/tv/lights", http.StatusOK, true},
	} {
		// When
		buf.Reset()
		status = tc.status
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))

		// Then
		if got := strings.Contains(buf.String(), "http_request"); got != tc.logged {
			t.Errorf("%s %s -> %d: logged=%v, want %v", tc.method, tc.path, tc.status, got, tc.logged)
		}
	}
}
