package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// An agent that says it's stopping (POST /machine/v1/bye) takes its machine offline at once:
// the apps show it, and placement skips it (a new chat goes elsewhere, or waits when nothing
// else fits). Its chats still count as running (a restart's new process reports them), only
// the process that said hello last can say it, and the next hello brings the machine back.
func TestMachineByeTakesItOfflineAtOnce(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"busy": hostUsage(0.95, 8, 2, 300)}, nil)
	e := f.e
	m, tok, err := e.st.CreateMachine("calm", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	f.usage[m.ID] = hostUsage(0.05, 8, 28, 400)
	call := func(path string, body any) int {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", path, strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(w, req)
		return w.Code
	}
	hello := func(boot string) {
		t.Helper()
		if c := call("/machine/v1/hello", map[string]any{"info": map[string]any{"version": Version, "build": Build, "arch": runtime.GOARCH}, "boot": boot}); c != 200 {
			t.Fatalf("hello: %d", c)
		}
		e.machinePolled(m.ID, []string{"t_running"})
	}
	shown := func() bool {
		t.Helper()
		ms, err := e.Machines()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range ms {
			if v.ID == m.ID {
				return v.Online
			}
		}
		t.Fatal("not in the pool")
		return false
	}
	hello("b1")
	e.sampleMachines(context.Background())
	p := f.project(t)
	if got := f.place(t, f.chat(t, p), p); got != m.ID || !shown() {
		t.Fatalf("before: placed on %s (calm %s), shown online %v", got, m.ID, shown())
	}

	if c := call("/machine/v1/bye", map[string]string{"boot": "an-older-process"}); c != 204 || !shown() {
		t.Fatalf("another process's goodbye: %d, online %v", c, shown())
	}
	if c := call("/machine/v1/bye", map[string]string{"boot": "b1"}); c != 204 {
		t.Fatalf("bye: %d", c)
	}
	if shown() || e.machineOnline(m.ID) {
		t.Fatal("still online after its goodbye")
	}
	if got := f.place(t, f.chat(t, p), p); got != ids["busy"] {
		t.Fatalf("placed on %s, not the other machine", got)
	}
	if c := e.conn(m.ID); !c.online() || !c.isRunning("t_running") {
		t.Fatal("its chats read stopped: a restart's chats would be taken for dead")
	}

	// the other machine drained: a new chat waits for this one, as for any offline machine
	b, _ := e.st.Machine(ids["busy"])
	b.State = "draining"
	if err := e.st.UpdateMachine(b); err != nil {
		t.Fatal(err)
	}
	if _, waiting, err := e.pickMachine(context.Background(), f.chat(t, p), p); err == nil || !waiting {
		t.Fatalf("with only the stopping machine: waiting %v, %v", waiting, err)
	}

	hello("b2") // (back: a restart's new process)
	if !shown() || f.place(t, f.chat(t, p), p) != m.ID {
		t.Fatal("not back after its hello")
	}
	if c := call("/machine/v1/bye", map[string]string{"boot": "b1"}); c != 204 || !shown() {
		t.Fatalf("the old process's late goodbye took the new one offline: %d", c)
	}
	if c := call("/machine/v1/bye", map[string]string{}); c != 204 || !shown() {
		t.Fatalf("a goodbye without its process: %d", c)
	}
	if c := call("/machine/v1/bye", "not an object"); c != 400 {
		t.Fatalf("bad body: %d", c)
	}
}

// byeMachine is a machine in the pool that says hello, polls and says goodbye over the machine
// API (fakeMachine answers its commands).
type byeMachine struct {
	t   *testing.T
	e   *Engine
	m   *store.Machine
	tok string
}

func (b byeMachine) call(path string, body any) int {
	b.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+b.tok)
	w := httptest.NewRecorder()
	b.e.MachineAPI().ServeHTTP(w, req)
	return w.Code
}

func (b byeMachine) hello(boot string) {
	b.t.Helper()
	if c := b.call("/machine/v1/hello", map[string]any{"info": map[string]any{"version": Version, "build": Build, "arch": runtime.GOARCH}, "boot": boot}); c != 200 {
		b.t.Fatalf("hello: %d", c)
	}
}

func (b byeMachine) bye(boot string) {
	b.t.Helper()
	if c := b.call("/machine/v1/bye", map[string]string{"boot": boot}); c != 204 {
		b.t.Fatalf("bye: %d", c)
	}
}

// poll is one poll of the agent process boot, given up at once (its commands go to fakeMachine).
func (b byeMachine) poll(boot string) {
	b.t.Helper()
	raw, _ := json.Marshal(map[string]any{"running": []string{}, "boot": boot})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("POST", "/machine/v1/poll", strings.NewReader(string(raw))).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+b.tok)
	b.e.MachineAPI().ServeHTTP(httptest.NewRecorder(), req)
}

func machinesEvents(sub *Sub) int {
	n := 0
	for {
		select {
		case ev := <-sub.C:
			if ev.Type == "machines" {
				n++
			}
		case <-time.After(50 * time.Millisecond):
			return n
		}
	}
}

