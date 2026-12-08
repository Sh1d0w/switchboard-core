package api

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The API applies the repository policy with clear errors when a project is saved, shows
// the repositories an existing project has that no longer pass, and edits the two settings.
func TestRepoPolicyAPI(t *testing.T) {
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
	h := New(e, "http://127.0.0.1:7777", nil)
	code, pol := do(t, h, "GET", "/api/v1/settings/repositories", "", "")
	if code != 200 || fmt.Sprint(pol["local_folders"]) != "[]" || fmt.Sprint(pol["private_hosts"]) != "[]" {
		t.Fatalf("a new server's settings: %d %v", code, pol)
	}
	code_ := func(c int, body map[string]any) (int, string) { return c, fmt.Sprint(body["error"]) }
	repos := func(urls ...string) string {
		var rs []map[string]string
		for i, u := range urls {
			rs = append(rs, map[string]string{"name": fmt.Sprintf("r%d", i), "url": u})
		}
		b, _ := json.Marshal(map[string]any{"name": "demo", "repos": rs})
		return string(b)
	}
	code_c := func(body string) (int, string) { return code_(do(t, h, "POST", "/api/v1/projects", "", body)) }

	local := filepath.Join(t.TempDir(), "app")
	_ = os.MkdirAll(filepath.Join(local, ".git"), 0o700)
	for url, want := range map[string]string{
		local:                              "outside the allowed folders / hosts: add it in Settings or change it",
		"file://" + local:                  "none are set",
		"https://10.0.0.5/a.git":           "private",
		"git@[fd00::1]:a.git":              "private",
		"https://git.internal/a.git":       "local network name",
		"https://gitserver/a.git":          "isn't a public host name",
		"http://140.82.121.3/a.git":        "use https://",
		"git://140.82.121.3/a.git":         "isn't allowed",
		"ext::sh -c id":                    "transport::address",
		"../app":                           "relative path",
		"https://me:pw@140.82.121.3/a.git": "remove the credentials",
		"ssh://git@100.100.1.1:2222/a.git": "mesh (CGNAT)",
	} {
		if c, msg := code_c(repos(url)); c != 400 || !strings.Contains(msg, want) {
			t.Errorf("%s: %d %q, want 400 with %q", url, c, msg, want)
		}
	}
	if c, msg := code_c(repos("https://140.82.121.3/a.git", "git@[2606:4700::1111]:a.git")); c != 201 {
		t.Fatalf("public hosts: %d %s", c, msg)
	}

	// the user allows the folder and a private host
	body := fmt.Sprintf(`{"local_folders":[%q],"private_hosts":["git.internal","10.0.0.5"]}`, filepath.Dir(local))
	if c, r := do(t, h, "PUT", "/api/v1/settings/repositories", "", body); c != 200 || fmt.Sprint(r["private_hosts"]) != "[git.internal 10.0.0.5]" {
		t.Fatalf("saving the settings: %d %v", c, r)
	}
	if c, msg := code_(do(t, h, "PUT", "/api/v1/settings/repositories", "", `{"local_folders":["code"]}`)); c != 400 || !strings.Contains(msg, "full path") {
		t.Fatalf("a relative folder: %d %s", c, msg)
	}
	// a list left out stays as it is
	if c, r := do(t, h, "PUT", "/api/v1/settings/repositories", "", `{"private_hosts":["git.internal","10.0.0.5"]}`); c != 200 || fmt.Sprint(r["local_folders"]) != fmt.Sprintf("[%s]", filepath.Dir(local)) {
		t.Fatalf("a PUT of the hosts alone: %d %v", c, r)
	}
	c, created := do(t, h, "POST", "/api/v1/projects", "", repos(local, "https://10.0.0.5/a.git", "https://git.internal/a.git"))
	if c != 201 {
		t.Fatalf("allowed now: %d %v", c, created)
	}
	id := created["id"].(string)
	c, got := do(t, h, "GET", "/api/v1/projects/"+id, "", "")
	if c != 200 || fmt.Sprint(got["repo_problems"]) != "map[]" {
		t.Fatalf("an allowed project: %d %v", c, got["repo_problems"])
	}

	// the folder is taken away again: the project is flagged, not changed
	if c, r := do(t, h, "PUT", "/api/v1/settings/repositories", "", `{"local_folders":[],"private_hosts":["git.internal","10.0.0.5"]}`); c != 200 {
		t.Fatalf("%d %v", c, r)
	}
	_, got = do(t, h, "GET", "/api/v1/projects/"+id, "", "")
	probs, _ := got["repo_problems"].(map[string]any)
	if len(probs) != 1 || !strings.Contains(fmt.Sprint(probs["r0"]), core.RepoOutsideHint) {
		t.Fatalf("flag: %v", got["repo_problems"])
	}
	// other changes still save; a new repository that doesn't pass doesn't
	if c, r := do(t, h, "PATCH", "/api/v1/projects/"+id, "", strings.Replace(repos(local, "https://10.0.0.5/a.git", "https://git.internal/a.git"), `"demo"`, `"renamed"`, 1)); c != 200 {
		t.Fatalf("renaming a flagged project: %d %v", c, r)
	}
	if c, msg := code_(do(t, h, "PATCH", "/api/v1/projects/"+id, "", repos(local, "https://192.168.1.4/b.git"))); c != 400 || !strings.Contains(msg, "repository r1") {
		t.Fatalf("a new private repository: %d %s", c, msg)
	}
	if p, _ := st.Project(id); p.Name != "renamed" || len(p.Repos) != 3 || p.Repos[0].URL != local {
		t.Fatalf("project: %+v", p)
	}
}
