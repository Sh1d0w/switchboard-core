package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func presetGraph(t *testing.T) *wfGraph {
	t.Helper()
	g, err := parseGraph(featureDevPreset("m1", "m1", "m1"))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func problemsOf(g *wfGraph) string {
	var ms []string
	for _, p := range g.validate(map[string]bool{"m1": true}) {
		ms = append(ms, p.Message)
	}
	return strings.Join(ms, " | ")
}

func TestWorkflowPresetValidates(t *testing.T) {
	g := presetGraph(t)
	if ps := problemsOf(g); ps != "" {
		t.Fatalf("the preset doesn't validate: %s", ps)
	}
	if g.block("approval").Kind != blockGate || len(g.out("implementer", "built")) != 2 {
		t.Fatalf("preset shape: %+v", g.Edges)
	}
	if d := g.downstream("implementer"); !d["tester"] || !d["join"] || !d["end"] || d["planner"] {
		t.Fatalf("downstream: %v", d)
	}
	if ps := g.preds("join"); len(ps) != 2 {
		t.Fatalf("join preds: %v", ps)
	}
	if ps := g.validate(map[string]bool{"other": true}); len(ps) == 0 || !strings.Contains(ps[0].Message, "isn't one this project") {
		t.Fatalf("an unknown model: %v", ps)
	}
}

func TestWorkflowValidateProblems(t *testing.T) {
	cases := []struct {
		name string
		edit func(g *wfGraph)
		want string
	}{
		{"cycle", func(g *wfGraph) { g.Edges[7].Back = false }, "makes a cycle"},
		{"unrouted", func(g *wfGraph) { g.Edges = g.Edges[:len(g.Edges)-1] }, "leads nowhere"},
		{"bad ref", func(g *wfGraph) { g.block("verifier").Instructions += " {{from.reviewer.nope}}" }, "has no output nope"},
		{"ref after", func(g *wfGraph) { g.block("planner").Instructions += " {{from.verifier.headline}}" }, "doesn't come before it"},
		{"loop cap", func(g *wfGraph) { g.Edges[7].Max = 11 }, "at most 10"},
		{"loop forward", func(g *wfGraph) {
			g.Edges = append(g.Edges, wfEdge{ID: "x", From: "planner", Outcome: "planned", To: "verifier", Back: true})
		}, "back to a block before it"},
		{"unreachable", func(g *wfGraph) {
			g.Blocks = append(g.Blocks, wfBlock{ID: "lost", Kind: blockAgent, Title: "Lost", Model: "m1", Instructions: "x", Workspace: "write",
				Outcomes: []wfOutcome{{ID: "ok"}}})
			g.Edges = append(g.Edges, wfEdge{ID: "x", From: "lost", Outcome: "ok", To: "end"})
		}, "can't be reached"},
		{"no outcome", func(g *wfGraph) { g.Edges[1].Outcome = "nope" }, "has no outcome"},
		{"two starts", func(g *wfGraph) { g.Blocks = append(g.Blocks, wfBlock{ID: "s2", Kind: blockStart, Title: "S"}) }, "exactly one start"},
		{"commit read-only", func(g *wfGraph) { g.block("tester").DoD = append(g.block("tester").DoD, "committed") }, "only a block that writes"},
		{"bad id", func(g *wfGraph) { g.block("end").ID = "End!" }, "block id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := presetGraph(t)
			c.edit(g)
			raw, _ := json.Marshal(g)
			g2, err := parseGraph(raw)
			if err != nil {
				t.Fatal(err)
			}
			if ps := problemsOf(g2); !strings.Contains(ps, c.want) {
				t.Fatalf("want %q, got %q", c.want, ps)
			}
		})
	}
}

func TestWorkflowParseDefaults(t *testing.T) {
	g, err := parseGraph([]byte(`{"blocks":[{"id":"s","kind":"start","outcomes":[{"id":"x"}]},{"id":"g","kind":"gate"},{"id":"j","kind":"join"},{"id":"a","kind":"agent"}],
		"edges":[{"from":"s","outcome":"start","to":"a"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if ids := g.block("s").outcomeIDs(); len(ids) != 1 || ids[0] != "start" {
		t.Fatalf("start outcomes: %v", ids)
	}
	if ids := g.block("g").outcomeIDs(); strings.Join(ids, ",") != "approve,changes" {
		t.Fatalf("gate outcomes: %v", ids)
	}
	if g.block("j").Join != "all" || g.block("a").Workspace != "write" || g.Edges[0].ID != "e1" {
		t.Fatalf("defaults: %+v", g)
	}
	if (wfEdge{}).loopCap() != defaultLoopCap || (wfEdge{Max: 5}).loopCap() != 5 {
		t.Fatal("loop cap")
	}
	if _, err := parseGraph([]byte(`{`)); err == nil {
		t.Fatal("bad JSON passed")
	}
}
