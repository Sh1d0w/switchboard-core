package core

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// loadChat: a chat with a container on the machine, in the status, last at work ago.
func loadChat(t *testing.T, e *Engine, projectID, machine, kind, status string, ago time.Duration) (*store.Thread, *threadRT) {
	t.Helper()
	th := &store.Thread{ProjectID: projectID, Kind: kind, MachineID: machine}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetThreadStatus(th.ID, status); err != nil {
		t.Fatal(err)
	}
	th.Status = status
	rt, err := e.runtimeOn(th.ID, machine)
	if err != nil {
		t.Fatal(err)
	}
	rt.setLastWork(time.Now().Add(-ago))
	return th, rt
}

func loadPool(t *testing.T) (*Engine, *store.Project, *store.Machine) {
	t.Helper()
	e := newTestEngine(t)
	p := &store.Project{Name: "load"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	m, _, err := e.st.CreateMachine("box", nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	return e, p, m
}

func capacityUsed(e *Engine, machine string) int {
	n, _ := e.machineLoad(machine)
	return n
}

func TestMachineCountsActiveChatsNotContainers(t *testing.T) {
	e, p, m := loadPool(t)
	for _, s := range []string{"running", "running", "running", "running", "idle", "stopped", "stopped", "stopped", "stopped", "done", "done"} {
		loadChat(t, e, p.ID, m.ID, "sub", s, 0)
	}
	running := func() int {
		t.Helper()
		ms, err := e.Machines()
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(ms, func(v MachineView) bool { return v.ID == m.ID })
		return ms[i].Running
	}
	if n, up := running(), len(e.chatsOn(m.ID)); n != 5 || up != 11 {
		t.Fatalf("%d chats of %d containers, want 5 of 11", n, up)
	}
	if a := e.opHealthMachines(); !strings.Contains(a.Text, "5 active chats") {
		t.Errorf("health: %q", a.Text)
	}
	th, _ := loadChat(t, e, p.ID, m.ID, "sub", "running", 0)
	if n := running(); n != 6 {
		t.Errorf("%d chats with one more at work, want 6", n)
	}
	if err := e.Stop(th.ID, false); err != nil {
		t.Fatal(err)
	}
	if n := running(); n != 5 {
		t.Errorf("%d chats after a stop, want 5", n)
	}
}

func TestStopTellsAppsTheLoadChanged(t *testing.T) {
	e, p, _ := loadPool(t)
	th := &store.Thread{ProjectID: p.ID, Kind: "sub"} // (no runtime: making one says it too)
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	e.setStatus(th, "running")
	sub := e.hub.Subscribe("")
	if err := e.Stop(th.ID, false); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev := <-sub.C:
			if ev.Type == "machines" {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no machines event")
		}
	}
}

func TestStoppedChatsContainerStopsSoon(t *testing.T) {
	e, p, m := loadPool(t)
	for _, c := range []struct {
		name, kind, status string
		ago                time.Duration
		busy, stops        bool
	}{
		{"stopped", "sub", "stopped", 3 * time.Minute, false, true},
		{"stopped just now", "sub", "stopped", time.Minute, false, false},
		{"stopped, its turn still ending", "sub", "stopped", time.Hour, true, false},
		{"stopped coordinator, warmed up", "orchestrator", "stopped", 3 * time.Minute, false, false},
		{"idle", "sub", "idle", 3 * time.Minute, false, false},
		{"running", "sub", "running", time.Hour, true, false},
	} {
		th, rt := loadChat(t, e, p.ID, m.ID, c.kind, c.status, c.ago)
		rt.mu.Lock()
		rt.busy = c.busy
		rt.mu.Unlock()
		e.conn(m.ID).take()
		e.reconcileOne(context.Background(), th.ID, rt, true, 30*time.Minute)
		told := slices.ContainsFunc(e.conn(m.ID).take(), func(q MachineCommand) bool {
			return q.Type == "stop" && strings.Contains(string(q.Payload), th.ID)
		})
		if gone := e.liveRuntime(th.ID) == nil; gone != c.stops || told != c.stops {
			t.Errorf("%s: gone %v, machine told %v, want %v", c.name, gone, told, c.stops)
		}
		if got := chatStatus(t, e, th.ID); got != c.status {
			t.Errorf("%s: now %s", c.name, got)
		}
	}
}

func TestDrainedMachineWaitsForStoppedChatsContainers(t *testing.T) {
	e, p, m := loadPool(t)
	th, _ := loadChat(t, e, p.ID, m.ID, "sub", "stopped", 0)
	m.State = "draining"
	if err := e.st.UpdateMachine(m); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetSetting("remove_machine:"+m.ID, "1")
	e.reapMachines()
	if _, err := e.st.Machine(m.ID); err != nil {
		t.Fatal("removed with a chat's container still up")
	}
	e.dropRuntime(th.ID)
	e.reapMachines()
	if _, err := e.st.Machine(m.ID); err == nil {
		t.Fatal("still in the pool with nothing on it")
	}
}

// Capacity is a preference that active chats fill: stopped ones leave room, and when every
// machine is full a chat is still placed.
func TestPlacementCapacityCountsActiveChats(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"a": hostUsage(0.05, 8, 28, 300), "b": hostUsage(0.6, 8, 28, 300)}, nil)
	f.e.sampleMachines(context.Background())
	p := f.project(t)
	for _, id := range []string{"a", "b"} {
		m, _ := f.e.st.Machine(ids[id])
		m.Capacity = 2
		if err := f.e.st.UpdateMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	stopped := []*store.Thread{}
	for range 2 {
		th, _ := loadChat(t, f.e, p.ID, ids["a"], "sub", "stopped", 0)
		stopped = append(stopped, th)
	}
	if got := f.place(t, f.chat(t, p), p); got != ids["a"] {
		t.Fatalf("stopped chats fill a machine: placed on %s", got)
	}
	for _, th := range stopped {
		f.e.setStatus(th, "running")
	}
	if got := f.place(t, f.chat(t, p), p); got != ids["b"] {
		t.Fatalf("a full machine is passed over: placed on %s", got)
	}
	for range 2 {
		loadChat(t, f.e, p.ID, ids["b"], "sub", "running", 0)
	}
	if got := f.place(t, f.chat(t, p), p); got == "" {
		t.Fatal("every machine full: the chat has to start all the same")
	}
}

