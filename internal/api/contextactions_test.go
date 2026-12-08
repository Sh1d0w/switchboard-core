package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// POST /threads/{id}/compact and /clear: 202 with after_turn, 409 when there's nothing to
// compact, 404 for an unknown chat.
func TestContextActionRoutes(t *testing.T) {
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
	_ = st.SyncModels(pv.ID, []string{"opus"}, nil)
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/opus"}
	_ = st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: pv.ID + "/opus"}
	_ = st.CreateThread(th)
	path := "/api/v1/threads/" + th.ID

	if code, out := do(t, h, "POST", path+"/compact", "", ""); code != 409 || out["error"] == nil {
		t.Errorf("compact a chat with no conversation: %d %v", code, out)
	}
	_ = st.SetThreadField(th.ID, "session_id", "ses_1")
	if code, out := do(t, h, "POST", path+"/clear", "", ""); code != 202 || out["after_turn"] != false {
		t.Errorf("clear: %d %v", code, out)
	}
	if cur, _ := st.Thread(th.ID); cur.SessionID != "" {
		t.Errorf("session after clear %q", cur.SessionID)
	}
	if code, _ := do(t, h, "POST", path+"/compact", "", ""); code != 409 {
		t.Errorf("compact right after a clear: %d", code)
	}
	if code, _ := do(t, h, "POST", "/api/v1/threads/nope/clear", "", ""); code != 404 {
		t.Errorf("unknown chat: %d", code)
	}
}
