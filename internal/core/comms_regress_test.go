package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func commsLeadMail(e *Engine, id string) (bodies []string) {
	ms, _ := e.st.TakeMail(id, 50, false)
	for _, m := range ms {
		bodies = append(bodies, m.Kind+": "+m.Body)
	}
	return
}

// commsTurn starts a turn of chat id with all its waiting mail, as the runner would.
func commsTurn(t *testing.T, e *Engine, rt *threadRT, id string) {
	t.Helper()
	ms, _ := e.st.TakeMail(id, 20, true)
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = fmt.Sprint(m.ID)
	}
	postEvents(t, rt, `{"type":"run_started","payload":{"mail_ids":[`+strings.Join(ids, ",")+`]}}`)
}

func commsHelperRT(t *testing.T, a *advisorSetup) *threadRT {
	t.Helper()
	fake := installFakeDocker(t)
	rt, err := a.e.runtime(a.helper.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, a.e, a.helper.ID)
	return rt
}

// F1: a coordinator whose container was idle-paused has status "stopped", the same as one the
// user stopped: the note of the user's delete doesn't wake it.
func TestCommsIdlePausedCoordinatorIsWoken(t *testing.T) {
	installFakeDocker(t)
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	_ = d.e.st.SetThreadStatus(d.main.ID, "idle")
	rt := &threadRT{id: d.main.ID, ch: make(chan struct{}), machine: store.LocalMachine, lastWork: time.Now().Add(-3 * time.Hour)}
	d.e.mu.Lock()
	d.e.rts[d.main.ID] = rt
	d.e.mu.Unlock()
	d.e.reconcileOne(context.Background(), d.main.ID, rt, true, 30*time.Minute) // the idle stop
	if x := d.thread(t, d.main.ID); x.Status != "stopped" {
		t.Fatalf("setup: status %s", x.Status)
	}
	items, _ := json.Marshal([]map[string]string{{"content": "Await the bootstrap agent", "status": "in_progress"}})
	_ = d.e.st.SetTodos(d.main.ID, items)
	d.e.DeleteChatLogged(d.sibl.ID) // (hadn't reported: the coordinator waits on it)
	var in leadInbox
	var got []store.Mail
	eventually(t, "a note", func() bool { got = in.take(d.e, d.main.ID); return len(got) > 0 })
	if got[0].Kind != "system" {
		t.Errorf("an idle-paused coordinator (never stopped by the user) wasn't woken: kind %q", got[0].Kind)
	}
}

// F2: the user's answer on a question card makes the agent's turn "the user's": when it ends
// without a report its coordinator isn't told. (Control: the same after a coordinator's message.)
func TestCommsAnswerTurnEndingSilentlyReachesCoordinator(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	rt := commsHelperRT(t, a)
	silent := func() bool {
		for _, b := range commsLeadMail(e, a.lead.ID) {
			if strings.Contains(b, "ended its turn without reporting") {
				return true
			}
		}
		return false
	}
	// control
	if err := e.deliver(a.lead, a.helper, "agent", "Add the endpoint."); err != nil {
		t.Fatal(err)
	}
	commsTurn(t, e, rt, a.helper.ID)
	postEvents(t, rt, `{"type":"run_finished","payload":{"stop_reason":"end_turn"}}`)
	if !silent() {
		t.Fatal("control: a silent end after the coordinator's message wasn't told")
	}
	// the agent asks, ends its turn; the user answers on the card
	it := &store.InboxItem{ProjectID: a.p.ID, ThreadID: a.helper.ID, Kind: "question", Body: "Postgres or SQLite?"}
	if err := e.st.PutInbox(it); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInbox(it.ID, "Postgres"); err != nil {
		t.Fatal(err)
	}
	commsTurn(t, e, rt, a.helper.ID)
	postEvents(t, rt, `{"type":"run_finished","payload":{"stop_reason":"end_turn"}}`)
	if x, _ := e.st.Thread(a.helper.ID); x.Status != "idle" || e.reportedSinceTask(x) {
		t.Fatalf("setup: %s", x.Status)
	}
	if !silent() {
		t.Error("the turn the user's card answer started ended without a report, and the coordinator wasn't told")
	}
}

