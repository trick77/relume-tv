package translate

import (
	"reflect"
	"testing"
)

func TestStateV1ToV2(t *testing.T) {
	// Given: a typical Ambilight v1 state with on/bri/xy/transitiontime
	v1 := map[string]any{
		"on":             true,
		"bri":            float64(254),
		"xy":             []any{0.3, 0.4},
		"transitiontime": float64(1),
	}

	// When
	v2 := StateV1ToV2(v1)

	// Then
	if !reflect.DeepEqual(v2["on"], map[string]any{"on": true}) {
		t.Errorf("on = %#v", v2["on"])
	}
	dim := v2["dimming"].(map[string]any)
	if dim["brightness"].(float64) != 100 {
		t.Errorf("brightness = %v, expected 100", dim["brightness"])
	}
	col := v2["color"].(map[string]any)["xy"].(map[string]any)
	if col["x"] != 0.3 || col["y"] != 0.4 {
		t.Errorf("xy = %#v", col)
	}
	dyn := v2["dynamics"].(map[string]any)
	if dyn["duration"] != 100 {
		t.Errorf("duration = %v, expected 100ms", dyn["duration"])
	}
}

// TestStateV1ToV2_typedXYAndBri: the entertainment decode path (entertainment.ToHueV1State)
// builds xy as a typed slice, not the []any a JSON-decoded TV REST PUT yields, and bri can
// arrive in any integer width. An unhandled type silently drops the value: the Pro then only
// gets on/bri and the lights keep their last colour ("stuck red").
func TestStateV1ToV2_typedXYAndBri(t *testing.T) {
	cases := []struct {
		name    string
		v1      map[string]any
		wantBri float64
	}{
		{"[]float64 xy, int bri", map[string]any{"on": true, "bri": 254, "xy": []float64{0.25, 0.625}}, 100},
		{"[]float32 xy, int64 bri", map[string]any{"on": true, "bri": int64(254), "xy": []float32{0.25, 0.625}}, 100},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v2 := StateV1ToV2(c.v1)

			colWrap, ok := v2["color"].(map[string]any)
			if !ok {
				t.Fatalf("color missing: %#v", v2)
			}
			col := colWrap["xy"].(map[string]any)
			if col["x"] != 0.25 || col["y"] != 0.625 {
				t.Errorf("xy = %#v", col)
			}
			dim, ok := v2["dimming"].(map[string]any)
			if !ok {
				t.Fatalf("dimming missing: %#v", v2)
			}
			if dim["brightness"].(float64) != c.wantBri {
				t.Errorf("brightness = %v, want %v", dim["brightness"], c.wantBri)
			}
		})
	}
}
