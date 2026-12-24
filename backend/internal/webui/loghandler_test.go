package webui

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/trick77/ship/kit/logging"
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

// The live tail has no login: a secret in the message, a value, an error, a group or a
// With attr must not reach it.
func TestLogHandler_MasksSecrets(t *testing.T) {
	const secret = "hunter2"
	h := NewHub(8)
	log := slog.New(NewLogHandler(slog.NewTextHandler(io.Discard, nil), h))

	log.With("with", "Bearer "+secret).Info("get http://u:"+secret+"@pro/clip",
		"text", "Bearer "+secret,
		"err", errors.New("dial http://u:"+secret+"@pro/clip"),
		slog.Group("g", "auth", "Bearer "+secret))

	evs := h.Events()
	if len(evs) != 1 {
		t.Fatalf("events = %+v, want one", evs)
	}
	if strings.Contains(evs[0].Msg+evs[0].Attrs, secret) {
		t.Errorf("the secret reached the live tail: %+v", evs[0])
	}
	if !strings.Contains(evs[0].Msg, logging.Redacted) || strings.Count(evs[0].Attrs, logging.Redacted) != 4 {
		t.Errorf("event = %+v, want the message and four values masked", evs[0])
	}
}

func TestLogHandler_Attrs(t *testing.T) {
	for _, tc := range []struct {
		args []any
		want string
	}{
		{[]any{"failures", 3, "ok", true}, "failures=3 ok=true"},
		{[]any{"err", "i/o timeout"}, `err="i/o timeout"`},
		{[]any{"", slog.GroupValue(slog.String("ip", "192.0.2.1"), slog.Int("n", 1)), slog.Attr{}, "ok", true}, "ip=192.0.2.1 n=1 ok=true"},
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
