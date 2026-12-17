package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestVault(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// values stored before encryption was turned on
	pv, _ := st.CreateProvider("a", "anthropic", "https://api.anthropic.com/v1", "sk-plain")
	_ = st.PutSecret("pj", "TOKEN", "s3cret", "chat")
	_ = st.PutConnection(&Connection{Kind: "gitlab", Name: "g", Secret: json.RawMessage(`{"token":"glpat"}`)})

	key, err := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := LoadVaultKey(filepath.Join(dir, "vault.key")); string(again) != string(key) {
		t.Fatal("key not reused")
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	_ = st.PutSecret("pj", "OTHER", "two", "chat")

	// nothing readable in the database itself
	for _, q := range []string{`SELECT api_key FROM providers`, `SELECT value FROM secrets`, `SELECT secret FROM connections`} {
		rows, _ := st.db.Query(q)
		for rows.Next() {
			var v string
			_ = rows.Scan(&v)
			if !strings.HasPrefix(v, sealedPrefix) {
				t.Errorf("%s: stored in the clear: %q", q, v)
			}
		}
		rows.Close()
	}
	// and everything reads back
	if p, _ := st.Provider(pv.ID); p.APIKey != "sk-plain" || !p.HasKey {
		t.Errorf("provider key %+v", p)
	}
	if ss, _ := st.Secrets("pj"); len(ss) != 2 || ss[0].Value != "two" || ss[1].Value != "s3cret" {
		t.Errorf("secrets %+v", ss)
	}
	if cs, _ := st.Connections(); len(cs) != 1 || string(cs[0].Secret) != `{"token":"glpat"}` {
		t.Errorf("connections %+v", cs)
	}
	// a value moved to another column doesn't decrypt
	var sealed string
	_ = st.db.QueryRow(`SELECT value FROM secrets WHERE name='TOKEN'`).Scan(&sealed)
	if _, err := st.unseal("providers.api_key", sealed); err == nil {
		t.Error("a secret decrypted as a provider key")
	}
}

func TestVaultLeavesNoClearCopies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.PutSecret("pj", "TOKEN", "find-me-in-the-file", "chat")
	key, _ := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	st.Close()
	for _, f := range []string{path, path + "-wal"} {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "find-me-in-the-file") {
			t.Errorf("%s still holds the clear value", filepath.Base(f))
		}
	}
}

func TestVaultRefusesWrongKey(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key, _ := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	_ = st.PutSecret("pj", "TOKEN", "s3cret", "chat")
	// vault.key lost: a new one is made, and must be refused
	other, _ := LoadVaultKey(filepath.Join(dir, "other.key"))
	if err := st.UseVaultKey(other); err == nil || !strings.Contains(err.Error(), "doesn't open") {
		t.Errorf("wrong key accepted: %v", err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Errorf("right key refused: %v", err)
	}
}

func TestSealedSetting(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key, _ := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	if v, err := st.SealedSetting("websearch_token"); v != "" || err != nil {
		t.Fatalf("unset: %q %v", v, err)
	}
	if err := st.SetSealedSetting("websearch_token", "hunter2"); err != nil {
		t.Fatal(err)
	}
	if raw := st.Setting("websearch_token"); !strings.HasPrefix(raw, sealedPrefix) || strings.Contains(raw, "hunter2") {
		t.Errorf("stored in the clear: %q", raw)
	}
	if v, err := st.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Errorf("read back %q %v", v, err)
	}
	// bound to its key: moved under another name it doesn't open
	_ = st.SetSetting("other", st.Setting("websearch_token"))
	if _, err := st.SealedSetting("other"); err == nil {
		t.Error("a sealed setting opened under another key")
	}
	if err := st.SetSealedSetting("websearch_token", ""); err != nil || st.Setting("websearch_token") != "" {
		t.Errorf("not removed: %v", err)
	}
}

