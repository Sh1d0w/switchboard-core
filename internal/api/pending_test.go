package api

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// GET /projects/{id}/pending-spawns lists the project's spawns refused at the agent limit.
func TestPendingSpawnsEndpoint(t *testing.T) {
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
	h := New(e, "https://box.example.ts.net", nil)
	p := &store.Project{Name: "p"}
	_ = st.CreateProject(p)
	if _, err := st.AddPendingSpawn(&store.PendingSpawn{ProjectID: p.ID, ThreadID: "t_lead", Role: "reviewer", Task: "Review it"}, 5); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/"+p.ID+"/pending-spawns", nil))
	var out []store.PendingSpawn
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out) != 1 || out[0].Role != "reviewer" || out[0].ThreadID != "t_lead" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/nope/pending-spawns", nil))
	if rec.Code != 404 {
		t.Errorf("an unknown project: %d", rec.Code)
	}
}

// GET /pending-spawns lists every project's; DELETE /pending-spawns/{id} drops one for the user
// (with an optional reason), emits pending_spawn dropped by the user, and is refused when a web
// page sends it, like every request that changes something.
func TestDropPendingSpawnEndpoint(t *testing.T) {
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
	h := New(e, "https://box.example.ts.net", nil)
	var ids []string
	for _, name := range []string{"a", "b"} {
		p := &store.Project{Name: name}
		_ = st.CreateProject(p)
		lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Title: name}
		if err := st.CreateThread(lead); err != nil {
			t.Fatal(err)
		}
		ps := &store.PendingSpawn{ProjectID: p.ID, ThreadID: lead.ID, Role: "reviewer-" + name, Task: "Review it"}
		if _, err := st.AddPendingSpawn(ps, 5); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ps.ID)
	}
	send := func(method, path string, hdr map[string]string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		h.ServeHTTP(rec, req)
		return rec
	}
	list := func() []store.PendingSpawn {
		rec := send("GET", "/api/v1/pending-spawns", nil)
		var out []store.PendingSpawn
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		return out
	}
	if all := list(); len(all) != 2 || all[0].ID != ids[0] || all[1].ID != ids[1] {
		t.Fatalf("every project's: %+v", all)
	}
	// a web page can't drop one
	if rec := send("DELETE", "/api/v1/pending-spawns/"+ids[0], map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != 403 {
		t.Errorf("a cross-site DELETE: %d", rec.Code)
	}
	if rec := send("DELETE", "/api/v1/pending-spawns/"+ids[0], map[string]string{"Origin": "https://evil.example"}); rec.Code != 403 {
		t.Errorf("a DELETE from another origin: %d", rec.Code)
	}
	if len(list()) != 2 {
		t.Fatal("dropped by a web page")
	}
	if rec := send("DELETE", "/api/v1/pending-spawns/"+ids[0]+"?reason=not+needed", nil); rec.Code != 200 {
		t.Fatalf("drop: %d %s", rec.Code, rec.Body)
	}
	if all := list(); len(all) != 1 || all[0].ID != ids[1] {
		t.Fatalf("after the drop: %+v", all)
	}
	if rec := send("DELETE", "/api/v1/pending-spawns/"+ids[0], nil); rec.Code != 404 {
		t.Errorf("dropped twice: %d", rec.Code)
	}
	evs, err := st.Events("", "", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	for _, ev := range evs {
		if ev.Type == "pending_spawn" {
			_ = json.Unmarshal(ev.Payload, &got)
		}
	}
	if got["action"] != "dropped" || got["by"] != "user" || got["id"] != ids[0] || got["reason"] != "not needed" || got["role"] != "reviewer-a" {
		t.Errorf("the event: %v", got)
	}
	// without a reason
	if rec := send("DELETE", "/api/v1/pending-spawns/"+ids[1], nil); rec.Code != 200 || len(list()) != 0 {
		t.Errorf("drop without a reason: %d %s", rec.Code, rec.Body)
	}
}
