package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestTeamStatus(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	if out, _ := e.teamStatus(lead); !strings.Contains(out, "no agents") {
		t.Fatalf("no agents yet: %q", out)
	}
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Role: "tester", Title: "Write the tests", Status: "running"}
	if err := e.st.CreateThread(h); err != nil {
		t.Fatal(err)
	}
	items, _ := json.Marshal([]map[string]string{{"content": "Unit tests", "status": "completed"}, {"content": "Edge cases", "status": "in_progress"}})
	if err := e.st.SetTodos(h.ID, items); err != nil {
		t.Fatal(err)
	}
	e.Emit(p.ID, h.ID, "tool_call", map[string]string{"title": "go test ./..."}, false)
	out, err := e.teamStatus(lead)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"tester", "Write the tests", "1 of 2 done", "[>] Edge cases", "ran: go test ./..."} {
		if !strings.Contains(out, want) {
			t.Errorf("team status lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Unit tests") { // (finished items are counted, not listed)
		t.Errorf("team status lists a finished item:\n%s", out)
	}

	// A message the helper received isn't one of its steps; its report is, through the
	// report tool (which also archives it: archived helpers stay in the team).
	if err := e.deliver(lead, h, "agent", "Also cover the empty input"); err != nil {
		t.Fatal(err)
	}
	items, _ = json.Marshal([]map[string]string{{"content": "Unit tests", "status": "completed"}, {"content": "Edge cases", "status": "completed"}})
	_ = e.st.SetTodos(h.ID, items) // (report needs them ticked)
	if _, err := e.callTool(context.Background(), nil, h, "report", json.RawMessage(`{"result":"All 12 tests pass on the branch"}`)); err != nil {
		t.Fatal(err)
	}
	out, err = e.teamStatus(lead)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "reported: All 12 tests pass on the branch") || !strings.Contains(out, "ran: go test ./...") {
		t.Errorf("team status lacks the report:\n%s", out)
	}
	if strings.Contains(out, "empty input") {
		t.Errorf("team status shows a message the helper received:\n%s", out)
	}
}

// wait_for_messages with helpers that all stopped working says so at once, instead of
// "wait again" after the timeout; a user's message among what came is marked as theirs.
func TestWaitWithIdleHelpers(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Role: "helper"}
	_ = e.st.CreateThread(h)
	e.setStatus(h, "idle")
	rt := &threadRT{id: lead.ID, ch: make(chan struct{})}
	wait := func(secs string) (string, time.Duration) {
		t.Helper()
		start := time.Now()
		out, err := e.callTool(context.Background(), rt, lead, "wait_for_messages", json.RawMessage(`{"timeout_seconds":`+secs+`}`))
		if err != nil {
			t.Fatal(err)
		}
		return out, time.Since(start)
	}
	if out, took := wait("30"); took > 5*time.Second || !strings.Contains(out, "don't wait again") {
		t.Fatalf("idle helpers (%s): %q", took, out)
	}
	// a message waiting to start it: it's on its way
	_ = e.st.PutMail(&store.Mail{ThreadID: h.ID, FromThread: lead.ID, Kind: "agent", Body: "go on"})
	if out, _ := wait("1"); !strings.Contains(out, "End your turn") {
		t.Fatalf("helper with mail waiting: %q", out)
	}
	_ = e.st.DropMail(h.ID)
	e.setStatus(h, "running")
	if out, _ := wait("1"); !strings.Contains(out, "End your turn") {
		t.Fatalf("running helper: %q", out)
	}
	// a helper whose start failed, with its task still waiting: nothing will come of it. Told
	// so a moment ago, the agent that waits again waits for its timeout instead of spinning.
	e.setStatus(h, "error")
	_ = e.st.PutMail(&store.Mail{ThreadID: h.ID, FromThread: lead.ID, Kind: "task", Body: "do it"})
	if out, took := wait("1"); took < 900*time.Millisecond || !strings.Contains(out, "don't wait again") {
		t.Fatalf("failed helper, asked again (%s): %q", took, out)
	}
	_ = e.st.DropMail(h.ID)
	_ = e.st.PutMail(&store.Mail{ThreadID: lead.ID, Kind: "user", Body: "drop the todo list"})
	if out, _ := wait("1"); !strings.Contains(out, "The user wrote to you") || !strings.Contains(out, "drop the todo list") {
		t.Fatalf("user's message: %q", out)
	}
}

