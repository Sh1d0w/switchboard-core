package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
	"github.com/Sh1d0w/switchboard-core/internal/ui/tui/tuitest"
)

// The wizard end to end: the real swbctl on a pseudo-terminal, with the fake ssh/scp
// (setuptest) on its PATH. Keys are typed as a person would; the window is resized; Ctrl+C
// stops with 130 and the terminal is given back as it was; the sudo password never shows; the
// same command again goes on.

var swbctlBin string

func TestMain(m *testing.M) {
	d, err := os.MkdirTemp("", "swbctl-e2e")
	if err != nil {
		panic(err)
	}
	swbctlBin = filepath.Join(d, "swbctl")
	// (unstamped: a "dev" build, which the setup copies as it is to a computer of its own CPU)
	out, err := exec.Command("go", "build", "-o", swbctlBin, ".").CombinedOutput()
	if err != nil {
		os.Stderr.Write(out)
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

type term struct {
	t    *testing.T
	ptmx *os.File
	tty  *os.File
	cmd  *exec.Cmd
	mu   sync.Mutex
	out  bytes.Buffer
	scr  *tuitest.Screen
	done chan struct{}
	code int
}

func start(t *testing.T, sb *setuptest.Sandbox, w, h int, args ...string) *term {
	t.Helper()
	sb.NativeCPU(t)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(w), Rows: uint16(h)})
	tm := &term{t: t, ptmx: ptmx, tty: tty, done: make(chan struct{}), scr: tuitest.New(w, h)}
	cmd := exec.Command(swbctlBin, args...)
	cmd.Env = append(sb.Env(), "TERM=xterm-256color", "COLORTERM=truecolor")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tm.cmd = cmd
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			tm.mu.Lock()
			tm.out.Write(buf[:n])
			tm.scr.Write(buf[:n])
			tm.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	go func() {
		cmd.Wait()
		tm.code = cmd.ProcessState.ExitCode()
		close(tm.done)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		ptmx.Close()
		tty.Close()
	})
	return tm
}

// the screen as a person sees it
func (tm *term) text() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.scr.Text()
}

func (tm *term) resize(w, h int) {
	tm.mu.Lock()
	tm.scr.Resize(w, h)
	tm.mu.Unlock()
	pty.Setsize(tm.ptmx, &pty.Winsize{Cols: uint16(w), Rows: uint16(h)})
}

func (tm *term) raw() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.out.String()
}

func (tm *term) waitFor(what string) {
	tm.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(tm.text(), what) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	tm.t.Fatalf("no %q on the screen:\n%s", what, tm.text())
}

func (tm *term) typ(s string) {
	tm.t.Helper()
	time.Sleep(60 * time.Millisecond) // (as a person: one key event at a time)
	for _, r := range s {
		tm.ptmx.Write([]byte(string(r)))
		time.Sleep(5 * time.Millisecond)
	}
}

func (tm *term) wait() int {
	tm.t.Helper()
	select {
	case <-tm.done:
	case <-time.After(15 * time.Second):
		tm.t.Fatalf("still running:\n%s", tm.text())
	}
	tm.drain()
	return tm.code
}

// drain waits until everything the program wrote has been read: a mark written to the
// terminal after it exited reaches the reader after the program's last output (an OSC, which
// the screen ignores).
func (tm *term) drain() {
	tm.t.Helper()
	const mark = "\x1b]777;sb-drained\x07"
	if _, err := tm.tty.Write([]byte(mark)); err != nil {
		tm.t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(tm.raw(), mark); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			tm.t.Fatal("the program's last output never arrived")
		}
	}
}

// restored: the terminal is as a shell wants it (line editing and echo on), the alternate
// screen left and the cursor shown again.
func (tm *term) restored() {
	tm.t.Helper()
	tio, err := unix.IoctlGetTermios(int(tm.tty.Fd()), unix.TCGETS)
	if err != nil {
		tm.t.Fatal(err)
	}
	if tio.Lflag&unix.ECHO == 0 || tio.Lflag&unix.ICANON == 0 || tio.Lflag&unix.ISIG == 0 {
		tm.t.Fatalf("the terminal wasn't restored: lflag %#x", tio.Lflag)
	}
	raw := tm.raw()
	on, off := strings.LastIndex(raw, "\x1b[?1049h"), strings.LastIndex(raw, "\x1b[?1049l")
	if on >= 0 && off < on {
		tm.t.Fatal("still on the alternate screen")
	}
	hide, show := strings.LastIndex(raw, "\x1b[?25l"), strings.LastIndex(raw, "\x1b[?25h")
	if hide >= 0 && show < hide {
		tm.t.Fatal("the cursor is still hidden")
	}
}

