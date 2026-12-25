package entertainment

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/trick77/ship/kit/waittest"

	"github.com/trick77/relume-tv/internal/bridgepro"
	"github.com/trick77/relume-tv/internal/huestream"
)

// fakeConn is a non-blocking net.Conn for the streamer tests: Write succeeds
// immediately (unlike net.Pipe, which is synchronous and would block sendLoop with
// no reader). onClose lets a test observe the conn being torn down.
type fakeConn struct {
	onClose func()
}

func (c *fakeConn) Read(_ []byte) (int, error)  { return 0, io.EOF }
func (c *fakeConn) Write(b []byte) (int, error) { return len(b), nil }
func (c *fakeConn) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}
func (c *fakeConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *fakeConn) RemoteAddr() net.Addr             { return &net.UDPAddr{} }
func (c *fakeConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeConn) SetWriteDeadline(time.Time) error { return nil }

// stubPro is an in-memory ProClient for the streamer tests.
type stubPro struct {
	lights   []bridgepro.Light
	services []bridgepro.EntertainmentService
	configs  []bridgepro.EntertainmentConfig
	full     *bridgepro.EntertainmentConfigFull
	fullByID map[string]*bridgepro.EntertainmentConfigFull
	created  string

	mu             sync.Mutex
	started        []string
	stopped        []string
	deleted        []string
	createdN       int
	createdMembers []bridgepro.ConfigMember
	// startBlockedUntilStop simulates a leftover-active config: StartStream is
	// rejected until StopStream has been called once.
	startBlockedUntilStop bool
}

func (s *stubPro) Lights() ([]bridgepro.Light, error) { return s.lights, nil }
func (s *stubPro) EntertainmentServices() ([]bridgepro.EntertainmentService, error) {
	return s.services, nil
}
func (s *stubPro) EntertainmentConfigs() ([]bridgepro.EntertainmentConfig, error) {
	return s.configs, nil
}
func (s *stubPro) CreateEntertainmentConfig(_ string, members []bridgepro.ConfigMember) (string, error) {
	s.mu.Lock()
	s.createdN++
	s.createdMembers = members
	s.mu.Unlock()
	return s.created, nil
}
func (s *stubPro) GetEntertainmentConfig(id string) (*bridgepro.EntertainmentConfigFull, error) {
	if f, ok := s.fullByID[id]; ok {
		return f, nil
	}
	return s.full, nil
}
func (s *stubPro) DeleteEntertainmentConfig(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleted = append(s.deleted, id)
	return nil
}
func (s *stubPro) StartStream(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.startBlockedUntilStop {
		return fmt.Errorf("configuration is already streaming")
	}
	s.started = append(s.started, id)
	return nil
}
func (s *stubPro) StopStream(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startBlockedUntilStop = false
	s.stopped = append(s.stopped, id)
	return nil
}

// testConfigID is a realistic 36-char entertainment_configuration UUID so the v2
// frame's config id round-trips through Encode/Parse without null padding.
const testConfigID = "abcdefab-1234-1234-1234-0123456789ab"

func colorLight(uuid, dev string) bridgepro.Light {
	l := bridgepro.Light{ID: uuid}
	l.Metadata.Name = "Test " + uuid
	l.Owner.RID = dev
	l.Color = &bridgepro.LightColor{}
	return l
}

// oneLightPro wires a single color light (uuid-A on device dev-A) to entertainment
// service svc-A, which the bridge places on channel 5. translate.LightsV1 assigns
// the (only) color light v1 id "1", so the expected map is {1: 5}.
func oneLightPro() *stubPro {
	svc := bridgepro.EntertainmentService{ID: "svc-A"}
	svc.Owner.RID = "dev-A"
	return &stubPro{
		lights:   []bridgepro.Light{colorLight("uuid-A", "dev-A")},
		services: []bridgepro.EntertainmentService{svc},
		created:  testConfigID,
		full:     configFull("cfg-1", 5, "svc-A"),
	}
}

