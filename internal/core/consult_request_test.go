package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// requestConsultAt: the tool call an agent makes for itself (rt nil: no turn to count).
func requestConsultAt(t *testing.T, e *Engine, asker *store.Thread, rt *threadRT, task, model string) (string, error) {
	t.Helper()
	th, err := e.st.Thread(asker.ID)
	if err != nil {
		t.Fatal(err)
	}
	return e.callTool(context.Background(), rt, th, "request_consult", json.RawMessage(`{"task":`+jsonString(task)+`,"model":`+jsonString(model)+`}`))
}

// An agent asks a consult for itself: it starts at once in the agent's container and workspace
// (no handover), its task is the agent's instructions ("Agent X asked you"), the record knows
// the initiator, and the guest doesn't comment on pull requests (decision 5) nor asks consults
// of its own (it's at the last level). The agent's own report is refused while the consult
// works, and the guest's report is not.
// startedConsult: the consult a request_consult answer names.
func startedConsult(t *testing.T, e *Engine, out string) *store.Thread {
	t.Helper()
	i := strings.Index(out, "Started consult agent ")
	if i < 0 {
		t.Fatalf("the tool's answer: %q", out)
	}
	id := out[i+len("Started consult agent "):]
	if j := strings.IndexAny(id, " :"); j >= 0 {
		id = id[:j]
	}
	c, err := e.st.Thread(id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRequestConsult(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}} // (no container: a real start fails and ends the consult)
	out, err := requestConsultAt(t, e, agent, nil, "Review my uncommitted changes: load the code-review skill and go wide", "")
	if err != nil {
		t.Fatal(err)
	}
	c := startedConsult(t, e, out)
	id := c.ID
	pr, _ := e.st.Project(c.ProjectID)
	if p := e.renderPreamble(pr, c, &store.Model{}); strings.Contains(p, appMapHeading) || !strings.Contains(p, "\n## Skills\n") {
		t.Errorf("an agent-asked consult's preamble should drop only the app map")
	}
	if c.Kind != "sub" || c.Role != "consult" || c.ParentID != agent.ID || c.Consult != consultWorking || c.Branch != "" {
		t.Errorf("consult: %+v", c)
	}
	if c.ModelID != agent.ModelID { // no advisor, no default agent model: the asker's own
		t.Errorf("model %q, want the asker's %q", c.ModelID, agent.ModelID)
	}
	rec := e.consultRec(id)
	if rec.Initiator != "agent" || rec.Asker != agent.ID || !strings.Contains(rec.Task, "code-review skill") {
		t.Errorf("record: %+v", rec)
	}
	if !e.agentInitiated(c) {
		t.Error("agentInitiated says no")
	}

	// its task: the agent's instructions, asked by the agent — not the user's words
	ms, _ := e.st.TakeMail(id, 10, false)
	if len(ms) != 1 || ms[0].Kind != "task" {
		t.Fatalf("its mail: %+v", ms)
	}
	if !strings.Contains(ms[0].Body, "asked you to do this") || !strings.Contains(ms[0].Body, "Review my uncommitted changes") {
		t.Errorf("its task:\n%s", ms[0].Body)
	}
	if strings.Contains(ms[0].Body, "The user asked you") || strings.Contains(ms[0].Body, "didn't hand over") {
		t.Errorf("its task reads as a user's @-mention:\n%s", ms[0].Body)
	}

	// the guest's tools: no PR commenting outside the workspace, no consults of its own (last level)
	gt := consultToolNames(e, c)
	for _, n := range []string{"request_consult", "hand_over", "comment_pull_request", "spawn_agent", "push_branch", "open_pull_request"} {
		if gt[n] {
			t.Errorf("an agent-asked consult has %s", n)
		}
	}
	if !gt["report"] {
		t.Error("the guest can't report")
	}
	// a user's @-mention consult keeps the PR tools (the strip is for agent-asked ones)
	uc, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if ut := consultToolNames(e, uc); !ut["comment_pull_request"] {
		t.Error("a user-asked consult lost comment_pull_request")
	}

	// the agent's report waits for the consult's; the guest's own report doesn't
	agentTh, _ := e.st.Thread(agent.ID)
	if _, err := e.callTool(context.Background(), nil, agentTh, "report", json.RawMessage(`{"result":"done"}`)); err == nil ||
		!strings.Contains(err.Error(), "still working") || !strings.Contains(err.Error(), id) {
		t.Errorf("the agent's report while its consult works: %v", err)
	}
	guest, _ := e.st.Thread(id)
	if out, err := e.callTool(context.Background(), nil, guest, "report", json.RawMessage(`{"result":"reviewed: two findings\n**Changes** none"}`)); err != nil || !strings.Contains(out, "Report stored") {
		t.Fatalf("the guest's report: %q %v", out, err)
	}
	if rec := e.consultRec(id); rec.Report == 0 {
		t.Error("the record doesn't know the report")
	}
	// (now the ack gate holds the agent's report: the live gate gave way)
	if _, err := e.callTool(context.Background(), nil, agentTh, "report", json.RawMessage(`{"result":"done"}`)); err == nil ||
		strings.Contains(err.Error(), "still working") {
		t.Errorf("after the report, still gated on it: %v", err)
	}
	// a consult that failed clears the gate
	e.endConsult(uc.ID, outcomeFailed, "test")
	if err := e.consultLiveGate(agentTh); err != nil {
		t.Errorf("the gate still holds: %v", err)
	}
}

