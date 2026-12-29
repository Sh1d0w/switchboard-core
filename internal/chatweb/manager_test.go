package chatweb

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

type notes struct {
	mu   sync.Mutex
	got  []string
	gone []string
}

func (n *notes) note(t, s string) { n.mu.Lock(); n.got = append(n.got, t+": "+s); n.mu.Unlock() }
func (n *notes) goneF(t string)   { n.mu.Lock(); n.gone = append(n.gone, t); n.mu.Unlock() }
func (n *notes) all() string      { n.mu.Lock(); defer n.mu.Unlock(); return strings.Join(n.got, "\n") }

// newTestManager is a manager on fake units, as a non-root install on systemd 257, with its
// root in place.
func newTestManager(t *testing.T, facts hostFacts) (*Manager, *FakeUnits, *notes) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("runs as a non-root install")
	}
	// (a short folder: the sockets' paths must fit)
	dir, err := os.MkdirTemp("", "web")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := NewFakeUnits()
	n := &notes{}
	m, err := New(Config{Dir: dir, Program: "/usr/bin/swbctl", Units: f, Note: n.note, Gone: n.goneF,
		Facts: func() hostFacts { return facts }})
	if err != nil {
		t.Fatal(err)
	}
	if err := SeedRootForTests(m); err != nil {
		t.Fatal(err)
	}
	return m, f, n
}

var debian13 = hostFacts{systemd: 257}

func TestStartStopFree(t *testing.T) {
	m, f, n := newTestManager(t, debian13)
	ctx := context.Background()
	s, err := m.Start(ctx, "c1", "p1", StartOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if s.State != Running || s.Width != DefaultWidth || s.Height != DefaultHeight || s.Project != "p1" || s.Version == "" {
		t.Fatalf("%+v", s)
	}
	// the unit: the root, its spec, the chat's folders and nothing else of the host's
	us := f.Started()[0]
	if us.Root != m.rootDir() || us.Argv[0] != viewProg || len(us.Binds) != 4 || len(us.ROBinds) != 3 {
		t.Fatalf("%+v", us)
	}
	var spec LaunchSpec
	b, err := os.ReadFile(m.specPath(m.UnitName("c1")))
	if err != nil || json.Unmarshal(b, &spec) != nil {
		t.Fatal(err)
	}
	if spec.Mode != "user" || !spec.PIDsUnit || spec.OwnPIDs || spec.Chrome != Pins().Chrome.Version || spec.check() != nil {
		t.Errorf("spec %+v", spec)
	}
	for _, sub := range []string{"profile", "cache", "share/downloads", "share/uploads", "run"} {
		if fi, err := os.Stat(filepath.Join(m.chatDir("c1"), sub)); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", sub, fi, err)
		}
	}
	// the same start again: the same browser
	if s2, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil || s2.StartedAt != s.StartedAt {
		t.Errorf("%+v %v", s2, err)
	}
	if _, err := m.Start(ctx, "c1", "", StartOpts{Width: 390, Height: 844}); err != ErrOther {
		t.Errorf("another viewport: %v", err)
	}
	// the chat's socket reaches Chrome's (the fake's echoes)
	sock := t.TempDir()
	if err := m.Attach("c1", "p1", sock, Owner{}); err != nil {
		t.Fatal(err)
	}
	c, err := sidecar.DialUnix(ctx, filepath.Join(sock, cdpSock))
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(c, "hello")
	buf := make([]byte, 5)
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("relay: %q %v", buf, err)
	}
	c.Close()
	if err := m.Free("c1"); err != ErrRunning {
		t.Errorf("free while running: %v", err)
	}
	if err := m.Stop(ctx, "c1", ByUser); err != nil {
		t.Fatal(err)
	}
	if s, _ := m.Get("c1"); s.State != Stopped || s.By != ByUser || s.Reason != "you stopped it" {
		t.Errorf("%+v", s)
	}
	if !strings.Contains(n.all(), "c1: The browser was stopped: you stopped it") {
		t.Errorf("notes: %s", n.all())
	}
	// stopped by the user: a debugging request is answered why, and starts nothing
	if got := ask(t, filepath.Join(sock, cdpSock), versionReq, -1); !strings.Contains(got, " 503 ") {
		t.Errorf("a stopped browser's socket answered %q", got)
	}
	m.Release("c1")
	if err := m.Free("c1"); err != nil {
		t.Fatal(err)
	}
	// (its shared folder stays, emptied: the chat's container has it bound at /sb/browser)
	if ents, err := os.ReadDir(m.chatDir("c1")); err != nil || len(ents) != 1 || ents[0].Name() != "share" {
		t.Errorf("its folder after Free: %v %v", ents, err)
	}
	if ents, _ := os.ReadDir(filepath.Join(m.chatDir("c1"), "share")); len(ents) != 0 {
		t.Errorf("its shared folder wasn't emptied: %v", ents)
	}
	if _, err := os.Stat(m.specPath(m.UnitName("c1"))); !os.IsNotExist(err) {
		t.Error("its spec stayed")
	}
	if len(n.gone) != 1 {
		t.Errorf("gone: %v", n.gone)
	}
}

