package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// consultSetup: mentionSetup's accounts, a coordinator and an agent of it (on Sonnet).
func consultSetup(t *testing.T) (e *Engine, opus string, lead, agent *store.Thread) {
	t.Helper()
	e, work, _, p := mentionSetup(t)
	lead = &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(lead)
	agent = &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Role: "dev", ModelID: p.DefaultModel, Branch: "sb/dev", Status: "idle"}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	return e, work.ID + "/claude-opus-5-5", lead, agent
}

func askAt(t *testing.T, e *Engine, asker *store.Thread, model string) (*store.Thread, error) {
	t.Helper()
	before, _ := e.st.Children(asker.ID)
	err := e.PostUserMessageWith(asker.ID, "look at the flaky test with @Claude Opus 5.5", store.Grant{}, nil,
		[]Mention{{ModelID: model, Text: "@Claude Opus 5.5"}})
	if err != nil {
		return nil, err
	}
	kids, _ := e.st.Children(asker.ID)
	for i := range kids {
		if isConsult(&kids[i]) && !containsThread(before, kids[i].ID) {
			return &kids[i], nil
		}
	}
	t.Fatalf("no consult asked in %s", asker.ID)
	return nil, nil
}

func containsThread(ts []store.Thread, id string) bool {
	for _, t := range ts {
		if t.ID == id {
			return true
		}
	}
	return false
}

func consultToolNames(e *Engine, t *store.Thread) map[string]bool {
	out := map[string]bool{}
	for _, d := range e.toolsFor(t) {
		out[d.Name] = true
	}
	return out
}

// @model in an agent's chat asks a consult agent: the chat keeps its model, the user's message
// reaches it with the request to hand over, and the consult starts with the handover (once).
func TestConsultAskedInAnAgentChat(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if cur, _ := e.st.Thread(agent.ID); cur.ModelID != agent.ModelID {
		t.Errorf("the agent's model changed: %s", cur.ModelID)
	}
	if c.Kind != "sub" || c.Role != "consult" || c.Consult != consultHandover || c.ModelID != opus || c.Branch != "" { // (no branch of its own: it works on the asker's)
		t.Errorf("consult: %+v", c)
	}
	body := userMail(t, e, agent.ID)
	if !strings.Contains(body, `[consult agent on model "Claude Opus 5.5"`) || !strings.Contains(body, "switchboard_hand_over with consult `"+c.ID+"`") {
		t.Errorf("the agent's mail:\n%s", body)
	}
	if !strings.Contains(body, "the target the user asked it to work on") { // (a review's target: the handover names it)
		t.Errorf("the agent's mail doesn't ask for the review's target:\n%s", body)
	}
	if rec := e.consultRec(c.ID); rec.Asker != agent.ID || !strings.Contains(rec.Task, "flaky test") {
		t.Errorf("record: %+v", rec)
	}

	// its tools: no starting agents, timers, pull requests or done; the asker's: hand over, acknowledge
	ct, at := consultToolNames(e, c), consultToolNames(e, agent)
	for _, n := range []string{"spawn_agent", "set_timer", "open_pull_request", "push_branch", "mark_done", "accept"} {
		if ct[n] {
			t.Errorf("a consult has %s", n)
		}
	}
	if !ct["report"] || !at["hand_over"] || !at["ack_consult"] {
		t.Errorf("tools: consult report %v, asker hand_over %v ack_consult %v", ct["report"], at["hand_over"], at["ack_consult"])
	}
	for _, d := range allTools { // (the handover asks for a review's target: the consult reads far beyond what is pasted)
		if d.Name != "hand_over" {
			continue
		}
		props, _ := d.InputSchema["properties"].(map[string]any)
		sum, _ := props["summary"].(map[string]any)
		desc, _ := sum["description"].(string)
		if !strings.Contains(desc, "name its target") {
			t.Errorf("hand_over's summary doesn't ask for the target: %q", desc)
		}
	}
	pr, _ := e.st.Project(c.ProjectID)
	p := e.renderPreamble(pr, c, &store.Model{})
	if !strings.Contains(p, "## Your role: consult agent") || strings.Contains(p, "## Your role: agent") {
		t.Errorf("its preamble isn't the consult's")
	}
	if !strings.Contains(p, "Reviewing a change?") || !strings.Contains(p, "code-review` skill") { // (a review consult loads the skill and goes wide)
		t.Errorf("its preamble lacks the review guidance")
	}
	if !strings.Contains(p, appMapHeading) { // (the user asked it: it may answer their questions about the app)
		t.Errorf("a consult the user asked lost the app map")
	}

	call := func(th *store.Thread, name, args string) (string, error) {
		return e.callTool(context.Background(), nil, th, name, json.RawMessage(args))
	}
	if _, err := call(agent, "hand_over", `{"consult":"`+c.ID+`","summary":""}`); err == nil {
		t.Error("an empty summary was taken")
	}
	out, err := call(agent, "hand_over", `{"consult":"`+c.ID+`","summary":"TestFoo fails one run in five; suspect the cache in cache.go:40"}`)
	if err != nil || !strings.Contains(out, "Handed over") {
		t.Fatalf("hand_over: %q %v", out, err)
	}
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultWorking {
		t.Errorf("after the handover: %q", cur.Consult)
	}
	ms, _ := e.st.TakeMail(c.ID, 10, false)
	if len(ms) != 1 || ms[0].Kind != "task" || !strings.Contains(ms[0].Body, "cache.go:40") || !strings.Contains(ms[0].Body, "flaky test") {
		t.Errorf("its task: %+v", ms)
	}
	if len(ms) == 1 && !strings.Contains(ms[0].Body, "read across the codebase rather than working from the handover alone") {
		t.Errorf("its task doesn't point at the full checkout: %+v", ms)
	}
	if _, err := call(agent, "hand_over", `{"consult":"`+c.ID+`","summary":"again"}`); err == nil {
		t.Error("a second handover was taken")
	}
}

