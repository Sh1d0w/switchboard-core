package plain

import (
	"context"
	"io"
	"os"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// input is the one reader of In: its lines go to the question asked last that still waits
// (Tailnet Lock's question waits on its own goroutine while the setup goes on, and sudo may
// be asked meanwhile: they never both read). A line is read only while a question waits (no
// more of stdin is taken than is asked for); one whose question was withdrawn meanwhile is
// dropped, never taken as the next question's answer (a late "y" isn't a sudo password). The
// terminal's echo is off while the question waiting is a secret.
type input struct {
	in      io.Reader
	tty     *os.File // In, when it is a terminal (for the echo)
	out     io.Writer
	mu      sync.Mutex
	waiting []*waiter  // the last one gets the next line
	wake    *sync.Cond // a question waits
	started bool
	eof     bool
	closed  bool
	echoOff func() // restores the echo, while it is off
}

type waiter struct {
	got    chan []byte   // closed at the end of In
	gone   chan struct{} // closed when the question is withdrawn
	tag    string
	secret bool
	again  string
}

func newInput(in io.Reader, out io.Writer) *input {
	i := &input{in: in, out: out}
	i.wake = sync.NewCond(&i.mu)
	if f, ok := in.(*os.File); ok && ui.IsTerminal(f) {
		i.tty = f
	}
	return i
}

// line shows q, the question's last line, and waits for the next line for it: ok false at
// the end of In or when ctx ends. (q is shown once the question waits: a line typed after it
// is this question's; it is shown again when another question asked meanwhile is answered.)
func (i *input) line(ctx context.Context, tag string, secret bool, q string) ([]byte, bool) {
	w := &waiter{got: make(chan []byte, 1), gone: make(chan struct{}), tag: tag, secret: secret, again: q}
	i.mu.Lock()
	if i.eof {
		i.mu.Unlock()
		return nil, false
	}
	i.waiting = append(i.waiting, w)
	i.echo()
	if !i.started {
		i.started = true
		go i.read()
	}
	i.wake.Signal()
	i.mu.Unlock()
	io.WriteString(i.out, q)
	select {
	case b, ok := <-w.got:
		return b, ok
	case <-w.gone:
		return nil, false
	case <-ctx.Done():
		i.mu.Lock()
		i.drop(w)
		i.mu.Unlock()
		select { // (a line that came meanwhile)
		case b := <-w.got:
			ui.Zero(b)
		default:
		}
		return nil, false
	}
}

func (i *input) read() {
	defer ui.Recover()
	for {
		i.mu.Lock()
		for len(i.waiting) == 0 && !i.closed {
			i.wake.Wait()
		}
		if i.closed {
			i.mu.Unlock()
			return
		}
		i.mu.Unlock()
		b, owner, err := i.next()
		i.mu.Lock()
		if err != nil {
			i.eof = true
			for _, w := range i.waiting {
				close(w.got)
			}
			i.waiting = nil
			i.echo()
			i.mu.Unlock()
			return
		}
		if owner != nil && i.waits(owner) {
			owner.got <- b
			i.drop(owner)
		} else { // (typed for a question withdrawn meanwhile: never another one's answer)
			ui.Zero(b)
		}
		i.mu.Unlock()
	}
}

// next reads a line. Its owner is the question waiting last when its first byte came (on a
// terminal: when Enter was pressed), so a line typed for a question that is then withdrawn
// never goes to one asked after it.
func (i *input) next() (line []byte, owner *waiter, err error) {
	first := make([]byte, 1)
	for {
		n, err := i.in.Read(first)
		if n == 1 {
			break
		}
		if err != nil {
			return nil, nil, err
		}
	}
	i.mu.Lock()
	if n := len(i.waiting); n > 0 {
		owner = i.waiting[n-1]
	}
	i.mu.Unlock()
	if first[0] == '\n' {
		return []byte{}, owner, nil
	}
	rest, err := ui.ReadLine(i.in)
	if err != nil { // (a last line without a newline)
		rest = nil
	}
	if first[0] != '\r' {
		line = append(line, first[0])
	}
	line = append(line, rest...)
	ui.Zero(rest)
	ui.Zero(first)
	return line, owner, nil
}

// waits says whether w still waits (mu held).
func (i *input) waits(w *waiter) bool {
	for _, x := range i.waiting {
		if x == w {
			return true
		}
	}
	return false
}

// drop takes w off the waiting list (mu held).
func (i *input) drop(w *waiter) {
	for k, x := range i.waiting {
		if x == w {
			i.waiting = append(i.waiting[:k], i.waiting[k+1:]...)
			break
		}
	}
	i.echo()
}

// withdraw takes the questions tagged tag off the waiting list at once (their line, if one
// came, is dropped).
func (i *input) withdraw(tag string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, w := range append([]*waiter(nil), i.waiting...) {
		if w.tag != tag {
			continue
		}
		i.drop(w)
		select { // (its line, if one came: dropped with it)
		case b := <-w.got:
			ui.Zero(b)
		default:
		}
		close(w.gone)
	}
}

// resume shows the question waiting now again, after another one was answered over it.
func (i *input) resume() {
	i.mu.Lock()
	again := ""
	if n := len(i.waiting); n > 0 {
		again = i.waiting[n-1].again
	}
	i.mu.Unlock()
	if again != "" {
		io.WriteString(i.out, "\n"+again)
	}
}

// echo is off while a secret waits, on otherwise (mu held).
func (i *input) echo() {
	secret := len(i.waiting) > 0 && i.waiting[len(i.waiting)-1].secret
	switch {
	case secret && i.echoOff == nil && i.tty != nil:
		if restore, err := ui.NoEcho(i.tty); err == nil {
			i.echoOff = restore
		}
	case !secret && i.echoOff != nil:
		i.echoOff()
		i.echoOff = nil
	}
}

// close puts the echo back (the view ends; a reader still blocked on In stays so: In is the
// process's stdin).
func (i *input) close() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.echoOff != nil {
		i.echoOff()
		i.echoOff = nil
	}
	i.closed = true
	i.wake.Broadcast()
}