func TestStartFailsWithTheLaunchersReason(t *testing.T) {
	m, f, _ := newTestManager(t, debian13)
	f.FailStart = "Chrome's sandbox isn't active here (PID namespaces: No): the browser wasn't started"
	_, err := m.Start(context.Background(), "c1", "", StartOpts{})
	const said = "Chrome's sandbox isn't active here" // (the launcher's phrase: the unit's tail isn't passed on)
	if err == nil || err.Error() != said {
		t.Fatalf("%v", err)
	}
	if s, _ := m.Get("c1"); s.State != Failed || s.By != ByError || s.Reason != said {
		t.Errorf("%+v", s)
	}
	if ok, _ := f.Active(context.Background(), m.UnitName("c1")); ok {
		t.Error("the failed unit stayed")
	}
}

func TestCrashIsSeenOnTheTick(t *testing.T) {
	m, f, n := newTestManager(t, debian13)
	if _, err := m.Start(context.Background(), "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	f.Crash(m.UnitName("c1"), "Chrome ran out of the browser's memory")
	m.TickForTests()
	if s, _ := m.Get("c1"); s.State != Failed || s.Reason != "Chrome ran out of the browser's memory" {
		t.Errorf("%+v", s)
	}
	if !strings.Contains(n.all(), FailedNote+"Chrome ran out") {
		t.Errorf("notes: %s", n.all())
	}
}

// A tick that saw a browser's unit gone acts on that run only: one stopped and started again
// meanwhile keeps its new unit and its network.
func TestTickLeavesANewerRunAlone(t *testing.T) {
	m, f, _ := newTestManager(t, debian13)
	ctx := context.Background()
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	d := m.webs["c1"]
	seen := d.gen
	m.mu.Unlock()
	if err := m.Stop(ctx, "c1", ByUser); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.chatDir("c1"), "cache")); !os.IsNotExist(err) {
		t.Error("a stop kept the cache folder (Chrome's crash dumps)")
	}
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	m.ended(ctx, d, seen) // (the tick's late word about the first run)
	if s, _ := m.Get("c1"); s.State != Running {
		t.Fatalf("the newer run: %+v", s)
	}
	if ok, _ := f.Active(ctx, m.UnitName("c1")); !ok {
		t.Fatal("the newer run's unit was stopped")
	}
	// (and its own end is still seen)
	f.Crash(m.UnitName("c1"), "Chrome stopped by itself: its log")
	m.TickForTests()
	if s, _ := m.Get("c1"); s.State != Failed || s.Reason != "Chrome stopped by itself" {
		t.Fatalf("%+v", s)
	}
}

// The root goes only while no browser runs or starts, and then at once.
func TestRemoveRoot(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	ctx := context.Background()
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveRoot(); err != ErrRunning || !m.RootReady() {
		t.Fatalf("with a browser running: %v, root ready %v", err, m.RootReady())
	}
	if err := m.Stop(ctx, "c1", ByUser); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveRoot(); err != nil || m.RootReady() {
		t.Fatalf("%v, root ready %v", err, m.RootReady())
	}
	if ents, _ := os.ReadDir(m.imagesDir()); len(ents) != 0 {
		t.Errorf("left behind: %v", ents)
	}
	if err := m.RemoveRoot(); err != nil {
		t.Errorf("no root to remove: %v", err)
	}
}

