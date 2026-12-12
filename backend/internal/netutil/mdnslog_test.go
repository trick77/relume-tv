package netutil

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestMDNSLogger_bindFailuresWarnTheRestDebugs(t *testing.T) {
	// Given
	var buf bytes.Buffer
	l := MDNSLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	// When
	l.Printf("[INFO] mdns: Closing client {true false ...}")
	l.Printf("[ERR] mdns: Failed to handle query: [ERR] mdns: support for DNS requests with high truncated bit not implemented: {...}")
	l.Printf("[ERR] mdns: Failed to bind to udp4 port: address in use")

	// Then: Closing client dropped, the query failure at DEBUG, the bind failure at WARN
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "level=DEBUG") || !strings.Contains(lines[1], "level=WARN") {
		t.Errorf("levels wrong:\n%s", buf.String())
	}
}