// The apps hear a goodbye at once (a `machines` event), not at the next sweep; one that changes
// nothing (another process's, a second one) says nothing. A machine already gone quiet that the
// apps still show online is said too.
func TestMachineByeTellsTheApps(t *testing.T) {
	e := newTestEngine(t)
	m, tok := fakeMachine(t, e, "box", nil)
	b := byeMachine{t, e, m, tok}
	b.hello("b1")
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	machinesEvents(sub)
	b.bye("someone-else")
	if n := machinesEvents(sub); n != 0 {
		t.Fatalf("another process's goodbye told the apps (%d)", n)
	}
	b.bye("b1")
	if n := machinesEvents(sub); n != 1 {
		t.Fatalf("the goodbye: %d machines events, want 1", n)
	}
	b.bye("b1")
	if n := machinesEvents(sub); n != 0 {
		t.Fatalf("a second goodbye told the apps again (%d)", n)
	}

	c := e.conn(m.ID)
	b.hello("b2")
	c.mu.Lock()
	c.lastPoll, c.shown = time.Now().Add(-time.Hour), true // (quiet, and the sweep hasn't said so yet)
	c.mu.Unlock()
	machinesEvents(sub)
	b.bye("b2")
	if n := machinesEvents(sub); n != 1 {
		t.Fatalf("a quiet machine the apps showed online: %d machines events, want 1", n)
	}
}

// A project whose image no machine was online to build (its only machine had said goodbye) is
// built when that machine says hello again, also when the restart was quicker than the 45 s
// after which it would have read as gone quiet (the poll alone starts nothing then).
func TestHelloAfterByeBuildsWhatWaited(t *testing.T) {
	e := newTestEngine(t)
	fakeBase(e)
	drainLocal(t, e)
	p := &store.Project{Name: "p", Bootstrap: "true\n"}
	_ = e.st.CreateProject(p)
	m, tok := fakeMachine(t, e, "box", func(cmd MachineCommand) (any, error) {
		if cmd.Type != "build" {
			return nil, nil
		}
		return BuildResult{Tag: "switchboard/p-" + p.ID + ":x", Built: true}, nil
	})
	b := byeMachine{t, e, m, tok}
	b.hello("b1")
	b.bye("b1")
	if st := e.BuildProjectImage(p.ID, ""); st != "none" {
		t.Fatalf("its only machine is stopping: %q", st)
	}
	if q, _ := e.st.Project(p.ID); q.BuildStatus != "none" || q.BuildReason != "no_machine" {
		t.Fatalf("no machine: %+v", q)
	}
	b.hello("b2")
	b.poll("b2")
	waitUntil(t, "built once the machine said hello again", func() bool { q, _ := e.st.Project(p.ID); return q.BuildStatus == "ready" })
}

// Two agent processes with one machine's token (a hand-started one beside the service): the one
// that said hello last stops and says goodbye, the other still polls. The machine is online
// again with that poll, not offline for as long as the other runs. A late poll of the process
// that left, or one that doesn't say who it is, changes nothing.
func TestPollOfAnotherProcessEndsAGoodbye(t *testing.T) {
	e := newTestEngine(t)
	m, tok := fakeMachine(t, e, "box", nil)
	b := byeMachine{t, e, m, tok}
	b.hello("service")
	b.hello("by-hand")
	b.bye("by-hand")
	if e.machineOnline(m.ID) {
		t.Fatal("online after its goodbye")
	}
	b.poll("by-hand")
	b.poll("")
	if e.machineOnline(m.ID) {
		t.Fatal("a late poll of the process that left brought it back")
	}
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	b.poll("service")
	if !e.machineOnline(m.ID) {
		t.Fatal("offline while another agent process polls")
	}
	if n := machinesEvents(sub); n != 1 {
		t.Fatalf("back: %d machines events, want 1", n)
	}
}

