package plain

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// ioctl runs an ioctl on f's descriptor.
func ioctl(f *os.File, req uintptr, arg unsafe.Pointer) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var e syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, e = syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	}); err != nil {
		return err
	}
	if e != 0 {
		return e
	}
	return nil
}

// unread is how many bytes f has that no one has read yet (FIONREAD).
func unread(t *testing.T, f *os.File) int {
	var n int32
	if err := ioctl(f, syscall.TIOCINQ, unsafe.Pointer(&n)); err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// openPTY is a new pseudo-terminal: the side a person types on (master) and swbctl's stdin.
func openPTY(t *testing.T) (master, tty *os.File) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal here: %v", err)
	}
	var unlock int32
	var n uint32
	if err := ioctl(master, syscall.TIOCSPTLCK, unsafe.Pointer(&unlock)); err != nil {
		master.Close()
		t.Fatal(err)
	}
	if err := ioctl(master, syscall.TIOCGPTN, unsafe.Pointer(&n)); err != nil {
		master.Close()
		t.Fatal(err)
	}
	tty, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		t.Fatal(err)
	}
	return master, tty
}

// waitFor waits until cond, failing with what after a while.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// lateLine runs the probe's sequence on in: the Tailnet Lock question is asked, then
// withdrawn (its request ended); late is typed for it; sudo is asked; then rest is typed, and
// after shows (the number of sudo prompts it waits for) "hunter2\n". sudo must get hunter2.
func lateLine(t *testing.T, in *os.File, typ func(string), typed func(string), late, rest string, after int) {
	sign := ui.NewPrompt("sign", "--sign-here", ui.KindConfirm, "Sign box from this computer?")
	sign.Optional = true
	sudo := ui.NewPrompt("sudo", "--sudo-stdin", ui.KindSecret, "Password for sudo on box")
	out := &syncBuf{}
	r := &Renderer{Out: out, In: in, Prompts: true}
	ch := make(chan ui.Event, 4)
	answers := make(chan ui.Answer, 4)
	done := make(chan struct{})
	go func() { r.Run(context.Background(), ch, answers); close(done) }()
	defer func() { close(ch); <-done }()
	ch <- ui.Event{Type: ui.EventNeed, Need: &sign}
	waitFor(t, "the sign question", func() bool { return strings.Contains(out.String(), "[y/N]: ") })
	ch <- ui.Event{Type: ui.EventSign, Sign: &ui.Sign{}} // (the request ended: withdrawn)
	ch <- ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: "tailscale", State: ui.StateOK}}
	waitFor(t, "the withdrawal", func() bool { return strings.Contains(out.String(), "[ok]") })
	typ(late)
	typed(late)
	ch <- ui.Event{Type: ui.EventNeed, Need: &sudo}
	prompt := "(not shown as you type): "
	waitFor(t, "the sudo question", func() bool { return strings.Contains(out.String(), prompt) })
	typ(rest)
	waitFor(t, "the sudo question again", func() bool { return strings.Count(out.String(), prompt) >= after })
	typ("hunter2\n")
	var a ui.Answer
	select {
	case a = <-answers:
	case <-time.After(10 * time.Second):
		t.Fatalf("no answer:\n%s", out.String())
	}
	if a.ID != "sudo" || string(a.Secret) != "hunter2" {
		t.Fatalf("sudo got %+v (%q)", a, a.Secret)
	}
	select {
	case a := <-answers:
		t.Fatalf("another answer: %+v", a)
	default:
	}
}

// The probe's sequence on a pipe: a late "y", read before sudo is asked, is dropped, never
// the password, even when its line ends after sudo was asked. (stdin is read only by the
// view: a byte read is one the view has taken, with its owner, before it shows another
// question.)
func TestLateLineIsntTheSudoPassword(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	typ := func(s string) {
		if _, err := pw.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	read := func(string) { // the view has read it
		waitFor(t, "the late line to be read", func() bool { return unread(t, pr) == 0 })
	}
	lateLine(t, pr, typ, read, "y", "\n", 1)
}

// The same on a terminal: what was typed for the withdrawn question and not read yet is
// dropped when sudo is asked (the echo goes off), whether it was entered before sudo was asked
// or only begun ("y" typed, Enter pressed after: an empty line, asked again).
func TestLateTypedLineIsntTheSudoPassword(t *testing.T) {
	for _, c := range []struct {
		name, late, rest string
		prompts          int
	}{
		{"entered before", "y\n", "", 1},
		{"begun before, entered after", "y", "\n", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			master, tty := openPTY(t)
			defer tty.Close()
			defer master.Close()
			echo := &syncBuf{} // (what the terminal shows of the typing)
			go func() {
				b := make([]byte, 256)
				for {
					n, err := master.Read(b)
					echo.Write(b[:n])
					if err != nil {
						return
					}
				}
			}()
			typ := func(s string) {
				if _, err := master.WriteString(s); err != nil {
					t.Fatal(err)
				}
			}
			typed := func(s string) { // the terminal has it (echoed)
				waitFor(t, "the echo of the late line", func() bool { return strings.Contains(echo.String(), "y") })
			}
			lateLine(t, tty, typ, typed, c.late, c.rest, c.prompts)
		})
	}
}
