package main

import (
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trick77/relume-tv/internal/config"
)

// newTestSetup builds a setupStatus over a fresh (uncommitted) temp config, with a
// controllable active() signal and a commit counter.
func newTestSetup(t *testing.T) (*setupStatus, *config.Config, *bool, *int) {
	t.Helper()
	cfg, err := config.Load(filepath.Join(t.TempDir(), "relume-tv.json"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	active := false
	commits := 0
	st := newSetupStatus(cfg, func() bool { return active },
		func() error { commits++; return cfg.Commit() },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return st, cfg, &active, &commits
}

func pairPro(t *testing.T, cfg *config.Config) {
	t.Helper()
	if err := cfg.SetPro(&config.BridgePro{Host: "10.0.0.5", AppKey: "k"}); err != nil {
		t.Fatalf("SetPro: %v", err)
	}
}

func pairTV(t *testing.T, cfg *config.Config) {
	t.Helper()
	if err := cfg.AddAPIUser(&config.APIUser{Username: "u1", DeviceType: "TV#x"}); err != nil {
		t.Fatalf("AddAPIUser: %v", err)
	}
}

// A finished install shows the dashboard at once, with an idle TV and before the Pro
// was checked. A file that lacks the Pro or the TV runs the wizard to its end: at
// stepDone it would show every step ticked while pairing waits for the link button.
func TestSetup_CommittedConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pro, tv bool
		start   int
		finish  func(st *setupStatus, cfg *config.Config)
	}{
		{name: "complete", pro: true, tv: true, start: stepDone},
		{name: "Pro removed", tv: true, start: stepPairPro, finish: func(st *setupStatus, cfg *config.Config) {
			pairPro(t, cfg)
			st.recomputeNow()
			st.setReachable(true)
		}},
		{name: "TV removed", pro: true, start: stepProPowerOff, finish: func(st *setupStatus, cfg *config.Config) {
			st.setReachable(true)
			st.setReachable(false)
			pairTV(t, cfg)
			st.recomputeNow()
			st.setReachable(true)
		}},
		{name: "both removed", start: stepPairPro, finish: func(st *setupStatus, cfg *config.Config) {
			pairPro(t, cfg)
			pairTV(t, cfg)
			st.setReachable(true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: a config file on disk
			path := filepath.Join(t.TempDir(), "relume-tv.json")
			stored, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.pro {
				pairPro(t, stored)
			}
			if tc.tv {
				pairTV(t, stored)
			}
			if err := stored.Commit(); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}

			// When
			active := false
			st := newSetupStatus(cfg, func() bool { return active }, cfg.Commit, discardLogger())

			// Then
			ui := &uiSource{cfg: cfg, setup: st}
			if got := st.CurrentStep(); got != tc.start {
				t.Fatalf("start step = %d, want %d", got, tc.start)
			}
			if ui.SetupComplete() != (tc.start == stepDone) {
				t.Fatalf("SetupComplete = %v at step %d", ui.SetupComplete(), tc.start)
			}
			if tc.finish == nil {
				return
			}
			tc.finish(st, cfg)
			if got := st.CurrentStep(); got != stepAssignBulbs {
				t.Fatalf("step after pairing again = %d, want %d", got, stepAssignBulbs)
			}
			active = true
			st.recomputeNow()
			if !ui.SetupComplete() || !st.committed {
				t.Fatalf("SetupComplete = %v, committed = %v after the last step", ui.SetupComplete(), st.committed)
			}
			again, err := config.Load(path)
			if err != nil || again.GetPro() == nil || len(again.PairedDeviceTypes()) == 0 {
				t.Fatalf("pairings not on disk after the wizard (err = %v)", err)
			}
		})
	}
}

// With the wizard rerun on a config that is already on disk, the watcher must still
// use the setup cadence, or a power cycle takes a minute to be noticed.
func TestProWatcher_setupCadenceOnACommittedConfig(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "relume-tv.json"))
	if err != nil {
		t.Fatal(err)
	}
	pairPro(t, cfg)
	if err := cfg.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	active := true
	st := newSetupStatus(cfg, func() bool { return active }, cfg.Commit, discardLogger())
	w := &proWatcher{cfg: cfg}
	w.driveSetup(st)
	if got := w.checkInterval(); got != setupWatcherInterval {
		t.Fatalf("interval during the wizard = %v, want %v", got, setupWatcherInterval)
	}

	pairTV(t, cfg)
	st.setReachable(true)
	if got := w.checkInterval(); got != time.Minute {
		t.Fatalf("interval after the wizard = %v, want 1m", got)
	}
}