// Two machines at worker capacity or near it: an orchestrator goes to the one with the most
// headroom though it's full, a worker to the one with room.
func TestPlaceOrchestratorAtWorkerCapacity(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"full": hostUsage(0.1, 8, 24, 300), "room": hostUsage(0.5, 8, 16, 300)}, nil)
	f.e.sampleMachines(context.Background())
	p := f.project(t)
	f.e.markWarm(ids["room"], p) // (an orchestrator runs the base image: no bonus)
	for range 7 {                // (capacity 4)
		loadChat(t, f.e, p.ID, ids["full"], "sub", "running", 0)
	}
	lead := f.orchestrator(t, p)
	if got := f.place(t, lead, p); got != ids["full"] {
		t.Errorf("orchestrator on %s, want the machine with the most headroom", got)
	}
	for _, s := range placedEvent(t, f.e, lead.ID)["scores"].([]any) {
		if s := s.(map[string]any); s["slots"] != 1.0 || s["image"] != false {
			t.Errorf("an orchestrator's score: %v", s)
		}
	}
	worker := f.chat(t, p)
	if got := f.place(t, worker, p); got != ids["room"] {
		t.Errorf("worker on %s, want the machine with room", got)
	}
	if r := f.e.Placement(worker.ID)["reason"]; !strings.Contains(r, "full is full") {
		t.Errorf("worker's reason %q", r)
	}
}

func TestPlaceOrchestratorKeepsToTheFloors(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"short": hostUsage(0.05, 8, 0.5, 300), "ok": hostUsage(0.7, 8, 8, 300)}, nil)
	f.e.sampleMachines(context.Background())
	p := f.project(t)
	if got := f.place(t, f.orchestrator(t, p), p); got != ids["ok"] {
		t.Errorf("orchestrator on %s, which is out of memory", got)
	}
}

