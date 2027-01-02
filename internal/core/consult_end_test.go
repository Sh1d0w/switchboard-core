package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The end of a consult agent, its host's container, restarts and the asker's duties.

// remoteConsultSetup: an agent whose container runs on a machine (its runtime and the machine's
// report stand in for Docker), with the consult's config write stood in for.
func remoteConsultSetup(t *testing.T) (e *Engine, opus string, agent *store.Thread, rt *threadRT, machine string, configs *configLog) {
	t.Helper()
	e, work, _, p := mentionSetup(t)
	m, _, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(lead)
	agent = &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Role: "dev", ModelID: p.DefaultModel, Branch: "sb/dev", Status: "idle", MachineID: m.ID}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	if rt, err = e.runtimeOn(agent.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	e.machinePolled(m.ID, []string{agent.ID})
	configs = &configLog{}
	e.consultSeams = &consultSeams{config: configs.add}
	return e, work.ID + "/claude-opus-5-5", agent, rt, m.ID, configs
}

type configLog struct {
	mu  sync.Mutex
	ops []string
}

func (c *configLog) add(id string, remove bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	op := "write " + id
	if remove {
		op = "remove " + id
	}
	c.ops = append(c.ops, op)
	return nil
}

func (c *configLog) has(op string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, o := range c.ops {
		if o == op {
			return true
		}
	}
	return false
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// controlCount counts a runtime's queued commands of a type for a consult.
func controlCount(rt *threadRT, typ, id string) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	n := 0
	for _, c := range rt.control {
		if c.Type == typ && c.Consult == id {
			n++
		}
	}
	return n
}

// launched asks a consult in agent, hands over and waits for consult_start to be queued.
func launched(t *testing.T, e *Engine, agent *store.Thread, opus string, rt *threadRT) *store.Thread {
	t.Helper()
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if !e.launchConsult(c.ID, "the summary", "") {
		t.Fatal("not launched")
	}
	waitUntil(t, "consult_start", func() bool { return controlCount(rt, "consult_start", c.ID) == 1 })
	e.consultHello(c.ID)
	return c
}

func freedEvents(t *testing.T, e *Engine, id string) []map[string]any {
	t.Helper()
	evs, _ := e.st.RecentEvents(id, []string{"consult_freed"}, 10)
	var out []map[string]any
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		out = append(out, p)
	}
	return out
}

// H1: a consult has no branch of its own, so deleting its chat (or the record of one from
// before, that had its asker's) never takes the asker's branch; its record goes with it.
func TestDeletingAConsultKeepsTheAskersBranch(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	if c.Branch != "" {
		t.Errorf("a consult has a branch: %q", c.Branch)
	}
	pr, _ := e.st.Project(c.ProjectID)
	if p := e.renderPreamble(pr, c, &store.Model{}); !strings.Contains(p, "sb/dev") {
		t.Errorf("its prompt doesn't name the branch it works on")
	}
	old := *c
	old.Branch = agent.Branch // (as consults were made at first)
	if refs := ownBranchRefs([]*store.Thread{&old}); len(refs) != 0 {
		t.Errorf("deleting a consult takes %v", refs)
	}
	if refs := ownBranchRefs([]*store.Thread{agent, &old}); len(refs) != 1 || refs[0] != "refs/heads/sb/dev" {
		t.Errorf("deleting the agent with it: %v", refs)
	}
	if repos, err := e.unaccepted(context.Background(), &old); err != nil || len(repos) != 0 {
		t.Errorf("retention holds a consult for its asker's branch: %v %v", repos, err)
	}
	e.endConsult(c.ID, outcomeCancelled, "the user ended it")
	if err := e.DeleteChat(c.ID); err != nil {
		t.Fatal(err)
	}
	if e.st.Setting(consultKey(c.ID)) != "" {
		t.Error("its record outlived its chat")
	}
	if cur, err := e.st.Thread(agent.ID); err != nil || cur.Branch != "sb/dev" {
		t.Errorf("the asker: %+v %v", cur, err)
	}
}

// Deleting the asker while its consult works ends the consult first (its runner told to end
// with the rest) and deletes both, records and all.
func TestDeletingAnAskerMidConsult(t *testing.T) {
	e, opus, agent, rt, _, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 200*time.Millisecond)
	c := launched(t, e, agent, opus, rt)
	if err := e.DeleteChat(agent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Thread(c.ID); err == nil {
		t.Error("its consult outlived it")
	}
	if e.st.Setting(consultKey(c.ID)) != "" {
		t.Error("the consult's record outlived it")
	}
	if g := e.liveRuntime(c.ID); g != nil {
		t.Error("the consult's runtime outlived it")
	}
}

