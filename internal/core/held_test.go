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
	if err := e.stopMail(lead); err != nil {
		t.Fatal(err)
	}
	ms, _ := e.st.WaitingMail(lead.ID)
	if len(ms) != 1 || ms[0].Kind != store.NoteMail || !strings.Contains(ms[0].Body, "found the root cause") || !strings.Contains(ms[0].Body, h.ID) {
		t.Fatalf("after the Stop: %+v", ms)
	}
}
