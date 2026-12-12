package config

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// committedConfig returns a Config backed by a temp file with persistence on,
// which is the state the daemon runs in after setup.
func committedConfig(t *testing.T) (*Config, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relume-tv.json")
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := c.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return c, path
}

func TestPSKForUser_decodesTheHexClientKeyAcrossAReload(t *testing.T) {
	// Given: a paired TV whose clientkey is the 16-byte DTLS PSK in hex
	c, path := committedConfig(t)
	const hexKey = "00112233445566778899aabbccddeeff"
	if err := c.AddAPIUser(&APIUser{
		Username:   "tv-user",
		DeviceType: "Philips#TV",
		ClientKey:  hexKey,
	}); err != nil {
		t.Fatalf("AddAPIUser: %v", err)
	}

	// When: the daemon restarts and re-reads the file
	c2, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	psk, ok := c2.PSKForUser("tv-user")

	// Then: the DTLS handshake needs the raw bytes, not the hex text
	if !ok {
		t.Fatal("PSKForUser reported no key for a paired user after reload")
	}
	want := []byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77,
		0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	if !bytes.Equal(psk, want) {
		t.Fatalf("psk = % x, want % x", psk, want)
	}
}

func TestPSKForUser_noKey(t *testing.T) {
	// Given: one client paired with a key, one without generateclientkey (it
	// can use the REST API but cannot stream entertainment)
	c, _ := committedConfig(t)
	if err := c.AddAPIUser(&APIUser{Username: "known", ClientKey: "aabb"}); err != nil {
		t.Fatalf("AddAPIUser: %v", err)
	}
	if err := c.AddAPIUser(&APIUser{Username: "rest-only", DeviceType: "app#x"}); err != nil {
		t.Fatalf("AddAPIUser: %v", err)
	}

	for _, user := range []string{"stranger", "rest-only"} {
		// When
		psk, ok := c.PSKForUser(user)

		// Then: not an error, simply no PSK
		if ok || psk != nil {
			t.Errorf("PSKForUser(%s) = % x, %v, want nil, false", user, psk, ok)
		}
	}
	// The keyless user itself is still known.
	if !c.HasAPIUser("rest-only") {
		t.Error("a keyless user must still count as paired")
	}
}

func TestSave_writesMode0600(t *testing.T) {
	// Given: a committed config
	c, path := committedConfig(t)

	// When
	if err := c.AddAPIUser(&APIUser{Username: "tv", DeviceType: "Philips#TV"}); err != nil {
		t.Fatalf("AddAPIUser: %v", err)
	}

	// Then: the config holds pairing secrets, so it must not be world-readable
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("config mode = %o, want 600", perm)
	}
}

func TestGenerateSerial_is12LowerHexChars(t *testing.T) {
	// When
	s, err := generateSerial()
	if err != nil {
		t.Fatalf("generateSerial: %v", err)
	}

	// Then: 6 bytes hex-encoded, which is what MAC()/BridgeID() slice up
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(s) {
		t.Fatalf("serial %q is not 12 lowercase hex chars", s)
	}
}