// H2: the host's runner confirms an end (left); one it doesn't confirm in time is -1 ("not
// confirmed"), its consult_end stays queued for a machine's runner, and a late answer confirms
// it (record and chat).
func TestConsultEndConfirmedLateOnAMachine(t *testing.T) {
	e, opus, agent, rt, _, configs := remoteConsultSetup(t)
	consultEndWait.setFor(t, 300*time.Millisecond)

	c := launched(t, e, agent, opus, rt)
	done := make(chan struct{})
	go func() { _ = e.EndConsult(c.ID); close(done) }()
	waitUntil(t, "consult_end", func() bool { return controlCount(rt, "consult_end", c.ID) == 1 })
	e.consultState(rt, c.ID, "ended", "", 2)
	<-done
	if rec := e.consultRec(c.ID); rec.Left != 2 || rec.Outcome != outcomeCancelled {
		t.Errorf("confirmed: %+v", rec)
	}
	if !configs.has("remove " + c.ID) {
		t.Error("its config stayed")
	}

	c2 := launched(t, e, agent, opus, rt)
	_ = e.EndConsult(c2.ID) // (no answer)
	if rec := e.consultRec(c2.ID); rec.Left != -1 {
		t.Errorf("unconfirmed: %+v", rec)
	}
	if fr := freedEvents(t, e, c2.ID); len(fr) != 1 || fr[0]["left"] != float64(-1) {
		t.Errorf("its chat: %+v", fr)
	}
	if !rt.hasConsultEnd(c2.ID) {
		t.Error("a machine's consult_end was dropped")
	}
	if _, ok := e.consultOpenEnds.Load(c2.ID); !ok {
		t.Error("the end isn't tried again")
	}
	e.retryEnds(nil) // (still queued: nothing more)
	if controlCount(rt, "consult_end", c2.ID) != 1 {
		t.Error("queued twice")
	}
	e.consultState(rt, c2.ID, "ended", "", 1) // its runner, late
	if rec := e.consultRec(c2.ID); rec.Left != 1 {
		t.Errorf("confirmed late: %+v", rec)
	}
	if fr := freedEvents(t, e, c2.ID); len(fr) != 2 || !slices.ContainsFunc(fr, func(p map[string]any) bool { return p["confirmed"] == true && p["left"] == float64(1) }) {
		t.Errorf("its chat, confirmed: %+v", fr)
	}

	// a runtime that came back without the queued end gets it again; a container the machine no
	// longer reports confirms it (0)
	c3 := launched(t, e, agent, opus, rt)
	_ = e.EndConsult(c3.ID)
	rt.dropConsultCommands(c3.ID)
	e.retryEnds(nil)
	if !rt.hasConsultEnd(c3.ID) {
		t.Error("the end wasn't asked again")
	}
	e.machinePolled(agent.MachineID, nil)
	rt.mu.Lock()
	rt.started = time.Now().Add(-time.Hour)
	rt.mu.Unlock()
	e.retryEnds(nil)
	if _, ok := e.consultOpenEnds.Load(c3.ID); ok || e.consultRec(c3.ID).Left != 0 {
		t.Errorf("a gone container didn't confirm it: %+v", e.consultRec(c3.ID))
	}
}

