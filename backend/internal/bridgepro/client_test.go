package bridgepro

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/trick77/relume-tv/internal/config"
)

// pinOf computes the SHA-256 hex fingerprint of the server's leaf certificate,
// matching what VerifyPeerCertificate hashes (rawCerts[0] == cert.Raw).
func pinOf(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	cert := srv.Certificate()
	if cert == nil {
		t.Fatal("test server has no certificate")
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// pinnedClient builds a Client pinned to the given fingerprint against srv.
func pinnedClient(t *testing.T, srv *httptest.Server, certSHA256 string) *Client {
	t.Helper()
	return New(&config.BridgePro{
		Host:          proHost(t, srv),
		AppKey:        "test-app-key",
		CertSHA256:    certSHA256,
		SkipTLSVerify: false,
	})
}

func TestSetLight_DomainError_surfacesAllDescriptions(t *testing.T) {
	// A 207 multi-status with HTTP 200 can carry one error per attribute (e.g. several
	// CT-only lights each rejecting color.xy). Every description must reach the error,
	// not just the first.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"errors":[{"description":"color.xy not supported"},{"description":"second failed"}],"data":[]}`))
	}))
	defer srv.Close()

	c := pinnedClient(t, srv, pinOf(t, srv))
	err := c.SetLight("light-1", map[string]any{"color": map[string]any{"xy": map[string]any{"x": 0.5, "y": 0.5}}})
	if err == nil || !errors.Is(err, ErrDomain) {
		t.Fatalf("expected ErrDomain, got %v", err)
	}
	if !strings.Contains(err.Error(), "color.xy not supported") || !strings.Contains(err.Error(), "second failed") {
		t.Fatalf("expected both descriptions in message, got %v", err)
	}
}

func TestSetLight_QueueFull(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`command queue is full`))
	}))
	defer srv.Close()

	c := pinnedClient(t, srv, pinOf(t, srv))
	err := c.SetLight("light-1", map[string]any{"on": map[string]any{"on": true}})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull, got %v", err)
	}
	if errors.Is(err, ErrUnreachable) || errors.Is(err, ErrDomain) {
		t.Fatalf("503 should be ErrQueueFull only, got %v", err)
	}
}

func TestSetLight_OK(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"errors":[],"data":[{"rid":"light-1","rtype":"light"}]}`))
	}))
	defer srv.Close()

	c := pinnedClient(t, srv, pinOf(t, srv))
	if err := c.SetLight("light-1", map[string]any{"on": map[string]any{"on": true}}); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

// A 207 cut off mid-body must not pass for a success: its errors[] is in the part
// that never arrived.
func TestSetLight_truncatedBodyIsAnError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Announce more than is sent, then drop the connection.
		w.Header().Set("Content-Length", "200")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(`{"errors":[{"descr`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()

	c := pinnedClient(t, srv, pinOf(t, srv))
	err := c.SetLight("light-1", map[string]any{"on": map[string]any{"on": true}})

	if err == nil {
		t.Fatal("a truncated 207 was taken for a successful write")
	}
	if !errors.Is(err, ErrUnreachable) {
		t.Errorf("err = %v, want ErrUnreachable", err)
	}
}

// A 503 keeps its own class even when its body is cut short.
func TestSetLight_queueFullWinsOverATruncatedBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "200")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`queue`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()

	c := pinnedClient(t, srv, pinOf(t, srv))
	err := c.SetLight("light-1", map[string]any{"on": map[string]any{"on": true}})

	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("err = %v, want ErrQueueFull", err)
	}
}

// Pairing data without a fingerprint and without an explicit skip must not talk
// to whoever answers: the chain check is off, so no pin would mean no check at all.
func TestCertPinning_missingPinRefusesTheConnection(t *testing.T) {
	var served atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Store(true)
		_, _ = w.Write([]byte(`{"errors":[],"data":[]}`))
	}))
	defer srv.Close()

	c := pinnedClient(t, srv, "")
	err := c.SetLight("light-1", map[string]any{"on": map[string]any{"on": true}})

	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v, want the handshake refused (ErrUnreachable)", err)
	}
	if served.Load() {
		t.Fatal("the request reached a server whose certificate was never checked")
	}
}

// Clients are built per use and dropped; their idle connection must not outlive
// them for as long as the Pro keeps it open.
func TestHTTPClient_idleConnectionsTimeOut(t *testing.T) {
	tr, ok := newHTTPClient("", true).Transport.(*http.Transport)
	if !ok {
		t.Fatal("transport is not *http.Transport")
	}
	if tr.IdleConnTimeout <= 0 {
		t.Fatal("IdleConnTimeout is unset: a dropped client's connection is never closed")
	}
}

// TestCertPinning_VerifyConnectionIsSet asserts the callback exists at all.
//
// VerifyConnection is the only hook that runs on a resumed handshake, so its
// absence is the bug, independent of whether a given test manages to trigger
// resumption.
func TestCertPinning_VerifyConnectionIsSet(t *testing.T) {
	tr, ok := newHTTPClient(strings.Repeat("00", sha256.Size), false).Transport.(*http.Transport)
	if !ok {
		t.Fatal("transport is not *http.Transport")
	}
	cfg := tr.TLSClientConfig
	if cfg.VerifyPeerCertificate == nil {
		t.Error("VerifyPeerCertificate is nil; fresh handshakes are unchecked")
	}
	if cfg.VerifyConnection == nil {
		t.Fatal("VerifyConnection is nil; a resumed session would skip the pin entirely")
	}
	// And it must actually reject a certificate that does not match the pin.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	if err := cfg.VerifyConnection(tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{srv.Certificate()},
	}); err == nil {
		t.Error("VerifyConnection accepted a certificate that does not match the pin")
	}
}