// Orchestrators live on a machine, or on their way to it, leave its whole capacity to workers.
func TestOrchestratorsTakeNoCapacity(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"a": hostUsage(0.05, 8, 28, 300), "b": hostUsage(0.1, 8, 27, 300)}, nil)
	f.e.sampleMachines(context.Background())
	p := f.project(t)
	for range 5 { // (capacity 4)
		loadChat(t, f.e, p.ID, ids["a"], "orchestrator", "idle", 0)
	}
	for range 3 {
		if got := f.place(t, f.orchestrator(t, p), p); got != ids["a"] {
			t.Fatalf("orchestrator on %s, want the idler machine", got)
		}
	}
	if n := len(f.e.place.reserved); n != 0 {
		t.Errorf("orchestrators reserved %d places", n)
	}
	worker := f.chat(t, p)
	if got := f.place(t, worker, p); got != ids["a"] {
		t.Errorf("worker on %s: orchestrators count against capacity", got)
	}
	if n := len(f.e.place.reserved); n != 1 {
		t.Errorf("%d places reserved with one worker on its way", n)
	}
	loadChat(t, f.e, p.ID, ids["a"], "sub", "running", 0)
	ms, err := f.e.Machines()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(ms, func(v MachineView) bool { return v.ID == ids["a"] })
	if ms[i].Running != 1 || ms[i].Orchestrators != 5 {
		t.Errorf("the apps are told %d chats and %d orchestrators, want 1 and 5", ms[i].Running, ms[i].Orchestrators)
	}
	// one from before, still with its checkout, is a chat like any other until it starts lean
	old, _ := loadChat(t, f.e, p.ID, ids["a"], "orchestrator", "idle", 0)
	if err := f.e.st.SetThreadField(old.ID, "branch", "sb/"+old.ID); err != nil {
		t.Fatal(err)
	}
	if chats, leads := f.e.machineLoad(ids["a"]); chats != 2 || leads != 5 {
		t.Errorf("with one from before: %d chats and %d orchestrators, want 2 and 5", chats, leads)
	}
	// an agent asking how busy its machine is hears of them all
	worker.MachineID = ids["a"]
	if out, err := f.e.machineStatus(context.Background(), nil, worker); err != nil || !strings.Contains(out, "Running here: 7 chats, yours included") {
		t.Errorf("machine_status: %q %v", out, err)
	}
}

// The only machine, over its workers' capacity: both are placed there, and only the worker reserves.
func TestPlaceOnTheOnlyMachineAtCapacity(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"only": hostUsage(0.95, 8, 2.8, 300)}, nil)
	p := f.project(t)
	for range 7 {
		loadChat(t, f.e, p.ID, ids["only"], "sub", "running", 0)
	}
	lead, worker := f.orchestrator(t, p), f.chat(t, p)
	for _, th := range []*store.Thread{lead, worker} {
		if got := f.place(t, th, p); got != ids["only"] {
			t.Errorf("%s placed on %q", th.Kind, got)
		}
	}
	_, leads := f.e.place.reserved[lead.ID]
	_, workers := f.e.place.reserved[worker.ID]
	if leads || !workers {
		t.Errorf("reserved: orchestrator %v, worker %v", leads, workers)
	}
}

