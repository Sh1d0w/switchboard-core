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

func TestRefreshThreshold(t *testing.T) {
	for _, c := range []struct {
		limit int
		want  int64
	}{{1_048_576, 150_000}, {200_000, 120_000}, {128_000, 76_800}, {64_000, 0}, {0, 0}} {
		if got := refreshThreshold(c.limit); got != c.want {
			t.Errorf("refreshThreshold(%d) = %d, want %d", c.limit, got, c.want)
		}
	}
}

// A coordinator past the threshold: its next turn starts a fresh session (once), and that
// turn's prompt begins with the project's state and the recent conversation, then the message
// the turn is for (once). Finished work isn't in it. Pending until the turn starts with it.
func TestCoordinatorRefreshesAtTheStartOfATurn(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	working := contextChat(t, e, "sub", lead.ID)
	_ = e.st.SetThreadField(working.ID, "title", "Fix the login redirect")
	_ = e.st.SetThreadField(working.ID, "status", "running")
	defer func(d time.Duration) { finishedFull = d }(finishedFull)
	finishedFull = -time.Minute // (they finished "over an hour ago")
	// finished agents: counted, never listed
	for i := 0; i < 3; i++ {
		done := contextChat(t, e, "sub", lead.ID)
		_ = e.st.SetThreadField(done.ID, "title", "OLDFINISHED task")
		_ = e.SetArchived(done.ID, true)
		_ = e.st.SetThreadField(done.ID, "status", "done")
	}
	items, _ := json.Marshal([]map[string]string{{"content": "Ship the login fix", "status": "in_progress"}, {"content": "Old merged work", "status": "completed"}})
	_ = e.st.SetTodos(lead.ID, items)
	_ = e.st.PutInbox(&store.InboxItem{ID: "ib_q1", ProjectID: lead.ProjectID, ThreadID: working.ID, Kind: "question", Body: "Keep the old redirect for API clients?"})

	rt, err := e.runtime(lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, lead.ID)
	next := func() (Command, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil).WithContext(ctx))
		var c Command
		if rec.Code != 200 || json.NewDecoder(rec.Body).Decode(&c) != nil {
			return c, false
		}
		return c, true
	}
	events := func(evs ...string) {
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/events", strings.NewReader("["+strings.Join(evs, ",")+"]")))
		if rec.Code != 204 {
			t.Fatalf("events: %d %s", rec.Code, rec.Body)
		}
	}
	e.statsMu.Lock()
	e.stats[lead.ID] = ChatStats{Model: lead.ModelID, Context: 290_000, Limit: 1_048_576}
	e.statsMu.Unlock()

	// the user writes while the last turn finishes (its reply comes after the message: kept),
	// the chat's narration between steps gives way to its last word
	e.Emit(lead.ProjectID, lead.ID, "assistant_text", map[string]string{"text": "NARRATION: starting agents"}, false)
	if err := e.PostUserMessage(lead.ID, "NEWREQUEST: how is the login fix going?", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	e.Emit(lead.ProjectID, lead.ID, "assistant_text", map[string]string{"text": "LASTREPLY: two agents are on it"}, false)
	// the restart comes first, before any mail is taken
	c, ok := next()
	if !ok || c.Type != "restart" || c.Preface != "" {
		t.Fatalf("the runner got %+v %v, want a restart", c, ok)
	}
	if cur, _ := e.st.Thread(lead.ID); cur.SessionID != "" {
		t.Errorf("the old session would be resumed: %q", cur.SessionID)
	}
	if countOf(eventTypes(t, e, lead), contextRefreshed) != 1 {
		t.Errorf("events: %v", eventTypes(t, e, lead))
	}
	if n, _ := e.st.StartingMail(lead.ID); n != 1 {
		t.Fatalf("the message was taken before the restart: %d waiting", n)
	}

	// the restart is lost on the way (the runner never started a new session): asked again,
	// never the brief into the old session
	c, ok = next()
	if !ok || c.Type != "restart" {
		t.Fatalf("after a lost restart the runner got %+v %v", c, ok)
	}
	events(`{"type":"session","payload":{"id":"ses_fresh"}}`) // (the runner's new session)

	// then the turn: the brief, then the message, once
	c, ok = next()
	if !ok || c.Type != "prompt" {
		t.Fatalf("the runner got %+v %v, want the prompt", c, ok)
	}
	brief, msg, found := strings.Cut(c.Text, "[End of the refresh brief.]")
	if !found {
		t.Fatalf("no brief: %q", c.Text)
	}
	// (the agents, the question: in the state note every coordinator turn opens with, first)
	if !strings.HasPrefix(c.Text, "<switchboard-note key=") || strings.Index(c.Text, "</switchboard-note>") > strings.Index(c.Text, "[Switchboard context refresh]") {
		t.Errorf("the state note isn't first: %q", c.Text)
	}
	for _, want := range []string{"[Switchboard context refresh]", working.ID, "Fix the login redirect", "3 finished agents",
		"Ship the login fix", "Keep the old redirect for API clients?", "USER: OLDWORDS from before", "YOU: LASTREPLY"} {
		if !strings.Contains(brief, want) {
			t.Errorf("the brief lacks %q:\n%s", want, brief)
		}
	}
	// (OLDREPLY, the narration and LASTREPLY are one run of the chat's messages: its last word stays)
	for _, not := range []string{"OLDFINISHED", "Old merged work", "NEWREQUEST", "NARRATION", "OLDREPLY"} {
		if strings.Contains(brief, not) {
			t.Errorf("the brief has %q:\n%s", not, brief)
		}
	}
	if strings.Count(msg, "NEWREQUEST") != 1 {
		t.Errorf("the message isn't after the brief once: %q", msg)
	}

	// the turn starts with it: done; the next turn is ordinary, and no second refresh
	ids, _ := json.Marshal(c.MailIDs)
	events(`{"type":"run_started","payload":{"mail_ids":`+string(ids)+`}}`, `{"type":"run_finished","payload":{}}`)
	if e.refreshing(lead.ID) {
		t.Error("still pending after the turn started")
	}
	_ = e.PostUserMessage(lead.ID, "and the tests?", store.Grant{}, nil)
	c, ok = next()
	if !ok || c.Type != "prompt" || strings.Contains(c.Text, "context refresh") || !strings.Contains(c.Text, "[Switchboard] Project state now") {
		t.Fatalf("the next turn: %+v %v", c, ok)
	}
}

