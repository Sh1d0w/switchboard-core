package api

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestDoneRoute(t *testing.T) {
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
	p := &store.Project{Name: "demo"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	main := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = st.CreateThread(main)
	helper := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub"} // never started: nothing on disk
	_ = st.CreateThread(helper)
	busy := &store.Thread{ProjectID: p.ID, ParentID: helper.ID, Kind: "sub", Status: "running"}
	_ = st.CreateThread(busy)

	if code, out := do(t, h, "POST", "/api/v1/threads/"+main.ID+"/done", "", ""); code != 400 || out["error"] == nil {
		t.Errorf("main chat: %d %v", code, out)
	}
	if code, _ := do(t, h, "POST", "/api/v1/threads/nope/done", "", ""); code != 404 {
		t.Errorf("unknown chat: %d", code)
	}
	if code, out := do(t, h, "POST", "/api/v1/threads/"+helper.ID+"/done", "", ""); code != 409 || out["error"] == nil {
		t.Errorf("a helper still working: %d %v", code, out)
	}
	_ = st.SetThreadStatus(busy.ID, "idle")
	code, out := do(t, h, "POST", "/api/v1/threads/"+helper.ID+"/done", "", "")
	if code != 200 || len(out["done"].([]any)) != 2 {
		t.Fatalf("done: %d %v", code, out)
	}
	if th, _ := st.Thread(helper.ID); !th.Archived || th.DoneBy != "user" {
		t.Errorf("archived=%v done_by=%q", th.Archived, th.DoneBy)
	}
}

func TestArchiveDeleteAndRetentionRoutes(t *testing.T) {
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
	p := &store.Project{Name: "demo"}
	_ = st.CreateProject(p)
	main := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = st.CreateThread(main)
	old := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub", Archived: true}
	_ = st.CreateThread(old)
	unsaved := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub", Archived: true}
	_ = st.CreateThread(unsaved)
	_, _ = st.SetThreadDisk(old.ID, "freed")
	_, _ = st.SetThreadDisk(unsaved.ID, "kept")

	if code, _ := do(t, h, "POST", "/api/v1/projects/"+p.ID+"/archive/delete", "", `{}`); code != 400 {
		t.Errorf("no ids nor age: %d", code)
	}
	if code, _ := do(t, h, "POST", "/api/v1/projects/"+p.ID+"/archive/delete", "", `{"older_than_days":40000}`); code != 400 {
		t.Errorf("an age past the cap: %d", code)
	}
	if code, out := do(t, h, "DELETE", "/api/v1/threads/"+main.ID, "", ""); code != 400 || out["error"] == nil {
		t.Errorf("deleting the main chat on its own: %d %v", code, out)
	}
	code, out := do(t, h, "POST", "/api/v1/projects/"+p.ID+"/archive/delete", "", `{"ids":["`+old.ID+`","`+main.ID+`"]}`)
	if code != 200 || len(out["deleted"].([]any)) != 1 || len(out["skipped"].([]any)) != 1 {
		t.Fatalf("delete: %d %v", code, out)
	}
	code, out = do(t, h, "POST", "/api/v1/projects/"+p.ID+"/archive/delete", "", `{"ids":["`+unsaved.ID+`"]}`)
	if skipped := out["skipped"].([]any); code != 200 || len(skipped) != 1 || skipped[0].(map[string]any)["code"] != "unsaved" {
		t.Errorf("unsaved work: %d %v", code, out)
	}
	code, out = do(t, h, "POST", "/api/v1/projects/"+p.ID+"/archive/delete", "", `{"ids":["`+unsaved.ID+`"],"discard_work":true}`)
	if code != 200 || len(out["deleted"].([]any)) != 1 {
		t.Errorf("unsaved work, discarded: %d %v", code, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, err := st.Thread(old.ID); err == nil && time.Now().Before(deadline); _, err = st.Thread(old.ID) {
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := st.Thread(old.ID); err == nil {
		t.Error("not deleted")
	}

	if code, out := do(t, h, "GET", "/api/v1/settings/retention", "", ""); code != 200 || out["days"] != float64(0) {
		t.Errorf("default: %d %v", code, out)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/settings/retention", "", `{"days":30}`); code != 200 {
		t.Errorf("set: %d", code)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/settings/retention", "", `{"days":366}`); code != 400 {
		t.Errorf("out of range: %d", code)
	}
	if _, out := do(t, h, "GET", "/api/v1/settings/retention", "", ""); out["days"] != float64(30) {
		t.Errorf("after set: %v", out)
	}
}
