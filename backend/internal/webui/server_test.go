package webui

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/trick77/ship/kit/waittest"
)

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestServer_StateEndpoint(t *testing.T) {
	hub := NewHub(8)
	srv := NewServer(":0", hub, fakeSource{}, discardLog())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.Version != "1.4.2" {
		t.Fatalf("snapshot = %+v", snap)
	}
	body := strings.ToLower(rec.Body.String())
	for _, banned := range []string{"appkey", "clientkey", "certsha", "psk", "username"} {
		if strings.Contains(body, banned) {
			t.Fatalf("state leaked %q: %s", banned, rec.Body.String())
		}
	}
}

func TestServer_PeriodicSnapshotPublished(t *testing.T) {
	hub := NewHub(8)
	srv := NewServer(":0", hub, fakeSource{}, discardLog())
	srv.snapInterval = 10 * time.Millisecond

	ch, cancel, _ := hub.Subscribe()
	defer cancel()

	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()
	go srv.runSnapshotLoop(ctx)

	guard := waittest.Context(t)
	for {
		select {
		case f := <-ch:
			if f.Kind == "snapshot" && f.Snapshot != nil && f.Snapshot.Version == "1.4.2" {
				return // a snapshot was published over time, not just on connect
			}
		case <-guard.Done():
			t.Fatal("periodic snapshot frame: not reached — dashboard would not update live")
		}
	}
}

func TestServer_SSEReplaysSnapshotThenTail(t *testing.T) {
	// Given: events buffered before the client connects
	hub := NewHub(8)
	hub.PublishEvent(Event{Msg: "a"})
	hub.PublishEvent(Event{Msg: "b"})
	srv := httptest.NewServer(NewServer(":0", hub, fakeSource{}, discardLog()).Handler())
	defer srv.Close()

	// When
	req, _ := http.NewRequestWithContext(waittest.Context(t), http.MethodGet, srv.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}

	// Then: the snapshot first, then the tail oldest first
	var got []string
	sc := bufio.NewScanner(resp.Body)
	for len(got) < 3 && sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var f Frame
		if err := json.Unmarshal([]byte(data), &f); err != nil {
			t.Fatalf("decode %q: %v", data, err)
		}
		if f.Kind == "event" {
			got = append(got, f.Event.Msg)
		} else {
			got = append(got, f.Kind)
		}
	}
	if strings.Join(got, ",") != "snapshot,a,b" {
		t.Fatalf("frames = %v, want [snapshot a b]", got)
	}
}

// A zero ReadHeaderTimeout means "no limit", the slow-loris exposure; a WriteTimeout
// would truncate the SSE stream.
func TestNewHTTPServerSetsHeaderTimeoutOnly(t *testing.T) {
	s := &Server{addr: ":0"}
	srv := s.newHTTPServer()

	if srv.ReadHeaderTimeout == 0 {
		t.Error("ReadHeaderTimeout is 0, which means no limit")
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0: it would truncate the SSE stream", srv.WriteTimeout)
	}
}

func TestServer_PanicKeepsSecurityHeaders(t *testing.T) {
	srv := NewServer(":0", NewHub(8), fakeSource{}, discardLog())
	h := srv.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("no Content-Security-Policy on the 500")
	}
}

func TestServer_RunStopsWithOpenEventStream(t *testing.T) {
	// Given: a running UI server with a connected SSE client
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	srv := NewServer(addr, NewHub(8), fakeSource{}, discardLog())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	var resp *http.Response
	waittest.For(t, "UI server accepts connections", func() bool {
		resp, err = http.Get("http://" + addr + "/api/events")
		return err == nil
	})
	defer func() { _ = resp.Body.Close() }()

	// When
	start := time.Now()
	cancel()

	// Then: the open stream ends with the server instead of holding the drain. The
	// bound sits just below the 3 s drain (httpx.Serve in Run): waiting it out is
	// the defect this test exists to catch.
	if err := waittest.Recv(t, "Run returned", done); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if d := time.Since(start); d >= 2500*time.Millisecond {
		t.Errorf("Run took %s: it waited out the 3 s drain instead of closing the open stream", d)
	}
}

type noFlushWriter struct{ http.ResponseWriter }

func TestServer_SSEWithoutFlushIs500(t *testing.T) {
	srv := NewServer(":0", NewHub(8), fakeSource{}, discardLog())
	rec := httptest.NewRecorder()
	srv.handleEvents(noFlushWriter{rec}, httptest.NewRequest(http.MethodGet, "/api/events", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", rec.Code)
	}
}

func TestServer_SSEEndsOnClosedHub(t *testing.T) {
	// Given: a hub already closed for shutdown
	hub := NewHub(8)
	hub.Close()
	srv := NewServer(":0", hub, fakeSource{}, discardLog())

	// When / Then: the handler paints and returns instead of waiting on a nil channel
	done := make(chan struct{})
	go func() {
		srv.handleEvents(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/events", nil))
		close(done)
	}()
	waittest.Done(t, "stream on a closed hub ends", done)
}
