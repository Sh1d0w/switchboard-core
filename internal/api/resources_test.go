package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func doList(t *testing.T, h interface {
	ServeHTTP(w http.ResponseWriter, r *http.Request)
}, path string) (int, []map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	var out []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// The chat resources' routes on a server with none running: empty lists with the machines'
// readiness, 404 for a resource a chat doesn't have, the project's switch, the settings.
func TestResourceRoutes(t *testing.T) {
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
	pr := &store.Project{Name: "res"}
	if st.CreateProject(pr) != nil || st.CreateThread(&store.Thread{ProjectID: pr.ID, Kind: "chat"}) != nil {
		t.Fatal("setup")
	}
	pid := pr.ID
	code, ths := doList(t, h, "/api/v1/projects/"+pid+"/threads")
	if code != 200 || len(ths) == 0 {
		t.Fatalf("threads: %d %v", code, ths)
	}
	tid := ths[0]["id"].(string)
	if _, has := ths[0]["resources"]; has { // (absent while none runs)
		t.Fatalf("summary: %v", ths[0]["resources"])
	}

	if code, out := do(t, h, "GET", "/api/v1/threads/"+tid+"/resources", "", ""); code != 200 || len(out["resources"].([]any)) != 0 {
		t.Fatalf("thread resources: %d %v", code, out)
	}
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/v1/threads/" + tid + "/resources/docker/stop"},
		{"DELETE", "/api/v1/threads/" + tid + "/resources/docker/disk"},
		{"GET", "/api/v1/threads/tnosuchchat/resources"},
		{"GET", "/api/v1/projects/pj_nosuch/resources"},
		{"GET", "/api/v1/machines/mc_nosuch/resources"},
	} {
		if code, out := do(t, h, c.method, c.path, "", ""); code != 404 {
			t.Errorf("%s %s: %d %v, want 404", c.method, c.path, code, out)
		}
	}
	if code, _ := do(t, h, "POST", "/api/v1/threads/"+tid+"/resources/printer/stop", "", ""); code != 400 {
		t.Errorf("unknown kind: %d, want 400", code)
	}
	code, out := do(t, h, "GET", "/api/v1/projects/"+pid+"/resources", "", "")
	if code != 200 || out["totals"] == nil || len(out["machines"].([]any)) != 1 {
		t.Fatalf("project resources: %d %v", code, out)
	}
	m := out["machines"].([]any)[0].(map[string]any)
	if m["machine_id"] != "local" || m["capability"].(map[string]any)["docker"] == nil {
		t.Fatalf("readiness: %v", m)
	}
	if code, out := do(t, h, "GET", "/api/v1/machines/local/resources", "", ""); code != 200 || out["capability"] == nil {
		t.Fatalf("machine resources: %d %v", code, out)
	}
	if code, out := do(t, h, "GET", "/api/v1/resources", "", ""); code != 200 || out["totals"] == nil {
		t.Fatalf("all: %d %v", code, out)
	}
	if code, out := do(t, h, "GET", "/api/v1/machines", "", ""); code != 200 {
		t.Fatalf("machines: %d %v", code, out)
	}
	// Docker without a VM: off by default, set and read back, kept
	if code, ms := doList(t, h, "/api/v1/machines"); code != 200 || ms[0]["docker_no_vm"] != false {
		t.Fatalf("docker_no_vm default: %d %v", code, ms)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/machines/local", "", `{"docker_no_vm":true}`); code != 200 || out["docker_no_vm"] != true {
		t.Fatalf("docker_no_vm on: %d %v", code, out)
	}
	if m, err := st.Machine(store.LocalMachine); err != nil || !m.DockerNoVM {
		t.Fatalf("not kept: %+v %v", m, err)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/machines/local", "", `{"name":"box"}`); code != 200 || out["docker_no_vm"] != true {
		t.Fatalf("another field changed it: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/machines/local", "", `{"docker_no_vm":false}`); code != 200 || out["docker_no_vm"] != false {
		t.Fatalf("docker_no_vm off: %d %v", code, out)
	}

	if code, out := do(t, h, "PATCH", "/api/v1/projects/"+pid, "", `{"docker":"off"}`); code != 200 || out["docker"] != "off" {
		t.Fatalf("switch off: %d %v", code, out)
	}
	// set on reads as set (docker_default false); "" goes back to the default
	if code, out := do(t, h, "PATCH", "/api/v1/projects/"+pid, "", `{"docker":"on"}`); code != 200 || out["docker"] != "on" || out["docker_default"] != false {
		t.Fatalf("on: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/projects/"+pid, "", `{"docker":""}`); code != 200 || out["docker"] != "on" || out["docker_default"] != true {
		t.Fatalf("default: %d %v", code, out)
	}
	if code, _ := do(t, h, "PATCH", "/api/v1/projects/"+pid, "", `{"docker":"maybe"}`); code != 400 {
		t.Fatalf("bad switch: %d", code)
	}
	if code, out := do(t, h, "PUT", "/api/v1/settings/resources", "", `{"docker_keep":true}`); code != 200 || out["docker_keep"] != true {
		t.Fatalf("settings: %d %v", code, out)
	}
	if code, out := do(t, h, "GET", "/api/v1/settings/resources", "", ""); code != 200 || out["docker_keep"] != true {
		t.Fatalf("settings read: %d %v", code, out)
	}
	if code, out := do(t, h, "GET", "/api/v1/resources/setup", "", ""); code != 200 || out["docker"] == nil {
		t.Fatalf("setup: %d %v", code, out)
	}
}
