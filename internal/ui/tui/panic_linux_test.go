package tui

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// A bug in the view (a panic in the model): the terminal is given back as it was and Run
// returns an error, the stream still read to its end.
func TestPanicRestoresTheTerminal(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	pty.Setsize(ptmx, &pty.Winsize{Cols: 80, Rows: 24})
	go io.Copy(io.Discard, ptmx)
	before, _ := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	events := make(chan ui.Event, 4)
	events <- ui.Event{Type: ui.EventPlan, Plan: []ui.PlanStep{{ID: "os", Title: "Checking the system"}}}
	events <- ui.Event{Type: ui.EventStep} // (no Step: the model dereferences nil)
	events <- ui.Event{Type: ui.EventDone}
	close(events)
	done := make(chan error, 1)
	go func() {
		done <- (&Renderer{In: tty, Out: tty}).Run(context.Background(), events, make(chan ui.Answer, 1))
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error from a panic")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
	after, _ := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if after.Lflag != before.Lflag || after.Iflag != before.Iflag {
		t.Fatalf("termios %#x/%#x, was %#x/%#x", after.Lflag, after.Iflag, before.Lflag, before.Iflag)
	}
}

// A panic in another goroutine of the setup (the engine's, a reader's: they defer
// ui.Recover) while the terminal UI runs: the program still ends with the panic, but gives
// the terminal back first (run in a child process on a pty).
func TestPanicElsewhereRestoresTheTerminal(t *testing.T) {
	if os.Getenv("SB_TUI_PANIC_CHILD") == "1" {
		events := make(chan ui.Event, 4)
		events <- ui.Event{Type: ui.EventPlan, Plan: []ui.PlanStep{{ID: "os", Title: "Checking the system"}}}
		go func() {
			defer ui.Recover()
			// (once the screen has the terminal: echo off. A screen that never takes it panics with
			// other words, which the parent reports.)
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if tio, err := unix.IoctlGetTermios(0, unix.TCGETS); err == nil && tio.Lflag&unix.ECHO == 0 {
					break
				}
				if time.Now().After(deadline) {
					panic("the screen never took the terminal")
				}
			}
			panic("a bug elsewhere")
		}()
		(&Renderer{In: os.Stdin, Out: os.Stdout}).Run(context.Background(), events, make(chan ui.Answer, 1))
		return
	}
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	pty.Setsize(ptmx, &pty.Winsize{Cols: 80, Rows: 24})
	var screen syncBuffer
	go io.Copy(&screen, ptmx)
	before, _ := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	cmd := exec.Command(os.Args[0], "-test.run=^TestPanicElsewhereRestoresTheTerminal$")
	cmd.Env = append(os.Environ(), "SB_TUI_PANIC_CHILD=1")
	cmd.Stdin, cmd.Stdout = tty, tty
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	werr := make(chan error, 1)
	go func() { werr <- cmd.Wait() }()
	select {
	case err := <-werr:
		if err == nil || !strings.Contains(stderr.String(), "a bug elsewhere") {
			t.Fatalf("the child ended %v:\n%s", err, stderr.String())
		}
	case <-time.After(20 * time.Second):
		cmd.Process.Kill()
		t.Fatal("the child still runs")
	}
	after, _ := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if after.Lflag != before.Lflag || after.Iflag != before.Iflag {
		t.Fatalf("termios %#x/%#x, was %#x/%#x", after.Lflag, after.Iflag, before.Lflag, before.Iflag)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
