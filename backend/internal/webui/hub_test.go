package webui

import (
	"testing"

	"github.com/trick77/ship/kit/waittest"
)

func TestHub_RingBufferDropsOldest(t *testing.T) {
	h := NewHub(2)
	h.PublishEvent(Event{Msg: "a"})
	h.PublishEvent(Event{Msg: "b"})
	h.PublishEvent(Event{Msg: "c"})
	got := h.Events()
	if len(got) != 2 || got[0].Msg != "b" || got[1].Msg != "c" {
		t.Fatalf("ring buffer = %+v, want [b c]", got)
	}
}

func TestHub_SnapshotEvictsWhenFull(t *testing.T) {
	// Given: a stalled subscriber whose buffer is full of events
	h := NewHub(8)
	ch, cancel, _ := h.Subscribe()
	defer cancel()
	flooded := make(chan struct{})
	go func() {
		for range subBuffer + 8 {
			h.PublishEvent(Event{Msg: "flood"})
		}
		close(flooded)
	}()
	waittest.Done(t, "PublishEvent returns on a full subscriber", flooded)

	// When
	h.SetSnapshot(Snapshot{Version: "fresh"})

	// Then: the fresh snapshot still landed (an event would have been dropped)
	for {
		select {
		case f := <-ch:
			if f.Kind == "snapshot" && f.Snapshot.Version == "fresh" {
				return
			}
		default:
			t.Fatal("snapshot dropped on a full subscriber; dashboard stays stale")
		}
	}
}