// twoLightPro returns a Pro with two color lights (v1 ids 1→svc-A, 2→svc-B, by the
// slice order translate.LightsV1 assigns over). full is the read-back the stub
// returns for any GetEntertainmentConfig (build it to cover the services the test
// expects to end up in the config).
func twoLightPro(full *bridgepro.EntertainmentConfigFull) *stubPro {
	svcA := bridgepro.EntertainmentService{ID: "svc-A"}
	svcA.Owner.RID = "dev-A"
	svcB := bridgepro.EntertainmentService{ID: "svc-B"}
	svcB.Owner.RID = "dev-B"
	return &stubPro{
		lights:   []bridgepro.Light{colorLight("uuid-A", "dev-A"), colorLight("uuid-B", "dev-B")},
		services: []bridgepro.EntertainmentService{svcA, svcB},
		created:  testConfigID,
		full:     full,
	}
}

// configFull builds an entertainment_configuration read-back with one channel per
// given service rid (channel ids start at base), for the membership tests.
func configFull(id string, base int, svcRIDs ...string) *bridgepro.EntertainmentConfigFull {
	full := &bridgepro.EntertainmentConfigFull{ID: id}
	for i, rid := range svcRIDs {
		ch := bridgepro.EntChannel{ChannelID: base + i}
		ch.Members = append(ch.Members, struct {
			Service struct {
				RID   string `json:"rid"`
				RType string `json:"rtype"`
			} `json:"service"`
			Index int `json:"index"`
		}{})
		ch.Members[0].Service.RID = rid
		full.Channels = append(full.Channels, ch)
	}
	return full
}

