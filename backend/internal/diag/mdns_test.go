package diag

import (
	"net"
	"testing"

	"github.com/trick77/ship/kit/waittest"
)

func TestShouldLogMDNS(t *testing.T) {
	// Given: Hue queries are logged from anyone, everything else only from the TV
	o := NewMDNSObserver("192.0.2.10", nil)
	o.DebugTVIP = "192.0.2.30"
	cases := []struct {
		src, name string
		want      bool
	}{
		{"192.0.2.20", "_hue._tcp.local", true},
		{"192.0.2.20", "_googlecast._tcp.local", false},
		{"192.0.2.30", "_googlecast._tcp.local", true},
	}
	for _, c := range cases {
		// When / Then
		if got := o.shouldLogMDNS(net.ParseIP(c.src), []string{c.name}); got != c.want {
			t.Errorf("shouldLogMDNS(%s, %s) = %v, want %v", c.src, c.name, got, c.want)
		}
	}
}

// A pointer back to the start of a run of labels re-reads the run on every jump.
// The jump bound alone ends that only after len(msg) passes, each collecting
// len(msg)/2 labels: one datagram, gigabytes of slice. The name-length bound ends it
// inside the first pass.
func TestReadName_stopsAtTheLongestNameALoopCanBuild(t *testing.T) {
	msg := make([]byte, 12, 1472)
	for len(msg) < 1470 {
		msg = append(msg, 1, 'a')
	}
	msg = append(msg, 0xC0, 12) // back to the first label

	_, stoppedAt, ok := readName(msg, 12)

	if ok {
		t.Fatal("readName accepted a name that loops over its own labels")
	}
	if stoppedAt > 12+maxNameLen {
		t.Fatalf("readName read on to offset %d; want it to stop within %d bytes of name", stoppedAt, maxNameLen)
	}
}

// The longest legal name still parses.
func TestReadName_acceptsAFullLengthName(t *testing.T) {
	msg := make([]byte, 12)
	for range 4 { // 4 labels of 62 bytes: 4*63 = 252 bytes of name
		msg = append(msg, 62)
		msg = append(msg, make([]byte, 62)...)
	}
	msg = append(msg, 0)
	if _, _, ok := readName(msg, 12); !ok {
		t.Fatal("readName rejected a name within the 255-byte limit")
	}
}

func TestReadName_terminatesOnPointerLoop(t *testing.T) {
	// A crafted DNS message whose two compression pointers reference each other: the
	// offset-12 pointer points at offset 14 and the offset-14 pointer back at 12. A
	// naive decoder follows them forever. readName must bail instead of spinning on this
	// untrusted multicast input.
	msg := make([]byte, 16)
	// pointer at offset 12 → 14
	msg[12] = 0xC0
	msg[13] = 14
	// pointer at offset 14 → 12
	msg[14] = 0xC0
	msg[15] = 12

	done := make(chan struct{})
	go func() {
		_, _, ok := readName(msg, 12)
		if ok {
			t.Errorf("readName(pointer loop) ok = true, want false")
		}
		close(done)
	}()
	waittest.Done(t, "readName terminates on a pointer loop", done)
}
