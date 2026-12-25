// Package clipv1 provides the CLIP-v1 HTTP interface that the Ambilight TV
// expects: /description.xml, pairing (POST /api), config and (in later
// milestones) lights/groups as well as activating the entertainment stream.
package clipv1

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/trick77/relume-tv/internal/config"
	"github.com/trick77/relume-tv/internal/netutil"
	"github.com/trick77/relume-tv/internal/upnp"
	"github.com/trick77/ship/kit/httpx"
	"github.com/trick77/ship/kit/logging"
)

// LightProvider supplies the (already v1-translated) light list of the Hue Bridge Pro
// and sets light states (REST fallback). It is set by the backend (M2+); if it is
// nil, the server returns empty lists (M1).
type LightProvider interface {
	// LightsV1 returns the v1 light list (key = numeric ID as a string).
	LightsV1() (map[string]any, error)
	// SetLightV1 sets the state of a light by its v1 ID.
	SetLightV1(v1id string, v1state map[string]any) error
}

// LightWriteCloser is a LightProvider whose writes can be fenced off for shutdown
// (bridge.LightProvider; bridge's tests assert it, so a drifted signature fails the
// gate). Close stops further
// writes and waits up to max for the one in flight, reporting whether it finished.
type LightWriteCloser interface {
	LightProvider
	Close(max time.Duration) bool
}

// Server serves the CLIP-v1 interface.
type Server struct {
	cfg      *config.Config
	advIP    string
	httpPort int
	log      *slog.Logger
	started  time.Time // process start, reported as the whitelist create / update dates
	lightsMu sync.RWMutex
	lights   LightProvider
	// lightsClosed is set by CloseLightWrites (see SetLightProvider).
	lightsClosed bool
	// Debug enables verbose request logging (User-Agent + body) — helpful for
	// analyzing the real behavior of unknown TVs.
	Debug bool
	// TVIP is the TV's IP (from -tv-ip). Pairing is auto-accepted only for the TV,
	// identified by this IP or by the Android/Dalvik Philips-TV User-Agent.
	TVIP string

	// EntertainmentMode makes relume-tv confirm the TV's stream activation for real
	// (so the TV opens the DTLS entertainment stream, which the receiver services)
	// instead of the REST-mode generic ack that keeps the TV on REST-follow. Opt-in
	// via -mode entertainment; REST stays the default.
	EntertainmentMode bool

	// ControlledLights, if set, returns the Hue Bridge Pro light UUIDs the TV is
	// currently driving (the turn-off target set). Surfaced in the activity rollup so
	// the live Ambilight light set is visible. Wired to ControlledSet by main.
	ControlledLights func() []string

	// activity accumulates the high-frequency light-state writes Ambilight sends
	// (REST control path) so they can be summarized periodically instead of
	// logging every single request. See LogActivitySummary.
	activity *activityTracker

	// stream owns the Entertainment group's stream state in entertainment mode (the
	// requested activation, the DTLS stream-up flag, the sticky REST fallback and
	// the fallback watchdog) behind a single lock.
	stream *streamState

	// reqMembers is the TV's entertainment-group light subset (v1 ids) as parsed from
	// its POST/PUT /groups body ({"lights":["3","4"],...}). nil means the TV has not
	// declared a subset yet, in which case every light is allowed (defensive
	// fallback). Source of truth for handleGroupAction; also pushed to the streamer
	// via OnGroupMembers. Guarded by reqMu.
	reqMu      sync.RWMutex
	reqMembers map[uint16]bool

	// OnGroupMembers, if set, is called with the TV's requested entertainment-group
	// light subset (v1 ids) whenever the TV creates or updates its group with a
	// non-empty lights array. Wired by main to ProStreamer.SetRequestedMembers so the
	// Pro entertainment_configuration is restricted to exactly that subset.
	OnGroupMembers func(v1ids []uint16)

	// OnRESTControl, if set, fires once per inbound REST control call from the TV
	// (a light-state PUT or a group-action PUT). Counts genuine REST calls only —
	// DTLS frames take the separate OnActivity path, never these HTTP handlers. Wired
	// by main to the restRecvStats rolling counter for the UI's "Received" card.
	OnRESTControl func()

	// OnDescriptorFetch, if set, is called whenever the TV (identified by isTVRequest)
	// fetches GET /description.xml. The setup wizard uses it as the "TV rebooted"
	// signal (step 2): a fresh TV reboot re-fetches the descriptor. Wired by main to
	// setupStatus.markTVDescriptorSeen.
	OnDescriptorFetch func()

	// OnPair, if set, is called after the TV's first pairing is persisted, so the setup
	// wizard advances at once instead of on the next watcher tick. Wired by main to
	// setupStatus.recomputeNow.
	OnPair func()
}

// defaultDTLSFallbackTimeout is how long relume-tv waits, after confirming the TV's
// stream activation, for the TV to open its DTLS stream before falling back to
// REST-follow. The tested TV opens it ~1s after confirmation, so 5s is ample margin.
const defaultDTLSFallbackTimeout = 5 * time.Second

// New creates the CLIP-v1 server.
func New(cfg *config.Config, advIP string, httpPort int, log *slog.Logger) *Server {
	s := &Server{cfg: cfg, advIP: advIP, httpPort: httpPort, log: log, started: time.Now().UTC(),
		activity: newActivityTracker(log),
		stream:   newStreamState(defaultDTLSFallbackTimeout)}
	if ids := cfg.LoadEntGroupLights(); len(ids) > 0 {
		s.reqMembers = memberSet(ids)
	}
	return s
}

func memberSet(v1ids []uint16) map[uint16]bool {
	m := make(map[uint16]bool, len(v1ids))
	for _, id := range v1ids {
		m[id] = true
	}
	return m
}

// SetDTLSFallbackTimeout overrides how long relume-tv waits for the TV's DTLS stream
// after confirming activation before reverting to REST-follow (the
// -entertainment-dtls-timeout flag). A non-positive value keeps the default. Call
// before serving.
func (s *Server) SetDTLSFallbackTimeout(d time.Duration) {
	s.stream.setFallbackTimeout(d)
}

// SetDTLSFallbackRecovery overrides how long a latched REST fallback persists
// before the next TV activation may recover it (the -entertainment-fallback-recovery
// flag). A value ≤ 0 disables lazy recovery (sticky fallback until restart). Call
// before serving.
func (s *Server) SetDTLSFallbackRecovery(d time.Duration) {
	s.stream.setRecoveryCooldown(d)
}

