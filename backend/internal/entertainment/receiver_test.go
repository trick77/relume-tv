package entertainment

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
	"github.com/trick77/ship/kit/waittest"

	"github.com/trick77/relume-tv/internal/huestream"
)

// TestReceiver_decodesStreamOverDTLS drives the receiver end-to-end: a pion DTLS
// client authenticates with the PSK and streams a HueStream v1 frame, and the
// receiver decrypts + decodes it (observed via OnFrame).
func TestReceiver_decodesStreamOverDTLS(t *testing.T) {
	const identity = "tvuser"
	psk := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C}
	port := freeUDPPort(t)

	frames := make(chan *huestream.Frame, 4)
	r := &Receiver{
		bindIP: "127.0.0.1",
		Port:   port,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		lookup: func(id string) ([]byte, bool) {
			if id == identity {
				return psk, true
			}
			return nil, false
		},
		OnFrame: func(_ string, f *huestream.Frame) { frames <- f },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- r.Run(ctx) }()

	// Wait for the listener to come up: a DTLS-PSK client completes its handshake.
	var conn *dtls.Conn
	waitDTLSReady(t, runErr, func(hctx context.Context) error {
		// SA1019: pion/dtls v3 deprecates Dial and Config in favour of the
		// options API. Migrating the test client is a behaviour change to the
		// DTLS handshake path and belongs in its own change, not a lint pass.
		//nolint:staticcheck // SA1019: deliberate, see above
		c, err := dtls.Dial("udp",
			&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port},
			&dtls.Config{ //nolint:staticcheck // SA1019
				PSK:                  func([]byte) ([]byte, error) { return psk, nil },
				PSKIdentityHint:      []byte(identity),
				CipherSuites:         []dtls.CipherSuiteID{dtls.TLS_PSK_WITH_AES_128_GCM_SHA256},
				ExtendedMasterSecret: dtls.DisableExtendedMasterSecret,
			})
		if err != nil {
			return err
		}
		// pion's Dial does not handshake; the handshake is the readiness check.
		if err := c.HandshakeContext(hctx); err != nil {
			_ = c.Close()
			return err
		}
		conn = c
		return nil
	})
	defer conn.Close()

	if _, err := conn.Write(v1FrameLightsSixEleven()); err != nil {
		t.Fatalf("write frame: %v", err)
	}

	f := waittest.Recv(t, "decoded frame", frames)
	if len(f.Channels) != 2 || f.Channels[0].ID != 6 || f.Channels[1].ID != 11 {
		t.Fatalf("decoded channels = %+v", f.Channels)
	}
}

// freeUDPPort returns a loopback UDP port that was free a moment ago. Receiver.Run
// maps port 0 to its default, so the test picks the port and passes it in.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick udp port: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port
}

// dtlsAttempt bounds one readiness handshake, so a datagram sent before the
// listener was up costs one retry, not the whole hang guard.
const dtlsAttempt = 500 * time.Millisecond

// waitDTLSReady retries a DTLS handshake (try) until one completes; the listener
// comes up asynchronously in Run. It fails the test at once when Run returned
// (e.g. the port picked by freeUDPPort was taken meanwhile), and after
// waittest.HangGuard otherwise.
func waitDTLSReady(t *testing.T, runErr <-chan error, try func(context.Context) error) {
	t.Helper()
	guard := waittest.Context(t)
	var last error
	defer func() {
		if t.Failed() && last != nil {
			t.Logf("last handshake attempt: %v", last)
		}
	}()
	waittest.For(t, "dtls receiver ready", func() bool {
		select {
		case err := <-runErr:
			t.Fatalf("receiver Run returned early: %v", err)
		default:
		}
		ctx, cancel := context.WithTimeout(guard, dtlsAttempt)
		defer cancel()
		last = try(ctx)
		return last == nil
	})
}

// eventLog records OnStreamStart/OnStreamStop calls in order.
type eventLog struct {
	mu     sync.Mutex
	events []string
	ch     chan string
}

func newEventLog() *eventLog { return &eventLog{ch: make(chan string, 16)} }

func (l *eventLog) add(e string) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
	l.ch <- e
}

func (l *eventLog) wait(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-l.ch:
		if got != want {
			t.Fatalf("event = %q, want %q (all so far: %v)", got, want, l.all())
		}
	case <-time.After(waittest.HangGuard):
		t.Fatalf("timed out waiting for event %q (all so far: %v)", want, l.all())
	}
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func TestReceiver_idleSessionClosesAndFiresStopOnce(t *testing.T) {
	// Given: a receiver with a short idle timeout and a TV that connects but sends
	// nothing (the read deadline is armed from the start, no frame needed)
	events := newEventLog()
	r := &Receiver{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdleTimeout:   50 * time.Millisecond,
		OnStreamStart: func(string) { events.add("start") },
		OnStreamStop:  func(string) { events.add("stop") },
	}
	client, server := net.Pipe()
	defer client.Close()
	handleDone := make(chan struct{})
	go func() { r.handle(context.Background(), server); close(handleDone) }()
	events.wait(t, "start")

	// When: no frame arrives (the client never closes)

	// Then: the session ends on its own and OnStreamStop fires exactly once
	events.wait(t, "stop")
	waittest.Done(t, "handle returned after the idle timeout", handleDone)
	if got := events.all(); len(got) != 2 {
		t.Fatalf("events = %v; want exactly [start stop]", got)
	}
}