// Levels: coordinator, agent, consult; a consult's consult from an agent's is the fourth and is
// refused. A plain chat asks one too (D1); the coordinator's @ still names a model for an agent.
func TestConsultLevels(t *testing.T) {
	e, opus, lead, agent := consultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if e.level(c) != 3 {
		t.Errorf("level %d", e.level(c))
	}
	if err := e.PostUserMessageWith(c.ID, "and ask @Claude Sonnet 5.5", store.Grant{}, nil, []Mention{{ModelID: agent.ModelID, Text: "@Claude Sonnet 5.5"}}); err == nil || !strings.Contains(err.Error(), "at most 3 levels") {
		t.Errorf("a fourth level: %v", err)
	}
	if h, err := e.hostOf(c); err != nil || h.ID != agent.ID {
		t.Errorf("host %v %v", h, err)
	}

	plain := &store.Thread{ProjectID: lead.ProjectID, Kind: "chat", ModelID: lead.ModelID}
	_ = e.st.CreateThread(plain)
	pc, err := askAt(t, e, plain, opus)
	if err != nil {
		t.Fatal(err)
	}
	if e.level(pc) != 2 {
		t.Errorf("a plain chat's consult: level %d", e.level(pc))
	}

	kids, _ := e.st.Children(lead.ID)
	_ = e.PostUserMessageWith(lead.ID, "fix it with @Claude Opus 5.5", store.Grant{}, nil, []Mention{{ModelID: opus, Text: "@Claude Opus 5.5"}})
	after, _ := e.st.Children(lead.ID)
	if len(after) != len(kids) {
		t.Errorf("the coordinator's @ asked a consult")
	}
	// consults don't count as active agents (D11): only the agent does
	for _, id := range []string{c.ID, pc.ID} {
		_ = e.st.SetThreadField(id, "status", "working")
	}
	if n, err := e.activeAgents(lead.ProjectID); err != nil || n > 1 {
		t.Errorf("active agents: %d %v", n, err)
	}
}

// Its report reaches the asker, which must acknowledge it before it reports itself; ended, the
// consult is a read-only archive (no messages, not unarchived) and its artifacts are the asker's.
func TestConsultReportAckAndEnd(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if !e.launchConsult(c.ID, "the summary", "") {
		t.Fatal("not launched")
	}
	_, _ = e.st.TakeMail(agent.ID, 50, true)
	ar := &store.Artifact{ProjectID: c.ProjectID, ThreadID: c.ID, Kind: "markdown", Title: "findings", Content: "x", Author: c.ID}
	if err := e.st.CreateArtifact(ar); err != nil {
		t.Fatal(err)
	}
	cur, _ := e.st.Thread(c.ID)
	out, err := e.callTool(context.Background(), nil, cur, "report", json.RawMessage(`{"result":"done: the cache wasn't reset between runs\n**Changes** none"}`))
	if err != nil || !strings.Contains(out, "Report stored") {
		t.Fatalf("report: %q %v", out, err)
	}
	ms, _ := e.st.TakeMail(agent.ID, 10, false)
	found := false
	for _, m := range ms {
		if m.Kind == "report" && m.FromThread == c.ID && strings.Contains(m.Body, "cache wasn't reset") {
			found = true
		}
	}
	if !found {
		t.Errorf("the asker's mail: %+v", ms)
	}
	if err := e.consultAckGate(agent); err == nil || !strings.Contains(err.Error(), c.ID) {
		t.Errorf("unacknowledged, the asker's gate: %v", err)
	}
	e.endConsult(c.ID, outcomeFinished, "")
	cur, _ = e.st.Thread(c.ID)
	if cur.Consult != consultEnded || !cur.Archived {
		t.Errorf("ended: consult %q archived %v", cur.Consult, cur.Archived)
	}
	if a, _ := e.st.Artifact(ar.ID, 0); a == nil || a.ThreadID != agent.ID {
		t.Errorf("its artifact stayed: %+v", a)
	}
	if err := e.PostUserMessage(c.ID, "more?", store.Grant{}, nil); err == nil {
		t.Error("an ended consult took a message")
	}
	if err := e.SetArchived(c.ID, false); err == nil {
		t.Error("an ended consult was unarchived")
	}
	if _, err := e.callTool(context.Background(), nil, agent, "ack_consult", json.RawMessage(`{"consult":"`+c.ID+`","outcome":"adopted","note":"kept its fix"}`)); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if err := e.consultAckGate(agent); err != nil {
		t.Errorf("acknowledged, still gated: %v", err)
	}
	if err := e.EndConsult(c.ID); err != nil { // (ended already: nothing)
		t.Error(err)
	}
}

