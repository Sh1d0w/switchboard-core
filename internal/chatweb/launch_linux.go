package chatweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The launcher (`swbctl browser launch <spec>`) is the main process of a browser's unit, in
// the unit's own root and empty network namespace. It serves the proxy Chrome's requests go
// through, the debugging socket the chat reaches Chrome by and its control socket, starts
// Chrome, refuses to go on unless Chrome's sandbox is active (the start gate), and stops it by
// its own clock when nobody uses it or the machine agent went away.

// LaunchSpec is what the manager hands the launcher (/sb/spec.json in the unit).
type LaunchSpec struct {
	Mode string `json:"mode"` // system | user | chain (units.go)
	// OwnPIDs: Chrome in a user and pid namespace of its own (systemd before 257; the chain)
	OwnPIDs bool `json:"own_pids"`
	// PIDsUnit: the launcher is pid 1 of the unit's own pid namespace (PrivatePIDs=yes)
	PIDsUnit bool   `json:"pids_unit"`
	Chrome   string `json:"chrome"` // the pinned version (the profile's downgrade check)
	Width    int    `json:"width"`  // the viewport
	Height   int    `json:"height"`
	WebGL    bool   `json:"webgl,omitempty"` // software WebGL (the project's switch, D15)
	IdleS    int    `json:"idle_s"`          // stop after this long without CDP use (0: never)
	AgentS   int    `json:"agent_gone_s"`    // stop after this long without the machine agent on ctl.sock
	StartS   int    `json:"start_s"`         // give up Chrome's start (and its gate) after this long
	// Chain only (host paths, read before the launcher moves into the root): the root and the
	// chat's folder; UID is Chrome's user inside (Chrome refuses uid 0)
	Root string `json:"root,omitempty"`
	Chat string `json:"chat,omitempty"`
	UID  int    `json:"uid,omitempty"`
}

func (s LaunchSpec) check() error {
	switch s.Mode {
	case "system", "user":
	case "chain":
		if !filepath.IsAbs(s.Root) || !filepath.IsAbs(s.Chat) || s.UID <= 0 {
			return errors.New("launch: a chain needs the root, the chat's folder and a user")
		}
	default:
		return fmt.Errorf("launch: mode %q", s.Mode)
	}
	if !versionRe.MatchString(s.Chrome) {
		return errors.New("launch: no Chrome version")
	}
	if s.Width < minSide || s.Width > maxSide || s.Height < minSide || s.Height > maxSide {
		return fmt.Errorf("launch: a viewport of %d × %d", s.Width, s.Height)
	}
	return nil
}

// launchState is what the launcher says about its browser (ctl.sock status, state.json).
type launchState struct {
	State     string `json:"state"` // starting | running | stopping | stopped | failed
	Reason    string `json:"reason,omitempty"`
	By        string `json:"by,omitempty"`
	StartedAt int64  `json:"started_at"`
	StartMs   int64  `json:"start_ms,omitempty"`
	LastUse   int64  `json:"last_use,omitempty"` // ms since the epoch: CDP use
	Version   string `json:"version,omitempty"`  // Chrome's, as it says
	// Note is one line for the chat (the profile was reset, …)
	Note string `json:"note,omitempty"`
}

type launcher struct {
	spec    LaunchSpec
	mu      sync.Mutex
	st      launchState
	chrome  *exec.Cmd
	exited  chan struct{}
	lastUse atomic.Int64 // unix ms
	lastAgt atomic.Int64 // unix ms: the machine agent was last on ctl.sock
	stopReq chan stopReq
	// stopping is closed by the first stop asked for (a start under way gives up)
	stopping chan struct{}
	stopOnce sync.Once
	lns      []io.Closer
	conns    atomic.Int32
	// open: the start gate passed. The debugging socket relays nothing before, and the proxy
	// takes no request anywhere (target).
	open atomic.Bool
	// gateWant is the address the gate's probe page asks the proxy for; gateSeen: it did
	gateMu   sync.Mutex
	gateWant string
	gateSeen bool
	// reaper: where the launcher is pid 1, the ends of the processes Chrome leaves behind
	reaper *reaper
	// view: what viewers see of the browser (view.go), made before open is set
	view *browserView
}

