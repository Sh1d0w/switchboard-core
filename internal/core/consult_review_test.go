package core

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// After a restart, a consult working on a machine whose asker has no runtime here (it had
// failed, was stopped, or was done) waits for the machine's report: kept while the machine
// says its container runs, ended once it doesn't.
func TestRestoreKeepsARemoteConsultForItsMachine(t *testing.T) {
	e, opus, agent, rt, machine, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	c := launched(t, e, agent, opus, rt)
	e.dropRuntime(c.ID)
	e.dropRuntime(agent.ID) // (restore recreates only live chats' runtimes)
	_ = e.st.SetThreadStatus(agent.ID, "error")

	threads, _ := e.st.Threads("")
	e.restoreConsults(threads)
	time.Sleep(50 * time.Millisecond)
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultWorking {
		t.Fatalf("ended at restore: %q", cur.Consult)
	}
	if e.guestOf(agent.ID, c.ID) == nil {
		t.Fatal("not taken back")
	}
	e.machinePolled(machine, []string{agent.ID}) // its container still runs there
	e.sweepGuests(nil)
	time.Sleep(50 * time.Millisecond)
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultWorking {
		t.Fatal("ended while its machine says its container runs")
	}
	e.machinePolled(machine, nil) // and now it doesn't
	e.sweepGuests(nil)
	waitUntil(t, "its end", func() bool { return e.consultRec(c.ID).Outcome != "" })
	if rec := e.consultRec(c.ID); rec.Outcome != outcomeFailed || !strings.Contains(rec.Why, "stopped") {
		t.Errorf("%+v", rec)
	}
}

// L4, L5: a consult asked to start just before a restart is asked again if its runner never
// called in (its runner starts one per consult); an end a crash cut short after its chat's end
// is finished (its record, the chats told).
func TestRestoreFinishesWhatARestartCut(t *testing.T) {
	e, opus, agent, rt, _, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if !e.launchConsult(c.ID, "the summary", "") {
		t.Fatal("not launched")
	}
	waitUntil(t, "consult_start", func() bool { return controlCount(rt, "consult_start", c.ID) == 1 })
	rt.dropConsultCommands(c.ID) // (the restart lost it)
	e.dropRuntime(c.ID)
	threads, _ := e.st.Threads("")
	e.restoreConsults(threads)
	if n := controlCount(rt, "consult_start", c.ID); n != 1 {
		t.Errorf("asked again %d times", n)
	}
	e.restoreConsults(threads) // (queued already: not twice)
	if n := controlCount(rt, "consult_start", c.ID); n != 1 {
		t.Errorf("queued %d times", n)
	}

	c2 := launched(t, e, agent, opus, rt)
	if err := e.st.EndConsult(c2.ID, agent.ID, "stopped"); err != nil { // (the crash came here)
		t.Fatal(err)
	}
	threads, _ = e.st.Threads("")
	e.restoreConsults(threads)
	waitUntil(t, "its end finished", func() bool { return e.consultRec(c2.ID).Outcome != "" })
	if rec := e.consultRec(c2.ID); rec.Outcome != outcomeCancelled || !strings.Contains(rec.Why, "restarted") {
		t.Errorf("%+v", rec)
	}
	// (its record is written before its chat is told: wait for the event, don't sample it)
	waitUntil(t, "its chat told", func() bool { return len(freedEvents(t, e, c2.ID)) > 0 })
}

