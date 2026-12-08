package core

import (
	"encoding/json"
	"testing"
	"time"
)

// The runner's "ready" line gets Switchboard's part of the start (its time until the container
// ran, the repositories' refresh within it), once: a later ready (one after a server restart,
// not a start of this server's) is passed on as the runner sent it. A warm start's (WarmUp,
// before any message) isn't kept: an untouched chat keeps its welcome.
func TestReadyLineCarriesSwitchboardsPart(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	rt, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, th.ID)
	startSpans.Store(th.ID, startSpan{server: 2300 * time.Millisecond, prepare: 1200 * time.Millisecond})
	t.Cleanup(func() { startSpans.Delete(th.ID) })
	ready := `{"type":"runner","payload":{"state":"ready","repos":2,"workspace_ms":600,"agent_ms":900,"runner_ms":1700}}`
	postEvents(t, rt, ready)
	postEvents(t, rt, ready)
	evs, err := e.st.RecentEvents(th.ID, []string{"runner"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("runner events: %d, want 2", len(evs))
	}
	var first, second map[string]any
	_ = json.Unmarshal(evs[0].Payload, &first)
	_ = json.Unmarshal(evs[1].Payload, &second)
	if evs[0].ID > evs[1].ID {
		first, second = second, first
	}
	if first["server_ms"] != float64(2300) || first["prepare_ms"] != float64(1200) || first["workspace_ms"] != float64(600) {
		t.Errorf("first ready: %v", first)
	}
	if _, ok := second["server_ms"]; ok {
		t.Errorf("a second ready got a start's times again: %v", second)
	}

	startSpans.Store(th.ID, startSpan{server: time.Second, warm: true})
	postEvents(t, rt, ready)
	if evs, _ := e.st.RecentEvents(th.ID, []string{"runner"}, 10); len(evs) != 2 {
		t.Errorf("a warm start's ready was kept: %d runner events, want 2", len(evs))
	}
	if _, ok := startSpans.Load(th.ID); ok {
		t.Error("the warm start's span wasn't used up")
	}
}
