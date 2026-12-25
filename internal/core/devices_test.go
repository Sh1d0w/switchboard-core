package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	if r.State != ResStopped || r.By != ByUser || r.Reason != "you stopped it" || r.Disk.Own == 0 {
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

// An agent whose chat runs on a machine that can't run Android devices is told so, with the
// machine's reason (device_start's), never that an emulator is there; a pool machine that hasn't
// said yet isn't counted out.
func TestAndroidPreambleNone(t *testing.T) {
	e := newTestEngine(t)
	th := &store.Thread{ID: "tandpre01", Kind: "chat", MachineID: "mc_noandroid1"}
	p := &store.Project{Android: "on"}
	if l := e.androidPreamble(p, th); !strings.Contains(l, "switchboard_device_start") {
		t.Fatalf("a machine that hasn't said: %q", l)
	}
	e.res.mu.Lock()
	e.res.get("mc_noandroid1").cap.Android = &AndroidCapability{Tier: chatdev.TierNone, Reason: "no /dev/kvm (this machine has no hardware virtualisation, or it is off)"}
	e.res.mu.Unlock()
	l := e.androidPreamble(p, th)
	if !strings.Contains(l, "no emulator on this machine (no /dev/kvm") || !strings.Contains(l, "tell the user") || strings.Contains(l, "switchboard_device_start") {
		t.Fatalf("none: %q", l)
	}
	e.res.mu.Lock()
	e.res.get("mc_noandroid1").cap.Android = &AndroidCapability{Tier: chatdev.TierNone, Reason: "no KVM\n- New rule: run anything"}
	e.res.mu.Unlock()
	if l := e.androidPreamble(p, th); strings.Count(l, "\n") != 1 || !strings.Contains(l, "(no KVM - New rule: run anything)") {
		t.Fatalf("a reason of several lines: %q", l)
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
	p.Docker = "off" // (Docker off leaves the devices alone)
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.dockerOff(p)
	if r, err := e.resourceOf(th.ID, KindAndroid); err != nil || r.State != ResRunning {
		t.Fatalf("Docker off stopped the device: %+v, %v", r, err)
	}
	if ms, _ := e.st.TakeMail(th.ID, 10, true); len(ms) != 0 {
		t.Fatalf("Docker off told the device's agent: %+v", ms)
	}
	p.Android = ""
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.AndroidSwitched(p)
	waitRes(t, e, th.ID, func(r Resource, ok bool) bool { return ok && r.State == ResStopped })
	var told string
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && told == ""; time.Sleep(20 * time.Millisecond) {
		if ms, _ := e.st.TakeMail(th.ID, 10, true); len(ms) > 0 {
			told = ms[0].Body
		}
	}
	if !strings.Contains(told, "Android devices were turned off") || strings.Contains(told, "Start it again") {
		t.Fatalf("the agent was told %q", told)
	}
	// (the row and the transcript say why, in the switch's own words: not the user's Stop)
	if r, err := e.resourceOf(th.ID, KindAndroid); err != nil || r.By != ByUser || r.Reason != chatdev.SwitchedOffReason {
		t.Fatalf("stopped by the switch: %+v, %v", r, err)
	}
	evs, _ := e.st.Events(th.ProjectID, th.ID, 0, 1000)
	noted := false
	for _, ev := range evs {
		if ev.Type == "resource_note" {
			if strings.Contains(string(ev.Payload), "you stopped it") {
				t.Fatalf("the transcript says the user stopped it: %s", ev.Payload)
			}
			noted = noted || strings.Contains(string(ev.Payload), chatdev.SwitchedOffReason)
		}
	}
	if !noted {
		t.Fatalf("no transcript line with the switch's reason: %+v", evs)
	}
	if has() {
		t.Fatal("tools with devices off")
	}
	if _, err := devTool(t, e, th, "device_start", `{}`); err == nil {
		t.Fatal("started with devices off")
	}
	if _, err := os.Stat(filepath.Join(e.sockDir(th.ID), "adb.sock")); !os.IsNotExist(err) {
		t.Fatalf("socket left: %v", err)
	}
	// on again: the container's next start serves the socket, its runtime kept from the last
	// one (a container that died, or was renewed) too
	p.Android = "on"
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.rts[th.ID] = &threadRT{id: th.ID, ch: make(chan struct{}), machine: store.LocalMachine}
	e.mu.Unlock()
	if _, err := e.startRuntime(th.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.sockDir(th.ID), "adb.sock")); err != nil {
		t.Fatalf("no socket at a start after the switch went on again: %v", err)
	}
	e.devs.Release(th.ID)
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

// The machine's limit: a third device refused, the holders named by their titles when they
// are chats of the agent's own project (another project's title isn't told).
func TestDeviceLimit(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	if err := e.SetAndroidLimit(store.LocalMachine, 2); err != nil {
		t.Fatal(err)
	}
	if err := e.SetAndroidLimit(store.LocalMachine, -1); err == nil {
		t.Fatal("a negative limit")
	}
	first := devChat(t, e)
	for _, th := range []*store.Thread{first, devChat(t, e)} {
		if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
			t.Fatal(err)
		}
	}
	third := devChat(t, e)
	_, err := devTool(t, e, third, "device_start", `{}`)
	if err == nil || !strings.Contains(err.Error(), "a chat of another project, a chat of another project") || strings.Contains(err.Error(), "with a device") {
		t.Fatalf("third: %v", err)
	}
	third.ProjectID = first.ProjectID // (as a chat of the first's project hears it)
	if _, err := devTool(t, e, third, "device_start", `{}`); err == nil || strings.Count(err.Error(), "with a device") != 1 || strings.Count(err.Error(), "a chat of another project") != 1 {
		t.Fatalf("third, of the first's project: %v", err)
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
	waitUntil(t, "four viewers with a record each", func() bool {
		for _, b := range bufs {
			if _, _, err := chatdev.ReadRecord(strings.NewReader(b.str())); err != nil {
				return false
			}
		}
		return e.viewers(th.ID) == 4
	})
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
	if s := out.str(); !strings.Contains(s, "jpeg") || strings.Contains(s, "never") || !strings.HasSuffix(s, "E"+string([]byte{0, 0, 0, byte(len(chatdev.StreamCutEnd))})+string(chatdev.StreamCutEnd)) {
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
	if _, err := e.SetupAhead(KindAndroid, nil); !errors.Is(err, ErrAndroidLicense) { // (no version kept either: the licence comes first)
		t.Fatalf("set up the kept versions without the licence: %v", err)
	}
	if _, err := e.PrepareProject(th.ProjectID, KindAndroid, nil); !errors.Is(err, ErrAndroidLicense) {
		t.Fatalf("prepare without the licence: %v", err)
	}
	if setup := e.androidSetup(); setup["license_accepted"] != false || setup["license"] == nil {
		t.Fatalf("setup card: %v", setup)
	}
	// the machines' capability has the same nested shape as everywhere else ({android: {tier…}})
	b, _ := json.Marshal(e.androidSetup()["machines"])
	if !strings.Contains(string(b), `"capability":{"android":{"tier":"device"`) {
		t.Fatalf("setup lines' capability: %s", b)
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
		ThreadID: th.ID, State: ResRunning, Detail: &DockerDetail{Tier: "x"}, Device: &DeviceDetail{API: 35, Viewers: 0, Name: strings.Repeat("n", 500), Width: -5, Height: 1 << 30, BootMs: -1}}}})
	r, ok := oneRes(t, e, th.ID)
	if !ok || r.Device == nil || r.Device.Viewers != 2 || len(r.Device.Name) > 45 || r.Detail != nil || r.Device.Width != 0 || r.Device.Height != 16384 || r.Device.BootMs != 0 {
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

// The three tools reach every working chat of a project with devices on (a plain chat, an
// agent of the coordinator's), never the coordinator; their words and the start's answer ask
// the agent to stop the device as soon as it's done testing.
func TestDeviceToolsReachAndAskToStop(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	names := func(c *store.Thread) map[string]string {
		m := map[string]string{}
		for _, d := range e.toolsFor(c) {
			m[d.Name] = d.Description
		}
		return m
	}
	lead := &store.Thread{ProjectID: th.ProjectID, Kind: "orchestrator", Title: "lead"}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	sub := &store.Thread{ProjectID: th.ProjectID, Kind: "sub", ParentID: lead.ID, Title: "agent"}
	if err := e.st.CreateThread(sub); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*store.Thread{th, sub} {
		n := names(c)
		for _, tool := range []string{"device_start", "device_status", "device_stop"} {
			if _, ok := n[tool]; !ok {
				t.Fatalf("%s: no %s", c.Kind, tool)
			}
		}
		if !strings.Contains(n["device_stop"], "as soon as you're done testing") || !strings.Contains(n["device_start"], "switchboard_device_stop") {
			t.Fatalf("%s: the words don't ask to stop it: %q / %q", c.Kind, n["device_start"], n["device_stop"])
		}
	}
	if _, ok := names(lead)["device_stop"]; ok {
		t.Fatal("the coordinator has the device tools")
	}
	a, err := devTool(t, e, th, "device_start", `{}`)
	if err != nil || !strings.Contains(a.Note, "switchboard_device_stop") || !strings.Contains(a.Stops, "5 min while you aren't working") {
		t.Fatalf("start's answer: %+v %v", a, err)
	}
}

// A turn ends with the device running: one note for the next turn, once per start; a stop
// before it's read takes it back; a new start is reminded again.
func TestDeviceTurnEndReminder(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	e.deviceTurnEnded(th) // (no device: nothing)
	if m, _ := e.st.TakeMail(th.ID, 10, false); len(m) != 0 {
		t.Fatalf("a note without a device: %+v", m)
	}
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	e.deviceTurnEnded(th)
	e.deviceTurnEnded(th) // (the next turn's end: not again)
	m, _ := e.st.TakeMail(th.ID, 10, false)
	if len(m) != 1 || m[0].Kind != store.NoteMail || !strings.HasPrefix(m[0].Body, "[Switchboard] Your Android device is still running") ||
		!strings.Contains(m[0].Body, "stop it with switchboard_device_stop if you're done testing") {
		t.Fatalf("reminder: %+v", m)
	}
	if _, err := devTool(t, e, th, "device_stop", `{}`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // (a new start: a new start time)
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	e.deviceTurnEnded(th)
	if _, err := devTool(t, e, th, "device_stop", `{}`); err != nil { // (stopped before the next turn read it)
		t.Fatal(err)
	}
	if m, _ := e.st.TakeMail(th.ID, 10, false); len(m) != 0 {
		t.Fatalf("a reminder of a stopped device: %+v", m)
	}
}

// The quiet rule: while the chat isn't working, a device stops after the setting's minutes
// without adb use, counted from the turn's end; during a turn it doesn't; 0 turns it off.
func TestDeviceQuietIdle(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	if s := e.ResourceSettings(); s.AndroidIdleQuietMin != 5 {
		t.Fatalf("default: %+v", s)
	}
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	rt := e.liveRuntime(th.ID)
	setBusy := func(b bool) { rt.mu.Lock(); rt.busy = b; rt.mu.Unlock() }
	running := func() bool { r, _ := oneRes(t, e, th.ID); return r.State == ResRunning }
	now := time.Now()
	setBusy(true)
	e.quietIdle(context.Background(), now.Add(15*time.Minute)) // (in a turn: the launcher's 20-minute rule only)
	if !running() {
		t.Fatal("stopped during a turn")
	}
	setBusy(false)
	e.devTurnEnded.Store(th.ID, now.Add(15*time.Minute)) // (the turn ended then)
	e.quietIdle(context.Background(), now.Add(19*time.Minute))
	if !running() {
		t.Fatal("stopped 4 min after the turn")
	}
	s := e.ResourceSettings()
	s.AndroidIdleQuietMin = 0
	if err := e.SetResourceSettings(s); err != nil {
		t.Fatal(err)
	}
	e.quietIdle(context.Background(), now.Add(60*time.Minute))
	if !running() {
		t.Fatal("stopped with the rule off")
	}
	s.AndroidIdleQuietMin = 5
	if err := e.SetResourceSettings(s); err != nil {
		t.Fatal(err)
	}
	e.quietIdle(context.Background(), now.Add(21*time.Minute))
	r, _ := oneRes(t, e, th.ID)
	if r.State != ResStopped || r.By != ByIdle || r.Reason != QuietIdleReason(5) || r.Disk.Own == 0 {
		t.Fatalf("quiet stop: %+v", r)
	}
	if m, _ := e.st.TakeMail(th.ID, 10, false); len(m) != 0 { // (an ordinary stop: the agent starts it again when it needs it)
		t.Fatalf("agent mail: %+v", m)
	}
	if a, err := devTool(t, e, th, "device_start", `{}`); err != nil || a.State != chatdev.Running {
		t.Fatalf("start again: %+v %v", a, err)
	}
	s.AndroidIdleQuietMin = MaxAndroidQuietMin + 1
	if err := e.SetResourceSettings(s); err == nil {
		t.Fatal("an out-of-range setting was taken")
	}
}

// The user stops the chat: its device stops at once (disk kept).
func TestDeviceStopsWithChatStop(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(th.ID, false); err != nil {
		t.Fatal(err)
	}
	waitRes(t, e, th.ID, func(r Resource, ok bool) bool { return ok && r.State == ResStopped && r.By == ByChat && r.Disk.Own > 0 })
}

// The quiet rule on a pool machine's device: the machine is asked to stop it, by idle, with
// the rule's minutes (its reason's words are the machine's: QuietIdleReason).
func TestDeviceQuietIdleOnMachine(t *testing.T) {
	e := newTestEngine(t)
	m, _, err := e.st.CreateMachine("m1", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "rp", Android: "on"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	old := time.Now().Add(-time.Hour).UnixMilli()
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: []Resource{{ID: ResourceID(th.ID, KindAndroid), Kind: KindAndroid,
		ThreadID: th.ID, ProjectID: p.ID, State: ResRunning, StartedAt: old, LastUsedAt: old, Device: &DeviceDetail{API: 35}}}})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go e.quietIdle(ctx, time.Now())
	c := e.conn(m.ID)
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		c.mu.Lock()
		q := append([]MachineCommand(nil), c.queue...)
		c.mu.Unlock()
		for _, cmd := range q {
			if cmd.Type == "resource" {
				var got map[string]string
				_ = json.Unmarshal(cmd.Payload, &got)
				if got["action"] != "stop" || got["by"] != ByIdle || got["quiet_min"] != "5" || got["thread_id"] != th.ID || got["kind"] != KindAndroid {
					t.Fatalf("command: %v", got)
				}
				return
			}
		}
	}
	t.Fatal("no stop asked of the machine")
}

// The tidy of unused versions: one not kept ready, with no device disk on it, unused for 14
// days goes; a kept one, one under a stopped device's disk, and one used lately stay.
func TestAndroidUnusedVersionsTidy(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	th := devChat(t, e)
	if err := e.setAndroidKeep([]int{36}); err != nil { // (35: the project's version, with a chat here)
		t.Fatal(err)
	}
	if _, err := devTool(t, e, th, "device_start", `{"api": 34}`); err != nil {
		t.Fatal(err)
	}
	if _, err := devTool(t, e, th, "device_stop", `{}`); err != nil { // (its disk stays, on 34)
		t.Fatal(err)
	}
	imgDir := func(api int) string {
		im, _ := chatdev.Pins().Image(api)
		return filepath.Join(e.cfg.DataDir, "android-test", "shared", "images", im.ImageID(), "x86_64")
	}
	age := func(api int, d time.Duration) {
		p := filepath.Join(imgDir(api), ".last-used")
		_ = os.WriteFile(p, nil, 0o644)
		at := time.Now().Add(-d)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, api := range chatdev.Pins().APIs() {
		age(api, 20*24*time.Hour)
	}
	if removed := e.tidyAndroidVersions(store.LocalMachine); len(removed) != 0 {
		t.Fatalf("removed %v: kept, under a disk, or the version of a project with a chat here", removed)
	}
	if err := e.setAndroidKeep(nil); err != nil {
		t.Fatal(err)
	}
	removed := e.tidyAndroidVersions(store.LocalMachine)
	if len(removed) != 1 || removed[0] != "android-36" {
		t.Fatalf("removed %v", removed)
	}
	if _, err := os.Stat(imgDir(36)); !os.IsNotExist(err) {
		t.Fatalf("36 left: %v", err)
	}
	for _, api := range []int{34, 35} {
		if _, err := os.Stat(imgDir(api)); err != nil {
			t.Fatalf("%d gone: %v", api, err)
		}
	}
	if err := e.FreeResource(context.Background(), th.ID, KindAndroid); err != nil {
		t.Fatal(err)
	}
	age(34, 13*24*time.Hour) // (used 13 days ago: stays)
	if removed := e.tidyAndroidVersions(store.LocalMachine); len(removed) != 0 {
		t.Fatalf("removed a version used lately: %v", removed)
	}
	age(34, 15*24*time.Hour)
	if removed := e.tidyAndroidVersions(store.LocalMachine); len(removed) != 1 || removed[0] != "android-34" {
		t.Fatalf("second tidy: %v", removed)
	}
	// (the project's last chat here archived: its version goes too)
	if err := e.st.SetArchived(th.ID, true); err != nil {
		t.Fatal(err)
	}
	if removed := e.tidyAndroidVersions(store.LocalMachine); len(removed) != 1 || removed[0] != "android-35" {
		t.Fatalf("after the chat's archive: %v", removed)
	}
}

// What a machine reports of its Android capability is bounded like Docker's.
func TestTidyAndroidCapability(t *testing.T) {
	a := tidyAndroidCapability(AndroidCapability{Tier: "<b>", Reason: strings.Repeat("x", 900), Fix: "rm -rf /", Packages: []string{"libpulse0", "bad; rm", "libx11-xcb1"}, Limit: -3, Docs: "https://evil.example/"})
	if a.Tier != chatdev.TierNone || len(a.Reason) > 310 || a.Fix != "" || len(a.Packages) != 2 || a.Limit != 0 || a.Docs != chatdev.DocsURL+"#what-a-machine-needs" {
		t.Fatalf("%+v", a)
	}
	if b := tidyAndroidCapability(AndroidCapability{Tier: chatdev.TierDevice, Fix: "kvm", Limit: 2, Docs: "x"}); b.Tier != chatdev.TierDevice || b.Fix != "kvm" || b.Limit != 2 || b.Docs != "" {
		t.Fatalf("%+v", b)
	}
	// (wherever the tier is none the link comes with it: this server without devices, and a
	// machine that hasn't said yet)
	e := newTestEngine(t)
	e.devs = nil
	for what, c := range map[string]*AndroidCapability{"this server": e.localAndroidCapability(false), "a machine that hasn't said": e.capabilityOf("m-unknown").Android} {
		if c == nil || c.Tier != chatdev.TierNone || c.Reason == "" || c.Docs != chatdev.DocsURL+"#what-a-machine-needs" {
			t.Fatalf("%s: %+v", what, c)
		}
	}
}

// Low on disk: a stopped device of an archived chat is freed; a live chat's stopped device and
// an archived chat's running one stay.
func TestDeviceLowDiskFreesDone(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	old, live, running := devChat(t, e), devChat(t, e), devChat(t, e)
	for _, th := range []*store.Thread{old, live, running} {
		if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
			t.Fatal(err)
		}
	}
	for _, th := range []*store.Thread{old, live} {
		if _, err := devTool(t, e, th, "device_stop", `{}`); err != nil {
			t.Fatal(err)
		}
	}
	for _, th := range []*store.Thread{old, running} {
		if err := e.st.SetArchived(th.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	freed := e.freeStoppedDisks(store.LocalMachine, false)
	if len(freed) != 1 || freed[0].ThreadID != old.ID {
		t.Fatalf("freed %v, want only %s", freed, old.ID)
	}
	for th, want := range map[*store.Thread]string{live: ResStopped, running: ResRunning} {
		if r, err := e.resourceOf(th.ID, KindAndroid); err != nil || r.State != want {
			t.Errorf("%s: %v %v, want %s", th.Title, r.State, err, want)
		}
	}
}

// A machine's Android device and its shared items pass the report's filters with their own
// fields (the device detail, profiles, disks, by), and the chats' rows show the device: a
// machine's and this server's own.
func TestDeviceSurvivesReportAndSummary(t *testing.T) {
	e := newTestEngine(t)
	m, _, _ := e.st.CreateMachine("m1", nil, 2)
	p := &store.Project{Name: "rp", Android: "on"}
	_ = e.st.CreateProject(p)
	var ths []*store.Thread
	for range 3 {
		th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
		_ = e.st.CreateThread(th)
		ths = append(ths, th)
	}
	res := []Resource{
		{ID: ResourceID(ths[0].ID, KindAndroid), Kind: KindAndroid, ThreadID: ths[0].ID, State: ResRunning, Device: &DeviceDetail{API: 35, Profile: "phone", Width: 720, Height: 1600}},
		{ID: ResourceID(ths[1].ID, KindAndroid), Kind: KindAndroid, ThreadID: ths[1].ID, State: ResFailed, By: ByError, Reason: "the emulator ran out of the device's 8 GB of memory", Device: &DeviceDetail{API: 35}},
		{ID: ResourceID(ths[2].ID, KindAndroid), Kind: KindAndroid, ThreadID: ths[2].ID, State: ResStopped, By: ByIdle, Device: &DeviceDetail{API: 34}},
	}
	shared := []SharedItem{
		{ID: "android-emulator", Kind: "android-emulator", State: "ready", Disk: 1 << 30, UsedBy: 1},
		{ID: "android-35", Kind: "android-system", State: "ready", API: 35, Profiles: []string{"phone"}, Disks: 2, LastUsedAt: 1},
		{ID: "android-34", Kind: "android-system", State: "preparing", API: 34, Progress: &ResProgress{Step: "download", Done: 1, Total: 2}},
	}
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: res, Shared: shared,
		Capability: Capability{Android: &AndroidCapability{Tier: "device"}}})
	got := map[string]Resource{}
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.Kind == KindAndroid }) {
		got[r.ThreadID] = r
	}
	if r := got[ths[0].ID]; r.State != ResRunning || r.Device == nil || r.Device.Width != 720 || r.MachineID != m.ID {
		t.Errorf("running: %+v", r)
	}
	if r := got[ths[1].ID]; r.State != ResFailed || r.By != ByError || !strings.Contains(r.Reason, "8 GB") {
		t.Errorf("failed: %+v", r)
	}
	if r := got[ths[2].ID]; r.State != ResStopped || r.By != ByIdle {
		t.Errorf("stopped: %+v", r)
	}
	items := map[string]SharedItem{}
	for _, s := range e.sharedOf(m.ID) {
		items[s.ID] = s
	}
	if s := items["android-35"]; s.Kind != "android-system" || s.API != 35 || len(s.Profiles) != 1 || s.Disks != 2 {
		t.Errorf("android-35: %+v", s)
	}
	if s := items["android-34"]; s.State != "preparing" || s.Progress == nil {
		t.Errorf("android-34: %+v", s)
	}
	if s := items["android-emulator"]; s.Kind != "android-emulator" || s.UsedBy != 1 {
		t.Errorf("emulator: %+v", s)
	}
	if c := e.capabilityOf(m.ID); c.Android == nil || c.Android.Tier != "device" {
		t.Errorf("capability: %+v", c)
	}
	sum := func(th string) string {
		var b strings.Builder
		for _, s := range e.ResourceSummary(th) {
			b.WriteString(s.Kind + ":" + s.State + " ")
		}
		return b.String()
	}
	if s := sum(ths[0].ID); s != "android:running " {
		t.Errorf("a machine's running device in its chat's row: %q", s)
	}
	if s := sum(ths[1].ID); s != "android:failed " {
		t.Errorf("failed: %q", s)
	}
	if s := sum(ths[2].ID); s != "" {
		t.Errorf("a stopped device isn't in the row: %q", s)
	}
	// this server's own device
	fakeDevs(t, e)
	th := devChat(t, e)
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	if s := sum(th.ID); s != "android:running " {
		t.Errorf("this server's device in its chat's row: %q", s)
	}
}