// confirmsEntertainment reports whether relume-tv should confirm the TV's stream
// activation for real: in entertainment mode, unless it has fallen back to REST
// (see streamState.fallback).
func (s *Server) confirmsEntertainment() bool {
	return s.EntertainmentMode && !s.stream.inFallback()
}

// MarkDTLSStreamUp records that the TV opened its DTLS entertainment stream — it
// cancels the fallback watchdog. Wired to the entertainment receiver's OnStreamStart.
func (s *Server) MarkDTLSStreamUp() {
	s.stream.markStreamUp(s.log)
}

// MarkDTLSStreamDown records that the TV's DTLS stream closed. Wired to the
// receiver's OnStreamStop so a later re-activation can arm the watchdog again.
func (s *Server) MarkDTLSStreamDown() {
	s.stream.markStreamDown(s.log)
}

// SetLightProvider registers the source for the light list (Hue Bridge Pro backend).
// Safe to call at runtime: the backend may be paired asynchronously after the
// HTTP server is already serving the TV.
//
// After CloseLightWrites a newly set provider starts closed: a re-pair racing the
// shutdown must not reopen the write path behind the lights-off.
func (s *Server) SetLightProvider(p LightProvider) {
	s.lightsMu.Lock()
	defer s.lightsMu.Unlock()
	// Closed before it is visible, so no write reaches it. Close(0) never waits.
	if c, ok := p.(LightWriteCloser); ok && s.lightsClosed {
		c.Close(0)
	}
	s.lights = p
}

// ForwardLight pushes a light state (v1 id + state) to the Hue Bridge Pro via the
// current provider — used by the entertainment receiver to drive the lights from
// the decoded DTLS stream, reusing the same coalescing async path as REST writes.
// No-op until a Pro is paired.
func (s *Server) ForwardLight(v1id string, state map[string]any) {
	if lp := s.lightProvider(); lp != nil {
		_ = lp.SetLightV1(v1id, state)
	}
}

// CloseLightWrites closes the light write path for good, the current provider and
// any set later, and waits up to budget for the write in flight. It reports whether
// none can still land. A provider a re-pair replaced earlier is not tracked: its
// last write went to the Pro's old address.
func (s *Server) CloseLightWrites(budget time.Duration) bool {
	s.lightsMu.Lock()
	s.lightsClosed = true
	c, ok := s.lights.(LightWriteCloser)
	s.lightsMu.Unlock()
	return !ok || c.Close(budget)
}

// lightProvider returns the current backend (may be nil until the Pro is paired).
func (s *Server) lightProvider() LightProvider {
	s.lightsMu.RLock()
	defer s.lightsMu.RUnlock()
	return s.lights
}

// lightsV1 returns the Hue Bridge Pro lights (v1-translated), or an empty map if no
// backend is paired yet or the read fails. This is the single source of truth for
// the lights both in GET /api/{user} (full datastore) and GET /api/{user}/lights.
func (s *Server) lightsV1() map[string]any {
	lp := s.lightProvider()
	if lp == nil {
		return map[string]any{}
	}
	lights, err := lp.LightsV1()
	if err != nil {
		s.log.Warn("reading lights from hue bridge pro failed", logging.Err(err))
		return map[string]any{}
	}
	return lights
}

// parseGroupLights extracts the TV's light subset (v1 id strings) from a group
// create/update body, e.g. {"lights":["3","4"],"type":"Entertainment","class":"TV"}.
// Returns the parsed v1 ids and true only if a non-empty, parseable lights array was
// present — a body without lights (e.g. a stream-activation PUT) returns ok=false so
// it never clears an already-known subset.
func parseGroupLights(body []byte) (v1ids []uint16, ok bool) {
	var g struct {
		Lights []string `json:"lights"`
	}
	if err := json.Unmarshal(body, &g); err != nil || len(g.Lights) == 0 {
		return nil, false
	}
	for _, s := range g.Lights {
		// Upper bound as well as lower: these ids come off the wire as strings,
		// and without it a value past 65535 wraps silently into a valid-looking
		// id rather than being ignored.
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n >= 1 && n <= math.MaxUint16 {
			v1ids = append(v1ids, uint16(n))
		}
	}
	if len(v1ids) == 0 {
		return nil, false
	}
	return v1ids, true
}

// setRequestedMembers records the TV's entertainment-group light subset, persists it
// for the next start and pushes it to the streamer (OnGroupMembers) so the Pro config
// is restricted to it.
func (s *Server) setRequestedMembers(v1ids []uint16) {
	m := memberSet(v1ids)
	s.reqMu.Lock()
	s.reqMembers = m
	s.reqMu.Unlock()
	if s.OnGroupMembers != nil {
		s.OnGroupMembers(v1ids)
	}
	if err := s.cfg.SaveEntGroupLights(v1ids); err != nil {
		s.log.Warn("persisting the entertainment group's light subset failed", logging.Err(err))
	}
}

// AllowsMember reports whether the v1 light id is in the TV's requested Ambilight
// subset. With no subset declared yet (nil) every light is allowed — the defensive
// fallback so the lights never all go dark before the TV has created its group.
func (s *Server) AllowsMember(v1id uint16) bool {
	s.reqMu.RLock()
	defer s.reqMu.RUnlock()
	if s.reqMembers == nil {
		return true
	}
	return s.reqMembers[v1id]
}