// TestSetup_PowerOffNoFlickerWhenProUpAtStart is advisor blocking #1: at the power-off
// step (now step 2, right after pairing) with the Pro reachable (the normal state), the
// machine must NOT advance — it waits for the reachable->unreachable transition.
func TestSetup_PowerOffNoFlickerWhenProUpAtStart(t *testing.T) {
	st, cfg, _, _ := newTestSetup(t)
	pairPro(t, cfg)
	st.recomputeNow() // step 1 -> 2 (power-off)
	if got := st.CurrentStep(); got != stepProPowerOff {
		t.Fatalf("step = %d, want %d (at power-off step)", got, stepProPowerOff)
	}
	// The poller reports the Pro is up (t=0): must stay, no flicker forward.
	st.setReachable(true)
	if got := st.CurrentStep(); got != stepProPowerOff {
		t.Fatalf("step flickered to %d on a reachable Pro; must stay at power-off", got)
	}
	st.setReachable(true) // still up
	if got := st.CurrentStep(); got != stepProPowerOff || st.PowerCycleSkipped() {
		t.Fatalf("step = %d, skipped = %v on a still-reachable Pro; want power-off step, not skipped", got, st.PowerCycleSkipped())
	}
}

// TestSetup_FullHappyPath walks all six steps in order (pair → power-off → reboot →
// scan → power-on → assign) and asserts the deferred commit fires exactly once.
func TestSetup_FullHappyPath(t *testing.T) {
	st, cfg, active, commits := newTestSetup(t)
	if got := st.CurrentStep(); got != stepPairPro {
		t.Fatalf("initial step = %d, want %d", got, stepPairPro)
	}

	// Step 1 -> 2: Pro paired.
	pairPro(t, cfg)
	st.recomputeNow()
	if got := st.CurrentStep(); got != stepProPowerOff {
		t.Fatalf("after pairing step = %d, want %d", got, stepProPowerOff)
	}

	// Step 2 -> 3: Pro confirmed up, then powered off.
	st.setReachable(true)
	st.setReachable(false)
	if got := st.CurrentStep(); got != stepRebootTV {
		t.Fatalf("after power-off step = %d, want %d", got, stepRebootTV)
	}

	// Step 3 -> 4: the TV rebooted and fetched the descriptor.
	st.markTVDescriptorSeen()
	if got := st.CurrentStep(); got != stepTVScan {
		t.Fatalf("after descriptor step = %d, want %d", got, stepTVScan)
	}

	// Step 4 -> 5: the TV pairs while the Pro is off.
	pairTV(t, cfg)
	st.recomputeNow()
	if got := st.CurrentStep(); got != stepProPowerOn {
		t.Fatalf("after TV pairing step = %d, want %d", got, stepProPowerOn)
	}

	// Step 5 -> 6: the Pro comes back.
	st.setReachable(true)
	if got := st.CurrentStep(); got != stepAssignBulbs {
		t.Fatalf("after power-on step = %d, want %d", got, stepAssignBulbs)
	}
	if *commits != 0 {
		t.Fatalf("committed before the final step (%d commits)", *commits)
	}

	// Step 6 -> done: first TV activity drives the lights.
	*active = true
	st.recomputeNow()
	if got := st.CurrentStep(); got != stepDone {
		t.Fatalf("after first activity step = %d, want stepDone", got)
	}
	if *commits != 1 {
		t.Fatalf("commit count = %d, want exactly 1", *commits)
	}
	if !cfg.Committed() {
		t.Fatal("config not committed at setup completion")
	}

	// Idempotent: further signals must not re-commit.
	st.recomputeNow()
	st.setReachable(false)
	if *commits != 1 {
		t.Fatalf("commit fired again: count = %d", *commits)
	}
}

