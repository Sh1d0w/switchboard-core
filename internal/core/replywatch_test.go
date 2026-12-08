package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The user's message mid-turn reaches the agent marked as theirs, asking for a line back; an
// agent that makes replyWaitCalls calls without a word is told once; one that answers isn't.
// The same todo list sent twice (the todo call, then OpenCode's plan) is one update.
func TestUserMessageMidTurnIsAnswered(t *testing.T) {
	a := newAdvisorSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)
	rt := &threadRT{id: h.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
	rt.ctl = a.e.ctlHandler(rt)
	a.e.mu.Lock()
	a.e.rts[h.ID] = rt
	a.e.mu.Unlock()
	post := func(typ, payload string) {
		t.Helper()
		b, _ := json.Marshal([]map[string]any{{"type": typ, "payload": json.RawMessage(payload)}})
		if code := ctlCall(t, rt, "POST", "/events", string(b)); code != http.StatusNoContent {
			t.Fatalf("events: %d", code)
		}
	}
	n := 0
	call := func() {
		n++
		post("tool_call", `{"id":"c`+string(rune('a'+n))+`","title":"ls","kind":"execute","status":"completed","input":"{}","output":"ok"}`)
	}
	interject := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/interject", strings.NewReader("{}")))
		var out struct{ Text string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Text
	}
	userSays := func(text string) {
		t.Helper()
		if err := a.e.st.PutMail(&store.Mail{ThreadID: h.ID, FromThread: "user", Kind: "user", Body: text}); err != nil {
			t.Fatal(err)
		}
	}
	post("run_started", `{"mail_ids":[]}`)
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()

	userSays("maybe consult advisor?")
	got := interject()
	if !strings.Contains(got, "[The user wrote this to you in this chat, just now]\nmaybe consult advisor?") ||
		!strings.Contains(got, "before your next tool call, reply to them") {
		t.Fatalf("the user's message isn't marked as theirs:\n%s", got)
	}
	call() // (the call that carried it)
	call()
	if got := interject(); strings.Contains(got, "haven't answered") {
		t.Fatalf("told too soon:\n%s", got)
	}
	call()
	if got := interject(); !strings.Contains(got, `The user wrote to you 3 tool calls ago ("maybe consult advisor?") and you haven't answered`) {
		t.Fatalf("not told after %d silent calls:\n%s", replyWaitCalls, got)
	}
	for i := 0; i < 5; i++ {
		call()
	}
	if got := interject(); strings.Contains(got, "haven't answered") {
		t.Fatalf("told twice:\n%s", got)
	}

	// answered: nothing more
	userSays("use the shared modifier")
	interject()
	post("assistant_text", `{"text":"Got it: switching to the shared modifier."}`)
	for i := 0; i < 5; i++ {
		call()
	}
	if got := interject(); strings.Contains(got, "haven't answered") {
		t.Fatalf("told though it answered:\n%s", got)
	}
	// an agent's message: no reply demanded in the chat
	if err := a.e.st.PutMail(&store.Mail{ThreadID: h.ID, FromThread: a.helper.ParentID, Kind: "agent", Body: "FYI"}); err != nil {
		t.Fatal(err)
	}
	if got := interject(); strings.Contains(got, "The user wrote this") || strings.Contains(got, "reply to them") {
		t.Fatalf("an agent's message read as the user's:\n%s", got)
	}

	// the same list twice: one update
	count := func() int {
		evs, _ := a.e.st.RecentEvents(h.ID, []string{"todo_update"}, 100)
		return len(evs)
	}
	before := count()
	post("todo_update", `{"call":"t1","items":[{"content":"Fix","status":"in_progress"}]}`)
	post("todo_update", `{"items":[{"content":"Fix","status":"in_progress"}]}`)
	if got := count() - before; got != 1 {
		t.Fatalf("the same list twice: %d updates", got)
	}
	post("todo_update", `{"items":[{"content":"Fix","status":"completed"}]}`)
	if got := count() - before; got != 2 {
		t.Fatalf("a changed list: %d updates", got)
	}
}

// The user's message that starts a turn wants a line back as much as one sent mid-turn: a
// coordinator that goes straight to its agents and waits on them is told.
func TestUserMessageStartingATurnIsAnswered(t *testing.T) {
	a := newAdvisorSetup(t)
	lead, _ := a.e.st.Thread(a.lead.ID)
	rt := &threadRT{id: lead.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
	rt.ctl = a.e.ctlHandler(rt)
	post := func(typ, payload string) {
		t.Helper()
		b, _ := json.Marshal([]map[string]any{{"type": typ, "payload": json.RawMessage(payload)}})
		if code := ctlCall(t, rt, "POST", "/events", string(b)); code != http.StatusNoContent {
			t.Fatalf("events: %d", code)
		}
	}
	nudge := func() string {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.loop.nudge
	}
	rt.userStarts([]store.Mail{{Kind: "user", Body: "well fix whatever has to be fixed\nand merge it"}})
	post("run_started", `{"mail_ids":[]}`)
	for i, title := range []string{"switchboard_send_message", "switchboard_wait_for_messages", "switchboard_send_message"} {
		post("tool_call", fmt.Sprintf(`{"id":"c%d","title":%q,"kind":"other","status":"completed","input":"{}","output":"ok"}`, i, title))
	}
	if !strings.Contains(nudge(), `The user wrote to you 3 tool calls ago ("well fix whatever has to be fixed")`) {
		t.Fatalf("not told: %q", nudge())
	}

	// a turn an agent's report started wants no line back; nor one where it answered at once
	rt.userStarts([]store.Mail{{Kind: "report", Body: "done"}})
	post("run_started", `{"mail_ids":[]}`)
	for i := 0; i < 5; i++ {
		post("tool_call", fmt.Sprintf(`{"id":"r%d","title":"switchboard_send_message","kind":"other","status":"completed","input":"{}","output":"ok"}`, i))
	}
	if strings.Contains(nudge(), "The user wrote to you") {
		t.Fatalf("a report's turn was told: %q", nudge())
	}
	rt.userStarts([]store.Mail{{Kind: "user", Body: "status?"}})
	post("run_started", `{"mail_ids":[]}`)
	post("assistant_text", `{"text":"On it: two testers are running."}`)
	for i := 0; i < 5; i++ {
		post("tool_call", fmt.Sprintf(`{"id":"s%d","title":"switchboard_team_status","kind":"other","status":"completed","input":"{}","output":"ok"}`, i))
	}
	if strings.Contains(nudge(), "The user wrote to you") {
		t.Fatalf("told though it answered: %q", nudge())
	}
}
