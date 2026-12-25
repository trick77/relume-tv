package entertainment

import (
	"testing"

	"github.com/trick77/relume-tv/internal/huestream"
)

func TestToHueV1State_XY(t *testing.T) {
	// XY channel: A=x, B=y (16-bit), C=brightness (full)
	c := huestream.Channel{ID: 6, A: 0xFFFF, B: 0x8000, C: 0xFFFF}
	st := ToHueV1State(huestream.ColorSpaceXY, c)

	if st["on"] != true {
		t.Fatalf("on = %v", st["on"])
	}
	xy, ok := st["xy"].([]float64)
	if !ok || len(xy) != 2 {
		t.Fatalf("xy = %v", st["xy"])
	}
	if xy[0] < 0.999 || xy[0] > 1.0 {
		t.Errorf("x = %v, want ~1.0", xy[0])
	}
	if xy[1] < 0.49 || xy[1] > 0.51 {
		t.Errorf("y = %v, want ~0.5", xy[1])
	}
	if st["bri"] != 254 {
		t.Errorf("bri = %v, want 254", st["bri"])
	}

	// RGB colorspace (pure red) is converted to a valid xy + bri.
	st = ToHueV1State(huestream.ColorSpaceRGB, huestream.Channel{ID: 11, A: 0xFFFF})
	xy = st["xy"].([]float64)
	if xy[0] <= 0 || xy[0] > 1 || xy[1] < 0 || xy[1] > 1 {
		t.Fatalf("rgb xy out of range: %v", xy)
	}
	if bri, _ := st["bri"].(int); bri < 1 || bri > 254 {
		t.Fatalf("rgb bri out of range: %d", bri)
	}
}

// On the REST path a saturated colour must be as bright as on the DTLS path, where
// a full-scale component drives the lamp at full power. Luminance put blue at 6.
func TestToHueV1State_RGB_saturatedColoursAreFullBrightness(t *testing.T) {
	for name, c := range map[string]huestream.Channel{
		"red":   {A: 0xFFFF},
		"green": {B: 0xFFFF},
		"blue":  {C: 0xFFFF},
		"white": {A: 0xFFFF, B: 0xFFFF, C: 0xFFFF},
	} {
		if bri := ToHueV1State(huestream.ColorSpaceRGB, c)["bri"]; bri != 254 {
			t.Errorf("full-scale %s: bri = %v, want 254", name, bri)
		}
	}
	// Half-scale blue is half as bright, not near black.
	half := ToHueV1State(huestream.ColorSpaceRGB, huestream.Channel{C: 0x8000})["bri"].(int)
	if half < 120 || half > 135 {
		t.Errorf("half-scale blue: bri = %d, want about 127", half)
	}
}

// Black carries no colour: minimum brightness and no xy, never the out-of-gamut (0,0).
func TestToHueV1State_RGB_blackSendsNoColour(t *testing.T) {
	st := ToHueV1State(huestream.ColorSpaceRGB, huestream.Channel{})
	if _, has := st["xy"]; has {
		t.Errorf("black frame carries xy %v", st["xy"])
	}
	if st["bri"] != 1 || st["on"] != true {
		t.Errorf("black frame state = %v, want on at bri 1", st)
	}
}