type stopReq struct{ by, reason string }

// maxCDPConns bounds the debugging socket's connections at once.
const maxCDPConns = 64

// Launch runs a browser from its spec file until it stops.
func Launch(specPath string) error {
	if os.Getenv(procViewEnv) != "" { // (the start gate's probe: proc_linux.go)
		return procView()
	}
	s, err := readSpec(specPath)
	if err != nil {
		return err
	}
	if s.Mode == "chain" {
		if os.Getenv(chainEnv) == "" {
			return enterChain(specPath)
		}
		if err := setUpChain(s); err != nil {
			return writeFailed(filepath.Join(s.Chat, "run"), "the browser's walls couldn't be built", err)
		}
	}
	l := &launcher{spec: s, exited: make(chan struct{}), stopReq: make(chan stopReq, 4), stopping: make(chan struct{}), reaper: newReaper()}
	if !l.mapsChrome() {
		if err := notDumpable(); err != nil {
			return err
		}
	}
	now := time.Now().UnixMilli()
	l.st = launchState{State: "starting", StartedAt: now}
	l.lastUse.Store(now)
	l.lastAgt.Store(now)
	if os.Getpid() == 1 {
		stop := make(chan struct{})
		defer close(stop)
		go l.reaper.run(stop)
	}
	err = l.main()
	l.closeListeners()
	return err
}

// notDumpable: every browser's unit is the same user, and a dumpable process of it is one
// whose /proc/<pid>/root, memory and descriptors another process of that user may open
// (spike S2).
func notDumpable() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }

// mapsChrome: this launcher, as a plain user, writes the user mapping of the namespace it
// starts Chrome in (a unit without process ids of its own: systemd before 257). The kernel
// gives a non-dumpable process's /proc files to root, its forked child's uid_map included,
// and the write is then refused: there the launcher becomes non-dumpable once Chrome has
// started. (The chain's launcher is root of its own user namespace, which owns those files.)
func (l *launcher) mapsChrome() bool { return l.spec.OwnPIDs && l.spec.Mode != "chain" }

func readSpec(path string) (LaunchSpec, error) {
	var s LaunchSpec
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	if err := json.NewDecoder(io64k(f)).Decode(&s); err != nil {
		return s, err
	}
	if s.StartS <= 0 {
		s.StartS = 60
	}
	return s, s.check()
}

// writeFailed leaves a failure's word in run/state.json where the launcher couldn't start.
func writeFailed(run, reason string, err error) error {
	st := launchState{State: "failed", By: ByError, Reason: reason, StartedAt: time.Now().UnixMilli()}
	if b, jerr := json.Marshal(st); jerr == nil {
		_ = writeFileAtomic(filepath.Join(run, stateFile), b, 0o600)
	}
	return fmt.Errorf("%s: %w", reason, err)
}

func (l *launcher) set(f func(*launchState)) {
	l.mu.Lock()
	f(&l.st)
	st := l.st
	l.mu.Unlock()
	if b, err := json.Marshal(st); err == nil {
		_ = writeFileAtomic(filepath.Join(viewRun, stateFile), b, 0o600)
	}
}

func (l *launcher) state() launchState {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.st
	s.LastUse = l.lastUse.Load()
	return s
}

func (l *launcher) closeListeners() {
	for _, c := range l.lns {
		_ = c.Close()
	}
}

func (l *launcher) fail(reason string, err error) error {
	l.set(func(s *launchState) { s.State, s.Reason, s.By = "failed", clip(reason, 400), ByError })
	if l.view != nil {
		l.view.end(ByError, "")
	}
	if err != nil {
		return fmt.Errorf("%s: %w", reason, err)
	}
	return errors.New(reason)
}

