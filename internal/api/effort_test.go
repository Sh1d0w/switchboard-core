package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// PATCH /threads/{id} effort: checked against the model the chat will have (model_id first
// when both come), nothing applied when it fails; PATCH /projects/{id} default_effort: any
// known level.
func TestPatchEffort(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // (no Docker to reach)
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
	t.Cleanup(e.Close)
	h := New(e, "http://127.0.0.1:7777", nil)
	pv, _ := st.CreateProvider("Work", core.KindAnthropic, "http://127.0.0.1:1/v1", "k")
	_ = st.SyncModels(pv.ID, []string{"opus", "haiku"}, map[string]store.Caps{
		"opus": {Efforts: []string{"low", "medium", "high", "xhigh", "max"}}, "haiku": {Efforts: []string{"low", "high"}}})
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/opus"}
	_ = st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: pv.ID + "/opus"}
	_ = st.CreateThread(th)
	path := "/api/v1/threads/" + th.ID

	if code, out := do(t, h, "PATCH", path, "", `{"effort":"max"}`); code != 200 || out["effort"] != "max" {
		t.Errorf("set: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", path, "", `{"model_id":"`+pv.ID+`/haiku","effort":"xhigh"}`); code != 400 {
		t.Errorf("a level the new model lacks: %d %v", code, out)
	}
	if cur, _ := st.Thread(th.ID); cur.ModelID != pv.ID+"/opus" || cur.Effort != "max" {
		t.Errorf("changed anyway: %s %s", cur.ModelID, cur.Effort)
	}
	if code, out := do(t, h, "PATCH", path, "", `{"model_id":"`+pv.ID+`/haiku","effort":"low"}`); code != 200 || out["model_id"] != pv.ID+"/haiku" || out["effort"] != "low" {
		t.Errorf("both: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", path, "", `{"effort":""}`); code != 200 || out["effort"] != "" {
		t.Errorf("clear: %d %v", code, out)
	}
	pp := "/api/v1/projects/" + p.ID
	if code, out := do(t, h, "PATCH", pp, "", `{"default_effort":"turbo"}`); code != 400 {
		t.Errorf("unknown level: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", pp, "", `{"default_effort":"minimal"}`); code != 200 || out["default_effort"] != "minimal" {
		t.Errorf("project default: %d %v", code, out)
	}
}