func quietStreamer(pro ProClient, fallback FallbackSink) *ProStreamer {
	return NewProStreamer(pro, "127.0.0.1", "proapp", []byte("0123456789abcdef"), fallback,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// resolvedPro returns the streamer's current Pro client via its resolver — the same way
// run() obtains the target before calling ensureConfig in production.
func (s *ProStreamer) resolvedPro() ProClient {
	pro, _, _, _, _ := s.resolve()
	return pro
}

// TestProStreamer_ensureConfig_honorsRequestedSubset: when the TV declared a light
// subset, the created config contains only those members, not all color lights.
func TestProStreamer_ensureConfig_honorsRequestedSubset(t *testing.T) {
	// Given: two color lights, but the TV asked for only v1 id 1 (svc-A).
	pro := twoLightPro(configFull(testConfigID, 5, "svc-A"))
	s := quietStreamer(pro, nil)
	s.SetRequestedMembers([]uint16{1})

	// When
	_, remap, _, channels, err := s.ensureConfig(s.resolvedPro())

	// Then
	if err != nil {
		t.Fatalf("ensureConfig: %v", err)
	}
	if len(pro.createdMembers) != 1 || pro.createdMembers[0].ServiceRID != "svc-A" {
		t.Fatalf("createdMembers = %+v, want exactly [svc-A]", pro.createdMembers)
	}
	if channels != 1 {
		t.Fatalf("channels = %d, want 1 (only the requested subset)", channels)
	}
	if _, ok := remap[2]; ok {
		t.Fatalf("remap unexpectedly contains v1 id 2 (light outside the TV subset)")
	}
}

// TestProStreamer_ensureConfig_recreatesAllLightsConfigOnSubsetShrink: a persisted
// config covering ALL lights must be recreated (not reused) once the TV narrows to a
// subset — otherwise the Pro would keep driving the lights outside the subset. This
// guards the reuse path, where the member-loop filter alone would not apply.
func TestProStreamer_ensureConfig_recreatesAllLightsConfigOnSubsetShrink(t *testing.T) {
	// Given: an existing relume-tv config over both lights, but the TV now wants only 1.
	pro := twoLightPro(nil)
	pro.configs = []bridgepro.EntertainmentConfig{{ID: testConfigID}}
	pro.configs[0].Metadata.Name = configName
	pro.created = "cfg-new"
	pro.fullByID = map[string]*bridgepro.EntertainmentConfigFull{
		testConfigID: configFull(testConfigID, 5, "svc-A", "svc-B"), // stale: all lights
		"cfg-new":    configFull("cfg-new", 5, "svc-A"),             // recreated: subset
	}
	s := quietStreamer(pro, nil)
	s.SetRequestedMembers([]uint16{1})

	// When
	id, _, reused, channels, err := s.ensureConfig(s.resolvedPro())

	// Then
	if err != nil {
		t.Fatalf("ensureConfig: %v", err)
	}
	if reused {
		t.Fatalf("reused = true, want recreate (all-lights config does not cover the subset)")
	}
	if id != "cfg-new" || channels != 1 {
		t.Fatalf("id=%q channels=%d, want id=cfg-new channels=1", id, channels)
	}
	if !slices.Contains(pro.deleted, testConfigID) {
		t.Fatalf("stale all-lights config %s was not deleted (deleted=%v)", testConfigID, pro.deleted)
	}
}

func TestProStreamer_ensureConfig_reusesPersistedIDAndSaves(t *testing.T) {
	// Given: a persisted id pointing at a config whose NAME is not `relume-tv` (proves
	// the id-based match, not the name fallback). It covers the current light set.
	pro := oneLightPro()
	pro.configs = []bridgepro.EntertainmentConfig{{ID: testConfigID}}
	pro.configs[0].Metadata.Name = "someone-elses-name"

	var saved string
	s := quietStreamer(pro, nil)
	s.SetConfigStore(func() string { return testConfigID }, func(id string) { saved = id })

	// When
	id, _, reused, _, err := s.ensureConfig(s.resolvedPro())

	// Then: reused via the persisted id and re-saved.
	if err != nil {
		t.Fatalf("ensureConfig: %v", err)
	}
	if id != testConfigID || !reused {
		t.Fatalf("id=%q reused=%v, want reused %q", id, reused, testConfigID)
	}
	if saved != testConfigID {
		t.Fatalf("saved=%q, want %q", saved, testConfigID)
	}
	if pro.createdN != 0 {
		t.Fatalf("expected no create, got %d", pro.createdN)
	}
}

func TestProStreamer_establishStopsLeftoverActiveConfig(t *testing.T) {
	// Given: a reused relume-tv config left active=true (relume-tv restarted mid-stream),
	// so the first StartStream is rejected.
	pro := oneLightPro()
	pro.configs = []bridgepro.EntertainmentConfig{{ID: testConfigID, Status: "active"}}
	pro.configs[0].Metadata.Name = configName
	pro.startBlockedUntilStop = true

	s := quietStreamer(pro, nil)
	s.dial = func(context.Context, string, int, string, []byte) (net.Conn, error) {
		return &fakeConn{}, nil
	}

	// When
	if err := s.establish(context.Background()); err != nil {
		t.Fatalf("establish: %v", err)
	}
	s.teardown()

	// Then: it stopped the leftover-active config and then started successfully.
	pro.mu.Lock()
	defer pro.mu.Unlock()
	if len(pro.stopped) == 0 || len(pro.started) == 0 {
		t.Fatalf("expected stop-then-start: stopped=%v started=%v", pro.stopped, pro.started)
	}
}

// TestProStreamer_resolvesProTargetLive verifies the streamer reads its Pro target from
// the resolver on each establish, so a pairing that completes AFTER construction (C-1) and
// a host that differs from any construction-time snapshot (C-2) both take effect on the
// next stream — without rebuilding the streamer.
func TestProStreamer_resolvesProTargetLive(t *testing.T) {
	var mu sync.Mutex
	var pro ProClient // nil until "paired"
	var host string
	s := NewProStreamer(nil, "", "", nil,
		func(string, map[string]any) {}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var fallbackHits atomic.Int32
	s.fallback = func(string, map[string]any) { fallbackHits.Add(1) }
	s.SetProResolver(func() (ProClient, string, string, []byte, bool) {
		mu.Lock()
		defer mu.Unlock()
		if pro == nil {
			return nil, "", "", nil, false
		}
		return pro, host, "proapp", []byte("0123456789abcdef"), true
	})
	var dialedHost atomic.Value // string
	s.dial = func(_ context.Context, h string, _ int, _ string, _ []byte) (net.Conn, error) {
		dialedHost.Store(h)
		return &fakeConn{}, nil
	}

	// 1) No pairing yet: Start stays on REST and a frame forwards via the fallback.
	s.Start("tv")
	if s.Path() != "rest" {
		t.Fatalf("path = %q before pairing, want rest", s.Path())
	}
	s.Push("tv", &huestream.Frame{ColorSpace: huestream.ColorSpaceXY,
		Channels: []huestream.Channel{{ID: 1, A: 0x4000, B: 0x6000, C: 0x8000}}})
	if fallbackHits.Load() == 0 {
		t.Fatal("frame before pairing was not forwarded via the REST fallback")
	}
	s.Stop("tv")

	// 2) Pairing completes at a specific host — the NEXT stream must engage DTLS there.
	mu.Lock()
	pro = oneLightPro()
	host = "10.0.0.42"
	mu.Unlock()

	s.Start("tv")
	defer s.Stop("tv")
	waittest.For(t, "dtls path after pairing (resolver engages DTLS)", func() bool { return s.Path() == "dtls" })
	if got, _ := dialedHost.Load().(string); got != "10.0.0.42" {
		t.Fatalf("dialed host = %q, want 10.0.0.42 (the live-resolved target, not a construction snapshot)", got)
	}
}

// TestProStreamer_reconnectStress runs Start→Push→Stop back to back (the fast
// TV-reconnect pattern) and proves PROBLEM 1: an old run must not write s.st.conn
// after Stop tore it down, orphaning a DTLS conn that nothing closes.
//
// The fake dial blocks on the run ctx and only then returns a LIVE conn — modelling
// a handshake that completes right as Stop fires, so establish writes s.st.conn late
// (the H1 window). Each iteration joins on done after Stop, so:
//   - with the join: Stop already waited; teardown ran after run exited → conn closed
//     → live==0; the extra join returns instantly.
//   - without the join: Stop returns early, our join then waits for the late
//     successful write + run exit, exposing the orphaned (never-closed) conn → live>0.
//
// live counts open fake conns deterministically (no -race needed: H1 is a logical
// leak, not a data race; the conn counter is the detector). -race additionally
// polices the new s.done field.
func TestProStreamer_reconnectStress(t *testing.T) {
	pro := oneLightPro()
	var live atomic.Int32 // open fake conns; must be 0 once each run has exited
	s := quietStreamer(pro, nil)
	s.dial = func(ctx context.Context, _ string, _ int, _ string, _ []byte) (net.Conn, error) {
		c := &fakeConn{onClose: func() { live.Add(-1) }}
		<-ctx.Done() // complete the "handshake" exactly when Stop cancels
		live.Add(1)
		return c, nil // a late SUCCESSFUL conn — establish writes it into s.st
	}

	for i := 0; i < 3; i++ {
		s.Start("tv")
		s.Push("tv", &huestream.Frame{
			ColorSpace: huestream.ColorSpaceXY,
			Channels:   []huestream.Channel{{ID: 1, A: 0x4000, B: 0x6000, C: 0x8000}},
		})
		s.mu.Lock()
		done := s.done
		s.mu.Unlock()
		s.Stop("tv")
		if done != nil {
			<-done // synchronize on the run goroutine's actual exit
		}
		if n := live.Load(); n != 0 {
			t.Fatalf("iteration %d: %d conn(s) left open after run exited — orphaned by a late establish write (PROBLEM 1)", i, n)
		}
	}

	// After the final Stop joined run + tore down: idle, no live conn on s.st.
	s.st.mu.Lock()
	conn := s.st.conn
	path := s.st.path
	s.st.mu.Unlock()
	if conn != nil {
		t.Fatalf("s.st.conn = %v, want nil after final Stop", conn)
	}
	if path != "rest" {
		t.Fatalf("s.st.path = %q, want rest after final Stop", path)
	}
	if s.Path() != "rest" {
		t.Fatalf("Path() = %q, want rest", s.Path())
	}
}

// brokenConn takes the handshake and fails every write, like a Pro that accepts the
// stream and drops it again at once.
type brokenConn struct{ fakeConn }

func (c *brokenConn) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// A stream that dies on its first frame is re-established on a growing pause, not
// in a tight loop of start, handshake and stop against the Pro. Virtual time: the
// 20 s below take no wall time.
func TestProStreamer_backsOffWhenTheStreamKeepsDying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		s := quietStreamer(oneLightPro(), nil)
		s.dial = func(context.Context, string, int, string, []byte) (net.Conn, error) {
			dials.Add(1)
			return &brokenConn{}, nil
		}
		frame := &huestream.Frame{
			ColorSpace: huestream.ColorSpaceXY,
			Channels:   []huestream.Channel{{ID: 1, A: 0x4000, B: 0x6000, C: 0x8000}},
		}

		s.Start("tv")
		// The TV keeps streaming at 25 Hz, so every new stream has a frame to send
		// (and to fail on) within a tick.
		for range 20 * 25 {
			s.Push("tv", frame)
			time.Sleep(40 * time.Millisecond)
		}
		s.Stop("tv")

		// Pauses of 1, 2, 4 and 8 s fit into 20 s: five attempts. Without the pause
		// there is one per send tick, hundreds.
		if got := dials.Load(); got < 3 || got > 6 {
			t.Fatalf("%d DTLS dials in 20 s of a stream that dies at once; want about 5 (backoff)", got)
		}
	})
}

