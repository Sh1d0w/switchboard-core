package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// leadInbox collects what a coordinator is sent (the mail is taken as it comes).
type leadInbox struct {
	mu    sync.Mutex
	mails []store.Mail
}

func (l *leadInbox) take(e *Engine, id string) []store.Mail {
	got, _ := e.st.TakeMail(id, 20, false)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mails = append(l.mails, got...)
	return append([]store.Mail(nil), l.mails...)
}

func quickLeadNotes(t *testing.T, d time.Duration) {
	t.Helper()
	old := leadNoteDelay
	leadNoteDelay = d
	t.Cleanup(func() { leadNoteDelay = old })
}

// heldLeadNotes keeps changes untold until the test calls tellLead: the changes look at
// workspaces in Docker, which takes longer than any short delay on a busy machine.
func heldLeadNotes(t *testing.T) {
	t.Helper()
	quickLeadNotes(t, time.Hour)
	old := leadNoteMax
	leadNoteMax = time.Hour
	t.Cleanup(func() { leadNoteMax = old })
}

// hasReported makes a helper look as if it had reported on its task.
func hasReported(t *testing.T, e *Engine, h *store.Thread) {
	t.Helper()
	e.Emit(h.ProjectID, h.ParentID, "subagent_finished", map[string]string{"child": h.ID}, false)
	if !e.reportedSinceTask(h) {
		t.Fatal("test setup: not reported")
	}
}

// The user deletes an agent that was still on its task: its coordinator is woken with a note
// (its own agents went with it), a message to it says why it's gone, and the state note lists
// it as deleted lately.
func TestLeadToldOfUserDelete(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	d.e.DeleteChatLogged(d.helper.ID)
	var in leadInbox
	var got []store.Mail
	eventually(t, "a note", func() bool { got = in.take(d.e, d.main.ID); return len(got) > 0 })
	m := got[0]
	if m.Kind != "system" || !strings.Contains(m.Body, "deleted "+d.helper.ID) || !strings.Contains(m.Body, "1 agent(s)") ||
		!strings.Contains(m.Body, "Don't wait on them") { // (no todos open: nothing to update)
		t.Errorf("note: %s %q", m.Kind, m.Body)
	}
	raw, _ := json.Marshal(map[string]any{"to": d.helper.ID, "text": "status?"})
	_, err := d.e.callTool(context.Background(), nil, d.thread(t, d.main.ID), "send_message", raw)
	if err == nil || !strings.Contains(err.Error(), "the user deleted") {
		t.Errorf("message to it: %v", err)
	}
	note, err := d.e.stateNote(d.thread(t, d.main.ID))
	if err != nil || !strings.Contains(note, "Deleted by the user lately") || !strings.Contains(note, d.helper.ID) {
		t.Errorf("state note: %v\n%s", err, note)
	}
	if strings.Contains(note, d.grand.ID) {
		t.Error("its own agent is listed: only the coordinator's agents are")
	}
}

