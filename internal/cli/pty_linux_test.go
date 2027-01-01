package cli

import (
	"context"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
)

// A bug in the engine (a panic) while the terminal UI is up: said on the screen, exit 1, and
// the terminal given back as it was.
func TestEnginePanicRestoresTheTerminal(t *testing.T) {
	sb := setuptest.New(t)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	pty.Setsize(ptmx, &pty.Winsize{Cols: 80, Rows: 24})
	before, _ := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	out := &lockedBuf{}
	go io.Copy(out, ptmx)
	deps := setup.Deps{Env: sb.Env(), Host: setup.OSHost{}, SelfArch: runtime.GOARCH, PollEvery: time.Hour, SSHHosts: func() []string { return nil },
		NewTransport: func(string) setup.Transport { panic("injected") }}
	done := make(chan int, 1)
	go func() {
		done <- runSetup(context.Background(), &Env{Stdin: tty, Stdout: tty, Stderr: tty, Getenv: func(k string) string { return map[string]string{"TERM": "xterm-256color"}[k] }}, []string{"server", "me@box", "--network", "local"}, setupHooks{deps: &deps, signals: make(chan os.Signal)})
	}()
	for i := 0; !strings.Contains(out.String(), "please report it"); i++ { // (the error screen is up)
		if i > 1000 {
			t.Fatalf("no error screen:\n%q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	ptmx.Write([]byte("\r")) // (close the error screen)
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
	after, _ := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if after.Lflag != before.Lflag || after.Iflag != before.Iflag || after.Oflag != before.Oflag {
		t.Fatalf("termios %#x/%#x/%#x, was %#x/%#x/%#x", after.Lflag, after.Iflag, after.Oflag, before.Lflag, before.Iflag, before.Oflag)
	}
	drainPty(t, tty, out)
	if s := out.String(); !strings.Contains(s, "internal error: injected") || strings.LastIndex(s, "\x1b[?1049l") < strings.LastIndex(s, "\x1b[?1049h") {
		t.Fatalf("output %q", s[max(0, len(s)-600):])
	}
}

// waitUntil polls cond until it holds, failing the test after 10 s.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// drainPty waits until everything written to tty so far has been copied into out: a mark
// written now arrives after it (an OSC, which a terminal ignores).
func drainPty(t *testing.T, tty *os.File, out *lockedBuf) {
	t.Helper()
	const mark = "\x1b]777;sb-drained\x07"
	if _, err := tty.Write([]byte(mark)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the terminal's output", func() bool { return strings.Contains(out.String(), mark) })
}

type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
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