const password = "pty-Secret-42"

func TestWizard(t *testing.T) {
	sb := setuptest.New(t)
	os.MkdirAll(filepath.Join(sb.Home, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(sb.Home, ".ssh/config"), []byte("Host box\n  HostName 10.0.0.2\nHost pi nas\n"), 0o600)
	sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step git run git"
if [ -z "$pw" ]; then echo "@need sudo"; exit 10; fi
printf '%s' "$pw" > "$SB_FAKE/got-password"
echo "@step git ok Installed git and curl"
echo "@step docker skip Docker is there"
echo "@step install run Installing Switchboard"
sleep 0.3
echo "@step install ok Running 0.2.0"
echo "@step publish skip This computer only (127.0.0.1:7777): connect through an SSH tunnel"
echo "@result url=http://127.0.0.1:7777"
echo "@result network=local"
`)
	tm := start(t, sb, 80, 24, "setup")
	tm.waitFor("What would you like to set up?")
	tm.typ("\x1b[B\r") // down, enter: Switchboard on another computer
	tm.waitFor("Which computer?")
	tm.waitFor("From your SSH config: box, pi, nas")
	tm.typ("me@box;")
	tm.waitFor("✗ Enter the computer's SSH address")
	tm.typ("\x7f") // backspace
	tm.waitFor("✓ Looks right")
	tm.resize(100, 30) // (a resize while typing)
	tm.typ("\r")
	tm.waitFor("Who should be able to reach it?")
	tm.typ("4") // This computer only
	tm.waitFor("Ready to set it up?")
	tm.waitFor("$ swbctl setup server me@box --network local")
	tm.typ("\r")
	tm.waitFor("Password for sudo on me@box")
	tm.typ(password + "\r")
	tm.waitFor("Switchboard is ready")
	tm.waitFor("ssh -N -L 7777:127.0.0.1:7777 me@box")
	tm.typ("\r")
	if code := tm.wait(); code != 0 {
		t.Fatalf("exit %d:\n%s", code, tm.text())
	}
	tm.restored()
	if sb.Read("fake/got-password") != password {
		t.Fatalf("the script got %q", sb.Read("fake/got-password"))
	}
	if strings.Contains(tm.raw(), password) || strings.Contains(sb.Logs(), password) {
		t.Fatal("the sudo password was shown or put on a command line")
	}
	// what stays in the terminal afterwards
	if after := tm.text(); !strings.Contains(after, "✓ Switchboard is ready: http://127.0.0.1:7777") {
		t.Fatalf("no summary after the screen:\n%s", after)
	}
}

// Ctrl+C mid-run: the setup stops (the SSH child is killed), exit 130, the terminal is given
// back, and the same command again continues.
func TestCtrlCAndResume(t *testing.T) {
	sb := setuptest.New(t)
	sb.Switch(t, "nopasswd", "")
	sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
if [ -f "$SB_FAKE/docker-done" ]; then echo "@step docker skip Docker is there"; else
  echo "@step docker run Installing Docker"
  echo $$ > "$SB_FAKE/script.pid"
  sleep 30
  touch "$SB_FAKE/docker-done"
fi
echo "@step install ok Running 0.2.0"
echo "@result url=http://127.0.0.1:7777"
echo "@result network=local"
`)
	args := []string{"setup", "server", "me@box", "--network", "local"}
	tm := start(t, sb, 80, 24, args...)
	tm.waitFor("Installing Docker")
	tm.typ("\x03")
	if code := tm.wait(); code != 130 {
		t.Fatalf("exit %d:\n%s", code, tm.text())
	}
	tm.restored()
	after := tm.text()
	if !strings.Contains(after, "Stopped at Docker") || !strings.Contains(after, "swbctl setup server me@box --network local") {
		t.Fatalf("no resume hint: %q\nraw: %q", after, tm.raw()[max(0, len(tm.raw())-1500):])
	}
	// the script under the fake ssh was killed with it (gone, or a zombie)
	if pid := strings.TrimSpace(sb.Read("fake/script.pid")); pid != "" {
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			st, err := os.ReadFile("/proc/" + pid + "/stat")
			if err != nil || strings.Contains(string(st), ") Z") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the script %s still runs", pid)
			}
		}
	}

	sb.Switch(t, "docker-done", "")
	tm = start(t, sb, 80, 24, args...)
	tm.waitFor("Switchboard is ready")
	tm.typ("q")
	if code := tm.wait(); code != 0 {
		t.Fatalf("again: exit %d:\n%s", code, tm.text())
	}
	tm.restored()
}

