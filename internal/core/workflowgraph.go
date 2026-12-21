package core

// A workflow's graph: blocks and the edges between their outcomes. Any length, any shape: a
// block's role is only a preset of its fields. workflows.go runs it.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	blockStart = "start"
	blockAgent = "agent"
	blockGate  = "gate"
	blockJoin  = "join"
	blockEnd   = "end"
)

// defaultLoopCap: how many times a back-edge may be taken when its max isn't set.
const defaultLoopCap = 3

const maxLoopCap = 10

type wfGraph struct {
	Blocks []wfBlock `json:"blocks"`
	Edges  []wfEdge  `json:"edges"`
}

type wfOutcome struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	// Guard: what must hold for the block to choose it (structural, checked by Switchboard):
	// "tests_passed" (its last check after its last change passed), "outputs" (every required
	// slot filled), "" none
	Guard string `json:"guard,omitempty"`
}

type wfSlot struct {
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Kind     string `json:"kind,omitempty"` // text | list | file | tests
	Required bool   `json:"required,omitempty"`
}

type wfOutputs struct {
	Headline bool     `json:"headline"`
	Slots    []wfSlot `json:"slots,omitempty"`
}

type wfBlock struct {
	ID           string      `json:"id"`
	Kind         string      `json:"kind"`
	Title        string      `json:"title"`
	Role         string      `json:"role,omitempty"` // the preset it started from (planner, implementer…): a label only
	Model        string      `json:"model,omitempty"`
	Instructions string      `json:"instructions,omitempty"`
	Outcomes     []wfOutcome `json:"outcomes,omitempty"`
	DoD          []string    `json:"dod,omitempty"` // checks that must hold before its report is taken: headline, outputs, tests_passed, committed
	Outputs      wfOutputs   `json:"outputs"`
	Workspace    string      `json:"workspace,omitempty"` // write | read-only | none
	Tools        []string    `json:"tools,omitempty"`     // Switchboard's tools it may use (empty: the block default)
	Satisfies    []string    `json:"satisfies,omitempty"` // the rules or gates its pass stands for (shown, carried in its prompt)
	Join         string      `json:"join,omitempty"`      // a join's: all | any
	Prompt       string      `json:"prompt,omitempty"`    // a gate's question to the user
	Actions      []string    `json:"actions,omitempty"`   // an end's: pr, report
	X            float64     `json:"x"`
	Y            float64     `json:"y"`
}

type wfEdge struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	Outcome string `json:"outcome"`
	To      string `json:"to"`
	Back    bool   `json:"back,omitempty"` // a loop back: it starts a new generation
	Max     int    `json:"max,omitempty"`  // how many times it may be taken (back edges; 0: defaultLoopCap)
}

func (b *wfBlock) outcome(id string) *wfOutcome {
	for i := range b.Outcomes {
		if b.Outcomes[i].ID == id {
			return &b.Outcomes[i]
		}
	}
	return nil
}

func (b *wfBlock) outcomeIDs() []string {
	out := make([]string, len(b.Outcomes))
	for i, o := range b.Outcomes {
		out[i] = o.ID
	}
	return out
}

func (b *wfBlock) writes() bool {
	return b.Kind == blockAgent && (b.Workspace == "" || b.Workspace == "write")
}

func (g *wfGraph) block(id string) *wfBlock {
	for i := range g.Blocks {
		if g.Blocks[i].ID == id {
			return &g.Blocks[i]
		}
	}
	return nil
}

func (g *wfGraph) out(from, outcome string) []wfEdge {
	var es []wfEdge
	for _, e := range g.Edges {
		if e.From == from && e.Outcome == outcome {
			es = append(es, e)
		}
	}
	return es
}

// preds: the blocks with a forward edge into id.
func (g *wfGraph) preds(id string) []string {
	var ps []string
	for _, e := range g.Edges {
		if e.To == id && !e.Back && !slices.Contains(ps, e.From) {
			ps = append(ps, e.From)
		}
	}
	return ps
}

// downstream: id and every block forward edges reach from it.
func (g *wfGraph) downstream(id string) map[string]bool {
	seen := map[string]bool{id: true}
	stack := []string{id}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, e := range g.Edges {
			if e.From == cur && !e.Back && !seen[e.To] {
				seen[e.To] = true
				stack = append(stack, e.To)
			}
		}
	}
	return seen
}

func (g *wfGraph) start() *wfBlock {
	for i := range g.Blocks {
		if g.Blocks[i].Kind == blockStart {
			return &g.Blocks[i]
		}
	}
	return nil
}