// An archived (finished) chat's container isn't reclaimed while a consult works in it.
func TestArchivedAskerKeptForItsConsult(t *testing.T) {
	e, _, lead, _ := consultSetup(t)
	asker := &store.Thread{ProjectID: lead.ProjectID, ParentID: lead.ID, Kind: "sub", Role: "dev", ModelID: lead.ModelID, Archived: true, DoneBy: "user"}
	if err := e.st.CreateThread(asker); err != nil {
		t.Fatal(err)
	}
	c := &store.Thread{ProjectID: lead.ProjectID, ParentID: asker.ID, Kind: "sub", Role: "consult", ModelID: lead.ModelID, Consult: consultWorking}
	if err := e.st.CreateThread(c); err != nil {
		t.Fatal(err)
	}
	e.reclaimIfFinished(asker.ID)
	if cur, _ := e.st.Thread(asker.ID); cur.Disk != "" {
		t.Fatalf("reclaimed under its consult: %q", cur.Disk)
	}
	_ = e.st.SetThreadField(c.ID, "consult", consultEnded)
	e.reclaimIfFinished(asker.ID)
	if cur, _ := e.st.Thread(asker.ID); cur.Disk != diskFreed {
		t.Errorf("not reclaimed once its consult ended: %q", cur.Disk)
	}
}

// Mark done ends a chat's consults only once nothing refuses it; then the chat isn't told
// (as for the user's Stop: nothing for it to act on).
func TestMarkDoneEndsConsultsOnlyWhenItGoesThrough(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	worker := &store.Thread{ProjectID: agent.ProjectID, ParentID: agent.ID, Kind: "sub", Role: "dev", ModelID: agent.ModelID, Status: "running"}
	if err := e.st.CreateThread(worker); err != nil {
		t.Fatal(err)
	}
	_, err = e.MarkDone(context.Background(), agent.ID, "user", true)
	var ref *DoneRefusal
	if !errors.As(err, &ref) || !strings.Contains(ref.Reason, "still working") {
		t.Fatalf("not refused: %v", err)
	}
	if cur, _ := e.st.Thread(c.ID); cur.Consult == consultEnded {
		t.Fatal("a refused Mark done ended its consult")
	}
	_ = e.st.SetThreadStatus(worker.ID, "idle")
	_, _ = e.st.TakeMail(agent.ID, 50, false)
	if _, err := e.MarkDone(context.Background(), agent.ID, "user", true); err != nil {
		t.Fatal(err)
	}
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultEnded {
		t.Fatalf("done: %q", cur.Consult)
	}
	if rec := e.consultRec(c.ID); rec.Why != whyAskerDone {
		t.Errorf("%+v", rec)
	}
	ms, _ := e.st.TakeMail(agent.ID, 50, false)
	for _, m := range ms {
		if strings.Contains(m.Body, c.ID) {
			t.Errorf("the chat marked done was told: %s", m.Body)
		}
	}
}

// A consult isn't idle while a consult of its own works, or its report waits for it.
func TestIdleConsultWaitsForItsOwnConsult(t *testing.T) {
	e, opus, agent, rt, _, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	c := launched(t, e, agent, opus, rt)
	consultIdleEnd.setFor(t, 0)
	g := e.guestOf(agent.ID, c.ID)
	g.mu.Lock()
	g.lastWork = time.Now().Add(-time.Minute)
	g.mu.Unlock()
	_ = e.st.DropMail(c.ID)
	k := &store.Thread{ProjectID: c.ProjectID, ParentID: c.ID, Kind: "sub", Role: "consult", ModelID: c.ModelID, Consult: consultWorking}
	if err := e.st.CreateThread(k); err != nil {
		t.Fatal(err)
	}
	e.sweepGuests(nil)
	time.Sleep(100 * time.Millisecond)
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultWorking {
		t.Fatal("ended while its own consult works")
	}
	_ = e.st.SetThreadField(k.ID, "consult", consultEnded)
	e.updateConsult(k.ID, func(r *consultRecord) { r.Asker, r.Report = c.ID, 1 })
	e.sweepGuests(nil)
	time.Sleep(100 * time.Millisecond)
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultWorking {
		t.Fatal("ended with its consult's report unacknowledged")
	}
	e.updateConsult(k.ID, func(r *consultRecord) { r.Acked = true })
	e.sweepGuests(nil)
	waitUntil(t, "its end", func() bool { return e.consultRec(c.ID).Outcome != "" })
}

