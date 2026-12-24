package diag

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"testing"
)

// dnsHeader builds a 12-byte DNS header declaring qdCount questions.
func dnsHeader(qdCount int) []byte {
	return []byte{
		0x00, 0x00, // ID
		0x00, 0x00, // flags
		byte(qdCount >> 8), byte(qdCount), // QDCOUNT
		0x00, 0x00, // ANCOUNT
		0x00, 0x00, // NSCOUNT
		0x00, 0x00, // ARCOUNT
	}
}

// qname encodes a dotted name as length-prefixed labels terminated by a zero byte.
func qname(name string) []byte {
	var out []byte
	for _, label := range strings.Split(name, ".") {
		out = append(out, byte(len(label)))
		out = append(out, label...)
	}
	return append(out, 0x00)
}

// question encodes a full question section entry (name + QTYPE + QCLASS).
func question(name string) []byte {
	return append(qname(name), 0x00, 0x0c, 0x00, 0x01) // PTR, IN
}

func TestDNSQuestionNames_readsMultipleQuestions(t *testing.T) {
	// Given: a query for two services, as a TV enumerating the network sends
	msg := dnsHeader(2)
	msg = append(msg, question("_hue._tcp.local")...)
	msg = append(msg, question("_googlecast._tcp.local")...)

	// When
	names := dnsQuestionNames(msg)

	// Then
	if len(names) != 2 {
		t.Fatalf("names = %v, want 2", names)
	}
	if names[0] != "_hue._tcp.local" || names[1] != "_googlecast._tcp.local" {
		t.Fatalf("names = %v", names)
	}
}

func TestReadName_followsACompressionPointer(t *testing.T) {
	// Given: "_hue._tcp.local" at offset 12, then a name that is the single label
	// "b" followed by a pointer back to offset 12 — standard DNS compression.
	msg := dnsHeader(1)
	base := len(msg)
	msg = append(msg, qname("_hue._tcp.local")...)
	ptrAt := len(msg)
	msg = append(msg, 1, 'b', 0xC0, byte(base))

	// When
	name, next, ok := readName(msg, ptrAt)

	// Then
	if !ok {
		t.Fatal("readName failed on a valid compression pointer")
	}
	if name != "b._hue._tcp.local" {
		t.Fatalf("name = %q, want %q", name, "b._hue._tcp.local")
	}
	// next must point just past the 2-byte pointer, not past the target name.
	if next != ptrAt+4 {
		t.Fatalf("next = %d, want %d (past the pointer, not the target)", next, ptrAt+4)
	}
}

// loggedNames extracts the "name" field of every captured record.
// Untrusted multicast input: truncated packets yield no names instead of panicking.
func TestDNSQuestionNames_truncatedInputYieldsNothing(t *testing.T) {
	for name, msg := range map[string][]byte{
		"short header":      {0x00, 0x01},
		"truncated label":   append(dnsHeader(1), 0x05, 'h', 'u'),
		"truncated pointer": append(dnsHeader(1), 0xC0),
		"unterminated name": append(dnsHeader(1), 0x03, 'h', 'u', 'e'),
	} {
		if got := dnsQuestionNames(msg); len(got) != 0 {
			t.Errorf("%s: got %v, want none", name, got)
		}
	}
}

func loggedNames(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if n, ok := rec["query"].(string); ok {
			out = append(out, n)
		}
	}
	return out
}

func TestInspect_logsHueQueriesFromAnyHost(t *testing.T) {
	// Given: an mDNS query for _hue._tcp from an arbitrary host
	var buf bytes.Buffer
	o := NewMDNSObserver("192.0.2.10", slog.New(slog.NewJSONHandler(&buf, nil)))
	msg := append(dnsHeader(1), question("_hue._tcp.local")...)
	src := &net.UDPAddr{IP: net.ParseIP("192.0.2.77"), Port: 5353}

	// When
	o.inspect(src, msg)

	// Then
	names := loggedNames(t, &buf)
	if len(names) != 1 || names[0] != "_hue._tcp.local" {
		t.Fatalf("logged names = %v", names)
	}
}