// F3: an agent reports, its coordinator gives it more work while the same turn is still going
// (handed over mid-turn), and the turn ends without a new report: it's left "done" and the
// coordinator isn't told.
func TestCommsFollowUpInTheReportingTurn(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	rt := commsHelperRT(t, a)
	if err := e.deliver(a.lead, a.helper, "agent", "Add the endpoint."); err != nil {
		t.Fatal(err)
	}
	commsTurn(t, e, rt, a.helper.ID)
	h, _ := e.st.Thread(a.helper.ID)
	// its report (what the report tool does after its gates)
	if err := e.deliverMail(h, a.lead, "report", "Done: endpoint added.", runNote{}); err != nil {
		t.Fatal(err)
	}
	e.Emit(a.p.ID, a.lead.ID, "subagent_finished", map[string]string{"child": h.ID}, false)
	e.reportStatus(h, "done")
	_ = e.SetArchived(h.ID, true)
	commsLeadMail(e, a.lead.ID)
	// the coordinator answers at once with more work; the agent's turn is still going
	if err := e.deliver(a.lead, h, "agent", "Large files fail: fix that too."); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/interject", nil))
	if !strings.Contains(rec.Body.String(), "Large files fail") {
		t.Fatalf("setup: not handed over mid-turn: %s", rec.Body)
	}
	postEvents(t, rt, `{"type":"run_finished","payload":{"stop_reason":"end_turn"}}`)
	x, _ := e.st.Thread(h.ID)
	mails := commsLeadMail(e, a.lead.ID)
	t.Logf("after the turn: status %s archived %v reportedSinceTask %v; coordinator's mail: %q", x.Status, x.Archived, e.reportedSinceTask(x), mails)
	if x.Status == "done" {
		t.Errorf("the agent is %q with the follow-up unanswered", x.Status)
	}
	if len(mails) == 0 {
		t.Error("the coordinator wasn't told the follow-up ended without a report")
	}
	note, _ := e.stateNote(a.lead)
	for _, ln := range strings.Split(note, "\n") {
		if strings.Contains(ln, h.ID) {
			t.Logf("state note row: %s", ln)
		}
	}
}

// F4: the user stops the coordinator (its turn) while an agent's report waits for it: the
// report is dropped with the user's queued messages.
func TestCommsStopKeepsQueuedReports(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	if err := d.e.deliverMail(d.helper, d.main, "report", "Done: the migration is in, PR #12.", runNote{}); err != nil {
		t.Fatal(err)
	}
	_ = d.e.st.PutMail(&store.Mail{ThreadID: d.main.ID, Kind: "system", Body: "[Switchboard] The pull request #12 of your agent was merged"})
	if err := d.e.UserStop(d.main.ID, false); err != nil {
		t.Fatal(err)
	}
	got, _ := d.e.st.TakeMail(d.main.ID, 20, false)
	if len(got) != 2 {
		t.Errorf("after the user's Stop the coordinator has %d of 2 messages from its agents/Switchboard left", len(got))
	}
}

// F5: the state note reads the coordinator's newest 400 spawn/message events: an agent kept
// open (idle with its request open) whose report is older than that is shown as never reported.
func TestCommsStateNoteForgetsOldReports(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	_ = e.st.SetThreadStatus(a.helper.ID, "idle")
	e.Emit(a.p.ID, a.lead.ID, "agent_message", map[string]string{"from": a.helper.ID, "to": a.lead.ID, "text": "Done, PR #3 open.", "kind": "report"}, false)
	e.Emit(a.p.ID, a.lead.ID, "subagent_finished", map[string]string{"child": a.helper.ID}, false)
	row := func() string {
		note, err := e.stateNote(a.lead)
		if err != nil {
			t.Fatal(err)
		}
		for _, ln := range strings.Split(note, "\n") {
			if strings.HasPrefix(ln, "- "+a.helper.ID) {
				return ln
			}
		}
		return ""
	}
	if r := row(); !strings.Contains(r, "reported") {
		t.Fatalf("setup: %s", r)
	}
	for i := 0; i < stateEventScan; i++ { // other agents' traffic since
		e.Emit(a.p.ID, a.lead.ID, "agent_message", map[string]string{"from": a.lead.ID, "to": "t_other", "text": "ping", "kind": "agent"}, false)
	}
	r := row()
	t.Logf("row: %s", r)
	if strings.Contains(r, "without a report") || !strings.Contains(r, "reported") || !strings.Contains(r, "asked:") {
		t.Errorf("the state note lost the agent's report and task")
	}
}

// F6: a machine removed with force: its agents in a turn are stopped, and their coordinator
// isn't told (reconcile, which tells it of a dead container, no longer sees them).
func TestCommsForcedMachineRemovalTellsCoordinator(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	m, _, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadMachine(a.helper.ID, m.ID)
	_ = e.st.SetThreadStatus(a.helper.ID, "running")
	rt := &threadRT{id: a.helper.ID, ch: make(chan struct{}), machine: m.ID, lastWork: time.Now(), busy: true}
	e.mu.Lock()
	e.rts[a.helper.ID] = rt
	e.mu.Unlock()
	if _, err := e.RemoveMachine(m.ID, true); err != nil {
		t.Fatal(err)
	}
	x, _ := e.st.Thread(a.helper.ID)
	// what the next reconcile tick sees
	e.mu.Lock()
	_, live := e.rts[a.helper.ID]
	e.mu.Unlock()
	mails := commsLeadMail(e, a.lead.ID)
	t.Logf("agent status %s, runtime left %v, coordinator's mail %q", x.Status, live, mails)
	if len(mails) == 0 {
		t.Error("the agent was cut off mid-turn and its coordinator wasn't told")
	}
}
