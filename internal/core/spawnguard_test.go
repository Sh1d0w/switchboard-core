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

// The user's message to the coordinator leaves the models it mentions open; a plain chat's
// doesn't (its mention asks a consult agent).
func TestMentionsStayOpen(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	opus, sonnet := personal.ID+"/claude-opus-5-5", work.ID+"/claude-sonnet-5-5"
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: sonnet}
	_ = e.st.CreateThread(orch)
	if err := e.PostUserMessageWith(orch.ID, "plan it with @Claude Opus 5.5 · Personal", store.Grant{}, nil,
		[]Mention{{ModelID: opus, Text: "@Claude Opus 5.5 · Personal"}}); err != nil {
		t.Fatal(err)
	}
	startTurn(t, e, orch.ID)
	if ids, _ := e.st.OpenMentions(orch.ID); !slices.Equal(ids, []string{opus}) {
		t.Fatalf("open: %v", ids)
	}
	if out := e.stateBlock(orch); !strings.Contains(out, "The user mentioned") || !strings.Contains(out, opus) {
		t.Errorf("the state note doesn't list it:\n%s", out)
	}

	chat := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: sonnet}
	_ = e.st.CreateThread(chat)
	if err := e.PostUserMessageWith(chat.ID, "@Claude Sonnet 5.5 again", store.Grant{}, nil,
		[]Mention{{ModelID: sonnet, Text: "@Claude Sonnet 5.5"}}); err != nil {
		t.Fatal(err)
	}
	startTurn(t, e, chat.ID)
	if ids, _ := e.st.OpenMentions(chat.ID); len(ids) != 0 {
		t.Fatalf("a plain chat has open mentions: %v", ids)
	}
}

// The 2026-12-14 incident: the user mentioned a model, the coordinator left `model` out, got
// its own model, and started the same task again and again. Now the first agent started
// without `model` runs the model mentioned, later ones must name theirs, a second agent with
// the same task is refused while the first is there, and a chat can stop an agent it started.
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
	userSays := func(body string, mentions ...string) {
		t.Helper()
		_ = e.st.PutMail(&store.Mail{ThreadID: orch.ID, FromThread: "user", Kind: "user", Body: body, Mentions: mentions})
		startTurn(t, e, orch.ID)
	}

	userSays("plan it", opus)
	// left out: the model mentioned, used up by that agent
	out, err := call("spawn_agent", `{"role":"planner","task":"Plan the faster query"}`)
	if err != nil {
		t.Fatal(err)
	}
	if k := child(out); k.ModelID != opus || !strings.Contains(out, "the model the user mentioned") {
		t.Fatalf("runs %s: %q", k.ModelID, out)
	}
	if out := e.stateBlock(orch); strings.Contains(out, "The user mentioned") {
		t.Errorf("a used mention is still listed:\n%s", out)
	}
	// the next one left out is refused: it must say
	if _, err := call("spawn_agent", `{"role":"reviewer","task":"Review the plan"}`); err == nil || !strings.Contains(err.Error(), "already started an agent") || !strings.Contains(err.Error(), opus) {
		t.Fatalf("a second spawn without model: %v", err)
	}
	if out, err := call("spawn_agent", `{"role":"reviewer","task":"Review the plan","model":"`+workOpus+`"}`); err != nil || child(out).ModelID != workOpus || strings.Contains(out, "Note:") {
		t.Fatalf("named: %q %v", out, err)
	}
	if out, err := call("spawn_agent", `{"role":"docs","task":"Write the docs","model":"default"}`); err != nil || child(out).ModelID != sonnet || strings.Contains(out, "mentioned") {
		t.Fatalf("default: %q %v", out, err)
	}

	// several mentioned: it must name one; one named, the other stays open and is noted
	userSays("plan and review", opus, sonnet)
	if _, err := call("spawn_agent", `{"role":"tester","task":"Test it"}`); err == nil || !strings.Contains(err.Error(), opus) || !strings.Contains(err.Error(), sonnet) {
		t.Fatalf("several mentions: %v", err)
	}
	out, err = call("spawn_agent", `{"role":"tester","task":"Test it","model":"`+opus+`"}`)
	if err != nil || child(out).ModelID != opus || !strings.Contains(out, "Note: the user mentioned") || !strings.Contains(out, sonnet) {
		t.Fatalf("named one of them: %q %v", out, err)
	}
	// the user's next message without a mention: none open, the default again
	userSays("why three agents?")
	if out, err := call("spawn_agent", `{"role":"backend","task":"Build it"}`); err != nil || child(out).ModelID != sonnet {
		t.Fatalf("no mention: %q %v", out, err)
	}
}