// The user ends a consult that never reported: the asker hears of it (with what it changed), and
// marking the asker done ends its consults first.
func TestConsultEndedByTheUserAndByDone(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = e.st.TakeMail(agent.ID, 50, true)
	if err := e.SetModel(c.ID, agent.ModelID); err == nil || !strings.Contains(err.Error(), "stays on the model it was asked of") {
		t.Errorf("a consult switched models: %v", err)
	}
	if err := e.EndConsult(c.ID); err != nil {
		t.Fatal(err)
	}
	ms, _ := e.st.TakeMail(agent.ID, 10, false)
	heard := false
	for _, m := range ms {
		if strings.Contains(m.Body, c.ID) && strings.Contains(m.Body, "the user ended it") {
			heard = true
		}
	}
	if !heard {
		t.Errorf("the asker wasn't told: %+v", ms)
	}
	if err := e.EndConsult(agent.ID); err == nil {
		t.Error("End on an agent that isn't a consult")
	}

	c2, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.MarkDone(context.Background(), c2.ID, "user", true); err != nil {
		t.Fatal(err)
	}
	if cur, _ := e.st.Thread(c2.ID); cur.Consult != consultEnded {
		t.Errorf("done: %q", cur.Consult)
	}
}

func TestConsultPath(t *testing.T) {
	for p, want := range map[string]string{
		"/consult/tabc123/next?wait=1": "tabc123 /next?wait=1",
		"/consult/tabc123/v1/chat":     "tabc123 /v1/chat",
		"/consult/../next":             "",
		"/next":                        "",
		"/consult/tabc123":             "tabc123 /",
	} {
		id, rest, ok := consultPath(p)
		got := ""
		if ok {
			got = id + " " + rest
		}
		if got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}

// D7: a consult's changes (on its report, or its end) are a change of the asker's work: a passing
// run of the asker's before them no longer covers it, and the consult's own runs don't count.
// Documentation only leaves the asker's runs standing.
func TestConsultChangesRearmTheAskersGate(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	h := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: "lead"}
	_ = e.st.CreateThread(h)
	ok := 0
	e.Emit(p.ID, h.ID, "tool_call", toolStep{Kind: "edit", Status: "completed", Title: "x.go", Input: `{"filePath":"/work/app/x.go","oldString":"a","newString":"b"}`,
		Tree: "t1", Head: "h0", TreeChanged: []string{"app/x.go"}}, false)
	e.Emit(p.ID, h.ID, "tool_call", toolStep{Kind: "execute", Status: "completed", Title: "go test ./...", Input: `{"command":"go test ./..."}`, Exit: &ok, Tree: "t1", Head: "h0"}, false)
	led := e.ledgerSince(h, 0)
	if led.ChangeStep == 0 || len(led.Runs) != 1 {
		t.Fatalf("before: %+v", led)
	}
	c := &store.Thread{ID: "tcons", ProjectID: p.ID}
	e.consultChangesEvent(h, c, []string{"notes/by-opus.md"}, nil) // documentation: the run still holds
	if led = e.ledgerSince(h, 0); len(led.Runs) != 1 {
		t.Fatalf("a note re-armed the gate: %+v", led)
	}
	e.consultChangesEvent(h, c, []string{"app/cache.go"}, nil) // code: the asker's checks must run again
	led = e.ledgerSince(h, 0)
	if len(led.Runs) != 0 || led.ChangeStep == 0 {
		t.Fatalf("the consult's change didn't re-arm the gate: %+v", led)
	}
	// a consult's own review ask never says to commit (D2)
	cons := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: h.ID, Role: "consult", Consult: consultWorking}
	_ = e.st.CreateThread(cons)
	files := map[string]any{"changed_files": []any{"app/cache.go"}}
	rerr := e.reviewGate(cons, runLedger{FirstChangeID: 5}, files)
	if rerr == nil || strings.Contains(rerr.Error(), "commit,") || !strings.Contains(rerr.Error(), "leaving it uncommitted") {
		t.Errorf("a consult's review ask: %v", rerr)
	}
	if aerr := e.reviewGate(h, runLedger{FirstChangeID: 5}, files); aerr == nil || !strings.Contains(aerr.Error(), "commit,") {
		t.Errorf("an agent's review ask: %v", aerr)
	}
	e.consultChangesEvent(h, c, nil, nil) // nothing changed: no event
	if evs, _ := e.st.RecentEvents(h.ID, []string{"consult_changes"}, 10); len(evs) != 2 {
		t.Errorf("events: %d", len(evs))
	}
}

