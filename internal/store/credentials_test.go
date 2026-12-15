package store

import (
	"strings"
	"testing"
)

// Every write or removal of a stored credential moves CredentialsVersion on (what keeps
// credentials in memory reads them again); other writes don't.
func TestCredentialsVersionMovesOnEveryCredentialWrite(t *testing.T) {
	s := testStore(t)
	p := &Project{Name: "p"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	var pv *Provider
	conn := &Connection{Kind: "gitlab", Name: "gl", Secret: []byte(`{"token":"one"}`)}
	mcp := &McpServer{Name: "m", Slug: "m", URL: "https://m.example.org", Auth: "oauth", Status: "new"}
	steps := []struct {
		name  string
		write func() error
	}{
		{"CreateProvider", func() (err error) {
			pv, err = s.CreateProvider("pv", "openai-compatible", "http://127.0.0.1:1/v1", "k1")
			return err
		}},
		{"SetProviderKey", func() error { return s.SetProviderKey(pv.ID, "k2") }},
		{"PutSecret", func() error { return s.PutSecret(p.ID, "T", "v", "chat") }},
		{"DeleteSecret", func() error { return s.DeleteSecret(p.ID, "T") }},
		{"PutRegistryLogin", func() error { return s.PutRegistryLogin(p.ID, "ghcr.io", "u", "pw") }},
		{"DeleteRegistryLogin", func() error { return s.DeleteRegistryLogin(p.ID, "ghcr.io") }},
		{"PutConnection", func() error { return s.PutConnection(conn) }},
		{"UpdateConnection", func() error { conn.Secret = []byte(`{"token":"two"}`); return s.UpdateConnection(conn) }},
		{"DeleteConnection", func() error { return s.DeleteConnection(conn.ID) }},
		{"CreateMcpServer", func() error { return s.CreateMcpServer(mcp) }},
		{"UpdateMcpServer (a token)", func() error {
			_, err := s.UpdateMcpServer(mcp.ID, func(x *McpServer) error { x.Credential = `{"access":"a"}`; return nil })
			return err
		}},
		{"UpdateMcpServer (a sign-in)", func() error {
			_, err := s.UpdateMcpServer(mcp.ID, func(x *McpServer) error { x.Client = `{"client_id":"c"}`; return nil })
			return err
		}},
		{"DeleteMcpServer", func() error { return s.DeleteMcpServer(mcp.ID) }},
		{"PutBackupConfig", func() error { return s.PutBackupConfig(&BackupConfig{Bucket: "b", SecretKey: "s"}) }},
		{"PutBackupConfig (off)", func() error { return s.PutBackupConfig(nil) }},
		{"SetSealedSetting", func() error { return s.SetSealedSetting("websearch_auth_secret", "w") }},
		{"SetSealedSetting (removed)", func() error { return s.SetSealedSetting("websearch_auth_secret", "") }},
		{"DeleteProvider", func() error { return s.DeleteProvider(pv.ID) }},
		{"DeleteProject", func() error { _, err := s.DeleteProject(p.ID); return err }},
	}
	for _, st := range steps {
		before := s.CredentialsVersion()
		if err := st.write(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if s.CredentialsVersion() == before {
			t.Errorf("%s left the credentials' version at %d", st.name, before)
		}
	}
	// a rename, a project's other settings: not credentials
	other := &McpServer{Name: "o", Slug: "o", URL: "https://o.example.org", Auth: "oauth", Status: "new"}
	if err := s.CreateMcpServer(other); err != nil {
		t.Fatal(err)
	}
	q := &Project{Name: "q"}
	if err := s.CreateProject(q); err != nil {
		t.Fatal(err)
	}
	before := s.CredentialsVersion()
	if _, err := s.UpdateMcpServer(other.ID, func(x *McpServer) error { x.Name = "renamed"; return nil }); err != nil {
		t.Fatal(err)
	}
	q.Name = "q2"
	if err := s.UpdateProject(q); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("retention_days", "3"); err != nil {
		t.Fatal(err)
	}
	if s.CredentialsVersion() != before {
		t.Errorf("writes of no credential moved the version: %d to %d", before, s.CredentialsVersion())
	}
}

// AllSecrets lists every project's secrets; SealedSettings the sealed settings only (not the
// backup settings, nor plain ones), decrypted.
func TestAllSecretsAndSealedSettings(t *testing.T) {
	s := testStore(t)
	key, err := LoadVaultKey(t.TempDir() + "/vault.key")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		p := &Project{Name: name}
		if err := s.CreateProject(p); err != nil {
			t.Fatal(err)
		}
		if err := s.PutSecret(p.ID, "S", "value-"+name, "chat"); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.AllSecrets()
	if err != nil || len(all) != 2 || all[0].Value == all[1].Value || !strings.HasPrefix(all[0].Value, "value-") {
		t.Errorf("AllSecrets: %+v %v", all, err)
	}
	_ = s.SetSealedSetting("sealed_one", "sealed-value")
	_ = s.SetSetting("plain_one", "plain-value")
	_ = s.PutBackupConfig(&BackupConfig{Bucket: "b"})
	got, err := s.SealedSettings()
	if err != nil || len(got) != 1 || got["sealed_one"] != "sealed-value" {
		t.Errorf("SealedSettings: %v %v", got, err)
	}
}