// Ctrl+C twice: out at once, even before the setup has stopped.
func TestCtrlCTwice(t *testing.T) {
	sb := setuptest.New(t)
	sb.Switch(t, "nopasswd", "")
	sb.Scenario(t, `trap '' INT TERM HUP
IFS= read -r pw
echo "@step docker run Installing Docker"
sleep 30
`)
	tm := start(t, sb, 60, 20, "setup", "server", "me@box", "--network", "local")
	tm.waitFor("Installing Docker")
	tm.typ("\x03\x03")
	if code := tm.wait(); code != 130 {
		t.Fatalf("exit %d", code)
	}
	tm.restored()
}

// Too small a window: the plain line prompts instead (no screen to draw), which still work.
func TestTinyWindowFallsBackToLines(t *testing.T) {
	sb := setuptest.New(t)
	tm := start(t, sb, 38, 9, "setup", "server", "me@box")
	tm.waitFor("Choose 1-4 [1]:")
	tm.waitFor("Who should be able to reach it?") // (still in view at 38×9)
	if tm.scr.AltOn || strings.Contains(tm.raw(), "\x1b[?1049h") {
		t.Fatal("the full screen at 38×9")
	}
	tm.typ("\x03")
	tm.wait()
	tm.restored()
}

// SIGTERM (a `kill`, not a key): once stops the setup like Ctrl+C; twice leaves at once.
// Either way 130 and the terminal given back.
func TestSIGTERM(t *testing.T) {
	for _, n := range []int{1, 2} {
		sb := setuptest.New(t)
		sb.Switch(t, "nopasswd", "")
		sb.Scenario(t, `IFS= read -r pw
echo "@step docker run Installing Docker"
sleep 30
`)
		tm := start(t, sb, 80, 24, "setup", "server", "me@box", "--network", "local")
		tm.waitFor("Installing Docker")
		for i := 0; i < n; i++ {
			tm.cmd.Process.Signal(syscall.SIGTERM)
		}
		if code := tm.wait(); code != 130 {
			t.Fatalf("%d SIGTERM: exit %d\n%s", n, code, tm.text())
		}
		tm.restored()
		if n == 1 && !strings.Contains(tm.text(), "Stopped at Docker") {
			t.Fatalf("no resume hint:\n%s", tm.text())
		}
	}
}