// A machine's report can be from before a stop reached it: the stopped chat isn't taken back,
// and a stop that got lost is sent again.
func TestStoppedChatIsNotTakenBackFromALateReport(t *testing.T) {
	e, p, m := loadPool(t)
	th, _ := loadChat(t, e, p.ID, m.ID, "sub", "stopped", 0)
	seen := map[string]bool{}
	stops := func() (n int) { // new ones: a command not acknowledged is handed out again
		for _, q := range e.conn(m.ID).take() {
			if q.Type == "stop" && !seen[q.ID] {
				seen[q.ID] = true
				n++
			}
		}
		return n
	}
	report := func(ids ...string) { e.reconcileMachine(m, ids, &[]string{}, "boot") }
	e.StopContainer(th.ID)
	if n := stops(); n != 1 {
		t.Fatalf("%d stops sent", n)
	}
	report(th.ID)
	if e.liveRuntime(th.ID) != nil || chatStatus(t, e, th.ID) != "stopped" || stops() != 0 {
		t.Fatal("taken back from a report older than its stop")
	}
	lost := func() {
		e.machineStops.Store(th.ID, machineStop{m.ID, time.Now().Add(-2 * stopAgainAfter)})
	}
	lost()
	report(th.ID)
	if n := stops(); n != 1 || e.liveRuntime(th.ID) != nil {
		t.Fatalf("a lost stop: %d sent again", n)
	}
	lost()
	report()
	if _, ok := e.machineStops.Load(th.ID); ok {
		t.Error("a stop that worked is still remembered")
	}

	// started again since: a report takes it back as ever (its runtime went while the machine was away)
	e.stopOnMachine(m.ID, th.ID)
	if _, err := e.runtimeOn(th.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	e.dropRuntime(th.ID)
	report(th.ID)
	if e.liveRuntime(th.ID) == nil {
		t.Error("a chat started after its stop wasn't taken back")
	}
}

// The user's Stop holds when the chat's machine reports it again after the server restarted, or
// after the machine was away (its turn never heard the Stop): it stays stopped, and goes soon.
func TestStoppedChatTakenBackStaysStopped(t *testing.T) {
	for _, turnOn := range []bool{false, true} {
		e, p, m := loadPool(t)
		th, _ := loadChat(t, e, p.ID, m.ID, "sub", "running", 0)
		e.dropRuntime(th.ID)
		e.midTurnDropped.Store(th.ID, "boot")
		if err := e.UserStop(th.ID, false); err != nil {
			t.Fatal(err)
		}
		busy := []string{}
		if turnOn {
			busy = append(busy, th.ID)
		}
		e.reconcileMachine(m, []string{th.ID}, &busy, "boot")
		rt := e.liveRuntime(th.ID)
		if rt == nil {
			t.Fatal("not taken back: nothing would stop its container")
		}
		if s, n := chatStatus(t, e, th.ID), capacityUsed(e, m.ID); s != "stopped" || n != 0 {
			t.Errorf("turn on %v: %s, load %d", turnOn, s, n)
		}
		rt.mu.Lock()
		cancelled := slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == "cancel" })
		rt.mu.Unlock()
		if cancelled != turnOn {
			t.Errorf("turn on %v: cancelled %v", turnOn, cancelled)
		}
		rt.setLastWork(time.Now().Add(-3 * time.Minute))
		e.reconcileOne(context.Background(), th.ID, rt, true, 30*time.Minute)
		if up := e.liveRuntime(th.ID) != nil; up != turnOn {
			t.Errorf("turn on %v: container up %v after 3 idle minutes", turnOn, up)
		}
	}
}

func TestMachineCountsAStoppedChatWithAConsultAtWork(t *testing.T) {
	e, p, m := loadPool(t)
	e.consultSeams = &consultSeams{config: (&configLog{}).add} // (no machine answers here: a minute's wait)
	host, _ := loadChat(t, e, p.ID, m.ID, "sub", "stopped", 0)
	e.markUserStopped(host.ID, false) // (else the consult's end wakes it)
	c := &store.Thread{ProjectID: p.ID, ParentID: host.ID, Kind: "sub", Consult: consultHandover}
	if err := e.st.CreateThread(c); err != nil {
		t.Fatal(err)
	}
	if n := capacityUsed(e, m.ID); n != 1 {
		t.Errorf("load %d, want 1", n)
	}
	told := func(when string, do func()) {
		t.Helper()
		e.bgWG.Wait()
		sub := e.hub.Subscribe("")
		do()
		for {
			select {
			case ev := <-sub.C:
				if ev.Type == "machines" {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("no machines event when the consult %s", when)
			}
		}
	}
	told("started", func() { e.guestRuntime(c.ID, host.ID, m.ID) })
	told("ended", func() { e.endConsult(c.ID, outcomeCancelled, "test") })
	if n := capacityUsed(e, m.ID); n != 0 {
		t.Errorf("load %d after it ended, want 0", n)
	}
}

func TestStopGivesAnIdleChatsContainerTwoMinutes(t *testing.T) {
	e, p, m := loadPool(t)
	th, rt := loadChat(t, e, p.ID, m.ID, "sub", "idle", 20*time.Minute)
	if err := e.UserStop(th.ID, false); err != nil {
		t.Fatal(err)
	}
	e.reconcileOne(context.Background(), th.ID, rt, true, 30*time.Minute)
	if e.liveRuntime(th.ID) == nil {
		t.Error("its container went at once")
	}
	lead, rt := loadChat(t, e, p.ID, m.ID, "orchestrator", "idle", 20*time.Minute)
	if err := e.UserStop(lead.ID, false); err != nil {
		t.Fatal(err)
	}
	if time.Since(rt.lastWork) < 20*time.Minute {
		t.Error("a Stop counts as a coordinator's use (warmChats)")
	}
}
