package config

import (
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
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

func TestEntGroupLights_persistOnceCommittedAndWriteOnlyOnChange(t *testing.T) {
	// Given: a subset declared during setup, before anything may reach the disk
	path := filepath.Join(t.TempDir(), "relume-tv.json")
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := c.SetPro(&BridgePro{Host: "10.0.0.5", AppKey: "k"}); err != nil {
		t.Fatalf("SetPro: %v", err)
	}
	if err := c.AddAPIUser(&APIUser{Username: "tv", DeviceType: "TV#x"}); err != nil {
		t.Fatalf("AddAPIUser: %v", err)
	}
	if err := c.SaveEntGroupLights([]uint16{4, 3}); err != nil {
		t.Fatalf("SaveEntGroupLights: %v", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("config written before Commit (stat err = %v)", statErr)
	}
	if err := c.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Then: a restart reads it back
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.LoadEntGroupLights(); !slices.Equal(got, []uint16{3, 4}) {
		t.Fatalf("LoadEntGroupLights = %v, want [3 4]", got)
	}

	// And: the same set again leaves the file alone, a changed one writes it
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.SaveEntGroupLights([]uint16{4, 3, 4}); err != nil {
		t.Fatalf("SaveEntGroupLights: %v", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatal("an unchanged subset was written again")
	}
	if err := reloaded.SaveEntGroupLights([]uint16{5}); err != nil {
		t.Fatalf("SaveEntGroupLights: %v", err)
	}
	if again, err := Load(path); err != nil || !slices.Equal(again.LoadEntGroupLights(), []uint16{5}) {
		t.Fatalf("changed subset not on disk (err = %v)", err)
	}
}

// The v1 ids count over one Pro's lights: a file whose Pro was removed must not
// apply them to whichever Pro is paired next.
func TestLoad_dropsGroupLightsWithoutAPro(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relume-tv.json")
	body := `{"identity":{"serial":"0123456789ab"},"apiUsers":{"tv":{"username":"tv","deviceType":"TV#x"}},"entGroupLights":[3,4]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := c.LoadEntGroupLights(); len(got) != 0 {
		t.Fatalf("LoadEntGroupLights = %v, want none", got)
	}
}

// The subset belongs to the TV that declared it: with the TV removed from the file,
// the next one paired must not have its writes to other lights dropped. A null user
// is no TV either.
func TestLoad_dropsGroupLightsWithoutATV(t *testing.T) {
	for _, users := range []string{`{}`, `{"ghost":null}`} {
		path := filepath.Join(t.TempDir(), "relume-tv.json")
		body := `{"identity":{"serial":"0123456789ab"},"bridgePro":{"host":"10.0.0.5","appKey":"k"},"apiUsers":` + users + `,"entGroupLights":[3,4]}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := c.LoadEntGroupLights(); len(got) != 0 {
			t.Errorf("apiUsers %s: LoadEntGroupLights = %v, want none", users, got)
		}
	}
}

// A failed first write must leave the setup uncommitted, so the caller can
// commit again: latching persist before the write lost the pairing on restart.
func TestCommit_failedWriteStaysUncommittedAndRetries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	path := filepath.Join(dir, "relume-tv.json")
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// A regular file where the config directory belongs makes the write fail.
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatalf("blocker: %v", err)
	}

	if err := c.Commit(); err == nil {
		t.Fatal("Commit succeeded although the directory cannot be created")
	}
	if c.Committed() {
		t.Fatal("Committed() is true after a failed write")
	}

	if err := os.Remove(dir); err != nil {
		t.Fatalf("remove blocker: %v", err)
	}
	if err := c.Commit(); err != nil {
		t.Fatalf("second Commit: %v", err)
	}
	if !c.Committed() {
		t.Fatal("not committed after a successful retry")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config file missing after the retry: %v", err)
	}
}

func TestLoad_rejectsUnusableSerial(t *testing.T) {
	for _, body := range []string{`{}`, `{"identity":{"serial":"abc"}}`, `{"identity":{"serial":"zzzzzzzzzzzz"}}`} {
		path := filepath.Join(t.TempDir(), "relume-tv.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "serial") {
			t.Errorf("Load(%s) error = %v, want a serial error", body, err)
		}
	}
}

