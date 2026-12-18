package chatvm_test

import (
	"bufio"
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

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
)

// rig is a manager on fake units and guests, with a built guest image, recording what it
// told: changes, disks gone, transcript notes.
type rig struct {
	m     *chatvm.Manager
	f     *chatvmtest.VMs
	dir   string
	mu    sync.Mutex
	gone  []string
	notes []string
	ctx   context.Context
}

func newRig(t *testing.T, idle time.Duration) *rig {
	t.Helper()
	t.Cleanup(chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierVM}))
	r := &rig{f: chatvmtest.New(), dir: t.TempDir(), ctx: context.Background()}
	exe, _ := os.Executable()
	m, err := chatvm.New(chatvm.Config{Dir: filepath.Join(r.dir, "vm"), Program: exe, Units: r.f, Dial: r.f.Dial,
		IdleAfter: idle, UnservedAfter: idle, MemMB: 4096, CPUs: 2, Machine: "testbox",
		Gone: func(th string) { r.mu.Lock(); r.gone = append(r.gone, th); r.mu.Unlock() },
		Note: func(th, text string) { r.mu.Lock(); r.notes = append(r.notes, th+": "+text); r.mu.Unlock() },
		Build: func(ctx context.Context, _ chatvm.BuildSpec, _ func(string)) error {
			return errors.New("no builds in tests")
		}})
	if err != nil {
		t.Fatal(err)
	}
	r.m = m
	if err := chatvmtest.Image(filepath.Join(r.dir, "vm")); err != nil {
		t.Fatal(err)
	}
	return r
}