// H2a/b: the sweep never ends a consult on a look that failed or a machine gone quiet; a host
// container that's gone ends it at once (nothing to stop: left 0); a machine away past its grace
// ends it, unconfirmed.
func TestSweepGuests(t *testing.T) {
	e, opus, agent, rt, machine, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 200*time.Millisecond)
	open := func(id string) bool { cur, _ := e.st.Thread(id); return cur != nil && cur.Consult == consultWorking }

	c := launched(t, e, agent, opus, rt)
	quiet := func() {
		cn := e.conn(machine)
		cn.mu.Lock()
		cn.lastPoll = time.Now().Add(-time.Minute)
		cn.mu.Unlock()
	}
	quiet()
	g := e.guestOf(agent.ID, c.ID)
	g.mu.Lock()
	g.seen = time.Now().Add(-time.Hour) // (its calls stopped with its machine's)
	g.mu.Unlock()
	e.sweepGuests(nil)
	time.Sleep(100 * time.Millisecond)
	if !open(c.ID) {
		t.Fatal("a quiet machine ended its consult")
	}
	e.machinePolled(machine, []string{agent.ID}) // back
	e.sweepGuests(nil)
	time.Sleep(100 * time.Millisecond)
	if !open(c.ID) {
		t.Fatal("the time its machine was away counted against its runner")
	}

	e.machinePolled(machine, nil) // its container is gone
	rt.mu.Lock()
	rt.started = time.Now().Add(-time.Hour)
	rt.mu.Unlock()
	e.sweepGuests(nil)
	waitUntil(t, "the end", func() bool { return !open(c.ID) })
	waitUntil(t, "its record", func() bool { return e.consultRec(c.ID).Outcome != "" })
	if rec := e.consultRec(c.ID); rec.Left != 0 || !strings.Contains(rec.Why, "container it ran in stopped") || controlCount(rt, "consult_end", c.ID) != 0 {
		t.Errorf("gone: %+v", rec)
	}

	e.machinePolled(machine, []string{agent.ID})
	c2 := launched(t, e, agent, opus, rt)
	consultMachineGrace.setFor(t, 0)
	quiet()
	e.sweepGuests(nil) // (the first look: offline since now)
	time.Sleep(20 * time.Millisecond)
	e.sweepGuests(nil)
	waitUntil(t, "the end", func() bool { return !open(c2.ID) })
	waitUntil(t, "its record", func() bool { return e.consultRec(c2.ID).Outcome != "" })
	if rec := e.consultRec(c2.ID); rec.Left != -1 || !strings.Contains(rec.Why, "offline") {
		t.Errorf("offline: %+v", rec)
	}
}

// H2a: on this server, a guest whose host's container the tick's look didn't see ends (gone);
// one whose host still has a runtime waits for reconcileOne; a failed look sweeps nothing (the
// tick skips it: Reconcile). The runtime of a consult that ended is dropped.
func TestSweepGuestsLocal(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	// (the last endConsult's consult_end: nothing here answers it, so it waits all of consultEndWait)
	consultEndWait.setFor(t, 100*time.Millisecond)
	hold := e.lock("start:" + agent.ID) // (its host never really starts here: the messages' wakes find a start under way)
	hold.Lock()
	t.Cleanup(hold.Unlock)
	e.consultSeams = &consultSeams{config: (&configLog{}).add}
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadField(c.ID, "consult", consultWorking)
	e.updateConsult(c.ID, func(r *consultRecord) { r.Launched = time.Now().UnixMilli() })
	e.guestRuntime(c.ID, agent.ID, store.LocalMachine)
	hrt := &threadRT{id: agent.ID, ch: make(chan struct{}), machine: store.LocalMachine, lastWork: time.Now()}
	setRT(e, agent.ID, hrt)
	open := func() bool { cur, _ := e.st.Thread(c.ID); return cur.Consult == consultWorking }

	e.sweepGuests(map[string]bool{}) // its host has a runtime: reconcileOne decides
	time.Sleep(100 * time.Millisecond)
	if !open() {
		t.Fatal("ended before reconcileOne looked")
	}
	e.sweepGuests(map[string]bool{agent.ID: true})
	time.Sleep(50 * time.Millisecond)
	if !open() {
		t.Fatal("ended with its host up")
	}
	// reconcileOne finds its host's container gone: what ran in it ends, nothing to stop
	free := func() bool {
		if hrt.startMu.TryLock() { // (a start the user's message woke holds it a while)
			hrt.startMu.Unlock()
			return true
		}
		return false
	}
	waitUntil(t, "the host's start", free)
	e.consultSeams.hostUp = func(string) (bool, error) { return false, nil }
	swept := false
	e.consultSeams.sweep = func(string, string) (int, error) { swept = true; return 0, nil }
	e.reconcileOne(context.Background(), agent.ID, hrt, false, time.Hour)
	waitUntil(t, "the end", func() bool { return !open() })
	waitUntil(t, "its record", func() bool { return e.consultRec(c.ID).Outcome != "" })
	if rec := e.consultRec(c.ID); rec.Left != 0 || swept {
		t.Errorf("gone: %+v swept %v", rec, swept)
	}
	if g := e.liveRuntime(c.ID); g != nil {
		t.Error("its runtime stayed")
	}

	// a Docker error never says gone (reconcileOne leaves the host alone)
	c2, _ := askAt(t, e, agent, opus)
	_ = e.st.SetThreadField(c2.ID, "consult", consultWorking)
	e.updateConsult(c2.ID, func(r *consultRecord) { r.Launched = time.Now().UnixMilli() })
	setRT(e, agent.ID, hrt)
	e.consultSeams.hostUp = func(string) (bool, error) { return false, context.DeadlineExceeded }
	waitUntil(t, "the host's start", free)
	e.reconcileOne(context.Background(), agent.ID, hrt, false, time.Hour)
	time.Sleep(100 * time.Millisecond)
	if cur, _ := e.st.Thread(c2.ID); cur.Consult != consultWorking || e.liveRuntime(agent.ID) == nil {
		t.Error("a Docker error ended a host and its consult")
	}

	// a guest runtime left for a consult that ended goes
	e.endConsult(c2.ID, outcomeCancelled, "x")
	e.guestRuntime(c2.ID, agent.ID, store.LocalMachine)
	e.sweepGuests(map[string]bool{agent.ID: true})
	if e.liveRuntime(c2.ID) != nil {
		t.Error("a stale guest runtime stayed")
	}
}

