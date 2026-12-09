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

// approve answers the chat's newest automation proposal.
func approveNewest(t *testing.T, e *Engine, threadID string) {
	t.Helper()
	its, _ := e.st.Inbox(true)
	for _, it := range its {
		if it.ThreadID == threadID && it.Kind == "approval" {
			if err := e.AnswerInbox(it.ID, "approve"); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("no proposal")
}

// An approved change saves only what the card listed: a pause the user made meanwhile makes
// it stale, and without one the switch (and every field not proposed) stays as it is.
func TestApprovedEditKeepsWhatItDidntPropose(t *testing.T) {
	e, p, main := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Cron: "0 9 * * *", Notify: "always"})
	turn(t, e, main, "user", "user")
	if _, err := tool(t, e, main, "automation_save", map[string]any{"id": x.ID, "cron": "0 10 * * *", "reason": "later"}); err != nil {
		t.Fatal(err)
	}
	if err := e.SetAutomationEnabled(x.ID, false, "user", ""); err != nil { // the user pauses it meanwhile
		t.Fatal(err)
	}
	approveNewest(t, e, main.ID)
	if cur, _ := e.st.Automation(x.ID); cur.Enabled || cur.Cron != "0 9 * * *" {
		t.Errorf("a paused automation was changed or switched back on: %+v", cur)
	}
	// proposed on a paused automation: approving changes the timetable, it stays paused
	turn(t, e, main, "user", "user")
	if _, err := tool(t, e, main, "automation_save", map[string]any{"id": x.ID, "cron": "0 11 * * *", "reason": "later"}); err != nil {
		t.Fatal(err)
	}
	approveNewest(t, e, main.ID)
	cur, _ := e.st.Automation(x.ID)
	if cur.Enabled || cur.Cron != "0 11 * * *" || cur.Notify != "always" {
		t.Errorf("approved: %+v", cur)
	}
	// switching on and off are new revisions
	rev := cur.Rev
	_ = e.SetAutomationEnabled(x.ID, true, "user", "")
	_ = e.SetAutomationEnabled(x.ID, true, "user", "") // (no change: same rev)
	if cur, _ := e.st.Automation(x.ID); cur.Rev != rev+1 {
		t.Errorf("rev %d after switching on, want %d", cur.Rev, rev+1)
	}
}

// Overlap counts any run still going, not only the newest one.
func TestOverlapLooksAtEveryRun(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Cron: "0 * * * *"})
	going := &store.AutomationRun{AutomationID: x.ID, ProjectID: p.ID, ThreadID: "t_going", Trigger: "schedule", Status: "running"}
	_ = e.st.AddRun(going)
	_ = e.st.AddRun(&store.AutomationRun{AutomationID: x.ID, ProjectID: p.ID, ThreadID: "t_hand", Trigger: "manual", Status: "done", Ended: 1})
	now := time.Now()
	for i := 1; i <= 3; i++ {
		e.dueAutomations(now.Add(time.Duration(i*61) * time.Minute))
	}
	runs, _ := e.st.Runs(x.ID, 0)
	if len(runs) != 3 || runs[0].Status != "skipped" || runs[0].Repeats != 3 {
		t.Errorf("skips: %+v", runs)
	}
	if got, _ := e.Automation(x.ID); got.RunningThread != "t_going" {
		t.Errorf("running_thread %q", got.RunningThread)
	}
}

