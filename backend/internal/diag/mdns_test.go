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