// Handler returns the HTTP handler (routing) for the server.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /description.xml", s.handleDescription)
	mux.HandleFunc("POST /api", s.handlePairing)
	// Some clients append a trailing "/". {$} pins the pattern to exactly that
	// path: a bare "POST /api/" is a subtree and would route every unrouted POST
	// below it into pairing.
	mux.HandleFunc("POST /api/{$}", s.handlePairing)
	mux.HandleFunc("GET /api/config", s.handleShortConfig)
	mux.HandleFunc("GET /config", s.handleShortConfig)
	mux.HandleFunc("GET /api/{user}/config", s.handleConfig)
	mux.HandleFunc("GET /api/{user}", s.handleDatastore)
	mux.HandleFunc("GET /api/{user}/lights", s.handleLights)
	mux.HandleFunc("GET /api/{user}/lights/{id}", s.handleLight)
	mux.HandleFunc("PUT /api/{user}/lights/{id}/state", s.handleSetLightState)
	mux.HandleFunc("GET /api/{user}/groups", s.handleGroups)
	mux.HandleFunc("GET /api/{user}/groups/{id}", s.handleGroup)
	mux.HandleFunc("POST /api/{user}/groups", s.handleCreateGroup)
	mux.HandleFunc("POST /api/{user}/groups/", s.handleCreateGroup)
	mux.HandleFunc("PUT /api/{user}/groups/{id}/action", s.handleGroupAction)
	mux.HandleFunc("PUT /api/{user}/groups/{id}", s.handleGroupUpdate)
	mux.HandleFunc("GET /api/{user}/capabilities", s.handleCapabilities)
	mux.HandleFunc("GET /api/{user}/scenes", s.handleEmptyCollection)
	mux.HandleFunc("GET /api/{user}/schedules", s.handleEmptyCollection)
	mux.HandleFunc("GET /api/{user}/sensors", s.handleEmptyCollection)
	mux.HandleFunc("GET /api/{user}/rules", s.handleEmptyCollection)
	mux.HandleFunc("GET /api/{user}/resourcelinks", s.handleEmptyCollection)
	// Anything else under /api/ gets a CLIP-v1 JSON error, never Go's plain-text
	// "404 page not found" / 405: a Hue client parses every body as JSON.
	mux.HandleFunc("/api/", s.handleUnknownAPI)
	return s.logRequests(mux)
}

// handleUnknownAPI answers unrouted /api/ paths (and known paths with an unsupported
// method) the way a bridge does: error 3 (resource not available) for reads, error 4
// (method not available) for writes.
func (s *Server) handleUnknownAPI(w http.ResponseWriter, r *http.Request) {
	address := "/" + strings.TrimPrefix(r.URL.Path, "/api/")
	if i := strings.IndexByte(address[1:], '/'); i >= 0 {
		address = address[1+i:] // strip the {user} segment, as bridges do
	}
	if r.Method == http.MethodGet {
		writeError(w, 3, address, "resource, "+address+", not available")
		return
	}
	writeError(w, 4, address, "method, "+r.Method+", not available for resource, "+address)
}

// logRequests logs every request. In debug mode it also logs the User-Agent and
// body — essential for analyzing the real behavior of unknown TVs
// (e.g. the devicetype string during pairing).
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httpx.NewStatusWriter(w)
		if s.Debug {
			var body []byte
			if r.Body != nil {
				// Only the first 4096 bytes are logged; the handler still gets the
				// whole body, the logged prefix followed by the unread rest.
				rest := r.Body
				body, _ = io.ReadAll(io.LimitReader(rest, 4096))
				r.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(body), rest), rest}
			}
			s.log.Info("http rx",
				"method", r.Method,
				"path", LogPath(r),
				"uri", maskUsername(r.URL.RequestURI()),
				netutil.Peer(r.RemoteAddr),
				"host", r.Host,
				"user_agent", r.UserAgent(),
				"body", string(body),
			)
		} else if id, ok := lightStateWriteID(r); ok {
			// Ambilight pushes light-state writes many times per second over the
			// REST path; logging each one floods the log. Accumulate and let
			// LogActivitySummary emit a periodic rollup instead.
			s.recordLightWrite(id)
		} else if isGroupActionWrite(r) {
			// The group-action path is the other high-frequency control route;
			// accumulate it too so it does not flood and shows up in the Hz rollup.
			s.recordGroupActionWrite()
		} else if id, ok := lightStateReadID(r); ok {
			// The TV polls GET /lights/{id} every few seconds; logging each one
			// floods the log. Accumulate and surface the poll rate in the Hz
			// rollup instead of emitting a line per request.
			s.recordLightRead(id)
		} else if s.isTVRequest(r) {
			s.log.Info("http", "method", r.Method, "path", LogPath(r), netutil.Peer(r.RemoteAddr))
		}
		// Otherwise: a non-TV LAN device (browser, scanner, other Hue app) probing
		// the CLIP v1 facade. In non-debug mode these only add noise, so drop them;
		// the debug branch above still logs every request including its User-Agent.
		next.ServeHTTP(rec, r)
		if s.Debug {
			status := rec.Status()
			if status == 0 {
				status = http.StatusOK
			}
			s.log.Info("http tx", "method", r.Method, "uri", maskUsername(r.URL.RequestURI()), "status", status)
		}
	})
}

// usernameSegments are the credentials in a CLIP v1 path: the {user} segment and
// the one a DELETE /api/{user}/config/whitelist/{username} removes.
var usernameSegments = regexp.MustCompile(`^(/+api/+)([^/?]+)(?:(/+config/+whitelist/+)([^/?]+))?`)

// maskUsername hides the usernames in a CLIP v1 path or request URI.
func maskUsername(uri string) string {
	m := usernameSegments.FindStringSubmatch(uri)
	if m == nil {
		return uri
	}
	user, whitelisted := m[2], m[4]
	if user != "config" { // GET /api/config carries no username
		user = config.MaskToken(user)
	}
	if whitelisted != "" {
		whitelisted = config.MaskToken(whitelisted)
	}
	return m[1] + user + m[3] + whitelisted + uri[len(m[0]):]
}

// LogPath is the request path as the log may show it, without the TV's username.
func LogPath(r *http.Request) string { return maskUsername(r.URL.Path) }

