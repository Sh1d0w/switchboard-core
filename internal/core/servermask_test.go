package core

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// sealedTestEngine is newTestEngine with the store's vault key in use, as on a real server
// (sealed settings are told apart by their sealing).
func sealedTestEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key, err := store.LoadVaultKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UseVaultKey(key); err != nil {
		t.Fatal(err)
	}
	e, err := New(Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

// canary is a made-up credential, low in entropy (the secret scan reads none in the source).
func canary(name string) string { return "canary-" + name + "-" + strings.Repeat("z", 8) }

// ServerMask covers the scope's project secrets and every server credential, and nothing of
// another project's own secrets unless the scope is AllProjects.
func TestServerMaskCoversServerCredentials(t *testing.T) {
	e := sealedTestEngine(t)
	a, b := &store.Project{Name: "a"}, &store.Project{Name: "b"}
	for _, p := range []*store.Project{a, b} {
		if err := e.st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.st.PutSecret(a.ID, "A_TOKEN", canary("a-secret"), "chat"))
	must(e.st.PutSecret(b.ID, "B_TOKEN", canary("b-secret"), "chat"))
	must(e.st.PutRegistryLogin(b.ID, "ghcr.io", "bot", canary("b-registry")))
	_, err := e.st.CreateProvider("openai", "openai-compatible", "https://api.example.org/v1", canary("provider"))
	must(err)
	pem := "-----BEGIN " + "TEST KEY-----\n" + canary("pem-line-one") + "\n" + canary("pem-line-two") + "\n-----END " + "TEST KEY-----"
	gh, _ := json.Marshal(map[string]any{"app_id": 7, "pem": pem})
	must(e.st.PutConnection(&store.Connection{Kind: "github", Name: "gh", Secret: gh}))
	gl, _ := json.Marshal(map[string]string{"token": canary("gitlab")})
	must(e.st.PutConnection(&store.Connection{Kind: "gitlab", Name: "gl", Secret: gl}))
	cred, _ := json.Marshal(mcpCred{Access: canary("mcp-access"), Refresh: canary("mcp-refresh")})
	client, _ := json.Marshal(mcpClientReg{ClientID: "public-client-id", Secret: canary("mcp-client")})
	must(e.st.CreateMcpServer(&store.McpServer{Name: "x", Slug: "x", URL: "https://mcp.example.org", Auth: "oauth", Status: "connected",
		Client: string(client), Credential: string(cred)}))
	hdr, _ := json.Marshal(mcpCred{Header: "X-Key", Scheme: "raw", Value: canary("mcp-header")})
	must(e.st.CreateMcpServer(&store.McpServer{Name: "y", Slug: "y", URL: "https://mcp2.example.org", Auth: "header", Status: "connected", Credential: string(hdr)}))
	must(e.st.PutBackupConfig(&store.BackupConfig{Endpoint: "https://s3.example.org", Bucket: "bk",
		AccessKey: canary("backup-access"), SecretKey: canary("backup-secret"), Key: canary("backup-recovery")}))
	must(e.st.SetSealedSetting(webSecretKey, canary("websearch")))

	server := []string{"provider", "pem-line-one", "pem-line-two", "gitlab", "mcp-access", "mcp-refresh", "mcp-client", "mcp-header",
		"backup-access", "backup-secret", "backup-recovery", "websearch", "b-registry"}
	var text strings.Builder
	for _, n := range append(server, "a-secret", "b-secret") {
		text.WriteString(n + "=" + canary(n) + "\n")
	}
	text.WriteString("client public-client-id, bucket bk\n")
	for _, c := range []struct {
		scope          string
		masked, intact []string
	}{
		{"", server, []string{"a-secret", "b-secret"}},
		{a.ID, append([]string{"a-secret"}, server...), []string{"b-secret"}},
		{AllProjects, append([]string{"a-secret", "b-secret"}, server...), nil},
	} {
		got := e.ServerMask(c.scope)(text.String())
		for _, n := range c.masked {
			if !strings.Contains(got, n+"=•••\n") {
				t.Errorf("scope %q: %s not masked", c.scope, n)
			}
		}
		for _, n := range c.intact {
			if !strings.Contains(got, canary(n)) {
				t.Errorf("scope %q: %s masked", c.scope, n)
			}
		}
		if !strings.Contains(got, "client public-client-id, bucket bk") {
			t.Errorf("scope %q: masked what isn't secret: %q", c.scope, got)
		}
	}
	// the forms a tool may print it in
	b64 := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(canary("provider"))), "=")
	if got := e.ServerMask("")("auth " + b64 + " end"); got != "auth ••• end" {
		t.Errorf("base64 form: %q", got)
	}
	// JSON: values in strings, never keys
	raw, _ := json.Marshal(map[string]any{canary("provider"): "key", "list": []any{"x " + canary("gitlab")}})
	var got map[string]any
	if err := json.Unmarshal(e.ServerMaskJSON("")(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got[canary("provider")] != "key" || got["list"].([]any)[0] != "x •••" {
		t.Errorf("JSON: %v", got)
	}
	// a project's own mask (its events) stays its own secrets only
	ev, _ := json.Marshal(map[string]string{"text": canary("a-secret") + " " + canary("provider")})
	if s := string(e.mask(a.ID, ev)); !strings.Contains(s, "•••") || !strings.Contains(s, canary("provider")) {
		t.Errorf("project mask: %s", s)
	}
}

// A credential written or refreshed is masked from the next call on: every writer moves the
// store's credential version, and an installation token made moves the engine's.
func TestServerMaskFollowsChanges(t *testing.T) {
	e := sealedTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	mask := func(s string) string { return e.ServerMask(p.ID)(s) }
	if got := mask(canary("first")); got != canary("first") {
		t.Fatalf("masked before it was set: %q", got)
	}
	if err := e.st.PutSecret(p.ID, "T", canary("first"), "chat"); err != nil {
		t.Fatal(err)
	}
	if got := mask(canary("first")); got != "•••" {
		t.Errorf("a new secret: %q", got)
	}
	ev, _ := json.Marshal(map[string]string{"t": canary("first")})
	if s := string(e.mask(p.ID, ev)); s != `{"t":"•••"}` {
		t.Errorf("the project's own mask after a new secret: %s", s)
	}
	srv := &store.McpServer{Name: "m", Slug: "m", URL: "https://m.example.org", Auth: "oauth", Status: "connected", Credential: `{}`}
	if err := e.st.CreateMcpServer(srv); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.UpdateMcpServer(srv.ID, func(x *store.McpServer) error {
		b, _ := json.Marshal(mcpCred{Access: canary("refreshed")})
		x.Credential = string(b)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := mask("tok " + canary("refreshed")); got != "tok •••" {
		t.Errorf("a refreshed token: %q", got)
	}
	conns.mu.Lock()
	conns.tokens["test:1:1"] = cachedToken{canary("installation"), time.Now().Add(time.Hour)}
	conns.mu.Unlock()
	t.Cleanup(func() { conns.mu.Lock(); delete(conns.tokens, "test:1:1"); conns.mu.Unlock() })
	tokensMinted.Add(1)
	if got := mask(canary("installation")); got != "•••" {
		t.Errorf("an installation token: %q", got)
	}
}