// No refresh for a chat that isn't a project's coordinator, a small window, or while a clear
// is pending; a /clear drops a pending refresh; a model switch meanwhile hands nothing over
// (the brief does); a server restart keeps it pending and restarts an adopted runner.
func TestRefreshOnlyWhenItShould(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	plain := contextChat(t, e, "chat", "")
	rt := &threadRT{id: lead.ID, ch: make(chan struct{})}
	set := func(id string, ctx int64, limit int) {
		e.statsMu.Lock()
		e.stats[id] = ChatStats{Context: ctx, Limit: limit}
		e.statsMu.Unlock()
	}
	set(plain.ID, 500_000, 1_048_576)
	if e.maybeRefresh(&threadRT{id: plain.ID, ch: make(chan struct{})}, plain) {
		t.Error("a plain chat refreshed")
	}
	set(lead.ID, 60_000, 64_000)
	if e.maybeRefresh(rt, lead) {
		t.Error("a small window refreshed")
	}
	set(lead.ID, 100_000, 1_048_576)
	if e.maybeRefresh(rt, lead) {
		t.Error("refreshed below the threshold")
	}
	set(lead.ID, 200_000, 1_048_576)
	_ = e.st.SetSetting(clearingKey(lead.ID), "1")
	if e.maybeRefresh(rt, lead) {
		t.Error("refreshed while a clear is pending")
	}
	_ = e.st.SetSetting(clearingKey(lead.ID), "")
	rt.push(Command{Type: "compact"})
	if e.maybeRefresh(rt, lead) {
		t.Error("refreshed with a compaction queued")
	}
	rt.popControl()
	if !e.maybeRefresh(rt, lead) || e.maybeRefresh(rt, lead) {
		t.Fatal("not once")
	}

	// a model switch meanwhile: no handoff brief of its own (the state brief has the history)
	pv, _ := e.st.CreateProvider("other", "openai-compatible", "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"n"}, nil)
	if err := e.SetModel(lead.ID, pv.ID+"/n"); err != nil {
		t.Fatal(err)
	}
	mails, _ := e.st.TakeMail(lead.ID, 20, false)
	for _, m := range mails {
		if strings.HasPrefix(m.Body, handoffLead) {
			t.Errorf("a handoff brief as well: %q", m.Body)
		}
	}

	// the server restarts: the adopted runner restarts too (it still has the old session)
	adopted, err := e.runtime(lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := adopted.popControl(); !ok || c.Type != "restart" {
		t.Errorf("an adopted runner got %+v %v", c, ok)
	}

	// /clear: nothing before it, no refresh brief either
	if _, err := e.ClearContext(lead.ID); err != nil {
		t.Fatal(err)
	}
	if e.refreshing(lead.ID) {
		t.Error("a clear left the refresh pending")
	}
}

// Only the newest relays wait for the coordinator's next turn.
func TestRelaysWaitingAreCapped(t *testing.T) {
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	helper := contextChat(t, e, "sub", lead.ID)
	for i := 0; i < maxWaitingRelays+5; i++ {
		e.relayToCoordinator(helper, "said "+strings.Repeat("x", i), 0)
	}
	mails, _ := e.st.InterjectMail(lead.ID, 100)
	if len(mails) != maxWaitingRelays || mails[0].Body != "said "+strings.Repeat("x", 5) {
		t.Fatalf("%d waiting, the first %q", len(mails), mails[0].Body)
	}
}

// Team status: agents at work and the recently finished in full; older finished ones counted,
// the latest few named, without their todos and steps.
func TestTeamStatusCountsOldFinishedAgents(t *testing.T) {
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	working := contextChat(t, e, "sub", lead.ID)
	_ = e.st.SetThreadField(working.ID, "title", "ACTIVEWORK")
	for i := 0; i < 60; i++ {
		old := contextChat(t, e, "sub", lead.ID)
		_ = e.st.SetThreadField(old.ID, "title", "OLDWORK")
		items, _ := json.Marshal([]map[string]string{{"content": "OLDTODO", "status": "completed"}})
		_ = e.st.SetTodos(old.ID, items)
		_ = e.SetArchived(old.ID, true)
	}
	defer func(d time.Duration) { finishedFull = d }(finishedFull)
	finishedFull = -time.Minute // (all of them finished "over an hour ago")
	out, err := e.teamStatus(lead)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "ACTIVEWORK") || !strings.Contains(out, "60 agent(s)") ||
		strings.Count(out, "OLDWORK") != finishedListed || strings.Contains(out, "OLDTODO") {
		t.Errorf("team status:\n%s", out)
	}
}

// The history starts after a /clear, and a model switch leaves no old size to refresh for.
func TestRefreshHistoryAfterAClearAndASwitch(t *testing.T) {
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	e.Emit(lead.ProjectID, lead.ID, contextCleared, map[string]any{}, false)
	e.Emit(lead.ProjectID, lead.ID, "user_message", map[string]string{"text": "AFTERCLEAR question"}, false)
	if h := e.recentHistory(lead, nil); strings.Contains(h, "OLDWORDS") || !strings.Contains(h, "AFTERCLEAR") {
		t.Errorf("history: %q", h)
	}
	e.statsMu.Lock()
	e.stats[lead.ID] = ChatStats{Context: 300_000, Limit: 1_048_576}
	e.statsMu.Unlock()
	pv, _ := e.st.CreateProvider("other", "openai-compatible", "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"n"}, nil)
	if err := e.SetModel(lead.ID, pv.ID+"/n"); err != nil {
		t.Fatal(err)
	}
	cur, _ := e.st.Thread(lead.ID)
	if e.maybeRefresh(&threadRT{id: lead.ID, ch: make(chan struct{})}, cur) {
		t.Error("a fresh session after a model switch refreshed")
	}
	// while a refresh is pending, no handoff brief (the state brief has the conversation)
	_ = e.st.SetSetting(refreshKey(lead.ID), "1")
	if b := e.handoffBrief(lead.ID); b != "" {
		t.Errorf("a handoff brief while a refresh is pending: %q", b)
	}
}