// lightStateWriteID returns the light ID of a PUT /api/{user}/lights/{id}/state
// request (the high-frequency Ambilight control write), and whether it matched.
func lightStateWriteID(r *http.Request) (string, bool) {
	if r.Method != http.MethodPut {
		return "", false
	}
	const lights = "/lights/"
	i := strings.Index(r.URL.Path, lights)
	if i < 0 || !strings.HasSuffix(r.URL.Path, "/state") {
		return "", false
	}
	id := r.URL.Path[i+len(lights) : len(r.URL.Path)-len("/state")]
	if id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// lightStateReadID returns the light ID of a GET /api/{user}/lights/{id} request
// (the TV's high-frequency light-state poll), and whether it matched. A bare
// GET /api/{user}/lights (no ID) and the /state-suffixed write path both do not
// match, so the collection listing keeps its normal logging.
func lightStateReadID(r *http.Request) (string, bool) {
	if r.Method != http.MethodGet {
		return "", false
	}
	const lights = "/lights/"
	i := strings.Index(r.URL.Path, lights)
	if i < 0 || strings.HasSuffix(r.URL.Path, "/state") {
		return "", false
	}
	id := r.URL.Path[i+len(lights):]
	if id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// isGroupActionWrite reports whether r is a PUT /api/{user}/groups/{id}/action —
// the group-based high-frequency control path (alternative to per-light writes).
func isGroupActionWrite(r *http.Request) bool {
	return r.Method == http.MethodPut &&
		strings.Contains(r.URL.Path, "/groups/") &&
		strings.HasSuffix(r.URL.Path, "/action")
}

// IsHighFrequency reports whether r is one of the TV's high-frequency paths that
// logRequests rolls up into the activity summary instead of logging per request:
// light-state and group-action writes and the per-light state poll.
func IsHighFrequency(r *http.Request) bool {
	if _, ok := lightStateWriteID(r); ok {
		return true
	}
	if _, ok := lightStateReadID(r); ok {
		return true
	}
	return isGroupActionWrite(r)
}

// recordLightWrite accumulates one Ambilight light-state write for the periodic
// summary emitted by LogActivitySummary.
func (s *Server) recordLightWrite(id string) { s.activity.recordLightWrite(id) }

// recordGroupActionWrite accumulates one group-action write for the summary.
func (s *Server) recordGroupActionWrite() { s.activity.recordGroupActionWrite() }

// recordLightRead accumulates one GET /lights/{id} poll for the summary.
func (s *Server) recordLightRead(id string) { s.activity.recordLightRead(id) }

// MarkActivity stamps the most-recent-activity time from a non-REST source — the
// entertainment DTLS stream. In entertainment mode the TV streams frames over DTLS
// instead of REST writes, so without this the idle-off monitor (which watches
// LastActivity) would treat an actively-streaming TV as idle and turn the lights
// off mid-stream. The stream stopping then correctly lets idle-off fire.
func (s *Server) MarkActivity() { s.activity.markActivity() }

// recordWriteTime stamps the time of an Ambilight light-state write for the
// idle-off monitor (independent of Debug).
func (s *Server) recordWriteTime() { s.activity.recordWriteTime() }

// LastActivity returns the time of the most recent Ambilight light-state write
// (zero if none yet). Used by the idle-off monitor.
func (s *Server) LastActivity() time.Time { return s.activity.lastActivity() }

// LogActivitySummary logs a rollup of the accumulated Ambilight light-state
// writes every interval (only when there was activity), then resets the counters.
// It blocks until ctx is cancelled; run it in a goroutine.
func (s *Server) LogActivitySummary(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.flushActivity(interval)
		}
	}
}

// flushActivity logs the accumulated Ambilight light-state writes (if any) and
// resets the counters. window is the period the counts cover.
func (s *Server) flushActivity(window time.Duration) {
	snap := s.activity.snapshotAndReset()
	writes, groupWrites, lights := snap.lightWrites, snap.groupActionWrites, snap.lights
	reads := snap.lightReads
	lastWrite := snap.lastWriteAt
	total := writes + groupWrites
	// Fire the rollup even in pure DTLS-streaming mode where the only REST traffic
	// is the TV's light-state polls (no control writes at all).
	if total+reads == 0 {
		return
	}
	// total_hz / per_light_hz turn the raw counts into the update rate — the
	// telltale for the lag: ~25 Hz means the TV streams fast (so the bottleneck is
	// forwarding to the Pro), ~1-2 Hz means it is stuck in the slow REST fallback.
	secs := window.Seconds()
	perLightHz := 0.0
	if lights > 0 && secs > 0 {
		perLightHz = float64(writes) / float64(lights) / secs
	}
	totalHz := 0.0
	if secs > 0 {
		totalHz = float64(total) / secs
	}

	attrs := []any{
		"light_state_writes", writes,
		"group_action_writes", groupWrites,
		"light_reads", reads,
		"lights", lights,
		"window", window,
		"total_hz", round1(totalHz),
		"per_light_hz", round1(perLightHz),
	}
	// read_hz surfaces the TV's GET /lights/{id} poll rate. Kept out of total_hz /
	// per_light_hz, which stay the control-write telltale.
	if secs > 0 {
		attrs = append(attrs, "read_hz", round1(float64(reads)/secs))
	}
	// Active (turn-off target) lights the TV is currently driving — count and IDs.
	if s.ControlledLights != nil {
		ids := s.ControlledLights()
		attrs = append(attrs, "active_lights", len(ids), "active_light_ids", ids)
	}
	// Seconds since the last write — surfaces pauses approaching the idle-off.
	if !lastWrite.IsZero() {
		attrs = append(attrs, "since_last_write", time.Since(lastWrite).Round(time.Second))
	}
	// Forwarding health from the Hue Bridge Pro provider (dropped/coalesced frames and
	// failed writes), if the backend exposes it.
	if ds, ok := s.lightProvider().(drainStatsProvider); ok {
		coalesced, forwardErrors := ds.DrainStatsDelta()
		attrs = append(attrs, "coalesced_frames", coalesced, "forward_errors", forwardErrors)
	}
	s.log.Info("ambilight activity", attrs...)
}

// drainStatsProvider is the optional backend capability to report per-window
// forwarding stats (coalesced frames and forward errors) for the activity rollup.
type drainStatsProvider interface {
	DrainStatsDelta() (coalesced, forwardErrors uint64)
}

// round1 rounds to one decimal for readable Hz figures in the activity log.
func round1(v float64) float64 { return math.Round(v*10) / 10 }

// isTVRequest identifies the Ambilight TV so pairing can be auto-accepted only
// for it (never an arbitrary LAN device): by source IP (when -tv-ip is set) or by
// the Android/Dalvik TV User-Agent it uses for CLIP v1 pairing. Some Philips
// models identify themselves only by their TP Vision platform code (TPM191E on a
// 65PUS8535, likewise TPM171E, TPM211E, ...), without "Philips" or "TV".
func (s *Server) isTVRequest(r *http.Request) bool {
	if s.TVIP != "" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host == s.TVIP {
			return true
		}
	}
	ua := strings.ToLower(r.UserAgent())
	return strings.Contains(ua, "android") &&
		(strings.Contains(ua, "philips") || strings.Contains(ua, "tv") || tpmPlatform.MatchString(ua))
}

