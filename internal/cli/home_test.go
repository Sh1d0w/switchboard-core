package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// `swbctl setup` is in the registry: its usage, and with no terminal a missing answer is exit
// 2 naming the flag (nothing ran).
func TestSetupRegistered(t *testing.T) {
	sb := setuptest.New(t)
	t.Setenv("HOME", sb.Home)
	if code, out, _ := runMain(t, "setup", "--help"); code != 0 || !strings.Contains(out, "swbctl setup server --here") {
		t.Fatalf("--help: %d %q", code, out)
	}
	code, out, errs := runMain(t, "setup", "server", "me@box")
	if code != ExitUsage || !strings.Contains(out+errs, "pass --network") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if sb.Log("ssh") != "" {
		t.Fatal("ssh ran")
	}
	if !strings.Contains(Usage(), "130 interrupted") || !strings.Contains(Usage(), "10 needs sudo") {
		t.Fatal("the usage's exit codes lack setup's")
	}
}

// homeEnv is a terminal for `swbctl` alone: a pty as stdin and stdout.
func homeEnv(t *testing.T, getenv map[string]string) (*Env, *os.File) {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	t.Cleanup(func() { ptmx.Close(); tty.Close() })
	pty.Setsize(ptmx, &pty.Winsize{Cols: 80, Rows: 24})
	go io.Copy(io.Discard, ptmx)
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	return &Env{Stdin: tty, Stdout: tty, Stderr: errf, Getenv: func(k string) string { return getenv[k] }}, ptmx
}

func stubHome(t *testing.T, up bool, choose string) *ui.Prompt {
	t.Helper()
	oldH, oldM, oldA := homeHealth, homeMachines, homeAsk
	t.Cleanup(func() { homeHealth, homeMachines, homeAsk = oldH, oldM, oldA })
	homeHealth = func(context.Context) (string, bool) { return "0.2.0", up }
	homeMachines = func() (int, int, bool) { return 1, 2, true }
	var asked ui.Prompt
	homeAsk = func(_ context.Context, _ *Env, p ui.Prompt) string { asked = p; return choose }
	return &asked
}

// On a terminal: the menu, under a line about the server; Help prints the usage. Without a
// terminal, `swbctl` alone prints the usage as it always has.
func TestHomeMenu(t *testing.T) {
	asked := stubHome(t, true, "help")
	env, _ := homeEnv(t, map[string]string{"TERM": "xterm-256color"})
	if !homeWanted(env) {
		t.Fatal("a terminal, and no home")
	}
	out, _ := os.CreateTemp(t.TempDir(), "out")
	env.Stdout = out // (the choice's output, read back; the menu itself is stubbed)
	if err := homeEntry(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if asked.ID != ui.PromptHome || !strings.Contains(asked.Title, base) || asked.Help != "Running 0.2.0 · 1 of 2 machines online" || len(asked.Options) != 5 {
		t.Fatalf("asked %+v", asked)
	}
	b, _ := os.ReadFile(out.Name())
	if !strings.Contains(string(b), "Exit codes:") {
		t.Fatalf("help printed %q", b)
	}
	for _, g := range []map[string]string{{"TERM": "dumb"}, {"CI": "true", "TERM": "xterm"}} {
		env, _ := homeEnv(t, g)
		if homeWanted(env) {
			t.Fatalf("%v: home wanted", g)
		}
	}
	if code, out, _ := runMain(t); code != 0 || !strings.Contains(out, "Exit codes:") {
		t.Fatalf("no terminal: %d %q", code, out)
	}
}

// No server known here (no SB_ADDR, nothing on 7777): the first-run wizard, not the menu.
func TestHomeFirstRunIsTheWizard(t *testing.T) {
	asked := stubHome(t, false, "")
	sb := setuptest.New(t)
	t.Setenv("HOME", sb.Home)
	// stdin not a terminal (the wizard then can't ask: exit 2 naming what to pass)
	in, _ := os.Open(os.DevNull)
	defer in.Close()
	out, _ := os.CreateTemp(t.TempDir(), "out")
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	err := homeEntry(context.Background(), &Env{Stdin: in, Stdout: out, Stderr: errf, Getenv: func(string) string { return "" }})
	o, _ := os.ReadFile(out.Name())
	e, _ := os.ReadFile(errf.Name())
	if exitCode(err, io.Discard) != ExitUsage || !strings.Contains(string(o)+string(e), "server --here, server <ssh-target> or machine <ssh-target>") {
		t.Fatalf("%v\n%s%s", err, o, e)
	}
	if asked.ID != "" {
		t.Fatal("the menu was shown")
	}
	if sb.Log("ssh") != "" {
		t.Fatal("ssh ran")
	}
}

// --sudo-stdin on a terminal: read without echo, the question on stderr.
func TestSudoStdinOnATerminalIsNotEchoed(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	oldOut := secretOut
	secretOut = tty
	defer func() { secretOut = oldOut }()
	seen := &lockedBuf{}
	go io.Copy(seen, ptmx)
	got := make(chan []byte, 1)
	go func() { got <- readSecretLine(tty, "sudo password") }()
	waitUntil(t, "the question, with echo off", func() bool { // (typed only then, as a person would)
		tio, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
		return strings.Contains(seen.String(), "(not shown as you type)") && err == nil && tio.Lflag&unix.ECHO == 0
	})
	ptmx.Write([]byte("hunter2\r"))
	select {
	case b := <-got:
		if string(b) != "hunter2" {
			t.Fatalf("read %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no line read")
	}
	drainPty(t, tty, seen)
	if s := seen.String(); strings.Contains(s, "hunter2") || !strings.Contains(s, "Sudo password (not shown as you type)") {
		t.Fatalf("terminal showed %q", s)
	}
}
