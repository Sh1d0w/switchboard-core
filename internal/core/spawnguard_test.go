package core

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// startTurn has the chat's turn take its waiting mail, as the runner does (ConfirmMail).
func startTurn(t *testing.T, e *Engine, threadID string) {
	t.Helper()
	ms, err := e.st.TakeMail(threadID, 20, true)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	if _, err := e.st.ConfirmMail(threadID, ids); err != nil {
		t.Fatal(err)
	}
}

// The user's message to the coordinator records the models it mentions, for the turn it
// starts; a plain chat's doesn't (its mention asks a consult agent).
func TestMentionsReachTheTurn(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	opus, sonnet := personal.ID+"/claude-opus-5-5", work.ID+"/claude-sonnet-5-5"
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: sonnet}
	_ = e.st.CreateThread(orch)
	if err := e.PostUserMessageWith(orch.ID, "plan it with @Claude Opus 5.5 · Personal", store.Grant{}, nil,
		[]Mention{{ModelID: opus, Text: "@Claude Opus 5.5 · Personal"}}); err != nil {
		t.Fatal(err)
	}
	startTurn(t, e, orch.ID)
	if got := e.st.Grant(orch.ID).Mentions; !slices.Equal(got, []string{opus}) {
		t.Fatalf("the turn's mentions: %v", got)
	}

	chat := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: sonnet}
	_ = e.st.CreateThread(chat)
	if err := e.PostUserMessageWith(chat.ID, "@Claude Sonnet 5.5 again", store.Grant{}, nil,
		[]Mention{{ModelID: sonnet, Text: "@Claude Sonnet 5.5"}}); err != nil {
		t.Fatal(err)
	}
	startTurn(t, e, chat.ID)
	if got := e.st.Grant(chat.ID).Mentions; len(got) != 0 {
		t.Fatalf("a plain chat's turn has mentions: %v", got)
	}
}

// The 2026-12-14 incident: the user mentioned a model, the coordinator left `model` out, got
// its own model, and started the same task again and again. Now the agent runs the model
// mentioned, a second agent with the same task is refused while the first is there, and the
// coordinator can stop one it started by mistake.
func TestSpawnTakesTheMentionedModel(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	opus, sonnet, workOpus := personal.ID+"/claude-opus-5-5", work.ID+"/claude-sonnet-5-5", work.ID+"/claude-opus-5-5"
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: sonnet}
	_ = e.st.CreateThread(orch)
	e.cfg.MaxActive = 100 // (several agents at once here)
	call := func(name, args string) (string, error) {
		return e.callTool(context.Background(), nil, orch, name, json.RawMessage(args))
	}
	child := func(out string) *store.Thread {
		t.Helper()
		kids, _ := e.st.Children(orch.ID)
		for i := range kids {
			if strings.Contains(out, "Started agent "+kids[i].ID) {
				return &kids[i]
			}
		}
		t.Fatalf("no agent in %q", out)
		return nil
	}

	_ = e.st.PutMail(&store.Mail{ThreadID: orch.ID, FromThread: "user", Kind: "user", Body: "plan it", Mentions: []string{opus}})
	startTurn(t, e, orch.ID)

	// left out: the model mentioned
	out, err := call("spawn_agent", `{"role":"planner","task":"Plan the faster query"}`)
	if err != nil {
		t.Fatal(err)
	}
	planner := child(out)
	if planner.ModelID != opus || !strings.Contains(out, "the model the user mentioned") {
		t.Fatalf("runs %s: %q", planner.ModelID, out)
	}

	// the same task again, while the first is there: refused, naming it and the way out
	_, err = call("spawn_agent", `{"role":"Planner","task":"Plan  the faster\nquery"}`)
	if err == nil || !strings.Contains(err.Error(), planner.ID) || !strings.Contains(err.Error(), "stop_agent") {
		t.Fatalf("a second agent with the same task: %v", err)
	}
	if kids, _ := e.st.Children(orch.ID); len(kids) != 1 {
		t.Fatalf("started anyway: %d agents", len(kids))
	}
	// another task, or the same task for another role, is other work
	if _, err := call("spawn_agent", `{"role":"reviewer","task":"Plan the faster query"}`); err != nil {
		t.Fatalf("another role: %v", err)
	}

	// stopped by its coordinator: as the user's Stop, with the reason kept for it
	out, err = call("stop_agent", `{"agent":"`+planner.ID+`","reason":"started on the wrong model"}`)
	if err != nil || !strings.Contains(out, "Stopped "+planner.ID) {
		t.Fatalf("stop: %q %v", out, err)
	}
	if k, _ := e.st.Thread(planner.ID); k.Status != "stopped" || !e.userStopped(k) {
		t.Fatalf("not stopped on purpose: %s", k.Status)
	}
	waiting, _ := e.st.WaitingMail(planner.ID)
	if len(waiting) == 0 || waiting[len(waiting)-1].Kind != store.NoteMail || !strings.Contains(waiting[len(waiting)-1].Body, "started on the wrong model") {
		t.Fatalf("its note: %+v", waiting)
	}
	if out, err := call("stop_agent", `{"agent":"`+planner.ID+`","reason":"again"}`); err != nil || !strings.Contains(out, "stopped already") {
		t.Fatalf("stopped twice: %q %v", out, err)
	}

	// once stopped, the task can go out again; a model named isn't the mention: the result says so
	out, err = call("spawn_agent", `{"role":"planner","task":"Plan the faster query","model":"`+workOpus+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if k := child(out); k.ModelID != workOpus || !strings.Contains(out, "the user mentioned Claude Opus 5.5") || !strings.Contains(out, opus) {
		t.Fatalf("runs %s: %q", k.ModelID, out)
	}
	// "default": the default although the user mentioned one, and nothing to note
	out, err = call("spawn_agent", `{"role":"docs","task":"Write the docs","model":"default"}`)
	if err != nil {
		t.Fatal(err)
	}
	if k := child(out); k.ModelID != sonnet || strings.Contains(out, "mentioned") {
		t.Fatalf("default runs %s: %q", k.ModelID, out)
	}

	// several mentioned: it must name one
	s := e.st
	s.EndGrant(orch.ID)
	_ = s.PutMail(&store.Mail{ThreadID: orch.ID, FromThread: "user", Kind: "user", Body: "plan and review", Mentions: []string{opus, sonnet}})
	startTurn(t, e, orch.ID)
	if _, err := call("spawn_agent", `{"role":"tester","task":"Test it"}`); err == nil || !strings.Contains(err.Error(), opus) || !strings.Contains(err.Error(), sonnet) {
		t.Fatalf("several mentions: %v", err)
	}
	if out, err := call("spawn_agent", `{"role":"tester","task":"Test it","model":"`+opus+`"}`); err != nil || child(out).ModelID != opus || strings.Contains(out, "Note:") {
		t.Fatalf("named one of them: %q %v", out, err)
	}

	// a later turn without a mention: the default again
	s.EndGrant(orch.ID)
	_ = s.PutMail(&store.Mail{ThreadID: orch.ID, FromThread: "user", Kind: "user", Body: "why three agents?"})
	startTurn(t, e, orch.ID)
	if out, err := call("spawn_agent", `{"role":"backend","task":"Build it"}`); err != nil || child(out).ModelID != sonnet {
		t.Fatalf("no mention: %q %v", out, err)
	}
}