// tpmPlatform is a TP Vision (Philips TV) platform code in a lower-cased Android
// User-Agent, e.g. "tpm191e build/stt2...".
var tpmPlatform = regexp.MustCompile(`\btpm\d{3}[a-z]*\s+build/`)

func (s *Server) handleDescription(w http.ResponseWriter, r *http.Request) {
	// Setup wizard step-2 signal: the TV re-fetches the descriptor after a reboot. Fire
	// the auto-advance only for the TV (isTVRequest), never an arbitrary LAN probe. Log
	// EVERY descriptor fetch with its User-Agent and whether it was recognised as the
	// TV, so on a real run we can confirm the auto-detection (or see exactly which UA to
	// match if it doesn't fire — the UI fallback button covers a miss meanwhile).
	isTV := s.isTVRequest(r)
	s.log.Info("descriptor fetched", "tv_recognized", isTV, "user_agent", r.UserAgent(), netutil.Peer(r.RemoteAddr))
	if isTV && s.OnDescriptorFetch != nil {
		s.OnDescriptorFetch()
	}
	xml, err := upnp.Render(s.cfg.Identity, s.advIP, s.httpPort)
	if err != nil {
		s.log.ErrorContext(r.Context(), "rendering description.xml failed", logging.Err(err))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	// Real Hue bridges and the confirmed-working ha-hue-entertainment emulator
	// serve description.xml as text/xml. application/xml is suspected to make the
	// Ambilight TV reject the descriptor and stop before POST /api.
	w.Header().Set("Content-Type", "text/xml")
	w.Header().Set("Server", upnp.ServerHeaderDefault)
	w.Header().Set("Cache-Control", "max-age=100")
	_, _ = io.WriteString(w, xml)
}

type pairingRequest struct {
	DeviceType        string `json:"devicetype"`
	GenerateClientKey bool   `json:"generateclientkey"`
}

func (s *Server) handlePairing(w http.ResponseWriter, r *http.Request) {
	var req pairingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 2, "/", "body contains invalid json")
		return
	}
	s.log.Info("pairing request", "device_type", req.DeviceType, "wants_clientkey", req.GenerateClientKey, netutil.Peer(r.RemoteAddr))

	// Pairing is auto-accepted, but only for the TV — never an arbitrary LAN
	// device. Non-TV requests get the standard CLIP v1 error 101.
	if !s.isTVRequest(r) {
		writeError(w, 101, "", "link button not pressed")
		return
	}

	// Idempotent: the TV polls POST /api rapidly; the existing credentials for a
	// devicetype are returned instead of minting (and persisting) a new user each
	// time. A first pairing is accepted immediately: relume-tv always auto-accepts,
	// so there is no link-button wait to emulate; returning 101 here only makes the
	// TV retry POST /api in a tight loop until it succeeds (it polls for ~30s).
	user, created, err := s.cfg.EnsureAPIUser(req.DeviceType, req.GenerateClientKey,
		func() string { return randomHex(16) }, // 32 characters
		func() string { return strings.ToUpper(randomHex(16)) })
	if err != nil {
		s.log.ErrorContext(r.Context(), "saving paired user failed", logging.Err(err))
		writeError(w, 901, "/", "internal error")
		return
	}
	success := map[string]string{"username": user.Username}
	if user.ClientKey != "" {
		success["clientkey"] = user.ClientKey
	}
	if created {
		s.log.Info("TV paired", "user", config.MaskToken(user.Username), "entertainment", req.GenerateClientKey)
	}
	writeJSON(w, []map[string]any{{"success": success}})
	if created && s.OnPair != nil {
		s.OnPair()
	}
}

// bridgeIDSuffix is the last 6 characters of the 16-hex bridge id — the short, stable
// identifier Hue uses in its mDNS instance name ("Philips Hue - XXXXXX"). Returns the
// whole id if it is somehow shorter than 6.
func bridgeIDSuffix(bridgeID string) string {
	if len(bridgeID) <= 6 {
		return bridgeID
	}
	return bridgeID[len(bridgeID)-6:]
}

// handleShortConfig returns the unauthenticated short config (identity check).
func (s *Server) handleShortConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.shortConfig())
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	writeJSON(w, s.fullConfig())
}

// fullConfig is the authenticated /api/{user}/config: the short config plus the
// fields a real bridge returns and a client may dereference without checking —
// its own whitelist entry, the clock, the network block, update/portal state.
func (s *Server) fullConfig() map[string]any {
	c := s.shortConfig()
	now := time.Now().UTC()
	const stamp = "2006-01-02T15:04:05"
	whitelist := map[string]any{}
	for _, u := range s.cfg.APIUsersSnapshot() {
		whitelist[u.Username] = map[string]any{
			"last use date": now.Format(stamp),
			"create date":   s.started.Format(stamp),
			"name":          u.DeviceType,
		}
	}
	netmask, gateway := s.network()
	c["whitelist"] = whitelist
	c["UTC"] = now.Format(stamp)
	c["localtime"] = now.Format(stamp)
	c["timezone"] = "Etc/UTC"
	c["linkbutton"] = false
	c["zigbeechannel"] = 25
	c["ipaddress"] = s.advIP
	c["netmask"] = netmask
	c["gateway"] = gateway
	c["dhcp"] = true
	c["proxyaddress"] = "none"
	c["proxyport"] = 0
	c["portalservices"] = false
	c["portalconnection"] = "disconnected"
	c["portalstate"] = map[string]any{
		"signedon": false, "incoming": false, "outgoing": false, "communication": "disconnected",
	}
	c["internetservices"] = map[string]any{
		"internet": "disconnected", "remoteaccess": "disconnected", "time": "disconnected", "swupdate": "disconnected",
	}
	c["swupdate2"] = map[string]any{
		"checkforupdate": false,
		"lastchange":     s.started.Format(stamp),
		"state":          "noupdates",
		"bridge":         map[string]any{"state": "noupdates", "lastinstall": s.started.Format(stamp)},
		"autoinstall":    map[string]any{"updatetime": "T14:00:00", "on": false},
	}
	c["backup"] = map[string]any{"status": "idle", "errorcode": 0}
	return c
}

