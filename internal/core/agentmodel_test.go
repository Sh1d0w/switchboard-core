package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The project's default agent model: an agent started without a model runs on it (at every
// depth); a model the user named wins; none set, or one that's gone or can't call tools, and
// the agent runs its parent's model.
func TestDefaultAgentModel(t *testing.T) {
	e, pv, p := effortSetup(t)
	e.cfg.MaxDepth, e.cfg.MaxActive = 3, 100
	no := false
	_ = e.st.SyncModels(pv.ID, []string{"opus", "haiku", "plain", "chatty"}, map[string]store.Caps{
		"chatty": {Tools: &no, Label: "Chatty"},
	})
	opus, haiku, plain := pv.ID+"/opus", pv.ID+"/haiku", pv.ID+"/plain"
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: opus, Effort: "xhigh"}
	_ = e.st.CreateThread(lead)
	setDefault := func(id string) {
		cur, _ := e.st.Project(p.ID)
		cur.DefaultAgentModel = id
		if err := e.st.UpdateProject(cur); err != nil {
			t.Fatal(err)
		}
	}
	spawn := func(parent *store.Thread, args string) *store.Thread {
		t.Helper()
		out, err := e.callTool(context.Background(), nil, parent, "spawn_agent", json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		kids, _ := e.st.Children(parent.ID)
		for i := range kids {
			if strings.Contains(out, kids[i].ID) {
				return &kids[i]
			}
		}
		t.Fatalf("no child in %q", out)
		return nil
	}

	// none set: the parent's model, and its effort with it (as before)
	if k := spawn(lead, `{"role":"a","task":"task a 1"}`); k.ModelID != opus || k.Effort != "xhigh" {
		t.Errorf("no default: %s %q", k.ModelID, k.Effort)
	}
	if sec := e.helperModelsSection(lead); !strings.Contains(sec, "An agent runs on your model (the project has no default agent model)") {
		t.Errorf("section without a default:\n%s", sec)
	}

	setDefault(haiku)
	k := spawn(lead, `{"role":"b","task":"task b 2"}`)
	if k.ModelID != haiku || k.Effort != "" {
		t.Errorf("default: %s %q", k.ModelID, k.Effort)
	}
	// an explicit model (a name, or the id an @-mention carries) wins
	if k := spawn(lead, `{"role":"c","task":"task c 3","model":"Plain"}`); k.ModelID != plain {
		t.Errorf("named: %s", k.ModelID)
	}
	if k := spawn(lead, `{"role":"d","task":"task d 4","model":"`+opus+`"}`); k.ModelID != opus {
		t.Errorf("mentioned id: %s", k.ModelID)
	}
	// an agent started by an agent (itself on another model) gets the default too
	mid := spawn(lead, `{"role":"mid","task":"task mid 5","model":"Plain"}`)
	if k := spawn(mid, `{"role":"e","task":"task e 6"}`); k.ModelID != haiku {
		t.Errorf("agent's agent: %s", k.ModelID)
	}
	sec := e.helperModelsSection(lead)
	if !strings.Contains(sec, "An agent runs on **Haiku** (the project's default agent model)") || !strings.Contains(sec, "wins over memory rules") {
		t.Errorf("section with a default:\n%s", sec)
	}
	if i, j := strings.Index(sec, "- Haiku"), strings.Index(sec, "- Opus"); i < 0 || j < 0 || i > j {
		t.Errorf("the default isn't listed first:\n%s", sec)
	}

	// its effort goes to the agents that run it, before the parent's; one the user named wins
	setEffort := func(model, level string) {
		cur, _ := e.st.Project(p.ID)
		cur.DefaultAgentModel, cur.DefaultAgentEffort = model, level
		if err := e.st.UpdateProject(cur); err != nil {
			t.Fatal(err)
		}
	}
	setEffort(haiku, "high")
	if k := spawn(lead, `{"role":"g","task":"task g 7"}`); k.ModelID != haiku || k.Effort != "high" {
		t.Errorf("the agent model's effort: %s %q", k.ModelID, k.Effort)
	}
	if k := spawn(lead, `{"role":"h","task":"task h 8","effort":"low"}`); k.Effort != "low" {
		t.Errorf("a named effort: %q", k.Effort)
	}
	if k := spawn(lead, `{"role":"i","task":"task i 9","model":"Plain"}`); k.Effort != "" {
		t.Errorf("another model took the agent model's effort: %q", k.Effort)
	}
	if sec := e.helperModelsSection(lead); !strings.Contains(sec, "**Haiku** (the project's default agent model, at high effort)") {
		t.Errorf("section with an effort:\n%s", sec)
	}
	setEffort(opus, "low") // (the parent's model too: the project's effort, not the parent's)
	if k := spawn(lead, `{"role":"j","task":"task j 10"}`); k.ModelID != opus || k.Effort != "low" {
		t.Errorf("on the parent's model: %s %q", k.ModelID, k.Effort)
	}
	setEffort(haiku, "max") // (its levels changed since)
	if k := spawn(lead, `{"role":"k","task":"task k 11"}`); k.Effort != "" {
		t.Errorf("a level the model lost: %q", k.Effort)
	}
	setEffort(haiku, "")

	// a default that's gone, or can't call tools: the parent's model, no error
	for _, stale := range []string{pv.ID + "/deleted", pv.ID + "/chatty"} {
		setDefault(stale)
		if k := spawn(lead, `{"role":"f","task":"task f for `+stale+`"}`); k.ModelID != opus {
			t.Errorf("stale default %s: %s", stale, k.ModelID)
		}
		if sec := e.helperModelsSection(lead); !strings.Contains(sec, "An agent runs on your model") {
			t.Errorf("section with stale default %s:\n%s", stale, sec)
		}
	}

	// removing the model is refused while the project uses it
	setDefault(haiku)
	if use := e.modelInUse(haiku); use != "project p (its agent model)" {
		t.Errorf("in use: %q", use)
	}
}
