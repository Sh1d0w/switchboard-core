package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func keyByte(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

// A rotation the server didn't survive: the re-seal committed but the rename didn't, so the
// database is sealed with the next key while the key file still holds the old one. The next
// start adopts the next key. A .next whose re-seal never committed is dropped.
func TestOpenVaultFinishesRotation(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "switchboard.db")
	old, next := keyByte(1), keyByte(2)

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vault.key"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(old); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSealedSetting("k", "v"); err != nil {
		t.Fatal(err)
	}
	if err := st.RotateVaultKey(old, next); err != nil { // the re-seal commits; the rename doesn't
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vault.key.next"), next, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := openVault(st, dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "vault.key"))
	if err != nil || !bytes.Equal(b, next) {
		t.Fatalf("the next key didn't become the key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vault.key.next")); err == nil {
		t.Fatal("the adopted .next is still there")
	}
	if v, err := st.SealedSetting("k"); v != "v" || err != nil {
		t.Fatalf("the sealed setting after adoption: %q %v", v, err)
	}
	if st.Setting(store.VaultRotatingKey) != "" {
		t.Fatal("the rotation marker survived")
	}
}

// A .next that never committed (the re-seal is one transaction): the key in use opens
// everything, so the leftover is dropped.
func TestOpenVaultDropsStaleNext(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := keyByte(3)
	if err := os.WriteFile(filepath.Join(dir, "vault.key"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vault.key.next"), keyByte(4), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(store.VaultRotatingKey, "abcd"); err != nil {
		t.Fatal(err)
	}
	if err := openVault(st, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vault.key.next")); err == nil {
		t.Fatal("the stale .next is still there")
	}
	if st.Setting(store.VaultRotatingKey) != "" {
		t.Fatal("the rotation marker survived")
	}
}

// Neither key opens the database: the error names both.
func TestOpenVaultReportsBothKeys(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "switchboard.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	real := keyByte(5)
	if err := os.WriteFile(filepath.Join(dir, "vault.key"), keyByte(6), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(real); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSealedSetting("k", "v"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vault.key.next"), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	err = openVault(st, dir)
	if err == nil || !strings.Contains(err.Error(), "doesn't open") || !strings.Contains(err.Error(), "vault.key.next") {
		t.Fatalf("openVault: %v", err)
	}
}

// A rotation marker left behind after a finished rotation (the key in use opens the database,
// no .next waits) is cleared at the start: it would refuse every later rotation for good.
func TestOpenVaultClearsStaleMarker(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "switchboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := keyByte(7)
	if err := os.WriteFile(filepath.Join(dir, "vault.key"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSealedSetting("k", "v"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(store.VaultRotatingKey, store.VaultKeyFingerprint(key)); err != nil {
		t.Fatal(err)
	}
	if err := openVault(st, dir); err != nil {
		t.Fatal(err)
	}
	if st.Setting(store.VaultRotatingKey) != "" {
		t.Fatal("the stale rotation marker survived the start")
	}
	if v, err := st.SealedSetting("k"); v != "v" || err != nil {
		t.Fatalf("the sealed setting: %q %v", v, err)
	}
}