func (l *launcher) main() error {
	for _, f := range []string{ctlSock, cdpSock, stateFile} {
		_ = os.Remove(filepath.Join(viewRun, f))
	}
	if why := l.walls(); why != "" {
		return l.fail("the browser's unit isn't walled in: "+why, nil)
	}
	if note := resetIfNewer(viewProfile, l.spec.Chrome); note != "" {
		l.set(func(s *launchState) { s.Note = note })
	}
	emptyDir(viewCache) // (a crash's dumps from last time hold page memory)
	if err := l.listen(); err != nil {
		return l.fail("the browser's sockets couldn't be set up", err)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		l.requestStop(ByMachine, "")
	}()
	start := time.Now()
	if err := l.startChrome(); err != nil {
		return l.fail("Chrome didn't start", err)
	}
	if l.mapsChrome() {
		if err := notDumpable(); err != nil {
			l.endChrome()
			return l.fail("the browser's launcher couldn't be closed to others", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(l.spec.StartS)*time.Second)
	go func() { // (a stop asked for meanwhile ends the wait)
		select {
		case <-l.stopping:
			cancel()
		case <-ctx.Done():
		}
	}()
	version, err := l.gate(ctx)
	cancel()
	if err != nil {
		l.endChrome()
		emptyDir(viewCache)
		if r, ok := l.stopRequested(); ok { // (stopped while starting: not a failure)
			l.set(func(s *launchState) { s.State, s.By, s.Reason = "stopped", r.by, r.reason })
			return nil
		}
		return l.fail(err.Error(), nil)
	}
	// (what viewers see: the launcher's own session to Chrome, for as long as it runs)
	l.view = newBrowserView(version, l.spec.Width, l.spec.Height)
	vctx, vcancel := context.WithCancel(context.Background())
	defer vcancel()
	go l.view.run(vctx, cdpAddr)
	l.open.Store(true)
	l.set(func(s *launchState) {
		s.State, s.Version, s.StartMs = "running", version, time.Since(start).Milliseconds()
	})
	return l.serve()
}

// walls checks what the unit's spec promises, from inside ("": all there): this root is the
// image's (not the host's, as a unit whose RootDirectory= didn't apply would see), where the
// unit or the chain gives the launcher a pid namespace it is pid 1 there, and no other unit's
// processes are in Chrome's sight (procCheck).
func (l *launcher) walls() string {
	b, err := os.ReadFile(rootMarker)
	if err != nil || string(b) != rootMarkerText {
		return "its root isn't the browser's"
	}
	if (l.spec.PIDsUnit || l.spec.Mode == "chain") && os.Getpid() != 1 {
		return "it has no process ids of its own"
	}
	if err := l.procCheck(); err != nil {
		return "other processes are in its sight (" + clip(err.Error(), 200) + ")"
	}
	return ""
}

// resetIfNewer empties the profile when a newer Chrome than this one last wrote it (its
// "Last Version" file): Chrome can't read a newer one's profile and may damage it. A
// one-line note says so ("": nothing done).
func resetIfNewer(profile, chrome string) string {
	b, err := os.ReadFile(filepath.Join(profile, "Last Version"))
	if err != nil {
		return ""
	}
	last := strings.TrimSpace(string(clipBytes(b, 64)))
	if !olderVersion(chrome, last) {
		return ""
	}
	emptyDir(profile)
	return fmt.Sprintf("The browser's profile was made by a newer Chrome (%s) than this machine's (%s) and was reset: its sign-ins and site data are gone.", last, chrome)
}

func clipBytes(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

// emptyDir removes what a folder holds, keeping the folder (a mount point in the unit).
func emptyDir(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

func (l *launcher) listen() error {
	px, err := net.Listen("tcp", proxyAddr)
	if err != nil {
		return err
	}
	l.lns = append(l.lns, px)
	egress := filepath.Join(viewNet, egressSock)
	proxy := sidecar.NewProxy(l.target, func(ctx context.Context) (net.Conn, error) { return sidecar.DialUnix(ctx, egress) })
	proxy.Local = loopRoute{sock: filepath.Join(viewNet, loopSock)}
	go proxy.Serve(px)
	for _, s := range []struct {
		name  string
		serve func(net.Listener)
	}{{cdpSock, l.serveCDP}, {ctlSock, l.serveCtl}} {
		path := filepath.Join(viewRun, s.name)
		ln, err := sidecar.ListenUnix(path)
		if err != nil {
			return err
		}
		l.lns = append(l.lns, ln)
		if err := os.Chmod(path, 0o600); err != nil {
			return err
		}
		go s.serve(ln)
	}
	return nil
}

// target is the proxy's Target (proxyTarget) once the start gate has passed. Before, nothing
// goes anywhere: the gate's probe is only noted (proxyInEffect).
func (l *launcher) target(hostport string) (string, string, error) {
	if !l.open.Load() {
		l.gateMu.Lock()
		if l.gateWant != "" && hostport == l.gateWant {
			l.gateSeen = true
		}
		l.gateMu.Unlock()
		return "", "", errors.New("the browser hasn't started yet")
	}
	return proxyTarget(hostport)
}

// serveCDP relays the debugging socket to Chrome's port; what the chat sends counts as use.
// Nothing is relayed before the start gate has passed: until then Chrome's sandbox isn't
// known to be active, and a client could put its own page where the gate reads Chrome's.
func (l *launcher) serveCDP(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		if !l.open.Load() {
			c.Close()
			continue
		}
		if l.conns.Add(1) > maxCDPConns {
			l.conns.Add(-1)
			c.Close()
			continue
		}
		go func() {
			defer l.conns.Add(-1)
			defer c.Close()
			up, err := net.DialTimeout("tcp", cdpAddr, 5*time.Second)
			if err != nil {
				return
			}
			defer up.Close()
			l.relayAgent(c, up)
		}()
	}
}

// relayAgent relays one of the chat's debugging connections to Chrome's port, read beside the
// relay for the action log and the page to show (agent.go). Only what the agent really sends
// counts as use: a request, a data message (a command); not a ping, not a viewer watching.
func (l *launcher) relayAgent(c, up net.Conn) {
	use := &every{d: time.Second}
	touch := func() { use.do(func() { l.lastUse.Store(time.Now().UnixMilli()) }) }
	ac := l.view.newAgentConn()
	defer ac.close()
	fromAgent, fromChrome := ac.taps(touch)
	// (take control: the agent's commands on the page under control are answered by the
	// launcher, between Chrome's messages: control.go)
	ac.out = &wsOut{w: c, tap: fromChrome}
	fromAgent.holdIf, fromAgent.gate, fromAgent.refuseHead = l.view.held, ac.gate, ac.refuseHead
	// (what it can't read under a user in control ends the connection, with a close that says so)
	fromAgent.onEnd = func() {
		ac.out.send(opClose, append([]byte{0x03, 0xF0}, ctlRefusal...)) // 1008: policy
	}
	done := make(chan struct{})
	go func() {
		gatedCopy(up, c, fromAgent)
		sidecar.CloseWrite(up)
		close(done)
	}()
	ac.out.copy(up)
	sidecar.CloseWrite(c)
	<-done
}

// ctlHeaderWait is how long ctl.sock waits for a request's headers (tests shrink it).
var ctlHeaderWait = 10 * time.Second

// ctl.sock: the machine agent's line to the launcher (HTTP over the unix socket, 0600 in the
// browser's run folder). GET /status; POST /stop?by=&reason=; GET /screen, the live view's
// records (view.go); POST /blocked?host=&reason=&more=, a refused host for the action log;
// POST /control, take control's input stream (control.go).
// Every request counts as the machine agent being there. Nothing of the page's is in
// /status (nor state.json): its words go to viewers only.
func (l *launcher) serveCtl(ln net.Listener) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(l.state())
	})
	mux.HandleFunc("GET /screen", func(w http.ResponseWriter, r *http.Request) {
		if !l.open.Load() {
			http.Error(w, "the browser isn't running", http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", sidecar.ScreenType)
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_ = l.view.hub.Watch(r.Context(), w, func() { _ = rc.Flush() })
	})
	// (the manager's line about a refused host, coalesced: refusals.go)
	mux.HandleFunc("POST /blocked", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		more, _ := strconv.Atoi(q.Get("more"))
		host := normHost(q.Get("host"))
		if !l.open.Load() || host == "" && more <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		l.view.blocked(host, sidecar.PlainText(q.Get("reason"), 120), min(max(more, 0), 1<<20))
		w.WriteHeader(http.StatusNoContent)
	})
	// take control (control.go): the request is control; its body the input stream, an L
	// record (the lease's id) then I records, K now and then; control ends with it
	mux.HandleFunc("POST /control", func(w http.ResponseWriter, r *http.Request) {
		if !l.open.Load() {
			http.Error(w, "the browser isn't running", http.StatusConflict)
			return
		}
		typ, p, err := sidecar.ReadRecordMax(r.Body, 64)
		if err != nil || typ != sidecar.RecLease || len(p) == 0 {
			http.Error(w, "no lease", http.StatusBadRequest)
			return
		}
		lease := string(p)
		// (the control plane gives one lease at a time: another's here is one that just ended,
		// whose stream is still closing; it is waited for a moment)
		took := l.view.take(lease)
		for wait := 0; !took && wait < 40 && r.Context().Err() == nil; wait++ {
			time.Sleep(50 * time.Millisecond)
			took = l.view.take(lease)
		}
		if !took {
			http.Error(w, "another viewer is in control", http.StatusConflict)
			return
		}
		defer l.view.release(lease)
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush()
		use := func() { l.lastUse.Store(time.Now().UnixMilli()) }
		done := make(chan struct{})
		defer close(done)
		go controlTouch(use, 30*time.Second, done) // (no idle stop while held)
		for {
			typ, p, err := sidecar.ReadRecordMax(r.Body, sidecar.InputRecordMax)
			if err != nil {
				return
			}
			if typ == sidecar.RecInput && l.view.input(p) {
				use()
			}
		}
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		by := r.URL.Query().Get("by")
		if !knownBy(by) {
			by = ByMachine
		}
		l.requestStop(by, clip(r.URL.Query().Get("reason"), 300))
		w.WriteHeader(http.StatusAccepted)
	})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l.lastAgt.Store(time.Now().UnixMilli())
			mux.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: ctlHeaderWait,
		BaseContext:       func(net.Listener) context.Context { return context.Background() },
	}
	_ = srv.Serve(ln)
}