// network returns the netmask of the interface carrying the advertised IP and a
// conventional gateway (the subnet's first host). Informational only; a bridge
// reports these and some clients read them. Falls back to a /24 when the
// interface cannot be resolved (tests, unusual hosts).
func (s *Server) network() (netmask, gateway string) {
	ip := net.ParseIP(s.advIP).To4()
	mask := net.CIDRMask(24, 32)
	if iface, err := netutil.InterfaceForIP(s.advIP); err == nil && ip != nil {
		if addrs, aerr := iface.Addrs(); aerr == nil {
			for _, a := range addrs {
				if ipn, ok := a.(*net.IPNet); ok && ipn.IP.Equal(ip) && len(ipn.Mask) == 4 {
					mask = ipn.Mask
				}
			}
		}
	}
	netmask = net.IP(mask).String()
	if ip == nil {
		return netmask, ""
	}
	gw := ip.Mask(mask)
	gw[3]++
	return netmask, gw.String()
}

// shortConfig builds the config object; modelid MUST be BSB002.
func (s *Server) shortConfig() map[string]any {
	id := s.cfg.Identity
	return map[string]any{
		// TV-visible bridge name. Append the bridge-id suffix so the bridge is
		// distinguishable in the TV's Ambilight+Hue picker instead of a bare "relume-tv".
		// NO spaces: the TV truncates the displayed bridge name at the first space, so
		// "relume-tv - XXXXXX" would show as just "relume-tv". A single token survives.
		"name":             "relume-tv-" + bridgeIDSuffix(id.BridgeID()),
		"datastoreversion": "131",
		"swversion":        "1967054020",
		"apiversion":       "1.67.0",
		"mac":              id.MAC(),
		"bridgeid":         id.BridgeID(),
		"factorynew":       false,
		"replacesbridgeid": nil,
		"modelid":          "BSB002",
		"starterkitid":     "",
	}
}

// handleDatastore returns the top-level structure that some clients query after
// pairing.
func (s *Server) handleDatastore(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	writeJSON(w, map[string]any{
		"lights":        s.lightsV1(),
		"groups":        s.groupsV1(),
		"config":        s.shortConfig(),
		"schedules":     map[string]any{},
		"scenes":        map[string]any{},
		"rules":         map[string]any{},
		"sensors":       map[string]any{},
		"resourcelinks": map[string]any{},
	})
}

// handleLights returns the lights of the Hue Bridge Pro (v1-translated) or an empty
// list if no backend is paired yet (M1).
func (s *Server) handleLights(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	writeJSON(w, s.lightsV1())
}

func (s *Server) handleLight(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	id := r.PathValue("id")
	lp := s.lightProvider()
	if lp == nil {
		writeError(w, 3, "/lights/"+id, "resource, /lights/"+id+", not available")
		return
	}
	lights, err := lp.LightsV1()
	if err != nil {
		s.log.Warn("reading lights from hue bridge pro failed", logging.Err(err))
		writeError(w, 901, "/lights/"+id, "hue bridge pro error")
		return
	}
	light, ok := lights[id]
	if !ok {
		writeError(w, 3, "/lights/"+id, "resource, /lights/"+id+", not available")
		return
	}
	writeJSON(w, light)
}

// handleSetLightState handles the REST control path: accept v1 state, translate
// it to v2 and forward it to the Hue Bridge Pro.
func (s *Server) handleSetLightState(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	id := r.PathValue("id")
	var state map[string]any
	if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
		writeError(w, 2, "/lights/"+id+"/state", "invalid json")
		return
	}
	lp := s.lightProvider()
	if lp == nil {
		writeError(w, 3, "/lights/"+id, "no hue bridge pro paired")
		return
	}
	// Defense in depth: restrict the per-light write to the TV's requested Ambilight
	// subset so an off-zone light is never driven — and, just as important, never
	// recorded in the ControlledSet that the restart/idle turn-off targets (the turn-off
	// must only ever touch driven lights). With no subset declared (AllowsMember true for
	// all) this is the previous behaviour. Mirrors the group-action fan-out gate. We
	// still return the normal v1 success so the TV sees no error and does not retry.
	// The gate runs before recordWriteTime/noteRESTDriving so a dropped off-zone write
	// is a true no-op: it neither counts as Ambilight activity (which would keep the
	// idle-off from firing) nor as REST driving.
	// An id outside the 16-bit range is dropped here too: uint16(70000) is
	// 4464, a different and possibly allowed light, so it must never reach
	// the write path.
	if n, err := strconv.Atoi(id); err == nil && (n < 0 || n > math.MaxUint16 || !s.AllowsMember(uint16(n))) {
		writeJSON(w, lightStateSuccess(id, state))
		return
	}
	s.recordWriteTime()
	if s.OnRESTControl != nil {
		s.OnRESTControl()
	}
	if s.EntertainmentMode && s.stream.noteRESTDriving() {
		s.log.Info("TV driving via per-light REST writes in entertainment mode, no DTLS stream opened " +
			"(not a fallback; the TV simply isn't streaming entertainment)")
	}
	// Optimistic: the provider queues the write and forwards it to the Hue Bridge Pro
	// asynchronously, so this returns immediately without blocking on the round-trip.
	if err := lp.SetLightV1(id, state); err != nil {
		s.log.Warn("setting light failed", "light_id", id, logging.Err(err))
		writeError(w, 901, "/lights/"+id+"/state", "hue bridge pro error")
		return
	}
	writeJSON(w, lightStateSuccess(id, state))
}

// lightStateSuccess builds the v1 light-state success body: one success entry per
// field that was set, the shape the TV expects back from a PUT /lights/{id}/state.
func lightStateSuccess(id string, state map[string]any) []map[string]any {
	resp := make([]map[string]any, 0, len(state))
	for k, v := range state {
		resp = append(resp, map[string]any{"success": map[string]any{
			"/lights/" + id + "/state/" + k: v,
		}})
	}
	return resp
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	writeJSON(w, s.groupsV1())
}

// groupsV1 is the v1 groups map: group 0 (every light) and the TV's entertainment
// group 1. Shared by GET /groups and the full datastore so both agree.
func (s *Server) groupsV1() map[string]any {
	lights := s.cachedLightsV1()
	return map[string]any{
		"0": s.bridgeGroup("0", lights),
		"1": s.bridgeGroup("1", lights),
	}
}

