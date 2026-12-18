package chatdev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The launcher (`swbctl device launch <spec>`) is the main process of a device's unit, as
// the unprivileged VM user, in an empty network namespace (design §3.1, §3.6). It makes the
// relay's listeners (proxy, DNS), the device's adb socket and its control socket, then runs
// the emulator as its child, checks the boot, and stops the device by its own clock when
// nobody uses it, so a device never outlives a machine agent or control plane that went
// away. Only the launcher talks to the emulator's console and gRPC.

// LaunchSpec is what the manager hands the launcher (spec.json in the device folder).
type LaunchSpec struct {
	Mode     string `json:"mode"`     // device (a chat's) | base (build a base device, then shut it down)
	Dev      string `json:"dev"`      // the device folder (writable)
	Emulator string `json:"emulator"` // the emulator's folder (has emulator, qemu/…)
	Image    string `json:"image"`    // the system image folder
	SDK      string `json:"sdk"`      // ANDROID_SDK_ROOT (a folder with platforms/)
	LibPath  string `json:"lib_path,omitempty"`
	API      int    `json:"api"`
	Profile  string `json:"profile"`
	IdleS    int    `json:"idle_s"`        // stop after this long without adb traffic (0: never)
	AgentS   int    `json:"agent_gone_s"`  // stop after this long without the machine agent on ctl.sock
	BootS    int    `json:"boot_s"`        // give up the boot after this long
	Net      string `json:"net,omitempty"` // the folder of the chat's egress socket ("": no network)
	OwnNS    bool   `json:"own_ns"`        // make its own user and network namespace (no root: ns_linux.go)
}

// Files in a device's runtime folder (<dev>/run).
const (
	ctlSock    = "ctl.sock"    // the machine agent's: status, stop, screen
	adbSock    = "adb.sock"    // the device's adb (the manager relays the chat's to it)
	egressSock = "egress.sock" // the chat's egress, in spec.Net, served by the manager (absent: no network)
	stateFile  = "state.json"  // the launcher's last word (why it stopped)
	consoleLog = "console.log"
)

const (
	adbAddr     = "127.0.0.1:5555"
	consolePort = "5554"
	grpcAddr    = "127.0.0.1:8554"
)

