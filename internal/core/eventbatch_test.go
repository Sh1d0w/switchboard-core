package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A runner's batch reaches the store and every subscriber in the order the runner sent it:
// durable events with rising ids, the deltas between them where they were, and what the
// server adds while handling one (a turn's start: the chat's status) before that event.
func TestRunnerBatchKeepsItsOrder(t *testing.T) {
	a := newAdvisorSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)
	rt := &threadRT{id: h.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
	rt.ctl = a.e.ctlHandler(rt)
	a.e.mu.Lock()
	a.e.rts[h.ID] = rt
	a.e.mu.Unlock()
	sub := a.e.Hub().Subscribe(h.ProjectID)
	defer a.e.Hub().Unsubscribe(sub)
	before, _ := a.e.st.LastEventID(h.ProjectID)

	call := func(id string) map[string]any {
		return map[string]any{"type": "tool_call", "payload": map[string]any{"id": id, "title": "go build " + id, "kind": "execute", "status": "completed", "input": "{}", "output": "ok"}}
	}
	ev := func(typ string, eph bool, payload map[string]any) map[string]any {
		return map[string]any{"type": typ, "payload": payload, "ephemeral": eph}
	}
	batch := []map[string]any{
		ev("run_started", false, map[string]any{"mail_ids": []int{}}),
		ev("reasoning_delta", true, map[string]any{"message_id": "r1", "text": "thin"}),
		ev("reasoning", false, map[string]any{"message_id": "r1", "text": "thinking"}),
		ev("assistant_delta", true, map[string]any{"message_id": "m1", "text": "Hel"}),
		ev("assistant_text", false, map[string]any{"message_id": "m1", "text": "Hello"}),
		ev("tool_progress", true, map[string]any{"id": "c1", "status": "in_progress"}),
		call("c1"),
		ev("error", false, map[string]any{"message": "a warning"}),
		call("c2"),
		ev("assistant_text", false, map[string]any{"message_id": "m2", "text": "Done"}),
	}
	b, _ := json.Marshal(batch)
	if code := ctlCall(t, rt, "POST", "/events", string(b)); code != http.StatusNoContent {
		t.Fatalf("events: %d", code)
	}

	var published []string
	var lastID int64
	for done := false; !done; {
		select {
		case e := <-sub.C:
			if e.ThreadID != h.ID {
				continue
			}
			if e.ID > 0 {
				if e.ID <= lastID {
					t.Fatalf("published out of id order: %d after %d", e.ID, lastID)
				}
				lastID = e.ID
			}
			published = append(published, e.Type)
		case <-time.After(300 * time.Millisecond):
			done = true
		}
	}
	// (setStatus's "status" and "thread" come with the turn's start, before it)
	want := "[status run_started reasoning_delta reasoning assistant_delta assistant_text tool_progress tool_call error tool_call assistant_text]"
	if got := fmt.Sprint(dropTypes(published, "thread")); got != want {
		t.Fatalf("published:\n got %s\nwant %s", got, want)
	}
	stored, err := a.e.st.Events(h.ProjectID, h.ID, before, 100)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, e := range stored {
		types = append(types, e.Type)
	}
	if got, want := fmt.Sprint(dropTypes(types, "thread")), "[status run_started reasoning assistant_text tool_call error tool_call assistant_text]"; got != want {
		t.Fatalf("stored:\n got %s\nwant %s", got, want)
	}
}

func dropTypes(types []string, drop string) []string {
	var out []string
	for _, t := range types {
		if t != drop {
			out = append(out, t)
		}
	}
	return out
}