// A helper's run ends with its report; a chat's run doesn't end while its helpers work.
func TestRunEndsWhenItsWorkDoes(t *testing.T) {
	e, p, _ := autoProject(t)
	// A run's chat starts in the background and fails there (no machine has the project's label),
	// setting its status to error: wait for that, so it can't overwrite the statuses set below.
	settled := func(th *store.Thread, _ *store.AutomationRun) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if c, err := e.st.Thread(th.ID); err == nil && c.Status == "error" {
				return
			}
			if time.Now().After(end) {
				t.Fatal("the chat's background start never failed")
			}
		}
	}
	h := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Helper"})
	th, run, _ := e.RunAutomation(h.ID)
	settled(th, run)
	e.statusChanged(th.ID, "running")
	e.statusChanged(th.ID, "idle") // its turn ended without a report
	if r, _ := e.st.Run(run.ID); r.Status != "running" {
		t.Errorf("helper run ended without its report: %s", r.Status)
	}
	e.statusChanged(th.ID, "done")
	if r, _ := e.st.Run(run.ID); r.Status != "done" {
		t.Errorf("helper run after its report: %s", r.Status)
	}

	c := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Chat", Mode: "chat"})
	ch, crun, _ := e.RunAutomation(c.ID)
	settled(ch, crun)
	helper := &store.Thread{ProjectID: p.ID, ParentID: ch.ID, Kind: "sub", Status: "running"}
	_ = e.st.CreateThread(helper)
	e.statusChanged(ch.ID, "running")
	_ = e.st.SetThreadStatus(ch.ID, "idle")
	e.statusChanged(ch.ID, "idle")
	if r, _ := e.st.Run(crun.ID); r.Status != "running" {
		t.Errorf("chat run ended while its helper works: %s", r.Status)
	}
	_ = e.st.SetThreadStatus(helper.ID, "done")
	e.statusChanged(helper.ID, "done") // the helper finishing ends it
	if r, _ := e.st.Run(crun.ID); r.Status != "done" {
		t.Errorf("chat run after its helper finished: %s", r.Status)
	}
}

// When clocks go back, a time in the repeated hour runs once.
func TestFallBackRunsOnce(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no tzdata")
	}
	got, _ := nextRuns("30 1 * * *", 0, "America/New_York", time.Date(2026, 10, 31, 12, 0, 0, 0, ny), 3)
	days := []int{}
	for _, g := range got {
		days = append(days, g.In(ny).Day())
	}
	if len(days) != 3 || days[0] != 1 || days[1] != 2 || days[2] != 3 {
		t.Errorf("fall back: %v", got)
	}
	// and the due check, from a run at the first 01:30
	first := time.Date(2026, 11, 1, 1, 30, 5, 0, ny)
	if next, _ := nextRuns("30 1 * * *", 0, "America/New_York", first, 1); next[0].In(ny).Day() != 2 {
		t.Errorf("after the first 01:30: %v", next)
	}
}

func TestRestoreIsTheUsersAndNewer(t *testing.T) {
	e, p, main := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID})
	_ = e.DeleteAutomation(x.ID, "user", "")
	def := *x
	def.CreatedBy, def.Approved, def.Rev = main.ID, 12345, 7
	back, err := e.RestoreAutomation(def)
	if err != nil || back.CreatedBy != "user" || back.Approved != 0 || back.Rev != 8 || back.Enabled {
		t.Errorf("restored: %v %+v", err, back)
	}
}

func TestRunThatNeverStarts(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Notify: "attention", Mode: "chat"})
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Automation: x.ID, Status: "starting"}
	_ = e.st.CreateThread(th)
	fresh := &store.AutomationRun{AutomationID: x.ID, ProjectID: p.ID, ThreadID: th.ID, Trigger: "schedule", Status: "starting"}
	_ = e.st.AddRun(fresh)
	e.reconcileRuns(true)
	if r, _ := e.st.Run(fresh.ID); r.Status != "starting" {
		t.Fatalf("too early: %s", r.Status)
	}
	th2 := &store.Thread{ProjectID: p.ID, Kind: "chat", Automation: x.ID, Status: "starting"}
	_ = e.st.CreateThread(th2)
	old := &store.AutomationRun{AutomationID: x.ID, ProjectID: p.ID, ThreadID: th2.ID, Trigger: "schedule", Status: "starting",
		Started: time.Now().Add(-startTimeout - time.Minute).UnixMilli()}
	_ = e.st.AddRun(old)
	e.reconcileRuns(false)
	if r, _ := e.st.Run(old.ID); r.Status != "start_failed" || !strings.Contains(r.Error, "didn't start") {
		t.Errorf("never started: %+v", r)
	}
	if ev := lastRunEvent(t, e, p.ID); ev["notify"] != true {
		t.Errorf("not told: %v", ev)
	}
}