// Rotation re-seals everything under a new key in one go: the values still read, the old key
// is kept sealed under the new one, and a fresh store opens the database with the new key
// only. Discard blanks every sealed value for a restore without its key.
func TestVaultRotate(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _ = st.CreateProvider("a", "anthropic", "https://api.anthropic.com/v1", "sk-old")
	_ = st.PutSecret("pj", "TOKEN", "s3cret", "chat")
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	_ = st.PutBackupConfig(&BackupConfig{Endpoint: "https://s3.example.com", Bucket: "b", Key: "sbk1-x"})
	key, err := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	if got := st.Setting(VaultKeyIDKey); got != VaultKeyFingerprint(key) {
		t.Fatalf("vault_key_id is %s, want the key's fingerprint", got)
	}
	if err := st.CheckSealedSetting(); err != nil {
		t.Fatal(err)
	}

	newKey := bytes.Repeat([]byte{7}, 32)
	if err := st.RotateVaultKey(key, newKey); err != nil {
		t.Fatal(err)
	}
	if got := st.Setting(VaultKeyIDKey); got != VaultKeyFingerprint(newKey) {
		t.Fatalf("vault_key_id didn't follow the rotation: %s", got)
	}
	if v, err := st.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("sealed setting after rotation: %q %v", v, err)
	}
	c, err := st.BackupConfig()
	if err != nil || c == nil || c.Bucket != "b" {
		t.Fatalf("backup settings after rotation: %v %v", c, err)
	}
	old, err := st.OldVaultKeys()
	if err != nil || len(old) != 1 || !bytes.Equal(old[0].Key, key) {
		t.Fatalf("old keys: %v %v", old, err)
	}
	// the old ciphertext is gone from the database file (secure_delete overwrites it)
	for _, f := range []string{filepath.Join(dir, "db"), filepath.Join(dir, "db-wal")} {
		b, err := os.ReadFile(f)
		if err == nil && strings.Contains(string(b), "s3cret") {
			t.Errorf("%s still holds a clear value", filepath.Base(f))
		}
	}

	// a fresh store: the old key no longer opens the database, the new one does
	old2, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	err = old2.UseVaultKey(key)
	old2.Close()
	if err == nil {
		t.Fatal("the old key still opens the database after a rotation")
	}
	fresh, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := fresh.UseVaultKey(newKey); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CheckSealedSetting(); err != nil {
		t.Fatal(err)
	}
	if v, err := fresh.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("read back after rotation: %q %v", v, err)
	}
}