// startChrome runs Chrome as the launcher's child. Where the unit has no pid namespace of its
// own (systemd before 257), or in the chain, Chrome gets a user and pid namespace of its own:
// it is pid 1 there, the user mapped to itself (or to the chain's plain uid), and sees no
// other process of the machine (spike S1 case 3: Chrome's sandbox active that way, nothing in
// the unit relaxed; Chrome as pid 1 reaps its own).
func (l *launcher) startChrome() error {
	cmd := exec.Command(viewChrome, chromeArgs(l.spec.Chrome, l.spec.Width, l.spec.Height, l.spec.WebGL)...)
	cmd.Dir = "/"
	cmd.Env = append([]string(nil), unitEnv...)
	logf, err := os.OpenFile(filepath.Join(viewRun, chromeLog), os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		logf.Close()
		return err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	l.chromeNS(cmd.SysProcAttr)
	err = l.startNoNewPrivs(cmd, func() { close(l.exited) })
	pw.Close()
	if err != nil {
		pr.Close()
		logf.Close()
		return err
	}
	go sidecar.KeepLog(pr, logf, filepath.Join(viewRun, chromeLog), chromeLogMax)
	l.mu.Lock()
	l.chrome = cmd
	l.mu.Unlock()
	return nil
}

// chromeNS puts a process where Chrome goes: where the unit has no process ids of its own
// (systemd before 257), or in the chain, a user and pid namespace of its own, the user mapped
// to itself (or to the chain's plain uid).
func (l *launcher) chromeNS(a *syscall.SysProcAttr) {
	if !l.spec.OwnPIDs && l.spec.Mode != "chain" {
		return
	}
	in, out := os.Getuid(), os.Getuid()
	gin, gout := os.Getgid(), os.Getgid()
	if l.spec.Mode == "chain" {
		in, gin = l.spec.UID, l.spec.UID
	}
	a.Cloneflags = syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID
	a.UidMappings = []syscall.SysProcIDMap{{ContainerID: in, HostID: out, Size: 1}}
	a.GidMappings = []syscall.SysProcIDMap{{ContainerID: gin, HostID: gout, Size: 1}}
	a.GidMappingsEnableSetgroups = false
}

// chromeLogMax: chrome.log's cap (it holds no page console output; never sent to a model).
const chromeLogMax = 1 << 20

// startNoNewPrivs starts cmd with no_new_privs set (Chrome's seccomp sandbox needs it, and
// nothing it runs may gain privileges), waits for it and then calls exited. The system and user
// units set the flag for everything; the chain's unit doesn't (its launcher mounts), so it is
// set here, on the thread that forks: the flag is a thread's and a fork inherits the forking
// thread's. That thread stays until the child ends, as Pdeathsig needs: the kernel sends it when
// the thread that started the child ends, not the process. The reaper leaves the child's end
// to this Wait.
func (l *launcher) startNoNewPrivs(cmd *exec.Cmd, exited func()) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // (never unlocked: the thread ends with this goroutine)
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			errc <- err
			return
		}
		done, err := l.reaper.start(func() (int, error) {
			if err := cmd.Start(); err != nil {
				return 0, err
			}
			return cmd.Process.Pid, nil
		})
		if err != nil {
			errc <- err
			return
		}
		errc <- nil
		_ = cmd.Wait()
		done()
		exited()
	}()
	return <-errc
}

