package ssdp

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/trick77/ship/kit/waittest"

	"github.com/trick77/relume-tv/internal/config"
)

func testResponder() *Responder {
	return New(config.Identity{Serial: "2c4d54ea2832"}, "192.0.2.10", 80, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestNotifyMessages_matchHueBridgeShape(t *testing.T) {
	// Given
	r := testResponder()

	// When
	msgs := r.notifyMessages()

	// Then
	if len(msgs) != 3 {
		t.Fatalf("notify message count = %d, expected 3", len(msgs))
	}
	for _, want := range []string{
		"NT: upnp:rootdevice\r\n",
		"NT: uuid:2f402f80-da50-11e1-9b23-2c4d54ea2832\r\n",
		"NT: urn:schemas-upnp-org:device:basic:1\r\n",
		"USN: uuid:2f402f80-da50-11e1-9b23-2c4d54ea2832::urn:schemas-upnp-org:device:basic:1\r\n",
	} {
		found := false
		for _, msg := range msgs {
			if strings.Contains(msg, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("notify messages do not contain %q:\n%s", want, strings.Join(msgs, "\n---\n"))
		}
	}
	for _, msg := range msgs {
		for _, want := range []string{
			"NOTIFY * HTTP/1.1\r\n",
			"HOST: 239.255.255.250:1900\r\n",
			"LOCATION: http://192.0.2.10:80/description.xml\r\n",
			"SERVER: Linux/3.14.0 UPnP/1.0 IpBridge/1.20.0\r\n",
			"NTS: ssdp:alive\r\n",
			"hue-bridgeid: 2C4D54FFFEEA2832\r\n",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("notify message missing %q:\n%s", want, msg)
			}
		}
	}
}

func TestSearchResponses_answerOnlyOwnSearchTargets(t *testing.T) {
	r := testResponder()
	cases := []struct {
		st   string
		want int
	}{
		{"ssdp:all", 3},
		{"upnp:rootdevice", 1},
		{"uuid:2f402f80-da50-11e1-9b23-2c4d54ea2832", 1},
		{"urn:schemas-upnp-org:device:basic:1", 1},
		{"urn:schemas-upnp-org:device:MediaServer:1", 0}, // the TV's own DLNA search
		{"urn:dial-multiscreen-org:service:dial:1", 0},
	}
	for _, c := range cases {
		msgs := r.searchResponses(c.st)
		if len(msgs) != c.want {
			t.Errorf("ST %q: %d responses, want %d", c.st, len(msgs), c.want)
		}
		if c.want == 1 && !strings.Contains(msgs[0], "ST: "+c.st+"\r\n") {
			t.Errorf("ST %q: response carries a different ST:\n%s", c.st, msgs[0])
		}
	}
}

// udpPair returns a listening responder-side conn and a client conn that has
// sent nothing yet. Loopback only — no multicast, so this cannot be flaky.
func udpPair(t *testing.T) (server *net.UDPConn, client *net.UDPConn) {
	t.Helper()
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen server: %v", err)
	}
	client, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		server.Close()
		t.Fatalf("listen client: %v", err)
	}
	t.Cleanup(func() { server.Close(); client.Close() })
	return server, client
}

