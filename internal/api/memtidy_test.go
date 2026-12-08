package api

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestMemoryTidyAndRevertAPI(t *testing.T) {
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
	h := New(e, "https://box.example.ts.net", nil)
	p := &store.Project{Name: "m"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/projects/" + p.ID

	// settings: weekly by default, then monthly on the project's model
	if code, out := do(t, h, "GET", base+"/memory-tidy", "", ""); code != 200 || out["schedule"] != "weekly" || out["model"] != "" {
		t.Fatalf("defaults: %d %v", code, out)
	}
	if code, _ := do(t, h, "PUT", base+"/memory-tidy", "", `{"schedule":"monthly","model":""}`); code != 200 {
		t.Fatalf("set: %d", code)
	}
	if _, out := do(t, h, "GET", base+"/memory-tidy", "", ""); out["schedule"] != "monthly" || out["next_run"] == nil {
		t.Errorf("after set: %v", out)
	}
	// one field alone leaves the other as it is
	pv, _ := st.CreateProvider("p", core.KindCompatible, "http://127.0.0.1:9/v1", "")
	_ = st.SyncModels(pv.ID, []string{"cheap"}, nil)
	if code, _ := do(t, h, "PUT", base+"/memory-tidy", "", `{"model":"`+pv.ID+`/cheap"}`); code != 200 {
		t.Fatalf("set model: %d", code)
	}
	if code, _ := do(t, h, "PUT", base+"/memory-tidy", "", `{"schedule":"off"}`); code != 200 {
		t.Fatalf("set schedule: %d", code)
	}
	if _, out := do(t, h, "GET", base+"/memory-tidy", "", ""); out["schedule"] != "off" || out["model"] != pv.ID+"/cheap" || out["next_run"] != nil {
		t.Errorf("partial updates: %v", out)
	}
	_, _ = do(t, h, "PUT", base+"/memory-tidy", "", `{"model":""}`)
	for _, bad := range []string{`{"schedule":"hourly"}`, `{"schedule":"weekly","model":"nope/x"}`} {
		if code, _ := do(t, h, "PUT", base+"/memory-tidy", "", bad); code != 400 {
			t.Errorf("%s: %d", bad, code)
		}
	}
	if code, _ := do(t, h, "GET", "/api/v1/projects/pj_none/memory-tidy", "", ""); code != 404 {
		t.Errorf("unknown project: %d", code)
	}
	// tidy now: there's no model to run it on
	if code, out := do(t, h, "POST", base+"/memory-tidy", "", ""); code != 400 || !strings.Contains(out["error"].(string), "no model") {
		t.Errorf("tidy without a model: %d %v", code, out)
	}

	// revert: two edits, undo the first only
	if code, _ := do(t, h, "PUT", base+"/memory/MEMORY.md", "", `{"content":"# Project memory\n\n## Facts\n\n- Build with make\n"}`); code != 200 {
		t.Fatal(code)
	}
	if code, _ := do(t, h, "PUT", base+"/memory/notes/a.md", "", `{"content":"# A\n"}`); code != 200 {
		t.Fatal(code)
	}
	log, err := exec.Command("git", "-C", filepath.Join(dir, "projects", p.ID, "memory"), "log", "--format=%H").Output()
	if err != nil {
		t.Fatal(err)
	}
	commits := strings.Fields(string(log)) // newest first: notes/a.md, MEMORY.md, the start
	if code, out := do(t, h, "POST", base+"/memory/revert", "", `{"commit":"`+commits[1]+`"}`); code != 200 || out["commit"] == "" {
		t.Fatalf("revert: %d %v", code, out)
	}
	if code, out := do(t, h, "GET", base+"/memory/MEMORY.md", "", ""); code != 200 || strings.Contains(out["content"].(string), "Build with make") {
		t.Errorf("not reverted: %v", out)
	}
	if code, _ := do(t, h, "GET", base+"/memory/notes/a.md", "", ""); code != 200 {
		t.Error("the later note went too")
	}
	for _, bad := range []string{`{"commit":"HEAD~1"}`, `{"commits":[]}`, `{"commit":"` + commits[2] + `"}`, `{"commit":"` + strings.Repeat("b", 40) + `"}`} {
		if code, _ := do(t, h, "POST", base+"/memory/revert", "", bad); code != 400 {
			t.Errorf("%s: %d", bad, code)
		}
	}
}
