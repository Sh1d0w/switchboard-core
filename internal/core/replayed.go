package core

// Tool calls sent again. OpenCode re-sends calls from its history: after a resumed session
// (session/load's replay outlives the runner's replaying flag) and sometimes mid-session, as
// completed calls with their old ids, newest first. 420 of the live server's 14,930 tool_call
// events (2.8%) repeated an earlier id, 315 of them right after "runner resumed". Taken as new,
// they're this turn's calls to the loop guard, the progress watchdog, the todo watch and the
// report's run line (which reads what ran after the last change), and a replayed todo call
// puts an old list back. So a tool_call whose id the chat has had is dropped, and so is a
// todo_update from such a call (the runner names its call). The ids are kept per runtime,
// seeded from the chat's stored calls, so a server or runner restart doesn't forget them.

import (
	"encoding/json"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	seenCallsKept = 4000 // ids remembered per chat, as many read from the store when a runtime first needs them (a turn ends at 400 calls)
)

type seenCalls struct {
	ids   map[string]bool
	order []string
}

func (s *seenCalls) add(id string) {
	if s.ids[id] {
		return
	}
	s.ids[id] = true
	s.order = append(s.order, id)
	if len(s.order) > seenCallsKept {
		delete(s.ids, s.order[0])
		s.order = s.order[1:]
	}
}

// replayedCall: the event is a tool call the chat has had already, or a todo list from one;
// a new tool call is remembered.
func (e *Engine) replayedCall(rt *threadRT, t *store.Thread, typ string, payload json.RawMessage) bool {
	if rt == nil || (typ != "tool_call" && typ != "todo_update") {
		return false
	}
	var p struct {
		ID   string `json:"id"`   // a tool_call's
		Call string `json:"call"` // a todo_update's (newer runners)
	}
	_ = json.Unmarshal(payload, &p)
	id := p.ID
	if typ == "todo_update" {
		id = p.Call
	}
	if id == "" {
		return false
	}
	rt.mu.Lock()
	seeded := rt.calls != nil
	rt.mu.Unlock()
	var stored []string
	if !seeded {
		stored, _ = e.st.ToolCallIDs(t.ID, seenCallsKept) // (oldest first)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.calls == nil {
		rt.calls = &seenCalls{ids: map[string]bool{}}
		for _, id := range stored {
			rt.calls.add(id)
		}
	}
	if rt.calls.ids[id] {
		return true
	}
	if typ == "tool_call" { // (a todo list comes before its call ends: the call is remembered then)
		rt.calls.add(id)
	}
	return false
}
