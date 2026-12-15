package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Take control of a chat's browser (browser-sidecar plan §13; client-contract.md "Take
// control"). This server holds the lease: one holder per browser, keyed by the live stream
// it took control from (the viewer id in that stream's first M), never stolen; it ends when
// the holder hands back, when its stream has been gone for 10 s (a reconnect takes it again
// with its token), after 5 minutes without input, when the browser stops or its machine's
// agent goes. Every viewer's stream gets the C record (who is in control) from here.
//
// The input goes to the browser's launcher as a stream that lasts as long as control does:
// this server's own browsers through the manager (chatweb.Manager.Control), a machine's by a
// "control" command after which the machine dials out for the stream (GET
// /machine/v1/t/{tid}/input/{cid}, the mirror of the screen's upload). Each message is
// parsed, bounded and written again here (sidecar.ParseInput) and checked again beside the
// browser; none is queued past a few, none is logged (it can hold passwords), none reaches a
// model. The agent is told in fixed words when control is taken and handed back, and its
// own input on the page is refused meanwhile (chatweb/control.go). No tool of any model's
// maps to these routes.

// Take control's refusals (the API maps them; the words are the user's).
var (
	ErrControlHeld      error = resErr{"another viewer is in control", store.ErrConflict}
	ErrControlGone      error = resErr{"you're not in control", store.ErrConflict}
	ErrControlNoViewer        = errors.New("watch the browser first")
	ErrControlUnoffered       = errors.New("this machine can't hand over its browser")
	ErrControlNoMachine       = errors.New("the browser's machine isn't answering")
	ErrInputTooFast           = errors.New("too fast")
	ErrInputTooMuchText       = errors.New("too much text at once")
)

// What the agent is told (fixed text: nothing of the page is in it).
const (
	browserTakenNote    = "[Switchboard] The user took control of this chat's browser. Don't click, type or navigate in it until they hand it back; reading the page and screenshots still work."
	browserHandBackNote = "[Switchboard] The user handed the browser back."
)

// Why control ended, as the holder's C record says it.
const (
	ctlByUser    = "you handed it back"
	ctlByIdle    = "5 minutes without input"
	ctlByViewer  = "your view of the browser closed"
	ctlByStop    = "the browser stopped"
	ctlByMachine = "the browser's machine isn't answering"
)

const (
	ctlStartWait = 15 * time.Second // the launcher (or the machine's dial) takes control within this
	ctlTick      = time.Second
	ctlSay       = 5 * time.Second  // the C record again while held
	ctlKeep      = 15 * time.Second // a keep-alive on the input stream
	ctlQueue     = 4                // messages waiting for the launcher (past them: 429)
)

// browserCtls is every browser's control and every viewer of a browser (mu).
type browserCtls struct {
	mu     sync.Mutex
	views  map[string]map[string]*ctlView // chat → viewer id → its stream
	leases map[string]*ctlLease           // chat → control
	waits  map[string]*ctlLease           // a machine's input stream to come → its lease
}

// ctlView is one viewer's stream of a browser.
type ctlView struct {
	id   string
	poke chan struct{} // a C record is due
	mine map[string]bool
	said string // why control ended, to say once (its holder's)
}

