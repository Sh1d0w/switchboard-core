package core

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// wfHarness: an engine whose blocks' guests are stood in for (wfSeam): a launched pass is
// recorded with its prompt, and the test reports for it.
type wfHarness struct {
	t     *testing.T
	e     *Engine
	model string
	p     *store.Project
	mu    sync.Mutex
	runs  []store.WorkflowStep
	texts map[string]string
}

func newWfHarness(t *testing.T) *wfHarness {
	e := newTestEngine(t)
	h := &wfHarness{t: t, e: e, texts: map[string]string{}}
	pv, err := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SyncModels(pv.ID, []string{"m"}, nil)
	h.model = pv.ID + "/m"
	if err := e.st.UpdateModelTest(h.model, func(*store.Caps) {}); err != nil {
		t.Fatal(err)
	}
	h.p = &store.Project{Name: "p", DefaultModel: h.model}
	if err := e.st.CreateProject(h.p); err != nil {
		t.Fatal(err)
	}
	e.wfSeam = func(s *store.WorkflowStep, prompt string) {
		h.mu.Lock()
		h.runs = append(h.runs, *s)
		h.texts[s.ID] = prompt
		h.mu.Unlock()
	}
	return h
}

func (h *wfHarness) workflow(graph json.RawMessage) *store.Workflow {
	h.t.Helper()
	w := &store.Workflow{ProjectID: h.p.ID, Name: "Feature dev", Graph: graph}
	if err := h.e.st.SaveWorkflow(w, 0); err != nil {
		h.t.Fatal(err)
	}
	return w
}

func (h *wfHarness) start(graph json.RawMessage) *store.WorkflowRun {
	h.t.Helper()
	r, err := h.e.StartWorkflowRun(h.workflow(graph).ID, "Add a dark mode toggle", "", "user")
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

// launched waits for the nth launch (counting from 1) of block and returns its step.
func (h *wfHarness) launched(block string, nth int) store.WorkflowStep {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := 0
		for _, s := range h.runs {
			if s.BlockID == block {
				if n++; n == nth {
					h.mu.Unlock()
					return s
				}
			}
		}
		h.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("%s wasn't launched %d time(s); launched: %v", block, nth, h.blocks())
	return store.WorkflowStep{}
}

func (h *wfHarness) blocks() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, s := range h.runs {
		out = append(out, s.BlockID)
	}
	return out
}

func (h *wfHarness) prompt(s store.WorkflowStep) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.texts[s.ID]
}

func (h *wfHarness) report(s store.WorkflowStep, outcome string, outputs map[string]string, chk wfChecks, issues ...string) (string, error) {
	h.t.Helper()
	return h.e.blockReported(s.RunID, s.ID, wfReport{Outcome: outcome, Headline: s.BlockID + " " + outcome, Result: "full report of " + s.BlockID,
		Outputs: outputs, Issues: issues}, chk)
}

func (h *wfHarness) ok(s store.WorkflowStep, outcome string, outputs map[string]string, issues ...string) {
	h.t.Helper()
	if _, err := h.report(s, outcome, outputs, wfChecks{passed: true}, issues...); err != nil {
		h.t.Fatalf("%s %s refused: %v", s.BlockID, outcome, err)
	}
}

func (h *wfHarness) question(runID, block string) store.WorkflowQuestion {
	h.t.Helper()
	qs, err := h.e.st.WorkflowQuestions(runID, true)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, q := range qs {
		if q.BlockID == block {
			return q
		}
	}
	h.t.Fatalf("no open question for %s: %+v", block, qs)
	return store.WorkflowQuestion{}
}

func (h *wfHarness) answer(q store.WorkflowQuestion, answer, note string) {
	h.t.Helper()
	if err := h.e.AnswerWorkflowQuestion(q.ID, answer, note, "user"); err != nil {
		h.t.Fatal(err)
	}
}