// A rate-limited consult agent keeps the model it was asked of: no switch to the project's
// fallback (setModel would refuse it); an agent in the same project falls back.
func TestConsultNeverFallsBack(t *testing.T) {
	e := newTestEngine(t)
	pv, err := e.st.CreateProvider("Fake", "openai", "http://127.0.0.1:1", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SyncModels(pv.ID, []string{"main", "spare"}, nil)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	p.FallbackModel = pv.ID + "/spare"
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	h := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: "lead", ModelID: pv.ID + "/main"}
	_ = e.st.CreateThread(h)
	c := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: h.ID, Role: "consult", Consult: consultWorking, ModelID: pv.ID + "/main"}
	_ = e.st.CreateThread(c)
	if !e.canFallBack(h) {
		t.Fatal("the agent should fall back")
	}
	if e.canFallBack(c) {
		t.Fatal("a consult agent must keep its model")
	}
	e.fallBack(c)
	if got, _ := e.st.Thread(c.ID); got.ModelID != pv.ID+"/main" {
		t.Fatalf("the consult switched to %s", got.ModelID)
	}
}

// priorWorkSeed is a long chat of agent's: its task, a decision of the user's, a word from its
// coordinator, findings, 45 files read, a failed run and todos in every state.
func priorWorkSeed(t *testing.T, e *Engine, lead, agent *store.Thread) {
	t.Helper()
	emit := func(typ string, p map[string]any) { e.Emit(agent.ProjectID, agent.ID, typ, p, false) }
	emit("agent_message", map[string]any{"from": lead.ID, "to": agent.ID, "kind": "task", "text": "Make the cache per project. Don't touch the store's schema."})
	emit("user_message", map[string]any{"text": "Keep the old keys readable for one release."})
	emit("agent_message", map[string]any{"from": lead.ID, "to": agent.ID, "kind": "agent", "text": "Android reads the same keys."})
	emit("agent_message", map[string]any{"from": agent.ID, "to": lead.ID, "kind": "agent", "text": "Noted."})
	call := func(title, kind, status, input string) {
		emit("tool_call", map[string]any{"title": title, "kind": kind, "status": status, "input": input, "output": "OUTPUT"})
	}
	call("read", "read", "completed", `{"filePath":"/work/app/early.go"}`)
	call("go test ./cache", "execute", "failed", `{"command":"go test ./cache"}`)
	call("grep", "search", "completed", `{"pattern":"Key\\(","path":"/work/app"}`)
	call("edit", "other", "completed", `{"filePath":"/work/app/early.go","oldString":"a","newString":"b"}`)
	call("apply_patch", "edit", "completed", `{"patchText":"*** Begin Patch\n*** Update File: app/a.go\n@@\n-a\n+b\n*** Add File: app/b.go\n+c\n*** End Patch"}`)
	for i := range 45 {
		call("read", "read", "completed", fmt.Sprintf(`{"filePath":"/work/app/pkg/f%02d.go"}`, i))
	}
	call("read", "read", "completed", `{"filePath":"/work/app/pkg/f00.go"}`)
	emit("tool_call", map[string]any{"title": "make lint", "kind": "execute", "status": "completed", "exit": 2, "input": `{"command":"make lint"}`})
	for i := range 12 {
		emit("assistant_text", map[string]any{"text": fmt.Sprintf("Note %d.", i)})
	}
	if err := e.st.SetTodos(agent.ID, []byte(`[{"content":"Find the keys","status":"completed"},{"content":"Key by project","status":"in_progress"},{"content":"Migrate","status":"pending"},
		{"content":"A second cache","status":"cancelled"},{"content":"t5","status":"pending"},{"content":"t6","status":"pending"},{"content":"t7","status":"pending"},{"content":"Seventh open one","status":"pending"}]`)); err != nil {
		t.Fatal(err)
	}
}