// A second agent with a task one of the chat's agents has (case and spacing aside, whatever
// the role) is refused until that one is stopped; stop_agent stops it as the user's Stop does,
// but keeps the user's messages to it and tells it why.
func TestSameTaskRefusedUntilStopped(t *testing.T) {
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	e.cfg.MaxActive = 100
	call := func(name, args string) (string, error) {
		return e.callTool(context.Background(), nil, lead, name, json.RawMessage(args))
	}
	planner := stateAgentFor(t, e, lead, "planner", "idle", "Plan the faster query")
	_ = e.st.PutMail(&store.Mail{ThreadID: planner.ID, FromThread: "user", Kind: "user", Body: "also check the cache"})

	_, err := call("spawn_agent", `{"role":"Planner 2","task":" plan  THE faster\nquery "}`)
	if err == nil || !strings.Contains(err.Error(), planner.ID) || !strings.Contains(err.Error(), "stop_agent") {
		t.Fatalf("a second agent with the same task: %v", err)
	}
	if pend, _ := e.st.PendingSpawns(lead.ID); len(pend) != 0 {
		t.Fatalf("tracked as pending: %+v", pend)
	}
	if kids, _ := e.st.Children(lead.ID); len(kids) != 1 {
		t.Fatalf("started anyway: %d agents", len(kids))
	}

	out, err := call("stop_agent", `{"agent":"`+planner.ID+`","reason":"started on the wrong model."}`)
	if err != nil || !strings.Contains(out, "Stopped "+planner.ID) {
		t.Fatalf("stop: %q %v", out, err)
	}
	k, _ := e.st.Thread(planner.ID)
	if k.Status != "stopped" || !e.userStopped(k) {
		t.Fatalf("not stopped on purpose: %s", k.Status)
	}
	waiting, _ := e.st.WaitingMail(planner.ID)
	var bodies []string
	for _, m := range waiting {
		bodies = append(bodies, m.Body)
	}
	all := strings.Join(bodies, "\n")
	if !strings.Contains(all, "also check the cache") {
		t.Errorf("the user's message to it went: %q", all)
	}
	if !strings.Contains(all, "stopped you: started on the wrong model. Don't") {
		t.Errorf("no note with the reason: %q", all)
	}
	shown := false
	evs, _ := e.st.Events("", planner.ID, 0, 1000)
	for _, ev := range evs {
		shown = shown || ev.Type == "agent_message" && strings.Contains(string(ev.Payload), "Stopped: started on the wrong model.")
	}
	if !shown {
		t.Error("its chat doesn't show why it was stopped")
	}
	if out, err := call("stop_agent", `{"agent":"`+planner.ID+`","reason":"again"}`); err != nil || !strings.Contains(out, "stopped already") {
		t.Fatalf("stopped twice: %q %v", out, err)
	}
	// once stopped, the task can go out again
	if out, err := call("spawn_agent", `{"role":"planner","task":"Plan the faster query"}`); err != nil || !strings.Contains(out, "Started agent") {
		t.Fatalf("after the stop: %q %v", out, err)
	}
}

// stop_agent stops only the chat's own agents, with a reason; a consult agent ends by
// itself, and a consult and an agent get no stop_agent.
func TestStopAgentRefusals(t *testing.T) {
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	other := contextChat(t, e, "chat", "")
	mine := stateAgentFor(t, e, lead, "backend", "running", "Build it")
	theirs := stateAgentFor(t, e, other, "backend", "running", "Build it")
	failed := stateAgentFor(t, e, lead, "docs", "error", "Write docs")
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
	if out, err := call("stop_agent", `{"agent":"`+failed.ID+`","reason":"x"}`); err != nil || !strings.Contains(out, "failed already") {
		t.Errorf("a failed agent: %q %v", out, err)
	}
	if k, _ := e.st.Thread(failed.ID); k.Status != "error" {
		t.Errorf("a failed agent became %s", k.Status)
	}
	if k, _ := e.st.Thread(theirs.ID); k.Status != "running" {
		t.Errorf("another chat's agent is %s", k.Status)
	}
	if k := e.sameTaskAgent(lead, "Write docs"); k != nil {
		t.Errorf("a failed agent counts: %s", k.ID)
	}

	// who has the tool: chats that start agents, not an agent or a consult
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
	if has(consult) {
		t.Error("a consult has stop_agent")
	}
}
