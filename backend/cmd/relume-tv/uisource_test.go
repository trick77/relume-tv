package main

import (
	"sync/atomic"
	"testing"

	"github.com/trick77/relume-tv/internal/entertainment"
)

// The UI serves before the streamer exists, and REST mode never has one.
func TestUISource_forwardPathWithoutAStreamer(t *testing.T) {
	var streamer atomic.Pointer[entertainment.ProStreamer]
	u := &uiSource{streamer: &streamer}
	if got := u.ForwardPath(); got != "rest" {
		t.Fatalf("no streamer: ForwardPath = %q, want rest", got)
	}
	streamer.Store(entertainment.NewProStreamer(nil, "", "", nil, nil, discardLogger()))
	if got := u.ForwardPath(); got != "rest" {
		t.Fatalf("idle streamer: ForwardPath = %q, want rest", got)
	}
}
