package clipv1

import (
	"io"
	"log/slog"
	"testing"

	"github.com/trick77/relume-tv/internal/config"
)

func TestUIStatus_RestByDefaultThenEntertainmentStreamUp(t *testing.T) {
	cfg := &config.Config{APIUsers: map[string]*config.APIUser{}}
	s := New(cfg, "127.0.0.1", 80, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if mode, dtlsUp, fallback := s.UIStatus(); mode != "rest" || dtlsUp || fallback {
		t.Fatalf("default: mode=%q dtlsUp=%v fallback=%v", mode, dtlsUp, fallback)
	}
	_, lightsOK := s.LightsV1Snapshot()
	_, uuidOK := s.UUIDForV1("1")
	if lightsOK || uuidOK {
		t.Fatal("light lookups ok before a Pro is wired")
	}

	s.EntertainmentMode = true
	s.MarkDTLSStreamUp()
	if mode, dtlsUp, fallback := s.UIStatus(); mode != "entertainment" || !dtlsUp || fallback {
		t.Fatalf("stream up: mode=%q dtlsUp=%v fallback=%v", mode, dtlsUp, fallback)
	}
}