// stopGuest on this server: the runner doesn't answer, so the consult is swept from here; a sweep
// that fails leaves it unconfirmed, and retryEnds sweeps it again (or finds the container gone).
func TestStopGuestLocalSweep(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	var fail, down atomic.Bool
	fail.Store(true)
	e.consultSeams = &consultSeams{config: (&configLog{}).add, sweep: func(string, string) (int, error) {
		if fail.Load() {
			return -1, context.DeadlineExceeded
		}
		return 3, nil
	}, hostUp: func(string) (bool, error) { return !down.Load(), nil }}
	hrt := &threadRT{id: agent.ID, ch: make(chan struct{}), machine: store.LocalMachine, lastWork: time.Now()}
	setRT(e, agent.ID, hrt)
	mk := func() *store.Thread {
		c, err := askAt(t, e, agent, opus)
		if err != nil {
			t.Fatal(err)
		}
		_ = e.st.SetThreadField(c.ID, "consult", consultWorking)
		e.updateConsult(c.ID, func(r *consultRecord) { r.Launched = time.Now().UnixMilli() })
		return c
	}
	c := mk()
	hrt.push(Command{Type: "consult_start", Consult: c.ID}) // (its runner never took it)
	_ = e.EndConsult(c.ID)
	if rec := e.consultRec(c.ID); rec.Left != -1 || hrt.hasConsultEnd(c.ID) || hrt.hasCommand("consult_start", c.ID) {
		t.Errorf("a failed sweep: %+v (queued: end %v, start %v)", rec, hrt.hasConsultEnd(c.ID), hrt.hasCommand("consult_start", c.ID))
	}
	e.retryEnds(map[string]bool{agent.ID: true}) // still failing
	if _, ok := e.consultOpenEnds.Load(c.ID); !ok {
		t.Fatal("given up")
	}
	fail.Store(false)
	e.retryEnds(map[string]bool{agent.ID: true})
	if rec := e.consultRec(c.ID); rec.Left != 3 {
		t.Errorf("swept again: %+v", rec)
	}
	c2 := mk()
	fail.Store(true)
	_ = e.EndConsult(c2.ID)
	e.retryEnds(map[string]bool{}) // (a stale look: its container runs again, a fresh one says)
	if _, ok := e.consultOpenEnds.Load(c2.ID); !ok {
		t.Fatal("confirmed on the tick's stale look")
	}
	down.Store(true)
	e.retryEnds(map[string]bool{}) // its container is gone
	if rec := e.consultRec(c2.ID); rec.Left != 0 {
		t.Errorf("container gone: %+v", rec)
	}
	down.Store(false)
	// StopContainer: what runs in it ends with it, without asking its runner
	c3 := mk()
	e.StopContainer(agent.ID)
	if rec := e.consultRec(c3.ID); rec.Outcome != outcomeFailed || rec.Left != 0 || hrt.hasConsultEnd(c3.ID) {
		t.Errorf("stopped with its host: %+v", rec)
	}
}

