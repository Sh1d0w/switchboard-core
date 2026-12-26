package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// resetPublicTries empties claim and pair's rate limiter: it is the process's, and every
// httptest request comes from one address, so the package's tests together would spend its
// per-IP budget and see 429s that have nothing to do with the test at hand.
func resetPublicTries() {
	publicTries.mu.Lock()
	publicTries.hits = map[string][]time.Time{}
	publicTries.mu.Unlock()
}

func newTestAPI(t *testing.T) http.Handler {
	t.Helper()
	e, h := newTestAPIEngine(t)
	_ = e
	return h
}

// newTestAPIEngine is newTestAPI with the engine, for the tests that need to reach the
// server's own objects (auth, the hub).
func newTestAPIEngine(t *testing.T) (*core.Engine, http.Handler) {
	t.Helper()
	resetPublicTries()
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
	return e, New(e, "https://box.example.ts.net", nil)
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

// The app uploads a new swbctl; it's checked, put in place (the previous one kept as
// swbctl.old) and the server restarts. Other files, the old binaries' names (an app from before
// the single binary) and an upload of another version are refused.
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
	a := &API{e: e, st: st, base: "http://x", up: &updater{dir: filepath.Join(dir, "update"), restart: func() { restarted <- struct{}{} }, exe: filepath.Join(dir, "bin", "swbctl"), running: filepath.Join(dir, "bin", "swbctl")}}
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
	newServer := "#!/bin/sh\necho 0.2.0\n"
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/evil", "", "x"); code == 200 {
		t.Errorf("uploaded another file: %v", r)
	}
	for _, old := range []string{"switchboardd", "sbctl"} {
		code, r := do(t, mux, "PUT", "/api/v1/server/update/"+old, "", newServer)
		if code == 200 || r["error"] != "this app is older than the server: update the app" {
			t.Errorf("an upload named %s: %d %v", old, code, r)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "update", "switchboardd")); !os.IsNotExist(err) {
		t.Errorf("a refused upload was kept: %v", err)
	}
	if code, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.2.0"}`); code == 202 || !strings.Contains(fmt.Sprint(r["error"]), "upload swbctl first") {
		t.Fatalf("updated without an upload: %d %v", code, r)
	}
	// (review S1) a development build takes an unsigned upload only when started with
	// -allow-unsigned-updates
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl", "", newServer); code != 200 {
		t.Fatalf("upload: %d %v", code, r)
	}
	if code, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.2.0"}`); code == 202 || r["code"] != release.CodeUnsigned {
		t.Fatalf("a development server without the opt-in took an unsigned upload: %d %v", code, r)
	}
	if b, _ := os.ReadFile(a.up.exe); string(b) != "old" {
		t.Fatalf("swbctl is %q", b)
	}
	a.up.allowUnsigned = true
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl", "", newServer); code != 200 {
		t.Fatalf("upload: %d %v", code, r)
	}
	if code, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.1.9"}`); code == 202 || !strings.Contains(fmt.Sprint(r["error"]), "is 0.2.0, not 0.1.9") {
		t.Fatalf("installed the wrong version: %d %v", code, r)
	}
	// a failed update clears the upload
	if code, _ := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.2.0"}`); code == 202 {
		t.Fatal("updated without an upload")
	}
	if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl", "", newServer); code != 200 {
		t.Fatalf("upload: %d %v", code, r)
	}
	if code, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"0.2.0"}`); code != 202 {
		t.Fatalf("update: %d %v", code, r)
	}
	if b, _ := os.ReadFile(a.up.exe); string(b) != newServer {
		t.Errorf("swbctl is %q", b)
	}
	// the previous build is kept as .prev until the new one answers its /health, then as .old
	if b, _ := os.ReadFile(a.up.exe + ".prev"); string(b) != "old" {
		t.Errorf("the previous swbctl wasn't kept: %q", b)
	}
	if passed, err := release.PassTrial(a.up.exe, "0.2.0"); !passed || err != nil {
		t.Errorf("no trial of 0.2.0: %v %v", passed, err)
	}
	if b, _ := os.ReadFile(a.up.exe + ".old"); string(b) != "old" {
		t.Errorf("the previous swbctl isn't .old once the new one passed: %q", b)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "update")); len(left) > 0 {
		t.Errorf("the upload is still there: %v", left)
	}
	select {
	case <-restarted:
	case <-time.After(3 * time.Second):
		t.Error("it didn't restart")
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
	// (listed by name, the project's own before the built-in it overrides)
	l := list()
	i := slices.IndexFunc(l, func(s map[string]any) bool { return s["name"] == "bootstrap" })
	if len(l) != len(sysSkills)+1 || i < 0 || i+1 >= len(l) || l[i]["source"] != "project" || l[i]["overrides"] != true ||
		l[i+1]["name"] != "bootstrap" || l[i+1]["shadowed"] != true {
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

// GET /usage answers each row's tokens, the cache included.
func TestUsageAnswersTokens(t *testing.T) {
	e, h := newTestAPIEngine(t)
	if err := e.Store().AddUsage(store.Usage{ProjectID: "p", ThreadID: "t", ModelID: "sub/claude-opus-5-5", Input: 6, Cached: 58000, CacheWrite: 1800, Output: 720}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v1/usage?days=1", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || rec.Code != 200 || len(rows) != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rows[0]["tokens"] != float64(60526) {
		t.Errorf("tokens = %v, want 60526: %s", rows[0]["tokens"], rec.Body)
	}
}

func TestUsageReportRoute(t *testing.T) {
	e, h := newTestAPIEngine(t)
	for _, m := range []string{"a/x", "b/x", "b/y"} {
		if err := e.Store().AddUsage(store.Usage{ProjectID: "p", ThreadID: "t", ModelID: m, Input: 10}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(query string) (int, core.UsageReport) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/usage/report?"+query, nil))
		var r core.UsageReport
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		return rec.Code, r
	}
	for _, c := range []struct {
		query                string
		code, buckets, count int
	}{
		{"", 200, 30, 3}, {"days=7", 200, 7, 3}, {"days=365", 200, 12, 3}, {"days=7&bucket=month", 200, 1, 3},
		{"days=7&provider=b", 200, 7, 2}, {"days=7&provider=b&model=b/y", 200, 7, 1}, {"days=7&model=a/x&model=b/x", 200, 7, 2},
		{"days=7&bucket=week", 400, 0, 0}, {"days=90&bucket=hour", 400, 0, 0},
	} {
		if code, r := get(c.query); code != c.code || len(r.Buckets) != c.buckets || len(r.Rows) != c.count {
			t.Errorf("%q: %d, %d buckets, %d rows", c.query, code, len(r.Buckets), len(r.Rows))
		}
	}
}

// GET /threads/{id}/usage/summary: a chat's use per model with its agents', equal to the sum of
// each chat's own requests, and its age by the server's clock.
func TestChatUsageSummaryRoute(t *testing.T) {
	e, h := newTestAPIEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.Store().CreateProject(p); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, model := range []string{"a/big", "b/mid", "c/small"} { // a coordinator, its agent, the agent's consult
		th := &store.Thread{ProjectID: p.ID, Kind: "agent"}
		if i > 0 {
			th.ParentID = ids[i-1]
		}
		if err := e.Store().CreateThread(th); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, th.ID)
		for _, m := range []string{model, "a/big"} {
			if err := e.Store().AddUsage(store.Usage{ProjectID: p.ID, ThreadID: th.ID, ModelID: m, Input: int64(10 * (i + 1)), Cached: 100, CacheWrite: 7, Output: 3, Cost: 0.25}); err != nil {
				t.Fatal(err)
			}
		}
	}
	get := func(path string, into any) int {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/"+path, nil))
		if rec.Code == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code
	}
	want, agents := map[string]int64{}, map[string]int64{}
	for i, id := range ids {
		var rows []store.RequestUsage
		if code := get(id+"/usage", &rows); code != 200 || len(rows) != 2 {
			t.Fatalf("%d, %d requests", code, len(rows))
		}
		for _, r := range rows {
			n := r.Input + r.CacheWrite + r.Cached + r.Output
			want[r.ModelID] += n
			if i > 0 {
				agents[r.ModelID] += n
			}
		}
	}
	var sum struct {
		Created, Now int64
		Partial      *bool
		Agents       int
		Models       []store.ModelUsage
	}
	if code := get(ids[0]+"/usage/summary", &sum); code != 200 || sum.Agents != 2 || sum.Partial == nil || *sum.Partial || len(sum.Models) != 3 {
		t.Fatalf("%d %+v", code, sum)
	}
	if th, err := e.Store().Thread(ids[0]); err != nil || sum.Created != th.Created || sum.Now < sum.Created {
		t.Errorf("created %d, now %d (%v)", sum.Created, sum.Now, err)
	}
	for _, m := range sum.Models {
		if m.Tokens != want[m.ModelID] || m.AgentsTokens != agents[m.ModelID] {
			t.Errorf("%+v, want %d tokens, %d by agents", m, want[m.ModelID], agents[m.ModelID])
		}
	}
	if sum.Models[0].ModelID != "a/big" {
		t.Errorf("the most tokens first: %+v", sum.Models)
	}
	if code := get("t_none/usage/summary", nil); code != 404 {
		t.Errorf("no such chat: %d", code)
	}
}
