package chatdev

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The lifecycle and cleanup matrix (design §3.8), against fake units: after each path, the
// same checks: which units run, the device's state and who stopped it, and which folders
// are there.

type rig struct {
	t     *testing.T
	m     *Manager
	f     *FakeUnits
	dir   string
	mu    sync.Mutex
	notes []string
	gone  []string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	t.Cleanup(SetProbeForTests(Capability{Tier: TierDevice}))
	// (a deep data folder: every socket's path is past sun_path's 107 bytes, as in a home with a
	// long path)
	r := &rig{t: t, f: NewFakeUnits(), dir: filepath.Join(t.TempDir(), strings.Repeat("a-long-home/", 6), "android")}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SeedForTests(r.dir); err != nil {
		t.Fatal(err)
	}
	r.m = r.manager()
	r.m.stopPoll = 5 * time.Millisecond
	return r
}

func (r *rig) manager() *Manager {
	m, err := New(Config{Dir: r.dir, Program: "/bin/true", Units: r.f, Machine: "test machine",
		Egress: func(string) http.Handler { return http.NotFoundHandler() },
		Note:   func(t, s string) { r.mu.Lock(); r.notes = append(r.notes, t+": "+s); r.mu.Unlock() },
		Gone:   func(t string) { r.mu.Lock(); r.gone = append(r.gone, t); r.mu.Unlock() }})
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}

