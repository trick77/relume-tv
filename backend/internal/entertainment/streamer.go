package entertainment

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/pion/dtls/v3"
	"github.com/trick77/relume-tv/internal/bridgepro"
	"github.com/trick77/relume-tv/internal/config"
	"github.com/trick77/relume-tv/internal/huestream"
	"github.com/trick77/relume-tv/internal/netutil"
	"github.com/trick77/relume-tv/internal/translate"

	"github.com/trick77/ship/kit/logging"
	"github.com/trick77/ship/kit/run"
)

// configName is the metadata.name relume-tv uses for its own entertainment
// configuration on the Pro, so it can find and reuse it across restarts.
const configName = "relume-tv"

// sendInterval is the steady rate at which relume-tv re-sends the latest frame to the
// Pro. A continuous send keeps the Pro from auto-stopping the area when the TV's
// content is momentarily static.
const sendInterval = 20 * time.Millisecond // 50 Hz

// DefaultSmoothTau is the default exponential-smoothing time constant on the DTLS send
// path (the -entertainment-smooth-tau flag's default). The TV sends hard scene cuts
// (verified: bri/colour jumps of thousands of 16-bit units within one ~40 ms frame, no
// black flashes or drops) which, forwarded verbatim, read as a flicker. Each per-channel
// colour eases toward the latest TV frame with this time constant so a cut reaches the
// lamps as a fast fade. Kept to ~one TV-frame interval so the lag stays within the budget
// the DTLS path buys (M4). The effective value is per-streamer (SetSmoothTau).
const DefaultSmoothTau = 40 * time.Millisecond

// snapColorDelta is the per-component distance (of 65535) within which current snaps to
// target instead of easing. Two jobs: it terminates the geometric tail (with integer
// rounding a sub-1 step would round to 0 and never converge) and skips streaming
// imperceptible micro-steps once within ~0.4% of the target.
const snapColorDelta = 256

// defaultSmoothAlpha is the per-tick EMA weight for DefaultSmoothTau. It is also the
// fallback used by a streamer whose tau was never set (zero-value instances in tests).
var defaultSmoothAlpha = alphaForTau(DefaultSmoothTau)

// alphaForTau derives the per-tick EMA weight from a smoothing time constant:
// alpha = 1 - exp(-dt/tau), with dt = sendInterval. A tau <= 0 disables smoothing
// (alpha = 1, so frames are forwarded verbatim).
func alphaForTau(tau time.Duration) float64 {
	if tau <= 0 {
		return 1
	}
	return 1 - math.Exp(-float64(sendInterval)/float64(tau))
}

// smoothComponent eases one 16-bit colour component from cur toward tgt by alpha,
// snapping to tgt once within snapColorDelta (see snapColorDelta).
func smoothComponent(cur, tgt uint16, alpha float64) uint16 {
	d := int(tgt) - int(cur)
	if d <= snapColorDelta && d >= -snapColorDelta {
		return tgt
	}
	// G115: alpha comes only from alphaForTau, which returns 1-exp(-x) and is
	// therefore in (0,1], so the result stays between cur and tgt. Both are
	// uint16, so it cannot leave the range.
	return uint16(int(cur) + int(math.Round(alpha*float64(d)))) //nolint:gosec // G115
}

// smoothToward eases current toward target on all three colour components (A/B/C —
// x/y/bri in XY, r/g/b in RGB) by alpha, preserving target's channel ID. See
// DefaultSmoothTau for why.
func smoothToward(current, target huestream.Channel, alpha float64) huestream.Channel {
	return huestream.Channel{
		ID: target.ID,
		A:  smoothComponent(current.A, target.A, alpha),
		B:  smoothComponent(current.B, target.B, alpha),
		C:  smoothComponent(current.C, target.C, alpha),
	}
}

// DefaultMedianThreshold is the default per-component "crass" magnitude (of 65535) for
// the gated median filter — the -entertainment-median-threshold flag's default. A
// change smaller than this passes through verbatim; only jumps above it are candidates
// for suppression. ~12% of full scale: large enough to leave normal content untouched,
// small enough to catch a hard flicker spike. Effective only when the median window is
// enabled; tune against the receiver's bri_max_jump/col_max_jump stats.
const DefaultMedianThreshold = 8000

