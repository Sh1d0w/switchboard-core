package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// default_agent_model: created and patched through the API, stored and read back; an unknown
// model, or one that can't call tools, is refused; "" clears it; a PATCH without it keeps it.
func TestProjectAgentModel(t *testing.T) {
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
	no := false
	pv, _ := st.CreateProvider("Work", core.KindAnthropic, "http://127.0.0.1:1/v1", "k")
	_ = st.SyncModels(pv.ID, []string{"opus", "haiku", "chatty", "text-embed-3"}, map[string]store.Caps{"chatty": {Tools: &no},
		"opus": {Efforts: []string{"low", "high", "max"}}, "haiku": {Efforts: []string{"low", "high"}}})
	opus, haiku := pv.ID+"/opus", pv.ID+"/haiku"

	code, out := do(t, h, "POST", "/api/v1/projects", "", `{"name":"p","default_model":"`+opus+`","default_agent_model":"`+haiku+`"}`)
	if code != 201 && code != 200 || out["default_agent_model"] != haiku {
		t.Fatalf("create: %d %v", code, out)
	}
	id, _ := out["id"].(string)
	pp := "/api/v1/projects/" + id
	if p, _ := st.Project(id); p == nil || p.DefaultAgentModel != haiku {
		t.Errorf("stored: %+v", p)
	}
	if code, out := do(t, h, "PATCH", pp, "", `{"default_agent_model":"`+pv.ID+`/gone"}`); code != 400 {
		t.Errorf("unknown model: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", pp, "", `{"default_agent_model":"`+pv.ID+`/chatty"}`); code != 400 {
		t.Errorf("a model without tools: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", pp, "", `{"default_agent_model":"`+pv.ID+`/text-embed-3"}`); code != 400 {
		t.Errorf("an embedding model: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", pp, "", `{"name":"q"}`); code != 200 || out["default_agent_model"] != haiku {
		t.Errorf("kept when left out: %d %v", code, out)
	}
	if code, out := do(t, h, "GET", pp, "", ""); code != 200 || out["project"].(map[string]any)["default_agent_model"] != haiku {
		t.Errorf("read: %d %v", code, out)
	}
	// its effort: a level the model takes; a new model alone keeps it only when it takes it too
	for _, c := range []struct {
		body   string
		code   int
		effort string
	}{
		{`{"default_agent_effort":"max"}`, 400, ""},
		{`{"default_agent_effort":"high"}`, 200, "high"},
		{`{"name":"r"}`, 200, "high"},
		{`{"default_agent_model":"` + opus + `"}`, 200, "high"},
		{`{"default_agent_effort":"max"}`, 200, "max"},
		{`{"default_agent_model":"` + haiku + `"}`, 200, ""},
		{`{"default_agent_model":"` + opus + `","default_agent_effort":"max"}`, 200, "max"},
		{`{"default_agent_model":"` + haiku + `","default_agent_effort":"max"}`, 400, "max"},
		{`{"default_agent_model":""}`, 200, ""},
		{`{"default_agent_effort":"low"}`, 400, ""},
		{`{"default_agent_model":"` + haiku + `","default_agent_effort":"low"}`, 200, "low"},
		{`{"default_agent_effort":""}`, 200, ""},
	} {
		code, out := do(t, h, "PATCH", pp, "", c.body)
		if code != c.code || code == 200 && out["default_agent_effort"] != c.effort {
			t.Errorf("%s: %d %v", c.body, code, out)
		}
		if p, _ := st.Project(id); p.DefaultAgentEffort != c.effort {
			t.Errorf("%s stored %q, want %q", c.body, p.DefaultAgentEffort, c.effort)
		}
	}
	if code, out := do(t, h, "PATCH", pp, "", `{"default_agent_model":""}`); code != 200 || out["default_agent_model"] != "" {
		t.Errorf("clear: %d %v", code, out)
	}
	if p, _ := st.Project(id); p.DefaultAgentModel != "" {
		t.Errorf("not cleared: %q", p.DefaultAgentModel)
	}
}
