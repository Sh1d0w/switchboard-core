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

// todoList is a todo_update payload: each item "content=status".
func todoList(items ...string) json.RawMessage {
	var list []todoItem
	for _, it := range items {
		c, s, _ := strings.Cut(it, "=")
		list = append(list, todoItem{Content: c, Status: s})
	}
	b, _ := json.Marshal(map[string]any{"items": list})
	return b
}

// clocked: the engine's clock, moved by hand.
func clocked(a *advisorSetup) *time.Time {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	a.e.clock = func() time.Time { return now }
	return &now
}

// The PR review that prompted it: a list written at the start, then calls for half an hour.
// A note comes once both the calls and the time add up, names the item in progress, and asks
// for the list and for what the user should know; the counts start afresh after it, and a
// turn gets at most todoNudgesPerTurn.
func TestTodoWatchStaleList(t *testing.T) {
	a, h, rt := watchedHelper(t)
	now := clocked(a)
	a.e.watchTodos(rt, h, "todo_update", todoList("Fetch and read PR #18 diff=in_progress", "Review tests=pending", "Write review report=pending"))
	var notes []int
	for i := 1; i <= 400; i++ {
		*now = now.Add(30 * time.Second) // (a call every half minute: 25 calls are 12.5 minutes)
		a.e.watchTodos(rt, h, "tool_call", shCall(fmt.Sprintf("cat f%d", i), fmt.Sprintf("x%d", i)))
		if n := rt.takeNudge(); n != "" {
			notes = append(notes, i)
			if !strings.Contains(n, `hasn't changed in 25 tool calls (12 min). In progress: "Fetch and read PR #18 diff"`) ||
				!strings.Contains(n, "say it in a line or two") || !strings.Contains(n, "your chat") {
				t.Fatalf("call %d: %q", i, n)
			}
		}
	}
	if fmt.Sprint(notes) != "[25 50 75 100]" {
		t.Fatalf("notes at calls %v", notes)
	}
}

// Quick calls aren't a stale list until the time adds up too, nor is one long build; a todo
// update starts the count afresh, and so does a new turn.
func TestTodoWatchNeedsCallsAndTime(t *testing.T) {
	a, h, rt := watchedHelper(t)
	now := clocked(a)
	a.e.watchTodos(rt, h, "todo_update", todoList("Read the code=in_progress"))
	call := func(i int) string {
		a.e.watchTodos(rt, h, "tool_call", shCall(fmt.Sprintf("grep -n x f%d", i), "y"))
		return rt.takeNudge()
	}
	for i := 1; i <= 60; i++ { // 60 greps in a minute
		*now = now.Add(time.Second)
		if n := call(i); n != "" {
			t.Fatalf("quick calls: %q", n)
		}
	}
	*now = now.Add(8 * time.Minute)
	a.e.watchTodos(rt, h, "todo_update", todoList("Read the code=completed", "Fix it=in_progress")) // (just in time)
	for i := 1; i < todoStaleCalls; i++ {
		*now = now.Add(time.Minute) // (24 slow calls: long builds)
		if n := call(i); n != "" {
			t.Fatalf("call %d after the update: %q", i, n)
		}
	}
	if n := call(99); !strings.Contains(n, `In progress: "Fix it"`) {
		t.Fatalf("not reminded: %q", n)
	}
	// a new turn starts afresh, with the list the chat came in with
	_ = a.e.st.SetTodos(h.ID, []byte(`[{"content":"Fix it","status":"completed"},{"content":"Run the tests","status":"pending"}]`))
	a.e.loopWatch(rt, h, "run_started", nil)
	for i := 1; i < todoStaleCalls; i++ {
		*now = now.Add(time.Minute)
		if n := call(i); n != "" {
			t.Fatalf("call %d of a new turn: %q", i, n)
		}
	}
	if n := call(99); !strings.Contains(n, `next: "Run the tests"`) {
		t.Fatalf("new turn: %q", n)
	}
}