// medianComponent returns the median of up to a few 16-bit samples (the median window
// is tiny, so a copy+sort is cheapest and clearest). An empty slice returns 0.
func medianComponent(samples []uint16) uint16 {
	if len(samples) == 0 {
		return 0
	}
	s := append([]uint16(nil), samples...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

// gatedMedian is the impulse-rejection (switching-median) filter: for each colour
// component it takes the median of the recent history and, ONLY if the newest sample
// deviates from that median by more than threshold, replaces it with the median;
// otherwise the newest value passes through verbatim. This drops crass transient spikes
// (flicker) while leaving normal/smoothly-varying content untouched and lag-free — the
// deliberate contrast with the EMA easing, which trails all content (see DefaultSmoothTau).
// history must already include newest (the current sample is part of its own window).
// suppressed is true when any component was replaced, for the "spikes suppressed" stat.
func gatedMedian(history []huestream.Channel, newest huestream.Channel, threshold uint16) (out huestream.Channel, suppressed bool) {
	// pick eases one component: it returns the median when cur deviates from it by more
	// than threshold (dropped=true), else cur verbatim. Returning the flag rather than
	// mutating a closure var keeps the OR of the three components explicit and free of
	// evaluation-order assumptions in the struct literal below.
	pick := func(sel func(huestream.Channel) uint16, cur uint16) (uint16, bool) {
		samples := make([]uint16, len(history))
		for i, h := range history {
			samples[i] = sel(h)
		}
		med := medianComponent(samples)
		if d := int(cur) - int(med); d > int(threshold) || d < -int(threshold) {
			return med, true
		}
		return cur, false
	}
	a, da := pick(func(c huestream.Channel) uint16 { return c.A }, newest.A)
	b, db := pick(func(c huestream.Channel) uint16 { return c.B }, newest.B)
	c, dc := pick(func(c huestream.Channel) uint16 { return c.C }, newest.C)
	return huestream.Channel{ID: newest.ID, A: a, B: b, C: c}, da || db || dc
}

// ProClient is the subset of *bridgepro.Client the streamer needs (an interface so
// the state machine can be unit-tested without a real Pro).
type ProClient interface {
	Lights() ([]bridgepro.Light, error)
	EntertainmentServices() ([]bridgepro.EntertainmentService, error)
	EntertainmentConfigs() ([]bridgepro.EntertainmentConfig, error)
	CreateEntertainmentConfig(name string, members []bridgepro.ConfigMember) (string, error)
	GetEntertainmentConfig(id string) (*bridgepro.EntertainmentConfigFull, error)
	DeleteEntertainmentConfig(id string) error
	StartStream(id string) error
	StopStream(id string) error
}

// FallbackSink forwards one light's v1 state via the REST path (clipv1.ForwardLight)
// when the DTLS stream to the Pro is unavailable (Phase B behaviour).
type FallbackSink func(v1id string, state map[string]any)

// ProStreamer owns relume-tv's own entertainment stream to the Hue Bridge Pro. On a TV
// stream (OnStreamStart) it ensures+starts a relume-tv entertainment_configuration,
// dials a DTLS-PSK client to the Pro and re-encodes the decoded TV frames as
// HueStream v2 at a steady rate. If anything fails it falls back to the REST sink
// (Phase B) so the lights still follow — DTLS and REST are mutually exclusive.
type ProStreamer struct {
	// resolve returns the current Pro target (read at the top of each establish attempt
	// and in Start), so a pairing completed by autoPairPro or an IP change followed by
	// proWatcher — both of which persist via config.SetPro — takes effect on the next
	// stream WITHOUT reconstructing the streamer (the snapshot-at-construction was the
	// stale-host bug). ok=false means no usable pairing yet → the REST fallback. Defaults
	// to a static resolver over the construction-time target (NewProStreamer); main wires
	// the live config-backed one via SetProResolver.
	resolve  func() (pro ProClient, host, appKey string, clientKey []byte, ok bool)
	fallback FallbackSink
	log      *slog.Logger

	// OnColor, if set, is called once per DTLS-passthrough frame with a map of v1
	// light id → v1 state ({on,bri,xy}), so the web UI can show the live streamed
	// colour (and mark the light driven). Batched per frame to take one lock on the
	// hot path. The REST fallback path is covered by the provider's OnColor via the
	// fallback sink. Wired by main.
	OnColor func(states map[string]map[string]any)

	// OnSend, if set, is called once per frame successfully written to the Pro over
	// DTLS (the 50 Hz sendLoop). Lets the web UI show the live relume-tv→Pro send rate,
	// the upsampled counterpart to the TV→relume-tv input rate. Wired by main.
	OnSend func()

	// OnWindowStats, if set, is called once per 5s rollup with the largest brightness
	// and colour jump on the *sent* (smoothed) stream over that window, plus the number
	// of spikes the gated median filter suppressed in that window (0 when the filter is
	// off). Paired with the receiver's input-side jumps, the web UI shows how much the
	// easing cut the jitter and how many crass spikes the median dropped.
	OnWindowStats func(briJump, colJump, spikesSuppressed uint32)

	// OnDriven, if set, is called with the Pro UUIDs of the lights the DTLS stream
	// drives: on the first frame sent to the Pro, then once per 5s rollup and at the
	// stream's end while frames go out. It is what tells the restart/idle turn-off about
	// these lights, as no REST write reports them. Not per frame: the send path is 50 Hz.
	OnDriven func(lightUUIDs []string)

	// port overrides the Pro DTLS port (default 2100); for tests.
	port int
	// dial is the DTLS dialer seam (default dialPro); for tests. The ctx is the run
	// ctx so a Stop cancels an in-flight handshake (not just the 10s cap).
	dial func(ctx context.Context, host string, port int, identity string, psk []byte) (net.Conn, error)

	// loadCfgID / saveCfgID persist the resolved relume-tv config id across restarts
	// (Phase D). Optional; nil keeps the streamer purely in-memory. Wired in main.go
	// to config.LoadEntConfigID / SaveEntConfigID. saveCfgID("") clears a stale id.
	loadCfgID func() string
	saveCfgID func(string)

	// smoothAlpha is the per-tick EMA weight for the easing on the DTLS send path,
	// derived from the configured tau (SetSmoothTau). Set once before Start and read on
	// the 50 Hz send path (buildFrameLocked) with no further writes, so it needs no lock.
	// Zero means unset (zero-value test instances), handled by alpha().
	smoothAlpha float64

	// medianWindow / medianThreshold configure the gated median spike filter that runs
	// on the target BEFORE the EMA easing (see gatedMedian). medianWindow <= 1 disables
	// it (the default; frames reach st.latest verbatim, exactly as before the filter
	// existed). Set once before Start via SetMedianFilter and read on the ~25 Hz Push
	// path under st.mu.
	medianWindow    int
	medianThreshold uint16

	mu      sync.Mutex
	cancel  context.CancelFunc
	running bool
	// done is closed by the run goroutine when it returns; Stop waits on it after
	// cancelling so Start/Stop are strictly serial (the old run has fully exited
	// before teardown). nil when no run goroutine is live (Start returned early).
	done chan struct{}
	// stopping holds one token while a Stop runs.
	stopping chan struct{}

	st state
}

// SetConfigStore wires optional persistence of the resolved relume-tv config id (Phase
// D), so the streamer reuses its entertainment_configuration across restarts instead
// of re-finding it. load returns the persisted id (empty if none); save persists it
// (an empty id clears it). Call before Start.
func (s *ProStreamer) SetConfigStore(load func() string, save func(string)) {
	s.loadCfgID = load
	s.saveCfgID = save
}

// state is the runtime stream state, guarded by its own mutex so Push (hot path,
// ~25 Hz from the receiver) never blocks on establishment.
type state struct {
	mu         sync.Mutex
	conn       net.Conn
	pro        ProClient // the client that started the live stream; teardown stops it on this exact target
	configID   string
	colorSpace uint8
	remap      map[uint16]proChannel       // TV v1 light id → Pro channel
	latest     map[uint8]huestream.Channel // Pro channel id → latest TV colour (smoothing target)
	current    map[uint8]huestream.Channel // Pro channel id → eased colour actually streamed
	// history is the recent raw-target ring per Pro channel (newest last, capped at
	// medianWindow) for the gated median filter. Only populated when the filter is
	// enabled. spikesSuppressed counts gate firings since the last 5s rollup.
	history          map[uint8][]huestream.Channel
	spikesSuppressed uint32
	seq              uint8
	path             string // "dtls" | "rest"
	areaActive       bool   // see AreaActive
	// cachedConfigID is the relume-tv config id resolved earlier this process, so repeat
	// establish calls (stream re-connects, backoff retries) skip the list+match
	// round-trips. Guarded by st.mu: cheap and still correct now that Stop joins the
	// run goroutine (only one run touches it at a time) — the guard also covers the
	// Path/Push readers on other goroutines.
	cachedConfigID string
	// requested is the TV's entertainment-group light subset (v1 ids) as set by
	// SetRequestedMembers from the clipv1 group create/update. nil means no subset is
	// known yet, so ensureConfig (and Push's REST fallback) fall back to all
	// color-capable lights — the defensive default so the lights never all go dark.
	requested map[uint16]bool
}

// NewProStreamer builds a streamer. clientKey is the Pro DTLS PSK (already
// hex-decoded); an empty key means DTLS is impossible and the streamer stays on the
// REST fallback permanently (with a one-time warning).
func NewProStreamer(pro ProClient, host, appKey string, clientKey []byte, fallback FallbackSink, log *slog.Logger) *ProStreamer {
	s := &ProStreamer{
		fallback: fallback, log: log,
		dial:        dialPro,
		smoothAlpha: defaultSmoothAlpha,
		stopping:    make(chan struct{}, 1),
	}
	// Default static resolver over the construction-time target — used by tests and any
	// caller that does not wire a live resolver. A non-empty clientKey means DTLS is
	// possible.
	s.resolve = func() (ProClient, string, string, []byte, bool) {
		return pro, host, appKey, clientKey, pro != nil && len(clientKey) > 0
	}
	return s
}

// SetProResolver wires a live resolver for the Pro target, read at the top of each
// establish attempt (and in Start), so a pairing or IP change picked up by the
// background paths (autoPairPro / proWatcher, via config.SetPro) takes effect on the
// next stream. ok=false → no usable pairing yet → REST fallback. Call before Start.
func (s *ProStreamer) SetProResolver(fn func() (pro ProClient, host, appKey string, clientKey []byte, ok bool)) {
	s.resolve = fn
}

// SetSmoothTau sets the DTLS-path easing time constant (see DefaultSmoothTau). A tau
// <= 0 disables smoothing (frames are forwarded verbatim). Call before Start; the
// resolved per-tick weight is read on the 50 Hz send path with no further writes.
func (s *ProStreamer) SetSmoothTau(tau time.Duration) {
	s.smoothAlpha = alphaForTau(tau)
}

// SetMedianFilter configures the gated median spike filter on the DTLS send path (see
// gatedMedian). window <= 1 disables it (frames forwarded verbatim to the easing stage,
// the default). window is the number of recent target frames the per-component median
// is taken over (3 catches single-frame spikes; 5 catches two-frame ones). threshold is
// the per-component "crass" magnitude below which a change always passes through. Call
// before Start; read on the Push path under st.mu. Independent of and composable with
// SetSmoothTau — run the median alone by also setting tau to 0.
//
// An even window is rounded up to the next odd value: with an even window the median
// picks the upper of the two middle samples, so a normal frame right after a spike
// would take the spike as its median and be replaced BY it — propagating the spike, the
// opposite of the intent. Odd windows have an unambiguous middle and avoid this.
func (s *ProStreamer) SetMedianFilter(window int, threshold uint16) {
	if window > 1 && window%2 == 0 {
		window++
	}
	s.medianWindow = window
	s.medianThreshold = threshold
}

// alpha returns the per-tick easing weight, falling back to the default for a
// zero-value streamer whose tau was never set (test instances).
func (s *ProStreamer) alpha() float64 {
	if s.smoothAlpha == 0 {
		return defaultSmoothAlpha
	}
	return s.smoothAlpha
}

// SetRequestedMembers records the TV's entertainment-group light subset (v1 ids),
// as parsed from the clipv1 group create/update body. ensureConfig then restricts
// the Pro entertainment_configuration to exactly these lights, and Push's REST
// fallback forwards only their channels — so lights the TV did not put in its
// Ambilight zone are never driven. An empty list is ignored so a later stream
// activation that carries no lights array cannot clear an already-known subset.
//
// Note on timing: ensureConfig reads this once per stream start and the resulting
// DTLS remap is then frozen for that stream, so a subset change arriving mid-stream
// only takes effect on the next ensureConfig (stream restart). The clipv1 REST/DTLS-
// receive paths (AllowsMember) honor it live; the DTLS forward path does not. This
// is acceptable because the TV changes its Ambilight zone between sessions, not
// mid-stream.
func (s *ProStreamer) SetRequestedMembers(v1ids []uint16) {
	if len(v1ids) == 0 {
		return
	}
	m := make(map[uint16]bool, len(v1ids))
	for _, id := range v1ids {
		m[id] = true
	}
	s.st.mu.Lock()
	s.st.requested = m
	s.st.mu.Unlock()
}

// requestedMembers returns the current TV light subset (nil if none known). The map
// is replaced wholesale by SetRequestedMembers and never mutated in place, so the
// returned reference is safe to read without holding st.mu.
func (s *ProStreamer) requestedMembers() map[uint16]bool {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	return s.st.requested
}

// Path reports the currently active forward path ("dtls", "rest" or "" when idle) —
// surfaced in the periodic activity rollup as forward_path.
func (s *ProStreamer) Path() string {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	if s.st.path == "" {
		return "rest"
	}
	return s.st.path
}

// AreaActive reports whether relume-tv holds its entertainment area on the Pro: from
// before the start request until the stop request has returned. While it does, a REST
// write to those lights loses against the stream. Path is no substitute: it reads
// "rest" already while the area is still being started or stopped.
func (s *ProStreamer) AreaActive() bool {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	return s.st.areaActive
}

func (s *ProStreamer) setAreaActive(active bool) {
	s.st.mu.Lock()
	s.st.areaActive = active
	s.st.mu.Unlock()
}

// Start establishes the Pro stream for a TV connection. Establishment runs in a
// goroutine so frames arriving immediately are not blocked; until DTLS is up, Push
// routes to the REST fallback. Safe to call repeatedly (no-op while already active).
func (s *ProStreamer) Start(remote string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return
	}
	if _, _, _, _, ok := s.resolve(); !ok {
		// No usable Pro pairing yet (fresh install before autoPairPro completes, or no
		// clientKey on this pairing). Stay on the REST fallback; the next stream after
		// pairing completes resolves the live target and engages DTLS.
		s.log.Info("no usable hue bridge pro pairing yet, staying on REST forward", netutil.Peer(remote))
		s.setPath("rest")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.cancel = cancel
	s.done = done
	s.running = true
	s.log.Info("TV stream started, establishing DTLS path to the hue bridge pro", netutil.Peer(remote))
	go s.run(ctx, done)
}

// Stop tears down the Pro stream when the TV disconnects: best-effort StopStream so
// the Pro area never stays active, then closes the DTLS connection. It cancels the
// run goroutine and WAITS for it to exit before tearing down, so Start/Stop are
// strictly serial — the old run can no longer race a new one over s.st.
//
// This seriality assumes the caller invokes Start and Stop sequentially from a
// single goroutine — which the entertainment receiver does (OnStreamStart/OnStreamStop
// fire from its one read loop). Concurrent Start/Stop calls are NOT supported: an
// old Stop's teardown could disassemble the s.st of a just-started run.
//
// Two concurrent Stops are fine: on shutdown the receiver and the shutdown path both
// call it, and the second returns only once the first has stopped the Pro's area, so
// the lights-off that follows never meets a live stream.
func (s *ProStreamer) Stop(remote string) {
	s.stopping <- struct{}{}
	defer func() { <-s.stopping }()
	s.mu.Lock()
	cancel := s.cancel
	done := s.done
	s.running = false
	s.cancel = nil
	s.done = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Join the run goroutine before teardown so it cannot overwrite s.st (conn/path)
	// after Stop has torn it down. Do NOT hold s.mu here — run uses s.st.mu, but a
	// goroutine join must never block on the Stop mutex. done is nil when Start
	// returned early (no clientKey → no run goroutine).
	if done != nil {
		<-done
	}
	s.teardown()
	s.log.Info("TV stream stopped, torn down hue bridge pro path", netutil.Peer(remote))
}

// Push routes one decoded TV frame. With DTLS up it updates the per-channel colours
// the send loop streams; otherwise it forwards each channel via the REST fallback.
func (s *ProStreamer) Push(_ string, f *huestream.Frame) {
	s.st.mu.Lock()
	if s.st.path == "dtls" && s.st.conn != nil {
		// Colour passes through verbatim on the DTLS path: the per-frame color space
		// (XY or RGB lives in the HueStream header, not in the config) and the raw
		// A/B/C 16-bit values are forwarded unchanged, so the Pro receives exactly
		// what the TV sent. No XY↔RGB conversion happens here (that is only the REST
		// fallback's job, in ToHueV1State). Real-hardware colour accuracy is a
		// hardware-only check.
		s.st.colorSpace = f.ColorSpace
		for _, ch := range f.Channels {
			if target, ok := s.st.remap[ch.ID]; ok {
				proCh := target.id
				raw := huestream.Channel{ID: uint16(proCh), A: ch.A, B: ch.B, C: ch.C}
				// Gated median spike drop (pre-stage to the EMA easing). Disabled
				// (window <= 1): the raw target reaches st.latest verbatim, exactly as
				// before the filter existed. Enabled: crass single-frame spikes are
				// replaced by the recent median so the easing never chases them.
				s.st.latest[proCh] = s.medianFilterLocked(proCh, raw)
			}
		}
		s.st.mu.Unlock()
		// Surface the live per-light colour to the UI (outside the stream lock). This
		// is the only point the DTLS passthrough exposes per-light state, so it also
		// drives the "driven" marking. ToHueV1State converts the raw frame colour to
		// the {on,bri,xy} shape the UI/REST path uses; the whole frame is handed over
		// at once so the store takes a single lock.
		if s.OnColor != nil {
			states := make(map[string]map[string]any, len(f.Channels))
			for _, ch := range f.Channels {
				states[strconv.Itoa(int(ch.ID))] = ToHueV1State(f.ColorSpace, ch)
			}
			s.OnColor(states)
		}
		return
	}
	s.st.mu.Unlock()

	// REST fallback path. Unlike the DTLS path (which is filtered for free by remap,
	// built only over the config members), this iterates the raw frame channels, so
	// the TV subset is applied explicitly here too — a light outside the requested
	// Ambilight set is never forwarded. ch.ID is the TV v1 light id (same contract as
	// remap, see above).
	if s.fallback == nil {
		return
	}
	requested := s.requestedMembers()
	for _, ch := range f.Channels {
		if requested != nil && !requested[ch.ID] {
			continue
		}
		s.fallback(strconv.Itoa(int(ch.ID)), ToHueV1State(f.ColorSpace, ch))
	}
}

// medianFilterLocked applies the gated median spike filter to one channel's raw target
// and returns the value to store as the easing target. With the filter disabled
// (medianWindow <= 1) it returns raw unchanged and touches no state. Otherwise it
// appends raw to the channel's history ring (capped at medianWindow), runs gatedMedian
// over that window, and counts a suppression when the gate fires. Caller holds st.mu.
func (s *ProStreamer) medianFilterLocked(proCh uint8, raw huestream.Channel) huestream.Channel {
	if s.medianWindow <= 1 {
		return raw
	}
	if s.st.history == nil {
		s.st.history = make(map[uint8][]huestream.Channel)
	}
	h := append(s.st.history[proCh], raw)
	if len(h) > s.medianWindow {
		h = h[len(h)-s.medianWindow:]
	}
	s.st.history[proCh] = h
	out, suppressed := gatedMedian(h, raw, s.medianThreshold)
	if suppressed {
		s.st.spikesSuppressed++
	}
	return out
}

// run establishes the DTLS path (retrying on a backoff while the TV stays
// connected) and runs the steady-rate send loop.
func (s *ProStreamer) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	backoff := time.Second
	for ctx.Err() == nil {
		if err := s.establish(ctx); err != nil {
			s.setPath("rest")
			s.log.Warn("hue bridge pro entertainment unavailable, falling back to REST forward", logging.Err(err))
			if !run.Sleep(ctx, backoff) {
				return
			}
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		up := time.Now()
		s.sendLoop(ctx) // returns on ctx cancel or send error
		if ctx.Err() != nil {
			return
		}
		// The send failed. Pause before the next establish, on the same backoff as a
		// failed one: a Pro that takes the stream and drops it again at once (another
		// app owns the area, it is rebooting) was otherwise hit with a start, a
		// handshake and a stop in a tight loop. Only a stream that held for a while
		// starts over at the shortest pause.
		if time.Since(up) >= stableStream {
			backoff = time.Second
		}
		if !run.Sleep(ctx, backoff) {
			return
		}
		if backoff < 15*time.Second {
			backoff *= 2
		}
	}
}

// stableStream is how long a DTLS stream must have held for its loss to count as a
// one-off rather than as one more failed attempt.
const stableStream = 30 * time.Second

// establish ensures the relume-tv entertainment_configuration exists and is started,
// then dials the DTLS-PSK client and builds the TV→Pro channel map.
func (s *ProStreamer) establish(ctx context.Context) error {
	// Resolve the Pro target LIVE each attempt: a reconnect after an IP change (proWatcher
	// re-SetPro) or a freshly completed pairing (autoPairPro) is picked up here, on the
	// next establish, rather than dialing a host captured at construction.
	pro, host, appKey, clientKey, ok := s.resolve()
	if !ok {
		return fmt.Errorf("no usable hue bridge pro pairing")
	}
	configID, remap, reused, channels, err := s.ensureConfig(pro)
	if err != nil {
		return fmt.Errorf("ensure config: %w", err)
	}
	s.log.Info("hue bridge pro entertainment config ready", "config_id", configID, "config_name", configName, "reused", reused, "channels", channels)

	established := false
	s.setAreaActive(true)
	defer func() {
		if !established {
			s.setAreaActive(false)
		}
	}()
	if err := pro.StartStream(configID); err != nil {
		// A reused config can be left active=true if relume-tv restarted mid-stream
		// (the Pro keeps the area active, ownerless). Starting an already-active
		// configuration is rejected, so stop it and retry once — otherwise Phase C
		// would fall back to REST permanently on every subsequent run.
		s.log.Warn("hue bridge pro entertainment start rejected, stopping a leftover-active config and retrying", "config_id", configID, logging.Err(err))
		_ = pro.StopStream(configID)
		if err := pro.StartStream(configID); err != nil {
			return fmt.Errorf("start stream (after stop): %w", err)
		}
	}
	s.log.Info("hue bridge pro entertainment stream started", "config_id", configID)

	port := s.port
	if port == 0 {
		port = 2100
	}
	s.log.Info("hue bridge pro DTLS stream connecting", "host", host, "port", port, "app_key", config.MaskToken(appKey))
	conn, err := s.dial(ctx, host, port, appKey, clientKey)
	if err != nil {
		_ = pro.StopStream(configID)
		return fmt.Errorf("dtls dial: %w", err)
	}
	s.log.Info("hue bridge pro DTLS stream connected")

	s.st.mu.Lock()
	s.st.conn = conn
	s.st.pro = pro
	s.st.configID = configID
	s.st.remap = remap
	s.st.latest = map[uint8]huestream.Channel{}
	s.st.current = map[uint8]huestream.Channel{}
	s.st.history = map[uint8][]huestream.Channel{}
	s.st.spikesSuppressed = 0
	s.st.path = "dtls"
	s.st.mu.Unlock()
	established = true
	return nil
}

// reportDriven hands OnDriven the lights that carry a colour on the live stream. Only
// those: without a subset from the TV the remap covers every colour light in the home,
// and the turn-off fed by this must not touch one the TV never streamed.
func (s *ProStreamer) reportDriven() {
	if s.OnDriven == nil {
		return
	}
	s.st.mu.Lock()
	uuids := make([]string, 0, len(s.st.latest))
	for _, ch := range s.st.remap {
		if _, ok := s.st.latest[ch.id]; ok {
			uuids = append(uuids, ch.lightUUID)
		}
	}
	s.st.mu.Unlock()
	s.OnDriven(uuids)
}

// sendLoop encodes and sends the latest frame at the steady rate until ctx is
// cancelled or a send fails (which drops back to establish/fallback via run).
func (s *ProStreamer) sendLoop(ctx context.Context) {
	t := time.NewTicker(sendInterval)
	defer t.Stop()
	rollup := time.NewTicker(5 * time.Second)
	defer rollup.Stop()
	var sent, prev uint64
	// Per-window jump stats on the *sent* (smoothed) stream, mirroring the receiver's
	// input-side stats (5c817bb). With smoothing on, these should sit well below the
	// receiver's bri_max_jump/col_max_jump — that gap is the proof the easing works.
	var lastSent *huestream.Frame
	var briJump, colJump uint32

	for {
		select {
		case <-ctx.Done():
			// A light that joined after the last rollup would otherwise go unreported.
			if sent != prev {
				s.reportDriven()
			}
			return
		case <-rollup.C:
			s.st.mu.Lock()
			ch := len(s.st.latest)
			seq := s.st.seq
			spikes := s.st.spikesSuppressed
			s.st.spikesSuppressed = 0
			s.st.mu.Unlock()
			if sent != prev {
				s.log.Debug("hue bridge pro entertainment stream", "frames_5s", sent-prev, "channels", ch, "seq", seq,
					"bri_max_jump", briJump, "col_max_jump", colJump, "spikes_dropped", spikes)
				prev = sent
				s.reportDriven()
			}
			if s.OnWindowStats != nil {
				s.OnWindowStats(briJump, colJump, spikes)
			}
			briJump, colJump = 0, 0
		case <-t.C:
			s.st.mu.Lock()
			conn := s.st.conn
			if conn == nil {
				s.st.mu.Unlock()
				return
			}
			frame := s.buildFrameLocked()
			s.st.mu.Unlock()
			if frame == nil {
				continue // nothing to send yet
			}
			accumSendJumps(lastSent, frame, &briJump, &colJump)
			lastSent = frame
			if _, err := conn.Write(huestream.Encode(frame)); err != nil {
				s.log.Warn("hue bridge pro DTLS send failed, dropping to REST fallback", logging.Err(err))
				s.teardown()
				return
			}
			sent++
			if s.OnSend != nil {
				s.OnSend()
			}
			if sent == 1 {
				s.reportDriven()
			}
		}
	}
}

// accumSendJumps raises *briJump/*colJump to the largest per-channel brightness and
// colour jump between two consecutive sent frames, matching the receiver's input-side
// measure so the two rollup lines are directly comparable. No-op on the first frame or
// a channel-count change (e.g. just after a reconnect).
func accumSendJumps(prev, cur *huestream.Frame, briJump, colJump *uint32) {
	if prev == nil || len(prev.Channels) != len(cur.Channels) {
		return
	}
	for i := range cur.Channels {
		c, p := cur.Channels[i], prev.Channels[i]
		if d := absDiff(brightness(cur.ColorSpace, c), brightness(prev.ColorSpace, p)); d > *briJump {
			*briJump = d
		}
		cj := absDiff(uint32(c.A), uint32(p.A)) + absDiff(uint32(c.B), uint32(p.B))
		if cur.ColorSpace != huestream.ColorSpaceXY {
			cj += absDiff(uint32(c.C), uint32(p.C))
		}
		if cj > *colJump {
			*colJump = cj
		}
	}
}

// buildFrameLocked builds the next HueStream v2 frame, easing each channel's streamed
// colour (current) toward the latest TV colour (target) so hard cuts reach the lamps as
// a fast fade rather than a verbatim jump (see DefaultSmoothTau). A channel seen for the first
// time snaps to its value (no fade up from black). Caller holds st.mu.
func (s *ProStreamer) buildFrameLocked() *huestream.Frame {
	if len(s.st.latest) == 0 {
		return nil
	}
	if s.st.current == nil {
		s.st.current = make(map[uint8]huestream.Channel, len(s.st.latest))
	}
	// Widened to int only so sort.Ints can order them, then narrowed straight
	// back. Every id came out of a map[uint8], so the round trip is lossless
	// and the uint8() conversions below cannot overflow.
	ids := make([]int, 0, len(s.st.latest))
	for id := range s.st.latest {
		ids = append(ids, int(id))
	}
	sort.Ints(ids)
	channels := make([]huestream.Channel, 0, len(ids))
	for _, id := range ids {
		target := s.st.latest[uint8(id)]            //nolint:gosec // G115: id round-trips from map[uint8]
		next := target                              // first sight of a channel: snap, don't fade up from black
		if cur, ok := s.st.current[uint8(id)]; ok { //nolint:gosec // G115
			next = smoothToward(cur, target, s.alpha())
		}
		s.st.current[uint8(id)] = next //nolint:gosec // G115
		channels = append(channels, next)
	}
	s.st.seq++
	return &huestream.Frame{
		Major:      2,
		Minor:      0,
		Sequence:   s.st.seq,
		ColorSpace: s.st.colorSpace,
		ConfigID:   s.st.configID,
		Channels:   channels,
	}
}

// teardown stops the Pro stream and closes the DTLS connection, flipping back to
// the REST path. Idempotent.
func (s *ProStreamer) teardown() {
	s.st.mu.Lock()
	conn := s.st.conn
	configID := s.st.configID
	pro := s.st.pro
	s.st.conn = nil
	s.st.pro = nil
	s.st.configID = ""
	s.st.path = "rest"
	s.st.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	// Stop on the SAME client that started this stream (st.pro), not a freshly resolved
	// one — after an IP change the new target's StopStream would address the wrong host.
	if configID != "" && pro != nil {
		if err := pro.StopStream(configID); err != nil {
			s.log.Warn("stopping the hue bridge pro entertainment stream failed", "config_id", configID, logging.Err(err))
		} else {
			s.log.Info("hue bridge pro entertainment stream stopped", "config_id", configID)
		}
	}
	s.setAreaActive(false)
}

func (s *ProStreamer) setPath(p string) {
	s.st.mu.Lock()
	s.st.path = p
	s.st.mu.Unlock()
}

// ensureConfig finds the relume-tv entertainment_configuration (or creates one
// covering all color-capable lights), then reads it back to learn the
// bridge-assigned channel ids and build the TV-v1-id → Pro-channel map.
func (s *ProStreamer) ensureConfig(pro ProClient) (id string, remap map[uint16]proChannel, reused bool, channels int, err error) {
	lights, err := pro.Lights()
	if err != nil {
		return "", nil, false, 0, fmt.Errorf("lights: %w", err)
	}
	services, err := pro.EntertainmentServices()
	if err != nil {
		return "", nil, false, 0, fmt.Errorf("entertainment services: %w", err)
	}

	// device rid → entertainment service rid
	devToSvc := make(map[string]string, len(services))
	for _, svc := range services {
		devToSvc[svc.Owner.RID] = svc.ID
	}
	// Pro light UUID → TV v1 light id (the SAME assignment the clipv1 provider
	// advertised to the TV, via translate.LightsV1 over the color-capable lights).
	lm := translate.LightsV1(lights)
	uuidToV1 := make(map[string]uint16, len(lm.V1ToUUID))
	for v1str, uuid := range lm.V1ToUUID {
		// Bounded: an out-of-range id would wrap into a different light.
		if n, perr := strconv.Atoi(v1str); perr == nil && n >= 0 && n <= math.MaxUint16 {
			uuidToV1[uuid] = uint16(n)
		}
	}

	// Honor the TV's group membership: if the TV told relume-tv which lights belong to
	// its Ambilight zone (via POST/PUT /groups with a lights array), restrict the
	// config to exactly that subset. nil → no subset known yet (cold start), so keep
	// the legacy "all color lights" behaviour so nothing is ever accidentally dark.
	requested := s.requestedMembers()

	// Build the members (color lights that own an entertainment service) and the
	// service-rid → light mapping used to interpret the bridge's channels.
	var members []bridgepro.ConfigMember
	svcToLight := map[string]tvLight{}
	for _, l := range lights {
		if !l.HasColor() {
			continue
		}
		svc, ok := devToSvc[l.Owner.RID]
		if !ok {
			continue
		}
		v1, ok := uuidToV1[l.ID]
		if !ok {
			continue
		}
		if requested != nil && !requested[v1] {
			continue // light is not in the TV's requested Ambilight subset
		}
		members = append(members, bridgepro.ConfigMember{ServiceRID: svc, X: position(len(members))})
		svcToLight[svc] = tvLight{v1: v1, uuid: l.ID}
	}
	if len(members) == 0 {
		return "", nil, false, 0, fmt.Errorf("no color-capable lights with an entertainment service")
	}
	// desired is the set of entertainment-service rids the config must cover — used to
	// detect a light-set change under a reused config (Phase D).
	desired := make(map[string]bool, len(members))
	for _, m := range members {
		desired[m.ServiceRID] = true
	}

	// Fast path: a config id resolved earlier this process — reuse it without listing,
	// as long as it still exists and covers the current light set.
	if cached := s.cachedID(); cached != "" {
		if full, gerr := pro.GetEntertainmentConfig(cached); gerr == nil && configCoversServices(full, desired) {
			remap = remapFromConfig(full, svcToLight)
			if len(remap) == 0 {
				return "", nil, false, 0, fmt.Errorf("no channels mapped to TV light ids")
			}
			return cached, remap, true, len(remap), nil
		}
		s.setCachedID("") // gone or stale — fall through to the authoritative path
	}

	// Slow path: list the Pro's configs (authoritative — prevents duplicate creates)
	// and pick the persisted id if still present, else a config named `relume-tv`.
	configs, err := pro.EntertainmentConfigs()
	if err != nil {
		return "", nil, false, 0, fmt.Errorf("entertainment configs: %w", err)
	}
	var persisted string
	if s.loadCfgID != nil {
		persisted = s.loadCfgID()
	}
	for _, c := range configs {
		if persisted != "" && c.ID == persisted {
			id = c.ID
			break
		}
	}
	if id == "" {
		for _, c := range configs {
			if c.Metadata.Name == configName {
				id = c.ID
				break
			}
		}
	}

	// Validate the candidate covers the current light set; if it changed (or the
	// config vanished), drop the stale config and recreate it.
	if id != "" {
		full, gerr := pro.GetEntertainmentConfig(id)
		switch {
		case gerr == nil && configCoversServices(full, desired):
			remap = remapFromConfig(full, svcToLight)
			if len(remap) == 0 {
				return "", nil, false, 0, fmt.Errorf("no channels mapped to TV light ids")
			}
			s.setCachedID(id)
			s.persistConfigID(id)
			return id, remap, true, len(remap), nil
		case gerr == nil:
			// The color-light set changed under the config — stop (in case it is
			// active) and delete it so it never lingers or hits the Pro's area limit.
			s.log.Info("hue bridge pro entertainment config stale (light set changed), recreating", "config_id", id)
			_ = pro.StopStream(id)
			if derr := pro.DeleteEntertainmentConfig(id); derr != nil {
				s.log.Warn("deleting the stale hue bridge pro entertainment config failed", "config_id", id, logging.Err(derr))
			}
		default:
			// The candidate is in the authoritative list yet GetEntertainmentConfig
			// failed — a transient error, not a missing config. Do NOT recreate (that
			// would mint a duplicate `relume-tv` config); fail so run() retries via the
			// REST fallback and re-lists on backoff.
			return "", nil, false, 0, fmt.Errorf("get candidate config %s: %w", id, gerr)
		}
	}

	// Create a fresh config and persist its id for reuse next stream/restart.
	id, err = pro.CreateEntertainmentConfig(configName, members)
	if err != nil {
		return "", nil, false, 0, fmt.Errorf("create config: %w", err)
	}

	// Read back the bridge-assigned channels (ground truth — do not assume 0..N-1).
	full, err := pro.GetEntertainmentConfig(id)
	if err != nil {
		return "", nil, false, 0, fmt.Errorf("get config: %w", err)
	}
	remap = remapFromConfig(full, svcToLight)
	if len(remap) == 0 {
		return "", nil, false, 0, fmt.Errorf("no channels mapped to TV light ids")
	}
	s.setCachedID(id)
	s.persistConfigID(id)
	return id, remap, false, len(remap), nil
}

// cachedID / setCachedID guard the in-process resolved config id under st.mu. Stop
// now joins the run goroutine, so only one run touches it at a time (the old
// old-run-vs-new-run race is gone); the guard is kept as it is cheap and still
// orders these writes against the Path/Push readers on other goroutines.
func (s *ProStreamer) cachedID() string {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	return s.st.cachedConfigID
}

func (s *ProStreamer) setCachedID(id string) {
	s.st.mu.Lock()
	s.st.cachedConfigID = id
	s.st.mu.Unlock()
}

// persistConfigID stores the resolved config id via the optional config store.
func (s *ProStreamer) persistConfigID(id string) {
	if s.saveCfgID != nil {
		s.saveCfgID(id)
	}
}

// configCoversServices reports whether full's channels reference exactly the desired
// entertainment-service rids — the membership check that detects a light-set change
// under a reused config. Compares sets (order-independent); empty-member channels
// are skipped, as the bridge can return placeholder channels.
func configCoversServices(full *bridgepro.EntertainmentConfigFull, desired map[string]bool) bool {
	have := make(map[string]bool, len(desired))
	for _, ch := range full.Channels {
		for _, m := range ch.Members {
			if m.Service.RID != "" {
				have[m.Service.RID] = true
			}
		}
	}
	if len(have) != len(desired) {
		return false
	}
	for rid := range desired {
		if !have[rid] {
			return false
		}
	}
	return true
}

// tvLight is one light as both sides name it: the TV's v1 id and the Pro's light UUID.
type tvLight struct {
	v1   uint16
	uuid string
}

// proChannel is one channel of the Pro's entertainment config and the light on it. The
// UUID is kept because the v1 id is positional: a bulb added mid-stream renumbers the
// lights, while the running stream keeps driving the ones it started with.
type proChannel struct {
	id        uint8
	lightUUID string
}

// remapFromConfig builds the TV-v1-id → Pro-channel map from the bridge's
// read-back config (ground truth — the bridge assigns the channel ids).
func remapFromConfig(full *bridgepro.EntertainmentConfigFull, svcToLight map[string]tvLight) map[uint16]proChannel {
	remap := map[uint16]proChannel{}
	for _, ch := range full.Channels {
		if len(ch.Members) == 0 {
			continue
		}
		if l, ok := svcToLight[ch.Members[0].Service.RID]; ok {
			// ChannelID arrives as JSON from the bridge. A value outside the
			// 8-bit range would wrap into a different, valid-looking channel,
			// so it is skipped rather than silently remapped.
			if ch.ChannelID < 0 || ch.ChannelID > math.MaxUint8 {
				continue
			}
			remap[l.v1] = proChannel{id: uint8(ch.ChannelID), lightUUID: l.uuid}
		}
	}
	return remap
}

// position spreads members cosmetically along x, clamped to the Pro's valid
// position range [-1, 1]; pass-through streaming ignores the spatial layout, so the
// exact value does not matter — but an out-of-range value would be rejected by the
// POST, so a large light count must not push x past 1.0.
func position(i int) float64 {
	x := -1 + 0.2*float64(i)
	if x > 1 {
		return 1
	}
	return x
}

// dialPro opens a DTLS-PSK client connection to the Pro's entertainment endpoint,
// mirroring the receiver's server options (identity = the Pro application key, PSK
// = the Pro clientkey, TLS_PSK_WITH_AES_128_GCM_SHA256, no extended master secret).
func dialPro(ctx context.Context, host string, port int, identity string, psk []byte) (net.Conn, error) {
	raddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("resolve %s:%d: %w", host, port, err)
	}
	conn, err := dtls.DialWithOptions("udp", raddr,
		dtls.WithPSK(func([]byte) ([]byte, error) { return psk, nil }),
		dtls.WithPSKIdentityHint([]byte(identity)),
		dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_GCM_SHA256),
		dtls.WithExtendedMasterSecret(dtls.DisableExtendedMasterSecret),
	)
	if err != nil {
		return nil, err
	}
	// Honour BOTH the run ctx (so a Stop cancels an in-flight handshake) and a 10s cap.
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := conn.HandshakeContext(hctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("handshake: %w", err)
	}
	return conn, nil
}
