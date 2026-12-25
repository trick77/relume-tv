package bridgepro

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/trick77/relume-tv/internal/config"
)

// newTestPairer returns a Pairer whose pair attempt succeeds only on/after
// successOn (0-based) and whose capture is a no-op, so no network is touched.
func newTestPairer(successOn int, attempts *int) *Pairer {
	return &Pairer{
		DeviceType: "relume-tv#test",
		Interval:   time.Millisecond,
		capture:    func(*config.BridgePro) {},
		pair: func(*config.BridgePro, string) (*PairResult, error) {
			n := *attempts
			*attempts++
			if n >= successOn {
				return &PairResult{AppKey: "APP", ClientKey: "CLIENT"}, nil
			}
			return nil, fmt.Errorf("bridge: %w", ErrLinkButton)
		},
	}
}

// Failures that are not the unpressed button (the Pro moved, its certificate
// changed) end the wait with the real error, so the caller discovers again.
func TestPairer_givesUpWhenTheProStopsAnswering(t *testing.T) {
	refused := errors.New("connection refused")
	attempts := 0
	p := &Pairer{
		Interval: time.Millisecond, FailLimit: 3,
		capture: func(*config.BridgePro) {},
		pair: func(*config.BridgePro, string) (*PairResult, error) {
			attempts++
			return nil, refused
		},
	}
	var reported []error

	_, err := p.WaitForLinkButton(context.Background(), &config.BridgePro{Host: "h"}, time.Time{},
		func(_ int, e error) { reported = append(reported, e) })

	if !errors.Is(err, ErrPairingStalled) || !errors.Is(err, refused) {
		t.Fatalf("err = %v, want ErrPairingStalled carrying the cause", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3 (FailLimit)", attempts)
	}
	if len(reported) != 2 || !errors.Is(reported[0], refused) {
		t.Errorf("onAttempt errors = %v, want the cause for each retried attempt", reported)
	}
}

// An unpressed button between two other failures starts the count again: only
// failures in a row end the wait.
func TestPairer_linkButtonAnswerResetsTheFailureCount(t *testing.T) {
	answers := []error{
		errors.New("timeout"), errors.New("timeout"),
		fmt.Errorf("bridge: %w", ErrLinkButton),
		errors.New("timeout"), errors.New("timeout"),
		nil,
	}
	n := 0
	p := &Pairer{
		Interval: time.Millisecond, FailLimit: 3,
		capture: func(*config.BridgePro) {},
		pair: func(*config.BridgePro, string) (*PairResult, error) {
			err := answers[n]
			n++
			if err != nil {
				return nil, err
			}
			return &PairResult{AppKey: "APP", ClientKey: "CLIENT"}, nil
		},
	}

	pro, err := p.WaitForLinkButton(context.Background(), &config.BridgePro{Host: "h"}, time.Time{}, nil)

	if err != nil || pro.AppKey != "APP" {
		t.Fatalf("pro = %+v, err = %v; want a pairing on the sixth attempt", pro, err)
	}
}

func TestPairer_succeedsAfterLinkButtonPressed(t *testing.T) {
	// Given: the button is "pressed" on the third attempt
	attempts := 0
	p := newTestPairer(2, &attempts)
	var seen []int

	// When
	pro, err := p.WaitForLinkButton(context.Background(), &config.BridgePro{Host: "h"}, time.Time{},
		func(a int, _ error) { seen = append(seen, a) })

	// Then: keys are filled in and onAttempt fired for the two failures
	if err != nil {
		t.Fatalf("WaitForLinkButton: %v", err)
	}
	if pro.AppKey != "APP" || pro.ClientKey != "CLIENT" {
		t.Fatalf("keys not set: %+v", pro)
	}
	if len(seen) != 2 || seen[0] != 0 || seen[1] != 1 {
		t.Errorf("onAttempt indices = %v, want [0 1]", seen)
	}
}

func TestPairer_contextCancelStops(t *testing.T) {
	// Given: the button is never pressed
	attempts := 0
	p := newTestPairer(1_000_000, &attempts)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	// When / Then: the first failed attempt's select observes the cancellation
	_, err := p.WaitForLinkButton(ctx, &config.BridgePro{Host: "h"}, time.Time{}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