// A stream that held for a while and then drops is re-established after the
// shortest pause, whatever the backoff had grown to before.
func TestProStreamer_longLivedStreamReconnectsQuickly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		var healthy atomic.Bool
		s := quietStreamer(oneLightPro(), nil)
		s.dial = func(context.Context, string, int, string, []byte) (net.Conn, error) {
			dials.Add(1)
			return &flakyConn{ok: &healthy}, nil
		}
		frame := &huestream.Frame{
			ColorSpace: huestream.ColorSpaceXY,
			Channels:   []huestream.Channel{{ID: 1, A: 0x4000, B: 0x6000, C: 0x8000}},
		}
		stream := func(d time.Duration) {
			for range int(d / (40 * time.Millisecond)) {
				s.Push("tv", frame)
				time.Sleep(40 * time.Millisecond)
			}
		}

		s.Start("tv")
		stream(10 * time.Second) // dying streams grow the backoff to 8 s
		healthy.Store(true)
		stream(60 * time.Second) // the next attempt holds, well past stableStream
		before := dials.Load()
		healthy.Store(false) // it drops
		stream(1500 * time.Millisecond)
		got := dials.Load() - before
		s.Stop("tv")

		if got != 1 {
			t.Fatalf("%d dials within 1.5 s of losing a long-lived stream; want 1 (the 1 s pause)", got)
		}
	})
}