// ctlLease is one control of a browser.
type ctlLease struct {
	thread, machine string
	token, id       string // the holder's token; the id its log lines carry
	viewer          string
	cid             string
	ready           bool // the launcher has it (mu)
	readyC          chan struct{}
	dialedC         chan struct{} // closed when its machine dials for the stream
	goneAt          time.Time     // its stream went (zero: it's there)
	last            time.Time     // its last input (or the take)
	seq             int64
	rate            *sidecar.Rate
	text            *sidecar.TextBudget
	out             chan []byte // re-encoded messages for the launcher
	ctx             context.Context
	cancel          context.CancelFunc
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sameToken: a token an app sent is the lease's (compared in constant time).
func sameToken(sent, held string) bool {
	return sent != "" && subtle.ConstantTimeCompare([]byte(sent), []byte(held)) == 1
}

func (e *Engine) ctls() *browserCtls {
	c := &e.bctl
	if c.views == nil {
		c.views, c.leases, c.waits = map[string]map[string]*ctlView{}, map[string]*ctlLease{}, map[string]*ctlLease{}
	}
	return c
}

// browserView registers a viewer's stream of a chat's browser (until unview).
func (e *Engine) browserView(thread, id string) *ctlView {
	v := &ctlView{id: id, poke: make(chan struct{}, 1), mine: map[string]bool{}}
	c := &e.bctl
	c.mu.Lock()
	e.ctls()
	if c.views[thread] == nil {
		c.views[thread] = map[string]*ctlView{}
	}
	c.views[thread][id] = v
	c.mu.Unlock()
	return v
}

// browserUnview: a viewer's stream ended (its control, if it holds it, lapses after
// InputViewerGone unless it comes back).
func (e *Engine) browserUnview(thread string, v *ctlView) {
	c := &e.bctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if vs := c.views[thread]; vs != nil {
		delete(vs, v.id)
		if len(vs) == 0 {
			delete(c.views, thread)
		}
	}
	if l := c.leases[thread]; l != nil && l.viewer == v.id {
		l.goneAt = time.Now()
	}
}

// mineFn says whether a lease was this viewer's (its user lines read "you").
func (e *Engine) mineFn(v *ctlView) func(string) bool {
	return func(lease string) bool {
		e.bctl.mu.Lock()
		defer e.bctl.mu.Unlock()
		return v.mine[lease]
	}
}

// pokeViews: every viewer of a chat's browser gets a C record.
func (e *Engine) pokeViews(thread string) {
	c := &e.bctl
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.views[thread] {
		select {
		case v.poke <- struct{}{}:
		default:
		}
	}
}

// ctlState is a viewer's C record now (mu held).
func (c *browserCtls) stateLocked(thread string, v *ctlView, now time.Time) sidecar.BrowserControl {
	var st sidecar.BrowserControl
	if l := c.leases[thread]; l != nil && l.ready {
		st.Held, st.You = true, l.viewer == v.id
		st.IdleS = max(0, int((sidecar.InputIdle - now.Sub(l.last)).Seconds()))
	}
	if v.said != "" && !st.You {
		st.Reason, v.said = v.said, ""
	}
	return st
}

// ctlRecord writes a viewer's C record as it is now (lw: its stream).
func (e *Engine) ctlRecord(thread string, v *ctlView, lw *lockedFlusher) error {
	c := &e.bctl
	c.mu.Lock()
	st := c.stateLocked(thread, v, time.Now())
	c.mu.Unlock()
	b, _ := json.Marshal(st)
	return lw.record(sidecar.RecControl, b)
}

// ctlRecords writes a viewer's C records until ctx ends: one at each change, one every
// ctlSay (the stream's first is written before it: watchBrowser).
func (e *Engine) ctlRecords(ctx context.Context, thread string, v *ctlView, lw *lockedFlusher) {
	t := time.NewTicker(ctlSay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-v.poke:
		case <-t.C:
		}
		if e.ctlRecord(thread, v, lw) != nil {
			return
		}
	}
}

// browserHeld: a viewer is in control of the chat's browser.
func (e *Engine) browserHeld(thread string) bool {
	c := &e.bctl
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.leases[thread]
	return l != nil && l.ready
}

// browserControlOf is a browser's detail.control: "user" while a viewer is in control.
func (e *Engine) browserControlOf(thread string) string {
	if e.browserHeld(thread) {
		return "user"
	}
	return ""
}

// TakeBrowserControl gives a viewer control of a chat's browser (viewer: its stream's id;
// token: the one it holds, to take it back after a reconnect). It returns the token and the
// seconds left without input.
func (e *Engine) TakeBrowserControl(ctx context.Context, thread, viewer, token string) (string, int, error) {
	r, err := e.resourceOf(thread, KindBrowser)
	if err != nil {
		return "", 0, err
	}
	if r.State != ResRunning {
		return "", 0, ErrBrowserNotRunning
	}
	if c := e.browserCapabilityFor(r.MachineID); !c.Control {
		return "", 0, ErrControlUnoffered
	}
	now := time.Now()
	c := &e.bctl
	c.mu.Lock()
	e.ctls()
	v := c.views[thread][viewer]
	if v == nil {
		c.mu.Unlock()
		return "", 0, ErrControlNoViewer
	}
	if l := c.leases[thread]; l != nil {
		if sameToken(token, l.token) || l.viewer == viewer {
			// (its own again: a reconnect's new stream, or a second take; seq starts again)
			l.viewer, l.goneAt, l.seq = viewer, time.Time{}, 0
			v.mine[l.id] = true
			tok, idle, ready := l.token, int((sidecar.InputIdle - now.Sub(l.last)).Seconds()), l.readyC
			c.mu.Unlock()
			select {
			case <-ready:
			case <-l.ctx.Done():
				return "", 0, ErrBrowserNotRunning
			case <-ctx.Done():
				return "", 0, ctx.Err()
			}
			e.pokeViews(thread)
			return tok, max(idle, 0), nil
		}
		c.mu.Unlock()
		return "", 0, ErrControlHeld
	}
	lctx, cancel := context.WithCancel(e.bgCtx)
	l := &ctlLease{thread: thread, machine: r.MachineID, token: randHex(16), id: randHex(8), viewer: viewer, last: now,
		readyC: make(chan struct{}), dialedC: make(chan struct{}), rate: sidecar.NewRate(now), text: sidecar.NewTextBudget(now),
		out: make(chan []byte, ctlQueue), ctx: lctx, cancel: cancel}
	c.leases[thread] = l
	v.mine[l.id] = true
	c.mu.Unlock()
	if err := e.startControl(ctx, l); err != nil {
		e.endControl(l, "")
		return "", 0, err
	}
	c.mu.Lock()
	ok := c.leases[thread] == l
	l.ready = ok
	c.mu.Unlock()
	if !ok { // (it ended meanwhile: the browser stopped)
		return "", 0, ErrBrowserNotRunning
	}
	close(l.readyC)
	go e.watchControl(l)
	e.tellAgent(thread, browserTakenNote)
	e.pokeViews(thread)
	e.viewersChangedKind(thread, KindBrowser)
	return l.token, int(sidecar.InputIdle.Seconds()), nil
}

