package core

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestModelWords(t *testing.T) {
	for in, want := range map[string][]string{
		"anthropic/claude-opus-5.5":     {"anthropic", "claude", "opus", "5.5"},
		"claude-opus-5-5":               {"claude", "opus", "5.5"},
		"Opus5.5":                       {"opus", "5.5"},
		"Fable 5.2":                     {"fable", "5.2"},
		"claude-fable-5.2:batch":        {"claude", "fable", "5.2", "batch"},
		"~anthropic/claude-opus-latest": {"anthropic", "claude", "opus", "latest"},
		"inkling-2-mini":                {"inkling", "2", "mini"},
		"openai/o3":                     {"openai", "o3"},
		"gpt-4o-2024-08-06":             {"gpt", "4o", "2024", "08.06"},
		"Anthropic: Claude Opus 5.5":    {"anthropic", "claude", "opus", "5.5"},
		"qwen3-coder":                   {"qwen", "3", "coder"},
	} {
		if got := modelWords(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func choice(provider, providerID, name, label string, tools *bool) modelChoice {
	return modelChoice{Model: store.Model{ID: providerID + "/" + name, ProviderID: providerID, Name: name,
		Caps: store.Caps{Label: label, Tools: tools}}, provider: provider}
}

func TestResolveModel(t *testing.T) {
	yes, no := true, false
	or := func(name, label string) modelChoice { return choice("OpenRouter", "pv_or", name, label, &yes) }
	all := []modelChoice{
		or("anthropic/claude-fable-5.2", "Anthropic: Claude Fable 5.2"),
		or("anthropic/claude-fable-5.2:batch", "Anthropic: Claude Fable 5.2 (batch)"),
		or("anthropic/claude-opus-5.5", "Anthropic: Claude Opus 5.5"),
		or("anthropic/claude-opus-5", "Anthropic: Claude Opus 5"),
		or("openai/gpt-sol", "OpenAI: GPT Sol"),
		or("google/gemini-3-pro", "Google: Gemini 3 Pro"),
		or("openai/o3-mini", "OpenAI: o3 Mini"),
		choice("Anthropic", "pv_an", "claude-opus-5-5", "Claude Opus 5.5", &yes),
		choice("rtx5090", "pv_local", "inkling-2-mini", "", nil), // untested self-hosted: may call tools
		choice("rtx5090", "pv_local", "Qwen3-Embedding-0.6B", "", nil),
		choice("OpenRouter", "pv_or", "acme/no-tools-7b", "Acme: No Tools 7B", &no),
	}
	cases := []struct {
		query, prefer, want, errHas string
	}{
		// exact id, exact name, exact label
		{"pv_or/anthropic/claude-opus-5.5", "", "pv_or/anthropic/claude-opus-5.5", ""},
		{"anthropic/claude-fable-5.2", "", "pv_or/anthropic/claude-fable-5.2", ""},
		{"claude opus 5.5", "pv_an", "pv_an/claude-opus-5-5", ""}, // the same words on two providers: the chat's own
		// human names
		{"Fable 5.2", "", "pv_or/anthropic/claude-fable-5.2", ""}, // not its :batch twin
		{"fable5.2", "", "pv_or/anthropic/claude-fable-5.2", ""},
		{"opus 5", "", "pv_or/anthropic/claude-opus-5", ""}, // a version is a whole word: never 5.5
		{"inkling mini", "", "pv_local/inkling-2-mini", ""},
		{"Inkling-2-Mini", "", "pv_local/inkling-2-mini", ""},
		{"gpt sol", "pv_an", "pv_or/openai/gpt-sol", ""},
		// the same model on two providers: the spawning chat's provider decides…
		{"opus 5.5", "pv_or", "pv_or/anthropic/claude-opus-5.5", ""},
		{"opus 5.5", "pv_an", "pv_an/claude-opus-5-5", ""},
		// …or the provider's name does
		{"opus 5.5 via openrouter", "pv_local", "pv_or/anthropic/claude-opus-5.5", ""},
		// otherwise refused, with the candidates
		{"opus 5.5", "pv_local", "", "could be any of"},
		{"opus", "pv_or", "", "could be any of"},
		// nothing matches: refused, with what there is
		{"sonnet 9", "", "", "no model matches"},
		{"fable 5", "", "", "no model matches"},
		{"", "", "", "no model named"},
		// a model known not to call tools can't drive a helper: named exactly, it says why;
		// otherwise it isn't a candidate at all
		{"acme/no-tools-7b", "", "", "can't call tools"},
		{"no tools 7b", "", "", "no model matches"},
		// embedding models don't run helpers
		{"Qwen3-Embedding-0.6B", "", "", "embedding model"},
		{"qwen", "", "", "no model matches"},
		// too little to go on: one word of a longer name never picks a model
		{"pro", "", "", "too vague"},
		{"o3", "", "", "too vague"},
		{"5", "", "", "too vague"},
		{"gpt", "", "", "too vague"},
		{"mini", "", "", "too vague"},
		{"gemini 3 pro", "", "pv_or/google/gemini-3-pro", ""},
		{"gemini pro", "", "pv_or/google/gemini-3-pro", ""},
		{"o3 mini", "", "pv_or/openai/o3-mini", ""},
	}
	for _, c := range cases {
		got, err := resolveModel(c.query, all, c.prefer)
		switch {
		case c.errHas != "":
			if err == nil || !strings.Contains(err.Error(), c.errHas) {
				t.Errorf("%q: got %v, %v; want an error with %q", c.query, got, err, c.errHas)
			}
		case err != nil:
			t.Errorf("%q: %v", c.query, err)
		case got.ID != c.want:
			t.Errorf("%q: %s, want %s", c.query, got.ID, c.want)
		}
	}
	// a subscription's label is the API account's: the spawning chat's account decides, else it's refused
	both := []modelChoice{
		choice("Work", "pv_an", "claude-opus-5-6", "Claude Opus 5.6", &yes),
		choice("Personal", "pv_sub", "claude-opus-5-6", claudeLabel("claude-opus-5-6"), &yes),
	}
	if got, err := resolveModel("Claude Opus 5.6", both, "pv_sub"); err != nil || got.ID != "pv_sub/claude-opus-5-6" {
		t.Errorf("a subscription's by label: %v, %v", got, err)
	}
	if _, err := resolveModel("Claude Opus 5.6", both, ""); err == nil || !strings.Contains(err.Error(), "could be any of") {
		t.Errorf("one label on two accounts: %v", err)
	}
	// the refusals say what to pick from
	_, err := resolveModel("opus", all, "")
	if err == nil || !strings.Contains(err.Error(), "pv_or/anthropic/claude-opus-5.5") || !strings.Contains(err.Error(), "pv_an/claude-opus-5-5") {
		t.Errorf("ambiguous: %v", err)
	}
	_, err = resolveModel("sonnet 9", all, "")
	if err == nil || !strings.Contains(err.Error(), "inkling-2-mini") || strings.Contains(err.Error(), "Embedding") || strings.Contains(err.Error(), "no-tools") {
		t.Errorf("none: %v", err)
	}
}

// Helpers inherit their parent's model unless one is named; names resolve; the agent's
// prompt lists what it can give them.
func TestSpawnModel(t *testing.T) {
	e := newTestEngine(t)
	yes := true
	local, _ := e.st.CreateProvider("rtx5090", KindCompatible, "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(local.ID, []string{"inkling-2-mini"}, nil)
	or, _ := e.st.CreateProvider("OpenRouter", KindOpenRouter, "http://127.0.0.1:1/api/v1", "k")
	_ = e.st.SyncModels(or.ID, []string{"anthropic/claude-fable-5.2", "anthropic/claude-opus-5.5"}, map[string]store.Caps{
		"anthropic/claude-fable-5.2": {Tools: &yes, Vision: &yes, Reason: &yes, Context: 1000000, Label: "Anthropic: Claude Fable 5.2", PriceIn: 8, PriceOut: 40, Priced: true},
		"anthropic/claude-opus-5.5":  {Tools: &yes, Context: 1000000, Label: "Anthropic: Claude Opus 5.5", PriceIn: 4, PriceOut: 20, Priced: true},
	})
	p := &store.Project{Name: "p", DefaultModel: local.ID + "/inkling-2-mini"}
	_ = e.st.CreateProject(p)
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(orch)

	for req, want := range map[string]string{
		"":                                   local.ID + "/inkling-2-mini", // inherited
		"  ":                                 local.ID + "/inkling-2-mini",
		"Fable 5.2":                          or.ID + "/anthropic/claude-fable-5.2",
		"opus 5.5":                           or.ID + "/anthropic/claude-opus-5.5",
		"anthropic/claude-opus-5.5":          or.ID + "/anthropic/claude-opus-5.5",
		or.ID + "/anthropic/claude-opus-5.5": or.ID + "/anthropic/claude-opus-5.5",
	} {
		got, err := e.spawnModel(orch, req)
		if err != nil || got != want {
			t.Errorf("%q: %s, %v; want %s", req, got, err, want)
		}
	}
	// a helper on Fable spawns its own helper: it inherits Fable
	helper := &store.Thread{ProjectID: p.ID, ParentID: orch.ID, Kind: "sub", ModelID: or.ID + "/anthropic/claude-fable-5.2"}
	_ = e.st.CreateThread(helper)
	if got, _ := e.spawnModel(helper, ""); got != helper.ModelID {
		t.Errorf("sub-helper got %s, want its parent's %s", got, helper.ModelID)
	}
	if _, err := e.spawnModel(orch, "gpt 9"); err == nil || !strings.Contains(err.Error(), "no model matches") {
		t.Errorf("unknown: %v", err)
	}

	// the prompt's list: compact, the agent's own first
	sec := e.helperModelsSection(orch)
	for _, want := range []string{"## Models you can give agents", "- inkling-2-mini · self-hosted (yours)",
		"- Claude Fable 5.2 · `anthropic/claude-fable-5.2` · vision, reasoning, 1M context, $8/$40 per M tokens in/out",
		"- Claude Opus 5.5 · `anthropic/claude-opus-5.5` · 1M context, $4/$20 per M tokens in/out"} {
		if !strings.Contains(sec, want) {
			t.Errorf("section lacks %q:\n%s", want, sec)
		}
	}
	if strings.Index(sec, "inkling") > strings.Index(sec, "Fable") {
		t.Errorf("own model not first:\n%s", sec)
	}
	// and it reaches agents that can start agents
	files, err := e.agentFiles(p, orch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(files["AGENTS.md"], "Models you can give agents") {
		t.Error("the orchestrator's prompt has no model list")
	}

	// switching a chat's model takes a name the same way
	if id, err := e.resolveForChat(orch, "fable 5.2"); err != nil || id != or.ID+"/anthropic/claude-fable-5.2" {
		t.Errorf("switch: %s %v", id, err)
	}
}
