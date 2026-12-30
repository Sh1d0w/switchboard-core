package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func planStore(t *testing.T) (*Store, *Provider) {
	t.Helper()
	s := testStore(t)
	if err := s.UseVaultKey(bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateProvider("ChatGPT plan", ChatGPTPlanKind, "https://api.openai.com/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	return s, p
}

func TestPlanTokensSealedAndRenewed(t *testing.T) {
	s, p := planStore(t)
	want := PlanTokens{Access: "acc-1", Refresh: "ref-1", Expires: 10, EarliestRefresh: 5}
	if err := s.SetPlanTokens(p.ID, want, true); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PlanTokens(p.ID); err != nil || got != want {
		t.Fatalf("read back %+v, %v", got, err)
	}
	var key, cred string
	if err := s.db.QueryRow(`SELECT api_key, credential FROM providers WHERE id=?`, p.ID).Scan(&key, &cred); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{key, cred} {
		if !bytes.HasPrefix([]byte(v), []byte(sealedPrefix)) {
			t.Errorf("stored in the clear: %q", v)
		}
	}
	before, _ := s.Provider(p.ID)
	v := s.CredentialsVersion()
	want.Access, want.Refresh = "acc-2", "ref-2"
	if err := s.SetPlanTokens(p.ID, want, false); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Provider(p.ID)
	if after.APIKey != "acc-2" || after.KeySet != before.KeySet || !after.HasKey {
		t.Errorf("after a renewal: %+v", after)
	}
	if s.CredentialsVersion() == v {
		t.Error("a renewal left the credentials' version")
	}
}

func TestOneChatGPTPlan(t *testing.T) {
	s, _ := planStore(t)
	if _, err := s.CreateProvider("Another", ChatGPTPlanKind, "https://api.openai.com/v1", ""); err == nil {
		t.Fatal("a second ChatGPT plan was saved")
	}
	key, err := s.CreateProvider("OpenAI", "openai", "https://api.openai.com/v1", "sk-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlanTokens(key.ID, PlanTokens{Access: "a"}, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("tokens saved on an API key's provider: %v", err)
	}
}

func TestSnapshotHasNoPlanTokens(t *testing.T) {
	s, p := planStore(t)
	other, err := s.CreateProvider("OpenAI", "openai", "https://api.openai.com/v1", "sk-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlanTokens(p.ID, PlanTokens{Access: "acc-1", Refresh: "ref-1"}, true); err != nil {
		t.Fatal(err)
	}
	var key, cred string
	if err := s.db.QueryRow(`SELECT api_key, credential FROM providers WHERE id=?`, p.ID).Scan(&key, &cred); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "copy.db")
	if err := s.SnapshotTo(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte(cred)) {
		t.Error("the copy holds the sealed ChatGPT tokens")
	}
	c, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.UseVaultKey(bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	if got, err := c.PlanTokens(p.ID); err != nil || got.Access != "" || got.Refresh != "" {
		t.Errorf("the copy's sign-in: %+v, %v", got, err)
	}
	if k, _ := c.Provider(other.ID); k == nil || k.APIKey != "sk-1" {
		t.Errorf("the API key in the copy: %+v", k)
	}
	if got, _ := s.PlanTokens(p.ID); got.Access != "acc-1" {
		t.Error("the snapshot changed the server's own sign-in")
	}
}