// The caps (3 a turn, 2 at a time, per chat): agent-asked consults only — the user's @-mentions
// stay unlimited — and the turn's count starts afresh each turn.
func TestRequestConsultCaps(t *testing.T) {
	e, _, _, agent := consultSetup(t)
	mk := func(initiator string) *store.Thread {
		c := &store.Thread{ProjectID: agent.ProjectID, ParentID: agent.ID, Kind: "sub", Role: "consult", Status: "starting", Consult: consultWorking, ModelID: agent.ModelID}
		if err := e.st.CreateThread(c); err != nil {
			t.Fatal(err)
		}
		e.updateConsult(c.ID, func(r *consultRecord) { r.Asker, r.Task, r.Asked, r.Initiator = agent.ID, "x", 1, initiator })
		return c
	}
	asker, _ := e.st.Thread(agent.ID)
	if err := e.agentConsultCap(asker, nil); err != nil {
		t.Fatal(err)
	}
	mk("agent")
	if err := e.agentConsultCap(asker, nil); err != nil {
		t.Errorf("one consult yet capped: %v", err)
	}
	second := mk("agent")
	err := e.agentConsultCap(asker, nil)
	if err == nil || !strings.Contains(err.Error(), "cap is 2") {
		t.Errorf("two open, a third asked: %v", err)
	}
	// the user's @-mentions don't count
	mk("")
	mk("")
	if err := e.agentConsultCap(asker, nil); err == nil || !strings.Contains(err.Error(), "cap is 2") {
		t.Errorf("user consults counted: %v", err)
	}
	// one that ended frees a slot
	e.endConsult(second.ID, outcomeFinished, "")
	if err := e.agentConsultCap(asker, nil); err != nil {
		t.Errorf("after one ended, still capped: %v", err)
	}
	// the turn's cap: 3 a turn, however many are open at the time
	rt := &threadRT{id: agent.ID, ch: make(chan struct{})}
	rt.agentConsults = maxAgentConsultsPerTurn
	if err := e.agentConsultCap(asker, rt); err == nil || !strings.Contains(err.Error(), "this turn") {
		t.Errorf("the turn's cap: %v", err)
	}
	rt.consultTurnStarted()
	if err := e.agentConsultCap(asker, rt); err != nil {
		t.Errorf("a new turn still capped: %v", err)
	}
	if rt.agentConsults != 1 {
		t.Errorf("the call didn't count: %d", rt.agentConsults)
	}
}

// Parallel tool calls in one turn can't walk past the 2-at-a-time cap: the cap check, the create
// and the record write hold one per-chat lock, so the second caller sees the first's consult.
func TestRequestConsultCapRace(t *testing.T) {
	e, _, _, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}} // (no container: a real start fails and ends the consult)
	asker, _ := e.st.Thread(agent.ID)
	rt := &threadRT{id: agent.ID, ch: make(chan struct{})}
	const calls = 4
	errs := make([]error, calls)
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.requestConsult(rt, asker, fmt.Sprintf("review %d", i), "")
		}(i)
	}
	wg.Wait()
	started := 0
	for i, err := range errs {
		switch {
		case err == nil:
			started++
		case !strings.Contains(err.Error(), "cap is 2"):
			t.Errorf("call %d: %v", i, err)
		}
	}
	if started != maxAgentConsultsConcurrent {
		t.Errorf("%d of %d parallel calls started, want %d", started, calls, maxAgentConsultsConcurrent)
	}
	if rt.agentConsults != started {
		t.Errorf("the turn counted %d, want %d", rt.agentConsults, started)
	}
}