// launchState is what the launcher says about the device (ctl.sock status, state.json).
type launchState struct {
	State     string `json:"state"` // starting | running | stopping | stopped | failed
	Reason    string `json:"reason,omitempty"`
	By        string `json:"by,omitempty"`
	StartedAt int64  `json:"started_at"`
	BootMs    int64  `json:"boot_ms,omitempty"`
	LastADB   int64  `json:"last_adb,omitempty"` // ms since the epoch
	Booted    bool   `json:"booted"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Version   string `json:"version,omitempty"` // the emulator's
}

type launcher struct {
	spec    LaunchSpec
	run     string
	mu      sync.Mutex
	st      launchState
	emu     *exec.Cmd
	exited  chan struct{}
	exitErr error
	adb     adbUse       // the last adb use
	lastAgt atomic.Int64 // unix ms: the machine agent was last on ctl.sock
	stopReq chan stopReq
	g       *grpcClient
	scr     *screenHub
	lns     []io.Closer
}

type stopReq struct{ by, reason string }

// Launch runs a device from its spec file until it stops.
func Launch(specPath string) error {
	b, err := os.ReadFile(specPath)
	if err != nil {
		return err
	}
	var s LaunchSpec
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if s.Dev == "" || s.Emulator == "" || s.Image == "" {
		return errors.New("launch: an incomplete spec")
	}
	if s.BootS <= 0 {
		s.BootS = 300
	}
	if s.OwnNS {
		if os.Getenv(nsEnv) == "" {
			return enterOwnNS(os.Args[1:])
		}
		if err := setUpOwnNS(); err != nil {
			return err
		}
	}
	l := &launcher{spec: s, run: filepath.Join(s.Dev, "run"), exited: make(chan struct{}), stopReq: make(chan stopReq, 4)}
	now := time.Now().UnixMilli()
	l.st = launchState{State: "starting", StartedAt: now}
	l.adb.touch(now)
	l.lastAgt.Store(now)
	err = l.main()
	l.closeListeners()
	return err
}

func (l *launcher) set(f func(*launchState)) {
	l.mu.Lock()
	f(&l.st)
	st := l.st
	l.mu.Unlock()
	if b, err := json.Marshal(st); err == nil {
		_ = writeFileAtomic(filepath.Join(l.run, stateFile), b, 0o600)
	}
}

func (l *launcher) state() launchState {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.st
	s.LastADB = l.adb.reported(time.Now().UnixMilli())
	return s
}

func (l *launcher) closeListeners() {
	for _, c := range l.lns {
		_ = c.Close()
	}
}

func (l *launcher) fail(reason string, err error) error {
	l.set(func(s *launchState) { s.State, s.Reason, s.By = "failed", reason, "error" })
	if err != nil {
		return fmt.Errorf("%s: %w", reason, err)
	}
	return errors.New(reason)
}

func (l *launcher) main() error {
	if err := os.MkdirAll(l.run, 0o700); err != nil {
		return err
	}
	for _, f := range []string{ctlSock, adbSock, stateFile} {
		_ = os.Remove(filepath.Join(l.run, f))
	}
	if err := l.listen(); err != nil {
		return l.fail("the device's network couldn't be set up", err)
	}
	if err := l.startEmulator(); err != nil {
		return l.fail("the emulator didn't start", err)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		l.requestStop(ByMachine, "")
	}()
	boot := time.Now()
	if err := l.waitBoot(); err != nil {
		l.kill()
		select {
		case <-l.exited:
		case <-time.After(10 * time.Second):
		}
		if r, ok := l.stopRequested(); ok { // (stopped while booting: not a failure)
			l.set(func(s *launchState) { s.State, s.By, s.Reason = "stopped", r.by, r.reason })
			return nil
		}
		return l.fail(bootFailure(err, l.consoleTail()), err)
	}
	if l.spec.Mode == "base" {
		l.set(func(s *launchState) { s.State, s.Booted, s.BootMs = "running", true, time.Since(boot).Milliseconds() })
		return l.makeBase()
	}
	// Wi-Fi before "running": the emulator's adb port takes one connection at a time (a new
	// one drops the last), so the launcher's own adb use must end before the chat's starts,
	// and the agent's first command then has the network.
	l.joinWiFi(context.Background())
	l.set(func(s *launchState) { s.State, s.Booted, s.BootMs = "running", true, time.Since(boot).Milliseconds() })
	return l.serve()
}

func bootFailure(err error, tail string) string {
	r := "the device didn't finish booting"
	if errors.Is(err, errEmulatorExited) {
		r = "the emulator stopped while the device booted"
	}
	if tail != "" {
		r += ": " + tail
	}
	return r
}

var errEmulatorExited = errors.New("the emulator exited")

// listen makes the namespace's listeners: DNS :53, proxy :3128, adb.sock, ctl.sock.
func (l *launcher) listen() error {
	var dial func(ctx context.Context) (net.Conn, error)
	if l.spec.Net != "" {
		egress := filepath.Join(l.spec.Net, egressSock)
		dial = func(ctx context.Context) (net.Conn, error) { return dialUnix(ctx, egress) }
	}
	r := newRelay(dial)
	pc, err := net.ListenPacket("udp", "127.0.0.1:53")
	if err != nil {
		return fmt.Errorf("the relay's DNS: %w", err)
	}
	l.lns = append(l.lns, pc)
	go r.serveDNS(pc)
	pl, err := net.Listen("tcp", "127.0.0.1:3128")
	if err != nil {
		return fmt.Errorf("the relay's proxy: %w", err)
	}
	l.lns = append(l.lns, pl)
	go r.serveProxy(pl)
	al, err := listenUnix(filepath.Join(l.run, adbSock))
	if err != nil {
		return err
	}
	l.lns = append(l.lns, al)
	go l.serveADB(al)
	cl, err := listenUnix(filepath.Join(l.run, ctlSock))
	if err != nil {
		return err
	}
	for _, f := range []string{ctlSock, adbSock} {
		if err := os.Chmod(filepath.Join(l.run, f), 0o600); err != nil {
			cl.Close()
			return err
		}
	}
	l.lns = append(l.lns, cl)
	go l.serveCtl(cl)
	return nil
}

// serveADB relays adb.sock to the device's adbd; any byte either way is use.
func (l *launcher) serveADB(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			up, err := net.DialTimeout("tcp", adbAddr, 5*time.Second)
			if err != nil {
				return
			}
			defer up.Close()
			l.adb.touch(time.Now().UnixMilli())
			touch := func(n int) {
				if n > 0 {
					l.adb.used(time.Now().UnixMilli(), n)
				}
			}
			done := make(chan struct{})
			go func() {
				copyTouch(up, c, touch)
				closeWrite(up)
				close(done)
			}()
			copyTouch(c, up, touch)
			closeWrite(c)
			<-done
		}()
	}
}

func copyTouch(dst io.Writer, src io.Reader, touch func(int)) {
	buf := make([]byte, 64<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			touch(n)
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (l *launcher) env() []string {
	home := filepath.Join(l.spec.Dev, "home")
	env := []string{
		"HOME=" + home,
		"ANDROID_EMULATOR_HOME=" + filepath.Join(home, ".android"),
		"ANDROID_AVD_HOME=" + filepath.Join(l.spec.Dev, "avd"),
		"ANDROID_SDK_ROOT=" + l.spec.SDK,
		"ANDROID_HOME=" + l.spec.SDK,
		"XDG_RUNTIME_DIR=" + l.run,
		"TMPDIR=" + l.run,
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"ANDROID_EMU_ENABLE_CRASH_REPORTING=0",
	}
	if l.spec.LibPath != "" {
		env = append(env, "LD_LIBRARY_PATH="+l.spec.LibPath)
	}
	return env
}

func (l *launcher) startEmulator() error {
	home := filepath.Join(l.spec.Dev, "home")
	if err := os.MkdirAll(filepath.Join(home, ".android"), 0o700); err != nil {
		return err
	}
	// the console's token: random, 256 bits, 0600 (the guest can't reach the console at
	// all, spike S2: this is a second line)
	tok := randomHex(32)
	if err := writeFileAtomic(filepath.Join(home, ".emulator_console_auth_token"), []byte(tok), 0o600); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(l.run, "avd", "running")) // (a previous run's discovery files)
	clearAVDLocks(avdDir(l.spec.Dev))
	args := []string{"-avd", avdName, "-no-window", "-no-audio", "-no-boot-anim", "-gpu", "swiftshader",
		"-port", consolePort, "-grpc", strings.TrimPrefix(grpcAddr, "127.0.0.1:"), "-grpc-use-token", "-no-metrics",
		"-http-proxy", "http://127.0.0.1:3128", "-dns-server", "127.0.0.1", "-no-snapshot"}
	cmd := exec.Command(filepath.Join(l.spec.Emulator, "emulator"), args...)
	cmd.Env = l.env()
	cmd.Dir = l.run
	out, err := os.OpenFile(filepath.Join(l.run, consoleLog), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	go keepLog(pr, out, filepath.Join(l.run, consoleLog))
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := startOOMFirst(cmd); err != nil {
		pw.Close()
		return err
	}
	l.emu = cmd
	go func() {
		l.exitErr = cmd.Wait()
		pw.Close()
		close(l.exited)
	}()
	return nil
}

const logMax = 512 << 10

// clearAVDLocks removes the lock files an emulator that was killed left in its AVD folder
// (hardware-qemu.ini.lock holds its pid). The emulator takes a lock whose pid still runs for
// another emulator's ("Running multiple emulators with the same AVD is an experimental
// feature"), and with process ids of the unit's own (PrivatePIDs=yes) the next run's emulator
// has the same pid as the killed one: it found its own pid in the lock and refused to start
// (measured on Debian 13, systemd 257). The AVD is this unit's alone, and its unit has just
// started: every lock in it is a dead run's.
func clearAVDLocks(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".lock") {
			_ = os.RemoveAll(filepath.Join(dir, e.Name())) // (a link is removed, not followed)
		}
	}
}

// oomAdjMu: the launcher's oom_score_adj is raised only around one start at a time.
var oomAdjMu sync.Mutex

// startOOMFirst starts cmd with the kernel's OOM score raised to the most (1000) for it and
// everything it starts (the emulator's qemu, netsimd…), so that when the unit runs out of
// memory the kernel kills the emulator and the launcher stays to say why (measured: a cap
// lowered under the running emulator also killed the launcher, at the same score, and the
// device failed as "stopped by itself"). The launcher's own score is raised just for the
// fork and put back: no privilege is needed to raise it, nor to lower it back to where it was.
func startOOMFirst(cmd *exec.Cmd) error {
	oomAdjMu.Lock()
	defer oomAdjMu.Unlock()
	const f = "/proc/self/oom_score_adj"
	was, err := os.ReadFile(f)
	if err != nil || os.WriteFile(f, []byte("1000"), 0) != nil {
		return cmd.Start() // (no /proc or not allowed: as before)
	}
	err = cmd.Start()
	_ = os.WriteFile(f, was, 0)
	return err
}

// keepLog writes the emulator's output into path, keeping at most logMax (the previous half
// in path.1): the emulator mustn't fill the disk.
func keepLog(r io.Reader, f *os.File, path string) { sidecar.KeepLog(r, f, path, logMax) }

// consoleTail is the emulator's last meaningful error line, for a failure's reason.
func (l *launcher) consoleTail() string {
	b, err := os.ReadFile(filepath.Join(l.run, consoleLog))
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-40; i-- {
		s := strings.TrimSpace(lines[i])
		if strings.HasPrefix(s, "ERROR") || strings.HasPrefix(s, "FATAL") || strings.Contains(s, "cannot open shared object") {
			s = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s, "ERROR"), "FATAL"))
			s = strings.TrimLeft(s, "| ")
			if len(s) > 200 {
				s = s[:200]
			}
			return s
		}
	}
	return ""
}

// grpcToken waits for the emulator's discovery file and reads its gRPC token.
func (l *launcher) grpcToken(ctx context.Context) (string, error) {
	dir := filepath.Join(l.run, "avd", "running")
	for {
		if es, err := os.ReadDir(dir); err == nil {
			for _, e := range es {
				if strings.HasPrefix(e.Name(), "pid_") && strings.HasSuffix(e.Name(), ".ini") {
					if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
						if t := discoveryToken(string(b)); t != "" {
							return t, nil
						}
					}
				}
			}
		}
		select {
		case <-l.exited:
			return "", errEmulatorExited
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// waitBoot: the gRPC token, then `booted`, adb's sys.boot_completed and a screen that isn't
// one colour.
func (l *launcher) waitBoot() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(l.spec.BootS)*time.Second)
	defer cancel()
	go func() { // (a stop asked while booting ends the wait)
		select {
		case r := <-l.stopReq:
			l.stopReq <- r
			cancel()
		case <-ctx.Done():
		}
	}()
	tok, err := l.grpcToken(ctx)
	if err != nil {
		return err
	}
	l.g = newGRPC(grpcAddr, tok)
	for {
		select {
		case <-l.exited:
			return errEmulatorExited
		case <-ctx.Done():
			return fmt.Errorf("no boot in %d s", l.spec.BootS)
		case <-time.After(500 * time.Millisecond):
		}
		cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
		st, err := l.g.status(cctx)
		if err == nil && st.Booted {
			var out string
			out, err = adbShell(cctx, adbAddr, "getprop sys.boot_completed")
			if err == nil && strings.TrimSpace(out) == "1" {
				var f frame
				f, err = l.g.screenshot(cctx, 72, 160)
				if err == nil && f.W > 0 && !f.uniform() {
					l.set(func(s *launchState) { s.Version = st.Version })
					ccancel()
					return nil
				}
			}
		}
		ccancel()
		if errors.Is(err, ErrADBAuth) {
			return err
		}
	}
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
	case l.stopReq <- stopReq{by: by, reason: reason}:
	default:
	}
}

// joinWiFi: a thin copy joins its base's Wi-Fi by itself (the base connected it once);
// should it not within about 10 s, it's asked to; after about 30 s the device is offered
// without it (the agent's network tests then say so).
func (l *launcher) joinWiFi(ctx context.Context) {
	for i := 0; i < 30; i++ {
		select {
		case <-l.exited:
			return
		default:
		}
		if r, ok := l.stopRequested(); ok { // (put back: serve acts on it)
			l.stopReq <- r
			return
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, err := adbShell(cctx, adbAddr, "cmd wifi status")
		cancel()
		if err == nil && strings.Contains(out, "connected to") {
			return
		}
		if i == 10 || i == 20 {
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, _ = adbShell(cctx, adbAddr, "cmd wifi connect-network AndroidWifi open")
			cancel()
		}
		time.Sleep(time.Second)
	}
}

// baseSetup is applied to a base device once: the network counts as working without probing
// the internet (captive_portal_mode 0), the screen stays on and unlocked, adb installs aren't
// verified. Animations stay on (recordings show the app as it is).
const baseSetup = "settings put global captive_portal_mode 0; settings put global stay_on_while_plugged_in 7; " +
	"svc power stayon true; settings put system screen_off_timeout 2147483647; locksettings set-disabled true; " +
	"settings put global package_verifier_user_consent -1; settings put global verifier_verify_adb_installs 0; " +
	"input keyevent KEYCODE_WAKEUP; wm dismiss-keyguard"

// makeBase: set the device up, join its Wi-Fi once (later boots join by themselves only
// then: spike S1), let it settle, and shut it down cleanly.
func (l *launcher) makeBase() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if _, err := adbShell(ctx, adbAddr, baseSetup); err != nil {
		l.kill()
		return l.fail("the base device couldn't be set up", err)
	}
	joined := false
	for i := 0; i < 30 && !joined; i++ {
		out, err := adbShell(ctx, adbAddr, "cmd wifi status")
		if err == nil && strings.Contains(out, "connected to") {
			joined = true
			break
		}
		_, _ = adbShell(ctx, adbAddr, "cmd wifi connect-network AndroidWifi open")
		time.Sleep(2 * time.Second)
	}
	if !joined {
		l.kill()
		return l.fail("the base device didn't join its network", nil)
	}
	l.settle(ctx)
	if r, ok := l.stopRequested(); ok {
		l.kill()
		<-l.exited
		l.set(func(s *launchState) { s.State, s.By, s.Reason = "stopped", r.by, r.reason })
		return errors.New("stopped before the base device was ready")
	}
	if err := l.shutdown(); err != nil {
		return l.fail("the base device didn't shut down cleanly", err)
	}
	l.set(func(s *launchState) { s.State, s.By = "stopped", "" })
	return nil
}

// settle waits (at most 5 minutes) until the device uses under 30 % of a core over 10 s:
// the first boot's package optimisation is done.
func (l *launcher) settle(ctx context.Context) {
	for i := 0; i < 30; i++ {
		a := cpuUsage()
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
		if b := cpuUsage(); a > 0 && b > 0 && (b-a)/10_000 < 30 { // µs over 10 s → % of a core
			return
		}
	}
}

// ownCgroup is this process's control group folder ("" when unknown).
func ownCgroup() string {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	path := strings.TrimSpace(string(b))
	i := strings.Index(path, "::")
	if i < 0 {
		return ""
	}
	return filepath.Join("/sys/fs/cgroup", path[i+2:])
}

// oomReason is why the device ended when the kernel killed something of the unit in cg (a
// cgroup folder) for its memory limit, "" otherwise. The unit has OOMPolicy=continue: the
// kernel kills the emulator and the launcher stays to say why.
func oomReason(cg string) string {
	b, err := os.ReadFile(filepath.Join(cg, "memory.events"))
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "oom_kill" && f[1] != "0" {
			if gb := memGB(cg); gb > 0 {
				return fmt.Sprintf("the emulator ran out of the device's %d GB of memory", gb)
			}
			return "the emulator ran out of the device's memory"
		}
	}
	return ""
}

// memGB is the cgroup's memory limit in GB, rounded (0: none or unreadable).
func memGB(cg string) int64 {
	b, err := os.ReadFile(filepath.Join(cg, "memory.max"))
	if err != nil {
		return 0
	}
	var n int64
	if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &n); err != nil { // ("max": none)
		return 0
	}
	return (n + 1<<29) >> 30
}

// cpuUsage is this unit's CPU time in µs (its cgroup's cpu.stat), 0 when it can't be read.
func cpuUsage() int64 {
	cg := ownCgroup()
	if cg == "" {
		return 0
	}
	st, err := os.ReadFile(filepath.Join(cg, "cpu.stat"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(st), "\n") {
		if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
			var n int64
			fmt.Sscan(v, &n)
			return n
		}
	}
	return 0
}

// serve runs a chat's device until it stops: by request, by its own deadlines, or because
// the emulator ended.
func (l *launcher) serve() error {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-l.exited:
			reason := "the emulator stopped by itself"
			if t := l.consoleTail(); t != "" {
				reason += ": " + t
			}
			if r := oomReason(ownCgroup()); r != "" {
				reason = r
			}
			return l.fail(reason, nil)
		case r := <-l.stopReq:
			select {
			case <-l.exited: // (it had already ended: that's the reason)
				l.stopReq <- r
				continue
			default:
			}
			return l.stop(r)
		case <-tick.C:
			now := time.Now()
			if l.spec.IdleS > 0 && now.Sub(time.UnixMilli(l.adb.reported(now.UnixMilli()))) > time.Duration(l.spec.IdleS)*time.Second {
				return l.stop(stopReq{by: ByIdle, reason: fmt.Sprintf("no adb use for %d min", l.spec.IdleS/60)})
			}
			if l.spec.AgentS > 0 && now.Sub(time.UnixMilli(l.lastAgt.Load())) > time.Duration(l.spec.AgentS)*time.Second {
				return l.stop(stopReq{by: ByMachine, reason: "the machine's agent went away"})
			}
		}
	}
}

func (l *launcher) stop(r stopReq) error {
	l.set(func(s *launchState) { s.State = "stopping" })
	l.mu.Lock()
	scr := l.scr
	l.mu.Unlock()
	if scr != nil {
		scr.end(r)
	}
	err := l.shutdown()
	l.set(func(s *launchState) { s.State, s.By, s.Reason = "stopped", r.by, r.reason })
	return err
}

// shutdown powers the guest off cleanly (its disk stays consistent; measured 8.3 s), then
// makes sure the emulator is gone: SIGTERM after 30 s, SIGKILL 5 s later. `reboot -p`
// usually doesn't answer before adbd goes: only a refused connection (adbd not there at all)
// skips the wait.
func (l *launcher) shutdown() error {
	select {
	case <-l.exited:
		return nil
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, err := adbShell(ctx, adbAddr, "sync; reboot -p")
	cancel()
	var oe *net.OpError
	if err == nil || !(errors.As(err, &oe) && oe.Op == "dial") {
		select {
		case <-l.exited:
			return nil
		case <-time.After(30 * time.Second):
		}
	}
	if l.emu != nil && l.emu.Process != nil {
		_ = l.emu.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-l.exited:
		return nil
	case <-time.After(5 * time.Second):
	}
	l.kill()
	<-l.exited
	return errors.New("the emulator had to be killed")
}

func (l *launcher) kill() {
	if l.emu != nil && l.emu.Process != nil {
		_ = l.emu.Process.Kill()
	}
}
