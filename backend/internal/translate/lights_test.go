package translate

import (
	"testing"

	"github.com/trick77/relume-tv/internal/bridgepro"
)

func colorLight(id, name string) bridgepro.Light {
	var l bridgepro.Light
	l.ID = id
	l.Metadata.Name = name
	l.On.On = true
	l.Dimming = &bridgepro.LightDimming{Brightness: 100}
	l.Color = &bridgepro.LightColor{}
	l.Color.XY.X = 0.5
	l.Color.XY.Y = 0.4
	l.ColorTemperature = &bridgepro.LightColorTemperature{Mirek: 300}
	return l
}

func TestLightsV1_filtersNonColorAndAssignsStableIDs(t *testing.T) {
	// Given: a color bulb, a CT-only bulb and an on/off device (unsorted by UUID)
	color := colorLight("bbbb-2", "Sofa")
	var ctOnly bridgepro.Light
	ctOnly.ID = "aaaa-1"
	ctOnly.Metadata.Name = "Decke"
	ctOnly.Dimming = &bridgepro.LightDimming{Brightness: 50}
	ctOnly.ColorTemperature = &bridgepro.LightColorTemperature{Mirek: 300}
	var plug bridgepro.Light
	plug.ID = "cccc-3"
	plug.Metadata.Name = "Stecker"

	// When (caller passes UUID-sorted order: aaaa, bbbb, cccc)
	lm := LightsV1([]bridgepro.Light{ctOnly, color, plug})

	// Then: only the color bulb is offered, at id 1
	if len(lm.V1) != 1 || lm.V1ToUUID["1"] != "bbbb-2" {
		t.Fatalf("expected only the color bulb at id 1, got %#v", lm.V1ToUUID)
	}
	light1 := lm.V1["1"].(map[string]any)
	if light1["name"] != "Sofa" || light1["type"] != "Extended color light" {
		t.Errorf("light1 = %#v", light1)
	}
	state1 := light1["state"].(map[string]any)
	if state1["colormode"] != "xy" || state1["bri"] != 254 {
		t.Errorf("state wrong: %#v", state1)
	}
}
