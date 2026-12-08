package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/core"
	"switchboard/internal/store"
)

func newTestAPI(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close) // (before the store closes and the directory goes)
	return New(e, "https://box.example.ts.net", nil)
}

func do(t *testing.T, h http.Handler, method, path, token, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestHostGuard(t *testing.T) {
	h := HostGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), "https://box.example.org")
	for host, want := range map[string]int{"127.0.0.1:7777": 200, "localhost:7777": 200, "[::1]:7777": 200,
		"box.example.org": 200, "box.tail1234.ts.net": 200, "100.101.102.103:7777": 200, "evil.example.com:7777": 421, "attacker.test": 421} {
		req := httptest.NewRequest("GET", "/api/v1/health", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Host %s: %d, want %d", host, rec.Code, want)
		}
	}
}

// /health and /whoami carry the build and the client API level (apps of another repository,
// Android, compare the level: the build's commit count is this repository's alone).
func TestVersionsInHealthAndWhoami(t *testing.T) {
	h := newTestAPI(t)
	for _, p := range []string{"/api/v1/health", "/api/v1/whoami"} {
		code, r := do(t, h, "GET", p, "", "")
		if code != 200 || r["version"] != core.Build || r["api"] != float64(core.APIVersion) {
			t.Errorf("%s: %d %v, want version %q and api %d", p, code, r, core.Build, core.APIVersion)
		}
	}
}

// The GitHub App manifest names only pages this server serves, and switches webhooks off.
func TestGitHubManifestRoutes(t *testing.T) {
	const base = "https://box.example.ts.net"
	h := newTestAPI(t)
	m := core.GitHubManifest(base)
	for _, k := range []string{"redirect_url", "setup_url"} {
		path := strings.TrimPrefix(m[k].(string), base)
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d, no route serves it", k, path, rec.Code)
		}
	}
	if hook, _ := m["hook_attributes"].(map[string]any); hook["active"] != false || hook["url"] != base {
		t.Errorf("webhook: %v", hook)
	}
}

// The app uploads a new server; it's checked, put in place and the server restarts. Other
// files, and an upload of another version, are refused.
func TestServerUpdate(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close) // (before the store closes and the directory goes)
	restarted := make(chan struct{}, 1)
	a := &API{e: e, st: st, base: "http://x", up: &updater{dir: filepath.Join(dir, "update"), restart: func() { restarted <- struct{}{} }, exe: filepath.Join(dir, "bin", "switchboardd")}}
	_ = os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	_ = os.WriteFile(a.up.exe, []byte("old"), 0o755)
	mux := http.NewServeMux()
	a.updateRoutes(func(p string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			}
		})
	})
	newServer := "#!/bin/sh\necho 0.1.0.r99.gabcdef0\n"
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/evil", "", "x"); code == 200 {
		t.Errorf("uploaded another file: %v", r)
	}
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/switchboardd", "", newServer); code != 200 {
		t.Fatalf("upload: %d %v", code, r)
	}
	if code, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.1.0.r98.g0000000"}`); code == 202 || !strings.Contains(fmt.Sprint(r["error"]), "not 0.1.0.r98") {
		t.Fatalf("installed the wrong version: %d %v", code, r)
	}
	// a failed update clears the upload
	if code, _ := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.1.0.r99.gabcdef0"}`); code == 202 {
		t.Fatal("updated without an upload")
	}
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/switchboardd", "", newServer); code != 200 {
		t.Fatalf("upload: %d %v", code, r)
	}
	// the app sends the CLI under its old name (servers from before the rename take only
	// that one); it's installed as swbctl, and the old sbctl beside the server goes
	orig := ourCLI
	ourCLI = func(path string) bool { b, _ := os.ReadFile(path); return strings.HasPrefix(string(b), "our cli") }
	t.Cleanup(func() { ourCLI = orig })
	bin := filepath.Dir(a.up.exe)
	_ = os.WriteFile(filepath.Join(bin, "sbctl"), []byte("our cli, old"), 0o755)
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/sbctl", "", "our cli, new"); code != 200 {
		t.Fatalf("upload the CLI under its old name: %d %v", code, r)
	}
	if code, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.1.0.r99.gabcdef0"}`); code != 202 {
		t.Fatalf("update: %d %v", code, r)
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "swbctl")); string(b) != "our cli, new" {
		t.Errorf("the CLI is %q", b)
	}
	if _, err := os.Stat(filepath.Join(bin, "sbctl")); !os.IsNotExist(err) {
		t.Errorf("the old sbctl is still there: %v", err)
	}
	if b, _ := os.ReadFile(a.up.exe); string(b) != newServer {
		t.Errorf("the server binary is %q", b)
	}
	if b, _ := os.ReadFile(a.up.exe + ".old"); string(b) != "old" {
		t.Errorf("the previous server wasn't kept: %q", b)
	}
	select {
	case <-restarted:
	case <-time.After(3 * time.Second):
		t.Error("it didn't restart")
	}
}

