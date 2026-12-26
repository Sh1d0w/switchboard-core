package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// seedRunningChat counts the chat's container as running in the fake Docker, as a started
// chat's looks: a message's wake then finds the chat up and leaves it alone. Without it the
// wake starts the chat's container for real, fails (no Docker in a test container) and
// reports the failure — error and status events landing under the tests' assertions.
// Install the fake before the engine so its cleanup outlasts the engine's.
func seedRunningChat(t *testing.T, fake *fakeDockerCtl, e *Engine, threadID string) {
	t.Helper()
	fake.update(func(s *fakeState) {
		s.Boxes = append(s.Boxes, fakeBox{
			ID: "fake" + threadID, Name: containerName(threadID), State: "running",
			Labels: map[string]string{"switchboard": "1", "switchboard.thread": threadID, "switchboard.host": e.hostLabel()},
		})
	})
}

// interruptSetup: an agent in a turn, served over its control socket as the runner sees it.
func interruptSetup(t *testing.T) (*advisorSetup, *threadRT, func(typ, payload string), func() string) {
	t.Helper()
	// A fake Docker from the start (its cleanup then outlasts the engine's): the helper's
	// container counts as running below, so a wake finds the chat up and leaves it alone
	// (the TestQueuedListOnTurnStartAndStatus flake under load).
	fake := installFakeDocker(t)
	a := newAdvisorSetup(t)
	rt := &threadRT{id: a.helper.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
	rt.ctl = a.e.ctlHandler(rt)
	a.e.mu.Lock()
	a.e.rts[a.helper.ID] = rt
	a.e.mu.Unlock()
	seedRunningChat(t, fake, a.e, a.helper.ID)
	post := func(typ, payload string) {
		t.Helper()
		b, _ := json.Marshal([]map[string]any{{"type": typ, "payload": json.RawMessage(payload)}})
		if code := ctlCall(t, rt, "POST", "/events", string(b)); code != http.StatusNoContent {
			t.Fatalf("events: %d", code)
		}
	}
	interject := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/interject", strings.NewReader("{}")))
		var out struct{ Text string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Text
	}
	post("run_started", `{"mail_ids":[]}`)
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	return a, rt, post, interject
}

// events of a type from a subscription, waited for briefly
func eventsOf(sub *Sub, typ string) []map[string]any {
	var out []map[string]any
	for {
		select {
		case ev := <-sub.C:
			if ev.Type == typ {
				var p map[string]any
				_ = json.Unmarshal(ev.Payload, &p)
				p["_id"] = float64(ev.ID)
				out = append(out, p)
			}
		case <-time.After(50 * time.Millisecond):
			return out
		}
	}
}

func queuedOf(t *testing.T, e *Engine, id string) []int64 {
	t.Helper()
	q, err := e.st.QueuedEvents(id)
	if err != nil {
		t.Fatal(err)
	}
	return q[id]
}

// A message sent while the agent works is marked queued, listed as waiting, and named by the
// interjected event when the agent takes it with a tool result; one sent between turns isn't.
func TestQueuedMessageUntilTheAgentTakesIt(t *testing.T) {
	a, _, _, interject := interruptSetup(t)
	sub := a.e.hub.Subscribe("")
	defer a.e.hub.Unsubscribe(sub)
	if err := a.e.PostUserMessage(a.helper.ID, "use the v2 endpoint instead", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	msgs := eventsOf(sub, "user_message")
	if len(msgs) != 1 || msgs[0]["queued"] != true {
		t.Fatalf("user_message %v", msgs)
	}
	ev := int64(msgs[0]["_id"].(float64))
	if q := queuedOf(t, a.e, a.helper.ID); len(q) != 1 || q[0] != ev {
		t.Fatalf("queued %v, want [%d]", q, ev)
	}
	if got := interject(); !strings.Contains(got, "use the v2 endpoint instead") {
		t.Fatalf("interjection %q", got)
	}
	ij := eventsOf(sub, "interjected")
	if len(ij) != 1 || len(ij[0]["events"].([]any)) != 1 || int64(ij[0]["events"].([]any)[0].(float64)) != ev {
		t.Fatalf("interjected %v", ij)
	}
	if q := queuedOf(t, a.e, a.helper.ID); len(q) != 0 {
		t.Errorf("still queued %v", q)
	}
	// between turns: no queued mark (it starts the next turn)
	if err := a.e.PostUserMessage(a.own.ID, "hello", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	if m := eventsOf(sub, "user_message"); len(m) != 1 || m[0]["queued"] != nil {
		t.Errorf("idle chat's message %v", m)
	}
}

// Send now: the turn is cancelled, nothing more is handed over in it, the message waits for
// the next turn, the interrupted end tells the coordinator nothing and drops a cancel the
// runner never took, and the next turn is free of it.
func TestSendNowCancelsTheTurnForTheQueuedMessage(t *testing.T) {
	a, rt, post, interject := interruptSetup(t)
	sub := a.e.hub.Subscribe("")
	defer a.e.hub.Unsubscribe(sub)
	if ok, err := a.e.Interrupt(a.helper.ID); ok || err != nil {
		t.Fatalf("nothing queued: %v %v", ok, err)
	}
	if err := a.e.PostUserMessage(a.helper.ID, "stop, wrong file", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	gen := rt.generation()
	if ok, err := a.e.Interrupt(a.helper.ID); !ok || err != nil {
		t.Fatalf("interrupt: %v %v", ok, err)
	}
	if rt.generation() == gen {
		t.Error("no cancel pushed")
	}
	if ok, _ := a.e.Interrupt(a.helper.ID); ok {
		t.Error("a second Send now cancelled again")
	}
	if got := eventsOf(sub, "interrupted"); len(got) != 1 || got[0]["by"] != "user" {
		t.Errorf("interrupted %v", got)
	}
	if got := interject(); got != "" { // a tool that ends now hands nothing over: the message waits
		t.Errorf("handed over after Send now: %q", got)
	}
	if q := queuedOf(t, a.e, a.helper.ID); len(q) != 1 {
		t.Fatalf("queued %v", q)
	}
	lead, _ := a.e.st.PendingMail(a.lead.ID)
	// the turn ends before the runner took the cancel
	post("run_finished", `{"stop_reason":"cancelled"}`)
	if n, _ := a.e.st.PendingMail(a.lead.ID); n != lead {
		t.Errorf("the coordinator was told something: %d → %d", lead, n)
	}
	rt.mu.Lock()
	cancels := 0
	for _, c := range rt.control {
		if c.Type == "cancel" {
			cancels++
		}
	}
	interrupting := rt.interrupting
	rt.mu.Unlock()
	if cancels != 0 || interrupting {
		t.Errorf("after the turn: %d cancels waiting, interrupting %v", cancels, interrupting)
	}
	// the message starts the next turn
	mails, err := a.e.st.TakeMail(a.helper.ID, 20, true)
	if err != nil || len(mails) != 1 || mails[0].Body != "stop, wrong file" {
		t.Fatalf("next turn's mail %v %v", mails, err)
	}
}

// Send now leaves the agent's open question open: the turn the message starts is reminded of
// it, and its card still takes the answer, which the agent gets once.
func TestSendNowKeepsQuestionsOpen(t *testing.T) {
	a, rt, post, _ := interruptSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)
	id := ask(t, a.e, h, "Postgres?")
	if err := a.e.PostUserMessage(h.ID, "rename the file first", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	sub := a.e.hub.Subscribe("")
	defer a.e.hub.Unsubscribe(sub)
	if ok, err := a.e.Interrupt(h.ID); !ok || err != nil {
		t.Fatalf("interrupt: %v %v", ok, err)
	}
	if got := resolvedIDs(sub); len(got) != 0 || !isOpen(t, a.e, id) {
		t.Fatalf("Send now closed the question: inbox_resolved %v", got)
	}
	post("run_finished", `{"stop_reason":"cancelled"}`)
	next := func() Command {
		t.Helper()
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
		var cmd Command
		if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil {
			t.Fatalf("/next: %d %s", rec.Code, rec.Body)
		}
		return cmd
	}
	cmd := next()
	for cmd.Type == "cancel" {
		cmd = next()
	}
	if cmd.Type != "prompt" || !strings.HasPrefix(cmd.Text, "rename the file first") ||
		!strings.Contains(cmd.Text, "You still have an open question to the user ("+id) {
		t.Fatalf("next turn: %+v", cmd)
	}
	if err := a.e.AnswerInbox(id, "Yes"); err != nil {
		t.Fatalf("answer after Send now: %v", err)
	}
	if err := a.e.AnswerInbox(id, "Yes"); err == nil {
		t.Error("answered twice")
	}
	answers := 0
	mails, err := a.e.st.TakeMail(h.ID, 20, true)
	for _, m := range mails {
		if m.Kind == "answer" {
			answers++
		}
	}
	if err != nil || answers != 1 {
		t.Errorf("answers delivered: %d (%+v) %v", answers, mails, err)
	}
}

// The coordinator waiting in wait_for_messages: a Send now ends the wait (the message starts
// its next turn), and a message taken by the wait is named by interjected too.
func TestWaitForMessagesAndSendNow(t *testing.T) {
	// the lead's wake must find its chat running too, or a message's wake really starts it
	// (the same exposure as the interruptSetup tests): fake Docker before the engine.
	fake := installFakeDocker(t)
	a := newAdvisorSetup(t)
	rt := &threadRT{id: a.lead.ID, ch: make(chan struct{}), machine: store.LocalMachine, started: time.Now()}
	rt.ctl = a.e.ctlHandler(rt)
	a.e.mu.Lock()
	a.e.rts[a.lead.ID] = rt
	a.e.mu.Unlock()
	seedRunningChat(t, fake, a.e, a.lead.ID)
	rt.mu.Lock()
	rt.busy = true
	rt.mu.Unlock()
	sub := a.e.hub.Subscribe("")
	defer a.e.hub.Unsubscribe(sub)
	lead, _ := a.e.st.Thread(a.lead.ID)
	wait := func() string {
		t.Helper()
		out, err := a.e.callTool(t.Context(), rt, lead, "wait_for_messages", json.RawMessage(`{"timeout_seconds":5}`))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if err := a.e.PostUserMessage(a.lead.ID, "status?", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := wait(); !strings.Contains(got, "status?") {
		t.Fatalf("wait %q", got)
	}
	if ij := eventsOf(sub, "interjected"); len(ij) != 1 || len(ij[0]["events"].([]any)) != 1 {
		t.Errorf("interjected %v", ij)
	}
	if err := a.e.PostUserMessage(a.lead.ID, "cancel that", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	if ok, _ := a.e.Interrupt(a.lead.ID); !ok {
		t.Fatal("no interrupt")
	}
	if got := wait(); !strings.Contains(got, "Interrupted by the user") {
		t.Errorf("wait after Send now %q", got)
	}
	if q := queuedOf(t, a.e, a.lead.ID); len(q) != 1 {
		t.Errorf("queued %v", q)
	}
}

// A Send now's cancel names its turn: given back late (a machine's withdrawn call) after the
// next turn started, it is dropped, not used to cancel the turn the message started.
func TestStaleSendNowCancelIsDropped(t *testing.T) {
	a, rt, post, _ := interruptSetup(t)
	if err := a.e.PostUserMessage(a.helper.ID, "wrong file", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	if ok, _ := a.e.Interrupt(a.helper.ID); !ok {
		t.Fatal("no interrupt")
	}
	c, ok := rt.popControl() // taken for a machine's runner, the answer lost on the way
	if !ok || c.Type != "cancel" || c.Turn == 0 {
		t.Fatalf("cancel %+v %v", c, ok)
	}
	post("run_finished", `{"stop_reason":"cancelled"}`)
	post("run_started", `{"mail_ids":[]}`) // the next turn
	rt.push(c)                             // given back a minute later
	if got, ok := rt.popControl(); ok {
		t.Errorf("a stale cancel was handed out: %+v", got)
	}
	rt.push(Command{Type: "cancel"}) // (Stop's names no turn: always handed out)
	if got, ok := rt.popControl(); !ok || got.Type != "cancel" {
		t.Errorf("Stop's cancel: %+v %v", got, ok)
	}
}

// The turn's start and every status carry the bubbles still queued, so an app that missed an
// interjected (a gap in its stream) sets them right; a review reply is queued like a message.
func TestQueuedListOnTurnStartAndStatus(t *testing.T) {
	a, rt, post, _ := interruptSetup(t)
	sub := a.e.hub.Subscribe("")
	defer a.e.hub.Unsubscribe(sub)
	h, _ := a.e.st.Thread(a.helper.ID)
	if err := a.e.deliverUser(h, "the review's text", store.Grant{}, map[string]any{"text": "a review"}); err != nil {
		t.Fatal(err)
	}
	um := eventsOf(sub, "user_message")
	if len(um) != 1 || um[0]["queued"] != true {
		t.Fatalf("review message %v", um)
	}
	if q := queuedOf(t, a.e, a.helper.ID); len(q) != 1 {
		t.Fatalf("queued %v", q)
	}
	post("run_finished", `{"stop_reason":"end_turn"}`)
	cur, _ := a.e.st.Thread(a.helper.ID)
	a.e.emitStatus(cur)
	st := eventsOf(sub, "status")
	if len(st) == 0 || len(st[len(st)-1]["queued"].([]any)) != 1 {
		t.Fatalf("status %v", st)
	}
	mails, err := a.e.st.TakeMail(a.helper.ID, 20, true)
	if err != nil || len(mails) != 1 {
		t.Fatal(mails, err)
	}
	b, _ := json.Marshal(map[string]any{"mail_ids": []int64{mails[0].ID}})
	post("run_started", string(b))
	rs := eventsOf(sub, "run_started")
	if len(rs) != 1 || rs[0]["queued"] == nil || len(rs[0]["queued"].([]any)) != 0 {
		t.Errorf("run_started %v", rs)
	}
	_ = rt
}

// Send now finds nothing to deliver once the agent took the message: it cancels nothing, so
// the message isn't left without a turn.
func TestSendNowAfterTheAgentTookIt(t *testing.T) {
	a, rt, _, interject := interruptSetup(t)
	if err := a.e.PostUserMessage(a.helper.ID, "use v2", store.Grant{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := interject(); !strings.Contains(got, "use v2") {
		t.Fatalf("interject %q", got)
	}
	gen := rt.generation()
	if ok, _ := a.e.Interrupt(a.helper.ID); ok {
		t.Error("interrupted for a message the agent has")
	}
	if rt.generation() != gen || rt.isInterrupting() {
		t.Error("a cancel went out")
	}
}