// gate waits for Chrome's debugging port, then reads chrome://sandbox: Chrome runs only with
// its sandbox active (fail closed: a page that doesn't load, or says less, stops it). It
// returns Chrome's version.
func (l *launcher) gate(ctx context.Context) (string, error) {
	var v cdpVersion
	for {
		var err error
		if v, err = browserVersion(ctx, cdpAddr); err == nil {
			break
		}
		select {
		case <-l.exited:
			return "", errors.New("Chrome stopped while starting: " + l.logTail())
		case <-ctx.Done():
			return "", fmt.Errorf("Chrome didn't answer in time (%d s): %s", l.spec.StartS, l.logTail())
		case <-time.After(100 * time.Millisecond):
		}
	}
	c, err := dialCDP(ctx, v.WS)
	if err != nil {
		return "", fmt.Errorf("Chrome's debugging port: %v", err)
	}
	defer c.Close()
	text, err := c.pageText(ctx, "chrome://sandbox", sandboxDone)
	if err != nil {
		return "", fmt.Errorf("Chrome's sandbox couldn't be checked: %v", err)
	}
	if ok, why := sandboxCheck(text); !ok {
		return "", errors.New("Chrome's sandbox isn't active here (" + why + "): the browser wasn't started")
	}
	if err := l.proxyInEffect(ctx, c); err != nil {
		return "", err
	}
	_, ver, _ := strings.Cut(v.Browser, "/")
	return clip(ver, 40), nil
}

