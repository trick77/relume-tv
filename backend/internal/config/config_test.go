package config

import (
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBridgePro_logsIdentityButNoKeys(t *testing.T) {
	var buf strings.Builder
	log := slog.New(slog.NewTextHandler(&buf, nil))

	log.Info("paired", "", &BridgePro{Host: "192.0.2.5", AppKey: "secret-app", ClientKey: "secret-client", Name: "Home", BridgeID: "ABC"})
	out := buf.String()
	if !strings.Contains(out, "pro_name=Home pro_id=ABC host=192.0.2.5") {
		t.Errorf("line = %s", out)
	}
	if strings.Contains(out, "secret") {
		t.Errorf("key in the log: %s", out)
	}

	buf.Reset()
	log.Info("unpaired", "", (*BridgePro)(nil))
	if out := buf.String(); !strings.Contains(out, "pro=<none>") {
		t.Errorf("unpaired line = %s", out)
	}
}

func TestMaskToken(t *testing.T) {
	for in, want := range map[string]string{
		"0123456789abcdef0123456789abcdef": "0123…",
		"short":                            "…",
		"":                                 "…",
	} {
		if got := MaskToken(in); got != want {
			t.Errorf("MaskToken(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIdentity_Derivations(t *testing.T) {
	// Given
	id := Identity{Serial: "2c4d54ea2832"}

	// Then
	if got := id.MAC(); got != "2c:4d:54:ea:28:32" {
		t.Errorf("MAC = %q", got)
	}
	if got := id.BridgeID(); got != "2C4D54FFFEEA2832" {
		t.Errorf("BridgeID = %q", got)
	}
	if got := id.UUID(); got != "2f402f80-da50-11e1-9b23-2c4d54ea2832" {
		t.Errorf("UUID = %q", got)
	}
}

func TestLoad_GeneratesIdentityStableAcrossReloadAfterCommit(t *testing.T) {
	// Given
	path := filepath.Join(t.TempDir(), "relume-tv.json")

	// When: a fresh load generates an identity (in memory, not yet on disk)
	c1, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c1.Identity.Serial) != 12 {
		t.Fatalf("serial length = %d", len(c1.Identity.Serial))
	}
	// Deferred persistence: nothing is written until Commit.
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("config file written before Commit (stat err = %v)", statErr)
	}
	if err := c1.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Then: loading again after the commit returns the same identity (now persisted)
	c2, err := Load(path)
	if err != nil {
		t.Fatalf("Load 2: %v", err)
	}
	if c1.Identity.Serial != c2.Identity.Serial {
		t.Errorf("serial not stable after commit: %q != %q", c1.Identity.Serial, c2.Identity.Serial)
	}
}

// pinHostMAC replaces the primary-MAC lookup for the test and restores it after.
func pinHostMAC(t *testing.T, f func() (net.HardwareAddr, bool)) {
	t.Helper()
	prev := hostMAC
	hostMAC = f
	t.Cleanup(func() { hostMAC = prev })
}

func TestLoad_SerialStableWithoutFile(t *testing.T) {
	// Given: a host MAC and no config file (restart mid-setup, or a container
	// without a volume)
	pinHostMAC(t, func() (net.HardwareAddr, bool) {
		return net.HardwareAddr{0x2c, 0x4d, 0x54, 0xea, 0x28, 0x32}, true
	})
	path := filepath.Join(t.TempDir(), "relume-tv.json")

	// When: loading twice without a commit
	c1, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	c2, err := Load(path)
	if err != nil {
		t.Fatalf("Load 2: %v", err)
	}

	// Then: both carry the MAC-derived identity — the TV sees the same bridge.
	if c1.Identity.Serial != "2c4d54ea2832" || c2.Identity.Serial != c1.Identity.Serial {
		t.Errorf("serials = %q, %q; want both 2c4d54ea2832", c1.Identity.Serial, c2.Identity.Serial)
	}
}

func TestLoad_StoredSerialWinsOverHostMAC(t *testing.T) {
	// Given: a committed config with a random serial from before MAC derivation
	pinHostMAC(t, func() (net.HardwareAddr, bool) {
		return net.HardwareAddr{0x2c, 0x4d, 0x54, 0xea, 0x28, 0x32}, true
	})
	path := filepath.Join(t.TempDir(), "relume-tv.json")
	stored := `{"schemaVersion":1,"identity":{"serial":"0123456789ab"},"apiUsers":{}}`
	if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}

	// When
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Then: the persisted identity is kept — an upgrade never forces a re-pair.
	if c.Identity.Serial != "0123456789ab" {
		t.Errorf("serial = %q; want stored 0123456789ab", c.Identity.Serial)
	}
}

func TestSave_IsNoOpUntilCommit(t *testing.T) {
	// Given: a fresh (uncommitted) config
	path := filepath.Join(t.TempDir(), "relume-tv.json")
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Committed() {
		t.Fatal("fresh config reports committed before Commit()")
	}
	if !c.FirstRun() {
		t.Fatal("fresh config (no file) should report FirstRun")
	}

	// When: runtime updates happen during setup (Pro pairing, TV pairing, ent config)
	if err := c.SetPro(&BridgePro{Host: "10.0.0.5", AppKey: "k"}); err != nil {
		t.Fatalf("SetPro: %v", err)
	}
	if err := c.AddAPIUser(&APIUser{Username: "u1", DeviceType: "TV#x"}); err != nil {
		t.Fatalf("AddAPIUser: %v", err)
	}
	if err := c.SaveEntConfigID("cfg-uuid"); err != nil {
		t.Fatalf("SaveEntConfigID: %v", err)
	}

	// Then: nothing is on disk yet — the writes only updated memory.
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("config written before Commit despite no-op save (stat err = %v)", statErr)
	}

	// When: Commit writes the accumulated state once.
	if err := c.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if !c.Committed() {
		t.Fatal("config not committed after Commit()")
	}

	// Then: the committed file carries everything that was set during setup.
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load after commit: %v", err)
	}
	if reloaded.FirstRun() {
		t.Error("reload of a committed file should not report FirstRun")
	}
	if p := reloaded.GetPro(); p == nil || p.Host != "10.0.0.5" {
		t.Errorf("Pro not persisted by Commit: %+v", p)
	}
	if !reloaded.HasAPIUser("u1") {
		t.Error("APIUser not persisted by Commit")
	}
	if got := reloaded.LoadEntConfigID(); got != "cfg-uuid" {
		t.Errorf("LoadEntConfigID = %q, want cfg-uuid", got)
	}

	// And: runtime saves after commit behave normally (write through).
	if err := reloaded.AddAPIUser(&APIUser{Username: "u2", DeviceType: "TV#y"}); err != nil {
		t.Fatalf("AddAPIUser post-commit: %v", err)
	}
	if err := reloaded.SaveEntConfigID(""); err != nil {
		t.Fatalf("SaveEntConfigID clear: %v", err)
	}
	again, _ := Load(path)
	if !again.HasAPIUser("u2") {
		t.Error("post-commit AddAPIUser did not persist")
	}
	if got := again.LoadEntConfigID(); got != "" {
		t.Errorf("LoadEntConfigID after clear = %q, want empty", got)
	}
}

func TestSetPro_DoesNotClobberEntConfigID(t *testing.T) {
	// Given: a persisted ent config id
	path := filepath.Join(t.TempDir(), "relume-tv.json")
	c, _ := Load(path)
	if err := c.SaveEntConfigID("cfg-uuid"); err != nil {
		t.Fatalf("SaveEntConfigID: %v", err)
	}

	// When: the Pro pairing is replaced (copy-on-write, as watchPro/reconnect do)
	if err := c.SetPro(&BridgePro{Host: "10.0.0.5", AppKey: "k"}); err != nil {
		t.Fatalf("SetPro: %v", err)
	}

	// Then: the ent config id survives (it is top-level, not inside BridgePro)
	if got := c.LoadEntConfigID(); got != "cfg-uuid" {
		t.Fatalf("LoadEntConfigID = %q, want cfg-uuid (clobbered by SetPro)", got)
	}
}
