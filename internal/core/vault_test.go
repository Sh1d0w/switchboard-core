package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/backup"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

// The export carries the key in use (and the keys rotations left behind); the rotation
// re-seals everything, keeps the old key and leaves the server working.
func TestVaultExportAndRotate(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	_, _ = st.CreateProvider("a", "anthropic", "https://api.anthropic.com/v1", "sk-one")
	_ = st.PutSecret("pj", "TOKEN", "s3cret", "chat")
	_ = st.SetSealedSetting("websearch_token", "hunter2")

	before := e.VaultStatus()
	if before.KeyID == "" || before.Rotating || before.OldKeys != 0 || before.Format != "sbvk1" {
		t.Fatalf("status before: %+v", before)
	}
	f, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if f.Format != "sbvk1" || f.KeyID != before.KeyID || len(f.Keys) != 1 || f.Instance != e.Instance() {
		t.Fatalf("export: %+v (instance %s)", f, e.Instance())
	}
	k, err := ParseVaultKey(f.Keys[0].Key)
	if err != nil || VaultKeyID(k) != before.KeyID {
		t.Fatalf("the key text doesn't parse back: %v", err)
	}
	if e.VaultStatus().ExportedAt != 0 {
		t.Fatal("a prepared export counted as kept before the client acknowledged it")
	}
	if s, err := e.VaultExportAck(f.KeyID, f.Created); err != nil || s.ExportedAt == 0 {
		t.Fatalf("the acknowledged export wasn't recorded: %+v %v", s, err)
	}

	keyID, err := e.RotateVaultKey()
	if err != nil {
		t.Fatal(err)
	}
	if keyID == before.KeyID {
		t.Fatal("the rotation kept the key")
	}
	after := e.VaultStatus()
	if after.KeyID != keyID || after.Rotating || after.OldKeys != 1 {
		t.Fatalf("status after: %+v", after)
	}
	if v, err := st.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("the sealed setting didn't survive the rotation: %q %v", v, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "vault.key"))
	if err != nil || VaultKeyID(b) != keyID {
		t.Fatalf("the key file didn't follow the rotation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vault.key.next")); err == nil {
		t.Fatal("the rotation left its .next behind")
	}
	// the export now carries both keys: the one in use first
	f2, err := e.VaultExport()
	if err != nil || len(f2.Keys) != 2 || f2.KeyID != keyID || f2.Keys[0].KeyID != keyID {
		t.Fatalf("export after rotation: %+v %v", f2, err)
	}
	// and a second rotation keeps both old keys
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatal(err)
	}
	if n := e.VaultStatus().OldKeys; n != 2 {
		t.Fatalf("old keys after two rotations: %d", n)
	}
}