var (
	wfIDRe  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	wfRefRe = regexp.MustCompile(`\{\{\s*from\.([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]+)\s*\}\}`)
)

var wfDoD = setOf("headline", "outputs", "tests_passed", "committed")
var wfGuards = setOf("", "tests_passed", "outputs")

// fixedOutcomes: the outcomes of the blocks whose outcomes aren't the author's.
var fixedOutcomes = map[string][]string{blockStart: {"start"}, blockJoin: {"done"}, blockEnd: nil}

// wfProblem is one thing wrong with a graph, at a block or an edge ("" the whole graph).
type wfProblem struct {
	Block   string `json:"block,omitempty"`
	Edge    string `json:"edge,omitempty"`
	Message string `json:"message"`
}

// parseGraph reads a graph and fills its defaults (fixed outcomes, a gate's approve/changes).
func parseGraph(raw []byte) (*wfGraph, error) {
	var g wfGraph
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, fmt.Errorf("the graph isn't valid JSON: %v", err)
	}
	for i := range g.Blocks {
		b := &g.Blocks[i]
		if ids, ok := fixedOutcomes[b.Kind]; ok {
			b.Outcomes = nil
			for _, id := range ids {
				b.Outcomes = append(b.Outcomes, wfOutcome{ID: id})
			}
		}
		if b.Kind == blockGate && len(b.Outcomes) == 0 {
			b.Outcomes = []wfOutcome{{ID: "approve", Label: "Approve"}, {ID: "changes", Label: "Ask for changes"}}
		}
		if b.Kind == blockJoin && b.Join == "" {
			b.Join = "all"
		}
		if b.Kind == blockAgent && b.Workspace == "" {
			b.Workspace = "write"
		}
	}
	for i := range g.Edges {
		if g.Edges[i].ID == "" {
			g.Edges[i].ID = fmt.Sprintf("e%d", i+1)
		}
	}
	return &g, nil
}