// H2d: a consult ended while startGuest prepares (its host's container, the config) gets nothing
// started: no runtime, no launch, no consult_start, and the config it wrote goes.
func TestStartGuestRacesEnd(t *testing.T) {
	e, opus, agent, rt, _, configs := remoteConsultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	e.consultSeams.beforeLaunch = func(id string) {
		e.endConsult(id, outcomeCancelled, "the user ended it")
		close(ended)
	}
	if !e.launchConsult(c.ID, "the summary", "") {
		t.Fatal("not launched")
	}
	<-ended
	waitUntil(t, "the start to give up", func() bool { _, on := e.consultWatch.Load("start:" + c.ID); return !on })
	if controlCount(rt, "consult_start", c.ID) != 0 || e.consultRec(c.ID).Launched != 0 || e.liveRuntime(c.ID) != nil {
		t.Errorf("started after its end: queued %d, %+v", controlCount(rt, "consult_start", c.ID), e.consultRec(c.ID))
	}
	if !configs.has("write "+c.ID) || !configs.has("remove "+c.ID) {
		t.Errorf("its config: %v", configs.ops)
	}
	// and an end after the launch has its runner told
	e.consultSeams.beforeLaunch = nil
	consultEndWait.setFor(t, 100*time.Millisecond)
	c2 := launched(t, e, agent, opus, rt)
	_ = e.EndConsult(c2.ID)
	if controlCount(rt, "consult_end", c2.ID) != 1 {
		t.Error("its runner wasn't told to end it")
	}
}

// M4: after a restart, a working consult whose host runs is taken back (the message it was being
// handed given back), and restoring twice starts nothing twice; an end not confirmed is tried
// again. consultState from another host's runner is ignored.
func TestRestoreConsults(t *testing.T) {
	e, opus, agent, rt, _, _ := remoteConsultSetup(t)
	c := launched(t, e, agent, opus, rt)
	e.dropRuntime(c.ID) // (the server restarted)
	more := &store.Mail{ThreadID: c.ID, FromThread: agent.ID, Kind: "message", Body: "more"}
	_ = e.st.PutMail(more)
	_, _ = e.st.TakeMail(c.ID, 5, true) // in flight when it went
	c2, _ := askAt(t, e, agent, opus)   // waiting for its handover
	c3, _ := askAt(t, e, agent, opus)   // handed over, not launched
	_ = e.st.SetThreadField(c3.ID, "consult", consultWorking)
	c4, _ := askAt(t, e, agent, opus) // ended, not confirmed
	_ = e.st.SetThreadField(c4.ID, "consult", consultEnded)
	e.updateConsult(c4.ID, func(r *consultRecord) { r.Launched, r.Left, r.Outcome = 1, -1, outcomeCancelled })

	threads, _ := e.st.Threads("")
	e.restoreConsults(threads)
	e.restoreConsults(threads) // (a second restore: Docker wasn't up the first time)
	if g := e.guestOf(agent.ID, c.ID); g == nil {
		t.Error("not taken back")
	}
	if d, _ := e.st.MailState(more.ID); d != 0 {
		t.Errorf("its in-flight message: state %d", d)
	}
	waitUntil(t, "c3's start", func() bool { return controlCount(rt, "consult_start", c3.ID) >= 1 })
	time.Sleep(100 * time.Millisecond)
	if n := controlCount(rt, "consult_start", c3.ID); n != 1 {
		t.Errorf("started %d times", n)
	}
	if _, on := e.consultWatch.Load("await:" + c2.ID); !on {
		t.Error("its handover isn't waited for")
	}
	t0 := time.Now()
	e.awaitHandover(c2.ID) // (one waits already: returns)
	if time.Since(t0) > time.Second {
		t.Error("a second wait for the same handover")
	}
	if _, ok := e.consultOpenEnds.Load(c4.ID); !ok {
		t.Error("its unconfirmed end isn't tried again")
	}

	other, _ := e.runtimeOn("tother", agent.MachineID)
	e.consultState(other, c.ID, "exited", "x", 0)
	time.Sleep(50 * time.Millisecond)
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultWorking {
		t.Error("another chat's runner ended it")
	}
	e.consultState(rt, c.ID, "exited", "exit 1", 0)
	waitUntil(t, "its end", func() bool { cur, _ := e.st.Thread(c.ID); return cur.Consult == consultEnded })
}