// startControl starts a lease's input stream to its launcher and waits until the launcher
// has control: this server's browser through the manager, a machine's by its "control"
// command, which answers once the machine has dialed for the stream and its launcher took it.
func (e *Engine) startControl(ctx context.Context, l *ctlLease) error {
	ready := make(chan struct{})
	ended := make(chan error, 1)
	if l.machine == store.LocalMachine {
		if e.webs == nil {
			return ErrControlNoMachine
		}
		pr, pw := io.Pipe()
		go func() {
			err := e.webs.Control(l.ctx, l.thread, pr, func() { close(ready) })
			pr.CloseWithError(io.EOF)
			ended <- err
			e.endControl(l, ctlByStop) // (the launcher let go: its browser stopped)
		}()
		go func() {
			_ = l.pump(l.ctx, pw, nil)
			pw.Close()
		}()
	} else {
		if !e.machineReady(ctx, l.machine) {
			return ErrControlNoMachine
		}
		l.cid = randHex(16)
		c := &e.bctl
		c.mu.Lock()
		c.waits[l.cid] = l
		c.mu.Unlock()
		cctx, cancel := context.WithTimeout(ctx, ctlStartWait)
		err := e.command(cctx, l.machine, "control", map[string]string{"thread_id": l.thread, "cid": l.cid})
		cancel()
		if err != nil {
			switch { // (the command's error is the machine's text)
			case strings.Contains(err.Error(), chatweb.ErrNotRunning.Error()):
				return ErrBrowserNotRunning
			case strings.Contains(err.Error(), chatweb.ErrControlHeld.Error()):
				return ErrControlHeld
			}
			return ErrControlNoMachine
		}
		// (the command answers once the launcher beside the browser has control, with the
		// stream the machine dialed for: BrowserInputStream. The viewer isn't told it is in
		// control before that.)
		select {
		case <-l.dialedC:
			return nil
		default:
			return ErrControlNoMachine
		}
	}
	select {
	case <-ready:
		return nil
	case err := <-ended:
		if errors.Is(err, chatweb.ErrControlHeld) {
			return ErrControlHeld
		}
		return ErrBrowserNotRunning
	case <-l.ctx.Done():
		return ErrBrowserNotRunning
	case <-time.After(ctlStartWait):
		return ErrControlNoMachine
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ctlGoneWhy is why a machine's input stream ended from its side: the browser stopped (as
// its machine last said), or the machine's agent went.
func (e *Engine) ctlGoneWhy(l *ctlLease) string {
	if r, err := e.resourceOf(l.thread, KindBrowser); err == nil && r.State == ResRunning {
		return ctlByMachine
	}
	return ctlByStop
}

// pump writes a lease's input stream to w (flush, when given, after each record): the lease's
// id, then its messages as they come, a keep-alive now and then, until the lease or ctx ends.
func (l *ctlLease) pump(ctx context.Context, w io.Writer, flush func() error) error {
	write := func(typ byte, p []byte) error {
		if err := sidecar.WriteRecord(w, typ, p); err != nil {
			return err
		}
		if flush != nil {
			return flush()
		}
		return nil
	}
	if err := write(sidecar.RecLease, []byte(l.id)); err != nil {
		return err
	}
	keep := time.NewTicker(ctlKeep)
	defer keep.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case b := <-l.out:
			if err := write(sidecar.RecInput, b); err != nil {
				return err
			}
		case <-keep.C:
			if err := write(sidecar.RecKeep, nil); err != nil {
				return err
			}
		}
	}
}