func TestLoad_dropsNullAPIUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relume-tv.json")
	body := `{"identity":{"serial":"0123456789ab"},"apiUsers":{"ghost":null,"tv":{"username":"tv","deviceType":"TV#x"}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.HasAPIUser("ghost") {
		t.Error("null user kept")
	}
	if _, ok := c.PSKForUser("ghost"); ok {
		t.Error("PSK for a null user")
	}
	if !c.HasAPIUser("tv") {
		t.Error("valid user dropped")
	}
}

func newToken(prefix string) func() string {
	n := 0
	return func() string { n++; return prefix + string(rune('0'+n)) }
}

func TestEnsureAPIUser_idempotentPerDeviceType(t *testing.T) {
	c, _ := Load(filepath.Join(t.TempDir(), "relume-tv.json"))
	user, key := newToken("user"), newToken("KEY")

	first, created, err := c.EnsureAPIUser("TV#x", false, user, key)
	if err != nil || !created || first.ClientKey != "" {
		t.Fatalf("first = %+v created=%v err=%v", first, created, err)
	}
	again, created, err := c.EnsureAPIUser("TV#x", false, user, key)
	if err != nil || created || again.Username != first.Username {
		t.Fatalf("second = %+v created=%v err=%v, want the first user", again, created, err)
	}

	// The same client now asks for a clientkey: it gets one on its existing user,
	// and keeps it on the next poll.
	keyed, created, err := c.EnsureAPIUser("TV#x", true, user, key)
	if err != nil || created || keyed.Username != first.Username || keyed.ClientKey == "" {
		t.Fatalf("keyed = %+v created=%v err=%v", keyed, created, err)
	}
	stable, _, _ := c.EnsureAPIUser("TV#x", true, user, key)
	if stable.ClientKey != keyed.ClientKey {
		t.Fatalf("clientkey changed between polls: %q then %q", keyed.ClientKey, stable.ClientKey)
	}

	other, created, _ := c.EnsureAPIUser("TV#y", true, user, key)
	if !created || other.Username == first.Username {
		t.Fatalf("other devicetype = %+v created=%v, want a new user", other, created)
	}
}

// The DTLS handshake looks a user's key up while a pairing poll adds one: the
// stored user must not change under the reader (run with -race).
func TestEnsureAPIUser_addingAKeyDoesNotRaceTheKeyLookup(t *testing.T) {
	c, _ := Load(filepath.Join(t.TempDir(), "relume-tv.json"))
	first, _, err := c.EnsureAPIUser("TV#x", false, newToken("user"), newToken("KEY"))
	if err != nil {
		t.Fatalf("EnsureAPIUser: %v", err)
	}
	start, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for range 1000 {
			c.PSKForUser(first.Username)
		}
	}()
	close(start)
	if _, _, err := c.EnsureAPIUser("TV#x", true, newToken("user"), func() string { return "aabb" }); err != nil {
		t.Fatalf("EnsureAPIUser with key: %v", err)
	}
	<-done
	if key, ok := c.PSKForUser(first.Username); !ok || len(key) != 2 {
		t.Fatalf("PSK = %x, %v; want the new key", key, ok)
	}
}

// With two users for one devicetype already on file, every poll answers with
// the same one.
func TestEnsureAPIUser_duplicatesAnswerStably(t *testing.T) {
	c, _ := Load(filepath.Join(t.TempDir(), "relume-tv.json"))
	for _, name := range []string{"b", "a", "c"} {
		if err := c.AddAPIUser(&APIUser{Username: name, DeviceType: "TV#x"}); err != nil {
			t.Fatalf("AddAPIUser: %v", err)
		}
	}
	for range 20 {
		u, created, err := c.EnsureAPIUser("TV#x", false, newToken("u"), newToken("K"))
		if err != nil || created || u.Username != "a" {
			t.Fatalf("got %+v created=%v err=%v, want user a", u, created, err)
		}
	}
}
