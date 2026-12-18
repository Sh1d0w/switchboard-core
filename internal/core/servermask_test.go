package core

import (
	"encoding/base64"
	"encoding/json"
	"errors"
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

// A failed read of the credentials is never kept as "no secrets": the forms made last go on
// masking, the next call reads again, and with none made yet the caller is told.
func TestMaskCacheNeverKeepsAFailedRead(t *testing.T) {
	e := newTestEngine(t)
	var c maskCache
	k := maskKey{false, "x"}
	fail := func() ([]string, error) { return nil, errors.New("database is locked") }
	forms := func(v string) func() ([]string, error) {
		return func() ([]string, error) { return []string{v}, nil }
	}
	if vals, ok := c.get(e, k, fail); ok || len(vals) != 0 {
		t.Fatalf("a failed first read: %q %v", vals, ok)
	}
	if vals, ok := c.get(e, k, forms("one")); !ok || strings.Join(vals, ",") != "one" {
		t.Fatalf("the read after a failed one: %q %v", vals, ok)
	}
	if vals, ok := c.get(e, k, fail); !ok || strings.Join(vals, ",") != "one" {
		t.Errorf("cached forms were made again: %q %v", vals, ok)
	}
	if err := e.st.SetSealedSetting("mask_test", "changed"); err != nil { // (a credential changes)
		t.Fatal(err)
	}
	if vals, ok := c.get(e, k, fail); !ok || strings.Join(vals, ",") != "one" {
		t.Errorf("a failed read after a change: %q %v, want the forms made last", vals, ok)
	}
	if vals, ok := c.get(e, k, forms("two")); !ok || strings.Join(vals, ",") != "two" {
		t.Errorf("the failed read was kept: %q %v", vals, ok)
	}
	c.forget("x")
	if vals, ok := c.get(e, k, fail); ok || len(vals) != 0 {
		t.Errorf("a forgotten project's forms: %q %v", vals, ok)
	}
}

// While the credentials can't be read, ServerMask masks with what it read last, and withholds
// text for a scope it never read: nothing goes out unmasked, in text or JSON.
func TestServerMaskWithholdsWhenCredentialsCantBeRead(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(p.ID, "T", canary("known"), "chat"); err != nil {
		t.Fatal(err)
	}
	if got := e.ServerMask(AllProjects)("x " + canary("known")); got != "x •••" {
		t.Fatalf("masked %q", got)
	}
	// a provider whose key can't be opened (sealed, and this store has no vault key): every
	// read of the providers fails from here on
	bad, err := e.st.CreateProvider("broken", "openai-compatible", "http://127.0.0.1:1/v1", "enc1:AAAA")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Providers(); err == nil {
		t.Fatal("the providers still read: this test needs them to fail")
	}
	if got := e.ServerMask(AllProjects)("x " + canary("known")); got != "x •••" {
		t.Errorf("with the forms made last: %q", got)
	}
	if got := e.cleanLog("container said " + canary("known") + "\n"); strings.Contains(got, canary("known")) {
		t.Errorf("the log's cleaner: %q", got)
	}
	if got := e.ServerMask(p.ID)("x " + canary("known")); got != maskWithheld {
		t.Errorf("a scope never read: %q", got)
	}
	if got := e.ServerMask(p.ID)(""); got != "" {
		t.Errorf("empty text: %q", got)
	}
	raw, _ := json.Marshal(map[string]any{"text": canary("known"), "n": 1})
	if got := string(e.ServerMaskJSON(p.ID)(raw)); strings.Contains(got, canary("known")) || !strings.Contains(got, `"n":1`) || !strings.Contains(got, "withheld") {
		t.Errorf("JSON for a scope never read: %s", got)
	}
	ev, _ := json.Marshal(map[string]string{"t": canary("known")})
	if got := string(e.mask(p.ID, ev)); got != `{"t":"•••"}` { // (the project's own mask reads only its secrets)
		t.Errorf("the project's own mask: %s", got)
	}
	if err := e.st.DeleteProvider(bad.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.ServerMask(p.ID)("x " + canary("known")); got != "x •••" {
		t.Errorf("once they read again: %q", got)
	}
}

// A payload that isn't JSON is masked as text, not passed through.
func TestServerMaskJSONOfWhatIsntJSON(t *testing.T) {
	e := newTestEngine(t)
	if _, err := e.st.CreateProvider("pv", "openai-compatible", "http://127.0.0.1:1/v1", canary("provider")); err != nil {
		t.Fatal(err)
	}
	got := e.ServerMaskJSON("")(json.RawMessage("not json: " + canary("provider")))
	var text string
	if err := json.Unmarshal(got, &text); err != nil || text != "not json: •••" {
		t.Errorf("got %s (%v)", got, err)
	}
}

// Every installation token made is masked until it expires, cached or not (one made while its
// connection was being forgotten isn't cached, and is still good at GitHub).
func TestServerMaskCoversMintedTokens(t *testing.T) {
	e := newTestEngine(t)
	live, gone := canary("minted-live"), canary("minted-gone")
	t.Cleanup(func() { minted.Lock(); delete(minted.m, live); delete(minted.m, gone); minted.Unlock() })
	tokenMinted(live, time.Now().Add(time.Hour))
	tokenMinted(gone, time.Now().Add(-time.Hour))
	if got := e.ServerMask("")(live + " " + gone); got != "••• "+gone {
		t.Errorf("masked %q", got)
	}
}

// A secret that is removed stays masked on the server's side for a while: the log is cleaned a
// moment after it's written, and a line from just before the removal must not be kept with it.
// The project's own events stop masking it at once.
func TestServerMaskKeepsARemovedSecretForAWhile(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(p.ID, "T", canary("removed"), "chat"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSecret(p.ID, "KEPT", canary("kept"), "chat"); err != nil {
		t.Fatal(err)
	}
	text := "x " + canary("removed") + " " + canary("kept")
	if got := e.ServerMask(AllProjects)(text); got != "x ••• •••" {
		t.Fatalf("masked %q", got)
	}
	if err := e.st.DeleteSecret(p.ID, "T"); err != nil {
		t.Fatal(err)
	}
	if got := e.ServerMask(AllProjects)(text); got != "x ••• •••" {
		t.Errorf("right after it was removed: %q", got)
	}
	if got := e.cleanLog(text); got != "x ••• •••" {
		t.Errorf("the log's cleaner right after: %q", got)
	}
	ev, _ := json.Marshal(map[string]string{"t": canary("removed")})
	if got := string(e.mask(p.ID, ev)); strings.Contains(got, "•••") {
		t.Errorf("the project's own mask still masks it: %s", got)
	}
	// once maskRetire has passed
	k := maskKey{true, AllProjects}
	past := time.Now().Add(-time.Second)
	e.masks.mu.Lock()
	if len(e.masks.retired[k]) == 0 {
		t.Error("nothing is held as retired")
	}
	for v := range e.masks.retired[k] {
		e.masks.retired[k][v] = past
	}
	for _, m := range []map[maskKey]maskEntry{e.masks.forms, e.masks.stale} {
		if ent, ok := m[k]; ok {
			ent.expires = past
			m[k] = ent
		}
	}
	e.masks.mu.Unlock()
	if got := e.ServerMask(AllProjects)(text); got != "x "+canary("removed")+" •••" {
		t.Errorf("after the while: %q", got)
	}
}