// proxyInEffect: Chrome's requests go through the launcher's proxy, its loopback's included
// (--proxy-server with --proxy-bypass-list=<-loopback>, spike S3). Without the proxy Chrome
// has no way out at all (the unit has only its loopback), but without the bypass rule a page
// would reach the unit's own loopback, Chrome's debugging port on it included. A page of the
// gate's own asks for a loopback address no one listens on; only the proxy can have seen it.
// (The managed policy's own check, chrome://policy, is for the end-to-end run's.)
func (l *launcher) proxyInEffect(ctx context.Context, c *cdpConn) error {
	want := fmt.Sprintf("127.0.0.1:%d", 20000+mrand.IntN(40000))
	l.gateMu.Lock()
	l.gateWant, l.gateSeen = want, false
	l.gateMu.Unlock()
	defer func() {
		l.gateMu.Lock()
		l.gateWant = ""
		l.gateMu.Unlock()
	}()
	seen := func() bool {
		l.gateMu.Lock()
		defer l.gateMu.Unlock()
		return l.gateSeen
	}
	// A cold first start (a machine just booted: Chrome's network service and its first page
	// slow to come) can take longer than one try's wait: a page that didn't bring the probe
	// is closed and the probe asked again in a new one, each try waiting twice as long, all
	// within the start's own deadline (ctx, StartS). A Chrome whose requests never reach the
	// proxy fails when that deadline passes, as before: nothing fails open.
	tries := 0
	for wait := gateProbeWait; ; wait *= 2 {
		tries++
		cctx, cancel := context.WithTimeout(ctx, wait)
		err := c.visit(cctx, "http://"+want+"/switchboard-start-gate", seen)
		cancel()
		switch {
		case seen():
			return nil
		case ctx.Err() != nil:
			return fmt.Errorf("Chrome's requests didn't reach the browser's proxy in %d s (%d tries): the browser wasn't started", l.spec.StartS, tries)
		case err != nil && !errors.Is(err, context.DeadlineExceeded):
			return fmt.Errorf("Chrome's proxy couldn't be checked: %v", err)
		}
	}
}