// validate lists what keeps g from running (none: it runs). models: the ids a block may name.
func (g *wfGraph) validate(models map[string]bool) []wfProblem {
	var ps []wfProblem
	add := func(block, edge, f string, a ...any) {
		ps = append(ps, wfProblem{Block: block, Edge: edge, Message: fmt.Sprintf(f, a...)})
	}
	ids := map[string]bool{}
	starts, ends := 0, 0
	for _, b := range g.Blocks {
		if !wfIDRe.MatchString(b.ID) {
			add(b.ID, "", "block id %q: lower-case letters, digits, - and _, starting with a letter", b.ID)
		}
		if ids[b.ID] {
			add(b.ID, "", "two blocks are called %q", b.ID)
		}
		ids[b.ID] = true
		if strings.TrimSpace(b.Title) == "" {
			add(b.ID, "", "give the block a title")
		}
		switch b.Kind {
		case blockStart:
			starts++
		case blockEnd:
			ends++
			for _, a := range b.Actions {
				if a != "pr" && a != "report" {
					add(b.ID, "", "an end's action is pr or report, not %q", a)
				}
			}
		case blockJoin:
			if b.Join != "all" && b.Join != "any" {
				add(b.ID, "", "a join waits for all or any, not %q", b.Join)
			}
		case blockGate:
			if strings.TrimSpace(b.Prompt) == "" {
				add(b.ID, "", "a gate needs the question it asks the user")
			}
		case blockAgent:
			if b.Model == "" {
				add(b.ID, "", "pick the block's model")
			} else if models != nil && !models[b.Model] {
				add(b.ID, "", "its model %q isn't one this project can run agents on", b.Model)
			}
			if strings.TrimSpace(b.Instructions) == "" {
				add(b.ID, "", "write the block's instructions")
			}
			if len(b.Outcomes) == 0 {
				add(b.ID, "", "give the block at least one outcome")
			}
			if b.Workspace != "write" && b.Workspace != "read-only" && b.Workspace != "none" {
				add(b.ID, "", "its workspace is write, read-only or none, not %q", b.Workspace)
			}
			for _, d := range b.DoD {
				if !wfDoD[d] {
					add(b.ID, "", "unknown done check %q (headline, outputs, tests_passed, committed)", d)
				}
				if d == "committed" && b.Workspace != "write" {
					add(b.ID, "", "only a block that writes can be required to commit")
				}
			}
			slots := map[string]bool{}
			for _, s := range b.Outputs.Slots {
				if !wfIDRe.MatchString(s.ID) || slots[s.ID] {
					add(b.ID, "", "output %q: a unique id of lower-case letters, digits, - and _", s.ID)
				}
				slots[s.ID] = true
			}
		default:
			add(b.ID, "", "unknown block kind %q", b.Kind)
		}
		outs := map[string]bool{}
		for _, o := range b.Outcomes {
			if !wfIDRe.MatchString(o.ID) || outs[o.ID] {
				add(b.ID, "", "outcome %q: a unique id of lower-case letters, digits, - and _", o.ID)
			}
			if !wfGuards[o.Guard] {
				add(b.ID, "", "outcome %s: unknown guard %q (tests_passed, outputs)", o.ID, o.Guard)
			}
			outs[o.ID] = true
		}
	}
	if starts != 1 {
		add("", "", "a workflow has exactly one start (it has %d)", starts)
	}
	if ends == 0 {
		add("", "", "a workflow needs an end")
	}
	for _, e := range g.Edges {
		from, to := g.block(e.From), g.block(e.To)
		if from == nil || to == nil {
			add("", e.ID, "edge %s joins a block that isn't there", e.ID)
			continue
		}
		if from.outcome(e.Outcome) == nil {
			add(from.ID, e.ID, "%s has no outcome %q", from.ID, e.Outcome)
		}
		if to.Kind == blockStart {
			add(to.ID, e.ID, "nothing leads back into the start")
		}
		if e.Back {
			if to.Kind != blockAgent && to.Kind != blockGate {
				add(to.ID, e.ID, "a loop goes back to an agent or a gate")
			}
			if e.Max < 0 || e.Max > maxLoopCap {
				add(from.ID, e.ID, "a loop runs at most %d times", maxLoopCap)
			}
		}
	}
	for _, b := range g.Blocks {
		if b.Kind == blockEnd {
			continue
		}
		for _, o := range b.Outcomes {
			if len(g.out(b.ID, o.ID)) == 0 {
				add(b.ID, "", "outcome %s of %s leads nowhere: connect it", o.ID, b.ID)
			}
		}
	}
	if len(ps) > 0 {
		return ps
	}
	// forward edges make no cycle (a loop is a back edge, capped)
	state := map[string]int{}
	var visit func(id string) bool
	visit = func(id string) bool {
		state[id] = 1
		for _, e := range g.Edges {
			if e.From != id || e.Back {
				continue
			}
			if state[e.To] == 1 || state[e.To] == 0 && !visit(e.To) {
				if state[e.To] == 1 {
					add(e.To, e.ID, "this edge makes a cycle: mark the edge that goes back as a loop")
				}
				return false
			}
		}
		state[id] = 2
		return true
	}
	st := g.start()
	visit(st.ID)
	reach := g.downstream(st.ID)
	for _, b := range g.Blocks {
		if !reach[b.ID] {
			add(b.ID, "", "%s can't be reached from the start", b.ID)
		}
	}
	// an edge back must go to a block before it
	for _, e := range g.Edges {
		if e.Back && !g.downstream(e.To)[e.From] {
			add(e.From, e.ID, "a loop goes back to a block before it")
		}
	}
	// {{from.<block>.<slot>}}: a block before it, a slot it declares (or headline)
	for _, b := range g.Blocks {
		for _, m := range wfRefRe.FindAllStringSubmatch(b.Instructions, -1) {
			src := g.block(m[1])
			if src == nil {
				add(b.ID, "", "{{from.%s.%s}}: there's no block %s", m[1], m[2], m[1])
				continue
			}
			if !g.downstream(src.ID)[b.ID] {
				add(b.ID, "", "{{from.%s.%s}}: %s doesn't come before it", m[1], m[2], m[1])
			}
			if m[2] != "headline" && m[2] != "summary" && !slices.ContainsFunc(src.Outputs.Slots, func(s wfSlot) bool { return s.ID == m[2] }) {
				add(b.ID, "", "{{from.%s.%s}}: %s has no output %s", m[1], m[2], m[1], m[2])
			}
		}
	}
	return ps
}

// loopCap: how many times e may be taken.
func (e wfEdge) loopCap() int {
	if e.Max > 0 {
		return e.Max
	}
	return defaultLoopCap
}

