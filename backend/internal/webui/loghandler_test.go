package webui

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestLogHandler_TeesIntoHub(t *testing.T) {
	h := NewHub(16)
	base := slog.NewTextHandler(io.Discard, nil)
	log := slog.New(NewLogHandler(base, h))

	log.Info("hello", "k", "v")
	log.With("comp", "x").Warn("scoped")

	evs := h.Events()
	if len(evs) != 2 {
		t.Fatalf("events = %d, want 2: %+v", len(evs), evs)
	}
	if evs[0].Msg != "hello" || evs[0].Level != "INFO" {
		t.Fatalf("ev0 = %+v", evs[0])
	}
	if evs[1].Msg != "scoped" || evs[1].Level != "WARN" || evs[1].Attrs != "comp=x" {
		t.Fatalf("ev1 = %+v", evs[1])
	}
}

func TestLogHandler_Attrs(t *testing.T) {
	for _, tc := range []struct {
		args []any
		want string
	}{
		{[]any{"failures", 3, "ok", true}, "failures=3 ok=true"},
		{[]any{"last_err", "i/o timeout"}, `last_err="i/o timeout"`},
	} {
		h := NewHub(8)
		lh := NewLogHandler(slog.NewTextHandler(io.Discard, nil), h)
		rec := slog.NewRecord(time.Unix(0, 0).UTC(), slog.LevelInfo, "msg", 0)
		rec.Add(tc.args...)
		if err := lh.Handle(context.Background(), rec); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		evs := h.Events()
		if len(evs) != 1 || evs[0].Attrs != tc.want {
			t.Fatalf("events = %+v, want one with Attrs %q", evs, tc.want)
		}
	}
}