// priorWorkParts is what of priorWorkSeed a planner and a consult the user asked must get.
var priorWorkParts = []string{
	"## Its task, as given\n\nMake the cache per project. Don't touch the store's schema.\n",
	"User: Keep the old keys readable for one release.", "Its coordinator: Android reads the same keys.",
	"- [x] Find the keys\n- [>] Key by project\n- [ ] Migrate\n- [-] A second cache\n", "- [ ] Seventh open one\n",
	"- read /work/app/: early.go\n- go test ./cache (failed)\n- grep Key\\( /work/app\n- edit /work/app/: early.go, a.go, b.go\n- read /work/app/pkg/: f01.go, f02.go, ",
	", f43.go, f44.go, f00.go\n- make lint (exit 2)\n",
}

func wantParts(t *testing.T, what, body string, parts []string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(body, p) {
			t.Errorf("%s lacks %q", what, p)
		}
	}
	if t.Failed() {
		t.Logf("%s:\n%s", what, body)
	}
}

func taskMail(t *testing.T, e *Engine, id string) string {
	t.Helper()
	ms, _ := e.st.TakeMail(id, 5, false)
	if len(ms) != 1 || ms[0].Kind != "task" {
		t.Fatalf("its task: %+v", ms)
	}
	return ms[0].Body
}

// askStage is the first message of a stage agent asker starts.
func askStage(t *testing.T, e *Engine, asker *store.Thread, stage, task string) string {
	t.Helper()
	c := &store.Thread{ProjectID: asker.ProjectID, ParentID: asker.ID, Kind: "sub", Role: stage, Consult: consultHandover}
	return e.consultTask(c, asker, consultRecord{Asker: asker.ID, Task: task, Initiator: "agent", Stage: stage}, "", "")
}

func TestConsultGetsPriorWork(t *testing.T) {
	e, opus, lead, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}}
	priorWorkSeed(t, e, lead, agent)
	wantParts(t, "the planner's message", askStage(t, e, agent, stagePlanner, "plan it"), priorWorkParts)

	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	e.launchConsult(c.ID, "it's flaky", "")
	body := taskMail(t, e, c.ID)
	wantParts(t, "the consult's message", body, append([]string{"it's flaky"}, priorWorkParts...))
	if strings.Contains(body, "OUTPUT") || strings.Contains(body, "Its latest steps") {
		t.Error("the calls came with their output, or twice")
	}

	// a plain chat has no task given to it: its first messages are; a consult's is its request
	plain := &store.Thread{ProjectID: lead.ProjectID, Kind: "chat", ModelID: lead.ModelID}
	_ = e.st.CreateThread(plain)
	e.Emit(plain.ProjectID, plain.ID, "user_message", map[string]any{"text": "Make the cache per project."}, false)
	pc, err := askAt(t, e, plain, opus)
	if err != nil {
		t.Fatal(err)
	}
	e.launchConsult(pc.ID, "s", "")
	body = taskMail(t, e, pc.ID)
	wantParts(t, "a plain chat's consult", body, []string{"User: Make the cache per project."})
	if strings.Contains(body, "## Its task") {
		t.Error("a plain chat has a task")
	}
	pc, _ = e.st.Thread(pc.ID)
	c2, err := askAt(t, e, pc, agent.ModelID) // (its own model would only be named)
	if err != nil {
		t.Fatal(err)
	}
	e.launchConsult(c2.ID, "s", "")
	wantParts(t, "a consult's consult", taskMail(t, e, c2.ID), []string{"## Its task, as given\n\nlook at the flaky test with [consult agent"})
}