// featureDevPreset: the starter workflow (the only preset): plan, approve, build and test in
// a loop, review alongside, verify, then a pull request and a report.
func featureDevPreset(planner, builder, reviewer string) json.RawMessage {
	g := wfGraph{
		Blocks: []wfBlock{
			{ID: "start", Kind: blockStart, Title: "Start", X: 40, Y: 200},
			{ID: "planner", Kind: blockAgent, Title: "Planner", Role: "planner", Model: planner, Workspace: "read-only",
				Instructions: "Read the code the task touches and write a plan: the files to change, the steps in order, the risks, and how to verify it. Don't change any file.",
				Outcomes:     []wfOutcome{{ID: "planned", Label: "Plan ready"}},
				DoD:          []string{"headline", "outputs"},
				Outputs:      wfOutputs{Headline: true, Slots: []wfSlot{{ID: "plan", Label: "Plan", Kind: "text", Required: true}}},
				X:            220, Y: 200},
			{ID: "approval", Kind: blockGate, Title: "Approve the plan", Prompt: "Approve the plan, or ask for changes (your note goes back to the planner).",
				Outcomes: []wfOutcome{{ID: "approve", Label: "Approve"}, {ID: "changes", Label: "Ask for changes"}}, X: 400, Y: 200},
			{ID: "implementer", Kind: blockAgent, Title: "Implementer", Role: "implementer", Model: builder, Workspace: "write",
				Instructions: "Implement the approved plan, commit as you go, and run the tests that cover your change.\n\nThe plan:\n{{from.planner.plan}}",
				Outcomes:     []wfOutcome{{ID: "built", Label: "Built", Guard: "tests_passed"}},
				DoD:          []string{"headline", "committed", "tests_passed"},
				Outputs:      wfOutputs{Headline: true, Slots: []wfSlot{{ID: "changes", Label: "Changes", Kind: "list", Required: true}}},
				X:            580, Y: 200},
			{ID: "tester", Kind: blockAgent, Title: "Tester", Role: "tester", Model: builder, Workspace: "read-only",
				Instructions: "Test what the implementer built: run the suite, exercise the change end to end, and try the edge cases. Report pass if it holds, or changes with the issues found.\n\nWhat changed:\n{{from.implementer.changes}}",
				Outcomes:     []wfOutcome{{ID: "pass", Label: "Pass", Guard: "tests_passed"}, {ID: "changes", Label: "Needs changes"}},
				DoD:          []string{"headline", "outputs"},
				Outputs:      wfOutputs{Headline: true, Slots: []wfSlot{{ID: "tests", Label: "Tests run", Kind: "tests", Required: true}}},
				X:            760, Y: 120},
			{ID: "reviewer", Kind: blockAgent, Title: "Reviewer", Role: "reviewer", Model: reviewer, Workspace: "read-only",
				Instructions: "Review the change against the whole codebase (load the code-review skill): bugs, security, affected callers. List the findings.\n\nThe plan:\n{{from.planner.plan}}",
				Outcomes:     []wfOutcome{{ID: "reviewed", Label: "Reviewed"}},
				DoD:          []string{"headline", "outputs"},
				Outputs:      wfOutputs{Headline: true, Slots: []wfSlot{{ID: "findings", Label: "Findings", Kind: "list", Required: true}}},
				X:            760, Y: 280},
			{ID: "join", Kind: blockJoin, Title: "Join", Join: "all", X: 940, Y: 200},
			{ID: "verifier", Kind: blockAgent, Title: "Verifier", Role: "verifier", Model: reviewer, Workspace: "write",
				Instructions: "Fix the review's findings that hold, run the checks again, and confirm the task is done end to end.\n\nFindings:\n{{from.reviewer.findings}}",
				Outcomes:     []wfOutcome{{ID: "verified", Label: "Verified", Guard: "tests_passed"}},
				DoD:          []string{"headline", "tests_passed"},
				Outputs:      wfOutputs{Headline: true},
				X:            1120, Y: 200},
			{ID: "end", Kind: blockEnd, Title: "Pull request + report", Actions: []string{"pr", "report"}, X: 1300, Y: 200},
		},
		Edges: []wfEdge{
			{ID: "e1", From: "start", Outcome: "start", To: "planner"},
			{ID: "e2", From: "planner", Outcome: "planned", To: "approval"},
			{ID: "e3", From: "approval", Outcome: "approve", To: "implementer"},
			{ID: "e4", From: "approval", Outcome: "changes", To: "planner", Back: true, Max: 3},
			{ID: "e5", From: "implementer", Outcome: "built", To: "tester"},
			{ID: "e6", From: "implementer", Outcome: "built", To: "reviewer"},
			{ID: "e7", From: "tester", Outcome: "pass", To: "join"},
			{ID: "e8", From: "tester", Outcome: "changes", To: "implementer", Back: true, Max: 3},
			{ID: "e9", From: "reviewer", Outcome: "reviewed", To: "join"},
			{ID: "e10", From: "join", Outcome: "done", To: "verifier"},
			{ID: "e11", From: "verifier", Outcome: "verified", To: "end"},
		},
	}
	b, _ := json.Marshal(g)
	return b
}