// cachedLightsV1 returns the lights without ever waiting on the Pro: the provider's
// last fetched list when it offers one, else the regular (possibly fetching)
// path. Group reads never touched the Pro before and must not start to.
func (s *Server) cachedLightsV1() map[string]any {
	lp := s.lightProvider()
	if lp == nil {
		return map[string]any{}
	}
	if c, ok := lp.(interface{ CachedLightsV1() (map[string]any, bool) }); ok {
		if lights, ok := c.CachedLightsV1(); ok {
			return lights
		}
		return map[string]any{}
	}
	return s.lightsV1()
}

// bridgeGroup renders one v1 group in the shape a real bridge returns. Group 0
// lists every light; group 1 lists the subset the TV declared for its Ambilight
// zone (everything until it declares one). The membership is echoed back rather
// than a constant empty array, so a client re-reading its group sees what it
// created (while the light list is still unknown it is empty either way).
func (s *Server) bridgeGroup(id string, lights map[string]any) map[string]any {
	groupType := "Entertainment"
	name := "relume-tv Entertainment"
	if id == "0" {
		groupType = "LightGroup"
		name = "Group 0"
	}
	members := groupLightIDs(lights, id == "1", s.requestedMembers())
	// Default: inactive stream. In entertainment mode, reflect the activation the TV
	// requested so it treats the stream as live and proceeds to open the DTLS
	// connection (which the :2100 receiver then services).
	var streamActive bool
	var streamOwner any
	if s.confirmsEntertainment() && id == "1" {
		active, owner := s.stream.snapshot()
		streamActive = active
		if owner != "" {
			streamOwner = owner
		}
	}
	anyOn, allOn := groupOnState(lights, members)
	g := map[string]any{
		"name":    name,
		"lights":  members,
		"sensors": []string{},
		"type":    groupType,
		"state":   map[string]any{"all_on": allOn, "any_on": anyOn},
		"recycle": false,
		"action": map[string]any{
			"on": anyOn, "bri": 254, "hue": 0, "sat": 0, "effect": "none",
			"xy": []float64{0.3127, 0.329}, "ct": 153, "alert": "none", "colormode": "xy",
		},
	}
	if id == "1" {
		g["class"] = "TV"
		g["locations"] = groupLocations(members)
		g["stream"] = map[string]any{
			"active":    streamActive,
			"owner":     streamOwner,
			"proxymode": "auto",
			"proxynode": "/bridge",
		}
	}
	return g
}

// requestedMembers returns the TV's declared entertainment subset, or nil when it
// has not declared one yet.
func (s *Server) requestedMembers() map[uint16]bool {
	s.reqMu.RLock()
	defer s.reqMu.RUnlock()
	return s.reqMembers
}

// groupLightIDs lists the v1 ids of a group in ascending numeric order: every
// light, or (for the entertainment group with a declared subset) only the members.
func groupLightIDs(lights map[string]any, entertainment bool, members map[uint16]bool) []string {
	ids := make([]int, 0, len(lights))
	for id := range lights {
		n, err := strconv.Atoi(id)
		if err != nil || n < 0 || n > math.MaxUint16 {
			continue
		}
		if entertainment && members != nil && !members[uint16(n)] {
			continue
		}
		ids = append(ids, n)
	}
	sort.Ints(ids)
	out := make([]string, len(ids))
	for i, n := range ids {
		out[i] = strconv.Itoa(n)
	}
	return out
}

// groupOnState folds the members' v1 on-state into the group's any_on / all_on.
func groupOnState(lights map[string]any, members []string) (anyOn, allOn bool) {
	allOn = len(members) > 0
	for _, id := range members {
		l, _ := lights[id].(map[string]any)
		st, _ := l["state"].(map[string]any)
		on, _ := st["on"].(bool)
		anyOn = anyOn || on
		allOn = allOn && on
	}
	return anyOn, allOn
}

// groupLocations synthesises entertainment positions for the members: evenly
// spread along the back wall (x from -1 to 1, y = 1, z = 0). The TV supplies the
// real geometry on its side; the bridge merely has to return one per light.
func groupLocations(members []string) map[string][]float64 {
	out := make(map[string][]float64, len(members))
	for i, id := range members {
		x := 0.0
		if n := len(members); n > 1 {
			x = -1 + 2*float64(i)/float64(n-1)
		}
		out[id] = []float64{math.Round(x*100) / 100, 1, 0}
	}
	return out
}

func (s *Server) handleGroup(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	id := r.PathValue("id")
	if id != "0" && id != "1" {
		writeError(w, 3, "/groups/"+id, "resource, /groups/"+id+", not available")
		return
	}
	writeJSON(w, s.bridgeGroup(id, s.cachedLightsV1()))
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	body, _ := io.ReadAll(r.Body)
	var g struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(body, &g)
	if s.confirmsEntertainment() {
		s.log.Info("entertainment group create requested by TV",
			"group_type", g.Type, "group_name", g.Name, "body", string(body))
	} else {
		s.log.Info("group create (not yet persisted)", "body", string(body))
	}
	// Honor the TV's group membership: the lights array is the subset of lights the TV
	// put in its Ambilight zone. Remember it (and push it to the streamer) so relume-tv
	// only ever drives those — lights in other rooms stay untouched. Gated on
	// type==Entertainment: the TV may also post a LightGroup (entertainment stickiness),
	// which must not clobber the entertainment subset.
	if g.Type == "Entertainment" {
		if ids, ok := parseGroupLights(body); ok {
			s.setRequestedMembers(ids)
			s.log.Info("TV requested light subset for the entertainment group", "light_ids", ids)
		}
	}
	writeJSON(w, []map[string]any{{"success": map[string]any{"id": "1"}}})
}

