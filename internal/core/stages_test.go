package core

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// stagesSetup is a project and a provider's models: "able" (tools, efforts low to high),
// "plain" (tools, no efforts) and "mute" (no tools).
func stagesSetup(t *testing.T) (e *Engine, p *store.Project, id func(string) string) {
	t.Helper()
	e = newTestEngine(t)
	pv, err := e.st.CreateProvider("box", KindCompatible, "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	if err := e.st.SyncModels(pv.ID, []string{"able", "plain", "mute"}, map[string]store.Caps{
		"able": {Tools: &yes, Efforts: []string{"low", "medium", "high"}}, "plain": {Tools: &yes, Efforts: []string{}}, "mute": {Tools: &no, Efforts: []string{}}}); err != nil {
		t.Fatal(err)
	}
	if p, err = e.CreateProject(context.Background(), ProjectPatch{Name: ptr("Harbor Lights")}); err != nil {
		t.Fatal(err)
	}
	return e, p, func(n string) string { return pv.ID + "/" + n }
}

// patchStages sends a PATCH body as an app would.
func patchStages(t *testing.T, e *Engine, id, body string) (*store.Project, error) {
	t.Helper()
	var req ProjectPatch
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	return e.PatchProject(context.Background(), id, req)
}

func TestPatchStages(t *testing.T) {
	e, p, id := stagesSetup(t)
	if p.Stages != (store.Stages{}) {
		t.Fatalf("a new project's stages: %+v", p.Stages)
	}
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `"stages":{"planner":{"model":"","effort":""},"advisor":{"model":"","effort":""},"tester":{"model":"","effort":""},"reviewer":{"model":"","effort":""}}`) ||
		!strings.Contains(string(b), `"advisor":"off"`) {
		t.Errorf("its JSON: %s", b)
	}
	slot := func(m, effort string) store.StageAgent {
		if m != "" {
			m = id(m)
		}
		return store.StageAgent{Model: m, Effort: effort}
	}
	body := strings.NewReplacer("ABLE", id("able"), "PLAIN", id("plain"), "MUTE", id("mute"))
	for _, c := range []struct {
		name, body, err string
		want            store.Stages
	}{
		{"all four", `{"stages":{"planner":{"model":"ABLE","effort":"high"},"advisor":{"model":"MUTE"},"tester":{"model":"PLAIN"},"reviewer":{"model":"ABLE","effort":"low"}}}`, "",
			store.Stages{Planner: slot("able", "high"), Advisor: slot("mute", ""), Tester: slot("plain", ""), Reviewer: slot("able", "low")}},
		{"one slot; the others stay", `{"stages":{"tester":{"model":"ABLE","effort":"medium"}}}`, "",
			store.Stages{Planner: slot("able", "high"), Advisor: slot("mute", ""), Tester: slot("able", "medium"), Reviewer: slot("able", "low")}},
		{"a slot is whole: no effort given is the default", `{"stages":{"tester":{"model":"ABLE"}}}`, "",
			store.Stages{Planner: slot("able", "high"), Advisor: slot("mute", ""), Tester: slot("able", ""), Reviewer: slot("able", "low")}},
		{"none, as \"\" and as null", `{"stages":{"tester":{"model":""},"reviewer":null}}`, "",
			store.Stages{Planner: slot("able", "high"), Advisor: slot("mute", "")}},
		{"a tester that can't run agents", `{"stages":{"tester":{"model":"MUTE"}}}`, "tester: mute can't run agents", store.Stages{}},
		{"a planner that can't", `{"stages":{"planner":{"model":"MUTE"}}}`, "planner: mute can't run agents", store.Stages{}},
		{"a reviewer that can't", `{"stages":{"reviewer":{"model":"MUTE"}}}`, "reviewer: mute can't run agents", store.Stages{}},
		{"an effort it doesn't take", `{"stages":{"reviewer":{"model":"ABLE","effort":"max"}}}`, "reviewer: able takes effort low, medium, high", store.Stages{}},
		{"an effort where there are none", `{"stages":{"reviewer":{"model":"PLAIN","effort":"low"}}}`, "reviewer: plain has no effort levels", store.Stages{}},
		{"the alias sets the advisor", `{"advisor":"ABLE"}`, "", store.Stages{Planner: slot("able", "high"), Advisor: slot("able", "")}},
		{"its effort", `{"stages":{"advisor":{"model":"ABLE","effort":"high"}}}`, "", store.Stages{Planner: slot("able", "high"), Advisor: slot("able", "high")}},
		{"the alias keeps an effort the model takes", `{"advisor":"ABLE"}`, "", store.Stages{Planner: slot("able", "high"), Advisor: slot("able", "high")}},
		{"and drops one it doesn't", `{"advisor":"PLAIN"}`, "", store.Stages{Planner: slot("able", "high"), Advisor: slot("plain", "")}},
		{"stages win over the alias", `{"advisor":"ABLE","stages":{"advisor":null}}`, "", store.Stages{Planner: slot("able", "high")}},
	} {
		before, _ := e.st.Project(p.ID)
		got, err := patchStages(t, e, p.ID, body.Replace(c.body))
		saved, _ := e.st.Project(p.ID)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) || saved.Stages != before.Stages {
				t.Errorf("%s: %v (saved %+v), want %q and nothing saved", c.name, err, saved.Stages, c.err)
			}
			continue
		}
		if err != nil || got.Stages != c.want || saved.Stages != c.want {
			t.Errorf("%s: %v\n got   %+v\n saved %+v\n want  %+v", c.name, err, got.Stages, saved.Stages, c.want)
		}
	}
}

