package bridge

import (
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/trick77/relume-tv/internal/bridgepro"
)

// offFake records, for every SetLight call, the target UUID, the on-state and whether
// a colour was set.
type offFake struct {
	mu    sync.Mutex
	steps []offStep
}

type offStep struct {
	uuid    string
	on      bool
	colored bool
}

func (f *offFake) Lights() ([]bridgepro.Light, error) {
	return []bridgepro.Light{{ID: "uuid-1"}, {ID: "uuid-2"}, {ID: "uuid-3"}}, nil
}

func (f *offFake) SetLight(uuid string, body map[string]any) error {
	on, _ := body["on"].(map[string]any)
	onVal, _ := on["on"].(bool)
	_, hasColor := body["color"]
	f.mu.Lock()
	f.steps = append(f.steps, offStep{uuid: uuid, on: onVal, colored: hasColor})
	f.mu.Unlock()
	return nil
}

func TestTurnOffControlled_noControlledLightsIsNoop(t *testing.T) {
	fc := &offFake{}
	TurnOffControlled(fc, nil, "idle-off", nil) // unknown ambilight set → must not touch any light
	if len(fc.steps) != 0 {
		t.Fatalf("expected no writes when no controlled lights, got %+v", fc.steps)
	}
}

func TestTurnOffControlled_logsReasonLightAndError(t *testing.T) {
	var buf strings.Builder
	log := slog.New(slog.NewTextHandler(&buf, nil))

	TurnOffControlled(downClient{}, log, "idle-off", nil)
	if out := buf.String(); !strings.Contains(out, "reason=idle-off") {
		t.Errorf("skip line = %s", out)
	}
	buf.Reset()
	TurnOffControlled(downClient{}, log, "shutdown", []string{"uuid-2"})
	if out := buf.String(); !strings.Contains(out, `reason=shutdown light_uuid=uuid-2 err="pro unreachable"`) {
		t.Errorf("failure line = %s", out)
	}
}

func TestTurnOffControlled_touchesOnlyTargetUUIDs_notTheWholeHome(t *testing.T) {
	// Given: the Pro has three lights but the TV only drives uuid-2
	fc := &offFake{}

	// When
	TurnOffControlled(fc, nil, "shutdown", []string{"uuid-2"})

	// Then: a single off-write to uuid-2, no colour (no flashing) — uuid-1 and uuid-3
	// are never touched
	fc.mu.Lock()
	got := fc.steps
	fc.mu.Unlock()
	want := offStep{uuid: "uuid-2", on: false, colored: false}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("steps = %+v, want [%+v]", got, want)
	}
}