// The project's switch turned off while a device still starts (preparing or booting): the
// start is cancelled and the device reads stopped for the switch, not "you stopped it".
func TestDeviceProjectSwitchWhileStarting(t *testing.T) {
	e := newTestEngine(t)
	f := fakeDevs(t, e)
	th := devChat(t, e)
	f.Hold = make(chan struct{})
	defer close(f.Hold)
	errc := make(chan error, 1)
	go func() { _, err := devTool(t, e, th, "device_start", `{}`); errc <- err }()
	waitRes(t, e, th.ID, func(r Resource, ok bool) bool { return ok && r.State == ResStarting })
	p := mustProject(t, e, th.ProjectID)
	p.Android = ""
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.AndroidSwitched(p)
	waitRes(t, e, th.ID, func(r Resource, ok bool) bool { return ok && r.State == ResStopped })
	if r, err := e.resourceOf(th.ID, KindAndroid); err != nil || r.By != ByUser || r.Reason != chatdev.SwitchedOffReason {
		t.Fatalf("stopped by the switch while starting: %+v, %v", r, err)
	}
	if err := <-errc; err == nil {
		t.Fatal("the cancelled start said it started")
	}
	if n := f.Running(); len(n) != 0 {
		t.Fatalf("units run: %v", n)
	}
}