// handleGroupAction is the groups REST path (PUT /api/{user}/groups/{id}/action).
// The measured Ambilight TV drives lights exclusively via per-light
// PUT /lights/{id}/state and never uses this path, so on the happy path this handler
// is dormant (the recordGroupActionWrite tally, incremented in the request
// middleware, is the tripwire that surfaces the path being exercised at all).
//
// But rather than silently drop the write if some TV/firmware ever does use it, the
// action state is fanned out to every light relume-tv offers, reusing the same coalescing
// provider as per-light writes — so the lights follow either way. No-op until a Pro is
// paired or when the body carries no state.
func (s *Server) handleGroupAction(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	id := r.PathValue("id")
	body, _ := io.ReadAll(r.Body)

	var action map[string]any
	_ = json.Unmarshal(body, &action) // a malformed body leaves action nil → forwarded 0
	forwarded := 0
	if len(action) > 0 {
		// One inbound REST control call, regardless of the per-light fan-out below.
		if s.OnRESTControl != nil {
			s.OnRESTControl()
		}
		for v1id := range s.lightsV1() {
			// Defense in depth: restrict the fan-out to the TV's requested Ambilight
			// subset so a group action never reaches lights in other rooms. With no
			// subset declared (AllowsMember true for all) this is the previous behaviour.
			if n, err := strconv.Atoi(v1id); err == nil && (n < 0 || n > math.MaxUint16 || !s.AllowsMember(uint16(n))) {
				continue
			}
			s.ForwardLight(v1id, action)
			forwarded++
		}
		// A group action that reached lights is Ambilight activity like a per-light
		// write: without the stamp the idle-off monitor never arms for a TV that
		// drives by group action only.
		if forwarded > 0 {
			s.recordWriteTime()
		}
	}
	switch {
	case len(action) == 0:
		// Empty or unparseable body: there is nothing to apply. Don't log it as a
		// forward ("lights":0 would read like success); record it as the no-op it is.
		s.log.Info("group action with no actionable state, ignored", "group", id, "body", string(body))
	case forwarded == 0:
		// A real action arrived but there are no lights to apply it to (none paired yet
		// or the light list could not be read — lightsV1 warns separately on a read
		// error). Surface the no-op rather than letting "lights":0 read like success.
		s.log.Warn("group action received but no lights known to forward to (not applied)", "group", id, "body", string(body))
	default:
		s.log.Info("group action forwarded", "group", id, "lights", forwarded, "body", string(body))
	}
	writeJSON(w, []map[string]any{{"success": map[string]any{"/groups/" + id + "/action": "ok"}}})
}

// handleGroupUpdate intercepts, among other things, the stream activation
// (PUT /groups/{id} with {"stream":{"active":true}}) — the entry into the
// entertainment path (M4).
//
// In entertainment mode, a stream-activation PUT is confirmed with the real v1
// success shape ([{"success":{"/groups/1/stream/active":true}}]) and the group's
// stream state is updated, so the TV treats activation as accepted and goes on to
// open the DTLS stream (which the :2100 receiver services). In REST mode the legacy
// log-and-ack behavior is kept.
func (s *Server) handleGroupUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	id := r.PathValue("id")
	body, _ := io.ReadAll(r.Body)
	s.log.Info("group update", "group", id, "body", string(body))

	// A group update may carry a changed light subset (TV adds/removes a lamp from
	// its Ambilight zone via PUT /groups/{id} instead of recreating the group). Parse
	// it the same way as create; a stream-activation body (no lights array) returns
	// ok=false and never clears the known subset. Gated on id=="1" (the entertainment
	// group) so an update to any other group can't clobber the entertainment subset.
	if id == "1" {
		if ids, ok := parseGroupLights(body); ok {
			s.setRequestedMembers(ids)
			s.log.Info("TV changed light subset of the entertainment group", "group", id, "light_ids", ids)
		}
	}

	// Lazy fallback recovery: if a previous DTLS attempt latched the REST fallback
	// and the cooldown has since elapsed, an activation request re-enables
	// entertainment so the TV gets a real confirmation again (confirmsEntertainment
	// below then re-evaluates true). Gated on an actual activate request so a latched
	// fallback is not cleared by unrelated group updates.
	if s.EntertainmentMode {
		if active, ok := streamActiveFromBody(body); ok && active && s.stream.tryRecoverFallback() {
			s.log.Info("REST fallback recovered, re-honoring TV entertainment activation after cooldown")
		}
	}

	if s.confirmsEntertainment() {
		if active, ok := streamActiveFromBody(body); ok {
			owner := r.PathValue("user")
			s.stream.setActive(active, owner)
			s.log.Info("entertainment stream activation requested by TV",
				"group", id, "active", active, "user", config.MaskToken(owner))
			// Arm the fallback watchdog on activation (entertainment mode only): if the
			// TV confirms here but never opens the DTLS stream, relume-tv reverts to
			// REST-follow. A deactivation cancels any pending watchdog.
			if active {
				s.stream.armWatchdog(s.EntertainmentMode, s.log)
			} else {
				s.stream.disarmWatchdog()
			}
			writeJSON(w, []map[string]any{{"success": map[string]any{
				"/groups/" + id + "/stream/active": active,
			}}})
			return
		}
	}
	writeJSON(w, []map[string]any{{"success": map[string]any{"/groups/" + id: "ok"}}})
}

// streamActiveFromBody extracts stream.active from a group-update body. The bool
// return is the requested value; ok is false when the body carries no stream
// field (an ordinary group update, not a stream activation).
func streamActiveFromBody(body []byte) (active, ok bool) {
	var req struct {
		Stream *struct {
			Active *bool `json:"active"`
		} `json:"stream"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Stream == nil || req.Stream.Active == nil {
		return false, false
	}
	return *req.Stream.Active, true
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	writeJSON(w, map[string]any{
		"lights":        map[string]any{"available": 60, "total": 63},
		"sensors":       map[string]any{"available": 240, "total": 250},
		"groups":        map[string]any{"available": 60, "total": 64},
		"scenes":        map[string]any{"available": 172, "total": 200},
		"rules":         map[string]any{"available": 233, "total": 250},
		"schedules":     map[string]any{"available": 95, "total": 100},
		"resourcelinks": map[string]any{"available": 59, "total": 64},
		"streaming":     map[string]any{"available": 1, "total": 1, "channels": 20},
		"timezones":     map[string]any{"values": []string{"Etc/UTC"}},
	})
}

func (s *Server) handleEmptyCollection(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	writeJSON(w, map[string]any{})
}

// authorized checks whether the {user} from the path is a paired client.
func (s *Server) authorized(w http.ResponseWriter, r *http.Request) bool {
	user := r.PathValue("user")
	if !s.cfg.HasAPIUser(user) {
		writeError(w, 1, "/"+strings.TrimPrefix(r.URL.Path, "/api/"), "unauthorized user")
		return false
	}
	return true
}

// randomHex returns n random bytes hex-encoded. crypto/rand.Read never fails
// (it crashes the program instead), so there is no error to return.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes a CLIP-v1 error in the standard format.
func writeError(w http.ResponseWriter, typ int, address, description string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode([]map[string]any{{
		"error": map[string]any{"type": typ, "address": address, "description": description},
	}})
}