func TestVaultDiscard(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _ = st.CreateProvider("a", "anthropic", "https://api.anthropic.com/v1", "sk-old")
	_ = st.PutSecret("pj", "TOKEN", "s3cret", "chat")
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	key, err := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	if err := st.DiscardSealedCredentials(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM providers WHERE api_key != ''`,
		`SELECT COUNT(*) FROM secrets WHERE value != ''`,
		`SELECT COUNT(*) FROM settings WHERE value LIKE 'enc1:%'`,
		`SELECT COUNT(*) FROM vault_old_keys`,
	} {
		var n int
		if err := st.db.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: %d (%v)", q, n, err)
		}
	}
	if st.Setting(VaultKeyIDKey) != "" {
		t.Error("vault_key_id survived the discard")
	}
	// the server starts again with a fresh key and nothing sealed
	fresh, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	k2, err := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.UseVaultKey(k2); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CheckSealedSetting(); err != nil {
		t.Fatal(err)
	}
}

// The rotation works from the key the store seals with (CurrentVaultKey), and refuses one
// that isn't it: re-sealing from a key the database isn't sealed under would leave every
// value unreadable.
func TestVaultRotateFromKeyInUse(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	key, err := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	got, err := st.CurrentVaultKey()
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("the key in use: %x %v", got, err)
	}
	if err := st.RotateVaultKey(bytes.Repeat([]byte{3}, 32), bytes.Repeat([]byte{4}, 32)); err == nil {
		t.Fatal("rotated from a key that isn't in use")
	}
	newKey := bytes.Repeat([]byte{7}, 32)
	if err := st.RotateVaultKey(key, newKey); err != nil {
		t.Fatal(err)
	}
	got, err = st.CurrentVaultKey()
	if err != nil || !bytes.Equal(got, newKey) {
		t.Fatalf("the key in use didn't follow the rotation: %x %v", got, err)
	}
	if ks, err := st.RetiredVaultKeys(); err != nil || len(ks) != 1 || ks[0].KeyID != VaultKeyFingerprint(key) {
		t.Fatalf("the retired keys: %+v %v", ks, err)
	}
}

// An error from RotateVaultKey means nothing was committed: the store still seals and opens
// with the key in use. (The engine discards the new key file on an error, so a post-commit
// error would delete the only copy of the key the database is sealed under.)
func TestVaultRotationErrorLeavesStoreUsable(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.SetSealedSetting("websearch_token", "hunter2")
	_ = st.SetSealedSetting("other_token", "hunter3")
	key, err := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	// a sealed value no key can open
	if _, err := st.db.Exec(`UPDATE settings SET value=? WHERE key=?`, sealedPrefix+"notavalidkey", "other_token"); err != nil {
		t.Fatal(err)
	}
	if err := st.RotateVaultKey(key, bytes.Repeat([]byte{7}, 32)); err == nil {
		t.Fatal("a rotation over a damaged value went through")
	}
	if v, err := st.SealedSetting("websearch_token"); v != "hunter2" || err != nil {
		t.Fatalf("after the failed rotation: %q %v", v, err)
	}
	got, err := st.CurrentVaultKey()
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("the key in use changed: %x %v", got, err)
	}
	if err := st.SetSealedSetting("third", "hunter4"); err != nil {
		t.Fatal(err)
	}
	if v, err := st.SealedSetting("third"); v != "hunter4" || err != nil {
		t.Fatalf("sealing after the failed rotation: %q %v", v, err)
	}
}

// Sealed writes racing a rotation stay readable: the seal happens under the store's lock,
// in the same hold as the write, and a read that straddles the re-seal's commit falls back
// to the retired cipher. (Run with -race: the cipher is published atomically.)
func TestVaultRotationRacesSealedWrites(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.PutSecret("pj", "TOKEN", "s3cret", "chat"); err != nil {
		t.Fatal(err)
	}
	key, err := LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	k1, k2 := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{8}, 32)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				host := fmt.Sprintf("h%d.example.com", i)
				if err := st.PutRegistryLogin("pj", host, "u", "pw-"+host); err != nil {
					t.Error(err)
					return
				}
				if err := st.PutBackupConfig(&BackupConfig{Endpoint: "https://e.example.com", Bucket: "b", Key: "k"}); err != nil {
					t.Error(err)
					return
				}
			}
		}(i)
	}
	// the store's key first, then k1 and k2 back and forth
	pairs := [][2][]byte{{key, k1}, {k1, k2}, {k2, k1}, {k1, k2}, {k2, k1}}
	var rotErr error
	for _, p := range pairs {
		if rotErr = st.RotateVaultKey(p[0], p[1]); rotErr != nil {
			break
		}
	}
	close(stop)
	wg.Wait()
	if rotErr != nil {
		t.Fatal(rotErr)
	}
	secs, err := st.Secrets("pj")
	if err != nil {
		t.Fatalf("secrets after the rotations: %v", err)
	}
	var token, logins int
	for _, s := range secs {
		if s.Name == "TOKEN" {
			token++
			if s.Value != "s3cret" {
				t.Errorf("TOKEN: %q", s.Value)
			}
		}
		if strings.HasPrefix(s.Name, RegistryLoginPrefix) {
			logins++
		}
	}
	if token != 1 || logins != 4 {
		t.Fatalf("after the rotations: TOKEN x%d, logins x%d", token, logins)
	}
	l, err := st.RegistryLogins("pj")
	if err != nil || len(l) != 4 {
		t.Fatalf("registry logins after the rotations: %v %v", l, err)
	}
	c, err := st.BackupConfig()
	if err != nil || c == nil || c.Bucket != "b" {
		t.Fatalf("backup settings after the rotations: %v %v", c, err)
	}
}

// The retired keys are listed without opening any of them, and forgotten by id (every id must
// be a retired key, or nothing goes) or all at once; the credentials stay readable.
func TestForgetVaultKeys(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if ks, err := st.RetiredVaultKeys(); err != nil || ks == nil || len(ks) != 0 {
		t.Fatalf("no rotation yet: %+v %v, want an empty list", ks, err)
	}
	k0, k1, k2, k3 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32), bytes.Repeat([]byte{3}, 32), bytes.Repeat([]byte{4}, 32)
	if err := st.UseVaultKey(k0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSealedSetting("k", "v"); err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2][]byte{{k0, k1}, {k1, k2}, {k2, k3}} {
		if err := st.RotateVaultKey(r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
	ks, err := st.RetiredVaultKeys()
	if err != nil || len(ks) != 3 {
		t.Fatalf("retired keys after three rotations: %+v %v", ks, err)
	}
	for _, k := range ks {
		if k.KeyID == VaultKeyFingerprint(k3) || k.Created == 0 {
			t.Fatalf("a retired key's metadata: %+v", k)
		}
	}
	// an unknown id among known ones: refused, nothing forgotten
	if _, err := st.ForgetVaultKeys([]string{VaultKeyFingerprint(k0), "0123456789abcdef"}, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown id: %v, want ErrNotFound", err)
	}
	if ks, _ := st.RetiredVaultKeys(); len(ks) != 3 {
		t.Fatalf("a refused forget deleted keys: %+v", ks)
	}
	// by id (a repeated id counts once)
	n, err := st.ForgetVaultKeys([]string{VaultKeyFingerprint(k0), VaultKeyFingerprint(k0)}, false)
	if err != nil || n != 1 {
		t.Fatalf("forget k0: %d %v", n, err)
	}
	old, err := st.OldVaultKeys()
	if err != nil || len(old) != 2 {
		t.Fatalf("the old keys after forgetting one: %+v %v", old, err)
	}
	for _, r := range old {
		if r.KeyID == VaultKeyFingerprint(k0) {
			t.Fatal("the forgotten key is still kept")
		}
	}
	// all
	if n, err := st.ForgetVaultKeys(nil, true); err != nil || n != 2 {
		t.Fatalf("forget all: %d %v", n, err)
	}
	if ks, err := st.RetiredVaultKeys(); err != nil || ks == nil || len(ks) != 0 {
		t.Fatalf("after forgetting all: %+v %v", ks, err)
	}
	if v, err := st.SealedSetting("k"); v != "v" || err != nil {
		t.Fatalf("the sealed setting after the forget: %q %v", v, err)
	}
}