// A coordinator that starts a helper without having said anything to the user that turn is
// reminded to (the user sees its words, not its helpers'); one that already did isn't.
func TestSpawnRemindsToAcknowledge(t *testing.T) {
	e := newTestEngine(t)
	m, _ := e.st.Machine(store.LocalMachine) // (helpers started here don't start a container)
	m.State = "draining"
	_ = e.st.UpdateMachine(m)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	rt := &threadRT{id: lead.ID, ch: make(chan struct{})}
	rt.ctl = e.ctlHandler(rt)
	events := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/events", strings.NewReader(body)))
	}
	events(`[{"type":"run_started","payload":{}}]`)
	out, err := e.callTool(context.Background(), rt, lead, "spawn_agent", json.RawMessage(`{"role":"fixer","task":"fix the pill"}`))
	if err != nil || !strings.Contains(out, "tell the user") {
		t.Fatalf("silent so far: %q %v", out, err)
	}
	events(`[{"type":"assistant_text","payload":{"message_id":"m1","text":"On it: a fixer is looking at the pill."}}]`)
	if out, _ := e.callTool(context.Background(), rt, lead, "spawn_agent", json.RawMessage(`{"role":"tester","task":"test it"}`)); strings.Contains(out, "tell the user") {
		t.Errorf("reminded though it had replied: %q", out)
	}
	events(`[{"type":"run_started","payload":{}}]`)
	if out, _ := e.callTool(context.Background(), rt, lead, "spawn_agent", json.RawMessage(`{"role":"x","task":"y"}`)); !strings.Contains(out, "tell the user") {
		t.Errorf("a new turn didn't start silent: %q", out)
	}
}

// A turn an agent ends without a word to its coordinator, before it reported, tells the
// coordinator (which doesn't wait in a loop any more); one that wrote to it doesn't.
func TestAgentEndingSilentlyTellsItsCoordinator(t *testing.T) {
	d := newDoneTree(t)
	h := d.sibl
	rt := d.busy(h.ID)
	d.e.Emit(d.p.ID, h.ID, "assistant_text", map[string]string{"text": "I give up on the build"}, false)
	d.e.setStatus(h, "running")
	runFinished(t, rt)
	mails, _ := d.e.st.TakeMail(d.main.ID, 10, false)
	if len(mails) != 1 || !strings.Contains(mails[0].Body, "without reporting") || !strings.Contains(mails[0].Body, "I give up on the build") {
		t.Fatalf("silent end: %+v", mails)
	}
	// it asked its coordinator something this turn: not silent
	ctlCall(t, rt, "POST", "/events", `[{"type":"run_started","payload":{}}]`)
	_ = d.e.deliver(d.thread(t, h.ID), d.thread(t, d.main.ID), "agent", "which branch?")
	_, _ = d.e.st.TakeMail(d.main.ID, 10, false)
	d.e.setStatus(h, "running")
	runFinished(t, rt)
	if mails, _ := d.e.st.TakeMail(d.main.ID, 10, false); len(mails) != 0 {
		t.Errorf("told though it had written: %+v", mails)
	}
}

// A note (news nothing needs doing about) doesn't start a turn by itself; it goes with the
// next real message.
func TestNotesWaitForATurn(t *testing.T) {
	d := newDoneTree(t)
	_ = d.e.st.PutMail(&store.Mail{ThreadID: d.main.ID, Kind: store.NoteMail, Body: "[Agent x: push approved and done]"})
	if n, _ := d.e.st.StartingMail(d.main.ID); n != 0 {
		t.Fatalf("a note starts a turn: %d", n)
	}
	_ = d.e.st.PutMail(&store.Mail{ThreadID: d.main.ID, Kind: "user", FromThread: "user", Body: "hi"})
	if n, _ := d.e.st.StartingMail(d.main.ID); n != 1 {
		t.Fatalf("starting mail: %d", n)
	}
	mails, _ := d.e.st.TakeMail(d.main.ID, 20, true)
	if out := d.e.formatMail(mails, nil); !strings.Contains(out, "push approved and done") || !strings.Contains(out, "hi") {
		t.Errorf("the note didn't go with the turn: %q", out)
	}
}