// Work on what is already on a machine (a chat's start there, its workspace's check, a consult
// in its container) waits for a machine that said goodbye and polled lately: a restart. It
// doesn't wait for one that is just offline, and gives up on one that doesn't come back.
func TestMachineReadyWaitsForARestart(t *testing.T) {
	e := newTestEngine(t)
	m, tok := fakeMachine(t, e, "box", nil)
	b := byeMachine{t, e, m, tok}
	old := restartWait
	t.Cleanup(func() { restartWait = old })

	b.hello("b1")
	if !e.machineReady(context.Background(), m.ID) {
		t.Fatal("an online machine isn't ready")
	}
	b.bye("b1")
	restartWait = 30 * time.Second
	go func() {
		time.Sleep(100 * time.Millisecond)
		b.hello("b2")
	}()
	if at := time.Now(); !e.machineReady(context.Background(), m.ID) || time.Since(at) > 20*time.Second {
		t.Fatalf("a restarting machine wasn't waited for (%s)", time.Since(at))
	}
	// its workspace's check goes through (the command is taken by the new process)
	th := &store.Thread{ProjectID: "p", Kind: "chat", Status: "idle", MachineID: m.ID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	b.bye("b2")
	go func() {
		time.Sleep(100 * time.Millisecond)
		b.hello("b3")
	}()
	if _, err := e.workspaceStatus(context.Background(), th, nil); err == nil || strings.Contains(err.Error(), "offline") {
		t.Fatalf("a restart failed the workspace's check as offline: %v", err) // (fakeMachine answers nothing: unexpected, not offline)
	}
	b.bye("b3") // and a consult in its container is asked
	go func() {
		time.Sleep(100 * time.Millisecond)
		b.hello("b4")
	}()
	if err := e.consultsSupported(th); err != nil {
		t.Fatalf("a restart refused a consult: %v", err)
	}

	b.bye("b4") // a stop: it doesn't come back
	restartWait = 1200 * time.Millisecond
	if at := time.Now(); e.machineReady(context.Background(), m.ID) || time.Since(at) < time.Second {
		t.Fatalf("a stopped machine: ready, or not waited for (%s)", time.Since(at))
	}
	if err := e.consultsSupported(th); err == nil {
		t.Fatal("a consult on a stopped machine")
	}
	if _, err := e.readStorage(m.ID); err == nil || !strings.Contains(err.Error(), "stopping or restarting") {
		t.Fatalf("its storage: %v", err)
	}
	c := e.conn(m.ID)
	c.mu.Lock()
	c.lastPoll = time.Now().Add(-time.Hour) // (gone quiet: offline like any other)
	c.mu.Unlock()
	restartWait = 30 * time.Second
	if at := time.Now(); e.machineReady(context.Background(), m.ID) || time.Since(at) > 5*time.Second {
		t.Fatalf("an offline machine: ready, or waited for (%s)", time.Since(at))
	}
}

// An agent's device tool and a viewer's Watch on a remote machine are work on what is already
// there: a restart is waited for; a machine that stopped is said at once, its command never
// queued.
func TestDeviceOnARestartingMachine(t *testing.T) {
	e := newTestEngine(t)
	var mu sync.Mutex
	var asked []string
	m, tok := fakeMachine(t, e, "box", func(cmd MachineCommand) (any, error) {
		mu.Lock()
		asked = append(asked, cmd.Type)
		mu.Unlock()
		if cmd.Type == "device" {
			return DeviceAnswer{State: "running"}, nil
		}
		return nil, nil
	})
	b := byeMachine{t, e, m, tok}
	old := restartWait
	t.Cleanup(func() { restartWait = old })
	p := &store.Project{Name: "dev", Android: "on"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Status: "idle", MachineID: m.ID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.rts[th.ID] = &threadRT{id: th.ID, ch: make(chan struct{}), machine: m.ID}
	e.mu.Unlock()
	t.Cleanup(func() { e.mu.Lock(); delete(e.rts, th.ID); e.mu.Unlock() })
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: []Resource{{ID: ResourceID(th.ID, KindAndroid), Kind: KindAndroid,
		ThreadID: th.ID, State: ResRunning, Device: &DeviceDetail{API: 35}}}})
	status := func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return e.deviceTool(ctx, e.liveRuntime(th.ID), th, "device_status", json.RawMessage(`{}`))
	}

	b.hello("b1")
	b.bye("b1")
	restartWait = 30 * time.Second
	go func() {
		time.Sleep(200 * time.Millisecond)
		b.hello("b2")
	}()
	if out, err := status(); err != nil || !strings.Contains(out, "running") {
		t.Fatalf("a restart: %q, %v", out, err)
	}
	b.bye("b2") // Watch waits for it too: its stream is asked for once it's back
	go func() {
		time.Sleep(200 * time.Millisecond)
		b.hello("b3")
	}()
	wctx, wcancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.WatchScreen(wctx, th.ID, &flushBuf{}, func() {}) }()
	waiting := false
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && !waiting; time.Sleep(10 * time.Millisecond) {
		e.screens.mu.Lock()
		waiting = len(e.screens.m) > 0
		e.screens.mu.Unlock()
	}
	wcancel()
	if err := <-done; !waiting || err != nil {
		t.Fatalf("Watch on a restarting machine: waiting %v, %v", waiting, err)
	}

	b.bye("b3") // a stop: it doesn't come back
	restartWait = 300 * time.Millisecond
	mu.Lock()
	n := len(asked)
	mu.Unlock()
	if _, err := status(); err == nil || !strings.Contains(err.Error(), "box is offline: its service is stopping or restarting") {
		t.Fatalf("a stopped machine's device: %v", err)
	}
	if err := e.WatchScreen(context.Background(), th.ID, &flushBuf{}, func() {}); !errors.Is(err, ErrScreenUnavailable) {
		t.Fatalf("Watch on a stopped machine: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != n {
		t.Fatalf("commands queued for a stopped machine: %v", asked[n:])
	}
}