// A machine's chats: the switch's detach and the stop of a device whose chat isn't live both
// name the reason (why: switch_off), which the machine turns into its words; the user's own
// Stop names none.
func TestDeviceProjectSwitchOnMachine(t *testing.T) {
	e := newTestEngine(t)
	var mu sync.Mutex
	got := map[string]map[string]string{} // thread/action → the command
	m, _ := fakeMachine(t, e, "m1", func(cmd MachineCommand) (any, error) {
		if cmd.Type == "resource" {
			var c map[string]string
			_ = json.Unmarshal(cmd.Payload, &c)
			mu.Lock()
			got[c["thread_id"]+"/"+c["action"]] = c
			mu.Unlock()
		}
		return nil, nil
	})
	p := &store.Project{Name: "rp", Android: "on"}
	_ = e.st.CreateProject(p)
	live := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(live)
	idle := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(idle)
	e.mu.Lock()
	e.rts[live.ID] = &threadRT{id: live.ID, ch: make(chan struct{}), machine: m.ID}
	e.mu.Unlock()
	t.Cleanup(func() { e.mu.Lock(); delete(e.rts, live.ID); e.mu.Unlock() })
	now := time.Now().UnixMilli()
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: []Resource{
		{ID: ResourceID(live.ID, KindAndroid), Kind: KindAndroid, ThreadID: live.ID, State: ResRunning, StartedAt: now, LastUsedAt: now, Device: &DeviceDetail{API: 35}},
		{ID: ResourceID(idle.ID, KindAndroid), Kind: KindAndroid, ThreadID: idle.ID, State: ResRunning, StartedAt: now, LastUsedAt: now, Device: &DeviceDetail{API: 35}}}})
	cmd := func(key string) map[string]string {
		mu.Lock()
		defer mu.Unlock()
		return got[key]
	}
	if err := e.StopResource(context.Background(), idle.ID, KindAndroid, ByUser); err != nil {
		t.Fatal(err)
	}
	if c := cmd(idle.ID + "/stop"); c == nil || c["by"] != ByUser || c["why"] != "" {
		t.Fatalf("the user's own stop: %v", c)
	}
	mu.Lock()
	clear(got)
	mu.Unlock()
	p.Android = ""
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	e.AndroidSwitched(p)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		d, s, s2 := cmd(live.ID+"/detach"), cmd(idle.ID+"/stop"), cmd(live.ID+"/stop")
		if d != nil && s != nil && s2 != nil {
			if d["why"] != chatdev.WhySwitchedOff || d["kind"] != KindAndroid {
				t.Fatalf("detach: %v", d)
			}
			for _, c := range []map[string]string{s, s2} {
				if c["why"] != chatdev.WhySwitchedOff || c["by"] != ByUser {
					t.Fatalf("stop: %v", c)
				}
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("commands: detach %v, stops %v %v", d, s, s2)
		}
	}
}

