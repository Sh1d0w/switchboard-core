package store

import (
	"errors"
	"path/filepath"
	"testing"
)

// Provider names are unique, case aside: a new one or a rename to a taken name is refused
// as a conflict; renaming to its own name in another case is fine.
func TestProviderNamesUnique(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a, err := st.CreateProvider("Work", "anthropic", "https://api.anthropic.com/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProvider(" work ", "anthropic", "https://api.anthropic.com/v1", "k"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a duplicate name: %v", err)
	}
	b, _ := st.CreateProvider("Personal", "anthropic", "https://api.anthropic.com/v1", "k")
	if err := st.RenameProvider(b.ID, "WORK"); !errors.Is(err, ErrConflict) || err.Error() != `a connection named "WORK" already exists` {
		t.Fatalf("rename to a taken name: %v", err)
	}
	// case folding beyond ASCII (SQLite's lower() wouldn't see these as the same)
	if _, err := st.CreateProvider("Équipe", "anthropic", "https://api.anthropic.com/v1", "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProvider("ÉQUIPE", "anthropic", "https://api.anthropic.com/v1", "k"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a duplicate in other case, beyond ASCII: %v", err)
	}
	if n, _ := st.FreeProviderName("équipe"); n != "équipe (2)" {
		t.Fatalf("free name beyond ASCII: %q", n)
	}
	if err := st.RenameProvider(a.ID, "work"); err != nil {
		t.Fatalf("its own name in another case: %v", err)
	}
	if err := st.RenameProvider("pv_nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown provider: %v", err)
	}
	if n, _ := st.FreeProviderName("Personal"); n != "Personal (2)" {
		t.Fatalf("free name: %q", n)
	}
	if err := st.SetProviderTier(b.ID, "flex"); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Provider(b.ID); p.ServiceTier != "flex" || p.Name != "Personal" {
		t.Fatalf("tier: %+v", p)
	}
}

// Names used twice before they had to be unique get " (2)", " (3)" by creation order,
// skipping a name that already exists; it runs once.
func TestDuplicateProviderNamesMigrated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range []string{"Anthropic", "anthropic", "Anthropic (2)", "Anthropic", "Other", "Ünit", "ünit"} {
		if _, err := st.db.Exec(`INSERT INTO providers(id,name,kind,base_url,api_key,created) VALUES(?,?,?,?,?,?)`,
			"pv_"+string(rune('a'+i)), n, "anthropic", "https://api.anthropic.com/v1", "", 100+i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(`DELETE FROM settings WHERE key='provider_names_unique'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ps, _ := st.Providers()
	var got []string
	for _, p := range ps {
		got = append(got, p.Name)
	}
	want := []string{"Anthropic", "anthropic (3)", "Anthropic (2)", "Anthropic (4)", "Other", "Ünit", "ünit (2)"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("names: %q, want %q", got, want)
		}
	}
}

// A provider records when its key was saved; a Claude subscription's runs out a year after,
// counted again when the token is replaced. Other kinds have no end.
func TestProviderKeyExpiry(t *testing.T) {
	st := openTest(t)
	api, _ := st.CreateProvider("API", "anthropic", "https://api.anthropic.com/v1", "k")
	sub, err := st.CreateProvider("Claude", "claude-subscription", "https://api.anthropic.com/v1", "sk-ant-oat01-x")
	if err != nil {
		t.Fatal(err)
	}
	year := int64(365 * 24 * 60 * 60 * 1000)
	if sub.KeySet == 0 || sub.Expires != sub.KeySet+year || api.Expires != 0 || api.KeySet == 0 {
		t.Fatalf("made: sub %+v, api %+v", sub, api)
	}
	if _, err := st.db.Exec(`UPDATE providers SET key_set=1000 WHERE id=?`, sub.ID); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Provider(sub.ID); p.Expires != 1000+year {
		t.Errorf("read: %+v", p)
	}
	if err := st.SetProviderKey(sub.ID, "sk-ant-oat01-y"); err != nil {
		t.Fatal(err)
	}
	ps, _ := st.Providers()
	for _, p := range ps {
		if p.ID == sub.ID && (p.KeySet <= 1000 || p.Expires != p.KeySet+year) {
			t.Errorf("replaced: %+v", p)
		}
		if p.ID == api.ID && p.Expires != 0 {
			t.Errorf("an API key ends: %+v", p)
		}
	}
	// no token, nothing that runs out
	if err := st.SetProviderKey(sub.ID, ""); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Provider(sub.ID); p.HasKey || p.Expires != 0 {
		t.Errorf("without a token: %+v", p)
	}
}
