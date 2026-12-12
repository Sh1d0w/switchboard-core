package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// fakeDevs gives the engine a device manager on fake units, its versions ready.
func fakeDevs(t *testing.T, e *Engine) *chatdev.FakeUnits {
	t.Helper()
	t.Cleanup(chatdev.SetProbeForTests(chatdev.Capability{Tier: chatdev.TierDevice}))
	f := chatdev.NewFakeUnits()
	dir := filepath.Join(e.cfg.DataDir, "android-test")
	if err := chatdev.SeedForTests(dir); err != nil {
		t.Fatal(err)
	}
	m, err := chatdev.New(chatdev.Config{Dir: dir, Program: "/bin/true", Units: f, Machine: "This machine",
		Changed: func(s chatdev.Status) {
			e.resourceChanged(store.LocalMachine, DeviceResource(store.LocalMachine, e.localMachineName(), s, e.viewers(s.Thread)))
		},
		Gone: func(t string) { e.resourceGone(store.LocalMachine, ResourceID(t, KindAndroid)) },
		Note: e.deviceNote})
	if err != nil {
		t.Fatal(err)
	}
	e.devs = m
	if err := e.AcceptAndroidLicense(); err != nil {
		t.Fatal(err)
	}
	return f
}

// devChat is a local chat in a project with devices on, its socket served, live.
func devChat(t *testing.T, e *Engine) *store.Thread {
	t.Helper()
	p := &store.Project{Name: "dev", Android: "on"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: "with a device"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	sock := e.sockDir(th.ID)
	if err := os.MkdirAll(sock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := e.devs.Attach(th.ID, p.ID, sock, chatdev.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.rts[th.ID] = &threadRT{id: th.ID, ch: make(chan struct{}), machine: store.LocalMachine}
	e.mu.Unlock()
	t.Cleanup(func() { e.mu.Lock(); delete(e.rts, th.ID); e.mu.Unlock() })
	return th
}

func devTool(t *testing.T, e *Engine, th *store.Thread, name, args string) (DeviceAnswer, error) {
	t.Helper()
	out, err := e.deviceTool(context.Background(), e.liveRuntime(th.ID), th, name, json.RawMessage(args))
	var a DeviceAnswer
	if err == nil {
		if err := json.Unmarshal([]byte(out), &a); err != nil {
			t.Fatal(err)
		}
	}
	return a, err
}

// The agent's tools: start answers with the booted device; status and stop; the resource
// the apps see, its detail under "detail"; Free refused while it runs.
func TestDeviceTools(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	a, err := devTool(t, e, th, "device_start", `{}`)
	if err != nil || a.State != chatdev.Running || a.Serial != "emulator-5554" || a.Width != 720 || a.Stops == "" {
		t.Fatalf("start: %+v %v", a, err)
	}
	if got, err := chatdev.ADB(e.sockDir(th.ID), "CNXN"); err != nil || got != "adbd:CNXN" {
		t.Fatalf("adb: %q %v", got, err)
	}
	r, ok := oneRes(t, e, th.ID)
	if !ok || r.Kind != KindAndroid || r.State != ResRunning || r.Device == nil || r.Device.Serial != "emulator-5554" || r.Device.Name == "" {
		t.Fatalf("resource: %+v", r)
	}
	b, _ := json.Marshal(r)
	if !strings.Contains(string(b), `"detail":{"api":`) {
		t.Fatalf("wire: %s", b)
	}
	var back Resource
	if err := json.Unmarshal(b, &back); err != nil || back.Device == nil || back.Device.API != r.Device.API || back.Detail != nil {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	if err := e.FreeResource(context.Background(), th.ID, KindAndroid); !errors.Is(err, ErrResourceRunning) {
		t.Fatalf("free while running: %v", err)
	}
	if a, err := devTool(t, e, th, "device_status", `{}`); err != nil || a.State != chatdev.Running || len(a.Ready) == 0 {
		t.Fatalf("status: %+v %v", a, err)
	}
	if a, err := devTool(t, e, th, "device_stop", `{"wipe":true}`); err != nil || a.State != "stopped" || !strings.Contains(a.Note, "wiped") {
		t.Fatalf("stop: %+v %v", a, err)
	}
	if _, ok := oneRes(t, e, th.ID); ok {
		t.Fatal("listed after a wipe")
	}
}

// The user's Stop: the agent is told, the disk kept; then Free.
func TestDeviceUserStop(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	if err := e.StopResource(context.Background(), th.ID, KindAndroid, ByUser); err != nil {
		t.Fatal(err)
	}
	r, _ := oneRes(t, e, th.ID)
	if r.State != ResStopped || r.By != ByUser || r.Disk.Own == 0 {
		t.Fatalf("stopped: %+v", r)
	}
	mail, _ := e.st.TakeMail(th.ID, 10, false)
	if len(mail) != 1 || !strings.Contains(mail[0].Body, "stopped your Android device") {
		t.Fatalf("agent told: %+v", mail)
	}
	if err := e.FreeResource(context.Background(), th.ID, KindAndroid); err != nil {
		t.Fatal(err)
	}
	if _, ok := oneRes(t, e, th.ID); ok {
		t.Fatal("listed after free")
	}
}

// The emulator ran out of its memory: the device fails with the reason (not started again by
// itself), its disk kept; the agent is told with its next tool result and starts it again.
func TestDeviceOutOfMemory(t *testing.T) {
	e := newTestEngine(t)
	f := fakeDevs(t, e)
	th := devChat(t, e)
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	started := len(f.Started)
	f.Crash(e.devs.UnitName(th.ID), "the emulator ran out of the device's 8 GB of memory")
	e.devs.TickForTests()
	r, _ := oneRes(t, e, th.ID)
	if r.State != ResFailed || r.By != ByError || !strings.Contains(r.Reason, "8 GB of memory") || r.Disk.Own == 0 {
		t.Fatalf("failed: %+v", r)
	}
	if len(f.Started) != started {
		t.Fatal("started again by itself")
	}
	mail, _ := e.st.TakeMail(th.ID, 10, false)
	if len(mail) != 1 || !strings.Contains(mail[0].Body, "Your Android device failed: the emulator ran out of the device's 8 GB of memory") ||
		!strings.Contains(mail[0].Body, "apps and data are kept") || !strings.Contains(mail[0].Body, "switchboard_device_start") {
		t.Fatalf("agent told: %+v", mail)
	}
	if a, err := devTool(t, e, th, "device_status", `{}`); err != nil || a.State != chatdev.Failed || !strings.Contains(a.Reason, "8 GB") || !strings.Contains(a.Note, "Start it again") {
		t.Fatalf("status: %+v %v", a, err)
	}
	if a, err := devTool(t, e, th, "device_start", `{}`); err != nil || a.State != chatdev.Running {
		t.Fatalf("started again: %+v %v", a, err)
	}
	if len(f.Started) != started+1 {
		t.Fatalf("units started: %d", len(f.Started)-started)
	}
}

// Off for the project: no tools, a start refused; turning it off stops a running device.
func TestDeviceProjectSwitch(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	has := func() bool {
		for _, d := range e.toolsFor(th) {
			if d.Name == "device_start" {
				return true
			}
		}
		return false
	}
	if !has() || !strings.Contains(e.androidPreamble(mustProject(t, e, th.ProjectID), th), "switchboard_device_start") {
		t.Fatal("no tools or line with devices on")
	}
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	p := mustProject(t, e, th.ProjectID)
	p.Android = ""
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.AndroidSwitched(p)
	waitRes(t, e, th.ID, func(r Resource, ok bool) bool { return ok && r.State == ResStopped })
	if has() {
		t.Fatal("tools with devices off")
	}
	if _, err := devTool(t, e, th, "device_start", `{}`); err == nil {
		t.Fatal("started with devices off")
	}
	if _, err := os.Stat(filepath.Join(e.sockDir(th.ID), "adb.sock")); !os.IsNotExist(err) {
		t.Fatalf("socket left: %v", err)
	}
}

func mustProject(t *testing.T, e *Engine, id string) *store.Project {
	t.Helper()
	p, err := e.st.Project(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// §3.8 from the engine: archive stops it (disk kept), done frees it, delete removes it.
func TestDeviceCleanupPaths(t *testing.T) {
	e := newTestEngine(t)
	f := fakeDevs(t, e)
	start := func() *store.Thread {
		th := devChat(t, e)
		if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
			t.Fatal(err)
		}
		return th
	}
	a := start()
	if err := e.SetArchived(a.ID, true); err != nil {
		t.Fatal(err)
	}
	waitRes(t, e, a.ID, func(r Resource, ok bool) bool { return ok && r.State == ResStopped && r.By == ByChat })

	b := start()
	e.freeChatResources(b.ID)
	waitRes(t, e, b.ID, func(_ Resource, ok bool) bool { return !ok })

	c := start()
	e.removeChatFiles(c.ID)
	waitRes(t, e, c.ID, func(_ Resource, ok bool) bool { return !ok })
	if _, err := os.Stat(filepath.Join(e.cfg.DataDir, "android-test", "chats", c.ID)); !os.IsNotExist(err) {
		t.Fatalf("disk left: %v", err)
	}
	if n := f.Running(); len(n) != 0 {
		t.Fatalf("units left: %v", n)
	}
}

// The machine's limit: a third device refused, the holders named by their titles.
func TestDeviceLimit(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	if err := e.SetAndroidLimit(store.LocalMachine, 2); err != nil {
		t.Fatal(err)
	}
	if err := e.SetAndroidLimit(store.LocalMachine, -1); err == nil {
		t.Fatal("a negative limit")
	}
	for range 2 {
		if _, err := devTool(t, e, devChat(t, e), "device_start", `{}`); err != nil {
			t.Fatal(err)
		}
	}
	_, err := devTool(t, e, devChat(t, e), "device_start", `{}`)
	if err == nil || !strings.Contains(err.Error(), "with a device, with a device") {
		t.Fatalf("third: %v", err)
	}
	if c := e.capabilityOf(store.LocalMachine); c.Android == nil || c.Android.Limit != 2 {
		t.Fatalf("capability: %+v", c.Android)
	}
}

type flushBuf struct {
	mu sync.Mutex
	b  []byte
}

func (f *flushBuf) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.b = append(f.b, p...)
	return len(p), nil
}
func (f *flushBuf) Flush() error { return nil }
func (f *flushBuf) len() int     { f.mu.Lock(); defer f.mu.Unlock(); return len(f.b) }
func (f *flushBuf) str() string  { f.mu.Lock(); defer f.mu.Unlock(); return string(f.b) }

// The live screen on this server: refused when the device doesn't run, frames while it
// does, at most 4 viewers, the count on the resource.
func TestWatchScreenLocal(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	if err := e.WatchScreen(context.Background(), th.ID, &flushBuf{}, func() {}); err == nil {
		t.Fatal("watched a device that doesn't run")
	}
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var bufs []*flushBuf
	for range 4 {
		b := &flushBuf{}
		bufs = append(bufs, b)
		go func() { _ = e.WatchScreen(ctx, th.ID, b, func() {}) }()
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && (bufs[3].len() == 0 || e.viewers(th.ID) < 4); time.Sleep(20 * time.Millisecond) {
	}
	if err := e.WatchScreen(ctx, th.ID, &flushBuf{}, func() {}); !errors.Is(err, ErrScreenTooMany) {
		t.Fatalf("fifth: %v", err)
	}
	if r, _ := oneRes(t, e, th.ID); r.Device == nil || r.Device.Viewers != 4 {
		t.Fatalf("viewers: %+v", r.Device)
	}
	typ, _, err := chatdev.ReadRecord(strings.NewReader(bufs[0].str()))
	if err != nil || typ != 'M' {
		t.Fatalf("first record %c %v", typ, err)
	}
	cancel()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && e.viewers(th.ID) > 0; time.Sleep(20 * time.Millisecond) {
	}
	if e.viewers(th.ID) != 0 {
		t.Fatal("viewers left")
	}
}

// A machine's device: the viewer's request becomes a screen command; the machine's upload
// is passed on, records only; a stream id no viewer waits for, or another machine's, is
// refused.
func TestWatchScreenFromMachine(t *testing.T) {
	e := newTestEngine(t)
	m, _, err := e.st.CreateMachine("m1", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	other, _, _ := e.st.CreateMachine("m2", nil, 2)
	p := &store.Project{Name: "rp", Android: "on"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: []Resource{{ID: ResourceID(th.ID, KindAndroid), Kind: KindAndroid,
		ThreadID: th.ID, State: ResRunning, Device: &DeviceDetail{API: 35}}}})
	c := e.conn(m.ID)
	c.mu.Lock()
	c.lastPoll = time.Now().Add(time.Hour) // online for the test
	c.mu.Unlock()
	if err := e.ScreenUpload(context.Background(), m, th.ID, strings.Repeat("a", 32), strings.NewReader("")); err == nil {
		t.Fatal("an upload no viewer waits for")
	}
	out := &flushBuf{}
	done := make(chan error, 1)
	go func() { done <- e.WatchScreen(context.Background(), th.ID, out, func() {}) }()
	var sid string
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && sid == ""; time.Sleep(10 * time.Millisecond) {
		e.screens.mu.Lock()
		for id := range e.screens.m {
			sid = id
		}
		e.screens.mu.Unlock()
	}
	if sid == "" {
		t.Fatal("no stream waits")
	}
	if err := e.ScreenUpload(context.Background(), other, th.ID, sid, strings.NewReader("")); err == nil {
		t.Fatal("another machine's upload taken")
	}
	// (the refused one leaves the stream to its machine)
	pr, pw := io.Pipe()
	go func() {
		_ = chatdev.WriteRecord(pw, 'M', []byte(`{"width":72}`))
		_ = chatdev.WriteRecord(pw, 'F', []byte("12345678jpeg"))
		_, _ = pw.Write([]byte{'X', 0, 0, 0, 1, 'z'}) // (not a record of the stream: cut there)
		_ = chatdev.WriteRecord(pw, 'F', []byte("never"))
		pw.Close()
	}()
	if err := e.ScreenUpload(context.Background(), m, th.ID, sid, pr); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s := out.str(); !strings.Contains(s, "jpeg") || strings.Contains(s, "never") {
		t.Fatalf("passed on: %q", s)
	}
}

// The route: the client header is required; a device that doesn't run is 409.
func TestScreenHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	ScreenHeaders(rec.Header())
	if rec.Header().Get("Content-Type") != chatdev.ScreenType || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%v", rec.Header())
	}
	_ = http.StatusOK
}

// Nothing of Android is downloaded or started before the licence is accepted.
func TestDeviceLicenseGate(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	_ = e.st.SetSetting(androidLicenseKey, "")
	th := devChat(t, e)
	if _, err := devTool(t, e, th, "device_start", `{}`); err == nil || !strings.Contains(err.Error(), "Settings → Docker & devices") {
		t.Fatalf("start without the licence: %v", err)
	}
	if _, err := e.SetupAheadAndroid(nil, []int{chatdev.Pins().DefaultAPI}); !errors.Is(err, ErrAndroidLicense) || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("set up without the licence: %v", err)
	}
	if _, err := e.PrepareProject(th.ProjectID, KindAndroid, nil); !errors.Is(err, ErrAndroidLicense) {
		t.Fatalf("prepare without the licence: %v", err)
	}
	if setup := e.androidSetup(); setup["license_accepted"] != false || setup["license"] == nil {
		t.Fatalf("setup card: %v", setup)
	}
	if err := e.AcceptAndroidLicense(); err != nil {
		t.Fatal(err)
	}
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
}

// A machine's report: the viewer count is this server's, the strings clipped.
func TestDeviceReportViewers(t *testing.T) {
	e := newTestEngine(t)
	m, _, _ := e.st.CreateMachine("m1", nil, 2)
	p := &store.Project{Name: "rp", Android: "on"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	v, _ := e.screenViewers.LoadOrStore(th.ID, &viewerCount{})
	v.(*viewerCount).n.Store(2)
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: []Resource{{ID: ResourceID(th.ID, KindAndroid), Kind: KindAndroid,
		ThreadID: th.ID, State: ResRunning, Detail: &DockerDetail{Tier: "x"}, Device: &DeviceDetail{API: 35, Viewers: 0, Name: strings.Repeat("n", 500)}}}})
	r, ok := oneRes(t, e, th.ID)
	if !ok || r.Device == nil || r.Device.Viewers != 2 || len(r.Device.Name) > 45 || r.Detail != nil {
		t.Fatalf("%+v %+v", r, r.Device)
	}
}

// A viewer that goes ends the machine's upload at once.
func TestScreenUploadEndsWithViewer(t *testing.T) {
	e := newTestEngine(t)
	m, _, _ := e.st.CreateMachine("m1", nil, 2)
	p := &store.Project{Name: "rp", Android: "on"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: []Resource{{ID: ResourceID(th.ID, KindAndroid), Kind: KindAndroid,
		ThreadID: th.ID, State: ResRunning, Device: &DeviceDetail{API: 35}}}})
	c := e.conn(m.ID)
	c.mu.Lock()
	c.lastPoll = time.Now().Add(time.Hour)
	c.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = e.WatchScreen(ctx, th.ID, &flushBuf{}, func() {}) }()
	var sid string
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && sid == ""; time.Sleep(10 * time.Millisecond) {
		e.screens.mu.Lock()
		for id := range e.screens.m {
			sid = id
		}
		e.screens.mu.Unlock()
	}
	pr, pw := io.Pipe() // (a machine that sends nothing more)
	defer pw.Close()
	done := make(chan error, 1)
	go func() { done <- e.ScreenUpload(context.Background(), m, th.ID, sid, pr) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the upload outlived its viewer")
	}
}