// The DTLS path reports the lights it drives, refreshed per rollup and not per frame,
// and only those the TV streams: light 2 is in the Pro config but never gets a colour.
func TestProStreamer_reportsTheLightsItDrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var reports [][]string
		s := quietStreamer(twoLightPro(configFull(testConfigID, 5, "svc-A", "svc-B")), nil)
		s.OnDriven = func(lightUUIDs []string) {
			mu.Lock()
			reports = append(reports, lightUUIDs)
			mu.Unlock()
		}
		s.dial = func(context.Context, string, int, string, []byte) (net.Conn, error) {
			return &fakeConn{}, nil
		}

		s.Start("tv")
		for range 12 * 25 { // 12 s at 25 Hz
			s.Push("tv", &huestream.Frame{
				ColorSpace: huestream.ColorSpaceXY,
				Channels:   []huestream.Channel{{ID: 1, A: 0x4000, B: 0x6000, C: 0x8000}},
			})
			time.Sleep(40 * time.Millisecond)
		}
		s.Stop("tv")

		// First frame, the rollups at 5 and 10 s, the end of the stream.
		if len(reports) != 4 {
			t.Fatalf("%d reports in 12 s of streaming, want 4: %v", len(reports), reports)
		}
		for _, r := range reports {
			if !slices.Equal(r, []string{"uuid-A"}) {
				t.Fatalf("reported %v, want only the streamed light [uuid-A]", r)
			}
		}
	})
}

// A bulb added on the Pro mid-stream shifts the positional v1 ids: 1 then names the
// new bulb. The stream still drives the light it started with, so that one is reported,
// or the turn-off would hit a lamp the TV never drove.
func TestProStreamer_reportsTheSameLightsAfterABulbIsAdded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pro := oneLightPro()
		var last []string
		reports := 0
		s := quietStreamer(pro, nil)
		s.OnDriven = func(lightUUIDs []string) { last = lightUUIDs; reports++ }
		s.dial = func(context.Context, string, int, string, []byte) (net.Conn, error) {
			return &fakeConn{}, nil
		}
		s.Start("tv")
		synctest.Wait() // established, waiting for the first frame

		pro.lights = append([]bridgepro.Light{colorLight("uuid-0", "dev-0")}, pro.lights...)
		s.Push("tv", &huestream.Frame{
			ColorSpace: huestream.ColorSpaceXY,
			Channels:   []huestream.Channel{{ID: 1, A: 0x4000, B: 0x6000, C: 0x8000}},
		})
		time.Sleep(6 * time.Second) // the first frame and one rollup
		s.Stop("tv")

		if reports < 2 || !slices.Equal(last, []string{"uuid-A"}) {
			t.Fatalf("%d reports, last %v; want at least 2 naming [uuid-A]", reports, last)
		}
	})
}