// readAll returns every datagram server sent to client so far. handle sends
// synchronously, so the test then sends a sentinel on the same loopback path and
// reads until it arrives: everything before it is a response, without waiting
// for the socket to go quiet.
func readAll(t *testing.T, server, client *net.UDPConn) []string {
	t.Helper()
	const sentinel = "readAll-sentinel"
	if _, err := server.WriteToUDP([]byte(sentinel), client.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatalf("send sentinel: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(waittest.HangGuard))
	var out []string
	buf := make([]byte, 4096)
	for {
		n, _, err := client.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("read responses: %v (got so far: %q)", err, out)
		}
		if string(buf[:n]) == sentinel {
			return out
		}
		out = append(out, string(buf[:n]))
	}
}

func TestHandle_answersMSearchWithAllVariants(t *testing.T) {
	// Given: a responder and a client address to answer to
	server, client := udpPair(t)
	r := testResponder()
	src := client.LocalAddr().(*net.UDPAddr)

	// When: an M-SEARCH arrives
	r.handle(server, src, []byte("M-SEARCH * HTTP/1.1\r\nMAN: \"ssdp:discover\"\r\nST: ssdp:all\r\n\r\n"))

	// Then: one 200 OK per advertised variant, sent to the querying address
	got := readAll(t, server, client)
	if len(got) != 3 {
		t.Fatalf("got %d responses, want one per SSDP variant (3): %q", len(got), got)
	}
	seenUSN := map[string]bool{}
	for _, resp := range got {
		if !strings.HasPrefix(resp, "HTTP/1.1 200 OK\r\n") {
			t.Errorf("response is not a 200 OK: %q", resp)
		}
		h := parseHeaders(resp)
		seenUSN[h["USN"]] = true
		// The TV follows LOCATION to fetch description.xml; a wrong host or port
		// there breaks discovery even though the M-SEARCH looked fine.
		if h["LOCATION"] != "http://192.0.2.10:80/description.xml" {
			t.Errorf("LOCATION = %q", h["LOCATION"])
		}
		if h["HUE-BRIDGEID"] != "2C4D54FFFEEA2832" {
			t.Errorf("hue-bridgeid = %q", h["HUE-BRIDGEID"])
		}
	}
	// The USN carries the same UUID as description.xml's UDN.
	for _, want := range []string{
		"uuid:2f402f80-da50-11e1-9b23-2c4d54ea2832::upnp:rootdevice",
		"uuid:2f402f80-da50-11e1-9b23-2c4d54ea2832",
		"uuid:2f402f80-da50-11e1-9b23-2c4d54ea2832::urn:schemas-upnp-org:device:basic:1",
	} {
		if !seenUSN[want] {
			t.Errorf("no response carried USN %q (got %v)", want, seenUSN)
		}
	}
}

func TestHandle_ignoresNotifyButLogsItInDebug(t *testing.T) {
	// Given: another device's NOTIFY on the multicast group, debug logging on
	server, client := udpPair(t)
	var buf strings.Builder
	r := New(config.Identity{Serial: "2c4d54ea2832"}, "192.0.2.10", 80,
		slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	r.Debug = true

	// When
	r.handle(server, client.LocalAddr().(*net.UDPAddr), []byte("NOTIFY * HTTP/1.1\r\nNTS: ssdp:alive\r\nNT: upnp:rootdevice\r\n\r\n"))

	// Then: no answer (would spam the network), but the observer logs it
	if got := readAll(t, server, client); len(got) != 0 {
		t.Fatalf("responded to a NOTIFY with %d datagrams: %q", len(got), got)
	}
	if !strings.Contains(buf.String(), "ssdp:alive") {
		t.Fatalf("NOTIFY not logged: %s", buf.String())
	}

	// And: a foreign ST is ignored, an answered search logs each response
	src := client.LocalAddr().(*net.UDPAddr)
	r.handle(server, src, []byte("M-SEARCH * HTTP/1.1\r\nST: urn:dial-multiscreen-org:service:dial:1\r\n\r\n"))
	r.handle(server, src, []byte("M-SEARCH * HTTP/1.1\r\nST: ssdp:all\r\n\r\n"))
	if got := readAll(t, server, client); len(got) != 3 {
		t.Fatalf("got %d responses, want 3 for ssdp:all only", len(got))
	}
	if out := buf.String(); !strings.Contains(out, "foreign ST") || !strings.Contains(out, "search-response") {
		t.Fatalf("debug log missing ignore/tx lines: %s", out)
	}
}

func TestSendNotify_debugLogsEachVariantAndAFailedSend(t *testing.T) {
	server, client := udpPair(t)
	var buf strings.Builder
	r := testResponder()
	r.log = slog.New(slog.NewTextHandler(&buf, nil))
	r.Debug = true
	group := client.LocalAddr().(*net.UDPAddr)

	r.sendNotify(server, group)
	if got := readAll(t, server, client); len(got) != 3 {
		t.Fatalf("sent %d notifies, want 3", len(got))
	}
	if out := buf.String(); strings.Count(out, "kind=notify") != 3 || !strings.Contains(out, "cache_control=") {
		t.Errorf("debug lines = %s", out)
	}

	buf.Reset()
	server.Close()
	r.sendNotify(server, group)
	if out := buf.String(); strings.Count(out, "\n") != 1 || !strings.Contains(out, "SSDP notify failed") || !strings.Contains(out, "err=") {
		t.Errorf("failure lines = %s, want one", out)
	}
}

func TestRunBurst_sendsImmediatelyAndOnIntervalUntilDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given
		count := 0

		// When
		runBurst(context.Background(), 10*time.Millisecond, 35*time.Millisecond, func() {
			count++
		})

		// Then: one immediate send, then at 10ms/20ms/30ms on the bubble's fake clock.
		if count != 4 {
			t.Fatalf("burst count = %d, want 4", count)
		}
	})
}
