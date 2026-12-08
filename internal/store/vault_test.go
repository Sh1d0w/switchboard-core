package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