func TestDiskCap(t *testing.T) {
	m, _, n := newTestManager(t, debian13)
	m.cfg.DiskCap = 64 << 10
	var mu sync.Mutex
	var last Status
	m.cfg.Changed = func(s Status) { mu.Lock(); last = s; mu.Unlock() }
	ctx := context.Background()
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), 256<<10)
	if err := os.WriteFile(filepath.Join(m.chatDir("c1"), "share", "downloads", "big.bin"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	m.TickForTests()
	s, _ := m.Get("c1")
	if s.State != Failed || s.By != ByDisk || !strings.Contains(s.Reason, "passed its") || s.DiskOwn < 256<<10 {
		t.Fatalf("%+v", s)
	}
	if !strings.Contains(n.all(), FailedNote) {
		t.Errorf("notes: %s", n.all())
	}
	// (a change says its disk, as Get does: the apps' row doesn't read an empty disk between readings)
	mu.Lock()
	if last.State != Failed || last.DiskOwn < 256<<10 {
		t.Errorf("the change: %+v", last)
	}
	mu.Unlock()
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err == nil || !strings.Contains(err.Error(), "start it fresh") {
		t.Errorf("a start over the cap: %v", err)
	}
	// fresh: the profile and the shared folder go
	if _, err := m.Start(ctx, "c1", "", StartOpts{Fresh: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.chatDir("c1"), "share", "downloads", "big.bin")); !os.IsNotExist(err) {
		t.Error("fresh kept the download")
	}
	// a link the unit left where a folder goes is never followed
	if err := m.Stop(ctx, "c1", ByAgent); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(m.chatDir("c1"), "cache"))
	if err := os.Symlink(t.TempDir(), filepath.Join(m.chatDir("c1"), "cache")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err == nil || !strings.Contains(err.Error(), "isn't a folder") {
		t.Errorf("a link for a folder: %v", err)
	}
}

func TestAdoptAndSweep(t *testing.T) {
	m, f, _ := newTestManager(t, debian13)
	ctx := context.Background()
	for _, c := range []string{"c1", "c2"} {
		if _, err := m.Start(ctx, c, "p", StartOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	// a unit of this manager's that no chat here has: stopped on adopt
	ghost := m.UnitName("ghost")
	os.MkdirAll(filepath.Join(m.chatDir("ghost"), "run"), 0o700)
	if err := f.Start(ctx, ghost, UnitSpec{Binds: [][2]string{{filepath.Join(m.chatDir("ghost"), "run"), viewRun}}}); err != nil {
		t.Fatal(err)
	}
	n2 := &notes{}
	m2, err := New(Config{Dir: m.cfg.Dir, Program: "/usr/bin/swbctl", Units: f, Note: n2.note, Facts: func() hostFacts { return debian13 }})
	if err != nil {
		t.Fatal(err)
	}
	m2.adopt(ctx)
	for _, c := range []string{"c1", "c2"} {
		if s, _ := m2.Get(c); s.State != Running || s.Project != "p" {
			t.Errorf("%s: %+v", c, s)
		}
	}
	// each browser that ran on is said, once (its agent's connections went with the old process)
	if got := n2.all(); strings.Count(got, RestartedNote) != 2 || !strings.Contains(got, "c1: "+RestartedNote) || strings.Contains(got, "ghost") {
		t.Errorf("notes: %q", got)
	}
	if ok, _ := f.Active(ctx, ghost); ok {
		t.Error("the ghost unit runs on")
	}
	freed := m2.Sweep(ctx, func(t string) bool { return t == "c1" })
	if strings.Join(freed, ",") != "c2,ghost" {
		t.Errorf("freed %v", freed)
	}
	if ok, _ := f.Active(ctx, m2.UnitName("c2")); ok {
		t.Error("c2's unit runs on")
	}
	if _, err := os.Stat(m2.chatDir("c2")); !os.IsNotExist(err) {
		t.Error("c2's files stayed")
	}
	if s, _ := m2.Get("c1"); s.State != Running {
		t.Errorf("c1: %+v", s)
	}
	if n := StopUnitsOf(ctx, m2.cfg.Dir, f); n != 1 {
		t.Errorf("stopped %d", n)
	}
}

func TestChainUnit(t *testing.T) {
	m, f, _ := newTestManager(t, hostFacts{systemd: 255})
	if _, err := m.Start(context.Background(), "c1", "", StartOpts{Width: 390, Height: 844}); err != nil {
		t.Fatal(err)
	}
	us := f.Started()[0]
	path := m.specPath(m.UnitName("c1"))
	if us.Root != "" || len(us.Binds) != 0 || us.Argv[0] != "/usr/bin/swbctl" || us.Argv[3] != path {
		t.Fatalf("%+v", us)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	spec, err := readSpec(path)
	if err != nil || spec.Mode != "chain" || spec.Root != m.rootDir() || spec.Chat != m.chatDir("c1") || spec.UID != chainUID || spec.Width != 390 {
		t.Errorf("%+v %v", spec, err)
	}
}

func TestCapabilityRefuses(t *testing.T) {
	m, _, _ := newTestManager(t, hostFacts{systemd: 255, restricted: true})
	c := m.Capability()
	if c.Runs || c.Fix != FixAppArmor {
		t.Fatalf("%+v", c)
	}
	if _, err := m.Start(context.Background(), "c1", "", StartOpts{}); err == nil || !strings.Contains(err.Error(), "AppArmor") {
		t.Errorf("%v", err)
	}
	if _, err := m.Start(context.Background(), "../x", "", StartOpts{}); err == nil {
		t.Error("a bad chat id taken")
	}
}

func TestLimit(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	ctx := context.Background()
	if _, err := m.Start(ctx, "c1", "", StartOpts{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, "c2", "", StartOpts{Limit: 1}); err == nil || !strings.Contains(err.Error(), "c1") {
		t.Errorf("%v", err)
	}
}

// chromeZip is a stand-in for Chrome for Testing's zip: one chrome-linux64 folder.
func chromeZip(t *testing.T) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	h := &zip.FileHeader{Name: "chrome-linux64/chrome", Method: zip.Deflate}
	h.SetMode(0o4755) // (a setuid bit in the archive is never kept)
	w, _ := z.CreateHeader(h)
	io.WriteString(w, "#!/bin/sh\n")
	w, _ = z.Create("chrome-linux64/locales/en-US.pak")
	io.WriteString(w, "pak")
	z.Close()
	return b.Bytes()
}

// fakeTree builds what Docker's build gives: the root's tree.
func fakeTree(extra func(root string) error) func(context.Context, BuildSpec, func(string)) error {
	return func(ctx context.Context, s BuildSpec, progress func(string)) error {
		if _, err := os.Stat(filepath.Join(s.Context, "Dockerfile")); err != nil {
			return err
		}
		progress("#5 DONE 0.1s")
		for _, d := range []string{"opt/chrome", "usr/bin", "sb/profile", "etc/opt/chrome_for_testing/policies/managed", "etc/fonts/conf.d", "bin"} {
			if err := os.MkdirAll(filepath.Join(s.Out, d), 0o755); err != nil {
				return err
			}
		}
		for f, body := range map[string]string{"etc/sb-browser-root": rootMarkerText, "sb/spec.json": "", "sb/swbctl": "", "usr/bin/env": "env",
			"etc/opt/chrome_for_testing/policies/managed/switchboard.json": "{}", "etc/fonts/conf.d/61-switchboard-system-ui.conf": "<x/>",
			"bin/su": "su", "etc/world": "w"} {
			if err := os.WriteFile(filepath.Join(s.Out, f), []byte(body), 0o644); err != nil {
				return err
			}
		}
		os.Chmod(filepath.Join(s.Out, "bin/su"), 0o4755|os.ModeSetuid)
		os.Chmod(filepath.Join(s.Out, "etc/world"), 0o666)
		os.Symlink("usr/bin", filepath.Join(s.Out, "sbin"))
		if extra != nil {
			return extra(s.Out)
		}
		return nil
	}
}

func servePin(t *testing.T, body []byte) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "chrome.zip", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(body)
	oldPin, oldAllowed := chromePin, allowedURL
	chromePin = func() (Archive, bool) {
		return Archive{URL: srv.URL + "/chrome-linux64.zip", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}, true
	}
	allowedURL = func(u string) bool { return strings.HasPrefix(u, srv.URL+"/") }
	t.Cleanup(func() { chromePin, allowedURL = oldPin, oldAllowed })
}

func TestBuildRoot(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	os.RemoveAll(m.imageDir())
	servePin(t, chromeZip(t))
	m.cfg.Build = fakeTree(nil)
	if err := m.Prepare(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !m.RootReady() {
		t.Fatal("not ready")
	}
	root := m.rootDir()
	for f, want := range map[string]os.FileMode{"opt/chrome/chrome": 0o755, "bin/su": 0o755, "etc/world": 0o644, "opt/chrome/locales/en-US.pak": 0o644} {
		fi, err := os.Lstat(filepath.Join(root, f))
		if err != nil {
			t.Errorf("%s: %v", f, err)
		} else if fi.Mode() != want {
			t.Errorf("%s: %v, want %v", f, fi.Mode(), want)
		}
	}
	if l, err := os.Readlink(filepath.Join(root, "sbin")); err != nil || l != "usr/bin" {
		t.Errorf("a link inside the root: %q %v", l, err)
	}
	ents, _ := os.ReadDir(m.imagesDir())
	if len(ents) != 1 || ents[0].Name() != ImageID {
		t.Errorf("images: %v", ents)
	}
}

func TestBuildRefusesADevice(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	os.RemoveAll(m.imageDir())
	servePin(t, chromeZip(t))
	m.cfg.Build = fakeTree(func(root string) error { return syscall.Mkfifo(filepath.Join(root, "etc/pipe"), 0o644) })
	err := m.Prepare(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "/etc/pipe, not a file") || m.RootReady() {
		t.Fatalf("%v", err)
	}
}

func TestBuildRefusesAnotherChrome(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	os.RemoveAll(m.imageDir())
	servePin(t, chromeZip(t))
	pin, _ := chromePin()
	pin.SHA256 = strings.Repeat("0", 64)
	chromePin = func() (Archive, bool) { return pin, true }
	m.cfg.Build = fakeTree(nil)
	if err := m.Prepare(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "Chrome's download") {
		t.Fatalf("%v", err)
	}
}

// (the browser's own net folder isn't the unit's to write: the egress socket is the manager's)
func TestEgressSocket(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	m.cfg.Egress = func(string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "egress") })
	}
	if _, err := m.Start(context.Background(), "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.chatDir("c1"), "net", egressSock)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	c := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return sidecar.DialUnix(ctx, path)
	}}}
	resp, err := c.Get("http://x/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "egress" {
		t.Errorf("%q", b)
	}
	m.Stop(context.Background(), "c1", ByAgent)
	if _, err := c.Get("http://x/"); err == nil {
		t.Error("a stopped browser's egress answered")
	}
}