// A commit that fails at completion is tried again on the next signal, until the
// config is on disk.
func TestSetup_FailedCommitIsRetried(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "relume-tv.json"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	fail := true
	commits := 0
	var logged strings.Builder
	st := newSetupStatus(cfg, func() bool { return true },
		func() error {
			commits++
			if fail {
				return errors.New("disk full")
			}
			return cfg.Commit()
		},
		slog.New(slog.NewTextHandler(&logged, nil)))
	pairTV(t, cfg)
	pairPro(t, cfg)
	st.setReachable(true) // TV already paired, Pro up, lights driven: straight to done

	if got := st.CurrentStep(); got != stepDone {
		t.Fatalf("step = %d, want stepDone", got)
	}
	if commits != 1 || cfg.Committed() {
		t.Fatalf("commits = %d, committed = %v; want one failed attempt", commits, cfg.Committed())
	}
	// The wizard has no step left: the UI shows the dashboard, whose live log
	// carries the failed save.
	if ui := (&uiSource{cfg: cfg, setup: st}); !ui.SetupComplete() {
		t.Fatal("SetupComplete is false after the last step: the UI would show a wizard with nothing to do")
	}
	st.setReachable(true) // a tick that fails the same way
	if commits != 2 {
		t.Fatalf("commits = %d, want a retry on the tick", commits)
	}
	if n := strings.Count(logged.String(), "disk full"); n != 1 {
		t.Fatalf("the same failure logged %d times, want once", n)
	}

	fail = false
	st.setReachable(true) // the next watcher tick
	if commits != 3 || !cfg.Committed() {
		t.Fatalf("commits = %d, committed = %v; want the retry to persist", commits, cfg.Committed())
	}
	st.setReachable(true)
	if commits != 3 {
		t.Fatalf("committed again after success: %d", commits)
	}
}

// setOnChange runs while autoPairPro already reports through notifyChange.
func TestSetup_OnChangeIsSafeAgainstConcurrentNotify(t *testing.T) {
	st, _, _, _ := newTestSetup(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			st.setPrecond(false, "", false, "no bridge")
		}
	}()
	for range 100 {
		st.setOnChange(func() {})
	}
	<-done
}

func TestSetup_TVPairingSkipsMissedRebootSignal(t *testing.T) {
	st, cfg, _, commits := newTestSetup(t)
	pairPro(t, cfg)
	st.recomputeNow()
	st.setReachable(true)
	st.setReachable(false)
	if got := st.CurrentStep(); got != stepRebootTV {
		t.Fatalf("after Pro power-off step = %d, want reboot step", got)
	}

	// The TV's descriptor fetch can be missed (fetched before step 3), but its
	// pairing still proves it found this bridge. Pairing must advance setup.
	pairTV(t, cfg)
	st.recomputeNow()
	if got := st.CurrentStep(); got != stepProPowerOn {
		t.Fatalf("after TV pairing step = %d, want Pro power-on step", got)
	}
	if st.PowerCycleSkipped() {
		t.Fatal("the Pro was powered off: the power cycle was not skipped")
	}
	if *commits != 0 {
		t.Fatal("setup committed before the Pro returned and lights were driven")
	}
}

func TestSetup_TVPairingBeforeProPairingSkipsPowerCycle(t *testing.T) {
	st, cfg, _, _ := newTestSetup(t)
	pairTV(t, cfg)
	st.recomputeNow()
	if got := st.CurrentStep(); got != stepPairPro {
		t.Fatalf("before Pro pairing step = %d, want Pro pairing step", got)
	}

	pairPro(t, cfg)
	st.recomputeNow()
	if got := st.CurrentStep(); got != stepProPowerOn {
		t.Fatalf("after both devices paired step = %d, want Pro power-on step", got)
	}
	if !st.PowerCycleSkipped() {
		t.Fatal("TV paired before step 2: the power cycle must be reported as skipped")
	}
}

// TestSetup_DescriptorIgnoredBeforeRebootStep is advisor blocking #1: a descriptor fetch
// arriving before the reboot step (now step 3) must NOT latch and skip it.
func TestSetup_DescriptorIgnoredBeforeRebootStep(t *testing.T) {
	st, cfg, _, _ := newTestSetup(t)
	// TV probes the descriptor during ordinary discovery, at step 1.
	st.markTVDescriptorSeen()
	if st.TVDescriptorSeen() {
		t.Fatal("descriptor latched at step 1")
	}
	// Pair: step 1 -> 2 (power-off).
	pairPro(t, cfg)
	st.recomputeNow()
	// Probe at step 2 — still ignored (reboot is step 3).
	st.markTVDescriptorSeen()
	if st.TVDescriptorSeen() {
		t.Fatal("descriptor latched at the power-off step — would skip the reboot step")
	}
	// Power-off transition -> step 3 (reboot): no stale latch skips it.
	st.setReachable(true)
	st.setReachable(false)
	if got := st.CurrentStep(); got != stepRebootTV {
		t.Fatalf("step = %d, want %d (reboot)", got, stepRebootTV)
	}
}