// M1 (what is closed): a guest is reached only through its own host's sockets; an unknown or
// ended consult's path is 410 Gone (its runner exits), and one this server hasn't taken back yet is
// taken back as it calls. undeliveredCall gives a guest's message back to it, not the host.
func TestConsultRouteIsolation(t *testing.T) {
	e, opus, agent, rt, machine, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	c := launched(t, e, agent, opus, rt)
	other := &store.Thread{ProjectID: agent.ProjectID, Kind: "chat", ModelID: agent.ModelID, MachineID: machine}
	_ = e.st.CreateThread(other)
	ort, _ := e.runtimeOn(other.ID, machine)
	own := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	call := func(host *threadRT, path string) int {
		w := httptest.NewRecorder()
		e.consultRoute(host, own, false).ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code
	}
	if code := call(ort, "/consult/"+c.ID+"/hello"); code != http.StatusGone {
		t.Errorf("another chat's socket reached the consult: %d", code)
	}
	if code := call(rt, "/next"); code != 299 {
		t.Errorf("the host's own call: %d", code)
	}
	e.dropRuntime(c.ID) // (this server restarted)
	if code := call(rt, "/consult/"+c.ID+"/pending"); code == http.StatusGone || e.guestOf(agent.ID, c.ID) == nil {
		t.Errorf("not taken back as it called: %d", code)
	}

	more := &store.Mail{ThreadID: c.ID, FromThread: agent.ID, Kind: "message", Body: "more"}
	_ = e.st.PutMail(more)
	_, _ = e.st.TakeMail(c.ID, 5, true)
	hostMail := &store.Mail{ThreadID: agent.ID, FromThread: "system", Kind: "system", Body: "x"}
	_ = e.st.PutMail(hostMail)
	_, _ = e.st.TakeMail(agent.ID, 50, true)
	pc := &pendingCall{rec: &recorder{header: http.Header{}, status: 200}, path: "/consult/" + c.ID + "/next?idle=1"}
	pc.rec.body.WriteString(`{"type":"prompt","text":"more"}`)
	e.undeliveredCall(ort, pc) // (another host's call: nothing)
	if d, _ := e.st.MailState(more.ID); d != store.MailInFlight {
		t.Errorf("another host's call gave it back: %d", d)
	}
	e.undeliveredCall(rt, pc)
	if d, _ := e.st.MailState(more.ID); d != 0 {
		t.Errorf("its message wasn't given back: %d", d)
	}
	if d, _ := e.st.MailState(hostMail.ID); d != store.MailInFlight {
		t.Errorf("the host's was given back instead: %d", d)
	}

	// /interject as the plugin calls it, with its room in the query: the mail it handed over
	// goes back to the guest (and to the host for the host's own call)
	inter := &store.Mail{ThreadID: c.ID, FromThread: agent.ID, Kind: "agent", Body: "interjected"}
	_ = e.st.PutMail(inter)
	got, err := e.st.InterjectMail(c.ID, 5) // (with what was given back above)
	if err != nil || !slices.ContainsFunc(got, func(m store.Mail) bool { return m.ID == inter.ID }) {
		t.Fatalf("interject the guest's mail: %d mails, %v", len(got), err)
	}
	pc = &pendingCall{rec: &recorder{header: http.Header{}, status: 200}, path: "/consult/" + c.ID + "/interject?room=2000&lines=100"}
	pc.rec.body.WriteString(fmt.Sprintf(`{"text":"x","mail_ids":[%d]}`, inter.ID))
	e.undeliveredCall(rt, pc)
	if d, _ := e.st.MailState(inter.ID); d != 0 {
		t.Errorf("the guest's interjected mail wasn't given back (query in the path): %d", d)
	}
	hostInter := &store.Mail{ThreadID: agent.ID, FromThread: "system", Kind: "system", Body: "y"}
	_ = e.st.PutMail(hostInter)
	if got, err := e.st.InterjectMail(agent.ID, 5); err != nil || !slices.ContainsFunc(got, func(m store.Mail) bool { return m.ID == hostInter.ID }) {
		t.Fatalf("interject the host's mail: %d mails, %v", len(got), err)
	}
	pc = &pendingCall{rec: &recorder{header: http.Header{}, status: 200}, path: "/interject?room=11196&lines=1995"}
	pc.rec.body.WriteString(fmt.Sprintf(`{"text":"y","mail_ids":[%d]}`, hostInter.ID))
	e.undeliveredCall(rt, pc)
	if d, _ := e.st.MailState(hostInter.ID); d != 0 {
		t.Errorf("the host's interjected mail wasn't given back (query in the path): %d", d)
	}

	e.endConsult(c.ID, outcomeCancelled, "x")
	if code := call(rt, "/consult/"+c.ID+"/next"); code != http.StatusGone {
		t.Errorf("an ended consult's call: %d", code)
	}
}

