package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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
	const appMap = "## Questions about the Switchboard app itself"
	if strings.Contains(p, appMap) || !strings.Contains(p, "\n## Who is speaking") || !strings.Contains(p, "\n## Skills\n") {
		t.Errorf("a consult's preamble should drop only the app map")
	}
	if ap := e.renderPreamble(pr, agent, &store.Model{}); !strings.Contains(ap, appMap) {
		t.Errorf("an agent's preamble lost the app map")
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
