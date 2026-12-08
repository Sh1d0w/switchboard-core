package core

import (
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func timerChat(t *testing.T, e *Engine, p *store.Project, kind, parent string) *store.Thread {
	t.Helper()
	th := &store.Thread{ProjectID: p.ID, Kind: kind, ParentID: parent, Status: "idle"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return th
}

// dueNow makes a timer due (its time passed while the agent was idle).
func dueNow(t *testing.T, e *Engine, id string) *store.Timer {
	t.Helper()
	tm, err := e.st.Timer(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.RescheduleTimer(id, time.Now().Add(-time.Second).UnixMilli(), tm.Fires); err != nil {
		t.Fatal(err)
	}
	tm.Due = time.Now().Add(-time.Second).UnixMilli()
	return tm
}

func timerMail(t *testing.T, e *Engine, threadID string) []store.Mail {
	t.Helper()
	ms, _ := e.st.TakeMail(threadID, 50, false)
	var out []store.Mail
	for _, m := range ms {
		if strings.HasPrefix(m.FromThread, "timer:") {
			out = append(out, m)
		}
	}
	return out
}

func setTimer(t *testing.T, e *Engine, th *store.Thread, args map[string]any) string {
	t.Helper()
	out, err := tool(t, e, th, "set_timer", args)
	if err != nil {
		t.Fatal(err)
	}
	tms, _ := e.st.Timers(th.ID)
	for _, tm := range tms {
		if strings.Contains(out, tm.ID) {
			return tm.ID
		}
	}
	t.Fatalf("no timer from %q", out)
	return ""
}

func TestTimerToolsAndLimits(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "tm"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := timerChat(t, e, p, "orchestrator", "")
	agent := timerChat(t, e, p, "sub", lead.ID)
	run := &store.Thread{ProjectID: p.ID, Kind: "chat", Automation: "au_x", Status: "idle"}
	if err := e.st.CreateThread(run); err != nil {
		t.Fatal(err)
	}
	offered := func(th *store.Thread) bool {
		for _, d := range e.toolsFor(th) {
			if d.Name == "set_timer" {
				return true
			}
		}
		return false
	}
	if !offered(lead) || !offered(agent) {
		t.Error("set_timer not offered to a coordinator or an agent")
	}
	if offered(run) {
		t.Error("set_timer offered to an automation's run")
	}
	e.trackRun(run.ID, 1)
	if runAgent := timerChat(t, e, p, "sub", run.ID); offered(runAgent) {
		t.Error("set_timer offered to an agent of an automation's run")
	}

	for _, bad := range []map[string]any{
		{"in_minutes": 10},                // no note
		{"note": "x", "in_minutes": 0},    // too soon
		{"note": "x", "in_minutes": 1441}, // too far
		{"note": "x", "in_minutes": 2.5},  // not whole
		{"note": "x", "in_minutes": 10, "repeat_every_minutes": 4},
		{"note": strings.Repeat("n", 301), "in_minutes": 10},
	} {
		if _, err := tool(t, e, agent, "set_timer", bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	for _, once := range []any{nil, 0} { // (what models send for "once")
		id := setTimer(t, e, agent, map[string]any{"note": "once", "in_minutes": 10, "repeat_every_minutes": once})
		if tm, _ := e.st.Timer(id); tm.EverySec != 0 || tm.MaxFires != 1 {
			t.Errorf("repeat %v: %+v", once, tm)
		}
		_ = e.st.DeleteTimer(id)
	}
	id := setTimer(t, e, agent, map[string]any{"note": "check the staging deploy", "in_minutes": 10, "repeat_every_minutes": 15})
	tm, _ := e.st.Timer(id)
	if life := tm.Expires - tm.Created; tm.EverySec != 900 || tm.MaxFires != timerMaxFires || life > timerLifetime.Milliseconds() || life < (timerLifetime-time.Second).Milliseconds() { // (created is stamped by the store, a moment later)
		t.Errorf("repeating timer: %+v", tm)
	}
	setTimer(t, e, agent, map[string]any{"note": "b", "in_minutes": 5})
	setTimer(t, e, agent, map[string]any{"note": "c", "in_minutes": 5})
	if _, err := tool(t, e, agent, "set_timer", map[string]any{"note": "d", "in_minutes": 5}); err == nil || !strings.Contains(err.Error(), "cancel one") {
		t.Errorf("a fourth timer: %v", err)
	}

	// cancel: its own only
	if _, err := tool(t, e, lead, "cancel_timer", map[string]any{"id": id}); err == nil {
		t.Error("cancelled another chat's timer")
	}
	if _, err := tool(t, e, agent, "cancel_timer", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Timer(id); err == nil {
		t.Error("cancelled timer still there")
	}

	// what the agent and its coordinator see
	if note := e.timersNote(agent); !strings.Contains(note, "Your timers") || !strings.Contains(note, "«b»") {
		t.Errorf("turn note: %q", note)
	}
	if e.timersNote(lead) != "" {
		t.Error("a chat without timers got a timers note")
	}
	block := e.stateBlock(lead)
	if !strings.Contains(block, agent.ID) || !strings.Contains(block, "waiting on its timer") {
		t.Errorf("state note doesn't show the wait:\n%s", block)
	}
}

func TestTimerFiresAndEnds(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "tm"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := timerChat(t, e, p, "orchestrator", "")
	agent := timerChat(t, e, p, "sub", lead.ID)

	// once: one message that starts a turn, then it's gone
	id := setTimer(t, e, agent, map[string]any{"note": "is the deploy green?", "in_minutes": 30})
	e.fireTimers(time.Now())
	if ms := timerMail(t, e, agent.ID); len(ms) != 0 {
		t.Fatalf("fired early: %v", ms)
	}
	dueNow(t, e, id)
	e.fireTimers(time.Now())
	ms := timerMail(t, e, agent.ID)
	if len(ms) != 1 || ms[0].Kind != "system" || !strings.Contains(ms[0].Body, "«is the deploy green?»") || !strings.Contains(ms[0].Body, "won't fire again") {
		t.Fatalf("fire: %+v", ms)
	}
	if _, err := e.st.Timer(id); err == nil {
		t.Error("a one-off timer outlived its fire")
	}

	// repeating: fires, waits again from now, merges a fire the chat hasn't taken yet
	id = setTimer(t, e, agent, map[string]any{"note": "poll the job", "in_minutes": 5, "repeat_every_minutes": 10})
	dueNow(t, e, id)
	now := time.Now()
	e.fireTimers(now)
	tm, err := e.st.Timer(id)
	if err != nil || tm.Fires != 1 || tm.Due != now.Add(10*time.Minute).UnixMilli() {
		t.Fatalf("after a fire: %+v %v", tm, err)
	}
	dueNow(t, e, id) // the first fire's message still waiting: the same news, not a second one
	e.fireTimers(time.Now())
	if n, _ := e.st.WaitingMailFrom(agent.ID, "timer:"+id, "system"); n != 1 {
		t.Errorf("waiting fires: %d, want 1", n)
	}
	if tm, _ = e.st.Timer(id); tm.Fires != 1 {
		t.Errorf("a merged fire counted: %d", tm.Fires)
	}
	// (the latest timer event: the chat the fire woke may add its own after it)
	if evs, _ := e.st.RecentEvents(agent.ID, []string{"timer"}, 1); len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"action":"moved"`) {
		t.Errorf("a merged fire's new time isn't told to the apps: %v", evs)
	}
	timerMail(t, e, agent.ID) // (taken)
	for i := 1; i < timerMaxFires; i++ {
		dueNow(t, e, id)
		e.fireTimers(time.Now())
		got := timerMail(t, e, agent.ID)
		if len(got) != 1 {
			t.Fatalf("fire %d: %d messages", i+1, len(got))
		}
		if i == timerMaxFires-1 && !strings.Contains(got[0].Body, "won't fire again") {
			t.Errorf("the last fire doesn't say so: %s", got[0].Body)
		}
	}
	if _, err := e.st.Timer(id); err == nil {
		t.Errorf("a timer outlived its %d fires", timerMaxFires)
	}

	// its lifetime ends it too
	id = setTimer(t, e, agent, map[string]any{"note": "late", "in_minutes": 5, "repeat_every_minutes": 600})
	e.fireTimers(time.Now().Add(23 * time.Hour)) // due; the next would be past its 24 hours
	if _, err := e.st.Timer(id); err == nil {
		t.Error("a timer outlived its lifetime")
	}
	timerMail(t, e, agent.ID)
}

// A chat's timers go with it: stopped by the user, finished, archived or deleted, never fired.
func TestTimersGoWithTheirChat(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "tm"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := timerChat(t, e, p, "orchestrator", "")
	for _, c := range []struct {
		name string
		end  func(th *store.Thread)
	}{
		{"stopped", func(th *store.Thread) { _ = e.Stop(th.ID, false) }},
		{"done", func(th *store.Thread) { _ = e.st.SetThreadStatus(th.ID, "done") }},
		{"marked done", func(th *store.Thread) { _ = e.SetArchived(th.ID, true); _, _ = e.st.SetThreadDone(th.ID, "user") }}, // (Mark done archives it)
		{"archived", func(th *store.Thread) { _ = e.SetArchived(th.ID, true) }},
		{"deleted", func(th *store.Thread) { _, _ = e.st.DeleteThreads([]string{th.ID}) }},
	} {
		agent := timerChat(t, e, p, "sub", lead.ID)
		id := setTimer(t, e, agent, map[string]any{"note": c.name, "in_minutes": 5})
		dueNow(t, e, id)
		c.end(agent)
		e.fireTimers(time.Now())
		if _, err := e.st.Timer(id); err == nil {
			t.Errorf("%s: the timer is still there", c.name)
		}
		if ms := timerMail(t, e, agent.ID); len(ms) != 0 {
			t.Errorf("%s: it fired: %v", c.name, ms)
		}
	}

	// a set_timer that lands after the user's Stop sets nothing
	stopped := timerChat(t, e, p, "sub", lead.ID)
	_ = e.Stop(stopped.ID, false)
	if _, err := tool(t, e, stopped, "set_timer", map[string]any{"note": "late", "in_minutes": 5}); err == nil {
		t.Error("a stopped chat set a timer")
	}

	// the user's cancel: gone, and the agent hears of it; with its next turn while it has
	// other timers to wait on, at once when that was its last (it decides what's next)
	agent := timerChat(t, e, p, "sub", lead.ID)
	id := setTimer(t, e, agent, map[string]any{"note": "x", "in_minutes": 5})
	id2 := setTimer(t, e, agent, map[string]any{"note": "y", "in_minutes": 5})
	if err := e.CancelTimer(lead.ID, id); err == nil {
		t.Error("cancelled through another chat")
	}
	if err := e.CancelTimer(agent.ID, id); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.StartingMail(agent.ID); n != 0 {
		t.Error("cancelling one of two timers started a turn")
	}
	ms, _ := e.st.TakeMail(agent.ID, 10, false)
	if len(ms) != 1 || ms[0].Kind != store.NoteMail || !strings.Contains(ms[0].Body, "cancelled your timer "+id) {
		t.Errorf("the agent wasn't told: %+v", ms)
	}
	if err := e.CancelTimer(agent.ID, id2); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.StartingMail(agent.ID); n != 1 {
		t.Error("cancelling the last timer it waited on didn't start its turn")
	}
}
