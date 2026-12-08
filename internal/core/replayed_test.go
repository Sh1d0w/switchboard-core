package core

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// OpenCode's history sent again: a tool call with an id the chat has had is dropped, and so
// is the todo list from such a call; new calls and their lists go through. A new runtime (a
// server or runner restart) remembers the stored calls.
func TestReplayedCallsAreDropped(t *testing.T) {
	a := newAdvisorSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)
	mk := func() *threadRT {
		rt := &threadRT{id: h.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
		rt.ctl = a.e.ctlHandler(rt)
		a.e.mu.Lock()
		a.e.rts[h.ID] = rt
		a.e.mu.Unlock()
		return rt
	}
	rt := mk()
	post := func(rt *threadRT, typ, payload string) {
		t.Helper()
		b, _ := json.Marshal([]map[string]any{{"type": typ, "payload": json.RawMessage(payload)}})
		if code := ctlCall(t, rt, "POST", "/events", string(b)); code != http.StatusNoContent {
			t.Fatalf("events: %d", code)
		}
	}
	count := func(typ string) int {
		evs, _ := a.e.st.RecentEvents(h.ID, []string{typ}, 100)
		return len(evs)
	}
	call := func(id, title string) string {
		return `{"id":"` + id + `","title":"` + title + `","kind":"execute","status":"completed","input":"{}","output":"ok"}`
	}
	post(rt, "run_started", `{"mail_ids":[]}`)
	post(rt, "todo_update", `{"call":"c1","items":[{"content":"Build","status":"in_progress"}]}`)
	post(rt, "tool_call", call("c1", "todowrite"))
	post(rt, "tool_call", call("c2", "go build ./..."))
	post(rt, "todo_update", `{"call":"c3","items":[{"content":"Build","status":"completed"},{"content":"Test","status":"in_progress"}]}`)
	post(rt, "tool_call", call("c3", "todowrite"))
	if count("tool_call") != 3 || count("todo_update") != 2 {
		t.Fatalf("new calls: %d calls, %d lists", count("tool_call"), count("todo_update"))
	}
	// the history again, newest first, with the first list among it
	post(rt, "tool_call", call("c2", "go build ./..."))
	post(rt, "todo_update", `{"call":"c1","items":[{"content":"Build","status":"in_progress"}]}`)
	post(rt, "tool_call", call("c1", "todowrite"))
	if count("tool_call") != 3 || count("todo_update") != 2 {
		t.Fatalf("replayed: %d calls, %d lists", count("tool_call"), count("todo_update"))
	}
	if raw, _ := a.e.st.Todos(h.ID); !strings.Contains(string(raw), `"Test"`) {
		t.Fatalf("the old list came back: %s", raw)
	}
	// a new runtime remembers the stored calls; a list without a call (an older runner) passes
	rt2 := mk()
	post(rt2, "tool_call", call("c2", "go build ./..."))
	post(rt2, "tool_call", call("c4", "go test ./..."))
	post(rt2, "todo_update", `{"items":[{"content":"Test","status":"completed"}]}`)
	if count("tool_call") != 4 || count("todo_update") != 3 {
		t.Fatalf("after a restart: %d calls, %d lists", count("tool_call"), count("todo_update"))
	}
}

func TestSeenCallsKeepTheNewest(t *testing.T) {
	s := &seenCalls{ids: map[string]bool{}}
	for i := 0; i < seenCallsKept+10; i++ {
		s.add(string(rune('a'+i%26)) + string(rune(i)))
	}
	if len(s.ids) != seenCallsKept || len(s.order) != seenCallsKept || s.ids[string(rune('a'))+string(rune(0))] {
		t.Fatalf("kept %d/%d", len(s.ids), len(s.order))
	}
}
