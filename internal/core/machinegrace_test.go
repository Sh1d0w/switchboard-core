package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A machine's short drop-out (a saturated download, a Wi-Fi drop-out): its containers keep
// running there while its polls fail. Within machineGrace nothing about its chats changes
// (no false "stopped", no false "died mid-turn" notices, no requeued mail); past it, the
// day's behaviour stands and a chat taken back comes back as its machine says it is.

// machineGraceSetup: a chat on a machine, its runtime live and the machine's last poll at
// the past; the chat's start is old enough that awaitingReport doesn't cover it.
func machineGraceSetup(t *testing.T, status string) (e *Engine, m *store.Machine, lead, child *store.Thread, rt *threadRT) {
	t.Helper()
	e = newTestEngine(t)
	p := &store.Project{Name: "grace"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	m, _, err := e.st.CreateMachine("flaky", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	lead = &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Title: "coordinator"}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	child = &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Role: "dev", ModelID: p.DefaultModel, MachineID: m.ID}
	if err := e.st.CreateThread(child); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetThreadStatus(child.ID, status); err != nil {
		t.Fatal(err)
	}
	if rt, err = e.runtimeOn(child.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.started = time.Now().Add(-time.Hour) // reported long ago: the tick judges by the machine's report now
	rt.mu.Unlock()
	e.machinePolled(m.ID, []string{child.ID})
	return e, m, lead, child, rt
}

// offline puts the machine's last poll at the past (it stopped polling): quiet for quietFor,
// with the machine's agent process at boot. The control plane knew of it long before its
// last poll (the real invariant: a poll is never older than the conn).
func offline(t *testing.T, e *Engine, m *store.Machine, quietFor time.Duration, boot string) {
	t.Helper()
	c := e.conn(m.ID)
	c.mu.Lock()
	c.lastPoll = time.Now().Add(-quietFor)
	c.born = time.Now().Add(-quietFor - time.Hour)
	c.boot = boot
	c.running = map[string]bool{}
	c.mu.Unlock()
}

func chatStatus(t *testing.T, e *Engine, id string) string {
	t.Helper()
	th, err := e.st.Thread(id)
	if err != nil {
		t.Fatal(err)
	}
	return th.Status
}

// diedNotices counts the lead's mail telling of an agent that died in its work.
func diedNotices(t *testing.T, e *Engine, lead *store.Thread) int {
	t.Helper()
	ms, err := e.st.WaitingMail(lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ml := range ms {
		if strings.Contains(ml.Body, "stopped in the middle of its work") {
			n++
		}
	}
	return n
}

// A chat mid-turn on a machine that drops out within its grace: it stays running, its mail
// waits (taken again once, when the runner takes it), its coordinator hears nothing false,
// and the turn's end — however late it arrives — brings it back to idle.
func TestMachineDropOutWithinGraceKeepsTheChat(t *testing.T) {
	e, m, lead, child, rt := machineGraceSetup(t, "running")
	machineGrace.setFor(t, 2*time.Minute)
	if err := e.st.PutMail(&store.Mail{ThreadID: child.ID, Kind: "agent", Body: "carry on"}); err != nil {
		t.Fatal(err)
	}
	offline(t, e, m, time.Minute, "boot-1") // quiet past machineOffline, within the grace
	if !e.conn(m.ID).inGrace() {
		t.Fatal("the machine is not within its grace")
	}
	if e.machineHold(rt) != true { // what the Reconcile tick does with it: leaves it alone
		t.Fatal("the tick does not hold the chat")
	}
	if chatStatus(t, e, child.ID) != "running" {
		t.Fatalf("status %s", chatStatus(t, e, child.ID))
	}
	if e.liveRuntime(child.ID) == nil {
		t.Fatal("the runtime was dropped")
	}
	if n, _ := e.st.PendingMail(child.ID); n != 1 {
		t.Fatalf("%d messages waiting", n)
	}
	if n := diedNotices(t, e, lead); n != 0 {
		t.Fatalf("%d false notices", n)
	}

	// The machine is back, its container still running and its turn still on: nothing about
	// the chat changes (its runner takes the waiting message itself).
	e.machinePolled(m.ID, []string{child.ID})
	busy := []string{child.ID}
	e.reconcileMachine(m, []string{child.ID}, &busy, "boot-1")
	if chatStatus(t, e, child.ID) != "running" {
		t.Fatalf("status %s", chatStatus(t, e, child.ID))
	}
	if n, _ := e.st.PendingMail(child.ID); n != 1 {
		t.Fatalf("%d messages waiting after the machine came back", n)
	}
	if n := diedNotices(t, e, lead); n != 0 {
		t.Fatalf("%d false notices", n)
	}
	if _, dropped := e.midTurnDropped.Load(child.ID); dropped {
		t.Fatal("the drop was remembered, though nothing was dropped")
	}

	// The turn's end, buffered through the drop-out, arrives: the chat is idle again.
	body, _ := json.Marshal([]map[string]any{{"type": "run_finished", "payload": map[string]string{"stop_reason": "end_turn"}}})
	rt.ctl.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/events", strings.NewReader(string(body))))
	if chatStatus(t, e, child.ID) != "idle" {
		t.Fatalf("status %s after the turn ended", chatStatus(t, e, child.ID))
	}
}

// The same drop-out past the grace: today's behaviour (stopped, the coordinator told), and
// the chat taken back as its machine says it is — running when the turn went on, idle when
// it didn't. An older machine (no turn state reported) and an agent restarted in between
// (its own state lost) fall back to what the control plane remembered of the drop.
func TestMachineDropOutPastGraceThenTakenBack(t *testing.T) {
	t.Run("turn went on", func(t *testing.T) {
		e, m, lead, child, rt := machineGraceSetup(t, "running")
		machineGrace.setFor(t, time.Second)
		offline(t, e, m, time.Minute, "boot-1")
		if e.machineHold(rt) {
			t.Fatal("the tick holds a machine past its grace")
		}
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		if chatStatus(t, e, child.ID) != "stopped" || e.liveRuntime(child.ID) != nil {
			t.Fatalf("status %s, runtime kept", chatStatus(t, e, child.ID))
		}
		if n := diedNotices(t, e, lead); n != 1 {
			t.Fatalf("%d notices", n)
		}
		if _, dropped := e.midTurnDropped.Load(child.ID); !dropped {
			t.Fatal("the mid-turn drop was not remembered")
		}
		busy := []string{child.ID}
		e.reconcileMachine(m, []string{child.ID}, &busy, "boot-1")
		if chatStatus(t, e, child.ID) != "running" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
		if rt := e.liveRuntime(child.ID); rt == nil || !rt.busy {
			t.Fatal("taken back running, but the server does not see the turn as on")
		}
	})
	t.Run("older machine, turn went on", func(t *testing.T) {
		e, m, _, child, rt := machineGraceSetup(t, "running")
		machineGrace.setFor(t, time.Second)
		offline(t, e, m, time.Minute, "boot-1")
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		e.reconcileMachine(m, []string{child.ID}, nil, "") // (reports no turn state)
		if chatStatus(t, e, child.ID) != "running" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
	})
	t.Run("agent restarted in between", func(t *testing.T) {
		e, m, _, child, rt := machineGraceSetup(t, "running")
		machineGrace.setFor(t, time.Second)
		offline(t, e, m, time.Minute, "boot-1")
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		busy := []string{} // (the new agent's own state: empty, and it can't vouch for the drop)
		e.reconcileMachine(m, []string{child.ID}, &busy, "boot-2")
		if chatStatus(t, e, child.ID) != "running" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
	})
	t.Run("turn ended during the drop-out", func(t *testing.T) {
		e, m, _, child, rt := machineGraceSetup(t, "running")
		machineGrace.setFor(t, time.Second)
		offline(t, e, m, time.Minute, "boot-1")
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		busy := []string{} // (the same agent process says no turn is on)
		e.reconcileMachine(m, []string{child.ID}, &busy, "boot-1")
		if chatStatus(t, e, child.ID) != "idle" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
	})
}

// An idle chat dropped past the grace comes back idle (nothing says a turn was on).
func TestMachineDropOutPastGraceIdleChatBack(t *testing.T) {
	t.Run("machine reports its turns", func(t *testing.T) {
		e, m, lead, child, rt := machineGraceSetup(t, "idle")
		machineGrace.setFor(t, time.Second)
		offline(t, e, m, time.Minute, "boot-1")
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		if chatStatus(t, e, child.ID) != "stopped" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
		if n := diedNotices(t, e, lead); n != 0 {
			t.Fatalf("%d notices for an idle chat", n)
		}
		if _, dropped := e.midTurnDropped.Load(child.ID); dropped {
			t.Fatal("an idle chat's drop was remembered as mid-turn")
		}
		e.reconcileMachine(m, []string{child.ID}, &[]string{}, "boot-1")
		if chatStatus(t, e, child.ID) != "idle" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
	})
	t.Run("older machine", func(t *testing.T) {
		e, m, _, child, rt := machineGraceSetup(t, "idle")
		machineGrace.setFor(t, time.Second)
		offline(t, e, m, time.Minute, "boot-1")
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		e.reconcileMachine(m, []string{child.ID}, nil, "") // (reports no turn state: nothing was remembered either)
		if chatStatus(t, e, child.ID) != "idle" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
	})
}

// The machine online and not reporting the chat's container: really gone, as today —
// stopped, and its coordinator told (the grace is for machines away, not for containers dead) —
// including one that comes back within its grace without the container.
func TestMachineOnlineWithoutContainerIsGone(t *testing.T) {
	t.Run("online, container gone", func(t *testing.T) {
		e, m, lead, child, rt := machineGraceSetup(t, "running")
		machineGrace.setFor(t, 2*time.Minute)
		e.machinePolled(m.ID, nil) // online, polling, and the chat's container isn't among them
		if e.machineHold(rt) {
			t.Fatal("the tick holds a chat whose machine is online and doesn't report it")
		}
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		if chatStatus(t, e, child.ID) != "stopped" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
		if n := diedNotices(t, e, lead); n != 1 {
			t.Fatalf("%d notices", n)
		}
	})
	t.Run("back within its grace, container gone", func(t *testing.T) {
		e, m, lead, child, rt := machineGraceSetup(t, "running")
		machineGrace.setFor(t, 2*time.Minute)
		offline(t, e, m, time.Minute, "boot-1") // away, within its grace
		if !e.machineHold(rt) {
			t.Fatal("the tick does not hold the chat while its machine is away")
		}
		e.machinePolled(m.ID, nil) // back and polling, and the chat's container isn't among them
		if e.machineHold(rt) {
			t.Fatal("the grace masks a container that is really gone")
		}
		e.reconcileOne(context.Background(), child.ID, rt, false, time.Hour)
		if chatStatus(t, e, child.ID) != "stopped" {
			t.Fatalf("status %s", chatStatus(t, e, child.ID))
		}
		if n := diedNotices(t, e, lead); n != 1 {
			t.Fatalf("%d notices", n)
		}
	})
}

// The grace runs from the machine's last poll, or from when this control plane first knew
// of it if it hasn't polled since (a restart); placement waits the rest of it for a home
// machine within grace, the minute otherwise.
func TestMachineGraceWindow(t *testing.T) {
	e := newTestEngine(t)
	machineOffline.setFor(t, 100*time.Millisecond)
	machineGrace.setFor(t, 300*time.Millisecond)
	m, _, err := e.st.CreateMachine("newborn", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	c := e.conn(m.ID) // never polled: the grace runs from knowing of it
	if !c.inGrace() || c.graceLeft() <= 0 {
		t.Fatal("a machine never polled is not within its grace")
	}
	time.Sleep(350 * time.Millisecond)
	if c.inGrace() || c.graceLeft() != 0 {
		t.Fatal("the grace did not run out")
	}
	if left := e.machineWait(m.ID); left != time.Minute {
		t.Fatalf("placement waits %v for a machine past its grace", left)
	}
	c.mu.Lock() // polled once (after this control plane knew of it), then quiet
	c.lastPoll = time.Now().Add(-150 * time.Millisecond)
	c.mu.Unlock()
	if !c.inGrace() {
		t.Fatal("a machine quiet a moment is not within its grace")
	}
	time.Sleep(200 * time.Millisecond)
	if c.inGrace() || c.graceLeft() != 0 {
		t.Fatal("the grace did not run out from the poll")
	}
}

// A command for a machine that dropped out within its grace waits for it rather than fail
// ("the machine went offline" is for one past it); a command the machine never took in its
// lifetime fails instead of waiting for ever.
func TestCommandWaitsWithinGrace(t *testing.T) {
	e := newTestEngine(t)
	m, _, err := e.st.CreateMachine("flaky", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	commandLook.setFor(t, 100*time.Millisecond)
	machineGrace.setFor(t, 2*time.Minute)
	offline(t, e, m, time.Minute, "boot-1")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second) // (several looks)
	defer cancel()
	_, err = e.commandData(ctx, m.ID, "usage", struct{}{})
	if err == nil || !strings.Contains(err.Error(), "didn't answer") {
		t.Fatalf("err %v", err)
	}
	machineGrace.setFor(t, time.Second)
	offline(t, e, m, time.Minute, "boot-1")
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	_, err = e.commandData(ctx2, m.ID, "usage", struct{}{})
	if err == nil || !strings.Contains(err.Error(), "went offline") {
		t.Fatalf("err %v", err)
	}
}
