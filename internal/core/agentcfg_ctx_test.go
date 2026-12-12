package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// chatLimits is what a chat's opencode.json says about its model: the window it works
// with, the room kept for a reply, and what compaction keeps free of it.
func chatLimits(t *testing.T, e *Engine, p *store.Project, th *store.Thread, model string) (limit map[string]int, reserved int) {
	t.Helper()
	files, err := e.agentFiles(p, th)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Provider map[string]struct {
			Models map[string]struct {
				Limit map[string]int `json:"limit"`
			} `json:"models"`
		} `json:"provider"`
		Compaction struct {
			Reserved int `json:"reserved"`
		} `json:"compaction"`
	}
	if err := json.Unmarshal([]byte(files["opencode.json"]), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Provider["sb"].Models[model].Limit, cfg.Compaction.Reserved
}

// Every chat, the coordinator included, works with its model's whole window: the flat 64k
// coordinator cap is gone. OpenCode compacts at input − reserved, and the step that trips
// compaction plus its own answer must still fit the model's real window.
func TestWorkingContextIsTheModelsWindow(t *testing.T) {
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	caps := map[string]store.Caps{"big": {Context: 1_000_000}, "mid": {Context: 200_000}, "unknown": {}}
	_ = e.st.SyncModels(pv.ID, []string{"big", "mid", "unknown"}, caps)
	for _, model := range []string{"big", "mid", "unknown"} {
		p := &store.Project{Name: "demo", DefaultModel: pv.ID + "/" + model}
		if err := e.st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
		lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/" + model}
		_ = e.st.CreateThread(lead)
		agent := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: lead.ID, ModelID: pv.ID + "/" + model}
		_ = e.st.CreateThread(agent)
		window, _ := caps[model].ContextLimit()
		for _, th := range []*store.Thread{lead, agent} {
			lim, reserved := chatLimits(t, e, p, th, model)
			if lim["context"] != window || lim["input"] != window {
				t.Errorf("%s/%s: window %d, got limit %v", model, th.Kind, window, lim)
			}
			// the reply's room, and the step that trips compaction, fit the window
			at := lim["input"] - reserved
			if at <= 0 || at+lim["output"]+toolStepTokens > window {
				t.Errorf("%s/%s: compacts at %d, reply %d, window %d: a step can overflow",
					model, th.Kind, at, lim["output"], window)
			}
			if at > window*compactAt/1000 {
				t.Errorf("%s/%s: compacts at %d, past %.1f%% of %d", model, th.Kind, at, float64(compactAt)/10, window)
			}
			t.Logf("%-12s on %-7s window %8d, reply %6d, reserved %6d, compacts at %8d",
				th.Kind, model, lim["context"], lim["output"], reserved, at)
		}
		// the coordinator's replies stay short, so more of the window is the conversation
		if lim, _ := chatLimits(t, e, p, lead, model); lim["output"] > coordinatorOutput {
			t.Errorf("%s: coordinator output %d", model, lim["output"])
		}
	}
}

// compactReserve keeps a share of the window free (7.5% since 2026-12-05, compactAt in
// tenths of a percent), never less than a reply plus the largest single step, and never
// more than half of a small window. The wants pin the numbers each case lands on: the
// share on large windows, the floor (or the half-window hold) on small ones.
func TestCompactReserve(t *testing.T) {
	for _, c := range []struct{ context, output, want int }{
		{1_000_000, 32768, 75_000}, // share binds: compacts at 925k
		{1_000_000, 8192, 75_000},
		{200_000, 32768, 45_568}, // floor binds: compacts at 154,432
		{200_000, 8192, 20_992},  // (the coordinator on 200k: compacts at 179,008)
		{128_000, 32000, 44_800},
		{64_000, 8192, 20_992},
		{32_000, 8000, 16_000}, // the half-window hold binds
		{8_000, 2000, 4_000},
	} {
		r := compactReserve(c.context, c.output)
		at := c.context - r
		if r != c.want {
			t.Errorf("context %d output %d: reserve %d, want %d", c.context, c.output, r, c.want)
		}
		switch {
		case r > c.context/2:
			t.Errorf("context %d: reserve %d is more than half", c.context, r)
		case at <= 0:
			t.Errorf("context %d: compacts at %d", c.context, at)
		case r < min(c.output+toolStepTokens, c.context/2):
			t.Errorf("context %d output %d: reserve %d leaves no room for a step", c.context, c.output, r)
		case at > c.context*compactAt/1000:
			t.Errorf("context %d: compacts at %d, past %.1f%%", c.context, at, float64(compactAt)/10)
		}
	}
}

