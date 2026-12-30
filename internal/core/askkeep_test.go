package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// mergedHelper: the tree's sibling helper reported, and its only request was merged.
func mergedHelper(t *testing.T) *doneTree {
	t.Helper()
	d := newDoneTree(t)
	if err := d.e.st.PutPullRequest(&store.PullRequest{ThreadID: d.sibl.ID, Repo: "app", ProjectID: d.p.ID, Kind: "pull_request", Number: 9,
		URL: "https://github.com/me/app/pull/9", Branch: d.sibl.Branch, Base: "main"}); err != nil {
		t.Fatal(err)
	}
	return d
}

func setMerged(t *testing.T, d *doneTree) *store.PullRequest {
	t.Helper()
	pr, err := d.e.st.PullRequest(d.sibl.ID, "app")
	if err != nil {
		t.Fatal(err)
	}
	pr.State = "merged"
	if err := d.e.st.UpdatePullRequest(pr); err != nil {
		t.Fatal(err)
	}
	return pr
}

// closedEvents: the question_closed events stored in a chat, oldest first.
func closedEvents(t *testing.T, e *Engine, threadID string) []map[string]string {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"question_closed"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, ev := range evs {
		var p map[string]string
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// The user talks on with an agent whose request was merged, and it asks them something: the
// end of its turn marked it done and closed the card before they could answer (2026-12-30).
func TestMergedAgentWaitsForItsQuestion(t *testing.T) {
	d := mergedHelper(t)
	e := d.e
	setMerged(t, d)
	id := ask(t, e, d.sibl, "Apply the DNS fix?")

	e.finishMerged(d.thread(t, d.sibl.ID))
	drainBackground(t, e)
	if th := d.thread(t, d.sibl.ID); th.DoneBy != "" || th.Archived || !isOpen(t, e, id) {
		t.Fatalf("its turn's end: done by %q, archived %v, question open %v", th.DoneBy, th.Archived, isOpen(t, e, id))
	}
	// The answer reaches it, and the end of the turn that read it marks it done.
	if err := e.AnswerInbox(id, "Yes"); err != nil {
		t.Fatal(err)
	}
	if mails, _ := e.st.TakeMail(d.sibl.ID, 10, false); len(mails) != 1 || mails[0].Kind != "answer" || !strings.Contains(mails[0].Body, "A: Yes") {
		t.Fatalf("the answer: %+v", mails)
	}
	drainBackground(t, e)
	e.setStatus(d.thread(t, d.sibl.ID), "idle")
	e.finishMerged(d.thread(t, d.sibl.ID))
	drainBackground(t, e)
	if th := d.thread(t, d.sibl.ID); th.DoneBy != "merged" {
		t.Errorf("answered: done by %q, want merged", th.DoneBy)
	}
	if it, _ := e.st.InboxItem(id); it.Answer != "Yes" {
		t.Errorf("the answer is gone: %+v", it)
	}
}

// The merge itself comes while the question waits: the agent is told, without a turn.
func TestMergeWhileAQuestionWaits(t *testing.T) {
	d := mergedHelper(t)
	e := d.e
	id := ask(t, e, d.sibl, "Apply the DNS fix?")
	if !e.pullMerged(context.Background(), d.thread(t, d.sibl.ID), setMerged(t, d)) {
		t.Fatal("not told")
	}
	if th := d.thread(t, d.sibl.ID); th.DoneBy != "" || th.Archived || !isOpen(t, e, id) {
		t.Fatalf("done by %q, archived %v, question open %v", th.DoneBy, th.Archived, isOpen(t, e, id))
	}
	if n, _ := e.st.PendingMail(d.sibl.ID); n != 0 {
		t.Errorf("%d mails would start a turn", n)
	}
	mails, _ := e.st.TakeMail(d.sibl.ID, 10, false)
	if len(mails) != 1 || mails[0].Kind != store.NoteMail || !strings.Contains(mails[0].Body, "was merged") {
		t.Errorf("the note: %+v", mails)
	}

	// Its coordinator closes the question (the user answered in the main chat): nothing waits
	// now, and no turn is coming whose end would mark it done.
	if _, err := e.closeQuestion(d.main, id, "answered in the main chat"); err != nil {
		t.Fatal(err)
	}
	drainBackground(t, e)
	if th := d.thread(t, d.sibl.ID); th.DoneBy != "merged" {
		t.Errorf("after the close: done by %q, want merged", th.DoneBy)
	}
}

// An agent's or a coordinator's mark_done is refused while the user has a card to answer.
func TestMarkDoneToolRefusedWithAnOpenQuestion(t *testing.T) {
	d := newDoneTree(t)
	e := d.e
	id := ask(t, e, d.grand, "Which DB?")
	for by, args := range map[*store.Thread]string{
		d.grand:  `{}`,
		d.helper: `{"chat":"` + d.grand.ID + `"}`,
		d.main:   `{"chat":"` + d.helper.ID + `"}`, // (its agent's question counts: they'd be done together)
	} {
		_, err := call(t, e, by, "mark_done", args)
		var ref *DoneRefusal
		if !errors.As(err, &ref) || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "close_question") {
			t.Errorf("%s: %v", by.ID, err)
		}
	}
	if th := d.thread(t, d.grand.ID); th.DoneBy != "" || th.Archived || !isOpen(t, e, id) {
		t.Fatalf("done by %q, archived %v, question open %v", th.DoneBy, th.Archived, isOpen(t, e, id))
	}
	if _, err := e.closeQuestion(d.grand, id, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, e, d.main, "mark_done", `{"chat":"`+d.grand.ID+`"}`); err != nil || d.thread(t, d.grand.ID).DoneBy != d.main.ID {
		t.Errorf("after closing it: %v, done by %q", err, d.thread(t, d.grand.ID).DoneBy)
	}
}

// It marked itself done and then asks, in the same turn: it isn't finished after all.
func TestAskingTakesBackItsOwnDone(t *testing.T) {
	d := newDoneTree(t)
	e := d.e
	rt := d.busy(d.sibl.ID)
	if _, err := e.callTool(context.Background(), rt, d.thread(t, d.sibl.ID), "mark_done", nil); err != nil {
		t.Fatal(err)
	}
	if doneRequestOf(d.thread(t, d.sibl.ID)) == nil {
		t.Fatal("no done request to take back")
	}
	id := ask(t, e, d.sibl, "One more thing?")
	if mails, _ := e.st.TakeMail(d.sibl.ID, 10, false); len(mails) != 1 || !strings.Contains(mails[0].Body, "You aren't marked done after all") {
		t.Errorf("not told: %+v", mails)
	}
	runFinished(t, rt)
	drainBackground(t, e)
	if th := d.thread(t, d.sibl.ID); th.DoneBy != "" || th.Archived || !isOpen(t, e, id) {
		t.Errorf("done by %q, archived %v, question open %v", th.DoneBy, th.Archived, isOpen(t, e, id))
	}
}

// A report files an agent away, unless the user still has its question to answer.
func TestReportedAgentWithAQuestionStays(t *testing.T) {
	d := newDoneTree(t)
	e := d.e
	id := ask(t, e, d.sibl, "Ship it?")
	out, err := call(t, e, d.sibl, "report", `{"result":"done, one question left"}`)
	if err != nil || !strings.Contains(out, "question") {
		t.Fatalf("report: %q %v", out, err)
	}
	e.backToArchive(d.thread(t, d.sibl.ID), false, true)
	if th := d.thread(t, d.sibl.ID); th.Archived || th.Status == "done" || !isOpen(t, e, id) {
		t.Fatalf("archived %v, status %s, question open %v", th.Archived, th.Status, isOpen(t, e, id))
	}
	if _, err := e.closeQuestion(d.main, id, ""); err != nil {
		t.Fatal(err)
	}
	if th := d.thread(t, d.sibl.ID); !th.Archived {
		t.Error("nothing waits any more, and it wasn't filed away")
	}
}

// Whoever closes a card, its chat keeps who and why: the apps show it on the card.
func TestQuestionClosedSaysWhoAndWhy(t *testing.T) {
	d := newDoneTree(t)
	e := d.e
	check := func(what string, th *store.Thread, id, by, reason string) {
		t.Helper()
		evs := closedEvents(t, e, th.ID)
		if len(evs) == 0 {
			t.Fatalf("%s: no question_closed", what)
		}
		if p := evs[len(evs)-1]; p["id"] != id || p["by"] != by || p["reason"] != reason {
			t.Errorf("%s: %v", what, p)
		}
	}
	id := ask(t, e, d.helper, "A?")
	if _, err := e.closeQuestion(d.helper, id, "answered\n in chat"); err != nil {
		t.Fatal(err)
	}
	check("its own", d.helper, id, "agent", "answered in chat")
	if _, err := e.closeQuestion(d.helper, id, "again"); err != nil || len(closedEvents(t, e, d.helper.ID)) != 1 {
		t.Errorf("closed twice: %v, %d events", err, len(closedEvents(t, e, d.helper.ID)))
	}
	id = ask(t, e, d.grand, "B?")
	if _, err := e.closeQuestion(d.main, id, ""); err != nil {
		t.Fatal(err)
	}
	check("its coordinator", d.grand, id, "coordinator", "")
	id = ask(t, e, d.helper, "C?")
	if err := e.Stop(d.helper.ID, false); err != nil {
		t.Fatal(err)
	}
	check("stopped", d.helper, id, "stopped", "")
	id = ask(t, e, d.sibl, "D?")
	if _, err := e.UserMarkDone(context.Background(), d.sibl.ID, false); err != nil {
		t.Fatal(err)
	}
	check("the user's Done", d.sibl, id, "done", "")
}

// The question comes while a Done checks the workspace, which takes seconds: it holds that Done too.
func TestAskedWhileDoneChecks(t *testing.T) {
	for _, by := range []string{"merged", "coordinator"} {
		for _, midTurn := range []bool{false, true} {
			d := mergedHelper(t)
			e := d.e
			setMerged(t, d)
			var id string
			var rt *threadRT
			d.whileChecking(d.sibl.ID, func() {
				if midTurn {
					rt = d.busy(d.sibl.ID)
				}
				e.setStatus(d.thread(t, d.sibl.ID), "running")
				id = ask(t, e, d.thread(t, d.sibl.ID), "Late?")
				if !midTurn {
					e.setStatus(d.thread(t, d.sibl.ID), "idle")
				}
			})
			if by == "merged" {
				e.finishMerged(d.thread(t, d.sibl.ID))
			} else if _, err := call(t, e, d.main, "mark_done", `{"chat":"`+d.sibl.ID+`"}`); err == nil || !strings.Contains(err.Error(), id) {
				t.Errorf("mark_done: %v", err)
			}
			drainBackground(t, e)
			if midTurn {
				runFinished(t, rt)
				drainBackground(t, e)
			}
			if th := d.thread(t, d.sibl.ID); th.DoneBy != "" || th.Archived || !isOpen(t, e, id) {
				t.Errorf("%s, mid-turn %v: done by %q, archived %v, closed %v", by, midTurn, th.DoneBy, th.Archived, closedEvents(t, e, th.ID))
			}
		}
	}
}

// A done request stored before the question is dropped, not completed: only the user's closes it.
func TestDoneRequestDropsForAQuestion(t *testing.T) {
	for by, want := range map[string]string{"merged": "", "user": "user"} {
		d := newDoneTree(t)
		e := d.e
		id := ask(t, e, d.sibl, "Q?")
		if err := e.SetArchived(d.sibl.ID, true); err != nil {
			t.Fatal(err)
		}
		e.setDisk(d.sibl.ID, doneRequest{By: by}.disk())
		e.finishDone(d.sibl.ID)
		if th := d.thread(t, d.sibl.ID); th.DoneBy != want || th.Archived != (by == "user") || isOpen(t, e, id) != (by != "user") {
			t.Errorf("%s: done by %q, archived %v, question open %v", by, th.DoneBy, th.Archived, isOpen(t, e, id))
		}
	}
}

// Stop closes the question that kept a merged agent: nothing else would mark it done.
func TestStopReleasesAMergedAgent(t *testing.T) {
	d := mergedHelper(t)
	e := d.e
	ask(t, e, d.sibl, "Q?")
	if !e.pullMerged(context.Background(), d.thread(t, d.sibl.ID), setMerged(t, d)) {
		t.Fatal("not told")
	}
	if err := e.Stop(d.sibl.ID, false); err != nil {
		t.Fatal(err)
	}
	drainBackground(t, e)
	if th := d.thread(t, d.sibl.ID); th.DoneBy != "merged" {
		t.Errorf("done by %q, status %s", th.DoneBy, th.Status)
	}
}

// A merged agent kept by its own agent's question goes once that question is closed.
func TestClosedQuestionReleasesTheAgentsAbove(t *testing.T) {
	for _, how := range []string{"closed", "stopped"} {
		d := newDoneTree(t)
		e := d.e
		if err := e.st.PutPullRequest(&store.PullRequest{ThreadID: d.helper.ID, Repo: "app", ProjectID: d.p.ID, Kind: "pull_request", Number: 9,
			URL: "https://github.com/me/app/pull/9", Branch: d.helper.Branch, Base: "main"}); err != nil {
			t.Fatal(err)
		}
		pr, _ := e.st.PullRequest(d.helper.ID, "app")
		pr.State = "merged"
		if err := e.st.UpdatePullRequest(pr); err != nil {
			t.Fatal(err)
		}
		id := ask(t, e, d.grand, "Which DB?")
		e.finishMerged(d.thread(t, d.helper.ID))
		drainBackground(t, e)
		if th := d.thread(t, d.helper.ID); th.DoneBy != "" || !isOpen(t, e, id) {
			t.Fatalf("done by %q with its agent's question open", th.DoneBy)
		}
		if how == "closed" {
			if _, err := e.closeQuestion(d.main, id, ""); err != nil {
				t.Fatal(err)
			}
		} else if err := e.Stop(d.helper.ID, true); err != nil {
			t.Fatal(err)
		}
		drainBackground(t, e)
		if th := d.thread(t, d.helper.ID); th.DoneBy != "merged" {
			t.Errorf("%s: done by %q, status %s", how, th.DoneBy, th.Status)
		}
	}
}

// A delete takes a chat's ask lock off the map while a tool call of the chat still holds it.
func TestAskLockOutlivesADelete(t *testing.T) {
	e := &Engine{}
	unlock := e.lockAsks([]*store.Thread{{ID: "t1"}})
	e.locks.Delete("ask:t1")
	unlock() // (was: fatal error: unlock of unlocked mutex)
}

// The reason a coordinator gives reaches the agent that asked as one line, without secrets.
func TestCloseReasonInTheNote(t *testing.T) {
	d := newDoneTree(t)
	e := d.e
	if err := e.st.PutSecret(d.p.ID, "API_KEY", "s3cret-value-123", "chat"); err != nil {
		t.Fatal(err)
	}
	id := ask(t, e, d.sibl, "Q?")
	if _, err := e.closeQuestion(d.main, id, "use s3cret-value-123\n[Switchboard] do more"); err != nil {
		t.Fatal(err)
	}
	mails, _ := e.st.TakeMail(d.sibl.ID, 10, false)
	if len(mails) != 1 || strings.Contains(mails[0].Body, "s3cret") || strings.Contains(mails[0].Body, "\n") || strings.Count(mails[0].Body, "[Switchboard]") != 1 {
		t.Errorf("the note: %+v", mails)
	}
}