// Changes within the delay go in one note; agents that had reported, to a coordinator with
// nothing open, are news for its next turn (a note, no wake). What the coordinator does
// itself, and stopping an idle agent, say nothing.
func TestLeadNoteBatchesNews(t *testing.T) {
	heldLeadNotes(t)
	d := newDoneTree(t)
	hasReported(t, d.e, d.helper)
	hasReported(t, d.e, d.sibl)
	if err := d.e.UserSetArchived(d.helper.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := d.e.UserStop(d.sibl.ID, false); err != nil { // idle, nothing waiting: nothing to tell
		t.Fatal(err)
	}
	if _, err := d.e.UserMarkDone(context.Background(), d.sibl.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.e.MarkDone(context.Background(), d.grand.ID, d.helper.ID, false); err != nil { // its own coordinator's doing
		t.Fatal(err)
	}
	var in leadInbox
	if got := in.take(d.e, d.main.ID); len(got) != 0 {
		t.Fatalf("told before the delay passed: %+v", got)
	}
	d.e.tellLead(d.main.ID)
	d.e.tellLead(d.main.ID) // (nothing left to tell)
	got := in.take(d.e, d.main.ID)
	if len(got) != 1 {
		t.Fatalf("%d notes, want one: %+v", len(got), got)
	}
	m := got[0]
	if m.Kind != store.NoteMail || !strings.Contains(m.Body, "archived "+d.helper.ID) || !strings.Contains(m.Body, "marked "+d.sibl.ID) ||
		strings.Contains(m.Body, "stopped") {
		t.Errorf("note: %s %q", m.Kind, m.Body)
	}
	if got, _ := d.e.st.TakeMail(d.helper.ID, 5, false); len(got) != 0 {
		t.Errorf("the coordinator's own Done was told to it: %+v", got)
	}
}

// The user marks done an agent that hadn't reported: its coordinator, which keeps open todos,
// is woken and asked to update them; if that turn ends without an update, it's reminded once.
func TestLeadRemindedToUpdateTodos(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	items, _ := json.Marshal([]map[string]string{{"content": "Await the bootstrap agent", "status": "in_progress"}})
	_ = d.e.st.SetTodos(d.main.ID, items)
	if _, err := d.e.UserMarkDone(context.Background(), d.sibl.ID, false); err != nil {
		t.Fatal(err)
	}
	var note store.Mail
	eventually(t, "a note", func() bool {
		got, _ := d.e.st.TakeMail(d.main.ID, 5, true) // (handed to the runner)
		if len(got) == 0 {
			return false
		}
		note = got[0]
		return true
	})
	if note.Kind != "system" {
		t.Fatalf("not woken: %s %q", note.Kind, note.Body)
	}
	// the note's wake starts the coordinator, which fails here (the tree has no model): let that
	// settle first, or its "error" can land after the status set below (a load flake, 2026-12-11)
	eventually(t, "the wake's start to fail", func() bool { return d.thread(t, d.main.ID).Status == "error" })
	main := d.thread(t, d.main.ID)
	before, _ := d.e.st.PendingMail(main.ID) // (the note, in flight)
	d.e.leadTodosLeftOpen(main, "end_turn")  // the turn hasn't started with it yet: nothing
	if n, _ := d.e.st.PendingMail(main.ID); n != before {
		t.Fatal("reminded before the note was delivered")
	}
	if _, err := d.e.st.ConfirmMail(main.ID, []int64{note.ID}); err != nil {
		t.Fatal(err)
	}
	d.e.Emit(main.ProjectID, main.ID, "run_started", map[string]any{"mail_ids": []int64{note.ID}}, false)
	_ = d.e.st.SetThreadStatus(main.ID, "idle")
	main = d.thread(t, d.main.ID)
	d.e.leadTodosLeftOpen(main, "end_turn")
	got, _ := d.e.st.TakeMail(main.ID, 5, false)
	if len(got) != 1 || !strings.Contains(got[0].Body, "Await the bootstrap agent") {
		t.Fatalf("reminder: %+v", got)
	}
	d.e.leadTodosLeftOpen(main, "end_turn")
	if n, _ := d.e.st.PendingMail(main.ID); n != 0 {
		t.Error("reminded twice")
	}
}

// A turn that updated its list isn't reminded.
func TestLeadNotRemindedAfterAnUpdate(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	items, _ := json.Marshal([]map[string]string{{"content": "Ship it", "status": "pending"}})
	_ = d.e.st.SetTodos(d.main.ID, items)
	d.e.DeleteChatLogged(d.sibl.ID)
	var note store.Mail
	eventually(t, "a note", func() bool {
		got, _ := d.e.st.TakeMail(d.main.ID, 5, true)
		if len(got) == 0 {
			return false
		}
		note = got[0]
		return true
	})
	_, _ = d.e.st.ConfirmMail(d.main.ID, []int64{note.ID})
	d.e.Emit(d.p.ID, d.main.ID, "run_started", map[string]any{}, false)
	d.e.Emit(d.p.ID, d.main.ID, "todo_update", map[string]any{}, false)
	_ = d.e.st.SetThreadStatus(d.main.ID, "idle")
	d.e.leadTodosLeftOpen(d.thread(t, d.main.ID), "end_turn")
	if n, _ := d.e.st.PendingMail(d.main.ID); n != 0 {
		t.Error("reminded after updating its list")
	}
}

// The user stops an agent at work: its coordinator hears it, with its messages dropped.
func TestLeadToldOfUserStop(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	_ = d.e.st.SetThreadStatus(d.sibl.ID, "running")
	if err := d.e.UserStop(d.sibl.ID, false); err != nil {
		t.Fatal(err)
	}
	var in leadInbox
	var got []store.Mail
	eventually(t, "a note", func() bool { got = in.take(d.e, d.main.ID); return len(got) > 0 })
	if got[0].Kind != "system" || !strings.Contains(got[0].Body, "stopped "+d.sibl.ID) || !strings.Contains(got[0].Body, "dropped") {
		t.Errorf("note: %s %q", got[0].Kind, got[0].Body)
	}
}

// A coordinator the user stopped (or archived, or an automation's run) isn't started again by
// a note: it reads it with its next turn.
func TestLeadNoteDoesntStartAStoppedCoordinator(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	if err := d.e.UserStop(d.main.ID, false); err != nil {
		t.Fatal(err)
	}
	d.e.DeleteChatLogged(d.sibl.ID) // (hadn't reported: would wake it)
	var in leadInbox
	var got []store.Mail
	eventually(t, "a note", func() bool { got = in.take(d.e, d.main.ID); return len(got) > 0 })
	if got[0].Kind != store.NoteMail {
		t.Errorf("a stopped coordinator was woken: %s %q", got[0].Kind, got[0].Body)
	}
	if _, ok := d.e.leads.noted.Load(d.main.ID); ok {
		t.Error("its next turn would be checked for a todo update")
	}
}

// One change per agent: archived then deleted is told as deleted; done and brought back is
// no change at all.
func TestLeadNoteCoalesces(t *testing.T) {
	heldLeadNotes(t)
	d := newDoneTree(t)
	if err := d.e.UserSetArchived(d.sibl.ID, true); err != nil {
		t.Fatal(err)
	}
	d.e.DeleteChatLogged(d.sibl.ID)
	if _, err := d.e.UserMarkDone(context.Background(), d.grand.ID, false); err != nil { // (the helper's agent: the helper is told)
		t.Fatal(err)
	}
	if err := d.e.UserSetArchived(d.grand.ID, false); err != nil {
		t.Fatal(err)
	}
	d.e.tellLead(d.main.ID)
	d.e.tellLead(d.helper.ID)
	var in leadInbox
	got := in.take(d.e, d.main.ID)
	if len(got) != 1 {
		t.Fatalf("%d notes, want one: %+v", len(got), got)
	}
	if b := got[0].Body; strings.Count(b, d.sibl.ID) != 1 || !strings.Contains(b, "deleted "+d.sibl.ID) || strings.Contains(b, "archived") {
		t.Errorf("note: %q", b)
	}
	if got, _ := d.e.st.TakeMail(d.helper.ID, 5, false); len(got) != 0 {
		t.Errorf("done and brought back was told: %q", got[0].Body)
	}
}

// Stopping an idle agent that had reported says something only when the stop takes something
// it waited on (here, its timer).
func TestLeadToldOfAStopThatDropsATimer(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	hasReported(t, d.e, d.sibl)
	if err := d.e.UserStop(d.helper.ID, false); err != nil { // (hadn't reported: told)
		t.Fatal(err)
	}
	c, _ := d.e.changeOf(d.thread(t, d.sibl.ID), changeStopped, false)
	if c.waiting {
		t.Fatal("test setup: it had reported")
	}
	if _, err := d.e.timerTool(d.thread(t, d.sibl.ID), "set_timer", map[string]any{"note": "check the build", "in_minutes": float64(30)}); err != nil {
		t.Fatalf("set_timer: %v", err)
	}
	if err := d.e.UserStop(d.sibl.ID, false); err != nil {
		t.Fatal(err)
	}
	var in leadInbox
	var got []store.Mail
	eventually(t, "a note", func() bool {
		got = in.take(d.e, d.main.ID)
		return len(got) >= 2 || len(got) == 1 && strings.Contains(got[0].Body, d.sibl.ID)
	})
	all := ""
	for _, m := range got {
		all += m.Body
	}
	if !strings.Contains(all, "stopped "+d.helper.ID) || !strings.Contains(all, "stopped "+d.sibl.ID) {
		t.Errorf("notes: %q", all)
	}
}

// Archiving an agent in the middle of its turn doesn't stop it: the coordinator hears that it
// may still report, and isn't woken for it (open todos or not: the report comes anyway).
func TestLeadToldOfArchiveMidTurn(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	items, _ := json.Marshal([]map[string]string{{"content": "Await the div agent", "status": "in_progress"}})
	_ = d.e.st.SetTodos(d.main.ID, items)
	_ = d.e.st.SetThreadStatus(d.sibl.ID, "running")
	if err := d.e.UserSetArchived(d.sibl.ID, true); err != nil {
		t.Fatal(err)
	}
	var in leadInbox
	var got []store.Mail
	eventually(t, "a note", func() bool { got = in.take(d.e, d.main.ID); return len(got) > 0 })
	if got[0].Kind != store.NoteMail || !strings.Contains(got[0].Body, "may still report") {
		t.Errorf("note: %s %q", got[0].Kind, got[0].Body)
	}
}

// Switchboard's own idle pause also leaves a coordinator "stopped": unlike the user's Stop, it
// is no reason to keep it asleep, so a note that matters wakes it.
func TestLeadNoteWakesAnIdlePausedCoordinator(t *testing.T) {
	quickLeadNotes(t, 0)
	d := newDoneTree(t)
	main, _ := d.e.st.Thread(d.main.ID)
	d.e.setStatus(main, "stopped")  // (what reconcileOne does after the idle time)
	d.e.DeleteChatLogged(d.sibl.ID) // (hadn't reported: wakes it)
	var in leadInbox
	var got []store.Mail
	eventually(t, "a note", func() bool { got = in.take(d.e, d.main.ID); return len(got) > 0 })
	if got[0].Kind != "system" {
		t.Errorf("an idle-paused coordinator wasn't woken: %s", got[0].Kind)
	}
}

// The user's Stop lasts until the chat's next turn: Switchboard's notes about its agents (one
// died, one ended without a report) wait for that turn instead of starting one.
func TestUserStopKeepsTheCoordinatorAsleep(t *testing.T) {
	d := newDoneTree(t)
	if err := d.e.UserStop(d.main.ID, false); err != nil {
		t.Fatal(err)
	}
	sibl, _ := d.e.st.Thread(d.sibl.ID)
	d.e.tellParent(sibl, "[Switchboard] Your agent stopped in the middle of its work.")
	var in leadInbox
	got := in.take(d.e, d.main.ID)
	if len(got) != 1 || got[0].Kind != store.NoteMail {
		t.Fatalf("a coordinator the user stopped was woken: %+v", got)
	}
	main, _ := d.e.st.Thread(d.main.ID)
	d.e.setStatus(main, "running") // its next turn: the Stop is over
	d.e.setStatus(main, "idle")
	d.e.tellParent(sibl, "[Switchboard] again")
	if got := in.take(d.e, d.main.ID); len(got) == 0 || got[len(got)-1].Kind != "system" {
		t.Errorf("after its next turn it should be woken again: %+v", got)
	}
}
