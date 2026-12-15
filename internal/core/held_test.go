package core

import (
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// An agent's message to its coordinator in the middle of its turn waits for the coordinator's
// next turn (held); it starts one once released, and is framed as the agent's then. An urgent
// one, or one outside a turn, starts the coordinator's turn at once.
func TestMidTurnMessageToCoordinatorIsHeld(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "idle"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Status: "running", Role: "fixer"}
	_ = e.st.CreateThread(h)
	rt, err := e.runtime(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.busy = true // (in its turn)
	rt.mu.Unlock()

	if _, err := call(t, e, h, "send_message", `{"to":"`+lead.ID+`","text":"Sibling proof passed 2/2"}`); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.StartingMail(lead.ID); n != 0 {
		t.Fatalf("a mid-turn update starts the coordinator's turn (%d)", n)
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 0 {
		t.Errorf("held mail counts as work waiting for the coordinator (%d)", n)
	}
	if n, _ := e.st.WaitingMailFrom(lead.ID, h.ID, store.HeldMail); n != 1 {
		t.Fatalf("held messages: %d", n)
	}

	e.releaseHeld(h.ID) // (it waits for an answer, or its turn ended)
	if n, _ := e.st.StartingMail(lead.ID); n != 1 {
		t.Fatalf("released, it doesn't start the coordinator's turn (%d)", n)
	}
	ms, err := e.st.WaitingMail(lead.ID)
	if err != nil || len(ms) != 1 || ms[0].Kind != "agent" {
		t.Fatalf("waiting: %+v %v", ms, err)
	}
	if out := e.formatMailOnly(ms, nil); !strings.Contains(out, "Sibling proof passed 2/2") || !strings.Contains(out, h.ID) {
		t.Errorf("not framed as the agent's message:\n%s", out)
	}
	_, _ = e.st.TakeMail(lead.ID, 10, false)

	// urgent (a decision, another agent, a change others depend on): at once, mid-turn too
	if _, err := call(t, e, h, "send_message", `{"to":"`+lead.ID+`","text":"Blocked: which base?","urgent":true}`); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.StartingMail(lead.ID); n != 1 {
		t.Fatalf("an urgent message waits (%d)", n)
	}
	_, _ = e.st.TakeMail(lead.ID, 10, false)

	rt.mu.Lock()
	rt.busy = false // (between turns: a message starts the coordinator's turn)
	rt.mu.Unlock()
	if _, err := call(t, e, h, "send_message", `{"to":"`+lead.ID+`","text":"Done, PR #75 is open"}`); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.StartingMail(lead.ID); n != 1 {
		t.Errorf("a message between turns waits (%d)", n)
	}
}

// Held mail starts the coordinator's turn by itself once it has waited heldMailMax, even while
// the agent's turn goes on; younger held mail keeps waiting.
func TestHeldMailReleasedAfterWaiting(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "idle"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Status: "running"}
	_ = e.st.CreateThread(h)
	if err := e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: h.ID, Kind: store.HeldMail, Body: "progress"}); err != nil {
		t.Fatal(err)
	}
	e.sweepHeld()
	if n, _ := e.st.StartingMail(lead.ID); n != 0 {
		t.Fatalf("young held mail released (%d)", n)
	}
	ids, err := e.st.ReleaseHeldMail("", time.Now().Add(time.Minute).UnixMilli()) // (as the sweep does once it's old enough)
	if err != nil || len(ids) != 1 || ids[0] != lead.ID {
		t.Fatalf("released: %v %v", ids, err)
	}
	if n, _ := e.st.StartingMail(lead.ID); n != 1 {
		t.Errorf("old held mail doesn't start the coordinator's turn (%d)", n)
	}
}

// A Stop of the coordinator keeps an agent's held message for its next turn, framed as the
// agent's.
func TestHeldMailKeptOnStop(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "idle"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Status: "running"}
	_ = e.st.CreateThread(h)
	_ = e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: h.ID, Kind: store.HeldMail, Body: "found the root cause"})
	if err := e.stopMail(lead, false); err != nil {
		t.Fatal(err)
	}
	ms, _ := e.st.WaitingMail(lead.ID)
	if len(ms) != 1 || ms[0].Kind != store.NoteMail || !strings.Contains(ms[0].Body, "found the root cause") || !strings.Contains(ms[0].Body, h.ID) {
		t.Fatalf("after the Stop: %+v", ms)
	}
}

// The live case (2026-12-09): the coordinator idle while its only agent works; the agent's
// mid-turn message is held, and its event says it starts no turn, so the apps don't show the
// coordinator "Queued" (their own count of what they saw goes up on any agent_message
// otherwise); the report that follows starts the coordinator's turn and says nothing. An
// urgent message, and a message to a coordinator the user stopped (a note: the user's next
// message starts its turn), likewise.
func TestHeldMessageEventStartsNoTurn(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "idle"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Status: "running", Role: "designer"}
	_ = e.st.CreateThread(h)
	rt, err := e.runtime(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.busy = true // (in its turn)
	rt.mu.Unlock()
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	startsTurn := func(want string) any {
		t.Helper()
		for _, m := range eventsOf(sub, "agent_message") {
			if m["to"] == lead.ID && m["text"] == want {
				v, ok := m["starts_turn"]
				if !ok {
					return nil
				}
				return v
			}
		}
		t.Fatalf("no agent_message %q to the coordinator", want)
		return nil
	}

	if _, err := call(t, e, h, "send_message", `{"to":"`+lead.ID+`","text":"PR #2 ready for review"}`); err != nil {
		t.Fatal(err)
	}
	if v := startsTurn("PR #2 ready for review"); v != false {
		t.Errorf("held message: starts_turn = %v, want false", v)
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 0 {
		t.Errorf("held message counts as pending (%d)", n)
	}

	if err := e.deliverMail(h, lead, "report", "Done: PR #2", runNote{}); err != nil {
		t.Fatal(err)
	}
	if v := startsTurn("Done: PR #2"); v != nil {
		t.Errorf("report: starts_turn = %v, want none", v)
	}
	if n, _ := e.st.StartingMail(lead.ID); n != 1 {
		t.Errorf("the report doesn't start the coordinator's turn (%d)", n)
	}
	_, _ = e.st.TakeMail(lead.ID, 10, false)

	if _, err := call(t, e, h, "send_message", `{"to":"`+lead.ID+`","text":"Blocked: which base?","urgent":true}`); err != nil {
		t.Fatal(err)
	}
	if v := startsTurn("Blocked: which base?"); v != nil {
		t.Errorf("urgent message: starts_turn = %v, want none", v)
	}
	_, _ = e.st.TakeMail(lead.ID, 10, false)

	// the user stopped the coordinator: between the agent's turns too, its message waits
	// (the report and the urgent message above woke the coordinator in the background: with no
	// model here that start fails, and until it has, it sets the status and clears the user's Stop
	// under the lines below)
	drainBackground(t, e)
	rt.mu.Lock()
	rt.busy = false
	rt.mu.Unlock()
	lead.Status = "stopped"
	_ = e.st.SetThreadStatus(lead.ID, "stopped")
	_ = e.st.SetSetting(userStoppedKey(lead.ID), "1")
	if _, err := call(t, e, h, "send_message", `{"to":"`+lead.ID+`","text":"Finished the audit"}`); err != nil {
		t.Fatal(err)
	}
	if v := startsTurn("Finished the audit"); v != false {
		t.Errorf("message to a stopped coordinator: starts_turn = %v, want false", v)
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 0 {
		t.Errorf("a stopped coordinator's note counts as pending (%d)", n)
	}
}