// The runner cuts a call's input at 2,000 characters: what the cut takes is found elsewhere, or counted.
func TestPriorWorkCallsWithCutInput(t *testing.T) {
	long, two := strings.Repeat("x", 3000), 2
	cut := func(s string) string { return s[:2000] + "\n…(1100 more chars)" }
	for name, c := range map[string]struct {
		s    toolStep
		want string
	}{
		"a write, its path cut off": {toolStep{Title: "write", Kind: "edit", Input: cut(`{"content":"` + long + `","path":"/work/app/big.go"}`), TreeChanged: []string{"app/big.go"}},
			"- edit /work/app/: big.go"},
		"nothing names it": {toolStep{Title: "write", Kind: "edit", Input: cut(`{"content":"` + long + `","path":"/work/app/big.go"}`)},
			"- …(edits with files not named here: 1)…"},
		"a long command": {toolStep{Title: "cat > gen.txt " + long, Kind: "execute", Exit: &two, Input: cut(`{"command":"cat > gen.txt ` + long + `"}`)},
			"- cat > gen.txt xxxxxxxx"},
		"a write that quotes a patch": {toolStep{Title: "write", Kind: "edit", Input: `{"path":"/work/app/DOC.md","content":"\n*** Update File: not.go\n"}`},
			"- edit /work/app/: DOC.md"},
		"a patch that quotes a patch, and moves": {toolStep{Title: "apply_patch", Kind: "edit", Input: `{"patchText":"*** Begin Patch\n*** Update File: app/a.go\n*** Move to: app/b.go\n+*** Add File: not.go\n*** End Patch"}`},
			"- edit /work/app/: a.go, b.go"},
		"a long patch": {toolStep{Title: "apply_patch", Kind: "edit", Input: cut(`{"patchText":"*** Begin Patch\n*** Update File: app/a.go\n+` + long + `\n*** Update File: app/b.go"}`), TreeChanged: []string{"app/a.go", "app/b.go"}},
			"- edit /work/app/: a.go, b.go"},
		"a long patch, half named": {toolStep{Title: "apply_patch", Kind: "edit", Input: cut(`{"patchText":"*** Begin Patch\n*** Update File: app/a.go\n+` + long + `\n*** Update File: app/b.go"}`)},
			"- edit /work/app/: a.go\n- …(edits with files not named here: 1)…"},
		"a long write that quotes a patch": {toolStep{Title: "write", Kind: "edit", Input: cut(`{"content":"\n*** Update File: not.go\n` + long + `","path":"/work/.scratch/x.md"}`)},
			"- …(edits with files not named here: 1)…"},
		"a patch with a quoted patch in a string": {toolStep{Title: "apply_patch", Kind: "edit", Input: `{"patchText":"*** Begin Patch\n*** Update File: app/a.go\n+s := \"\\n*** Add File: not.go\\n\"\n*** Delete File: app/b.go"}`},
			"- edit /work/app/: a.go, b.go"},
		"a patch cut in a file's name": {toolStep{Title: "apply_patch", Kind: "edit", Input: `{"patchText":"*** Begin Patch\n*** Update File: app/a.go\n+x\n*** Update File: app/some/lo` + "\n…(20 more chars)"},
			"- edit /work/app/: a.go\n- …(edits with files not named here: 1)…"},
		"a folder":                {toolStep{Title: "read", Kind: "read", Input: `{"path":"/work/app/"}`}, "- read /work/app/: (the folder)"},
		"a cut command, no title": {toolStep{Kind: "execute", Input: cut(`{"command":"` + long)}, ""},
		"a secret with a slash":   {toolStep{Title: "read", Kind: "read", Input: `{"path":"/work/app/hun/ter2/a.go"}`}, "- read /work/app/***/: a.go"},
	} {
		w := workCalls{mask: func(s string) string { return strings.ReplaceAll(s, "hun/ter2", "***") }, files: map[string]*folderFiles{}}
		w.add(c.s)
		if got := strings.Join(w.lines(), "\n"); got != c.want && (name != "a long command" || !strings.HasPrefix(got, c.want) || !strings.HasSuffix(got, " (exit 2)")) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestPriorWorkKeepsLongFoldersApart(t *testing.T) {
	w, far := workCalls{mask: func(s string) string { return s }, files: map[string]*folderFiles{}}, strings.Repeat("d/", 100)
	for _, mid := range []string{"one", "two"} {
		w.add(toolStep{Title: "read", Kind: "read", Input: `{"path":"/work/` + far + mid + "/" + far + mid + `.go"}`})
	}
	if got := w.lines(); len(got) != 2 || !strings.HasSuffix(got[0], ": one.go") || !strings.HasSuffix(got[1], ": two.go") {
		t.Errorf("two folders cut to the same name: %q", got)
	}
}

func TestConsultPriorWorkBudgets(t *testing.T) {
	e, _, lead, agent := consultSetup(t)
	if err := e.st.PutSecret(agent.ProjectID, "KEY", "hunter2-hunter2", "chat"); err != nil {
		t.Fatal(err)
	}
	long := func(what string, n int) string {
		return "START-" + what + " " + strings.Repeat("x", n) + " END-" + what
	}
	emit := func(typ string, p map[string]any) { e.Emit(agent.ProjectID, agent.ID, typ, p, false) }
	emit("agent_message", map[string]any{"from": lead.ID, "to": agent.ID, "kind": "task", "text": long("task", 50000)})
	for i := range 30 {
		emit("user_message", map[string]any{"text": long(fmt.Sprintf("message%02d", i), 5000)})
	}
	emit("user_message", map[string]any{"text": strings.Repeat("y", 1985) + "hunter2-hunter2" + strings.Repeat("y", 3000)}) // (across the cut)
	for i := range 500 {
		emit("tool_call", map[string]any{"title": "read", "kind": "read", "status": "completed", "input": fmt.Sprintf(`{"path":"/work/app/file%03d.go"}`, i)})
	}
	var runs []*store.Event
	for i := range 6000 { // (more than one read of the store's)
		b, _ := json.Marshal(map[string]any{"title": "bash", "status": "completed", "input": fmt.Sprintf(`{"command":"run%04d %s"}`, i, long("cmd", 300))})
		runs = append(runs, &store.Event{ProjectID: agent.ProjectID, ThreadID: agent.ID, Type: "tool_call", Payload: b})
	}
	if err := e.st.AppendEvents(runs); err != nil {
		t.Fatal(err)
	}
	emit("tool_call", map[string]any{"title": "bash", "status": "completed", "input": `{"command":"` + strings.Repeat("y", 94) + `hunter2-hunter2` + strings.Repeat("y", 100) + `"}`})
	emit("assistant_text", map[string]any{"text": long("said", 5000)})
	var todos []todoItem
	for i := range 200 {
		todos = append(todos, todoItem{Content: long(fmt.Sprintf("todo%03d", i), 450), Status: "pending"})
	}
	b, _ := json.Marshal(todos)
	_ = e.st.SetTodos(agent.ID, b)

	body := askStage(t, e, agent, stagePlanner, "plan it")
	part := func(title string, max int, parts ...string) {
		t.Helper()
		_, s, ok := strings.Cut(body, "\n## "+title)
		if !ok {
			t.Fatalf("no %q part", title)
		}
		_, s, _ = strings.Cut(s, "\n\n")
		s, _, _ = strings.Cut(s, "\n## ")
		if n := utf8.RuneCountInString(s); n > max {
			t.Errorf("%q: %d characters, at most %d", title, n, max)
		}
		wantParts(t, title, s, parts)
	}
	part("Its task", 12050, "START-task", "END-task", " characters left out)…")
	part("What the user", 12050, "START-message00", "END-message00", "END-message29", " characters left out)…", " messages left out)…")
	part("Its todos", 8050, "START-todo000", "END-todo000", "END-todo199", " characters left out)…", " todos left out)…")
	part("What it read", 8050, "- read /work/app/: file000.go, ", " files left out)…, ", ", file499.go\n", "run0000 START-cmd", "run5999 START-cmd", "END-cmd", " characters left out)…", " calls left out)…")
	part("Its recent conversation", 9700, "START-said", "END-said", " characters left out)…")
	if strings.Contains(body, "hunter2") || strings.Contains(body, "yhun") {
		t.Error("a secret, or the start of one, came through a cut")
	}
}

func TestConsultPriorWorkStartsAtTheLastClear(t *testing.T) {
	e, _, lead, agent := consultSetup(t)
	priorWorkSeed(t, e, lead, agent)
	art := func(title string) {
		if err := e.st.CreateArtifact(&store.Artifact{ProjectID: agent.ProjectID, ThreadID: agent.ID, Kind: "markdown", Title: title, Content: "x", Author: agent.ID}); err != nil {
			t.Fatal(err)
		}
	}
	art("Old findings")
	old := []string{"per project", "Keep the old keys", "Android reads", "/work/app/", "go test ./cache", "Find the keys", "make lint", "Note 1", "Old findings"}
	gone := func(when string) string {
		t.Helper()
		body := askStage(t, e, agent, stagePlanner, "plan it")
		for _, o := range old {
			if strings.Contains(body, o) {
				t.Errorf("%s: %q from before it", when, o)
			}
		}
		return body
	}
	_ = e.st.SetSetting(clearingKey(agent.ID), "1") // (asked for, its line not written yet)
	gone("a clear under way")
	if !e.finishClearing(agent.ID) {
		t.Fatal("not cleared")
	}
	gone("cleared")
	waitUntil(t, "the clock", func() bool {
		evs, _ := e.st.RecentEvents(agent.ID, []string{contextCleared}, 1)
		return time.Now().UnixMilli() > evs[0].TS
	})
	e.Emit(agent.ProjectID, agent.ID, "user_message", map[string]any{"text": "Now the logs."}, false)
	e.Emit(agent.ProjectID, agent.ID, "tool_call", map[string]any{"title": "read", "kind": "read", "status": "completed", "input": `{"filePath":"/work/app2/log.go"}`}, false)
	art("New findings")
	wantParts(t, "after the clear", gone("work after the clear"), []string{"Its context was cleared", "User: Now the logs.", "- read /work/app2/: log.go", "New findings"})
}

// What the tester, the reviewer and a consult an agent asked get stays the latest of the chat.
func TestOtherConsultsKeepTheShortRecord(t *testing.T) {
	e, _, lead, agent := consultSetup(t)
	priorWorkSeed(t, e, lead, agent)
	var steps, notes strings.Builder
	steps.WriteString(strings.Repeat("  - read (completed)\n", 11) + "  - make lint (completed)\n")
	for i := 2; i < 12; i++ {
		fmt.Fprintf(&notes, "ASSISTANT: Note %d.\n\n", i)
	}
	want := "Agent " + e.agentLabel(agent.ID) + ` asked you to do this in its chat (""), which you work for as a consult agent:

look at it

## From Switchboard's record of that chat

- Branch: ` + "`sb/dev`" + ` (checked out in /work; leave it so).
- Its open todos: "Key by project" (in progress); "Migrate"; "t5"; "t6"; "t7"; and 1 more.
- Its latest steps:
` + steps.String() + `
## Its recent conversation

` + strings.TrimSuffix(notes.String(), "\n") + `
Work on it in /work, the same workspace as that chat (it keeps working there too). It holds the whole checkout with its ` +
		`git history: read across the codebase rather than working from the instructions alone. Don't stage, commit, stash, reset or ` +
		`switch branches: leave your changes uncommitted for it. When you're done, report with switchboard_report: what you found and did, the files you changed, ` +
		`how you verified it.`
	for _, stage := range []string{"", stageTester, stageReviewer} {
		w := want
		if stage != "" {
			w = strings.TrimSpace(prompt("stage-"+stage)) + "\n\n" + want
		}
		if got := askStage(t, e, agent, stage, "look at it"); got != w {
			t.Errorf("stage %q changed:\n%s\n\nwant:\n%s", stage, got, w)
		}
	}
	c := &store.Thread{ProjectID: agent.ProjectID, ParentID: agent.ID, Kind: "sub", Consult: consultHandover}
	if got := e.consultTask(c, agent, consultRecord{Asker: agent.ID, Task: "the brief", Initiator: advisorInitiator}, "", ""); got != "the brief" {
		t.Errorf("the advisor's: %q", got)
	}

	// the advisor's brief, which shares the helpers
	e.Emit(agent.ProjectID, agent.ID, "advice", map[string]any{"question": "q", "advice": "a"}, false)
	brief := e.advisorBrief(agent, "asked", "Is it sound?", "", "", "")
	calls := "- read /work/app/early.go\n- go test ./cache go test ./cache (failed)\n- grep /work/app\n- edit /work/app/early.go\n" +
		"- apply_patch {\"patchText\":\"*** Begin Patch\\n*** Update File: app/a.go\\n@@\\n-a\\n+b\\n*** Add File: app/b.go\\n+c\\n…\n"
	for i := 1; i < 45; i++ {
		calls += fmt.Sprintf("- read /work/app/pkg/f%02d.go\n", i)
	}
	wantParts(t, "the advisor's brief", brief, []string{
		"(oldest first)\n\nUser: Keep the old keys readable for one release.\n\nIts coordinator: Android reads the same keys.\n\n## Its todo list\n\n" +
			"[x] Find the keys\n[>] Key by project\n[ ] Migrate\n[-] A second cache\n[ ] t5\n[ ] t6\n[ ] t7\n[ ] Seventh open one\n\n## ",
		"whole outputs)\n\n" + calls + "- read /work/app/pkg/f00.go (×2)\n- make lint make lint\n\n## ",
	})
}

// Wherever a planner's or a user's consult is to be handed over, the same eight headings are asked for.
func TestHandoverHeadingsAsked(t *testing.T) {
	s := newStageRig(t, stagePlanner, stageTester)
	e := s.e
	asks := map[string]string{"the note": consultNote(&store.Thread{ID: "tc"}, "Opus"), "when to plan": stageWhen[stagePlanner]}
	for _, d := range e.toolsFor(s.agent) {
		props, _ := d.InputSchema["properties"].(map[string]any)
		desc := func(k string) string { m, _ := props[k].(map[string]any); s, _ := m["description"].(string); return s }
		switch d.Name {
		case "hand_over":
			asks["hand_over"] = desc("summary")
		case "request_consult":
			asks["the stage argument"] = desc("stage")
		}
	}
	c, err := askAt(t, e, s.agent, s.model)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.handOverTool(s.agent, c.ID, " "); err != nil {
		asks["an empty summary's refusal"] = err.Error()
	}
	if len(asks) != 5 {
		t.Fatalf("asked in %d places", len(asks))
	}
	for where, text := range asks {
		for _, h := range []string{"Goal", "Constraints and non-goals", "Findings (file:line, verified or assumed)", "Files read and changed", "Decisions and rejected options",
			"Open questions", "Remaining work", "Already verified, don't redo", `"none"`} {
			if !strings.Contains(text, h) {
				t.Errorf("%s doesn't ask for %q: %s", where, h, text)
			}
		}
	}
	s.set(t, stageTester)
	for _, d := range e.stageTools(s.agent, []ToolDef{{Name: "request_consult"}}) {
		if got := fmt.Sprint(d.InputSchema); !strings.Contains(got, stageTester) || strings.Contains(got, "planner") {
			t.Errorf("only a tester set: %s", got)
		}
	}
	if d := asks["the stage argument"]; !strings.Contains(d, "For the planner, write task under") || strings.Contains(d, "tester") || strings.Contains(d, "reviewer") {
		t.Errorf("the stage argument's headings aren't the planner's alone: %s", d)
	}
}