// Every chat runs as OpenCode's build agent with Switchboard's base text in place of the one
// OpenCode picks per model family: the same instructions whatever the model.
func TestSameBaseTextForEveryModel(t *testing.T) {
	var got []string
	for _, k := range []struct{ kind, url string }{{KindAnthropic, "https://api.anthropic.com"}, {KindOpenAI, "https://api.openai.com/v1"}, {"openai-compatible", "http://127.0.0.1:1/v1"}} {
		e := newTestEngine(t)
		th := chatOn(t, e, k.kind, k.url, "k")
		p, _ := e.st.Project(th.ProjectID)
		files, err := e.agentFiles(p, th)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Agent map[string]struct {
				Prompt string `json:"prompt"`
			} `json:"agent"`
		}
		if err := json.Unmarshal([]byte(files["opencode.json"]), &cfg); err != nil {
			t.Fatal(err)
		}
		got = append(got, cfg.Agent["build"].Prompt)
	}
	// (chatOn's chat is a coordinator: its own base text)
	if got[0] != prompt("base-lean") || got[1] != got[0] || got[2] != got[0] {
		t.Errorf("build's prompt differs by model or isn't Switchboard's base text: %q", got)
	}
}

// OpenCode's OpenRouter package copies options it doesn't know into the request body, and
// the gateway refuses fields it doesn't forward: an OpenRouter chat's config has no
// includeUsage (its package asks for usage itself), the others' keep it (measured against
// OpenCode 2.4.3: only the OpenRouter package sent it on).
func TestOpenRouterConfigSendsNoUnknownOption(t *testing.T) {
	for _, k := range []struct {
		kind, url string
		want      bool
	}{{KindOpenRouter, "https://openrouter.ai/api/v1", false}, {"openai-compatible", "http://127.0.0.1:1/v1", true}, {KindAnthropic, "https://api.anthropic.com", true}} {
		e := newTestEngine(t)
		th := chatOn(t, e, k.kind, k.url, "k")
		p, _ := e.st.Project(th.ProjectID)
		files, err := e.agentFiles(p, th)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Provider map[string]struct {
				Options map[string]any `json:"options"`
			} `json:"provider"`
		}
		if err := json.Unmarshal([]byte(files["opencode.json"]), &cfg); err != nil {
			t.Fatal(err)
		}
		o := cfg.Provider["sb"].Options
		if _, has := o["includeUsage"]; has != k.want || o["apiKey"] != "switchboard" || o["baseURL"] == "" {
			t.Errorf("%s: options %v", k.kind, o)
		}
	}
	// the request it makes otherwise: the gateway refuses the field with a 400 (a 403 would
	// read as a failed key in OpenCode: "Authentication required")
	e := newTestEngine(t)
	th := chatOn(t, e, KindOpenRouter, "http://127.0.0.1:1/api/v1", "k")
	rec := httptest.NewRecorder()
	newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[],"includeUsage":true}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "includeUsage") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// A coordinator's base text names the tools it has (todowrite, Switchboard's) and none it
// hasn't (a shell, edits: chatPermissions denies them); a working chat's names its file and
// shell tools.
func TestBaseTextNamesTheChatsOwnTools(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, "openai-compatible", "http://127.0.0.1:1/v1", "k")
	sub := &store.Thread{ProjectID: lead.ProjectID, Kind: "sub", ParentID: lead.ID, ModelID: lead.ModelID}
	plain := &store.Thread{ProjectID: lead.ProjectID, Kind: "chat", ModelID: lead.ModelID}
	for _, th := range []*store.Thread{sub, plain} {
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := e.st.Project(lead.ProjectID)
	build := func(th *store.Thread) (string, map[string]string) {
		files, err := e.agentFiles(p, th)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Agent map[string]struct {
				Prompt string `json:"prompt"`
			} `json:"agent"`
			Permission map[string]string `json:"permission"`
		}
		if err := json.Unmarshal([]byte(files["opencode.json"]), &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg.Agent["build"].Prompt, cfg.Permission
	}
	text, perm := build(lead)
	for _, want := range []string{"`todowrite`", "`switchboard_*`", "`read`", "`webfetch`", "no shell"} {
		if !strings.Contains(text, want) {
			t.Errorf("the coordinator's base text doesn't say %s", want)
		}
	}
	for _, denied := range []string{"edit", "shell"} {
		if perm[denied] != "deny" {
			t.Errorf("a coordinator may %s (%q): its base text says it can't", denied, perm[denied])
		}
		if strings.Contains(text, "("+denied) || strings.Contains(text, " "+denied+";") || strings.Contains(text, "`"+denied+"`") {
			t.Errorf("the coordinator's base text offers %s", denied)
		}
	}
	for _, th := range []*store.Thread{sub, plain} {
		if text, _ := build(th); text != prompt("base") {
			t.Errorf("a %s chat's base text isn't the working one", th.Kind)
		}
	}
}