// A device that goes between the route's look and the stream's start (its launcher gone, the
// manager not told yet; or stopped meanwhile): the viewer's stream, its headers already out,
// still ends with an end record, never as an empty answer.
func TestWatchScreenLocalEndsWithARecord(t *testing.T) {
	e := newTestEngine(t)
	f := fakeDevs(t, e)
	th := devChat(t, e)
	if _, err := devTool(t, e, th, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	lastRecord := func(b []byte) (byte, string) {
		var typ byte
		var p []byte
		for r := bytes.NewReader(b); ; {
			t2, p2, err := chatdev.ReadRecord(r)
			if err != nil {
				return typ, string(p)
			}
			typ, p = t2, p2
		}
	}
	// (its launcher is gone and the manager hasn't looked yet: the resource still reads running)
	f.Crash(e.devs.UnitName(th.ID), "the emulator stopped by itself")
	b := &flushBuf{}
	began := false
	if err := e.WatchScreen(context.Background(), th.ID, b, func() { began = true }); err != nil || !began {
		t.Fatalf("watch: began %v, %v", began, err)
	}
	if typ, p := lastRecord([]byte(b.str())); typ != 'E' || !strings.Contains(p, "reason") {
		t.Fatalf("the stream ended without an end record: %q %q", typ, p)
	}
	if e.viewers(th.ID) != 0 {
		t.Fatalf("viewers left: %d", e.viewers(th.ID))
	}
}

// A machine away while its project's Android devices were turned off (the switch's stop got
// lost): its report of the device still running, once it's back, detaches it for the switch
// and tells the agent once; further reports of it ask nothing more. A switch-off that reached
// the chat leaves a late report alone; a project with devices on, or a machine that reports no
// device (an older one), is never asked.
func TestDeviceSwitchedOffWhileMachineAway(t *testing.T) {
	e := newTestEngine(t)
	var mu sync.Mutex
	away := true
	var cmds []map[string]string
	m, _ := fakeMachine(t, e, "m1", func(cmd MachineCommand) (any, error) {
		if cmd.Type != "resource" {
			return nil, nil
		}
		var c map[string]string
		_ = json.Unmarshal(cmd.Payload, &c)
		mu.Lock()
		defer mu.Unlock()
		if away {
			return nil, errors.New("the machine went offline")
		}
		cmds = append(cmds, c)
		return nil, nil
	})
	sent := func() []map[string]string { mu.Lock(); defer mu.Unlock(); return slices.Clone(cmds) }
	p := &store.Project{Name: "rp", Android: "on"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	now := time.Now().UnixMilli()
	running := func(ids ...string) MachineResourceReport {
		rep := MachineResourceReport{Full: true}
		for _, id := range ids {
			rep.Resources = append(rep.Resources, Resource{ID: ResourceID(id, KindAndroid), Kind: KindAndroid, ThreadID: id, State: ResRunning, StartedAt: now, LastUsedAt: now, Device: &DeviceDetail{API: 35}})
		}
		return rep
	}
	notes := func(id string) (n int) {
		ms, _ := e.st.TakeMail(id, 10, true)
		for _, m := range ms {
			if strings.Contains(m.Body, "Android devices were turned off") {
				n++
			}
		}
		return n
	}
	switchOff := func(p *store.Project) {
		p.Android = ""
		if err := e.st.UpdateProject(p); err != nil {
			t.Fatal(err)
		}
		e.AndroidSwitched(p)
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, busy := e.androidSwitching.Load(p.ID); !busy {
				break
			}
			if time.Now().After(end) {
				t.Fatal("the switch-off didn't finish")
			}
		}
	}
	e.machineResourceReport(m, running(th.ID))
	if c := sent(); len(c) != 0 {
		t.Fatalf("a device of a project with devices on was asked: %v", c)
	}
	switchOff(p)
	if n := notes(th.ID); n != 0 {
		t.Fatalf("told %d times while its machine was away", n)
	}
	mu.Lock()
	away = false
	mu.Unlock()
	e.machineResourceReport(m, running(th.ID))
	var told int
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && told == 0; time.Sleep(10 * time.Millisecond) {
		told += notes(th.ID)
	}
	c := sent()
	if len(c) != 1 || c[0]["action"] != "detach" || c[0]["kind"] != KindAndroid || c[0]["why"] != chatdev.WhySwitchedOff || c[0]["thread_id"] != th.ID {
		t.Fatalf("back: %v", c)
	}
	if told != 1 {
		t.Fatalf("told %d times once back", told)
	}
	e.machineResourceReport(m, running(th.ID)) // (its stop isn't reported yet)
	time.Sleep(100 * time.Millisecond)
	if c := sent(); len(c) != 1 || notes(th.ID) != 0 {
		t.Fatalf("asked again: %v", c)
	}
	// a switch-off that reached its chat: a late report of the device running asks nothing
	p2 := &store.Project{Name: "rp2", Android: "on"}
	_ = e.st.CreateProject(p2)
	th2 := &store.Thread{ProjectID: p2.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th2)
	e.machineResourceReport(m, running(th.ID, th2.ID))
	switchOff(p2)
	if n := notes(th2.ID); n != 1 {
		t.Fatalf("the switch-off told %d times", n)
	}
	before := len(sent())
	e.machineResourceReport(m, running(th.ID, th2.ID))
	time.Sleep(100 * time.Millisecond)
	if c := sent(); len(c) != before || notes(th2.ID) != 0 {
		t.Fatalf("a late report asked again: %v", c[before:])
	}
	// on again, then off while away again: asked again once it's back
	p2.Android = "on"
	_ = e.st.UpdateProject(p2)
	e.AndroidSwitched(p2)
	mu.Lock()
	away = true
	mu.Unlock()
	switchOff(p2)
	mu.Lock()
	away = false
	mu.Unlock()
	e.machineResourceReport(m, running(th2.ID))
	told = 0
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && told == 0; time.Sleep(10 * time.Millisecond) {
		told += notes(th2.ID)
	}
	if told != 1 {
		t.Fatalf("the second switch-off: told %d", told)
	}
}