// Waiting doesn't count, nor does the todo tool; a list with nothing open, a coordinator and a
// memory tidy are left alone; an agent with no list is asked for one, a plain chat isn't.
func TestTodoWatchLeavesAlone(t *testing.T) {
	a, h, rt := watchedHelper(t)
	now := clocked(a)
	run := func(th *store.Thread, rt *threadRT, step json.RawMessage) string {
		for i := 0; i < 100; i++ {
			*now = now.Add(time.Minute)
			a.e.watchTodos(rt, th, "tool_call", step)
		}
		return rt.takeNudge()
	}
	a.e.watchTodos(rt, h, "todo_update", todoList("Wait for CI=in_progress"))
	for _, step := range []json.RawMessage{
		shCall("sleep 60; gh pr checks 3", "pending"), stepCall("switchboard_wait_for_messages", "other", nil, "none"),
		stepCall("todowrite", "other", nil, "ok"), stepCall("3 todos", "other", nil, "ok"),
	} {
		if n := run(h, rt, step); n != "" {
			t.Fatalf("%s: %q", step, n)
		}
	}
	// a CI poll in two calls: the wait, then the check it waited for
	for i := 0; i < 100; i++ {
		*now = now.Add(time.Minute)
		a.e.watchTodos(rt, h, "tool_call", shCall("sleep 60", ""))
		a.e.watchTodos(rt, h, "tool_call", shCall("gh pr checks 3", fmt.Sprintf("pending %d", i)))
	}
	if n := rt.takeNudge(); n != "" {
		t.Fatalf("the check after a wait: %q", n)
	}
	// nothing open, yet it works on (more work came by message): put the new steps on the list
	a.e.watchTodos(rt, h, "todo_update", todoList("Fix it=completed", "Old idea=cancelled"))
	if n := run(h, rt, shCall("go test ./...", "ok")); !strings.HasPrefix(n, "[Switchboard] Every item on your todo list is done, yet you've made 25 tool calls since") {
		t.Fatalf("nothing open: %q", n)
	}
	a.e.loopWatch(rt, h, "run_started", nil) // (a new turn: its notes start afresh)
	lead, _ := a.e.st.Thread(a.lead.ID)
	lrt := &threadRT{id: lead.ID, ch: make(chan struct{})}
	a.e.loopWatch(lrt, lead, "run_started", nil)
	a.e.watchTodos(lrt, lead, "todo_update", todoList("Agent fixes the bug=in_progress"))
	if n := run(lead, lrt, shCall("git log", "x")); n != "" {
		t.Fatalf("coordinator: %q", n)
	}
	// no list
	_, h2, rt2 := watchedHelper(t)
	if n := run(h2, rt2, shCall("go build ./...", "")); !strings.Contains(n, "You have no todo list, and you've made 25 tool calls") {
		t.Fatalf("agent without a list: %q", n)
	}
	h2.Kind = "chat"
	rt3 := &threadRT{id: h2.ID, ch: make(chan struct{})}
	a.e.loopWatch(rt3, h2, "run_started", nil)
	if n := run(h2, rt3, shCall("go build ./...", "")); n != "" {
		t.Fatalf("plain chat without a list: %q", n)
	}
	rt3.loop.off = true // (a memory tidy)
	a.e.watchTodos(rt3, h2, "todo_update", todoList("Tidy=in_progress"))
	if n := run(h2, rt3, shCall("cat notes.md", "x")); n != "" {
		t.Fatalf("memory tidy: %q", n)
	}
}

// Through the runner's control API, as a real turn: the events go in through /events and the
// note comes back with a tool's result (/interject).
func TestTodoWatchThroughTheRunnerAPI(t *testing.T) {
	a := newAdvisorSetup(t)
	now := clocked(a)
	h, _ := a.e.st.Thread(a.helper.ID)
	rt := &threadRT{id: h.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
	rt.ctl = a.e.ctlHandler(rt)
	a.e.mu.Lock()
	a.e.rts[h.ID] = rt
	a.e.mu.Unlock()
	ev := func(typ string, payload json.RawMessage) {
		t.Helper()
		b, _ := json.Marshal([]map[string]any{{"type": typ, "payload": payload}})
		if code := ctlCall(t, rt, "POST", "/events", string(b)); code != http.StatusNoContent {
			t.Fatalf("events: %d", code)
		}
	}
	interject := func() string {
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/interject", nil))
		var r struct{ Text string }
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		return r.Text
	}
	ev("run_started", json.RawMessage(`{"mail_ids":[]}`))
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	ev("todo_update", todoList("Read the diff=in_progress", "Write review report=pending"))
	for i := 1; i <= todoStaleCalls; i++ {
		*now = now.Add(time.Minute)
		ev("tool_call", shCall(fmt.Sprintf("git show c%d", i), fmt.Sprintf("diff %d", i)))
		n := interject()
		if i < todoStaleCalls && n != "" {
			t.Fatalf("call %d: %q", i, n)
		}
		if i == todoStaleCalls && !strings.Contains(n, `In progress: "Read the diff"`) {
			t.Fatalf("no note with the tool result: %q", n)
		}
	}
}

// Nothing in progress: the note names the next pending item as next, not as in progress; a
// plain chat's note speaks of this chat; the note asks to say findings without ending the turn.
func TestTodoWatchWording(t *testing.T) {
	a, h, rt := watchedHelper(t)
	now := clocked(a)
	a.e.watchTodos(rt, h, "todo_update", todoList("Read=completed", "Fix it=pending"))
	for i := 0; i < todoStaleCalls; i++ {
		*now = now.Add(time.Minute)
		a.e.watchTodos(rt, h, "tool_call", shCall(fmt.Sprintf("cat f%d", i), "x"))
	}
	n := rt.takeNudge()
	if !strings.Contains(n, `Nothing in progress; next: "Fix it"`) || strings.Contains(n, "In progress") ||
		!strings.Contains(n, "alongside your next tool call") || !strings.Contains(n, "don't end your turn") {
		t.Fatalf("pending only: %q", n)
	}
	h.Kind = "chat"
	rt2 := &threadRT{id: h.ID, ch: make(chan struct{})}
	a.e.loopWatch(rt2, h, "run_started", nil)
	a.e.watchTodos(rt2, h, "todo_update", todoList("Fix it=in_progress"))
	for i := 0; i < todoStaleCalls; i++ {
		*now = now.Add(time.Minute)
		a.e.watchTodos(rt2, h, "tool_call", shCall(fmt.Sprintf("cat f%d", i), "x"))
	}
	if n := rt2.takeNudge(); !strings.Contains(n, "The user reads this chat while you work") {
		t.Fatalf("plain chat: %q", n)
	}
}