// A server updated from before the CLI's rename has the new CLI as sbctl: at startup it
// becomes swbctl. Another program called sbctl is left alone, and a package's server
// (where it can't write) touches nothing.
func TestRetireLegacyCLI(t *testing.T) {
	orig := ourCLI
	ourCLI = func(path string) bool { b, _ := os.ReadFile(path); return string(b) == "our cli" }
	t.Cleanup(func() { ourCLI = orig })
	setup := func(sbctl string) (*updater, string) {
		dir := t.TempDir()
		u := &updater{dir: filepath.Join(dir, "update"), restart: func() {}, exe: filepath.Join(dir, "switchboardd")}
		_ = os.WriteFile(u.exe, []byte("server"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "sbctl"), []byte(sbctl), 0o755)
		return u, dir
	}
	u, dir := setup("our cli")
	u.retireLegacyCLI()
	if b, _ := os.ReadFile(filepath.Join(dir, "swbctl")); string(b) != "our cli" {
		t.Errorf("not renamed: swbctl is %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "sbctl")); !os.IsNotExist(err) {
		t.Errorf("sbctl is still there: %v", err)
	}
	// both there: the newer one stays as swbctl (after a rollback and another update,
	// that's sbctl; after this server's own update, swbctl)
	for _, sbctlNewer := range []bool{true, false} {
		u, dir = setup("our cli")
		_ = os.WriteFile(filepath.Join(dir, "swbctl"), []byte("our cli, swbctl"), 0o755)
		older, newer := filepath.Join(dir, "sbctl"), filepath.Join(dir, "swbctl")
		if !sbctlNewer {
			older, newer = newer, older
		}
		_ = os.Chtimes(older, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
		want, _ := os.ReadFile(newer)
		u.retireLegacyCLI()
		if b, _ := os.ReadFile(filepath.Join(dir, "swbctl")); string(b) != string(want) {
			t.Errorf("sbctl newer %v: swbctl is %q, want %q", sbctlNewer, b, want)
		}
		if _, err := os.Stat(filepath.Join(dir, "sbctl")); !os.IsNotExist(err) {
			t.Errorf("sbctl newer %v: sbctl is still there: %v", sbctlNewer, err)
		}
	}
	u, dir = setup("secure boot")
	u.retireLegacyCLI()
	if b, _ := os.ReadFile(filepath.Join(dir, "sbctl")); string(b) != "secure boot" {
		t.Errorf("another program's sbctl was touched: %q", b)
	}
	u, dir = setup("our cli")
	u.restart = nil // can't replace itself
	u.retireLegacyCLI()
	if _, err := os.Stat(filepath.Join(dir, "sbctl")); err != nil {
		t.Errorf("a server that can't update itself changed its directory: %v", err)
	}
}

// Requests that change something are refused when a web page sent them; the app's (no
// Origin) and reads are not.
func TestGuardRefusesWebPages(t *testing.T) {
	h := newTestAPI(t)
	send := func(method, origin, site string) int {
		req := httptest.NewRequest(method, "/api/v1/projects", strings.NewReader(`{"name":"x"}`))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := send("POST", "https://evil.example", ""); code != 403 {
		t.Errorf("a web page's POST: %d", code)
	}
	if code := send("POST", "", "cross-site"); code != 403 {
		t.Errorf("a cross-site POST without Origin: %d", code)
	}
	if code := send("GET", "", "cross-site"); code == 403 {
		t.Error("a navigation was refused")
	}
	if code := send("POST", "https://box.example.ts.net", "same-origin"); code == 403 {
		t.Error("the server's own page was refused")
	}
	if code := send("POST", "", ""); code == 403 {
		t.Error("the app was refused")
	}
}

// Skills over the API: the system ones listed and marked, the project's saved, validated,
// replaced and deleted.
func TestSkillsAPI(t *testing.T) {
	h := newTestAPI(t)
	code, p := do(t, h, "POST", "/api/v1/projects", "", `{"name":"sk"}`)
	if code != 201 {
		t.Fatalf("create project: %d %v", code, p)
	}
	base := "/api/v1/projects/" + p["id"].(string) + "/skills"
	list := func() []map[string]any {
		req := httptest.NewRequest("GET", base, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out []map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	sysSkills := list()
	if !hasSkill(sysSkills, "bootstrap", "system") || !hasSkill(sysSkills, "code-review", "system") {
		t.Fatalf("built-in skills missing: %v", sysSkills)
	}
	if code, _ := do(t, h, "PUT", base+"/bootstrap", "", `{"description":"Ours","body":"Our way."}`); code != 200 {
		t.Fatalf("save: %d", code)
	}
	if l := list(); len(l) != len(sysSkills)+1 || l[0]["source"] != "project" || l[0]["overrides"] != true || l[1]["shadowed"] != true {
		t.Errorf("override: %v", l)
	}
	if code, s := do(t, h, "GET", base+"/bootstrap", "", ""); code != 200 || s["body"] != "Our way.\n" || s["updated_by"] != "user" {
		t.Errorf("get: %d %v", code, s)
	}
	if code, s := do(t, h, "GET", base+"/bootstrap?source=system", "", ""); code != 200 || !strings.Contains(s["body"].(string), "trixie") {
		t.Errorf("get system: %d", code)
	}
	for path, body := range map[string]string{
		base + "/Bad": `{"description":"d","body":"b"}`, base + "/x": `{"description":"a\nb","body":"b"}`,
		base + "/y": `{"description":"d","body":""}`, base + "/..%2f..%2fx": `{"description":"d","body":"b"}`,
	} {
		if code, _ := do(t, h, "PUT", path, "", body); code == 200 {
			t.Errorf("PUT %s accepted", path)
		}
	}
	if code, _ := do(t, h, "DELETE", base+"/bootstrap", "", ""); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if code, _ := do(t, h, "DELETE", base+"/bootstrap", "", ""); code != 400 {
		t.Errorf("deleting a system skill: %d", code)
	}
	// an editor's save over a change made meanwhile: 409
	if code, _ := do(t, h, "PUT", base+"/ed", "", `{"description":"d","body":"one","base_version":""}`); code != 200 {
		t.Fatalf("new with base: %d", code)
	}
	_, s := do(t, h, "GET", base+"/ed", "", "")
	if code, _ := do(t, h, "PUT", base+"/ed", "", `{"description":"d","body":"two","base_version":""}`); code != 409 {
		t.Errorf("second new: %d", code)
	}
	if code, _ := do(t, h, "PUT", base+"/ed", "", `{"description":"d","body":"two","base_version":"`+s["version"].(string)+`"}`); code != 200 {
		t.Errorf("fresh base: %d", code)
	}
	if code, _ := do(t, h, "PUT", base+"/ed", "", `{"description":"d","body":"three","base_version":"`+s["version"].(string)+`"}`); code != 409 {
		t.Errorf("stale base: %d", code)
	}
	if code, _ := do(t, h, "GET", base+"/nope", "", ""); code != 404 {
		t.Errorf("missing skill: %d", code)
	}
}

func hasSkill(l []map[string]any, name, source string) bool {
	for _, s := range l {
		if s["name"] == name && s["source"] == source {
			return true
		}
	}
	return false
}