// A stop of Switchboard leaves a chat's cdp.sock where it is, refusing: the runner's relay
// makes a new connection wait for the next process to take it (runner/sockrelay.ts), where a
// socket that's gone says the chat no longer has a browser, as after a Release.
func TestStopKeepsTheSocket(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	dir := t.TempDir()
	sock := filepath.Join(dir, cdpSock)
	if err := m.Attach("c1", "p1", dir, Owner{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	cancel()
	<-done
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("the socket went with the stop: %v", err)
	}
	if c, err := sidecar.DialUnix(context.Background(), sock); err == nil || !errors.Is(err, syscall.ECONNREFUSED) {
		if c != nil {
			c.Close()
		}
		t.Fatalf("the socket of a stopped Switchboard: %v (want a refusal)", err)
	}
	// the next process takes it again; switched off, it goes
	m2, _, _ := newTestManager(t, debian13)
	if err := m2.Attach("c1", "p1", dir, Owner{}); err != nil {
		t.Fatal(err)
	}
	if !m2.Serves("c1") {
		t.Fatal("not served after the attach")
	}
	m2.Release("c1")
	if _, err := os.Lstat(sock); !os.IsNotExist(err) || m2.Serves("c1") {
		t.Fatalf("the socket after a release: %v", err)
	}
}

// Start answers once the server was told that the browser runs: told later, a stop right
// after could be overtaken by it.
func TestStartAnswersAfterItsChange(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	var mu sync.Mutex
	var told []string
	m.cfg.Changed = func(s Status) {
		if s.State == Running {
			time.Sleep(50 * time.Millisecond) // (a slow listener)
		}
		mu.Lock()
		told = append(told, s.State)
		mu.Unlock()
	}
	if _, err := m.Start(context.Background(), "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(told) == 0 || told[len(told)-1] != Running {
		t.Fatalf("told when Start answered: %v", told)
	}
}