// A one-off that ran can be renamed and edited; a new time arms it again.
func TestSpentOneOff(t *testing.T) {
	e, p, _ := autoProject(t)
	at := time.Now().Add(time.Hour)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, OnceAt: at.UnixMilli(), Mode: "chat"})
	e.dueAutomations(at.Add(time.Minute)) // it runs, and switches itself off
	cur, _ := e.st.Automation(x.ID)
	cur.OnceAt = time.Now().Add(-time.Minute).UnixMilli() // (its time has really passed)
	cur.LastRun = cur.OnceAt
	_ = e.st.UpdateAutomation(cur, -1)
	_ = e.st.AutomationDue(x.ID, cur.OnceAt, "", "")
	name := "Renamed"
	got, err := e.UpdateAutomation(x.ID, AutomationPatch{Name: &name}, -1, "")
	if err != nil || got.Name != name || got.Enabled {
		t.Fatalf("rename a spent one-off: %v %+v", err, got)
	}
	later := time.Now().Add(2 * time.Hour).UnixMilli()
	got, err = e.UpdateAutomation(x.ID, AutomationPatch{OnceAt: &later}, -1, "")
	if err != nil || !got.Enabled || len(got.Next) != 1 {
		t.Errorf("a new time: %v %+v", err, got)
	}
}

// The approval card's data says what the automation may do now (for the push warning).
func TestProposalCarriesTheToggles(t *testing.T) {
	e, p, main := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, AllowPR: true})
	turn(t, e, main, "user", "user")
	if _, err := tool(t, e, main, "automation_save", map[string]any{"id": x.ID, "task": "push more", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	evs, _ := e.st.Events(p.ID, main.ID, 0, 0)
	var card struct {
		Proposal, Before store.Automation
	}
	for _, ev := range evs {
		if ev.Type == "approval" {
			_ = json.Unmarshal(ev.Payload, &card)
		}
	}
	if !card.Proposal.AllowPR || !card.Before.AllowPR {
		t.Errorf("card %+v", card)
	}
}

// A run whose chat finished while the runs' follower had fallen behind (its events dropped)
// still ends: the follower looks at every run afresh once it hears it lagged.
func TestRunEndsAfterTheFollowerLagged(t *testing.T) {
	e, p, _ := autoProject(t)
	h := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Helper"})
	th, run, _ := e.RunAutomation(h.ID)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) { // (its background start fails first)
		if c, err := e.st.Thread(th.ID); err == nil && c.Status == "error" {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the chat's background start never failed")
		}
	}
	e.statusChanged(th.ID, "running")
	_ = e.st.SetThreadStatus(th.ID, "done") // (its "status" event was among those dropped)
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	sub.lagged.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.followRuns(ctx, sub)
	e.Emit(p.ID, "", "project", map[string]any{}, true) // (anything: it wakes the follower)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if r, _ := e.st.Run(run.ID); r.Status == "done" {
			return
		}
		if time.Now().After(end) {
			r, _ := e.st.Run(run.ID)
			t.Fatalf("run %s after the follower lagged", r.Status)
		}
	}
}

// Passes at once (the clock's and the lagged follower's) time a run that never started out
// once: one start_failed, one notice.
func TestRunTimesOutOnce(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Notify: "attention", Mode: "chat"})
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Automation: x.ID, Status: "starting"}
	_ = e.st.CreateThread(th)
	old := &store.AutomationRun{AutomationID: x.ID, ProjectID: p.ID, ThreadID: th.ID, Trigger: "schedule", Status: "starting",
		Started: time.Now().Add(-startTimeout - time.Minute).UnixMilli()}
	_ = e.st.AddRun(old)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); e.reconcileRuns(true) }()
	}
	wg.Wait()
	notices := 0
	evs, _ := e.st.Events(p.ID, "", 0, 0)
	for _, ev := range evs {
		if ev.Type == "automation" && strings.Contains(string(ev.Payload), "start_failed") {
			notices++
		}
	}
	if notices != 1 {
		t.Errorf("%d start_failed notices", notices)
	}
}
