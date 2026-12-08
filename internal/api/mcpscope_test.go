package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The routes for scopes: a global server's switch, a project's choice (and leaving it as it
// is when only tools change), a project's own server seen only by that project, and the
// context its agents' instructions carry. Servers are seeded in the store: nothing is
// contacted.
func TestMcpScopeRoutes(t *testing.T) {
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
	a, b := &store.Project{Name: "a", Network: "restricted"}, &store.Project{Name: "b", Network: "open"}
	_ = st.CreateProject(a)
	_ = st.CreateProject(b)
	tools := `[{"name":"get_page","read_only":true,"hash":"h1"},{"name":"edit_page","hash":"h2"}]`
	g := &store.McpServer{Name: "Google", Slug: "google", URL: "https://mcp.google.example/mcp", Auth: "none", Status: "connected", Tools: []byte(tools)}
	own := &store.McpServer{Name: "Jira", Slug: "jira", URL: "https://jira-a.example/mcp", Auth: "none", Status: "connected", Tools: []byte(tools), ProjectID: a.ID}
	if err := st.CreateMcpServer(g); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateMcpServer(own); err != nil {
		t.Fatal(err)
	}

	// a scope is checked before the address is
	if code, out := do(t, h, "POST", "/api/v1/mcp/servers", "", `{"name":"x","url":"https://10.0.0.1/mcp","auth":"none","scope":"project:pj_none"}`); code != 400 || !strings.Contains(out["error"].(string), "no project") {
		t.Errorf("unknown project: %d %v", code, out)
	}
	// the global switch
	if code, out := do(t, h, "PATCH", "/api/v1/mcp/servers/"+g.ID, "", `{"global_on":true}`); code != 200 || out["global_on"] != true || len(out["projects"].([]any)) != 2 {
		t.Fatalf("global on: %d %v", code, out)
	}
	if code, _ := do(t, h, "PATCH", "/api/v1/mcp/servers/"+own.ID, "", `{"global_on":true}`); code != 400 {
		t.Errorf("a project's own server took the global switch: %d", code)
	}
	server := func(p *store.Project, id string) map[string]any {
		t.Helper()
		_, out := do(t, h, "GET", "/api/v1/projects/"+p.ID+"/mcp", "", "")
		for _, s := range out["servers"].([]any) {
			if m := s.(map[string]any); m["id"] == id {
				return m
			}
		}
		return nil
	}
	if s := server(b, g.ID); s == nil || s["enabled"] != true || s["choice"] != "" {
		t.Errorf("b sees google: %v", s)
	}
	if server(b, own.ID) != nil {
		t.Error("b sees a's own server")
	}
	if s := server(a, own.ID); s == nil || s["enabled"] != true || s["project_id"] != a.ID {
		t.Errorf("a sees its own: %v", s)
	}
	if _, out := do(t, h, "GET", "/api/v1/projects/"+a.ID+"/mcp", "", ""); out["context"].(map[string]any)["servers"].(float64) != 2 {
		t.Errorf("context: %v", out["context"])
	}
	if _, out := do(t, h, "GET", "/api/v1/projects/"+a.ID, "", ""); len(out["mcp_hosts"].([]any)) != 2 {
		t.Errorf("a's reach: %v", out["mcp_hosts"])
	}
	// b switches google off; changing a tool's policy leaves it off
	if code, _ := do(t, h, "PUT", "/api/v1/projects/"+b.ID+"/mcp/"+g.ID, "", `{"enabled":false}`); code != 200 {
		t.Fatal(code)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/projects/"+b.ID+"/mcp/"+g.ID, "", `{"tools":{"get_page":"allow"}}`); code != 200 {
		t.Fatal(code)
	}
	if s := server(b, g.ID); s["enabled"] != false || s["choice"] != "off" {
		t.Errorf("b switched it off: %v", s)
	}
	// another project's own server isn't there; its own can't be detached
	if code, _ := do(t, h, "PUT", "/api/v1/projects/"+b.ID+"/mcp/"+own.ID, "", `{"enabled":true}`); code != 404 {
		t.Errorf("b switched on a's own: %d", code)
	}
	if code, _ := do(t, h, "DELETE", "/api/v1/projects/"+a.ID+"/mcp/"+own.ID, "", ""); code != 400 {
		t.Errorf("a detached its own: %d", code)
	}
	// forgetting b's choices: it follows the global switch again
	if code, _ := do(t, h, "DELETE", "/api/v1/projects/"+b.ID+"/mcp/"+g.ID, "", ""); code != 200 {
		t.Fatal(code)
	}
	if s := server(b, g.ID); s["enabled"] != true || s["choice"] != "" {
		t.Errorf("after detach: %v", s)
	}
}