// slowStopPro holds the stop request until release is closed.
type slowStopPro struct {
	*stubPro
	stopping, release chan struct{}
}

func (p *slowStopPro) StopStream(id string) error {
	close(p.stopping)
	<-p.release
	return p.stubPro.StopStream(id)
}

// A lights-off over REST must wait for the Pro to have stopped the area, not just for
// the streamer to have left the DTLS path.
func TestProStreamer_areaActiveUntilTheStopReturned(t *testing.T) {
	pro := &slowStopPro{stubPro: oneLightPro(), stopping: make(chan struct{}), release: make(chan struct{})}
	s := quietStreamer(pro, nil)
	s.dial = func(context.Context, string, int, string, []byte) (net.Conn, error) {
		return &fakeConn{}, nil
	}
	if s.AreaActive() {
		t.Fatal("area active before any stream")
	}
	s.Start("tv")
	waittest.For(t, "DTLS path up", func() bool { return s.Path() == "dtls" })

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.Stop("tv")
	}()
	waittest.Done(t, "stop request", pro.stopping)
	if s.Path() != "rest" || !s.AreaActive() {
		t.Errorf("while the Pro is stopping: path = %q, area active = %v; want rest, true", s.Path(), s.AreaActive())
	}
	close(pro.release)
	waittest.Done(t, "Stop", stopped)
	if s.AreaActive() {
		t.Fatal("area still active after Stop")
	}
}

// On shutdown the receiver's Stop and the shutdown path's own Stop overlap: the
// second must not return, and let the lights-off run, while the first still waits
// for the Pro.
func TestProStreamer_secondStopWaitsForTheFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pro := &slowStopPro{stubPro: oneLightPro(), stopping: make(chan struct{}), release: make(chan struct{})}
		s := quietStreamer(pro, nil)
		s.dial = func(context.Context, string, int, string, []byte) (net.Conn, error) {
			return &fakeConn{}, nil
		}
		s.Start("tv")
		synctest.Wait()

		go s.Stop("tv")
		<-pro.stopping
		var returned atomic.Bool
		go func() {
			s.Stop("shutdown")
			returned.Store(true)
		}()
		synctest.Wait()
		if returned.Load() {
			t.Error("second Stop returned while the Pro was still stopping the area")
		}
		close(pro.release)
		synctest.Wait()
		if !returned.Load() {
			t.Error("second Stop did not return after the first finished")
		}
	})
}

// flakyConn writes fine while *ok is set and fails otherwise.
type flakyConn struct {
	fakeConn
	ok *atomic.Bool
}

func (c *flakyConn) Write(b []byte) (int, error) {
	if c.ok.Load() {
		return len(b), nil
	}
	return 0, io.ErrClosedPipe
}

// TestProStreamer_stopCancelsInFlightDial proves PROBLEM 2: a Stop during the DTLS
// handshake cancels the in-flight dial via the run ctx and returns promptly (it does
// not block on the 10s cap), and the run goroutine has fully exited (done closed).
func TestProStreamer_stopCancelsInFlightDial(t *testing.T) {
	pro := oneLightPro()
	dialing := make(chan struct{})
	s := quietStreamer(pro, nil)
	s.dial = func(ctx context.Context, _ string, _ int, _ string, _ []byte) (net.Conn, error) {
		close(dialing)
		<-ctx.Done() // block until the run ctx is cancelled by Stop
		return nil, ctx.Err()
	}

	s.Start("tv")
	<-dialing // ensure the dial is in flight

	// Capture done so we can assert the run goroutine fully exited after Stop.
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		t.Fatal("expected a live run goroutine (done != nil) while dialing")
	}

	stopReturned := make(chan struct{})
	go func() { s.Stop("tv"); close(stopReturned) }()

	waittest.Done(t, "Stop returns with the in-flight dial cancelled by the run ctx", stopReturned)

	select {
	case <-done:
	default:
		t.Fatal("run goroutine did not exit (done not closed) after Stop returned")
	}
}