// A slot whose model went away stays as it is while something else is saved, and gives nothing.
func TestStageModelGone(t *testing.T) {
	e, p, id := stagesSetup(t)
	if _, err := patchStages(t, e, p.ID, `{"stages":{"tester":{"model":"`+id("able")+`"}}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PatchProject(context.Background(), p.ID, ProjectPatch{DefaultModel: ptr(id("plain"))}); err != nil {
		t.Fatal(err)
	}
	if use := e.modelInUse(id("able")); use != "project Harbor Lights (its tester)" {
		t.Errorf("a tester's model is in use by %q", use)
	}
	m, _ := e.st.Model(id("able"))
	if err := e.st.SyncModels(m.ProviderID, []string{"plain"}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := patchStages(t, e, p.ID, `{"name":"Harbor"}`)
	if err != nil || got.Stages.Tester.Model != id("able") {
		t.Errorf("a rename: %v %+v", err, got)
	}
}

// Running chats reload when any slot changes, and not when a patch changes none.
func TestStageChangeReloadsChats(t *testing.T) {
	a := newAdvisorSetup(t)
	rt := &threadRT{id: a.helper.ID, ch: make(chan struct{}), machine: store.LocalMachine}
	a.e.mu.Lock()
	a.e.rts[a.helper.ID] = rt
	a.e.mu.Unlock()
	reloaded := func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		had := slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == "reload" })
		rt.control = nil
		return had
	}
	for i, want := range []bool{true, false} { // (the same patch twice)
		if _, err := patchStages(t, a.e, a.p.ID, `{"stages":{"reviewer":{"model":"`+a.advisor+`"}}}`); err != nil {
			t.Fatal(err)
		}
		if got := reloaded(); got != want {
			t.Errorf("patch %d: reloaded %v, want %v", i+1, got, want)
		}
	}
}

// The advisor answers at its slot's effort: as a guest agent, and in Switchboard's own call.
func TestAdvisorEffort(t *testing.T) {
	e, p, id := stagesSetup(t)
	able, _ := e.st.Model(id("able"))
	for _, c := range []struct{ slot, project, want string }{{"high", "low", "high"}, {"", "low", "low"}, {"", "", ""}, {"max", "", ""}} {
		cur, _ := e.st.Project(p.ID)
		cur.Stages.Advisor, cur.DefaultEffort = store.StageAgent{Model: able.ID, Effort: c.slot}, c.project
		if err := e.st.UpdateProject(cur); err != nil {
			t.Fatal(err)
		}
		if got := e.stageEffort(p.ID, "advisor", able); got != c.want {
			t.Errorf("slot %q, project %q: %q, want %q", c.slot, c.project, got, c.want)
		}
	}
	a := newAdvisorSetup(t)
	pv, _ := a.e.st.Provider(strings.TrimSuffix(a.advisor, "/wise"))
	for _, effort := range []string{"high", ""} {
		if _, _, err := completeWith(context.Background(), pv, "wise", effort, "s", "u", 100); err != nil {
			t.Fatal(err)
		}
		a.mu.Lock()
		got, _ := a.sent[len(a.sent)-1]["reasoning_effort"].(string)
		a.mu.Unlock()
		if got != effort {
			t.Errorf("sent effort %q, want %q", got, effort)
		}
	}
}