// attach serves a chat's docker.sock, as a chat start does.
func (r *rig) attach(t *testing.T, thread string) string {
	t.Helper()
	sock := filepath.Join(r.dir, "sock", thread)
	work := filepath.Join(r.dir, "work", thread)
	for _, d := range []string{sock, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.m.Attach(thread, "p1", sock, work, chatvm.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(sock, "docker.sock")
}

// ping is a Docker call through the chat's socket: its answer's status line and body.
func ping(t *testing.T, sock, path string) (int, string) {
	t.Helper()
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	resp, err := c.Get("http://docker" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (r *rig) state(t *testing.T, thread string) chatvm.Status {
	t.Helper()
	s, ok := r.m.Get(thread)
	if !ok {
		t.Fatalf("no VM of %s", thread)
	}
	return s
}

func (r *rig) disk(thread string) bool {
	_, err := os.Stat(filepath.Join(r.dir, "vm", "chats", thread, "disk.qcow2"))
	return err == nil
}

// The first Docker call starts the chat's VM and goes through to its Docker.
func TestFirstCallStartsVM(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	if _, ok := r.m.Get("t1"); ok { // (no disk yet: nothing to list)
		t.Fatal("listed before any call")
	}
	code, body := ping(t, sock, "/_ping")
	if code != 200 || body != "OK" {
		t.Fatalf("ping: %d %q", code, body)
	}
	s := r.state(t, "t1")
	if s.State != chatvm.Running || s.StartedAt.IsZero() || s.MemLimit != 4096<<20 || s.CPUs != 2 {
		t.Fatalf("after the call: %+v", s)
	}
	if !r.disk("t1") || len(r.f.Started) != 1 || r.f.Started[0] != r.m.UnitName("t1") {
		t.Fatalf("disk %v, units %v", r.disk("t1"), r.f.Started)
	}
	// its start's steps stay, each with its time, while it runs (the first-use card)
	if p := s.Progress; p == nil || len(p.Steps) != 1 || p.Steps[0] != "start" || p.Done != 1 || p.Total != 1 || p.Took["start"] < 0 || len(p.Took) != 1 {
		t.Fatalf("progress once running: %+v", s.Progress)
	}
	if code, _ := ping(t, sock, "/_ping"); code != 200 || len(r.f.Started) != 1 { // (running: no second start)
		t.Fatalf("second call: %d, units %v", code, r.f.Started)
	}
	if err := r.m.Stop(r.ctx, "t1", chatvm.ByUser); err != nil {
		t.Fatal(err)
	}
	if s := r.state(t, "t1"); s.Progress != nil {
		t.Fatalf("progress after a stop: %+v", s.Progress)
	}
}

// The shims' first call: the steps, then "ready".
func TestPrepareCall(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET /_switchboard/prepare HTTP/1.1\r\nHost: docker\r\n\r\n")
	b, _ := io.ReadAll(c)
	if !strings.Contains(string(b), "200 OK") || !strings.HasSuffix(strings.TrimSpace(string(b)), "ready") {
		t.Fatalf("prepare: %q", b)
	}
}

// A machine that can't run VMs: the call says why, in Docker's error shape.
func TestNoCapabilitySaysWhy(t *testing.T) {
	r := newRig(t, time.Hour)
	defer chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierNone, Reason: "no /dev/kvm"})()
	r.m.Recheck()
	sock := r.attach(t, "t1")
	code, body := ping(t, sock, "/_ping")
	if code != 503 || !strings.Contains(body, "no /dev/kvm") || !strings.Contains(body, `"message"`) {
		t.Fatalf("%d %q", code, body)
	}
	if len(r.f.Started) != 0 {
		t.Fatal("started a VM")
	}
}

// §3.8: the user's Stop keeps the disk; Free removes it, only once stopped.
func TestUserStopAndFree(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	ping(t, sock, "/_ping")
	if err := r.m.Free("t1"); !errors.Is(err, chatvm.ErrRunning) {
		t.Fatalf("free while running: %v", err)
	}
	if err := r.m.Stop(r.ctx, "t1", chatvm.ByUser); err != nil {
		t.Fatal(err)
	}
	s := r.state(t, "t1")
	if s.State != chatvm.Stopped || s.By != chatvm.ByUser || s.Reason != "you stopped it" || !r.disk("t1") {
		t.Fatalf("after stop: %+v disk %v", s, r.disk("t1"))
	}
	if len(r.f.Stopped) != 1 {
		t.Fatalf("units stopped: %v", r.f.Stopped)
	}
	if len(r.notes) != 1 || !strings.Contains(r.notes[0], "Docker was stopped: you stopped it") {
		t.Fatalf("notes: %v", r.notes)
	}
	if err := r.m.Free("t1"); err != nil {
		t.Fatal(err)
	}
	if r.disk("t1") || len(r.gone) != 1 {
		t.Fatalf("after free: disk %v gone %v", r.disk("t1"), r.gone)
	}
	// the chat is still attached: its next call starts a fresh VM
	if code, _ := ping(t, sock, "/_ping"); code != 200 || r.state(t, "t1").State != chatvm.Running {
		t.Fatal("no fresh start after free")
	}
}

// §3.8: the idle rule stops a VM nothing used; one with containers running stays.
func TestIdleStop(t *testing.T) {
	r := newRig(t, 50*time.Millisecond)
	sock := r.attach(t, "t1")
	sock2 := r.attach(t, "t2")
	ping(t, sock, "/_ping")
	ping(t, sock2, "/_ping")
	r.f.Containers[r.m.UnitName("t2")] = 1
	time.Sleep(100 * time.Millisecond)
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Stopped || s.By != chatvm.ByIdle || !r.disk("t1") {
		t.Fatalf("idle VM: %+v", s)
	}
	if s := r.state(t, "t2"); s.State != chatvm.Running {
		t.Fatalf("VM with containers: %+v", s)
	}
}

// A served VM with containers stops by the idle rule once its chat's turn ended the rule's
// time ago with no Docker call since; mid-turn, or never told, it runs on.
func TestIdleAfterTurnEnded(t *testing.T) {
	r := newRig(t, 50*time.Millisecond)
	for _, th := range []string{"t1", "t2", "t3"} {
		ping(t, r.attach(t, th), "/_ping")
		r.f.Containers[r.m.UnitName(th)] = 1
	}
	r.m.SetTurn("t1", false)
	r.m.SetTurn("t2", true)
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Running || s.IdleAt.IsZero() {
		t.Fatalf("stopped before the rule's time, or no time given: %+v", s)
	}
	time.Sleep(100 * time.Millisecond)
	r.m.SetTurn("t1", false) // (the runner asking again between turns doesn't restart the clock)
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Stopped || s.By != chatvm.ByIdle || !r.disk("t1") {
		t.Fatalf("turn ended, containers left running: %+v", s)
	}
	for _, th := range []string{"t2", "t3"} {
		if s := r.state(t, th); s.State != chatvm.Running {
			t.Fatalf("%s (mid-turn or not told): %+v", th, s)
		}
	}
}

// §3.8: the chat stops: its VM stops, its disk is kept.
func TestChatStopKeepsDisk(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	ping(t, sock, "/_ping")
	r.m.Detach(r.ctx, "t1", chatvm.ByChat)
	if s := r.state(t, "t1"); s.State != chatvm.Stopped || s.By != chatvm.ByChat || !r.disk("t1") {
		t.Fatalf("%+v", s)
	}
	if _, err := net.Dial("unix", sock); err == nil {
		t.Fatal("the socket still answers")
	}
	if len(r.notes) != 0 { // (the chat's own stop is no news)
		t.Fatalf("notes: %v", r.notes)
	}
}

// §3.8: done, delete, moved away: the VM stops and its disk goes.
func TestForgetFreesAll(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	ping(t, sock, "/_ping")
	if err := r.m.Forget(r.ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.m.Get("t1"); ok || r.disk("t1") || len(r.gone) != 1 {
		t.Fatalf("after forget: disk %v gone %v", r.disk("t1"), r.gone)
	}
	if active, _ := r.f.Active(r.ctx, r.m.UnitName("t1")); active {
		t.Fatal("unit still active")
	}
	if _, err := os.Stat(filepath.Join(r.dir, "vm", "state", "t1.json")); !os.IsNotExist(err) {
		t.Fatal("state file left")
	}
}

// §3.8: the sweep frees what the keep list doesn't hold, units and disks alike, and keeps
// the rest.
func TestSweep(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	ping(t, r.attach(t, "t2"), "/_ping")
	r.m.Stop(r.ctx, "t2", chatvm.ByUser)
	r.f.Run(r.m.UnitName("t9")) // a unit no chat has
	r.f.Run("sb-vm-0a0b0c-t5")  // another server's
	os.MkdirAll(filepath.Join(r.dir, "vm", "chats", "t8"), 0o700)
	freed := r.m.Sweep(r.ctx, func(th string) bool { return th == "t1" })
	if strings.Join(freed, ",") != "t2,t8,t9" {
		t.Fatalf("freed %v", freed)
	}
	if !r.disk("t1") || r.disk("t2") {
		t.Fatal("wrong disks")
	}
	if a, _ := r.f.Active(r.ctx, r.m.UnitName("t9")); a {
		t.Fatal("stray unit runs")
	}
	if a, _ := r.f.Active(r.ctx, "sb-vm-0a0b0c-t5"); !a {
		t.Fatal("another server's unit stopped")
	}
	if s := r.state(t, "t1"); s.State != chatvm.Running {
		t.Fatal("kept VM stopped")
	}
}

// §3.8: an agent restart adopts the VMs still running, and stops units nothing knows.
func TestAdopt(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	r.f.Run(r.m.UnitName("t7"))
	r.f.Run("sb-vm-0a0b0c-t6") // another server's, on the same computer
	exe, _ := os.Executable()
	m2, err := chatvm.New(chatvm.Config{Dir: filepath.Join(r.dir, "vm"), Program: exe, Units: r.f, Dial: r.f.Dial, MemMB: 4096, CPUs: 2})
	if err != nil {
		t.Fatal(err)
	}
	chatvm.AdoptForTests(m2, r.ctx)
	if s, ok := m2.Get("t1"); !ok || s.State != chatvm.Running {
		t.Fatalf("not adopted: %+v", s)
	}
	if a, _ := r.f.Active(r.ctx, r.m.UnitName("t7")); a {
		t.Fatal("unknown unit left running")
	}
	if a, _ := r.f.Active(r.ctx, "sb-vm-0a0b0c-t6"); !a {
		t.Fatal("another server's unit stopped")
	}
	// it answers the adopted VM's chat once the chat's socket is served again
	if code, _ := ping(t, r.attach2(t, m2, "t1"), "/_ping"); code != 200 || len(r.f.Started) != 1 {
		t.Fatalf("adopted VM: %d, starts %v", code, r.f.Started)
	}
}

// A restart reads a stopped VM's stop time back (its disk's day stopped counts from it), not
// its state file's (its start's); one that stopped unseen counts from the restart.
func TestAdoptKeepsTheStopTime(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	if err := r.m.Stop(r.ctx, "t1", chatvm.ByUser); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(r.dir, "vm", "state")
	started, stopped := time.Now().Add(-72*time.Hour), time.Now().Add(-2*time.Hour)
	os.Chtimes(filepath.Join(state, "t1.json"), started, started)
	os.Chtimes(filepath.Join(state, "t1.stopped"), stopped, stopped)
	adopted := func() time.Time {
		exe, _ := os.Executable()
		m, err := chatvm.New(chatvm.Config{Dir: filepath.Join(r.dir, "vm"), Program: exe, Units: r.f, Dial: r.f.Dial, MemMB: 4096, CPUs: 2})
		if err != nil {
			t.Fatal(err)
		}
		chatvm.AdoptForTests(m, r.ctx)
		s, ok := m.Get("t1")
		if !ok || s.State != chatvm.Stopped {
			t.Fatalf("not adopted stopped: %+v", s)
		}
		return s.StoppedAt
	}
	if at := adopted(); at.Sub(stopped).Abs() > time.Second {
		t.Fatalf("stopped at %v, want %v", at, stopped)
	}
	os.Remove(filepath.Join(state, "t1.stopped"))
	if at := adopted(); time.Since(at) > time.Minute {
		t.Fatalf("an unseen stop dated %v: its disk would go early", at)
	}
}

func (r *rig) attach2(t *testing.T, m *chatvm.Manager, thread string) string {
	sock := filepath.Join(r.dir, "sock2", thread)
	os.MkdirAll(sock, 0o700)
	if err := m.Attach(thread, "p1", sock, filepath.Join(r.dir, "work", thread), chatvm.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(sock, "docker.sock")
}

// §3.8: a VM that dies is failed, with the reason and a note; its disk is kept, and the
// next call starts it again.
func TestCrash(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	ping(t, sock, "/_ping")
	r.f.Crash(r.m.UnitName("t1"))
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Failed || s.By != chatvm.ByError || !r.disk("t1") {
		t.Fatalf("%+v", s)
	}
	if len(r.notes) != 1 || !strings.Contains(r.notes[0], "Docker stopped") {
		t.Fatalf("notes %v", r.notes)
	}
	if code, _ := ping(t, sock, "/_ping"); code != 200 {
		t.Fatal("no restart")
	}
}

// A VM that exits while starting: the call fails with the reason; nothing keeps running.
func TestBootFails(t *testing.T) {
	r := newRig(t, time.Hour)
	r.f.FailBoot = true
	sock := r.attach(t, "t1")
	code, body := ping(t, sock, "/_ping")
	if code != 503 || !strings.Contains(body, "exited while starting") {
		t.Fatalf("%d %q", code, body)
	}
	if s := r.state(t, "t1"); s.State != chatvm.Failed {
		t.Fatalf("%+v", s)
	}
	// (the next call, at once, says the same without starting it again: Docker's client retries)
	n := len(r.f.Started)
	if code, body := ping(t, sock, "/_ping"); code != 503 || !strings.Contains(body, "exited while starting") || len(r.f.Started) != n {
		t.Fatalf("again: %d %q, %d starts then %d", code, body, n, len(r.f.Started))
	}
}

// Docker's attach and exec keep the stream after the request: the relay passes both ways.
func TestRelayStream(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET /containers/json HTTP/1.1\r\nHost: docker\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "/containers/json") {
		t.Fatalf("%q", b)
	}
}

// Only a chat with a valid id gets a socket.
func TestBadThread(t *testing.T) {
	r := newRig(t, time.Hour)
	if err := r.m.Attach("../x", "p", t.TempDir(), t.TempDir(), chatvm.Owner{}); err == nil {
		t.Fatal("accepted a bad id")
	}
	if err := r.m.Free("../x"); err == nil {
		t.Fatal("freed a bad id")
	}
}

// §3.8: the chat's container is made again (a new image or runner): its VM keeps running,
// and the new container's socket reaches it.
func TestReleaseKeepsVM(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	r.m.Release("t1")
	if s := r.state(t, "t1"); s.State != chatvm.Running {
		t.Fatalf("%+v", s)
	}
	if code, _ := ping(t, r.attach(t, "t1"), "/_ping"); code != 200 || len(r.f.Started) != 1 {
		t.Fatalf("after re-attach: %d, starts %v", code, r.f.Started)
	}
}

// A chat that still runs as root (its project not handed over yet) gets no Docker: its /work
// is root's. The chat is told why.
func TestAttachRootChat(t *testing.T) {
	r := newRig(t, time.Hour)
	t.Cleanup(chatvm.PretendRootForTests())
	sock := filepath.Join(r.dir, "sock", "t1")
	if err := os.MkdirAll(sock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Attach("t1", "p1", sock, filepath.Join(r.dir, "work"), chatvm.Owner{}); !errors.Is(err, chatvm.ErrRootChat) {
		t.Fatalf("attach: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sock, "docker.sock")); err == nil {
		t.Fatal("a socket for a root chat")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.notes) != 1 || !strings.Contains(r.notes[0], "runs as root") {
		t.Fatalf("notes: %q", r.notes)
	}
}

// Stop while the chat's Docker is still being prepared (the VM image builds) answers at once:
// the start ends, stopped by the user (not failed); the image's build goes on for the others.
func TestStopWhilePreparing(t *testing.T) {
	t.Cleanup(chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierVM}))
	f := chatvmtest.New()
	dir := t.TempDir()
	exe, _ := os.Executable()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	m, err := chatvm.New(chatvm.Config{Dir: filepath.Join(dir, "vm"), Program: exe, Units: f, Dial: f.Dial, IdleAfter: time.Hour, MemMB: 1024, CPUs: 1,
		Build: func(ctx context.Context, _ chatvm.BuildSpec, _ func(string)) error {
			select { // (a build that takes long)
			case <-release:
			case <-ctx.Done():
			}
			return errors.New("not built in tests")
		}})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{f: f, dir: dir, m: m, ctx: context.Background()}
	sock := r.attach(t, "t1")
	go func() { // (the first call: it waits for the start, which the stop ends)
		if c, err := net.Dial("unix", sock); err == nil {
			defer c.Close()
			_, _ = io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: d\r\n\r\n")
			_, _ = io.Copy(io.Discard, c)
		}
	}()
	for end := time.Now().Add(5 * time.Second); ; {
		if s, ok := m.Get("t1"); ok && s.State == chatvm.Preparing {
			break
		}
		if time.Now().After(end) {
			t.Fatal("never preparing")
		}
		time.Sleep(20 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	t0 := time.Now()
	if err := m.Stop(ctx, "t1", chatvm.ByUser); err != nil {
		t.Fatalf("stop: %v after %s", err, time.Since(t0))
	}
	if s, ok := m.Get("t1"); ok && (s.State != chatvm.Stopped || s.By != chatvm.ByUser || s.Progress != nil) { // (no disk yet: not listed)
		t.Fatalf("after the stop: %+v", s)
	}
	if time.Since(t0) > 2*time.Second {
		t.Fatalf("the stop took %s", time.Since(t0))
	}
	if len(f.Started) != 0 {
		t.Fatalf("a unit started: %v", f.Started)
	}
}

// §3.8: a VM no chat serves (its chat's container went without a word, or its restart never
// came back) stops after UnservedAfter, by its chat, even with containers running; one a chat
// serves keeps running while its containers do.
func TestUnattachedStops(t *testing.T) {
	r := newRig(t, 50*time.Millisecond)
	ping(t, r.attach(t, "t1"), "/_ping")
	ping(t, r.attach(t, "t2"), "/_ping")
	r.f.Containers[r.m.UnitName("t1")] = 2
	r.f.Containers[r.m.UnitName("t2")] = 2
	r.m.Release("t1")
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Running || s.IdleAt.IsZero() {
		t.Fatalf("stopped before the rule's time, or no time given: %+v", s)
	}
	time.Sleep(100 * time.Millisecond)
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Stopped || s.By != chatvm.ByChat || !r.disk("t1") {
		t.Fatalf("a VM no chat serves: %+v", s)
	}
	if s := r.state(t, "t2"); s.State != chatvm.Running {
		t.Fatalf("a served VM with containers: %+v", s)
	}
}

// An adopted VM whose chat never comes back stops too (its chat's container died while the
// server was down), and reads its memory from its unit as a started one does.
func TestAdoptedUnattachedStops(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	r.f.Containers[r.m.UnitName("t1")] = 1
	exe, _ := os.Executable()
	m2, err := chatvm.New(chatvm.Config{Dir: filepath.Join(r.dir, "vm"), Program: exe, Units: r.f, Dial: r.f.Dial, MemMB: 4096, CPUs: 2, IdleAfter: time.Hour, UnservedAfter: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	chatvm.AdoptForTests(m2, r.ctx)
	time.Sleep(100 * time.Millisecond)
	chatvm.TickForTests(m2, r.ctx)
	if s, _ := m2.Get("t1"); s.State != chatvm.Stopped || s.By != chatvm.ByChat {
		t.Fatalf("%+v", s)
	}
	if a, _ := r.f.Active(r.ctx, r.m.UnitName("t1")); a {
		t.Fatal("its unit still runs")
	}
}

// A Docker call that comes before the VMs of an earlier run are taken over finds its chat's
// VM running: it isn't stopped and started again (its containers would go with it).
func TestCallBeforeAdopt(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	exe, _ := os.Executable()
	m2, err := chatvm.New(chatvm.Config{Dir: filepath.Join(r.dir, "vm"), Program: exe, Units: r.f, Dial: r.f.Dial, MemMB: 4096, CPUs: 2})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := ping(t, r.attach2(t, m2, "t1"), "/_ping"); code != 200 {
		t.Fatal(code)
	}
	if len(r.f.Started) != 1 || len(r.f.Stopped) != 0 {
		t.Fatalf("starts %v, stops %v", r.f.Started, r.f.Stopped)
	}
}

// systemd not answering (the caller's wait ended, systemctl failed) isn't a VM that died.
func TestActiveErrorIsNotACrash(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	ping(t, sock, "/_ping")
	r.f.SetStatsDelay(r.m.UnitName("t1"), 0)
	r.f.FailStats(r.m.UnitName("t1"), true)
	r.f.FailActive(errors.New("systemctl: context canceled"))
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Running {
		t.Fatalf("%+v", s)
	}
	r.f.FailActive(nil)
	r.f.FailStats(r.m.UnitName("t1"), false)
	chatvm.TickForTests(r.m, r.ctx)
	if s := r.state(t, "t1"); s.State != chatvm.Running || len(r.notes) != 0 {
		t.Fatalf("%+v, notes %v", s, r.notes)
	}
}

// Free disk on a stopped VM whose chat still runs: a Docker call that comes while its folder
// goes waits, then starts on a new disk (never from the folder being removed).
func TestFreeThenCall(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	ping(t, sock, "/_ping")
	if err := r.m.Stop(r.ctx, "t1", chatvm.ByUser); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(2)
		go func() { defer wg.Done(); _ = r.m.Free("t1") }()
		go func() {
			defer wg.Done()
			c, err := net.Dial("unix", sock)
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
			_, _ = http.ReadResponse(bufio.NewReader(c), nil)
		}()
	}
	wg.Wait()
	if s, ok := r.m.Get("t1"); ok && s.State == chatvm.Running && !r.disk("t1") {
		t.Fatalf("runs without its disk: %+v", s)
	}
	if s, ok := r.m.Get("t1"); ok && s.State == chatvm.Stopping {
		t.Fatalf("left stopping: %+v", s)
	}
}

// What a guest writes on its console reaches a reason short and printable.
func TestGuestWords(t *testing.T) {
	got := chatvm.GuestWordsForTests("sb-guest: \x1b[31mboom\x00‮ " + strings.Repeat("x", 5000))
	if strings.ContainsAny(got, "\x1b\x00‮") || len([]rune(got)) > 201 || !strings.HasPrefix(got, "sb-guest: [31mboom") {
		t.Fatalf("%q", got)
	}
}

// A VM's connections to the host's ports are counted per VM: one past its share is refused,
// and a closed one gives its place back.
func TestConnLimiter(t *testing.T) {
	take, give := chatvm.ConnLimiterForTests(2)
	if !take(7) || !take(7) || take(7) {
		t.Fatal("the third of 2")
	}
	if !take(8) {
		t.Fatal("another VM's first")
	}
	give(7)
	if !take(7) || take(7) {
		t.Fatal("after one closed")
	}
}

// A chat whose container went by itself loses its socket at once; its VM stops after that
// unless the chat, started again meanwhile, serves it by then (a late stop never takes the
// socket and the VM a new container was just given).
func TestStopUnserved(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	ping(t, sock, "/_ping")
	r.m.Unserve("t1")
	if _, err := net.Dial("unix", sock); err == nil {
		t.Fatal("the socket still answers")
	}
	sock = r.attach(t, "t1") // (the chat started again before the stop came)
	if err := r.m.StopUnserved(r.ctx, "t1", chatvm.ByChat); err != nil {
		t.Fatal(err)
	}
	if s := r.state(t, "t1"); s.State != chatvm.Running {
		t.Fatalf("a served VM was stopped: %+v", s)
	}
	ping(t, sock, "/_ping")

	r.m.Unserve("t1")
	if err := r.m.StopUnserved(r.ctx, "t1", chatvm.ByChat); err != nil {
		t.Fatal(err)
	}
	if s := r.state(t, "t1"); s.State != chatvm.Stopped || s.By != chatvm.ByChat || !r.disk("t1") {
		t.Fatalf("%+v", s)
	}
}

// A chat attached again while its socket is still served (a new container's start before the
// old one's end was seen) keeps the new socket: the old listener's close removed its file.
func TestReattachKeepsTheSocket(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	sock2 := r.attach(t, "t1")
	if sock != sock2 {
		t.Fatal(sock, sock2)
	}
	if code, body := ping(t, sock, "/_ping"); code != 200 {
		t.Fatalf("after attaching again: %d %s", code, body)
	}
}

// Attaches of one chat that cross (two starts of its container at once) leave the socket of
// the one that came last, served: neither's close removes the other's new file.
func TestAttachesAtOnceKeepTheSocket(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	work := filepath.Join(r.dir, "work", "t1")
	for range 50 {
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := r.m.Attach("t1", "p1", filepath.Dir(sock), work, chatvm.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatalf("after attaches at once: %v", err)
		}
		c.Close()
	}
	if code, body := ping(t, sock, "/_ping"); code != 200 {
		t.Fatalf("after attaches at once: %d %s", code, body)
	}
}

// heldUnits is Units whose Start waits until it is cancelled (in: it got there).
type heldUnits struct {
	*chatvmtest.VMs
	once sync.Once
	in   chan struct{}
}

func (u *heldUnits) Start(ctx context.Context, _ string, _ chatvm.UnitSpec) error {
	u.once.Do(func() { close(u.in) })
	<-ctx.Done()
	return ctx.Err()
}

// A VM stopped while it starts, with the reason told (its project's switch turned off), reads
// stopped for that reason too, not "you stopped it".
func TestStopWhyDuringStart(t *testing.T) {
	r := newRig(t, time.Hour)
	u := &heldUnits{VMs: r.f, in: make(chan struct{})}
	exe, _ := os.Executable()
	dir := filepath.Join(r.dir, "vm2")
	m, err := chatvm.New(chatvm.Config{Dir: dir, Program: exe, Units: u, Dial: r.f.Dial, MemMB: 4096, CPUs: 2,
		Build: func(context.Context, chatvm.BuildSpec, func(string)) error { return errors.New("no builds in tests") }})
	if err != nil {
		t.Fatal(err)
	}
	if err := chatvmtest.Image(dir); err != nil {
		t.Fatal(err)
	}
	sock := r.attach2(t, m, "t1")
	go func() { // (the chat's first call starts its VM, and waits for it)
		if c, err := net.Dial("unix", sock); err == nil {
			defer c.Close()
			_, _ = io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
			_, _ = io.Copy(io.Discard, c)
		}
	}()
	select {
	case <-u.in:
	case <-time.After(10 * time.Second):
		t.Fatal("the VM's start never got to its unit")
	}
	// (the stop's caller gives up at once: the start ends by itself, stopped for that reason)
	gone, cancel := context.WithCancel(r.ctx)
	cancel()
	m.DetachWhy(gone, "t1", chatvm.ByUser, chatvm.SwitchedOffReason)
	var s chatvm.Status
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && s.State != chatvm.Stopped; time.Sleep(10 * time.Millisecond) {
		for _, x := range m.List() {
			if x.Thread == "t1" {
				s = x
			}
		}
	}
	if s.State != chatvm.Stopped || s.By != chatvm.ByUser || s.Reason != chatvm.SwitchedOffReason {
		t.Fatalf("%+v", s)
	}
}