// L3: an end not confirmed for a consult whose chat was deleted since is confirmed by its
// runner's answer (nothing keeps asking).
func TestUnconfirmedEndOfADeletedConsult(t *testing.T) {
	e, opus, agent, rt, _, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	c := launched(t, e, agent, opus, rt)
	_ = e.EndConsult(c.ID) // (no answer: not confirmed)
	if _, ok := e.consultOpenEnds.Load(c.ID); !ok {
		t.Fatal("confirmed")
	}
	if err := e.DeleteChat(c.ID); err != nil {
		t.Fatal(err)
	}
	e.consultState(rt, c.ID, "ended", "", 0) // its runner, late
	if _, ok := e.consultOpenEnds.Load(c.ID); ok {
		t.Error("still asked to end")
	}
}

// N4: a consult's runner saying hello hears 410 Gone only when its chat is gone (it exits on
// that); the store failing for a moment is 503 (asked again).
func TestConsultHelloGoneOnlyWhenItIs(t *testing.T) {
	e, opus, agent, rt, _, configs := remoteConsultSetup(t)
	c := launched(t, e, agent, opus, rt)
	g := e.guestOf(agent.ID, c.ID)
	hello := func() int {
		w := httptest.NewRecorder()
		g.ctl.ServeHTTP(w, httptest.NewRequest("GET", "/hello", nil))
		return w.Code
	}
	e.consultSeams = &consultSeams{config: configs.add, lookup: func(string) (*store.Thread, error) { return nil, errors.New("database is locked") }}
	if code := hello(); code != http.StatusServiceUnavailable {
		t.Errorf("a store error: %d", code)
	}
	e.consultSeams = &consultSeams{config: configs.add, lookup: func(string) (*store.Thread, error) { return nil, store.ErrNotFound }}
	if code := hello(); code != http.StatusGone {
		t.Errorf("its chat gone: %d", code)
	}
}

// M5 (second review): a guest this server takes back as it calls hears 410 only when it doesn't
// work here (its chat gone, ended, another chat's container); the store failing as it's looked
// up (its chat, its record, the chat it works for) is 503, and its runner asks again.
func TestConsultTakeBackStoreErrors(t *testing.T) {
	e, opus, agent, rt, _, configs := remoteConsultSetup(t)
	c := launched(t, e, agent, opus, rt)
	call := func() int {
		w := httptest.NewRecorder()
		e.consultRoute(rt, http.NotFoundHandler(), false).ServeHTTP(w, httptest.NewRequest("GET", "/consult/"+c.ID+"/pending", nil))
		return w.Code
	}
	failing := errors.New("database is locked")
	failFor := func(bad string, err error) func(string) (*store.Thread, error) {
		return func(id string) (*store.Thread, error) {
			if id == bad {
				return nil, err
			}
			return e.st.Thread(id)
		}
	}
	for _, s := range []struct {
		why   string
		seams *consultSeams
	}{
		{"its chat", &consultSeams{config: configs.add, lookup: failFor(c.ID, failing)}},
		{"the chat it works for", &consultSeams{config: configs.add, lookup: failFor(agent.ID, failing)}},
		{"its record", &consultSeams{config: configs.add, record: func(string) (string, error) { return "", failing }}},
		{"its record's start", &consultSeams{config: configs.add, record: func(string) (string, error) { return `{"launched":0}`, nil }}},
	} {
		e.dropRuntime(c.ID) // (this server restarted)
		e.consultSeams = s.seams
		if code := call(); code != http.StatusServiceUnavailable {
			t.Errorf("%s failing: %d", s.why, code)
		}
		if e.guestOf(agent.ID, c.ID) != nil {
			t.Errorf("%s failing: taken back", s.why)
		}
	}
	e.consultSeams = &consultSeams{config: configs.add, lookup: failFor(c.ID, store.ErrNotFound)}
	if code := call(); code != http.StatusGone {
		t.Errorf("its chat gone: %d", code)
	}
	e.consultSeams = &consultSeams{config: configs.add, lookup: failFor(agent.ID, store.ErrNotFound)}
	if code := call(); code != http.StatusGone {
		t.Errorf("the chat it works for gone: %d", code)
	}
	e.consultSeams = &consultSeams{config: configs.add}
	if code := call(); code == http.StatusGone || code == http.StatusServiceUnavailable || e.guestOf(agent.ID, c.ID) == nil {
		t.Errorf("not taken back once the store answers: %d", code)
	}
}