// TestProStreamer_dtlsLoopback drives the full Phase C path against a real DTLS
// Receiver standing in for the Pro: Start → ensure config → start stream → dial DTLS
// → send loop. A pushed TV frame for v1 light 1 must arrive re-encoded as a v2 frame
// on the bridge-assigned channel 5 (the remap comes from the config read-back, not
// 0..N-1).
func TestProStreamer_dtlsLoopback(t *testing.T) {
	port := freeUDPPort(t)
	const appKey = "proapp"
	clientKey := []byte("0123456789abcdef")

	frames := make(chan *huestream.Frame, 16)
	recv := &Receiver{
		bindIP: "127.0.0.1",
		Port:   port,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		lookup: func(id string) ([]byte, bool) {
			if id == appKey {
				return clientKey, true
			}
			return nil, false
		},
		OnFrame: func(_ string, f *huestream.Frame) { frames <- f },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- recv.Run(ctx) }()

	// Wait until the receiver completes a DTLS-PSK handshake (dialPro handshakes).
	waitDTLSReady(t, runErr, func(hctx context.Context) error {
		c, err := dialPro(hctx, "127.0.0.1", port, appKey, clientKey)
		if err == nil {
			_ = c.Close()
		}
		return err
	})

	pro := oneLightPro()
	s := quietStreamer(pro, nil)
	s.port = port

	s.Start("tv")
	defer s.Stop("tv")

	// Keep pushing until the frame arrives: a re-establish resets the latest colours,
	// so one push could be lost. Push does nothing useful before the DTLS path is up.
	push := func() {
		s.Push("tv", &huestream.Frame{
			ColorSpace: huestream.ColorSpaceXY,
			Channels:   []huestream.Channel{{ID: 1, A: 0x4000, B: 0x6000, C: 0x8000}},
		})
	}
	guard := waittest.Context(t)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case f := <-frames:
			if f.Major == 2 && len(f.Channels) == 1 && f.Channels[0].ID == 5 {
				if f.Channels[0].A != 0x4000 || f.Channels[0].B != 0x6000 || f.Channels[0].C != 0x8000 {
					t.Fatalf("colour not passed through: %+v", f.Channels[0])
				}
				if f.ConfigID != testConfigID {
					t.Fatalf("config id = %q", f.ConfigID)
				}
				pro.mu.Lock()
				created := pro.createdN
				pro.mu.Unlock()
				if created != 1 {
					t.Fatalf("createdN = %d, want 1 (fresh config, no existing one to reuse)", created)
				}
				return // success
			}
		case <-tick.C:
			push()
		case <-guard.Done():
			t.Fatal("v2 frame on channel 5: not reached")
		}
	}
}

// TestSmoothToward_convergesMonotonically proves the per-tick smoothing eases a hard
// jump toward the target without overshooting and reaches it exactly in finite steps —
// the core property that turns a verbatim scene cut into a fast fade.
func TestSmoothToward_convergesMonotonically(t *testing.T) {
	cur := huestream.Channel{ID: 3, A: 0, B: 0, C: 0}
	target := huestream.Channel{ID: 3, A: 0xFFFF, B: 0x8000, C: 0x4000}

	prev := cur
	reached := false
	for i := 0; i < 200; i++ {
		next := smoothToward(prev, target, defaultSmoothAlpha)
		// Never overshoot: each component stays within [prev, target].
		if next.A < prev.A || next.A > target.A ||
			next.B < prev.B || next.B > target.B ||
			next.C < prev.C || next.C > target.C {
			t.Fatalf("step %d overshot: prev=%v next=%v target=%v", i, prev, next, target)
		}
		if next == target {
			reached = true
			break
		}
		// Must make progress on the largest component while still far away.
		if next == prev {
			t.Fatalf("step %d stalled before reaching target: %v (target %v)", i, next, target)
		}
		prev = next
	}
	if !reached {
		t.Fatalf("did not reach target within 200 ticks, stuck at %v (target %v)", prev, target)
	}
}