// M3: a consult idle consultIdleEnd with nothing for it ends (reported: finished; else failed,
// and the asker hears why); mail for it, or a question to the user, keeps it.
func TestIdleConsultEnds(t *testing.T) {
	e, opus, agent, rt, _, _ := remoteConsultSetup(t)
	consultEndWait.setFor(t, 100*time.Millisecond)
	c := launched(t, e, agent, opus, rt)
	consultIdleEnd.setFor(t, 0)
	g := e.guestOf(agent.ID, c.ID)
	g.mu.Lock()
	g.lastWork = time.Now().Add(-time.Minute)
	g.mu.Unlock()
	_ = e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: agent.ID, Kind: "message", Body: "more"})
	e.sweepGuests(nil)
	time.Sleep(100 * time.Millisecond)
	if cur, _ := e.st.Thread(c.ID); cur.Consult != consultWorking {
		t.Fatal("ended with mail waiting")
	}
	_ = e.st.DropMail(c.ID)
	_, _ = e.st.TakeMail(agent.ID, 50, false)
	e.sweepGuests(nil)
	waitUntil(t, "its end", func() bool { return e.consultRec(c.ID).Outcome != "" })
	if rec := e.consultRec(c.ID); rec.Outcome != outcomeFailed || !strings.Contains(rec.Why, "idle") {
		t.Errorf("%+v", rec)
	}
	waitUntil(t, "the asker being told", func() bool { // (after the outcome is saved)
		ms, _ := e.st.TakeMail(agent.ID, 10, false)
		return slices.ContainsFunc(ms, func(m store.Mail) bool { return strings.Contains(m.Body, "sat idle") })
	})
}

// The asker's duties: a turn ended without acknowledging a report it was handed is reminded
// three times, then the user is told; a handover not given in time, or a turn ended without
// it, starts the consult on the record alone.
func TestConsultAckRemindersAndHandover(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	c, err := askAt(t, e, agent, opus)
	if err != nil {
		t.Fatal(err)
	}
	e.launchConsult(c.ID, "s", "")
	_, _ = e.st.TakeMail(agent.ID, 50, false)
	cur, _ := e.st.Thread(c.ID)
	if _, err := e.callTool(context.Background(), nil, cur, "report", json.RawMessage(`{"result":"found it\n**Changes** none"}`)); err != nil {
		t.Fatal(err)
	}
	reminders := func() int {
		ms, _ := e.st.TakeMail(agent.ID, 10, false)
		n := 0
		for _, m := range ms {
			if strings.Contains(m.Body, "haven't acknowledged the report of consult agent") {
				n++
			}
		}
		return n
	}
	e.consultAckCheck(agent, "end_turn") // not handed yet
	if n := reminders(); n != 0 {
		t.Fatalf("reminded before it was handed the report: %d", n)
	}
	// (reminders() took the report: handed now)
	for i := 1; i <= maxAckReminders; i++ {
		e.consultAckCheck(agent, "end_turn")
		if n := reminders(); n != 1 {
			t.Fatalf("turn %d: %d reminders", i, n)
		}
	}
	e.consultAckCheck(agent, "end_turn")
	if n := reminders(); n != 0 {
		t.Error("a fourth reminder")
	}
	evs, _ := e.st.RecentEvents(agent.ID, []string{"error"}, 5)
	if len(evs) != 1 || !strings.Contains(string(evs[0].Payload), "after 3 reminders") {
		t.Errorf("the user wasn't told: %d", len(evs))
	}
	e.consultAckCheck(agent, "end_turn")
	if evs, _ := e.st.RecentEvents(agent.ID, []string{"error"}, 5); len(evs) != 1 {
		t.Error("told twice")
	}

	// no handover in time: on the record, and both chats say so
	consultHandoverWait.setFor(t, 50*time.Millisecond)
	c2, _ := askAt(t, e, agent, opus)
	var ms []store.Mail
	waitUntil(t, "its task", func() bool { ms, _ = e.st.TakeMail(c2.ID, 5, false); return len(ms) > 0 }) // (put after its state)
	if len(ms) != 1 || !strings.Contains(ms[0].Body, "didn't hand over (it didn't hand over within") {
		t.Errorf("its task: %+v", ms)
	}
	consultHandoverWait.setFor(t, 3*time.Minute)
	c3, _ := askAt(t, e, agent, opus)
	e.handoverTurnEnded(agent) // the request not handed to it yet: waits
	if x, _ := e.st.Thread(c3.ID); x.Consult != consultHandover {
		t.Fatal("started before its request reached the asker")
	}
	_, _ = e.st.TakeMail(agent.ID, 50, false)
	e.handoverTurnEnded(agent)
	if x, _ := e.st.Thread(c3.ID); x.Consult != consultWorking {
		t.Fatal("a turn that ended without handing over didn't start it")
	}
	ms, _ = e.st.TakeMail(agent.ID, 10, false)
	if len(ms) == 0 || !strings.Contains(ms[len(ms)-1].Body, "ended its turn without handing over") {
		t.Errorf("the asker's note: %+v", ms)
	}
}