func TestReceiver_newSessionStopsThePreviousOneBeforeStarting(t *testing.T) {
	// Given: a live TV session that never sends a close_notify
	events := newEventLog()
	r := &Receiver{
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdleTimeout:   time.Minute, // idle must not be what ends the first session
		OnStreamStart: func(remote string) { events.add("start " + remote) },
		OnStreamStop:  func(remote string) { events.add("stop " + remote) },
	}
	clientA, serverA := net.Pipe()
	defer clientA.Close()
	go r.handle(context.Background(), serverA)
	events.wait(t, "start "+serverA.RemoteAddr().String())

	// When: a second handshake completes while the first is still open
	clientB, serverB := net.Pipe()
	doneB := make(chan struct{})
	go func() { r.handle(context.Background(), serverB); close(doneB) }()

	// Then: the first session is stopped before the second starts (never
	// interleaved, so the streamer's Stop cannot tear down the new Pro path)
	events.wait(t, "stop "+serverA.RemoteAddr().String())
	events.wait(t, "start "+serverB.RemoteAddr().String())

	clientB.Close()
	events.wait(t, "stop "+serverB.RemoteAddr().String())
	waittest.Done(t, "second session handle returned", doneB)
}

// A blocked sink must not stall the DTLS reader: frames are dropped, some still pass.
func TestReceiver_slowSinkDropsFramesWithoutBlocking(t *testing.T) {
	gate := make(chan struct{})
	var delivered atomic.Int32
	r := &Receiver{
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnFrame: func(_ string, _ *huestream.Frame) {
			<-gate
			delivered.Add(1)
		},
	}
	client, server := net.Pipe()
	handleDone := make(chan struct{})
	go func() {
		r.handle(context.Background(), server)
		close(handleDone)
	}()

	const sent = 40
	for i := 0; i < sent; i++ {
		if _, err := client.Write(v1FrameLightsSixEleven()); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	client.Close()
	close(gate)
	waittest.Done(t, "handle returned", handleDone)

	if got := delivered.Load(); got == 0 || got >= sent {
		t.Fatalf("delivered %d of %d, want some but not all", got, sent)
	}
}

func TestReceiver_pskMasksTheIdentityInLogAndError(t *testing.T) {
	const known, unknown = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	var buf strings.Builder
	r := NewReceiver("127.0.0.1", func(id string) ([]byte, bool) { return []byte("key"), id == known },
		slog.New(slog.NewTextHandler(&buf, nil)))

	key, err := r.psk([]byte(known))
	if err != nil || string(key) != "key" {
		t.Fatalf("psk(known) = %q, %v", key, err)
	}
	_, err = r.psk([]byte(unknown))
	if err == nil || strings.Contains(err.Error(), unknown) {
		t.Fatalf("psk(unknown) error = %v, want one without the identity", err)
	}
	out := buf.String()
	if strings.Contains(out, known) || strings.Contains(out, unknown) {
		t.Fatalf("identity in the log:\n%s", out)
	}
	if !strings.Contains(out, "user=0123…") || !strings.Contains(out, "user=fedc…") {
		t.Fatalf("masked identities missing:\n%s", out)
	}
}

func TestReceiver_badFrameIsLoggedAndSkipped(t *testing.T) {
	var buf strings.Builder // read only after handle, and with it the reader, returned
	r := &Receiver{log: slog.New(slog.NewTextHandler(&buf, nil))}
	client, server := net.Pipe()
	handleDone := make(chan struct{})
	go func() { r.handle(context.Background(), server); close(handleDone) }()

	for _, b := range [][]byte{[]byte("garbage"), v1FrameLightsSixEleven()} {
		if _, err := client.Write(b); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	client.Close()
	waittest.Done(t, "handle returned", handleDone)

	if out := buf.String(); !strings.Contains(out, "frame_bytes=7") || !strings.Contains(out, "frames_total=1") {
		t.Fatalf("log = %s, want the bad frame and one good one", out)
	}
}

// v1FrameLightsSixEleven builds a minimal HueStream v1 RGB frame for lights 6/11.
func v1FrameLightsSixEleven() []byte {
	b := []byte("HueStream")
	b = append(b, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00)
	b = append(b, 0x00, 0x00, 0x06, 0xFF, 0xFF, 0x00, 0x00, 0x00, 0x00)
	b = append(b, 0x00, 0x00, 0x0B, 0x00, 0x00, 0xFF, 0xFF, 0x00, 0x00)
	return b
}