// BrowserInputStream serves a machine's dial for a lease's input stream (GET
// /machine/v1/t/{tid}/input/{cid}) until control ends. started is called before the first
// byte (the API's headers).
func (e *Engine) BrowserInputStream(ctx context.Context, m *store.Machine, thread, cid string, w io.Writer, flush func() error, started func()) error {
	c := &e.bctl
	c.mu.Lock()
	e.ctls()
	l := c.waits[cid]
	ok := l != nil && l.thread == thread && l.machine == m.ID
	if ok {
		delete(c.waits, cid) // (one stream per lease)
		close(l.dialedC)
	}
	c.mu.Unlock()
	if !ok {
		return errors.New("no control waits for this stream")
	}
	started()
	err := l.pump(ctx, w, flush)
	if l.ctx.Err() == nil { // (the machine's end went: its agent, or the browser, is gone)
		e.endControl(l, e.ctlGoneWhy(l))
	}
	return err
}

// ReleaseBrowserControl: the holder hands back (a token not in control: nothing to do).
func (e *Engine) ReleaseBrowserControl(thread, token string) {
	c := &e.bctl
	c.mu.Lock()
	l := c.leases[thread]
	mine := l != nil && sameToken(token, l.token)
	c.mu.Unlock()
	if mine {
		e.endControl(l, ctlByUser)
	}
}

// endControl ends a lease (reason: what its holder's C record says; "": a take that failed).
func (e *Engine) endControl(l *ctlLease, reason string) {
	c := &e.bctl
	c.mu.Lock()
	if c.leases[l.thread] != l {
		c.mu.Unlock()
		return
	}
	delete(c.leases, l.thread)
	if l.cid != "" {
		delete(c.waits, l.cid)
	}
	told := l.ready
	if v := c.views[l.thread][l.viewer]; v != nil && reason != "" && told {
		v.said = reason
	}
	l.ready = false
	c.mu.Unlock()
	l.cancel()
	if told {
		e.tellAgent(l.thread, browserHandBackNote)
	}
	e.pokeViews(l.thread)
	e.viewersChangedKind(l.thread, KindBrowser)
}

// watchControl ends a lease after InputIdle without input, or InputViewerGone after its
// stream went; it says the countdown in the C records meanwhile.
func (e *Engine) watchControl(l *ctlLease) {
	t := time.NewTicker(ctlTick)
	defer t.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case now := <-t.C:
			c := &e.bctl
			c.mu.Lock()
			current := c.leases[l.thread] == l
			idle := now.Sub(l.last) >= sidecar.InputIdle
			gone := !l.goneAt.IsZero() && now.Sub(l.goneAt) >= sidecar.InputViewerGone
			c.mu.Unlock()
			switch {
			case !current:
				return
			case l.machine != store.LocalMachine && !e.machineOnline(l.machine):
				// (offline, or its agent restarting: a stream to a machine that went quiet
				// would only fail at its next write)
				e.endControl(l, ctlByMachine)
				return
			case gone:
				e.endControl(l, ctlByViewer)
				return
			case idle:
				e.endControl(l, ctlByIdle)
				return
			}
		}
	}
}

// BrowserInput takes one input message of the holder's (client-contract.md): seq not above
// the last one taken is dropped (nil: a retry), m is the picture its coordinates belong to.
func (e *Engine) BrowserInput(thread, token string, seq, m int64, events json.RawMessage) error {
	now := time.Now()
	c := &e.bctl
	c.mu.Lock()
	l := c.leases[thread]
	if l == nil || !l.ready || !sameToken(token, l.token) {
		c.mu.Unlock()
		return ErrControlGone
	}
	if seq <= l.seq {
		c.mu.Unlock()
		return nil
	}
	if !l.rate.Take(now) {
		c.mu.Unlock()
		return ErrInputTooFast
	}
	c.mu.Unlock()
	evs, text, err := sidecar.ParseInput(events)
	if err != nil || m < 0 {
		return sidecar.ErrInput
	}
	b := sidecar.EncodeInput(sidecar.InputMsg{M: m, Events: evs})
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leases[thread] != l || !l.ready {
		return ErrControlGone
	}
	if seq <= l.seq {
		return nil
	}
	if len(l.out) == cap(l.out) { // (never queued past a few; nothing of the text budget taken)
		return ErrInputTooFast
	}
	if !l.text.Take(now, text) {
		return ErrInputTooMuchText
	}
	l.out <- b // (mu held, and only this writes to it: there is room)
	l.seq, l.last = seq, now
	return nil
}

// lockedFlusher is a viewer's stream written by two (the records passed on, the C records).
type lockedFlusher struct {
	mu sync.Mutex
	w  ScreenFlusher
}

func (f *lockedFlusher) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.w.Write(p)
}

func (f *lockedFlusher) Flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.w.Flush()
}

// record writes one record and flushes it.
func (f *lockedFlusher) record(typ byte, p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := sidecar.WriteRecord(f.w, typ, p); err != nil {
		return err
	}
	return f.w.Flush()
}
