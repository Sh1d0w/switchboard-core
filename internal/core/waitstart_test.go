package core

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func (s *stageRig) wait(t *testing.T) string {
	t.Helper()
	out, err := s.call(s.agent, "wait_for_messages", map[string]any{"timeout_seconds": 2})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// endedConsult is a consult of the rig's agent that reported, was read, acknowledged and ended.
func (s *stageRig) endedConsult(t *testing.T) {
	t.Helper()
	s.edit(s.agent.ID, "app/main.go")
	id := s.run(t, stageTester, "pass")
	s.e.endConsult(id, outcomeFinished, "")
	_, _ = s.e.st.TakeMail(s.agent.ID, 10, false)
}

// A consult that reports and ends between a wait's look at the mail and its look at who works:
// the wait hands its report over, it doesn't say nothing is on its way.
func TestWaitReportLandsMidCheck(t *testing.T) {
	s := newStageRig(t, stageTester)
	setRT(s.e, s.agent.ID, s.rt)
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	s.e.consultSeams.beforeIdle = func() {
		s.e.consultSeams.beforeIdle = nil
		if err := s.report(id, "pass"); err != nil {
			t.Error(err)
		}
		s.e.endConsult(id, outcomeFinished, "")
	}
	if out := s.wait(t); !strings.Contains(out, "looked at it") {
		t.Errorf("the wait: %q", out)
	}
}

// A consult that starts between a wait's look at who works and its answer: the wait goes on
// until its report comes.
func TestWaitConsultStartsMidAnswer(t *testing.T) {
	s := newStageRig(t, stageTester)
	m, _ := s.e.st.Machine(store.LocalMachine) // (a report's wake starts no container, which would drop the runtime)
	m.State = "draining"
	if err := s.e.st.UpdateMachine(m); err != nil {
		t.Fatal(err)
	}
	setRT(s.e, s.agent.ID, s.rt)
	s.endedConsult(t)
	s.edit(s.agent.ID, "app/main.go")
	reported := make(chan error, 1)
	s.e.consultSeams.beforeSummary = func() {
		s.e.consultSeams.beforeSummary = nil
		id := s.mustAsk(t, stageTester)
		go func() { reported <- s.report(id, "pass") }()
	}
	out, err := s.call(s.agent, "wait_for_messages", map[string]any{"timeout_seconds": 60})
	if err != nil || !strings.Contains(out, "looked at it") {
		t.Errorf("the wait: %q %v", out, err)
	}
	if err := <-reported; err != nil {
		t.Error(err)
	}
}

// A report that came as a wait's time ran out is handed over, not left for a later turn.
func TestWaitLastLookAtTimeout(t *testing.T) {
	s := newStageRig(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	s.e.consultSeams.beforeIdle = func() { // (the chat has no live runtime: its report signals nobody)
		s.e.consultSeams.beforeIdle = nil
		if err := s.report(id, "pass"); err != nil {
			t.Error(err)
		}
	}
	if out := s.wait(t); !strings.Contains(out, "looked at it") {
		t.Errorf("the wait: %q", out)
	}
}

// A consult that failed counts as at work until its asker's word of it is written.
func TestConsultEndingUntilTold(t *testing.T) {
	s := newStageRig(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	looked := false
	s.e.consultSeams.record = func(key string) (string, error) {
		if n, _ := s.e.st.WaitEndingMail(s.agent.ID); n == 0 && s.e.consultRec(id).Outcome != "" {
			looked = true
			if _, busy := s.e.helpersAtWork(s.agent); !busy {
				t.Error("nobody at work, with the word that it failed still to come")
			}
		}
		return s.e.st.SettingErr(key)
	}
	s.e.endConsult(id, outcomeFailed, "its runner stopped")
	if !looked {
		t.Fatal("never looked between its end and its asker being told")
	}
	if _, busy := s.e.helpersAtWork(s.agent); busy {
		t.Error("still at work once its asker was told")
	}
	if out := s.wait(t); !strings.Contains(out, "stopped before it reported") {
		t.Errorf("the wait: %q", out)
	}
}

// A report handed over and not acknowledged: a wait with nobody at work names it and how to
// read it again, until it's acknowledged.
func TestWaitNamesDeliveredReport(t *testing.T) {
	s := newStageRig(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	if err := s.report(id, "pass"); err != nil {
		t.Fatal(err)
	}
	s.e.endConsult(id, outcomeFinished, "")
	mails, _ := s.e.st.TakeMail(s.agent.ID, 10, false)
	if len(mails) != 1 {
		t.Fatalf("its report: %+v", mails)
	}
	out := s.wait(t)
	if !strings.Contains(out, "already") || !strings.Contains(out, id) || !strings.Contains(out, "switchboard_read_mail") {
		t.Errorf("the wait: %q", out)
	}
	if again, err := s.call(s.agent, "read_mail", map[string]any{"id": mails[0].ID}); err != nil || !strings.Contains(again, "looked at it") {
		t.Errorf("read again: %q %v", again, err)
	}
	if _, err := s.call(s.agent, "ack_consult", map[string]any{"consult": id, "outcome": "adopted", "note": "kept"}); err != nil {
		t.Fatal(err)
	}
	s.rt.forgetIdle()
	if out := s.wait(t); strings.Contains(out, id) {
		t.Errorf("acknowledged, and named still: %q", out)
	}
}

// The runner hears that an answer says nobody works (it asks again when a start came
// meanwhile), and a start makes the next such answer immediate again.
func TestWaitIdleFlag(t *testing.T) {
	s := newStageRig(t, stageTester)
	setRT(s.e, s.agent.ID, s.rt)
	s.endedConsult(t)
	h := s.e.ctlHandler(s.rt)
	wait := func(secs int) (r struct {
		Text string `json:"text"`
		Idle bool   `json:"idle"`
	}) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/tool", strings.NewReader(fmt.Sprintf(`{"name":"wait_for_messages","args":{"timeout_seconds":%d}}`, secs))))
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
			t.Fatalf("%v: %s", err, w.Body)
		}
		return r
	}
	if r := wait(1); !r.Idle || !strings.Contains(r.Text, "None of your agents is working") {
		t.Fatalf("nobody works: %+v", r)
	}
	took := func(secs int) time.Duration { start := time.Now(); wait(secs); return time.Since(start) }
	if took(1) < time.Second {
		t.Error("told a moment ago, answered at once again")
	}
	if r := wait(1); !r.Idle { // (a start under way as its time ran out: the runner asks again)
		t.Errorf("nobody works, at its timeout: %+v", r)
	}
	if _, err := s.call(s.agent, "send_message", map[string]any{"to": s.lead.ID, "text": "which branch?"}); err != nil {
		t.Fatal(err)
	}
	if took(1) < time.Second {
		t.Error("waiting for its parent's answer, sent away at once")
	}
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	if r := wait(1); r.Idle || !strings.Contains(r.Text, id) {
		t.Errorf("with a consult started: %+v", r)
	}
	s.e.endConsult(id, outcomeCancelled, "the user ended it")
	_ = s.e.st.DropMail(s.agent.ID)
	if took(30) > 15*time.Second {
		t.Error("after a start, the word that nobody works waits out the timeout")
	}
	_ = s.e.st.PutMail(&store.Mail{ThreadID: s.agent.ID, Kind: "user", FromThread: "user", Body: "go on"})
	if r := wait(1); r.Idle || !strings.Contains(r.Text, "go on") {
		t.Errorf("a message: %+v", r)
	}
}