// A backup says its vault key is external and names it; the restore is given that key (or
// none, and is refused; or the wrong one, and is refused; or a discard, and blanks).
func TestRestoreVaultGate(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	_, _ = st.CreateProvider("a", "anthropic", "https://api.anthropic.com/v1", "sk-one")
	vf, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	bk := backup.NewKey()
	var buf bytes.Buffer
	if _, err := e.WriteBackup(context.Background(), &buf, bk, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	// the archive holds no vault.key
	if backupHasFile(buf.Bytes(), bk, "vault.key") {
		t.Fatal("the backup still carries the vault key")
	}

	// no key given: refused, and nothing is left of the refused restore
	dst := filepath.Join(t.TempDir(), "d")
	if _, err := RestoreArchive(bytes.NewReader(buf.Bytes()), bk, dst, RestoreVault{}); err == nil || !strings.Contains(err.Error(), "isn't in the archive") {
		t.Fatalf("no key: %v", err)
	}
	if _, err := os.Stat(StagingDir(dst)); err == nil {
		t.Fatal("a refused restore left files")
	}

	// the wrong key: refused, naming both
	other := VaultKeyText(randomKey(t))
	if _, err := RestoreArchive(bytes.NewReader(buf.Bytes()), bk, dst, RestoreVault{Raw: []byte(other)}); err == nil ||
		!strings.Contains(err.Error(), "not the vault key") || !strings.Contains(err.Error(), vf.KeyID) {
		t.Fatalf("wrong key: %v", err)
	}

	// the right key: the database opens with it, and the stage carries it
	meta, err := RestoreArchive(bytes.NewReader(buf.Bytes()), bk, dst, RestoreVault{Raw: []byte(vf.Keys[0].Key)})
	if err != nil {
		t.Fatal(err)
	}
	if meta.VaultKey != "external" || meta.VaultKeyID != vf.KeyID {
		t.Fatalf("meta: %+v", meta)
	}
	got, err := os.ReadFile(filepath.Join(StagingDir(dst), "vault.key"))
	if err != nil || VaultKeyID(got) != vf.KeyID {
		t.Fatalf("the stage's key: %v", err)
	}
	sr, err := store.Open(filepath.Join(StagingDir(dst), "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sr.UseVaultKey(got); err != nil {
		t.Fatal(err)
	}
	if v, err := sr.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("the restored setting: %q %v", v, err)
	}
	sr.Close()
	if err := os.RemoveAll(StagingDir(dst)); err != nil {
		t.Fatal(err)
	}

	// a discard: the restore goes through, the sealed credentials are blanked, no key
	dst2 := filepath.Join(t.TempDir(), "d")
	if _, err := RestoreArchive(bytes.NewReader(buf.Bytes()), bk, dst2, RestoreVault{Discard: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(StagingDir(dst2), "vault.key")); err == nil {
		t.Fatal("a discard left a key behind")
	}
	sd, err := store.Open(filepath.Join(StagingDir(dst2), "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sd.Close()
	if v := sd.Setting("websearch_token"); v != "" {
		t.Fatalf("the discard left the setting: %q", v)
	}
	rawDB, err := sql.Open("sqlite", filepath.Join(StagingDir(dst2), "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var n int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM providers WHERE api_key != ''`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the discard left provider keys: %d %v", n, err)
	}
}

// An archive from before vault keys left backups carries its own key: it restores without
// one, and a key given for it must still be its key.
func TestGateVaultOldArchive(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	other := VaultKeyText(randomKey(t))

	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "vault.key"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gateVault(stage, backup.Meta{}, RestoreVault{}); err != nil {
		t.Fatalf("an older archive without a key: %v", err)
	}
	if err := gateVault(stage, backup.Meta{}, RestoreVault{Raw: []byte(other)}); err == nil {
		t.Fatal("a wrong key was accepted for an older archive")
	}
	if err := gateVault(stage, backup.Meta{}, RestoreVault{Raw: []byte(VaultKeyText(key))}); err != nil {
		t.Fatalf("the older archive's own key: %v", err)
	}

	// a newer archive without its key is refused; an older one without one goes through
	// (the oldest backups predate the vault key and hold nothing sealed)
	empty := t.TempDir()
	if err := gateVault(empty, backup.Meta{VaultKeyID: VaultKeyID(key)}, RestoreVault{}); err == nil {
		t.Fatal("a newer archive was accepted without its key")
	}
	if err := gateVault(empty, backup.Meta{}, RestoreVault{}); err != nil {
		t.Fatalf("an older archive without a key: %v", err)
	}
}

// The export and a further rotation work from the key the store seals with, not from the
// file: a rename that failed leaves a retired key on disk while the server runs on the key
// in .next. The export must carry the key in use (a backup taken since can only be opened
// with it), and the next rotation must succeed from it.
func TestVaultUsesKeyInUseNotFile(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	stale, err := os.ReadFile(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.RotateVaultKey()
	if err != nil {
		t.Fatal(err)
	}
	// the rename failed: the file on disk holds the retired key again
	if err := os.WriteFile(filepath.Join(dir, "vault.key"), stale, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if f.KeyID != first || len(f.Keys) == 0 || f.Keys[0].KeyID != first {
		t.Fatalf("the export carried the file's key, not the one in use: %+v", f)
	}
	// a further rotation works from the key in use and puts the file right
	second, err := e.RotateVaultKey()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "vault.key"))
	if err != nil || VaultKeyID(b) != second {
		t.Fatalf("the key file didn't follow the rotation: %v", err)
	}
	if v, err := st.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("the sealed setting after two rotations: %q %v", v, err)
	}
}

// The status says an export is stale once the key is rotated: the file can't restore
// backups taken after the rotation. An export counts once acknowledged.
func TestVaultStatusExportStale(t *testing.T) {
	dir := t.TempDir()
	e, _ := plane(t, dir)
	f, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.VaultExportAck(f.KeyID, f.Created); err != nil {
		t.Fatal(err)
	}
	if s := e.VaultStatus(); s.ExportedAt == 0 || s.ExportedStale {
		t.Fatalf("status after an export: %+v", s)
	}
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatal(err)
	}
	if s := e.VaultStatus(); !s.ExportedStale {
		t.Fatalf("the export is stale after a rotation: %+v", s)
	}
	f2, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if s := e.VaultStatus(); !s.ExportedStale {
		t.Fatalf("a prepared but unacknowledged export cleared the staleness: %+v", s)
	}
	if _, err := e.VaultExportAck(f2.KeyID, f2.Created); err != nil {
		t.Fatal(err)
	}
	if s := e.VaultStatus(); s.ExportedStale {
		t.Fatalf("a fresh export is still stale: %+v", s)
	}
}

// An export counts only once the client acknowledges the very file the server prepared last,
// under the key still in use: a file from before a rotation, an older export, a made-up one
// or a missing field is refused, and nothing is recorded.
func TestVaultExportAck(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	if _, err := e.VaultExportAck("", 1); err == nil || errors.Is(err, ErrVaultExportStale) {
		t.Fatalf("an ack without a key id: %v, want a bad request", err)
	}
	if _, err := e.VaultExportAck(e.VaultKeyID(), 0); err == nil || errors.Is(err, ErrVaultExportStale) {
		t.Fatalf("an ack without created: %v, want a bad request", err)
	}
	// no export prepared yet
	if _, err := e.VaultExportAck(e.VaultKeyID(), time.Now().UnixMilli()); !errors.Is(err, ErrVaultExportStale) {
		t.Fatalf("an ack with no export prepared: %v", err)
	}
	f1, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if v := st.Setting(store.VaultExportedKey); v != "" {
		t.Fatalf("preparing an export recorded it as kept: %q", v)
	}
	time.Sleep(2 * time.Millisecond) // (a later export, a later created)
	f2, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if f2.Created == f1.Created {
		t.Fatal("two exports with one created time")
	}
	// the older file isn't the last export prepared
	if _, err := e.VaultExportAck(f1.KeyID, f1.Created); !errors.Is(err, ErrVaultExportStale) {
		t.Fatalf("an ack of an older export: %v", err)
	}
	if e.VaultStatus().ExportedAt != 0 {
		t.Fatal("a refused ack recorded the export")
	}
	s, err := e.VaultExportAck(f2.KeyID, f2.Created)
	if err != nil || s.ExportedAt == 0 || s.ExportedStale || s.KeyID != f2.KeyID {
		t.Fatalf("the ack of the last export: %+v %v", s, err)
	}
	if st.Setting(store.VaultExportedKeyIDKey) != f2.KeyID {
		t.Fatal("the ack didn't record the key it covers")
	}
	// (acknowledging the same file again is harmless: a client's retry)
	if _, err := e.VaultExportAck(f2.KeyID, f2.Created); err != nil {
		t.Fatalf("a repeated ack: %v", err)
	}
	// a file prepared before a rotation can't be acknowledged after it
	f3, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.VaultExportAck(f3.KeyID, f3.Created); !errors.Is(err, ErrVaultExportStale) {
		t.Fatalf("an ack of an export from before the rotation: %v", err)
	}
	if !e.VaultStatus().ExportedStale {
		t.Fatal("the status doesn't say the kept export is stale after the rotation")
	}
}

// A rotation that didn't finish is refused until the server's next start adopts or discards
// it: rotating over it could discard the only copy of the key the database is sealed under.
func TestVaultRotateRefusesWhileRotating(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	if err := st.SetSetting(store.VaultRotatingKey, "deadbeefdeadbeef"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RotateVaultKey(); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("rotated over an unfinished one: %v", err)
	}
	if !e.VaultStatus().Rotating {
		t.Fatal("the status doesn't show the rotation under way")
	}
	if err := st.DeleteSettings(store.VaultRotatingKey); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatalf("after the restart would have resolved it: %v", err)
	}
}

// backupHasFile says whether an archive holds a file (its manifest lists every one).
func backupHasFile(archive []byte, key []byte, name string) bool {
	found := false
	if _, _, err := backup.Read(bytes.NewReader(archive), key, func(backup.Meta) error { return nil }, func(f backup.File) error {
		if f.Rel == name {
			found = true
		}
		return nil
	}); err != nil {
		return false
	}
	return found
}

// The re-seal's commit is made durable before the rename puts the new key in place: with
// synchronous NORMAL a power cut after the rename could otherwise lose the commit, leaving the
// database sealed under the old key and only the new one on disk.
func TestVaultRotationDurableBeforeRename(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	keyPath := filepath.Join(dir, "vault.key")
	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	old := vaultDurable
	t.Cleanup(func() { vaultDurable = old })
	calls := 0
	vaultDurable = func(s *store.Store) error {
		calls++
		// called after the commit, before the rename: the file still holds the old key and
		// the new one waits in .next
		if b, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(b, before) {
			t.Errorf("vault.key changed before the commit was made durable: %v", err)
		}
		if _, err := os.Stat(keyPath + ".next"); err != nil {
			t.Errorf("no .next while the commit is made durable: %v", err)
		}
		return s.Durable()
	}
	keyID, err := e.RotateVaultKey()
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("the rotation made its commit durable %d times, want once", calls)
	}
	if b, err := os.ReadFile(keyPath); err != nil || VaultKeyID(b) != keyID {
		t.Fatalf("the key file didn't follow the rotation: %v", err)
	}
}

