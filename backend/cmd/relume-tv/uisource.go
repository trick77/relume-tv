package main

import (
	"sync/atomic"
	"time"

	"github.com/trick77/relume-tv/internal/clipv1"
	"github.com/trick77/relume-tv/internal/config"
	"github.com/trick77/relume-tv/internal/entertainment"
	"github.com/trick77/relume-tv/internal/webui"
)

// uiSource adapts relume-tv's live state to webui.StateSource. It is read-only and
// exposes no secrets (app/client keys, cert fingerprint never leave the core).
type uiSource struct {
	cfg             *config.Config
	clip            *clipv1.Server
	liveColors      *liveColors
	frameStats      *frameStats
	proSendStats    *frameStats
	restRecvStats   *frameStats
	proStats        *proStats
	jitterStats     *jitterStats
	setup           *setupStatus
	streamer        *atomic.Pointer[entertainment.ProStreamer] // empty in REST mode and early in startup
	advName         string
	version         string
	started         time.Time
	smoothTauMs     int
	medianWindow    int
	medianThreshold int
}

func (u *uiSource) Version() string      { return u.version }
func (u *uiSource) StartedAt() time.Time { return u.started }

func (u *uiSource) ProInfo() (bool, string, string, string, bool) {
	p := u.cfg.GetPro()
	if p == nil {
		return false, "", "", "", false
	}
	return true, p.Name, p.Host, p.BridgeID, p.CertSHA256 != ""
}

func (u *uiSource) TVClients() []string            { return u.cfg.PairedDeviceTypes() }
func (u *uiSource) ModeInfo() (string, bool, bool) { return u.clip.UIStatus() }

// ForwardPath is how relume-tv reaches the Pro right now, "dtls" or "rest". Not
// ModeInfo's dtlsUp, which is the TV's stream to relume-tv: with that one up the Pro
// can still be on REST (no clientkey, DTLS refused).
func (u *uiSource) ForwardPath() string {
	if s := u.streamer.Load(); s != nil {
		return s.Path()
	}
	return "rest"
}

func (u *uiSource) BridgeName() string               { return u.advName }
func (u *uiSource) LastActivity() time.Time          { return u.clip.LastActivity() }
func (u *uiSource) LightsV1() (map[string]any, bool) { return u.clip.LightsV1Snapshot() }

// DrivenV1IDs returns the v1 light ids the TV is driving right now (seen within the
// liveColors freshness window). Empties soon after the stream stops, unlike the
// sticky ControlledSet — so the UI count and the manual flash reflect the live set.
func (u *uiSource) DrivenV1IDs() []string { return u.liveColors.DrivenV1IDs() }

func (u *uiSource) LiveColors() map[string]webui.LiveColor { return u.liveColors.Snapshot() }

func (u *uiSource) StreamFPS() int    { return u.frameStats.FPS() }
func (u *uiSource) ProSendFPS() int   { return u.proSendStats.FPS() }
func (u *uiSource) ProWriteRate() int { return u.proStats.writes.FPS() }

// RestRecvRate is the rate (per second) of inbound REST control calls the TV sends relume-tv
// (per-light state PUTs + group-action PUTs) — the REST-path counterpart to StreamFPS. 0
// unless the TV is driving over REST.
func (u *uiSource) RestRecvRate() int { return u.restRecvStats.FPS() }

// CoalesceRate is the rate (per second) of frames the optimistic REST path dropped
// because the Hue Bridge Pro could not keep up — healthy backpressure, not an error.
func (u *uiSource) CoalesceRate() int { return u.proStats.coalesces.FPS() }

// ForwardErrors is the cumulative count of failed REST writes to the Pro since
// start — the real failure signal (down Pro / 503 overflow).
// G115: a monotonic error counter. Reaching 2^63 would take longer than the
// hardware exists.
//
//nolint:gosec // G115
func (u *uiSource) ForwardErrors() int { return int(u.proStats.fwdErrs.Load()) }

// LastForwardErr is the time of the most recent failed REST write (zero if none),
// letting the UI decay the error warning once writes have been succeeding again.
func (u *uiSource) LastForwardErr() time.Time { return u.proStats.LastForwardErr() }

// SmoothingTauMs is the configured DTLS-path easing time constant in milliseconds
// (0 = smoothing off) — surfaced so the Stream card's tooltip can explain the jitter
// reduction without hardcoding it.
func (u *uiSource) SmoothingTauMs() int { return u.smoothTauMs }

// Jitter returns the latest incoming vs smoothed-sent brightness jump and whether the
// pair is fresh (false → UI longdash, i.e. not streaming to the Pro over DTLS).
func (u *uiSource) Jitter() (inBri, sentBri int, ok bool) { return u.jitterStats.Reduction() }

// MedianWindow / MedianThreshold are the configured gated median spike-filter knobs
// (window <= 1 = filter off) — surfaced so the Jitter-reduction card shows the spike
// count and settings only when the filter is enabled.
func (u *uiSource) MedianWindow() int    { return u.medianWindow }
func (u *uiSource) MedianThreshold() int { return u.medianThreshold }

// SpikesSuppressed is the latest per-window count of crass spikes the gated median
// filter dropped (0 when the filter is off or nothing was suppressed).
func (u *uiSource) SpikesSuppressed() int { return u.jitterStats.Spikes() }

// SetupComplete is the steady-state dashboard gate: the setup machine is done AND a
// Pro is paired AND a TV is paired. Deliberately NOT the live activity signal — once
// the setup is done, an idle/off TV must keep showing the dashboard, never flip back
// to the wizard. The machine starts done on a committed install and latches done at
// the first TV activity. Not the commit itself: when that write fails, the wizard
// has no step left to show, and the dashboard's live log is where the failed save
// (retried on every tick) is reported.
func (u *uiSource) SetupComplete() bool {
	return u.setup.CurrentStep() == stepDone && u.cfg.GetPro() != nil && len(u.cfg.PairedDeviceTypes()) > 0
}

// CurrentStep is the active wizard step from the backend state machine.
func (u *uiSource) CurrentStep() int { return u.setup.CurrentStep() }

// FirstRun reports whether this process began a fresh setup (no config file existed).
func (u *uiSource) FirstRun() bool { return u.cfg.FirstRun() }

// SetupInfo bundles the discovery preconditions and live setup signals for the wizard.
func (u *uiSource) SetupInfo() (discoveredHost string, bridgeIsPro, discoveryOK, proReachable, tvDescriptorSeen bool, precondMsg string) {
	discoveryOK, discoveredHost, bridgeIsPro, precondMsg = u.setup.Precond()
	proReachable = u.setup.ProReachable()
	tvDescriptorSeen = u.setup.TVDescriptorSeen()
	return discoveredHost, bridgeIsPro, discoveryOK, proReachable, tvDescriptorSeen, precondMsg
}

// PowerCycleSkipped reports whether the wizard skipped the Pro power cycle (TV already paired).
func (u *uiSource) PowerCycleSkipped() bool { return u.setup.PowerCycleSkipped() }

// Active reports whether the TV is currently driving any light — tied to the same
// 2s freshness window as the driven count, so the header "Active/Idle" state, the
// Lights "driven" count and the flash button stay consistent (no window where the
// header says Active while the count is 0).
func (u *uiSource) Active() bool {
	return len(u.liveColors.DrivenV1IDs()) > 0
}
