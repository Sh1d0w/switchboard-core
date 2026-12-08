package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestAutomationsAPI(t *testing.T) {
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
	pv, err := st.CreateProvider("pv", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SyncModels(pv.ID, []string{"m"}, nil); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "api", DefaultModel: pv.ID + "/m", Repos: []store.Repo{{Name: "web"}, {Name: "docs"}}, MachineLabels: []string{"nowhere"}}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}

	// preview: next runs and words, or what's wrong (always 200)
	code, out := do(t, h, "POST", "/api/v1/automations/preview", "", `{"cron":"0 9 * * 1-5","tz":"Europe/Sofia"}`)
	if next, _ := out["next"].([]any); code != 200 || len(next) != 3 || out["describe"] != "Every weekday at 09:00 (Europe/Sofia)" {
		t.Errorf("preview: %d %v", code, out)
	}
	code, out = do(t, h, "POST", "/api/v1/automations/preview", "", `{"cron":"*/5 * * * *","tz":"UTC"}`)
	if code != 200 || !strings.Contains(fmt.Sprint(out["error"]), "at most every 15 minutes") {
		t.Errorf("too often: %d %v", code, out)
	}
	at := time.Now().Add(2 * time.Hour).UnixMilli()
	code, out = do(t, h, "POST", "/api/v1/automations/preview", "", fmt.Sprintf(`{"once_at":%d,"tz":"UTC"}`, at))
	if next, _ := out["next"].([]any); code != 200 || len(next) != 1 {
		t.Errorf("once: %d %v", code, out)
	}

	// create, list, change (with and without if_rev), runs, delete
	code, out = do(t, h, "POST", "/api/v1/automations", "", fmt.Sprintf(`{"project_id":%q,"name":"Changelog","task":"Write the changelog","cron":"0 9 * * 1","tz":"UTC","repos":["docs"],"mode":"chat","enabled":true,"allow_pr":true}`, p.ID))
	if code != 201 || out["created_by"] != "user" || out["allow_pr"] != true || out["rev"].(float64) != 0 {
		t.Fatalf("create: %d %v", code, out)
	}
	id := out["id"].(string)
	code, out = do(t, h, "POST", "/api/v1/automations", "", fmt.Sprintf(`{"project_id":%q,"name":"x","task":"y","cron":"* * * * *"}`, p.ID))
	if code != 400 {
		t.Errorf("too often saved: %d %v", code, out)
	}
	code, out = do(t, h, "GET", "/api/v1/automations?project="+p.ID, "", "")
	if xs, _ := out["automations"].([]any); code != 200 || len(xs) != 1 || out["server_tz"] == nil {
		t.Errorf("list: %d %v", code, out)
	}
	code, out = do(t, h, "PATCH", "/api/v1/automations/"+id, "", `{"name":"Weekly changelog","if_rev":0}`)
	if code != 200 || out["name"] != "Weekly changelog" || out["rev"].(float64) != 1 || out["task"] != "Write the changelog" {
		t.Errorf("patch: %d %v", code, out)
	}
	code, out = do(t, h, "PATCH", "/api/v1/automations/"+id, "", `{"name":"Lost update","if_rev":0}`)
	if code != 409 {
		t.Errorf("stale if_rev: %d %v", code, out)
	}
	code, out = do(t, h, "PATCH", "/api/v1/automations/"+id, "", `{"enabled":false}`)
	if code != 200 || out["enabled"] != false || out["rev"].(float64) != 2 {
		t.Errorf("switch: %d %v", code, out)
	}
	code, out = do(t, h, "POST", "/api/v1/automations/"+id+"/run", "", "")
	if th, _ := out["thread"].(map[string]any); code != 200 || th["automation"] != id || th["kind"] != "chat" {
		t.Errorf("run: %d %v", code, out)
	}
	req := httptestGet(t, h, "/api/v1/automations/"+id+"/runs?limit=50")
	if !strings.Contains(req, `"trigger":"manual"`) {
		t.Errorf("runs: %s", req)
	}
	if code, _ := do(t, h, "DELETE", "/api/v1/automations/"+id, "", ""); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if code, _ := do(t, h, "GET", "/api/v1/automations/"+id+"/runs", "", ""); code != 404 {
		t.Errorf("runs of a deleted one: %d", code)
	}

	// the schedules routes from before still work
	code, out = do(t, h, "POST", "/api/v1/projects/"+p.ID+"/schedules", "", `{"name":"Old","cron":"0 3 * * *","task":"t","enabled":true}`)
	if code != 201 || out["next"] == nil {
		t.Fatalf("schedule add: %d %v", code, out)
	}
	sid := out["id"].(string)
	if code, _ := do(t, h, "PUT", "/api/v1/schedules/"+sid, "", `{"name":"Old","cron":"0 4 * * *","task":"t","enabled":true}`); code != 200 {
		t.Errorf("schedule put: %d", code)
	}
	if s := httptestGet(t, h, "/api/v1/projects/"+p.ID+"/schedules"); !strings.Contains(s, `"cron":"0 4 * * *"`) {
		t.Errorf("schedule list: %s", s)
	}
	if code, _ := do(t, h, "DELETE", "/api/v1/schedules/"+sid, "", ""); code != 200 {
		t.Errorf("schedule delete: %d", code)
	}
}

func httptestGet(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Body.String()
}