// A commit that can't be made durable stops the rotation before the rename: the old key stays
// in vault.key, the new one in .next, and the marker stays for the next start to resolve.
func TestVaultRotationDurableFailureKeepsNext(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	keyPath := filepath.Join(dir, "vault.key")
	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	old := vaultDurable
	t.Cleanup(func() { vaultDurable = old })
	vaultDurable = func(*store.Store) error { return os.ErrPermission }
	if _, err := e.RotateVaultKey(); err == nil || !strings.Contains(err.Error(), "durable") {
		t.Fatalf("the rotation went on without a durable commit: %v", err)
	}
	if b, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(b, before) {
		t.Fatalf("vault.key was replaced although the commit wasn't durable: %v", err)
	}
	next, err := os.ReadFile(keyPath + ".next")
	if err != nil || len(next) != 32 {
		t.Fatalf("the new key's .next is gone: %v", err)
	}
	if st.Setting(store.VaultRotatingKey) != VaultKeyID(next) {
		t.Fatal("the rotation marker was cleared: the next start must resolve the rotation")
	}
	// the server keeps working on the key the database is sealed under
	if v, err := st.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("the sealed setting after the stopped rotation: %q %v", v, err)
	}
}

// Retired keys are listed in the status (metadata only) and forgotten by id or all at once:
// the key in use never, an unknown id forgets nothing, and nothing while a rotation is under
// way or unresolved. A later export no longer carries a forgotten key.
func TestForgetRetiredVaultKeys(t *testing.T) {
	dir := t.TempDir()
	e, st := plane(t, dir)
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	if s := e.VaultStatus(); s.RetiredKeys == nil || len(s.RetiredKeys) != 0 || s.OldKeys != 0 {
		t.Fatalf("status before a rotation: %+v", s)
	}
	first := e.VaultKeyID()
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatal(err)
	}
	second := e.VaultKeyID()
	time.Sleep(2 * time.Millisecond) // (the retired keys are listed by when they were kept)
	if _, err := e.RotateVaultKey(); err != nil {
		t.Fatal(err)
	}
	s := e.VaultStatus()
	if s.OldKeys != 2 || len(s.RetiredKeys) != 2 || s.RetiredKeys[0].KeyID != first || s.RetiredKeys[1].KeyID != second || s.RetiredKeys[0].Created == 0 {
		t.Fatalf("the retired keys: %+v", s)
	}
	// the body: exactly one of key_ids and all
	for _, c := range []struct {
		ids []string
		all bool
	}{{nil, false}, {[]string{first}, true}, {[]string{""}, false}} {
		if _, err := e.ForgetRetiredVaultKeys(c.ids, c.all); err == nil || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
			t.Errorf("forget %v all=%v: %v, want a bad request", c.ids, c.all, err)
		}
	}
	// the key in use: never
	if _, err := e.ForgetRetiredVaultKeys([]string{e.VaultKeyID()}, false); err == nil || errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("forgetting the key in use: %v", err)
	}
	// an unknown id: nothing forgotten
	if _, err := e.ForgetRetiredVaultKeys([]string{first, "0123456789abcdef"}, false); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unknown id: %v, want not found", err)
	}
	if n := e.VaultStatus().OldKeys; n != 2 {
		t.Fatalf("a refused forget forgot keys: %d left", n)
	}
	// a rotation under way (the slot) or unresolved (the marker): refused
	if _, err := e.bk.start("rotate", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ForgetRetiredVaultKeys([]string{first}, false); !errors.Is(err, ErrVaultRotating) {
		t.Fatalf("forget during a rotation: %v, want rotation in progress", err)
	}
	e.bk.finish(nil, nil)
	if err := st.SetSetting(store.VaultRotatingKey, "deadbeefdeadbeef"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ForgetRetiredVaultKeys(nil, true); !errors.Is(err, ErrVaultRotating) {
		t.Fatalf("forget with a rotation unresolved: %v, want rotation in progress", err)
	}
	if err := st.DeleteSettings(store.VaultRotatingKey); err != nil {
		t.Fatal(err)
	}
	// by id
	if n, err := e.ForgetRetiredVaultKeys([]string{first}, false); err != nil || n != 1 {
		t.Fatalf("forget the first key: %d %v", n, err)
	}
	f, err := e.VaultExport()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range f.Keys {
		if k.KeyID == first {
			t.Fatal("the export still carries the forgotten key")
		}
	}
	if len(f.Keys) != 2 {
		t.Fatalf("the export's keys: %d, want the key in use and one retired", len(f.Keys))
	}
	// all
	if n, err := e.ForgetRetiredVaultKeys(nil, true); err != nil || n != 1 {
		t.Fatalf("forget all: %d %v", n, err)
	}
	if s := e.VaultStatus(); s.OldKeys != 0 || len(s.RetiredKeys) != 0 {
		t.Fatalf("status after forgetting all: %+v", s)
	}
	if v, err := st.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("the sealed setting after the forget: %q %v", v, err)
	}
}