// However the asker fails to hand over, the consult gets the whole record.
func TestConsultWithoutHandoverGetsPriorWork(t *testing.T) {
	for name, c := range map[string]struct {
		why string
		act func(e *Engine, agent *store.Thread)
	}{
		"timeout": {"it didn't hand over within", func(e *Engine, agent *store.Thread) {}},
		"turn end": {"it ended its turn without handing over", func(e *Engine, agent *store.Thread) {
			_, _ = e.st.TakeMail(agent.ID, 50, false)
			e.handoverTurnEnded(agent)
		}},
		"failure": {"its chat failed", func(e *Engine, agent *store.Thread) { e.setStatus(agent, "error") }},
		"stop": {"its chat was stopped", func(e *Engine, agent *store.Thread) {
			_ = e.st.SetSetting(userStoppedKey(agent.ID), "1")
			e.setStatus(agent, "stopped")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e, opus, lead, agent := consultSetup(t)
			e.consultSeams = &consultSeams{start: func(string) {}}
			priorWorkSeed(t, e, lead, agent)
			k := &store.Thread{ProjectID: agent.ProjectID, ParentID: agent.ID, Kind: "sub", Role: "consult", ModelID: opus, Consult: consultHandover}
			if err := e.st.CreateThread(k); err != nil {
				t.Fatal(err)
			}
			asked := time.Now()
			if name == "timeout" {
				asked = asked.Add(-time.Hour)
			}
			m := &store.Mail{ThreadID: agent.ID, FromThread: "user", Kind: "user", Body: "ask it"}
			if err := e.st.PutMail(m); err != nil {
				t.Fatal(err)
			}
			e.updateConsult(k.ID, func(r *consultRecord) { r.Asker, r.Task, r.Asked, r.Mail = agent.ID, "look", asked.UnixMilli(), m.ID })
			c.act(e, agent)
			if name != "turn end" {
				e.awaitHandover(k.ID)
			}
			wantParts(t, "its message", taskMail(t, e, k.ID), append([]string{"didn't hand over (" + c.why}, priorWorkParts...))
		})
	}
}

// Low: a chat that can't ask consults isn't offered hand_over or ack_consult; ack_consult
// acknowledges once.
func TestConsultToolsWhereTheyApply(t *testing.T) {
	e, opus, lead, agent := consultSetup(t)
	c, _ := askAt(t, e, agent, opus)
	for _, th := range []*store.Thread{lead, c} {
		if n := consultToolNames(e, th); n["hand_over"] || n["ack_consult"] {
			t.Errorf("%s (level %d) is offered hand_over/ack_consult", th.Kind, e.level(th))
		}
	}
	if n := consultToolNames(e, agent); !n["hand_over"] || !n["ack_consult"] {
		t.Error("the agent can't hand over")
	}
	e.launchConsult(c.ID, "s", "")
	cur, _ := e.st.Thread(c.ID)
	_, _ = e.callTool(context.Background(), nil, cur, "report", json.RawMessage(`{"result":"x\n**Changes** none"}`))
	var wg sync.WaitGroup
	outs := make([]string, 4)
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], _ = e.ackConsult(agent, c.ID, "adopted", "kept it")
		}()
	}
	wg.Wait()
	first := 0
	for _, o := range outs {
		if o == "Acknowledged." {
			first++
		}
	}
	if first != 1 {
		t.Errorf("acknowledged first by %d calls: %q", first, outs)
	}
	evs, _ := e.st.RecentEvents(agent.ID, []string{"consult_ack"}, 10)
	if len(evs) != 1 {
		t.Errorf("acknowledged %d times", len(evs))
	}
}

// setRT puts a test's runtime in place of the chat's; one a start made meanwhile (its sockets
// served) is closed, or Close would wait for it.
func setRT(e *Engine, id string, rt *threadRT) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if old := e.rts[id]; old != nil && old != rt {
		for _, s := range old.servers {
			s.Close()
		}
	}
	e.rts[id] = rt
}
