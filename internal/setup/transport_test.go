package setup_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// A host key remembered for the first time (accept-new) is said on the connect step.
func TestNewHostKeyIsSaid(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "new-host", "")
	h.sb.Scenario(t, happyServer)
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	w := stepWarnings(ev, "connect")
	if len(w) != 1 || !strings.Contains(w[0], "hadn't seen me@box before") || !strings.Contains(w[0], "Permanently added 'box' (ED25519)") ||
		!strings.Contains(w[0], "ssh-keygen -F me@box") {
		t.Fatalf("connect warnings %q", w)
	}
}

// A swbctl.sig left in the setup's folder there by an earlier run that stopped is gone before
// this run copies (or doesn't copy) its own.
func TestStaleCopiedSigRemoved(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.InstallDocker(t)
	h.deps.Releases.(*fakeReleases).sig = nil // (none sent this time)
	d := filepath.Join(h.sb.Remote, setup.RemoteDir)
	os.MkdirAll(d, 0o700)
	os.WriteFile(filepath.Join(d, "swbctl.sig"), []byte("left over\n"), 0o644)
	if _, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if h.sb.Read(remoteSig) != "" {
		t.Fatal("the left-over swbctl.sig was installed")
	}
}

// Ctrl+C over SSH: what the script started there, in its own process group (setsid), is ended
// with a second connection; it doesn't run on.
func TestStopEndsTheRemoteRun(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, `IFS= read -r pw
setsid sh -c 'echo $$ > "$HOME/.cache/switchboard-setup/run.pid"; echo $$ > "$SB_FAKE/detached.pid"; exec sleep 60 >/dev/null 2>&1' &
while [ ! -s "$HOME/.cache/switchboard-setup/run.pid" ]; do sleep 0.05; done
echo "@step os ok Linux, x86_64"
echo "@step docker run Docker"
wait
`)
	ctx, cancel := context.WithCancel(context.Background())
	h.ctx = ctx
	h.onEvent = cancelAt("docker", cancel)
	_, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if code(err) != ui.ExitInterrupted {
		t.Fatalf("exit %d", code(err))
	}
	if !strings.Contains(h.sb.Log("ssh"), setup.StopCommand) {
		t.Fatalf("no stop sent:\n%s", h.sb.Log("ssh"))
	}
	pid := strings.TrimSpace(h.sb.Read("fake/detached.pid"))
	for i := 0; ; i++ { // (the signal is sent; the process takes a moment to go)
		st, err := os.ReadFile("/proc/" + pid + "/stat")
		if err != nil || strings.Contains(string(st), ") Z") {
			break
		}
		if i > 100 {
			t.Fatalf("the remote run (%s) still runs", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(h.sb.Remote, setup.RemoteDir, setup.RunPID)); err == nil {
		t.Fatal("run.pid was left")
	}
}

// The same with the real setup-host.sh: it runs under setsid -w, keeps run.pid, and a stop
// mid-step (a package install that hangs) ends the script and what it started; its own
// cleanup runs (the TERM trap: its temporary folder goes, run.pid too).
func TestStopEndsTheRealScript(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.WriteBin(t, "pacman", "#!/bin/sh\necho $$ > \"$SB_FAKE/pacman.pid\"\nexec sleep 60 >/dev/null 2>&1\n")
	tmp := filepath.Join(h.sb.Fake, "tmp")
	os.MkdirAll(tmp, 0o755)
	if mk, err := os.Readlink(filepath.Join(h.sb.Bin, "mktemp")); err == nil { // (the script's temporary folder, where the test sees it)
		h.sb.WriteBin(t, "mktemp", "#!/bin/sh\n[ \"$*\" = -d ] && exec "+mk+" -d -p \"$SB_FAKE/tmp\"\nexec "+mk+" \"$@\"\n")
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.ctx = ctx
	h.onEvent = func(e ui.Event) {
		if e.Type == ui.EventStep && e.Step.ID == "git" && e.Step.State == ui.StateRun {
			for i := 0; h.sb.Read("fake/pacman.pid") == "" && i < 500; i++ { // (the install has started)
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}
	}
	_, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	if code(err) != ui.ExitInterrupted {
		t.Fatalf("exit %d\n%s", code(err), h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("ssh"), "exec setsid -w sh") || !strings.Contains(h.sb.Log("ssh"), setup.StopCommand) {
		t.Fatalf("not run under setsid, or no stop sent:\n%s", h.sb.Log("ssh"))
	}
	pid := strings.TrimSpace(h.sb.Read("fake/pacman.pid"))
	if pid == "" {
		t.Fatal("the install never started")
	}
	for i := 0; ; i++ {
		st, err := os.ReadFile("/proc/" + pid + "/stat")
		left, _ := os.ReadDir(tmp)
		if (err != nil || strings.Contains(string(st), ") Z")) && len(left) == 0 {
			break
		}
		if i > 200 {
			t.Fatalf("still there: the install (%s) or the script's temporary folder %v", pid, left)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(h.sb.Remote, setup.RemoteDir, setup.RunPID)); err == nil {
		t.Fatal("run.pid was left")
	}
}

// The stop command signals only a pid made of digits, never 0 or 1 (kill is a recording
// function here: nothing is signalled).
func TestStopCommandGuardsThePid(t *testing.T) {
	for _, c := range [][2]string{
		{"12345\n", "kill -TERM -- -12345"}, // (first: the function does stand in for kill)
		{"", ""}, {"1", ""}, {"0", ""}, {"007", ""}, {"-1", ""}, {"12 34", ""}, {"1;reboot", ""}, {"$(id)", ""},
	} {
		pid, want := c[0], c[1]
		home := t.TempDir()
		d := filepath.Join(home, setup.RemoteDir)
		os.MkdirAll(d, 0o700)
		os.WriteFile(filepath.Join(d, setup.RunPID), []byte(pid), 0o600)
		log := filepath.Join(home, "kill.log")
		cmd := exec.Command("sh", "-c", `kill() { echo "kill $*" >> "$LOG"; return 0; }; `+setup.StopCommand)
		cmd.Dir, cmd.Env = home, []string{"LOG=" + log, "PATH=" + os.Getenv("PATH")}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%q: %v %s", pid, err, out)
		}
		got, _ := os.ReadFile(log)
		if strings.TrimSpace(string(got)) != want {
			t.Fatalf("run.pid %q: %q, want %q", pid, got, want)
		}
		if _, err := os.Stat(filepath.Join(d, setup.RunPID)); err == nil {
			t.Fatalf("run.pid %q left", pid)
		}
	}
}

// The script's own trap: a TERM to the script alone (not its group) still ends what it
// started, when it leads its process group (setsid), and its cleanup runs. The trap is taken
// from setup-host.sh as it is.
func TestScriptTrapEndsItsChildren(t *testing.T) {
	src := string(setup.Script)
	i, j := strings.Index(src, "stopped() {"), strings.Index(src, "trap 'stopped 129' HUP")
	if i < 0 || j < 0 {
		t.Fatal("the trap isn't in setup-host.sh")
	}
	d := t.TempDir()
	script := "trap 'touch " + d + "/cleaned' EXIT\n" + src[i:j] + "trap 'stopped 129' HUP\n" +
		"sleep 60 & echo $! > " + d + "/child\necho $$ > " + d + "/pid\nwait\n"
	os.WriteFile(filepath.Join(d, "s.sh"), []byte(script), 0o644)
	cmd := exec.Command("setsid", "sh", filepath.Join(d, "s.sh"))
	if err := cmd.Start(); err != nil {
		t.Skipf("no setsid: %v", err)
	}
	read := func(n string) string { b, _ := os.ReadFile(filepath.Join(d, n)); return strings.TrimSpace(string(b)) }
	for i := 0; read("pid") == "" || read("child") == ""; i++ {
		if i > 500 {
			t.Fatal("the script didn't start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pid, _ := strconv.Atoi(read("pid"))
	syscall.Kill(pid, syscall.SIGTERM) // (the script only)
	cmd.Wait()
	if cmd.ProcessState.ExitCode() != 143 {
		t.Fatalf("exit %d", cmd.ProcessState.ExitCode())
	}
	if _, err := os.Stat(filepath.Join(d, "cleaned")); err != nil {
		t.Fatal("its cleanup didn't run")
	}
	child := read("child")
	for i := 0; ; i++ {
		st, err := os.ReadFile("/proc/" + child + "/stat")
		if err != nil || strings.Contains(string(st), ") Z") {
			break
		}
		if i > 200 {
			t.Fatalf("its child %s still runs", child)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