// chat attaches a chat's socket folder and starts its device.
func (r *rig) chat(thread string) string {
	r.t.Helper()
	sock := filepath.Join(r.t.TempDir(), "sock")
	if err := os.MkdirAll(sock, 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := r.m.Attach(thread, "pj1", sock, Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		r.t.Fatal(err)
	}
	s, err := r.m.Start(context.Background(), thread, "pj1", StartOpts{})
	if err != nil {
		r.t.Fatal(err)
	}
	if s.State != Running || s.API != pins.DefaultAPI || s.Profile != DefaultProfile || s.Width != 720 {
		r.t.Fatalf("started: %+v", s)
	}
	return sock
}

func (r *rig) check(thread string, running bool, state, by string, disk bool) {
	r.t.Helper()
	unit := r.m.UnitName(thread)
	on, _ := r.f.Active(context.Background(), unit)
	if on != running {
		r.t.Errorf("%s: unit running %v, want %v", thread, on, running)
	}
	s, ok := r.m.Get(thread)
	if state == "" && ok {
		r.t.Errorf("%s: still listed: %+v", thread, s)
	} else if state != "" && (!ok || s.State != state || by != "" && s.By != by) {
		r.t.Errorf("%s: %+v, want %s by %s", thread, s, state, by)
	}
	_, err := os.Stat(r.m.devDir(thread))
	if (err == nil) != disk {
		r.t.Errorf("%s: disk there %v, want %v", thread, err == nil, disk)
	}
}

func TestDeviceAgentStopAndWipe(t *testing.T) {
	r := newRig(t)
	sock := r.chat("tchat000001")
	if got, err := ADB(sock, "CNXN"); err != nil || got != "adbd:CNXN" {
		t.Fatalf("adb through the chat's socket: %q %v", got, err)
	}
	if err := r.m.Stop(context.Background(), "tchat000001", ByAgent); err != nil {
		t.Fatal(err)
	}
	r.check("tchat000001", false, Stopped, ByAgent, true)
	if _, err := ADB(sock, "CNXN"); err == nil {
		t.Fatal("adb answered with the device stopped")
	}
	if err := r.m.Free("tchat000001"); err != nil {
		t.Fatal(err)
	}
	r.check("tchat000001", false, "", "", false) // (no longer listed: nothing of it is left)
	// a start again is a fresh device from the base
	if _, err := r.m.Start(context.Background(), "tchat000001", "pj1", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	r.check("tchat000001", true, Running, "", true)
	if got, _ := ADB(sock, "x"); got != "adbd:x" {
		t.Fatalf("adb after a new start: %q", got)
	}
}

func TestDeviceUserStopFreeRefusedWhileRunning(t *testing.T) {
	r := newRig(t)
	r.chat("tchat000002")
	if err := r.m.Free("tchat000002"); !errors.Is(err, ErrRunning) {
		t.Fatalf("free while running: %v", err)
	}
	if err := r.m.Stop(context.Background(), "tchat000002", ByUser); err != nil {
		t.Fatal(err)
	}
	r.check("tchat000002", false, Stopped, ByUser, true)
	if len(r.notes) == 0 || !strings.Contains(r.notes[len(r.notes)-1], "you stopped it") {
		t.Fatalf("no note for the user's stop: %v", r.notes)
	}
}

// The launcher's own rules (idle, the agent gone) and a crash: the next tick sees them; a
// crashed device is not started again.
func TestDeviceSelfStopAndCrash(t *testing.T) {
	r := newRig(t)
	r.chat("tchat000003")
	r.chat("tchat000004")
	r.f.SelfStop(r.m.UnitName("tchat000003"), ByIdle)
	r.f.Crash(r.m.UnitName("tchat000004"), "the emulator ran out of the device's 8 GB of memory")
	started := len(r.f.Started)
	r.m.tick(context.Background())
	r.check("tchat000003", false, Stopped, ByIdle, true)
	r.check("tchat000004", false, Failed, ByError, true)
	if s, _ := r.m.Get("tchat000004"); !strings.Contains(s.Reason, "ran out of") {
		t.Fatalf("crash reason: %+v", s)
	}
	if s, _ := r.m.Get("tchat000003"); !strings.Contains(s.Reason, "no adb use for 20 min") {
		t.Fatalf("idle reason: %+v", s)
	}
	if len(r.f.Started) != started {
		t.Fatal("a crashed device was started again")
	}
	joined := strings.Join(r.notes, "\n")
	if !strings.Contains(joined, "tchat000004: The Android device failed: the emulator ran out") || !strings.Contains(joined, "tchat000003: The Android device was stopped: no adb use") {
		t.Fatalf("notes: %s", joined)
	}
}

// The chat's container stops: the device stops with it (disk kept). A restart on a new
// image keeps it running, and the new container's socket reaches it.
func TestDeviceChatStopAndRestart(t *testing.T) {
	r := newRig(t)
	sock := r.chat("tchat000005")
	r.m.Release("tchat000005") // (the container is made again)
	r.check("tchat000005", true, Running, "", true)
	sock2 := filepath.Join(t.TempDir(), "sock")
	_ = os.MkdirAll(sock2, 0o700)
	if err := r.m.Attach("tchat000005", "pj1", sock2, Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	if got, _ := ADB(sock2, "again"); got != "adbd:again" {
		t.Fatalf("after a restart: %q", got)
	}
	_ = sock
	r.m.Detach(context.Background(), "tchat000005", ByChat)
	r.check("tchat000005", false, Stopped, ByChat, true)
	if _, err := os.Stat(filepath.Join(sock2, adbSock)); err == nil {
		if _, err := ADB(sock2, "x"); err == nil {
			t.Fatal("the socket still answers")
		}
	}
}

// Done, delete, a project's chats gone, a machine leaving: Forget and Sweep stop the unit
// and remove the chat's folders.
func TestDeviceForgetSweepRemoveAll(t *testing.T) {
	r := newRig(t)
	r.chat("tchat000006")
	r.chat("tchat000007")
	r.chat("tchat000008")
	if err := r.m.Forget(context.Background(), "tchat000006"); err != nil {
		t.Fatal(err)
	}
	r.check("tchat000006", false, "", "", false)
	if _, err := os.Stat(r.m.chatDir("tchat000006")); err == nil {
		t.Fatal("the chat's folder stayed")
	}
	freed := r.m.Sweep(context.Background(), func(t string) bool { return t == "tchat000008" })
	if len(freed) != 1 || freed[0] != "tchat000007" {
		t.Fatalf("swept %v", freed)
	}
	r.check("tchat000007", false, "", "", false)
	r.check("tchat000008", true, Running, "", true)
	if !strings.Contains(strings.Join(r.gone, ","), "tchat000006") || !strings.Contains(strings.Join(r.gone, ","), "tchat000007") {
		t.Fatalf("gone: %v", r.gone)
	}
	r.m.RemoveAll(context.Background())
	if n := r.f.Running(); len(n) != 0 {
		t.Fatalf("units left: %v", n)
	}
	if _, err := os.Stat(r.dir); !os.IsNotExist(err) {
		t.Fatalf("the folder stayed: %v", err)
	}
}

// A machine agent restart: the new manager adopts the devices that run (still stoppable),
// remembers stopped ones, and stops units it has no chat for.
func TestDeviceAdopt(t *testing.T) {
	r := newRig(t)
	r.chat("tchat000009")
	r.chat("tchat000010")
	if err := r.m.Stop(context.Background(), "tchat000010", ByAgent); err != nil {
		t.Fatal(err)
	}
	// a unit of this manager whose chat it has no state for
	stray := r.m.UnitName("tchat000011")
	us, err := r.m.unitFor(&LaunchSpec{Mode: "device"}, stray, filepath.Join(t.TempDir(), "dev"), "", pins.Images[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := r.f.Start(context.Background(), stray, us); err != nil {
		t.Fatal(err)
	}
	m2 := r.manager()
	m2.adopt(context.Background())
	r.m = m2
	r.check("tchat000009", true, Running, "", true)
	if _, err := os.Stat(filepath.Join(m2.netDir("tchat000009"), egressSock)); err != nil {
		t.Fatalf("an adopted device has no network: %v", err)
	}
	r.check("tchat000010", false, Stopped, "", true)
	if on, _ := r.f.Active(context.Background(), stray); on {
		t.Fatal("the stray unit runs")
	}
	if err := m2.Stop(context.Background(), "tchat000009", ByUser); err != nil {
		t.Fatal(err)
	}
	r.check("tchat000009", false, Stopped, ByUser, true)
}

func TestDeviceLimitAndOther(t *testing.T) {
	r := newRig(t)
	r.chat("tchat000012")
	r.chat("tchat000013")
	_, err := r.m.Start(context.Background(), "tchat000014", "pj1", StartOpts{Limit: 2, Holder: func(t string) string { return "chat " + t }})
	var lim ErrLimit
	if !errors.As(err, &lim) || !strings.Contains(err.Error(), "chat tchat000012, chat tchat000013") {
		t.Fatalf("limit: %v", err)
	}
	if _, ok := r.m.Get("tchat000014"); ok {
		if s, _ := r.m.Get("tchat000014"); s.State != Stopped && s.State != "" {
			t.Fatalf("a refused start left %+v", s)
		}
	}
	// the chat's own device again: no limit counts it
	if _, err := r.m.Start(context.Background(), "tchat000012", "pj1", StartOpts{Limit: 2}); err != nil {
		t.Fatal(err)
	}
	// another version while it runs
	other := pins.Images[0].API
	if other == pins.DefaultAPI && len(pins.Images) > 1 {
		other = pins.Images[1].API
	}
	if other != pins.DefaultAPI {
		if _, err := r.m.Start(context.Background(), "tchat000012", "pj1", StartOpts{API: other}); !errors.Is(err, ErrOther) {
			t.Fatalf("another version: %v", err)
		}
	}
	if _, err := r.m.Start(context.Background(), "tchat000012", "pj1", StartOpts{API: 21}); err == nil {
		t.Fatal("an API level not offered started")
	}
}

func TestDeviceFailedBootLeavesNoUnit(t *testing.T) {
	r := newRig(t)
	r.f.FailBoot = true
	sock := filepath.Join(t.TempDir(), "sock")
	_ = os.MkdirAll(sock, 0o700)
	_ = r.m.Attach("tchat000015", "pj1", sock, Owner{UID: os.Getuid(), GID: os.Getgid()})
	_, err := r.m.Start(context.Background(), "tchat000015", "pj1", StartOpts{})
	if err == nil || !strings.Contains(err.Error(), "exited at once") {
		t.Fatalf("a failed boot: %v", err)
	}
	r.check("tchat000015", false, Failed, ByError, true)
	if len(r.f.Running()) != 0 {
		t.Fatal("a unit runs")
	}
}

func TestDeviceRemoveVersion(t *testing.T) {
	r := newRig(t)
	r.chat("tchat000016")
	if err := r.m.RemoveVersion(context.Background(), pins.DefaultAPI); !errors.Is(err, ErrRunning) {
		t.Fatalf("removed while a device runs: %v", err)
	}
	_ = r.m.Stop(context.Background(), "tchat000016", ByAgent)
	if err := r.m.RemoveVersion(context.Background(), pins.DefaultAPI); err != nil {
		t.Fatal(err)
	}
	im, _ := pins.Image(pins.DefaultAPI)
	if r.m.Ready(pins.DefaultAPI, DefaultProfile) || r.m.imageReady(im) {
		t.Fatal("the version is still there")
	}
	r.check("tchat000016", false, "", "", false) // (its disk built on it: freed)
}

// The screen: frames flow from the launcher while a viewer reads, and stop when it goes.
func TestDeviceScreen(t *testing.T) {
	r := newRig(t)
	r.chat("tchat000017")
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- r.m.Screen(ctx, "tchat000017", pw, func() {}); pw.Close() }()
	typ, _, err := ReadRecord(pr)
	if err != nil || typ != 'M' {
		t.Fatalf("first record %c %v", typ, err)
	}
	for range 3 {
		if typ, _, err := ReadRecord(pr); err != nil || typ != 'F' {
			t.Fatalf("frame %c %v", typ, err)
		}
	}
	cancel()
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	<-done
	time.Sleep(200 * time.Millisecond)
	r.f.mu.Lock()
	n := r.f.Captures
	r.f.mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if r.f.Captures != n {
		t.Fatal("frames still made after the viewer went")
	}
	if err := r.m.Screen(context.Background(), "tchat000099", io.Discard, func() {}); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("a chat without a device: %v", err)
	}
}

// A leak hunt: many start/stop/free cycles across 4 chats leave the units, the open files
// and the folders as they were.
func TestDeviceCyclesLeaveNothing(t *testing.T) {
	r := newRig(t)
	fds := func() int { e, _ := os.ReadDir("/proc/self/fd"); return len(e) }
	threads := []string{"tcycle00001", "tcycle00002", "tcycle00003", "tcycle00004"}
	socks := map[string]string{}
	for _, th := range threads {
		socks[th] = r.chat(th)
		_ = r.m.Stop(context.Background(), th, ByAgent)
	}
	time.Sleep(100 * time.Millisecond)
	before := fds()
	for i := range 25 {
		for _, th := range threads {
			if _, err := r.m.Start(context.Background(), th, "pj1", StartOpts{Fresh: i%5 == 0}); err != nil {
				t.Fatal(err)
			}
			if got, _ := ADB(socks[th], "p"); got != "adbd:p" {
				t.Fatalf("cycle %d %s: %q", i, th, got)
			}
		}
		for _, th := range threads {
			if err := r.m.Stop(context.Background(), th, ByAgent); err != nil {
				t.Fatal(err)
			}
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := r.f.Running(); len(n) != 0 {
		t.Fatalf("units left: %v", n)
	}
	if after := fds(); after > before+2 {
		t.Fatalf("open files: %d before, %d after", before, after)
	}
	for _, th := range threads {
		if err := r.m.Forget(context.Background(), th); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(filepath.Join(r.dir, "chats"))
	st, _ := os.ReadDir(filepath.Join(r.dir, "state"))
	if len(ents) != 0 || len(st) != 0 {
		t.Fatalf("left: %v %v", ents, st)
	}
}

func (r *rig) attach(thread string) {
	r.t.Helper()
	sock := filepath.Join(r.t.TempDir(), "sock")
	_ = os.MkdirAll(sock, 0o700)
	if err := r.m.Attach(thread, "pj1", sock, Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) waitState(thread, state string) {
	r.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if s, ok := r.m.Get(thread); ok && s.State == state {
			return
		}
	}
	s, _ := r.m.Get(thread)
	r.t.Fatalf("%s: %+v, want %s", thread, s, state)
}

// A caller that stops waiting (the agent's tool after a few minutes) leaves the start going:
// the device is starting, not failed, and the next call waits for it.
func TestDeviceStartOutlivesCaller(t *testing.T) {
	r := newRig(t)
	r.f.Hold = make(chan struct{})
	r.attach("tslow000001")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := r.m.Start(ctx, "tslow000001", "pj1", StartOpts{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a caller's deadline: %v", err)
	}
	r.waitState("tslow000001", Starting)
	close(r.f.Hold)
	s, err := r.m.Start(context.Background(), "tslow000001", "pj1", StartOpts{})
	if err != nil || s.State != Running {
		t.Fatalf("the next call: %+v %v", s, err)
	}
}

// A stop, the chat's end or the device forgotten while it starts cancel the start: it ends
// stopped (by them), no unit runs, and it doesn't boot later.
func TestDeviceStopDuringStart(t *testing.T) {
	for _, how := range []string{"stop", "detach", "forget"} {
		t.Run(how, func(t *testing.T) {
			r := newRig(t)
			r.f.Hold = make(chan struct{})
			r.attach("tslow000002")
			errc := make(chan error, 1)
			go func() { _, err := r.m.Start(context.Background(), "tslow000002", "pj1", StartOpts{}); errc <- err }()
			r.waitState("tslow000002", Starting)
			switch how {
			case "stop":
				if err := r.m.Stop(context.Background(), "tslow000002", ByUser); err != nil {
					t.Fatal(err)
				}
				r.check("tslow000002", false, Stopped, ByUser, true)
			case "detach":
				r.m.Detach(context.Background(), "tslow000002", ByChat)
				r.check("tslow000002", false, Stopped, ByChat, true)
			case "forget":
				if err := r.m.Forget(context.Background(), "tslow000002"); err != nil {
					t.Fatal(err)
				}
				r.check("tslow000002", false, "", "", false)
			}
			if err := <-errc; err == nil {
				t.Fatal("the cancelled start said it started")
			}
			close(r.f.Hold)
			time.Sleep(300 * time.Millisecond)
			if n := r.f.Running(); len(n) != 0 {
				t.Fatalf("units run: %v", n)
			}
		})
	}
}

// The sweep stops a unit of this manager with nothing of it left here.
func TestDeviceSweepStrayUnit(t *testing.T) {
	r := newRig(t)
	stray := r.m.UnitName("tstray00001")
	us, err := r.m.unitFor(&LaunchSpec{Mode: "device"}, stray, filepath.Join(t.TempDir(), "dev"), "", pins.Images[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := r.f.Start(context.Background(), stray, us); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(r.m.shared("specs", stray+".json"))
	r.m.Sweep(context.Background(), func(string) bool { return false })
	if on, _ := r.f.Active(context.Background(), stray); on {
		t.Fatal("the stray unit runs")
	}
}

// A stop with its own reason (the project's switch turned off) keeps it also when it cancels
// a start: the device reads stopped for that reason, not for the one `by` gives.
func TestDeviceStopWhyDuringStart(t *testing.T) {
	r := newRig(t)
	r.f.Hold = make(chan struct{})
	r.attach("tslow000003")
	errc := make(chan error, 1)
	go func() { _, err := r.m.Start(context.Background(), "tslow000003", "pj1", StartOpts{}); errc <- err }()
	r.waitState("tslow000003", Starting)
	r.m.DetachWhy(context.Background(), "tslow000003", ByUser, SwitchedOffReason)
	if s, _ := r.m.Get("tslow000003"); s.State != Stopped || s.By != ByUser || s.Reason != SwitchedOffReason {
		t.Fatalf("stopped while starting: %+v", s)
	}
	if err := <-errc; err == nil {
		t.Fatal("the cancelled start said it started")
	}
	// (and a running one: the reason, and the transcript's line with it)
	r.attach("tslow000003")
	close(r.f.Hold) // (the next one boots)
	if _, err := r.m.Start(context.Background(), "tslow000003", "pj1", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	r.m.DetachWhy(context.Background(), "tslow000003", ByUser, SwitchedOffReason)
	if s, _ := r.m.Get("tslow000003"); s.State != Stopped || s.By != ByUser || s.Reason != SwitchedOffReason {
		t.Fatalf("stopped while running: %+v", s)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.notes) == 0 || !strings.Contains(r.notes[len(r.notes)-1], SwitchedOffReason) || strings.Contains(strings.Join(r.notes, "\n"), "you stopped it") {
		t.Fatalf("notes: %v", r.notes)
	}
}

// slowStartUnits makes each unit, then answers only once the start is cancelled (as
// systemd-run killed after it had made the unit): the unit is there, the start failed.
type slowStartUnits struct {
	*FakeUnits
	made chan struct{}
}

func (u slowStartUnits) Start(ctx context.Context, name string, s UnitSpec) error {
	if err := u.FakeUnits.Start(ctx, name, s); err != nil {
		return err
	}
	if strings.Contains(name, "-base-") {
		return nil
	}
	select {
	case u.made <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

// A stop, or the chat's end, that cuts a start short while its unit is being made leaves no
// unit behind: the cancelled start stops what it made, and a forgotten chat's unit is
// stopped whatever its device's state says (its folder goes).
func TestDeviceStopWhileUnitIsMade(t *testing.T) {
	for _, how := range []string{"stop", "forget"} {
		t.Run(how, func(t *testing.T) {
			r := newRig(t)
			u := slowStartUnits{FakeUnits: r.f, made: make(chan struct{}, 1)}
			m, err := New(Config{Dir: r.dir, Program: "/bin/true", Units: u, Machine: "test machine"})
			if err != nil {
				t.Fatal(err)
			}
			r.m = m
			const th = "tmade000001"
			r.attach(th)
			errc := make(chan error, 1)
			go func() { _, err := m.Start(context.Background(), th, "pj1", StartOpts{}); errc <- err }()
			select {
			case <-u.made:
			case <-time.After(5 * time.Second):
				t.Fatal("the unit wasn't made")
			}
			if on, _ := r.f.Active(context.Background(), m.UnitName(th)); !on {
				t.Fatal("the unit doesn't run yet")
			}
			if how == "stop" {
				if err := m.Stop(context.Background(), th, ByUser); err != nil {
					t.Fatal(err)
				}
				r.check(th, false, Stopped, ByUser, true)
			} else {
				if err := m.Forget(context.Background(), th); err != nil {
					t.Fatal(err)
				}
				r.check(th, false, "", "", false)
			}
			if err := <-errc; err == nil {
				t.Fatal("the cancelled start said it started")
			}
			if n := r.f.Running(); len(n) != 0 {
				t.Fatalf("units left running: %v", n)
			}
		})
	}
}

// A device's last use is its launcher's to say (it tells the chat's adb from the manager's
// own rotation questions, which travel the same relay): a connection through the chat's
// socket doesn't count by itself, the launcher's word at the next look does.
func TestDeviceUseIsTheLaunchers(t *testing.T) {
	r := newRig(t)
	const th = "tuse0000001"
	sock := r.chat(th)
	before, _ := r.m.Get(th)
	time.Sleep(20 * time.Millisecond)
	if out, err := ADB(sock, "hi"); err != nil || out != "adbd:hi" {
		t.Fatalf("adb: %q %v", out, err)
	}
	if s, _ := r.m.Get(th); !s.LastUsed.Equal(before.LastUsed) {
		t.Fatalf("a connection alone counted as use: %v → %v", before.LastUsed, s.LastUsed)
	}
	r.m.TickForTests()
	if s, _ := r.m.Get(th); !s.LastUsed.After(before.LastUsed) {
		t.Fatalf("the launcher's word didn't count: %v → %v", before.LastUsed, s.LastUsed)
	}
	_ = r.m.Forget(context.Background(), th)
}

// cgroupUnits says each unit's control group is dir.
type cgroupUnits struct {
	*FakeUnits
	dir string
}

func (u cgroupUnits) Cgroup(context.Context, string) string { return u.dir }

// No device runs without its memory cap: where the unit's control group says the limit
// wasn't applied (a user manager without the memory controller takes MemoryMax and applies
// nothing), the start fails with the reason and its unit is stopped.
func TestDeviceNeedsItsMemoryCap(t *testing.T) {
	r := newRig(t)
	cg := t.TempDir()
	m, err := New(Config{Dir: r.dir, Program: "/bin/true", Units: cgroupUnits{FakeUnits: r.f, dir: cg}, Machine: "test machine"})
	if err != nil {
		t.Fatal(err)
	}
	r.m = m
	const th = "tcap0000001"
	r.attach(th)
	for _, c := range []struct {
		max string
		ok  bool
	}{{"max\n", false}, {"17179869184\n", false}, {"8589934592\n", true}, {"1073741824\n", true}} {
		if err := os.WriteFile(filepath.Join(cg, "memory.max"), []byte(c.max), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := m.Start(context.Background(), th, "pj1", StartOpts{})
		if c.ok {
			if err != nil || s.State != Running {
				t.Fatalf("memory.max %q: %+v %v", c.max, s, err)
			}
			_ = m.Stop(context.Background(), th, ByAgent)
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "memory limit") {
			t.Fatalf("memory.max %q: started without its cap: %+v %v", c.max, s, err)
		}
		if n := r.f.Running(); len(n) != 0 {
			t.Fatalf("memory.max %q: units left running: %v", c.max, n)
		}
		if s, _ := m.Get(th); s.State != Failed {
			t.Fatalf("memory.max %q: %+v", c.max, s)
		}
	}
	if !memoryCapped("", 1) || !memoryCapped(filepath.Join(cg, "none"), 1) {
		t.Fatal("an unknown control group was judged")
	}
}

// The launcher's last word is a file in the unit's own folder: a `by` that isn't a stop's is
// no stop (the device failed by itself), and a long reason is clipped.
func TestDeviceLastWordIsChecked(t *testing.T) {
	r := newRig(t)
	const th = "tword000001"
	r.chat(th)
	r.f.end(r.m.UnitName(th), launchState{State: "stopped", By: "the owner, kindly", Reason: strings.Repeat("x", 5000)})
	r.m.TickForTests()
	s, _ := r.m.Get(th)
	if s.State != Failed || s.By != ByError || len(s.Reason) > 400 {
		t.Fatalf("an unknown by: %s by %q, reason of %d bytes", s.State, s.By, len(s.Reason))
	}
	_ = r.m.Forget(context.Background(), th)
}

// A chat attached again while its socket is still served keeps the new socket: the old
// listener's close removed its file.
func TestReattachKeepsTheSocket(t *testing.T) {
	r := newRig(t)
	sock := filepath.Join(t.TempDir(), "sock")
	_ = os.MkdirAll(sock, 0o700)
	for range 2 {
		if err := r.m.Attach("treatt00001", "pj1", sock, Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := net.Dial("unix", filepath.Join(sock, adbSock))
	if err != nil {
		t.Fatalf("after attaching again: %v", err)
	}
	c.Close()
}

// A base's first boot needs the memory cap as a device does: where the unit's control group
// shows none, the build fails with the reason and its unit is stopped.
func TestBaseNeedsItsMemoryCap(t *testing.T) {
	r := newRig(t)
	cg := t.TempDir()
	u := cgroupUnits{FakeUnits: r.f, dir: cg}
	m, err := New(Config{Dir: r.dir, Program: "/bin/true", Units: u, Machine: "test machine"})
	if err != nil {
		t.Fatal(err)
	}
	im := Pins().Images[0]
	for _, c := range []struct {
		max string
		ok  bool
	}{{"max\n", false}, {"8589934592\n", true}} {
		if err := os.WriteFile(filepath.Join(cg, "memory.max"), []byte(c.max), 0o644); err != nil {
			t.Fatal(err)
		}
		r.f.mu.Lock()
		r.f.Stopped = nil
		r.f.mu.Unlock()
		err := m.buildBase(context.Background(), im, DefaultProfile, "capbase-"+strings.TrimSpace(c.max))
		if c.ok != (err == nil) || !c.ok && !strings.Contains(err.Error(), "memory limit") {
			t.Fatalf("memory.max %q: %v", c.max, err)
		}
		r.f.mu.Lock()
		stopped := len(r.f.Stopped)
		r.f.mu.Unlock()
		if stopped < 2 { // (one before its start, of a unit left from before; one at its end)
			t.Fatalf("memory.max %q: its unit wasn't stopped", c.max)
		}
	}
}

// A start that comes while the device's files are being freed (Free or Forget between its
// check and its removal) waits until they're gone, then starts from a fresh folder: it never
// boots from a folder being removed.
func TestStartWaitsForAFree(t *testing.T) {
	r := newRig(t)
	const th = "tfree000001"
	r.attach(th)
	r.m.mu.Lock()
	done1, done2 := r.m.freeingLocked(th), r.m.freeingLocked(th) // (two frees at once)
	r.m.mu.Unlock()
	errc := make(chan error, 1)
	go func() { _, err := r.m.Start(context.Background(), th, "pj1", StartOpts{}); errc <- err }()
	time.Sleep(200 * time.Millisecond)
	started := func() int { r.f.mu.Lock(); defer r.f.mu.Unlock(); return len(r.f.Started) }
	if n := started(); n != 0 {
		t.Fatalf("started while its files were going: %d", n)
	}
	done1()
	time.Sleep(200 * time.Millisecond)
	if n := started(); n != 0 {
		t.Fatalf("started while the other free still ran: %d", n)
	}
	done2()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if s, _ := r.m.Get(th); s.State != Running {
		t.Fatalf("%+v", s)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r.m.mu.Lock()
	done := r.m.freeingLocked(th)
	r.m.mu.Unlock()
	defer done()
	_ = r.m.Stop(context.Background(), th, ByAgent)
	if _, err := r.m.Start(ctx, th, "pj1", StartOpts{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a start while freeing, given up: %v", err)
	}
}

// Attaches of one chat that cross (two starts of its container at once) leave the socket of
// the one that came last, served: neither's close removes the other's new file.
func TestAttachesAtOnceKeepTheSocket(t *testing.T) {
	r := newRig(t)
	sock := filepath.Join(t.TempDir(), "sock")
	_ = os.MkdirAll(sock, 0o700)
	for range 50 {
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := r.m.Attach("tatonce0001", "pj1", sock, Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		c, err := net.Dial("unix", filepath.Join(sock, adbSock))
		if err != nil {
			t.Fatalf("after attaches at once: %v", err)
		}
		c.Close()
	}
}

// gatedUnits is Units whose nth Stop waits at a gate (in: it got there).
type gatedUnits struct {
	Units
	mu   sync.Mutex
	n    int
	at   int
	in   chan struct{}
	gate chan struct{}
}

func (u *gatedUnits) Stop(ctx context.Context, name string) error {
	u.mu.Lock()
	u.n++
	wait := u.n == u.at
	u.mu.Unlock()
	if wait {
		close(u.in)
		<-u.gate
	}
	return u.Units.Stop(ctx, name)
}

// A start that comes while a device is being forgotten, after its stop and before its files
// go, waits for them to be gone too (it would boot from the folder being removed).
func TestStartWaitsForAForget(t *testing.T) {
	r := newRig(t)
	const th = "tforget0001"
	r.attach(th)
	if _, err := r.m.Start(context.Background(), th, "pj1", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	// (Forget's own stop of the unit, after the device's: the device says stopped by then)
	g := &gatedUnits{Units: r.m.units, at: 2, in: make(chan struct{}), gate: make(chan struct{})}
	r.m.units = g
	forgot := make(chan error, 1)
	go func() { forgot <- r.m.Forget(context.Background(), th) }()
	select {
	case <-g.in:
	case <-time.After(10 * time.Second):
		t.Fatal("the forget never got to its unit's stop")
	}
	started := func() int { r.f.mu.Lock(); defer r.f.mu.Unlock(); return len(r.f.Started) }
	before := started()
	errc := make(chan error, 1)
	go func() { _, err := r.m.Start(context.Background(), th, "pj1", StartOpts{}); errc <- err }()
	time.Sleep(300 * time.Millisecond)
	if n := started(); n != before {
		t.Fatalf("started while it was being forgotten: %d, before %d", n, before)
	}
	close(g.gate)
	if err := <-forgot; err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if s, _ := r.m.Get(th); s.State != Running {
		t.Fatalf("%+v", s)
	}
	if _, err := os.Stat(r.m.chatDir(th)); err != nil {
		t.Fatalf("the device started after the forget has no folder: %v", err)
	}
}

// noStartUnits is Units whose Start fails (cut short: it may have made the unit all the same).
type noStartUnits struct{ *FakeUnits }

func (noStartUnits) Start(context.Context, string, UnitSpec) error {
	return errors.New("the start was cut short")
}

// A base whose unit's start fails has its unit stopped all the same (a start cut short may
// have made it).
func TestBaseUnitGoesWhenItsStartFails(t *testing.T) {
	r := newRig(t)
	m, err := New(Config{Dir: r.dir, Program: "/bin/true", Units: noStartUnits{r.f}, Machine: "test machine"})
	if err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	r.f.Stopped = nil
	r.f.mu.Unlock()
	if err := m.buildBase(context.Background(), Pins().Images[0], DefaultProfile, "nostartbase"); err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Fatalf("%v", err)
	}
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if len(r.f.Stopped) < 2 { // (one before its start, of a unit left from before; one after it failed)
		t.Fatalf("its unit wasn't stopped after its start failed: %v", r.f.Stopped)
	}
}

// A start with Keep (a consult's, of its host's device) never makes the device afresh: it
// comes back as it was, or not at all.
func TestDeviceStartKeeps(t *testing.T) {
	r := newRig(t)
	const th = "tchat000001"
	r.chat(th)
	ctx := context.Background()
	mark := filepath.Join(r.m.devDir(th), "mark")
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other := 0
	for _, im := range pins.Images {
		if im.API != pins.DefaultAPI {
			other = im.API
		}
	}
	if s, err := r.m.Start(ctx, th, "pj1", StartOpts{OrAPI: 21, OrProfile: "tablet"}); err != nil || s.API != pins.DefaultAPI || s.Profile != DefaultProfile {
		t.Fatalf("a start naming nothing, of the running device: %+v %v", s, err)
	}
	if err := r.m.Stop(ctx, th, ByAgent); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, o StartOpts) {
		t.Helper()
		o.Keep = true
		if _, err := r.m.Start(ctx, th, "pj1", o); !errors.Is(err, ErrKeep) {
			t.Errorf("%s: %v", what, err)
		}
		if _, err := os.Stat(mark); err != nil {
			t.Fatalf("%s: the device's data went: %v", what, err)
		}
		r.check(th, false, Stopped, ByAgent, true)
	}
	refused("another version", StartOpts{API: other})
	refused("another shape", StartOpts{Profile: "tablet"})
	refused("fresh", StartOpts{Fresh: true})
	r.m.mu.Lock()
	d := r.m.devs[th]
	base := d.base
	d.base = "an-older-pin"
	r.m.mu.Unlock()
	refused("a system image that moved", StartOpts{})
	r.m.mu.Lock()
	d.base = base
	r.m.mu.Unlock()
	if s, err := r.m.Start(ctx, th, "pj1", StartOpts{Keep: true, OrAPI: 21, OrProfile: "tablet"}); err != nil || s.API != pins.DefaultAPI || s.Profile != DefaultProfile {
		t.Fatalf("a start naming nothing, of the stopped device: %+v %v", s, err)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Fatalf("the device's data went: %v", err)
	}
	if err := r.m.Stop(ctx, th, ByAgent); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Free(th); err != nil {
		t.Fatal(err)
	}
	if s, err := r.m.Start(ctx, th, "pj1", StartOpts{Keep: true, OrAPI: other}); err != nil || s.API != other {
		t.Fatalf("with nothing to keep: %+v %v", s, err)
	}
}

// Start answers once the server was told that the device runs: told later, a stop right after
// could be overtaken by it.
func TestStartAnswersAfterItsChange(t *testing.T) {
	r := newRig(t)
	var told, open bool
	r.m.cfg.Changed = func(s Status) {
		if s.State == Running {
			r.m.mu.Lock()
			if !told { // (a later tick says it again)
				told, open = true, r.m.devs["t1"].boot != nil
			}
			r.m.mu.Unlock()
		}
	}
	r.chat("t1")
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if !told || !open {
		t.Fatalf("told that it runs: %v, before Start answered: %v", told, open)
	}
}