// stop_agent stops only the chat's own agents, with a reason; a consult agent ends by
// itself, and a consult gets no stop_agent.
func TestStopAgentRefusals(t *testing.T) {
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	other := contextChat(t, e, "chat", "")
	mine := stateAgentFor(t, e, lead, "backend", "running", "Build it")
	theirs := stateAgentFor(t, e, other, "backend", "running", "Build it")
	done := stateAgentFor(t, e, lead, "docs", "done", "Write docs")
	call := func(name, args string) (string, error) {
		return e.callTool(context.Background(), nil, lead, name, json.RawMessage(args))
	}
	if _, err := call("stop_agent", `{"agent":"`+theirs.ID+`","reason":"x"}`); err == nil || !strings.Contains(err.Error(), "only your own") {
		t.Errorf("another chat's agent: %v", err)
	}
	if _, err := call("stop_agent", `{"agent":"t_nope","reason":"x"}`); err == nil {
		t.Error("an unknown agent was stopped")
	}
	if _, err := call("stop_agent", `{"agent":"`+mine.ID+`","reason":" "}`); err == nil || !strings.Contains(err.Error(), "reason") {
		t.Errorf("no reason: %v", err)
	}
	if out, err := call("stop_agent", `{"agent":"`+done.ID+`","reason":"x"}`); err != nil || !strings.Contains(out, "done already") {
		t.Errorf("a done agent: %q %v", out, err)
	}
	if k, _ := e.st.Thread(theirs.ID); k.Status != "running" {
		t.Errorf("another chat's agent is %s", k.Status)
	}
	// the duplicate check reads the task each agent was started with
	if k := e.sameTaskAgent(lead, "BACKEND", " Build   it "); k == nil || k.ID != mine.ID {
		t.Errorf("same task: %v", k)
	}
	if k := e.sameTaskAgent(lead, "docs", "Write docs"); k != nil {
		t.Errorf("a done agent counts: %s", k.ID)
	}

	// who has the tool: chats that start agents, not a consult
	has := func(th *store.Thread) bool {
		return slices.ContainsFunc(e.toolsFor(th), func(d ToolDef) bool { return d.Name == "stop_agent" })
	}
	if !has(lead) || !has(other) {
		t.Error("a top-level chat lacks stop_agent")
	}
	if has(mine) {
		t.Error("an agent (it starts no agents) has stop_agent")
	}
	consult := &store.Thread{ProjectID: other.ProjectID, ParentID: other.ID, Kind: "sub", Role: "consult", Consult: "open", ModelID: other.ModelID}
	if isConsult(consult) && has(consult) {
		t.Error("a consult has stop_agent")
	}
}