func (h *wfHarness) run(id string) *store.WorkflowRun {
	h.t.Helper()
	r, err := h.e.st.WorkflowRun(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

func (h *wfHarness) waitStatus(id, status string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.run(id).Status == status {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("run %s is %s, not %s", id, h.run(id).Status, status)
}

func (h *wfHarness) stepOf(id string) *store.WorkflowStep {
	h.t.Helper()
	s, err := h.e.st.WorkflowStep(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// throughGate runs the preset to its implementer's first pass.
func (h *wfHarness) throughGate() (*store.WorkflowRun, store.WorkflowStep) {
	r := h.start(featureDevPreset(h.model, h.model, h.model))
	pl := h.launched("planner", 1)
	h.ok(pl, "planned", map[string]string{"plan": "1. add the toggle 2. test it"})
	h.waitStatus(r.ID, "needs_you")
	h.answer(h.question(r.ID, "approval"), "approve", "")
	im := h.launched("implementer", 1)
	if p := h.prompt(im); !strings.Contains(p, "1. add the toggle 2. test it") || !strings.Contains(p, "run's writer") {
		h.t.Fatalf("the implementer's prompt lacks the plan or its rights:\n%s", p)
	}
	return r, im
}

func TestWorkflowRunToTheEnd(t *testing.T) {
	h := newWfHarness(t)
	r, im := h.throughGate()
	h.ok(im, "built", map[string]string{"changes": "theme.go"})
	te, rv := h.launched("tester", 1), h.launched("reviewer", 1)
	if !strings.Contains(h.prompt(te), "theme.go") || !strings.Contains(h.prompt(rv), "Read-only") {
		t.Fatalf("prompts: %s\n---\n%s", h.prompt(te), h.prompt(rv))
	}
	h.ok(te, "pass", map[string]string{"tests": "go test ./... ok"})
	if got := h.blocks(); strings.Contains(strings.Join(got, ","), "verifier") {
		t.Fatalf("the join went on with one branch of two: %v", got)
	}
	h.ok(rv, "reviewed", map[string]string{"findings": "none"})
	ve := h.launched("verifier", 1)
	if !strings.Contains(h.prompt(ve), "Findings:\nnone") {
		t.Fatalf("verifier prompt: %s", h.prompt(ve))
	}
	h.ok(ve, "verified", nil)
	h.waitStatus(r.ID, "done")
	steps, _ := h.e.st.WorkflowSteps(r.ID)
	end := steps[len(steps)-1]
	if end.BlockID != "end" || !strings.Contains(end.Summary, "**Verifier** (pass 1, verified)") {
		t.Fatalf("end step: %+v", end)
	}
}

func TestWorkflowLoopBack(t *testing.T) {
	h := newWfHarness(t)
	r, im := h.throughGate()
	h.ok(im, "built", map[string]string{"changes": "theme.go"})
	te, rv := h.launched("tester", 1), h.launched("reviewer", 1)
	h.ok(te, "changes", map[string]string{"tests": "toggle test fails"}, "the toggle doesn't persist")
	im2 := h.launched("implementer", 2)
	if im2.Pass != 2 || im2.Generation != 1 {
		t.Fatalf("second pass: %+v", im2)
	}
	if p := h.prompt(im2); !strings.Contains(p, "the toggle doesn't persist") || !strings.Contains(p, "What your last pass reported: implementer built") {
		t.Fatalf("its prompt lacks the feedback:\n%s", p)
	}
	if s := h.stepOf(rv.ID); s.Status != "cancelled" {
		t.Fatalf("the reviewer of the outdated generation: %+v", s)
	}
	if s := h.stepOf(im.ID); s.StaleBy != te.ID {
		t.Fatalf("the first build isn't outdated: %+v", s)
	}
	if out, err := h.report(rv, "reviewed", map[string]string{"findings": "late"}, wfChecks{passed: true}); err != nil || !strings.Contains(out, "isn't waited on") {
		t.Fatalf("a cancelled pass's late report: %q %v", out, err)
	}
	// back two more times: the cap (3), then the user is asked
	cur := im2
	for i := 2; i <= 4; i++ {
		h.ok(cur, "built", map[string]string{"changes": "theme.go"})
		h.ok(h.launched("tester", i), "changes", map[string]string{"tests": "fails"}, "still broken")
		if i < 4 {
			cur = h.launched("implementer", i+1)
		}
	}
	h.waitStatus(r.ID, "needs_you")
	q := h.question(r.ID, "tester")
	if !strings.Contains(q.Prompt, "3 times") {
		t.Fatalf("cap question: %+v", q)
	}
	h.answer(q, "one_more", "try storing it in localStorage")
	im5 := h.launched("implementer", 5)
	if !strings.Contains(h.prompt(im5), "try storing it in localStorage") {
		t.Fatalf("the user's note didn't reach the pass:\n%s", h.prompt(im5))
	}
	h.waitStatus(r.ID, "running")
}

func TestWorkflowGateChanges(t *testing.T) {
	h := newWfHarness(t)
	r := h.start(featureDevPreset(h.model, h.model, h.model))
	h.ok(h.launched("planner", 1), "planned", map[string]string{"plan": "v1"})
	h.waitStatus(r.ID, "needs_you")
	q := h.question(r.ID, "approval")
	if !strings.Contains(q.Prompt, "planner planned") {
		t.Fatalf("the gate doesn't show what it approves: %q", q.Prompt)
	}
	if err := h.e.AnswerWorkflowQuestion(q.ID, "maybe", "", "user"); err == nil {
		t.Fatal("an answer that isn't an option was taken")
	}
	h.answer(q, "changes", "split it in two steps")
	p2 := h.launched("planner", 2)
	if !strings.Contains(h.prompt(p2), "The user's note: split it in two steps") {
		t.Fatalf("the planner's second pass lacks the note:\n%s", h.prompt(p2))
	}
	if err := h.e.AnswerWorkflowQuestion(q.ID, "approve", "", "user"); err == nil {
		t.Fatal("a question was answered twice")
	}
}

func TestWorkflowRefusals(t *testing.T) {
	h := newWfHarness(t)
	r, im := h.throughGate()
	if _, err := h.report(im, "shipped", nil, wfChecks{passed: true}); err == nil || !strings.Contains(err.Error(), "built") {
		t.Fatalf("an unknown outcome: %v", err)
	}
	for i := 1; i <= 2; i++ {
		_, err := h.report(im, "built", nil, wfChecks{passed: false, dirty: true})
		if err == nil || !strings.Contains(err.Error(), "output `changes`") || !strings.Contains(err.Error(), "a check that passed") || !strings.Contains(err.Error(), "committed") {
			t.Fatalf("refusal %d: %v", i, err)
		}
	}
	out, err := h.report(im, "built", map[string]string{"changes": "x"}, wfChecks{passed: false})
	if err != nil || !strings.Contains(out, "asked the user") {
		t.Fatalf("the third refusal: %q %v", out, err)
	}
	h.waitStatus(r.ID, "needs_you")
	if s := h.stepOf(im.ID); s.Status != "needs_you" || s.Refusals != 3 {
		t.Fatalf("step: %+v", s)
	}
	h.answer(h.question(r.ID, "implementer"), "retry", "run the unit tests first")
	im2 := h.launched("implementer", 2)
	if !strings.Contains(h.prompt(im2), "run the unit tests first") {
		t.Fatalf("retry prompt:\n%s", h.prompt(im2))
	}
	// twice an outcome it doesn't have: the user is asked
	_, _ = h.report(im2, "nope", nil, wfChecks{})
	if out, _ := h.report(im2, "nope", nil, wfChecks{}); !strings.Contains(out, "asked the user") {
		t.Fatalf("second bad outcome: %q", out)
	}
	h.answer(h.question(r.ID, "implementer"), "stop", "")
	h.waitStatus(r.ID, "cancelled")
}

// a graph of two writers side by side, and a read-only block beside them.
func parallelGraph(model, join string) json.RawMessage {
	agent := func(id, ws string) wfBlock {
		return wfBlock{ID: id, Kind: blockAgent, Title: strings.ToUpper(id[:1]) + id[1:], Model: model, Instructions: "do " + id, Workspace: ws,
			Outcomes: []wfOutcome{{ID: "ok"}}}
	}
	g := wfGraph{Blocks: []wfBlock{{ID: "start", Kind: blockStart, Title: "Start"}, agent("a", "write"), agent("b", "write"), agent("c", "read-only"),
		{ID: "j", Kind: blockJoin, Title: "Join", Join: join}, {ID: "end", Kind: blockEnd, Title: "End", Actions: []string{"report"}}},
		Edges: []wfEdge{{From: "start", Outcome: "start", To: "a"}, {From: "start", Outcome: "start", To: "b"}, {From: "start", Outcome: "start", To: "c"},
			{From: "a", Outcome: "ok", To: "j"}, {From: "b", Outcome: "ok", To: "j"}, {From: "c", Outcome: "ok", To: "j"}, {From: "j", Outcome: "done", To: "end"}}}
	b, _ := json.Marshal(g)
	return b
}

func TestWorkflowSingleWriter(t *testing.T) {
	h := newWfHarness(t)
	r := h.start(parallelGraph(h.model, "all"))
	a, c := h.launched("a", 1), h.launched("c", 1)
	steps, _ := h.e.st.WorkflowSteps(r.ID)
	for _, s := range steps {
		if s.BlockID == "b" && s.Status != "waiting" {
			t.Fatalf("two writers ran at once: %+v", s)
		}
	}
	h.ok(c, "ok", nil)
	h.ok(a, "ok", nil)
	h.ok(h.launched("b", 1), "ok", nil)
	h.waitStatus(r.ID, "done")
}

func TestWorkflowJoinAny(t *testing.T) {
	h := newWfHarness(t)
	r := h.start(parallelGraph(h.model, "any"))
	a, c := h.launched("a", 1), h.launched("c", 1)
	h.ok(c, "ok", nil)
	h.waitStatus(r.ID, "done")
	if s := h.stepOf(a.ID); s.Status != "cancelled" {
		t.Fatalf("the losing branch still runs: %+v", s)
	}
	steps, _ := h.e.st.WorkflowSteps(r.ID)
	for _, s := range steps {
		if s.BlockID == "b" && s.Status != "cancelled" {
			t.Fatalf("the waiting writer wasn't cancelled: %+v", s)
		}
	}
}

func TestWorkflowRestoreMidJoin(t *testing.T) {
	h := newWfHarness(t)
	r, im := h.throughGate()
	h.ok(im, "built", map[string]string{"changes": "theme.go"})
	te, rv := h.launched("tester", 1), h.launched("reviewer", 1)
	h.ok(te, "pass", map[string]string{"tests": "ok"})
	// the server restarts: the reviewer's chat is gone
	s := h.stepOf(rv.ID)
	s.ThreadID = "t-gone"
	if err := h.e.st.PutWorkflowStep(s); err != nil {
		t.Fatal(err)
	}
	h.e.restoreWorkflowRuns()
	h.waitStatus(r.ID, "needs_you")
	h.answer(h.question(r.ID, "reviewer"), "retry", "")
	h.ok(h.launched("reviewer", 2), "reviewed", map[string]string{"findings": "none"})
	h.ok(h.launched("verifier", 1), "verified", nil)
	h.waitStatus(r.ID, "done")
}

func TestWorkflowCancel(t *testing.T) {
	h := newWfHarness(t)
	r := h.start(featureDevPreset(h.model, h.model, h.model))
	pl := h.launched("planner", 1)
	if err := h.e.CancelWorkflowRun(r.ID, "user"); err != nil {
		t.Fatal(err)
	}
	if got := h.run(r.ID); got.Status != "cancelled" || h.stepOf(pl.ID).Status != "cancelled" {
		t.Fatalf("after cancel: %+v", got)
	}
	if _, err := h.e.StartWorkflowRun(r.WorkflowID, " ", "", "user"); err == nil {
		t.Fatal("a run without a task started")
	}
}

func TestWorkflowServicesHandoff(t *testing.T) {
	h := newWfHarness(t)
	r, im := h.throughGate()
	host, err := h.e.st.Thread(r.HostThread)
	if err != nil || !h.e.runWorking(host) {
		t.Fatalf("a working run's host isn't kept: %v", err)
	}
	if p := h.prompt(im); !strings.Contains(p, "## The run's services\n\nNone reported yet.") || !strings.Contains(p, "named volumes") {
		t.Fatalf("implementer prompt lacks the services section:\n%s", p)
	}
	stack := "compose project `app` (compose.yaml): db on :5432 (volume app_pgdata, seeded by `make seed`), web on http://localhost:8080"
	if _, err := h.e.blockReported(im.RunID, im.ID, wfReport{Outcome: "built", Headline: "built", Result: "r",
		Outputs: map[string]string{"changes": "theme.go"}, Services: stack}, wfChecks{passed: true}); err != nil {
		t.Fatal(err)
	}
	te, rv := h.launched("tester", 1), h.launched("reviewer", 1)
	for _, s := range []store.WorkflowStep{te, rv} {
		if p := h.prompt(s); !strings.Contains(p, "As Implementer, pass 1 left them:\n\n"+stack) {
			t.Fatalf("%s's prompt lacks the stack:\n%s", s.BlockID, p)
		}
	}
	h.ok(te, "pass", map[string]string{"tests": "ok"})
	if _, err := h.e.blockReported(rv.RunID, rv.ID, wfReport{Outcome: "reviewed", Headline: "h", Result: "r",
		Outputs: map[string]string{"findings": "none"}, Services: "none"}, wfChecks{passed: true}); err != nil {
		t.Fatal(err)
	}
	if p := h.prompt(h.launched("verifier", 1)); !strings.Contains(p, "None reported yet.") {
		t.Fatalf("a stack taken down still shows:\n%s", p)
	}
	h.e.CancelWorkflowRun(r.ID, "user")
	h.waitStatus(r.ID, "cancelled")
	if host, _ = h.e.st.Thread(r.HostThread); h.e.runWorking(host) {
		t.Fatal("an ended run still keeps its host")
	}
}

func TestWorkflowBlockResources(t *testing.T) {
	h := newWfHarness(t)
	h.p.Browser, h.p.Android = "on", "on"
	if err := h.e.st.UpdateProject(h.p); err != nil {
		t.Fatal(err)
	}
	r := h.start(featureDevPreset(h.model, h.model, h.model))
	host, _ := h.e.st.Thread(r.HostThread)
	block := &store.Thread{ID: store.NewID("t"), ProjectID: h.p.ID, ParentID: host.ID, Kind: "sub", Role: "consult", Consult: consultHandover, ModelID: h.model}
	if err := h.e.st.CreateThread(block); err != nil {
		t.Fatal(err)
	}
	plain := &store.Thread{ID: store.NewID("t"), ProjectID: h.p.ID, ParentID: host.ID, Kind: "sub", Role: "consult", Consult: consultHandover, ModelID: h.model}
	if err := h.e.st.CreateThread(plain); err != nil {
		t.Fatal(err)
	}
	h.e.updateConsult(block.ID, func(c *consultRecord) { c.Asker, c.Initiator = host.ID, workflowInitiator })
	h.e.updateConsult(plain.ID, func(c *consultRecord) { c.Asker = host.ID })
	if h.e.resourceChat(block).ID != host.ID || h.e.resourceChat(plain).ID != plain.ID {
		t.Fatal("a block's resources aren't its run's")
	}
	for _, tool := range []string{"browser_start", "device_start"} {
		if !hasTool(h.e, block, tool) || hasTool(h.e, plain, tool) {
			t.Fatalf("%s: block %v, plain consult %v", tool, hasTool(h.e, block, tool), hasTool(h.e, plain, tool))
		}
	}
	if !strings.Contains(h.e.browserPreamble(h.p, block), "- Browser:") || !strings.Contains(h.e.dockerPreamble(h.p, block), "- Docker:") {
		t.Fatal("a block's instructions don't name its browser and Docker")
	}
	if h.e.dockerPreamble(h.p, plain) != "" {
		t.Fatal("a plain consult got Docker's line")
	}
}