// The approval link with its QR code, and NO_COLOR: no colour anywhere, the link and the code
// still there (state told by words and marks, never colour alone).
func TestApprovalLinkQRNoColor(t *testing.T) {
	sb := setuptest.New(t)
	sb.Switch(t, "nopasswd", "")
	sb.Set("NO_COLOR", "1")
	sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step tailscale run Sign this computer into your tailnet (a browser tab opens)"
echo "@auth https://login.tailscale.com/a/1a2b3c4d5e6f"
i=0; while [ ! -f "$SB_FAKE/approved" ]; do sleep 0.05; i=$((i+1)); [ $i -gt 1200 ] && exit 1; done
echo "@step tailscale ok On the tailnet as box"
echo "@step install ok Running 0.2.0"
echo "@result url=https://box.tail1234.ts.net"
echo "@result network=tailscale"
`)
	tm := start(t, sb, 80, 30, "setup", "server", "me@box", "--network", "tailscale", "--no-open")
	tm.waitFor("Approve this computer")
	tm.waitFor("https://login.tailscale.com/a/1a2b3c4d5e6f")
	if s := tm.text(); !strings.ContainsAny(s, "▀▄█") {
		t.Fatalf("no QR code:\n%s", s)
	}
	sb.Switch(t, "approved", "")
	tm.waitFor("Switchboard is ready")
	if tm.scr.Coloured() {
		t.Error("colour with NO_COLOR")
	}
	tm.typ("\r")
	if code := tm.wait(); code != 0 {
		t.Fatalf("exit %d:\n%s", code, tm.text())
	}
	tm.restored()
	if strings.Contains(tm.raw(), "\x1b[38;") || strings.Contains(tm.raw(), "\x1b[48;") {
		t.Error("colour escapes with NO_COLOR")
	}
}

// `swbctl` alone on a terminal with a server known (SB_ADDR): the home menu, under a line about
// the server; Help prints the usage and exits 0. (Nothing here asks 127.0.0.1:7777: the
// address is a closed port.)
func TestHomeMenuOnATerminal(t *testing.T) {
	sb := setuptest.New(t)
	sb.Set("SB_ADDR", "http://127.0.0.1:9")
	tm := start(t, sb, 80, 24)
	tm.waitFor("Switchboard at http://127.0.0.1:9")
	tm.waitFor("It doesn't answer")
	tm.waitFor("Set up a server")
	tm.typ("5") // Help
	if code := tm.wait(); code != 0 {
		t.Fatalf("exit %d:\n%s", code, tm.text())
	}
	tm.restored()
	if !strings.Contains(tm.raw(), "Exit codes:") {
		t.Fatalf("no usage after Help:\n%s", tm.text())
	}
}

// Ctrl+C on the home menu: out, 130, the terminal given back.
func TestHomeMenuCtrlC(t *testing.T) {
	sb := setuptest.New(t)
	sb.Set("SB_ADDR", "http://127.0.0.1:9")
	tm := start(t, sb, 80, 24)
	tm.waitFor("Set up a server")
	tm.typ("\x03")
	if code := tm.wait(); code != 130 {
		t.Fatalf("exit %d:\n%s", code, tm.text())
	}
	tm.restored()
}

// plainRun runs the real swbctl in the sandbox without a terminal (stdin /dev/null).
func plainRun(t *testing.T, sb *setuptest.Sandbox, args ...string) (int, string) {
	t.Helper()
	sb.NativeCPU(t)
	cmd := exec.Command(swbctlBin, args...)
	cmd.Env = sb.Env()
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

// The embedded setup-host.sh itself (no scripted scenario), run by the real swbctl over the
// fake ssh: it runs the copied swbctl's `version` and `version --compare`, installs it, and a
// second run goes on from there. A dev build can't be ordered ("unknown"), so it is replaced.
func TestRealScriptWithRealBinary(t *testing.T) {
	sb := setuptest.New(t)
	sb.Switch(t, "nopasswd", "")
	sb.InstallDocker(t)
	for run := 1; run <= 2; run++ {
		code, out := plainRun(t, sb, "setup", "server", "me@box", "--network", "local", "--yes")
		if code != 0 || !strings.Contains(out, "Switchboard is ready: http://127.0.0.1:7777") {
			t.Fatalf("run %d: exit %d\n%s\n%s", run, code, out, sb.Logs())
		}
		if !strings.Contains(out, "Running dev") {
			t.Fatalf("run %d: the installed version isn't the copied swbctl's:\n%s", run, out)
		}
	}
	installed, _ := os.ReadFile(filepath.Join(sb.Remote, ".local/bin/swbctl"))
	self, _ := os.ReadFile(swbctlBin)
	if len(installed) == 0 || !bytes.Equal(installed, self) {
		t.Fatalf("~/.local/bin/swbctl on the remote isn't this swbctl (%d bytes)", len(installed))
	}
	if !strings.Contains(sb.Read("remote/.config/systemd/user/switchboard.service"), "ExecStart=%h/.local/bin/swbctl serve -addr 127.0.0.1:7777 -network local") {
		t.Fatal("no switchboard.service running swbctl serve")
	}
}

// A mesh server: the script asks the copied swbctl's own `network check` about the interface
// before anything is installed; an interface this computer doesn't have is refused by it.
func TestRealScriptMeshAsksNetworkCheck(t *testing.T) {
	sb := setuptest.New(t)
	sb.Switch(t, "nopasswd", "")
	sb.InstallDocker(t)
	code, out := plainRun(t, sb, "setup", "server", "me@box", "--network", "mesh", "--iface", "wgsbtest9", "--yes")
	// (the words are network check's own, without its "error: " prefix)
	if code == 0 || !strings.Contains(out, "[fail] The mesh: wgsbtest9 isn't there or has no address yet") || strings.Contains(out, "error: ") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(sb.Remote, ".local/bin/swbctl")); err == nil {
		t.Fatal("installed beside a refused network")
	}
}