// L2 (second review): an ended consult's runner saying hello hears 410 before anything is done
// for it: the message it had in hand isn't handed back to it.
func TestEndedConsultHelloChangesNothing(t *testing.T) {
	e, opus, agent, rt, _, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	c := launched(t, e, agent, opus, rt)
	g := e.guestOf(agent.ID, c.ID)
	e.endConsult(c.ID, outcomeCancelled, "x")
	m := &store.Mail{ThreadID: c.ID, FromThread: agent.ID, Kind: "message", Body: "late"}
	_ = e.st.PutMail(m)
	_, _ = e.st.TakeMail(c.ID, 5, true)
	w := httptest.NewRecorder()
	g.ctl.ServeHTTP(w, httptest.NewRequest("GET", "/hello", nil))
	if w.Code != http.StatusGone {
		t.Errorf("an ended consult's hello: %d", w.Code)
	}
	if d, _ := e.st.MailState(m.ID); d != store.MailInFlight {
		t.Errorf("its message was handed back: %d", d)
	}
}

// A restart between an agent's request_consult and its start: the consult waits for a handover
// that can never come. Restore starts it again (it was asked to start at once, not handed
// over), rather than holding it for the handover wait.
func TestRestoreRestartsAnAgentAskedConsult(t *testing.T) {
	e, _, agent, rt, _, _ := remoteConsultSetup(t)
	out, err := requestConsultAt(t, e, agent, nil, "review my changes", "")
	if err != nil {
		t.Fatal(err)
	}
	rest, _ := strings.CutPrefix(out, "Started consult agent ")
	cID, _, _ := strings.Cut(rest, " ")
	waitUntil(t, "its first start", func() bool { return controlCount(rt, "consult_start", cID) == 1 })
	rt.dropConsultCommands(cID) // (the restart lost what was queued)
	e.dropRuntime(cID)
	if err := e.st.SetThreadField(cID, "consult", consultHandover); err != nil {
		t.Fatal(err)
	}
	// (a restart takes the first start with it; left running, it keeps restore's from starting)
	waitUntil(t, "its first start's end", func() bool { _, on := e.consultWatch.Load("start:" + cID); return !on })

	threads, _ := e.st.Threads("")
	e.restoreConsults(threads)
	waitUntil(t, "its start", func() bool { return controlCount(rt, "consult_start", cID) == 1 })
	if cur, _ := e.st.Thread(cID); cur.Consult != consultWorking {
		t.Errorf("after the restart it is %q, not started again", cur.Consult)
	}
}

// One with no record at all — the crash cut the start before the record was written: no task to
// start it with and no handover can come, so restore ends it failed instead of leaving it
// waiting (and the asker's report gate clear of it).
func TestRestoreEndsAConsultWithNoRecord(t *testing.T) {
	e, _, agent, _, machine, _ := remoteConsultSetup(t)
	ghost := &store.Thread{ProjectID: agent.ProjectID, ParentID: agent.ID, Kind: "sub", Role: "consult",
		Title: "consult", Status: "starting", Consult: consultHandover, ModelID: agent.ModelID, MachineID: machine}
	if err := e.st.CreateThread(ghost); err != nil {
		t.Fatal(err)
	}
	threads, _ := e.st.Threads("")
	e.restoreConsults(threads)
	waitUntil(t, "its end", func() bool { return e.consultRec(ghost.ID).Outcome != "" })
	if rec := e.consultRec(ghost.ID); rec.Outcome != outcomeFailed {
		t.Errorf("%+v", rec)
	}
}
