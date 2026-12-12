package huestream

import (
	"reflect"
	"testing"
)

// v1 frame: header + two 9-byte light records (lights 6 and 11), RGB.
func v1Frame() []byte {
	b := []byte("HueStream")
	b = append(b, 0x01, 0x00) // major 1, minor 0
	b = append(b, 0x07)       // sequence
	b = append(b, 0x00, 0x00) // reserved
	b = append(b, 0x00)       // colorspace RGB
	b = append(b, 0x00)       // reserved
	// light 6: type 0, id 0x0006, R=0xFFFF G=0x0000 B=0x8000
	b = append(b, 0x00, 0x00, 0x06, 0xFF, 0xFF, 0x00, 0x00, 0x80, 0x00)
	// light 11: type 0, id 0x000B, R=0x0000 G=0xFFFF B=0x0000
	b = append(b, 0x00, 0x00, 0x0B, 0x00, 0x00, 0xFF, 0xFF, 0x00, 0x00)
	return b
}

func TestParse_v1_RGB(t *testing.T) {
	f, err := Parse(v1Frame())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.Major != 1 || f.Sequence != 7 || f.ColorSpaceName() != "rgb" {
		t.Fatalf("header = %+v", f)
	}
	if len(f.Channels) != 2 {
		t.Fatalf("channels = %d, want 2", len(f.Channels))
	}
	if f.Channels[0] != (Channel{ID: 6, A: 0xFFFF, B: 0x0000, C: 0x8000}) {
		t.Fatalf("ch0 = %+v", f.Channels[0])
	}
	if f.Channels[1] != (Channel{ID: 11, A: 0x0000, B: 0xFFFF, C: 0x0000}) {
		t.Fatalf("ch1 = %+v", f.Channels[1])
	}
}

func TestEncode_v2_roundTrip(t *testing.T) {
	// Phase C streams v2 frames to the Pro: Encode must be the exact inverse of
	// Parse so the re-encoded frame decodes back identically.
	in := &Frame{
		Major:      2,
		Minor:      0,
		Sequence:   42,
		ColorSpace: ColorSpaceXY,
		ConfigID:   "abcdefab-1234-1234-1234-0123456789ab",
		Channels: []Channel{
			{ID: 0, A: 0x1111, B: 0x2222, C: 0x3333},
			{ID: 7, A: 0xFFFF, B: 0x0000, C: 0x8000},
		},
	}

	out, err := Parse(Encode(in))
	if err != nil {
		t.Fatalf("parse(encode): %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("round-trip: got %+v want %+v", out, in)
	}
}
