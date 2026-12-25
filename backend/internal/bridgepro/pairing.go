package bridgepro

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/trick77/relume-tv/internal/config"
	"github.com/trick77/ship/kit/run"
)

// ErrPairingStalled ends a link-button wait whose attempts keep failing for another
// reason than the unpressed button.
var ErrPairingStalled = errors.New("hue bridge pro does not answer the pairing request")

// Pairer completes the Hue Bridge Pro pairing handshake on an already-pinned config
// shell (Host + CertSHA256 set, no keys yet). It polls Pair until the user taps the
// Pro's physical link button — the one step that cannot be automated — then fills in
// the app key, client key and, best-effort, the Pro's name and bridge id.
//
// It centralises the wait-for-button → set-keys → capture sequence that the serve
// auto-pairing and the setup command previously duplicated verbatim (the most
// correctness-sensitive code: it persists the credentials that authenticate every
// later request). Discovery and certificate pinning stay with the caller, whose retry
// policies for those steps differ. The seam fields (pair, capture) carry production
// defaults and are overridden in tests so the loop is exercisable without a live Pro.
type Pairer struct {
	// DeviceType is the application identifier sent to the Pro (e.g. "relume-tv#host").
	DeviceType string
	// Interval is the delay between link-button poll attempts.
	Interval time.Duration
	// FailLimit is how many attempts in a row may fail for another reason than the
	// unpressed button (connection refused, pin mismatch, unparseable answer) before
	// the wait gives up with that error. 0 never gives up.
	FailLimit int

	pair    func(pro *config.BridgePro, deviceType string) (*PairResult, error)
	capture func(pro *config.BridgePro)
}

// NewPairer builds a Pairer with the production seams: it pairs over the pinned
// HTTPS client and captures the Pro's name/id once paired.
func NewPairer(deviceType string) *Pairer {
	return &Pairer{
		DeviceType: deviceType,
		Interval:   3 * time.Second,
		FailLimit:  5,
		pair: func(pro *config.BridgePro, deviceType string) (*PairResult, error) {
			return Pair(HTTPClientFor(pro), pro.Host, deviceType)
		},
		capture: func(pro *config.BridgePro) {
			if name, id, err := New(pro).BridgeInfo(); err == nil {
				pro.Name, pro.BridgeID = name, id
			}
		},
	}
}

// WaitForLinkButton polls until pairing succeeds, ctx is cancelled, or — when
// deadline is non-zero — the deadline passes. On success it mutates pro in place
// (AppKey, ClientKey, Name, BridgeID) and returns it. onAttempt, if set, is called
// after each failed attempt with the zero-based attempt index and its error, for
// progress output.
//
// Only ErrLinkButton means "keep waiting for the tap". Any other failure counts
// toward FailLimit, and the wait then returns it wrapped in ErrPairingStalled: the
// Pro moved to another address or changed its certificate, and polling the pinned
// shell would never succeed. The caller discovers and pins again.
func (p *Pairer) WaitForLinkButton(ctx context.Context, pro *config.BridgePro, deadline time.Time, onAttempt func(attempt int, err error)) (*config.BridgePro, error) {
	failures := 0
	for attempt := 0; ; attempt++ {
		res, err := p.pair(pro, p.DeviceType)
		if err == nil {
			pro.AppKey = res.AppKey
			pro.ClientKey = res.ClientKey
			p.capture(pro)
			return pro, nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return nil, fmt.Errorf("pairing failed (press the Hue Bridge Pro link button in time): %w", err)
		}
		if errors.Is(err, ErrLinkButton) {
			failures = 0
		} else if failures++; p.FailLimit > 0 && failures >= p.FailLimit {
			return nil, fmt.Errorf("%w after %d attempts: %w", ErrPairingStalled, failures, err)
		}
		if onAttempt != nil {
			onAttempt(attempt, err)
		}
		if !run.Sleep(ctx, p.Interval) {
			return nil, ctx.Err()
		}
	}
}