// The model chain: the one named, else the project's advisor when it can run agents, else the
// project's default agent model, else the asker's own. A no-tools advisor falls through.
func TestRequestConsultModelChain(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	h, _ := e.st.Thread(agent.ID)
	p, _ := e.st.Project(agent.ProjectID)

	if id, _, err := e.consultModel(h, ""); err != nil || id != agent.ModelID {
		t.Errorf("nothing set: id=%q err=%v, want the asker's %q", id, err, agent.ModelID)
	}
	p.DefaultAgentModel = opus
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if id, _, err := e.consultModel(h, ""); err != nil || id != opus {
		t.Errorf("the default agent model: id=%q err=%v", id, err)
	}
	if err := e.st.SetModelEfforts(opus, []string{"low", "high"}); err != nil {
		t.Fatal(err)
	}
	p.DefaultAgentEffort = "high"
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.requestConsult(nil, h, "Look at the diff", ""); err != nil {
		t.Fatal(err)
	}
	if kids, _ := e.st.Children(h.ID); len(kids) != 1 || kids[0].ModelID != opus || kids[0].Effort != "high" {
		t.Errorf("a consult on the default agent model, at its effort: %+v", kids)
	}
	// the advisor on that same model: the agent model's effort isn't its own
	p.Stages.Advisor.Model = opus
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.requestConsult(nil, h, "Look again", ""); err != nil {
		t.Fatal(err)
	}
	kids, _ := e.st.Children(h.ID)
	efforts := map[string]int{}
	for _, k := range kids {
		efforts[k.Effort]++
	}
	if len(kids) != 2 || efforts["high"] != 1 || efforts[""] != 1 {
		t.Errorf("a consult on the advisor took the agent model's effort: %v", efforts)
	}
	p.DefaultAgentEffort = ""
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if id, _, err := e.consultModel(h, ""); err != nil || id != opus {
		t.Errorf("the advisor: id=%q err=%v", id, err)
	}
	// (the advisor over the default agent model: point it at another model)
	p.Stages.Advisor.Model = ""
	other := strings.TrimSuffix(opus, "claude-opus-5-5") + "claude-sonnet-5-5"
	p.DefaultAgentModel = other
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if id, _, err := e.consultModel(h, ""); err != nil || id != other {
		t.Errorf("the default agent model again: id=%q err=%v", id, err)
	}
	// a no-tools advisor falls through to the default agent model
	p.Stages.Advisor.Model = strings.TrimSuffix(opus, "claude-opus-5-5") + "text-embed-3"
	p.DefaultAgentEffort = "high"
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetModelEfforts(other, []string{"low", "high"}); err != nil {
		t.Fatal(err)
	}
	if id, effort, err := e.consultModel(h, ""); err != nil || id != other || effort != "high" {
		t.Errorf("a no-tools advisor didn't fall through: id=%q effort=%q err=%v", id, effort, err)
	}
	p.DefaultAgentEffort = ""
	// the one named wins over all of it
	p.Stages.Advisor.Model = ""
	p.DefaultAgentModel = ""
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if id, _, err := e.consultModel(h, "Claude Opus 5.5"); err != nil || id != opus {
		t.Errorf("the named model: id=%q err=%v", id, err)
	}
	if _, _, err := e.consultModel(h, "no such model"); err == nil {
		t.Error("an unknown model resolved")
	}
}

// Who has request_consult: agents and plain chats (a workspace to consult in); not the
// coordinator (no workspace, and its @ still only names a model for an agent), not a consult
// guest at the last level.
func TestRequestConsultGating(t *testing.T) {
	e, _, lead, agent := consultSetup(t)
	if consultToolNames(e, lead)["request_consult"] {
		t.Error("the coordinator got request_consult")
	}
	if !consultToolNames(e, agent)["request_consult"] {
		t.Error("an agent hasn't request_consult")
	}
	plain := &store.Thread{ProjectID: lead.ProjectID, Kind: "chat", ModelID: lead.ModelID}
	_ = e.st.CreateThread(plain)
	if !consultToolNames(e, plain)["request_consult"] {
		t.Error("a plain chat hasn't request_consult")
	}
	// a plain chat has no report tool: its tool's answer must not promise one is refused
	if pout, perr := requestConsultAt(t, e, plain, nil, "review this", ""); perr != nil {
		t.Fatal(perr)
	} else if strings.Contains(pout, "switchboard_report") {
		t.Error("a plain chat's answer names switchboard_report, which it doesn't have")
	}
	out, err := requestConsultAt(t, e, lead, nil, "review this", "")
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Errorf("the coordinator asked one: %q %v", out, err)
	}
	// an agent's guest is at the last level: it can't ask one of its own
	guest := &store.Thread{ProjectID: agent.ProjectID, ParentID: agent.ID, Kind: "sub", Role: "consult", Consult: consultWorking, ModelID: agent.ModelID}
	_ = e.st.CreateThread(guest)
	if consultToolNames(e, guest)["request_consult"] {
		t.Error("a consult guest at the last level got request_consult")
	}
	// a plain chat's guest is a level below the last: it may (as hand_over and ack_consult may)
	pg := &store.Thread{ProjectID: plain.ProjectID, ParentID: plain.ID, Kind: "sub", Role: "consult", Consult: consultWorking, ModelID: plain.ModelID}
	_ = e.st.CreateThread(pg)
	if !consultToolNames(e, pg)["request_consult"] {
		t.Error("a plain chat's guest hasn't request_consult")
	}
}