// gateProbeWait is the proxy check's first try (it doubles with each try).
var gateProbeWait = 10 * time.Second

// logTail is chrome.log's last line, for a failure's reason.
func (l *launcher) logTail() string {
	b, err := os.ReadFile(filepath.Join(viewRun, chromeLog))
	if err != nil {
		return "no output"
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return clip(strings.TrimSpace(lines[len(lines)-1]), 200)
}

func (l *launcher) stopRequested() (stopReq, bool) {
	select {
	case r := <-l.stopReq:
		return r, true
	default:
		return stopReq{}, false
	}
}

func (l *launcher) requestStop(by, reason string) {
	select {
	case l.stopReq <- stopReq{by, reason}:
	default:
	}
	l.stopOnce.Do(func() { close(l.stopping) })
}

// serve runs the browser until it stops: by request, by its own clock, or because Chrome
// ended.
func (l *launcher) serve() error {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-l.exited:
			emptyDir(viewCache)
			reason := "Chrome stopped by itself: " + l.logTail()
			if r := oomReason(ownCgroup()); r != "" {
				reason = r
			}
			return l.fail(reason, nil)
		case r := <-l.stopReq:
			return l.stop(r)
		case <-tick.C:
			now := time.Now()
			if idle := l.idleAfter(); idle > 0 && now.Sub(time.UnixMilli(l.lastUse.Load())) > idle {
				return l.stop(stopReq{by: ByIdle, reason: fmt.Sprintf("no use for %d min", int(idle.Minutes()))})
			}
			if l.spec.AgentS > 0 && now.Sub(time.UnixMilli(l.lastAgt.Load())) > time.Duration(l.spec.AgentS)*time.Second {
				return l.stop(stopReq{by: ByMachine, reason: "the machine's agent went away"})
			}
		}
	}
}

// watchedIdle: a watched browser waits this long without use (D8: spared the idle rule, for
// at most this long).
const watchedIdle = 30 * time.Minute

// idleAfter is how long the browser runs without the agent's use (0: no limit).
func (l *launcher) idleAfter() time.Duration {
	idle := time.Duration(l.spec.IdleS) * time.Second
	if idle > 0 && l.view != nil && l.view.hub.Viewers() > 0 {
		idle = max(idle, watchedIdle)
	}
	return idle
}

func (l *launcher) stop(r stopReq) error {
	l.set(func(s *launchState) { s.State = "stopping" })
	if l.view != nil { // (first: the launcher may be gone soon after its state says stopped)
		l.view.end(r.by, r.reason)
	}
	l.endChrome()
	emptyDir(viewCache)
	l.set(func(s *launchState) { s.State, s.By, s.Reason = "stopped", r.by, r.reason })
	return nil
}

// endChrome stops Chrome: SIGTERM (it writes its profile out), SIGKILL 5 s later.
func (l *launcher) endChrome() {
	l.mu.Lock()
	cmd := l.chrome
	l.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-l.exited:
		return
	case <-time.After(5 * time.Second):
	}
	_ = cmd.Process.Kill()
	<-l.exited
}

func ownCgroup() string {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(b)), "::")
	if !ok {
		return ""
	}
	return filepath.Join("/sys/fs/cgroup", path)
}

// oomReason is why the browser ended when the kernel killed something of the unit for its
// memory limit ("" otherwise). The unit has OOMPolicy=continue: the launcher stays to say why.
func oomReason(cg string) string {
	if cg == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(cg, "memory.events"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "oom_kill" && f[1] != "0" {
			return "Chrome ran out of the browser's memory"
		}
	}
	return ""
}