// TestSetSmoothTau_changesEasingRate proves the configured tau actually drives the
// easing observed on the send path: a never-seen channel snaps to its first value (no
// fade up from black), a larger tau then eases a hard cut slower, and tau = 0 forwards
// it verbatim in a single tick.
func TestSetSmoothTau_changesEasingRate(t *testing.T) {
	start := huestream.Channel{ID: 7, A: 100, B: 200, C: 300}
	firstEasedA := func(tau time.Duration) uint16 {
		s := &ProStreamer{}
		s.SetSmoothTau(tau)
		s.st.colorSpace = huestream.ColorSpaceXY
		s.st.latest = map[uint8]huestream.Channel{7: start}
		if f := s.buildFrameLocked(); f == nil || len(f.Channels) != 1 || f.Channels[0] != start {
			t.Fatalf("tau=%v: first frame should snap to latest %v, got %v", tau, start, f)
		}
		s.st.latest[7] = huestream.Channel{ID: 7, A: 50000, B: 200, C: 300} // hard cut
		return s.buildFrameLocked().Channels[0].A
	}
	slow := firstEasedA(80 * time.Millisecond)
	fast := firstEasedA(20 * time.Millisecond)
	if slow <= 100 || slow >= 50000 {
		t.Fatalf("eased A should land strictly between 100 and 50000, got %d", slow)
	}
	if slow >= fast {
		t.Fatalf("larger tau should ease slower: slow=%d fast=%d", slow, fast)
	}
	if off := firstEasedA(0); off != 50000 {
		t.Fatalf("tau=0 should forward verbatim: got A=%d want 50000", off)
	}
}

// TestAccumSendJumps_smoothedStreamHasSmallerJumps proves the send-path stat the rig
// uses for verification: a verbatim hard cut yields a large col jump, but the smoothed
// stream's largest per-tick jump stays well below it.
func TestAccumSendJumps_smoothedStreamHasSmallerJumps(t *testing.T) {
	const inputJump = 50000 - 100 // the TV's verbatim A jump
	s := &ProStreamer{}
	s.st.colorSpace = huestream.ColorSpaceXY
	s.st.latest = map[uint8]huestream.Channel{7: {ID: 7, A: 100, B: 200, C: 65535}}
	first := s.buildFrameLocked() // snaps to start

	s.st.latest[7] = huestream.Channel{ID: 7, A: 50000, B: 200, C: 65535} // hard cut
	var briJump, colJump uint32
	prev := first
	for i := 0; i < 5; i++ { // a handful of 20 ms ticks following the cut
		cur := s.buildFrameLocked()
		accumSendJumps(prev, cur, &briJump, &colJump)
		prev = cur
	}
	if colJump == 0 {
		t.Fatal("expected some colour movement on the sent stream")
	}
	if colJump >= inputJump {
		t.Fatalf("smoothed stream jump %d should be below verbatim input jump %d", colJump, inputJump)
	}
}

// TestMedianFilter_dropsSpikeThroughPipeline drives the filter → easing pipeline
// (median enabled, tau off so the sent value equals the target): a single-frame spike
// never reaches the lamps and is counted, while a sustained step survives within ~1
// frame (the irreducible one-sample delay).
func TestMedianFilter_dropsSpikeThroughPipeline(t *testing.T) {
	s := &ProStreamer{}
	s.SetMedianFilter(3, 8000)
	s.SetSmoothTau(0) // easing off: sent == filtered target, so we observe the median directly
	s.st.colorSpace = huestream.ColorSpaceXY
	s.st.latest = map[uint8]huestream.Channel{}
	const ch = uint8(7)
	send := func(a uint16) uint16 {
		s.st.latest[ch] = s.medianFilterLocked(ch, huestream.Channel{ID: uint16(ch), A: a})
		return s.buildFrameLocked().Channels[0].A
	}
	send(1000)
	send(1000)
	if got := send(50000); got == 50000 { // crass 1-frame spike
		t.Fatalf("the median must drop the spike, got A=%d", got)
	}
	if s.st.spikesSuppressed == 0 {
		t.Fatal("the suppressed spike must be counted")
	}
	if got := send(1000); got != 1000 { // spike reverts
		t.Fatalf("after the spike reverts, output must be the 1000 baseline, got %d", got)
	}

	// Sustained step: flush the spike out of the window, then cut hard to 50000.
	send(1000)
	send(50000)                           // frame 1 of the cut: median still 1000 → held
	if got := send(50000); got != 50000 { // frame 2: median now 50000 → passes
		t.Fatalf("a sustained step must pass within ~1 frame, got %d", got)
	}
}
