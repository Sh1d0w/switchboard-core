package core

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// hello is a runner (re)starting: it asks the control socket who it is.
func hello(t *testing.T, rt *threadRT) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/hello", nil))
	var out map[string]any
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("hello: %d %s", rec.Code, rec.Body)
	}
	return out
}

// postEvents is the runner reporting events.
func postEvents(t *testing.T, rt *threadRT, evs ...string) {
	t.Helper()
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/events", strings.NewReader("["+strings.Join(evs, ",")+"]")))
	if rec.Code != 204 {
		t.Fatalf("events: %d %s", rec.Code, rec.Body)
	}
}

const clearedAck = `{"type":"runner","payload":{"state":"cleared"}}`

func controlTypes(rt *threadRT) (out []string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, c := range rt.control {
		out = append(out, c.Type)
	}
	return out
}

// Asked twice, or both: one compaction and one clear wait at a time; a clear drops a
// compaction not taken yet (it would summarise what's thrown away), and a compaction asked
// while a clear is pending is refused (it would summarise an empty session). Two acks of a
// clear write one line.
func TestCompactAndClearAskedTwiceOrBoth(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	rt, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, th.ID)
	for range 2 {
		if _, err := e.CompactContext(th.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := controlTypes(rt); !slices.Equal(got, []string{"compact"}) {
		t.Fatalf("waiting %v", got)
	}
	for range 2 {
		if _, err := e.ClearContext(th.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := controlTypes(rt); !slices.Equal(got, []string{"clear"}) {
		t.Fatalf("waiting after the clears %v (the compaction would summarise what's thrown away)", got)
	}
	if _, err := e.CompactContext(th.ID); !errors.Is(err, store.ErrConflict) {
		t.Errorf("compact while a clear is pending: %v", err)
	}
	postEvents(t, rt, clearedAck)
	postEvents(t, rt, clearedAck)
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 1 {
		t.Errorf("%d context_cleared lines for one clear", n)
	}
}

// Until the clear is marked, nothing carries the old conversation on: a model switch's brief
// is empty, and a restart of the server (the queue in memory lost) still delivers the clear
// to the runner it adopts, then marks it.
func TestClearPendingThroughAModelSwitchAndARestart(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	pv := strings.Split(th.ModelID, "/")[0]
	_ = e.st.SyncModels(pv, []string{"m", "m2"}, nil)
	rt, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, th.ID)
	if _, err := e.ClearContext(th.ID); err != nil {
		t.Fatal(err)
	}
	if b := e.handoffBrief(th.ID); b != "" {
		t.Errorf("the brief while the clear is pending carries the old conversation: %q", b)
	}
	if err := e.SetModel(th.ID, pv+"/m2"); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	var restart *Command
	for i, c := range rt.control {
		if c.Type == "restart" {
			restart = &rt.control[i]
		}
	}
	rt.mu.Unlock()
	if restart == nil || strings.Contains(restart.Preface, "OLDWORDS") {
		t.Fatalf("the model switch's restart %+v", restart)
	}

	// the server restarts: what was queued in memory is gone, the runner (adopted) isn't
	e.mu.Lock()
	delete(e.rts, th.ID)
	delete(e.queued, th.ID)
	e.mu.Unlock()
	for _, s := range rt.servers { // (its sockets go with the old process)
		s.Close()
	}
	rt2, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !rt2.hasNewControl() {
		t.Fatal("the pending clear was lost with the server's restart")
	}
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 0 {
		t.Error("marked before the runner cleared it")
	}
	postEvents(t, rt2, clearedAck)
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 1 {
		t.Errorf("%d context_cleared lines", n)
	}
	e.Emit(th.ProjectID, th.ID, "user_message", map[string]string{"text": "NEWWORDS"}, false)
	if b := e.handoffBrief(th.ID); !strings.Contains(b, "NEWWORDS") || strings.Contains(b, "OLDWORDS") {
		t.Errorf("the brief after the clear %q", b)
	}
}

// On a machine that's briefly offline the runner still has the old session: the clear waits
// for its ack, it isn't marked at once.
func TestClearOnAnOfflineMachineWaitsForTheRunner(t *testing.T) {
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	rt, err := e.runtimeOn(th.ID, "mach_offline")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ClearContext(th.ID); err != nil {
		t.Fatal(err)
	}
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 0 {
		t.Fatal("marked cleared while the machine's runner still has the old session")
	}
	if c, ok := rt.popControl(); !ok || c.Type != "clear" {
		t.Fatalf("the runner gets %+v %v", c, ok)
	}
	postEvents(t, rt, clearedAck)
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 1 {
		t.Errorf("%d context_cleared lines after the ack", n)
	}
}

// A compaction comes with its deadline: past it the runner gives it up (runner/main.ts).
func TestCompactCarriesItsDeadline(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	rt, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, th.ID)
	if _, err := e.CompactContext(th.ID); err != nil {
		t.Fatal(err)
	}
	if c, ok := rt.popControl(); !ok || c.Type != "compact" || c.Seconds != int(compactDeadline/time.Second) || c.Seconds <= 0 {
		t.Fatalf("the runner gets %+v %v", c, ok)
	}
}
