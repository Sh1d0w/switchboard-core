package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// viewStream is one viewer's live view of a chat's browser, read as it comes.
type viewStream struct {
	cancel func()
	done   chan struct{}
	mu     sync.Mutex
	recs   []record
	id     string
}

type record struct {
	typ byte
	p   []byte
}

func watchView(t *testing.T, e *Engine, thread string) *viewStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	vs := &viewStream{cancel: cancel, done: make(chan struct{})}
	pr, pw := io.Pipe()
	go func() {
		_ = e.WatchScreenKind(ctx, thread, KindBrowser, writeFlusher{pw}, func() {})
		pw.Close()
	}()
	go func() {
		defer close(vs.done)
		for {
			typ, p, err := sidecar.ReadRecord(pr)
			if err != nil {
				return
			}
			vs.mu.Lock()
			vs.recs = append(vs.recs, record{typ, p})
			if typ == sidecar.RecMeta && vs.id == "" {
				var m sidecar.BrowserMeta
				_ = json.Unmarshal(p, &m)
				vs.id = m.Viewer
			}
			vs.mu.Unlock()
		}
	}()
	t.Cleanup(cancel)
	waitUntil(t, "the stream's viewer id", func() bool { vs.mu.Lock(); defer vs.mu.Unlock(); return vs.id != "" })
	return vs
}

func (vs *viewStream) close() {
	vs.cancel()
	<-vs.done
}

// lastC is the stream's last C record.
func (vs *viewStream) lastC() (sidecar.BrowserControl, bool) {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	for i := len(vs.recs) - 1; i >= 0; i-- {
		if vs.recs[i].typ == sidecar.RecControl {
			var c sidecar.BrowserControl
			_ = json.Unmarshal(vs.recs[i].p, &c)
			return c, true
		}
	}
	return sidecar.BrowserControl{}, false
}

// sawC: a C record the stream got matches.
func (vs *viewStream) sawC(ok func(sidecar.BrowserControl) bool) bool {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	for _, r := range vs.recs {
		var c sidecar.BrowserControl
		if r.typ == sidecar.RecControl && json.Unmarshal(r.p, &c) == nil && ok(c) {
			return true
		}
	}
	return false
}

func (vs *viewStream) actions() []string {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	var out []string
	for _, r := range vs.recs {
		if r.typ == sidecar.RecAction {
			out = append(out, string(r.p))
		}
	}
	return out
}

func (vs *viewStream) all() string {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	var b strings.Builder
	for _, r := range vs.recs {
		b.Write(r.p)
	}
	return b.String()
}

// controlChat is a local chat whose browser runs, with the fake launcher's unit name.
func controlChat(t *testing.T) (*Engine, *chatweb.FakeUnits, *store.Thread, string) {
	t.Helper()
	e := newTestEngine(t)
	f := fakeWebs(t, e, false)
	th := webChat(t, e)
	if _, err := webTool(t, e, th, "browser_start", `{}`); err != nil {
		t.Fatal(err)
	}
	return e, f, th, e.webs.UnitName(th.ID)
}

func notes(e *Engine, thread string) []string {
	ms, _ := e.st.TakeMail(thread, 100, false)
	var out []string
	for _, m := range ms {
		out = append(out, m.Body)
	}
	return out
}

const inputCanary = "hunter2-inputCanary-ZQX"

func click(x, y float64) string {
	return fmt.Sprintf(`[{"type":"move","x":%g,"y":%g},{"type":"down","x":%g,"y":%g,"button":"left","count":1},{"type":"up","x":%g,"y":%g,"button":"left"}]`, x, y, x, y, x, y)
}

// The lease: one holder; a second take refused; the agent told in fixed words both ways;
// every viewer sees who is in control; input goes on re-encoded, a retry dropped, bounds
// refused with nothing sent; the user's log lines "you" in the holder's stream only; hand
// back; and nothing of the input in a log, a note or an event.
func TestBrowserControlLease(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	e, f, th, unit := controlChat(t)
	ctx := context.Background()
	a, b := watchView(t, e, th.ID), watchView(t, e, th.ID)
	if c, ok := a.lastC(); !ok || c.Held {
		t.Fatalf("before: %+v %v", c, ok)
	}
	for _, vs := range []*viewStream{a, b} { // (the contract: C is a stream's first record)
		vs.mu.Lock()
		first := vs.recs[0].typ
		vs.mu.Unlock()
		if first != sidecar.RecControl {
			t.Fatalf("a stream's first record is %c", first)
		}
	}
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, "nobody", ""); !errors.Is(err, ErrControlNoViewer) {
		t.Fatalf("an unknown viewer: %v", err)
	}
	tok, idle, err := e.TakeBrowserControl(ctx, th.ID, a.id, "")
	if err != nil || tok == "" || idle != 300 {
		t.Fatalf("take: %q %d %v", tok, idle, err)
	}
	if lease, _ := f.Control(unit); lease == "" {
		t.Fatal("the launcher doesn't have control")
	}
	if n := notes(e, th.ID); len(n) != 1 || n[0] != browserTakenNote {
		t.Fatalf("the agent's note: %q", n)
	}
	if r, _ := e.resourceOf(th.ID, KindBrowser); r.Browser.Control != "user" {
		t.Fatalf("the row: %+v", r.Browser)
	}
	if ans, err := webTool(t, e, th, "browser_status", `{}`); err != nil || ans.Control != "user" {
		t.Fatalf("status: %+v %v", ans, err)
	}
	waitUntil(t, "the C records", func() bool {
		ca, _ := a.lastC()
		cb, _ := b.lastC()
		return ca.Held && ca.You && ca.IdleS > 290 && cb.Held && !cb.You
	})
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, b.id, ""); !errors.Is(err, ErrControlHeld) {
		t.Fatalf("a second take: %v", err)
	}
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, b.id, "not-the-token"); !errors.Is(err, ErrControlHeld) {
		t.Fatalf("a take with a wrong token: %v", err)
	}
	// input: re-encoded (unknown members gone), a retry dropped
	msg := `[{"type":"text","text":"` + inputCanary + `","who":"x"},{"type":"key","down":true,"code":"Enter"}]`
	if err := e.BrowserInput(th.ID, tok, 1, 7, json.RawMessage(msg)); err != nil {
		t.Fatal(err)
	}
	if err := e.BrowserInput(th.ID, tok, 1, 7, json.RawMessage(msg)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the input", func() bool { _, in := f.Control(unit); return len(in) == 1 })
	time.Sleep(100 * time.Millisecond)
	_, in := f.Control(unit)
	if len(in) != 1 || string(in[0]) != `{"m":7,"events":[{"type":"text","text":"`+inputCanary+`"},{"type":"key","code":"Enter","key":"Enter","down":true}]}` {
		t.Fatalf("what went on: %q", in)
	}
	if err := e.BrowserInput(th.ID, "x", 2, 7, json.RawMessage(click(1, 1))); !errors.Is(err, ErrControlGone) {
		t.Fatalf("another's token: %v", err)
	}
	// refused whole, nothing sent: too many events, an unknown key, an unknown type, text too
	// long, a go that isn't http(s)
	var many []string
	for range 65 {
		many = append(many, `{"type":"move","x":1,"y":1}`)
	}
	seq := int64(2)
	for name, bad := range map[string]string{
		"65 events":   "[" + strings.Join(many, ",") + "]",
		"unknown key": `[{"type":"move","x":1,"y":1},{"type":"key","down":true,"code":"MediaPlayPause"}]`,
		"unknown":     `[{"type":"move","x":1,"y":1},{"type":"teleport"}]`,
		"long text":   `[{"type":"text","text":"` + strings.Repeat("a", 16<<10+1) + `"}]`,
		"file":        `[{"type":"go","url":"file:///etc/passwd"}]`,
		"javascript":  `[{"type":"go","url":"javascript:alert(1)"}]`,
		"no button":   `[{"type":"down","x":1,"y":1}]`,
	} {
		seq++
		if err := e.BrowserInput(th.ID, tok, seq, 7, json.RawMessage(bad)); !errors.Is(err, sidecar.ErrInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if _, in := f.Control(unit); len(in) != 1 {
		t.Fatalf("a refused message went on: %d", len(in))
	}
	// the user's lines: "you" in the holder's stream, "user" in another's, the lease never
	c := e.ctls()
	c.mu.Lock()
	lid := c.leases[th.ID].id
	c.mu.Unlock()
	f.Log(unit, sidecar.BrowserAction{Kind: "click", Text: "clicked 'Sign in'", By: "user", Lease: lid})
	f.Log(unit, sidecar.BrowserAction{Kind: "click", Text: "clicked 'Old'", By: "user", Lease: "another"})
	waitUntil(t, "the user's lines", func() bool { return len(a.actions()) >= 2 && len(b.actions()) >= 2 })
	if got := strings.Join(a.actions(), "\n"); !strings.Contains(got, `"by":"you","text":"clicked 'Sign in'"`) || !strings.Contains(got, `"by":"user","text":"clicked 'Old'"`) || strings.Contains(got, "lease") {
		t.Errorf("the holder's lines: %s", got)
	}
	if got := strings.Join(b.actions(), "\n"); strings.Contains(got, `"you"`) || strings.Contains(got, "lease") {
		t.Errorf("another's lines: %s", got)
	}
	// hand back
	e.ReleaseBrowserControl(th.ID, "wrong")
	if !e.browserHeld(th.ID) {
		t.Fatal("a wrong token handed back")
	}
	e.ReleaseBrowserControl(th.ID, tok)
	waitUntil(t, "the launcher lets go", func() bool { l, _ := f.Control(unit); return l == "" })
	if n := notes(e, th.ID); len(n) != 1 || n[0] != browserHandBackNote {
		t.Fatalf("the agent's note: %q", n)
	}
	if err := e.BrowserInput(th.ID, tok, 99, 7, json.RawMessage(click(1, 1))); !errors.Is(err, ErrControlGone) {
		t.Fatalf("input after hand back: %v", err)
	}
	waitUntil(t, "the holder's C", func() bool {
		return a.sawC(func(c sidecar.BrowserControl) bool { return !c.Held && c.Reason == ctlByUser })
	})
	if b.sawC(func(c sidecar.BrowserControl) bool { return c.Reason != "" }) {
		t.Error("another viewer was told the holder's reason")
	}
	if r, _ := e.resourceOf(th.ID, KindBrowser); r.Browser.Control != "" {
		t.Fatalf("the row after: %+v", r.Browser)
	}
	// the other viewer takes it now
	// a token handed back is worth nothing: the next take is a new lease with a new token,
	// and the old one neither sends input in it nor ends it
	tok2, _, err := e.TakeBrowserControl(ctx, th.ID, b.id, tok)
	if err != nil || tok2 == tok || len(tok2) != 32 {
		t.Fatalf("a take with a token handed back: %q %v", tok2, err)
	}
	if err := e.BrowserInput(th.ID, tok, 1, 7, json.RawMessage(click(1, 1))); !errors.Is(err, ErrControlGone) {
		t.Fatalf("an old token's input in another's control: %v", err)
	}
	e.ReleaseBrowserControl(th.ID, tok)
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, a.id, tok); !errors.Is(err, ErrControlHeld) || !e.browserHeld(th.ID) {
		t.Fatalf("an old token against another's control: %v", err)
	}
	a.close()
	b.close()
	// nothing of the input anywhere but on its way to the launcher
	evs, _ := e.st.Events(th.ProjectID, th.ID, 0, 1000)
	for _, ev := range evs {
		if strings.Contains(string(ev.Payload), inputCanary) {
			t.Errorf("in an event: %s", ev.Payload)
		}
	}
	for _, n := range notes(e, th.ID) {
		if strings.Contains(n, inputCanary) {
			t.Errorf("in a note: %s", n)
		}
	}
	if strings.Contains(logs.String(), inputCanary) || strings.Contains(a.all()+b.all(), inputCanary) {
		t.Error("the input is in the log or a viewer's stream")
	}
}

// Rate and text: 60 messages a second, 256 KB of text a minute, past them 429 and dropped.
func TestBrowserControlBounds(t *testing.T) {
	e, f, th, unit := controlChat(t)
	a := watchView(t, e, th.ID)
	tok, _, err := e.TakeBrowserControl(context.Background(), th.ID, a.id, "")
	if err != nil {
		t.Fatal(err)
	}
	// a text event's 16 KB goes whole, whatever its escapes make of it on the way (the
	// plane's record and the launcher's reading of it: six bytes a character here)
	full := `[{"type":"text","paste":true,"text":"` + strings.Repeat(`\u0001`, sidecar.InputTextMax) + `"}]`
	if err := e.BrowserInput(th.ID, tok, 1, 1, json.RawMessage(full)); err != nil {
		t.Fatalf("a 16 KB paste: %v", err)
	}
	waitUntil(t, "the paste at the launcher", func() bool { _, in := f.Control(unit); return len(in) == 1 })
	if _, in := f.Control(unit); len(in[0]) < 6*sidecar.InputTextMax || len(in[0]) > sidecar.InputRecordMax {
		t.Fatalf("the paste's record: %d bytes", len(in[0]))
	}
	c0 := e.ctls()
	c0.mu.Lock()
	c0.leases[th.ID].text = sidecar.NewTextBudget(time.Now())
	c0.mu.Unlock()
	text := `[{"type":"text","text":"` + strings.Repeat("a", 16<<10) + `"}]`
	seq, refused := int64(1), 0
	for range 20 { // (320 KB)
		seq++
		err := e.BrowserInput(th.ID, tok, seq, 1, json.RawMessage(text))
		if errors.Is(err, ErrInputTooMuchText) {
			refused++
		} else if errors.Is(err, ErrInputTooFast) { // (the launcher's queue: waited for)
			time.Sleep(50 * time.Millisecond)
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if refused == 0 {
		t.Fatal("past 256 KB a minute: nothing refused")
	}
	c := e.ctls()
	c.mu.Lock()
	c.leases[th.ID].text = sidecar.NewTextBudget(time.Now())
	c.mu.Unlock()
	fast := 0
	for range 100 {
		seq++
		if errors.Is(e.BrowserInput(th.ID, tok, seq, 1, json.RawMessage(`[{"type":"move","x":1,"y":1}]`)), ErrInputTooFast) {
			fast++
		}
	}
	if fast < 30 {
		t.Fatalf("100 messages at once: %d refused", fast)
	}
	_, in := f.Control(unit)
	for _, m := range in {
		if len(m) > sidecar.InputRecordMax {
			t.Fatalf("a message past the bound went on: %d", len(m))
		}
	}
}

// Control lapses: 5 minutes without input; the holder's stream gone 10 s (a reconnect within
// that takes it back with its token, seq counting again); the browser's stop.
func TestBrowserControlEnds(t *testing.T) {
	e, f, th, unit := controlChat(t)
	ctx := context.Background()
	a := watchView(t, e, th.ID)
	lease := func() *ctlLease {
		c := e.ctls()
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.leases[th.ID]
	}
	// idle
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, a.id, ""); err != nil {
		t.Fatal(err)
	}
	notes(e, th.ID)
	l := lease()
	e.bctl.mu.Lock()
	l.last = time.Now().Add(-sidecar.InputIdle)
	e.bctl.mu.Unlock()
	waitUntil(t, "the idle lapse", func() bool { return lease() == nil })
	waitUntil(t, "its reason", func() bool { return a.sawC(func(c sidecar.BrowserControl) bool { return c.Reason == ctlByIdle }) })
	waitUntil(t, "the launcher lets go", func() bool { l, _ := f.Control(unit); return l == "" })
	if n := notes(e, th.ID); len(n) != 1 || n[0] != browserHandBackNote {
		t.Fatalf("notes: %q", n)
	}
	// a reconnect within 10 s keeps it
	tok, _, err := e.TakeBrowserControl(ctx, th.ID, a.id, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.BrowserInput(th.ID, tok, 5, 1, json.RawMessage(click(1, 1))); err != nil {
		t.Fatal(err)
	}
	a.close()
	a2 := watchView(t, e, th.ID)
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, a2.id, "stolen?"); !errors.Is(err, ErrControlHeld) {
		t.Fatalf("a take without the token: %v", err)
	}
	tok2, _, err := e.TakeBrowserControl(ctx, th.ID, a2.id, tok)
	if err != nil || tok2 != tok {
		t.Fatalf("taken back: %q %v", tok2, err)
	}
	if err := e.BrowserInput(th.ID, tok, 1, 1, json.RawMessage(click(2, 2))); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the input after the reconnect", func() bool { _, in := f.Control(unit); return len(in) == 2 })
	// the stream gone 10 s
	a2.close()
	l = lease()
	e.bctl.mu.Lock()
	seen := l != nil && !l.goneAt.IsZero()
	e.bctl.mu.Unlock()
	if !seen {
		t.Fatal("the stream's end wasn't seen")
	}
	time.Sleep(1100 * time.Millisecond)
	if lease() == nil {
		t.Fatal("ended before 10 s")
	}
	e.bctl.mu.Lock()
	l.goneAt = time.Now().Add(-sidecar.InputViewerGone)
	e.bctl.mu.Unlock()
	waitUntil(t, "the viewer-gone lapse", func() bool { return lease() == nil })
	// the browser's stop
	a3 := watchView(t, e, th.ID)
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, a3.id, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := webTool(t, e, th, "browser_stop", `{}`); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stop's end", func() bool { return lease() == nil })
	if _, _, err := e.TakeBrowserControl(ctx, th.ID, a3.id, ""); !errors.Is(err, ErrBrowserNotRunning) && !errors.Is(err, ErrControlNoViewer) {
		t.Fatalf("a take of a stopped browser: %v", err)
	}
}

// A machine's browser: the take is a control command, the machine dials for the input
// stream, the plane writes the lease and the messages on it, and the take answers only once
// the launcher there has control (a launcher that doesn't take it: no control, and nobody is
// told there is); the machine's end ends control, and so does the machine going offline.
func TestBrowserControlFromMachine(t *testing.T) {
	e := newTestEngine(t)
	dir, err := os.MkdirTemp("", "mweb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := chatweb.NewFakeUnits()
	mgr, err := chatweb.New(chatweb.Config{Dir: dir, Program: "/bin/true", Units: f, Machine: "m1", Facts: chatweb.FactsForTests(false)})
	if err != nil {
		t.Fatal(err)
	}
	if err := chatweb.SeedRootForTests(mgr); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("runs as a non-root install")
	}
	var m *store.Machine
	var dialed sync.WaitGroup
	var deaf atomic.Bool // the machine dials, but its launcher never takes control
	streamEnd := make(chan context.CancelFunc, 4)
	m, _ = fakeMachine(t, e, "m1", func(cmd MachineCommand) (any, error) {
		if cmd.Type != "control" {
			return nil, nil
		}
		var p struct {
			ThreadID string `json:"thread_id"`
			CID      string `json:"cid"`
		}
		_ = json.Unmarshal(cmd.Payload, &p)
		ctx, cancel := context.WithCancel(context.Background())
		pr, pw := io.Pipe()
		go func() {
			err := e.BrowserInputStream(ctx, m, p.ThreadID, p.CID, pw, nil, func() {})
			pw.CloseWithError(err)
		}()
		if deaf.Load() {
			if typ, _, err := sidecar.ReadRecord(pr); err != nil || typ != sidecar.RecLease {
				t.Errorf("the stream's first record: %c %v", typ, err)
			}
			cancel()
			return nil, errors.New("the browser didn't take control in time")
		}
		streamEnd <- cancel
		ready, failed := make(chan struct{}), make(chan error, 1)
		dialed.Add(1)
		go func() { // (the machine: its dial, passed to its manager; as machine.browserControl)
			defer dialed.Done()
			if err := mgr.Control(ctx, p.ThreadID, pr, func() { close(ready) }); err != nil {
				failed <- err
			}
			cancel()
		}()
		select {
		case <-ready:
			return nil, nil
		case err := <-failed:
			return nil, err
		}
	})
	p := &store.Project{Name: "rp"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	_ = e.st.CreateThread(th)
	e.machineResourceReport(m, MachineResourceReport{Full: true, Resources: []Resource{{ID: ResourceID(th.ID, KindBrowser), Kind: KindBrowser,
		ThreadID: th.ID, State: ResRunning, Browser: &BrowserDetail{Shape: "desktop"}}},
		Capability: Capability{Browser: &BrowserCapability{Tier: TierBrowser, Control: true}}})
	sock := dir + "/s"
	_ = os.MkdirAll(sock, 0o700)
	if err := mgr.Attach(th.ID, p.ID, sock, chatweb.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(context.Background(), th.ID, p.ID, chatweb.StartOpts{}); err != nil {
		t.Fatal(err)
	}
	unit := mgr.UnitName(th.ID)
	// (a viewer: registered as the stream starts; the machine's screen upload isn't needed)
	v := e.browserView(th.ID, "v1")
	defer e.browserUnview(th.ID, v)
	// a launcher that doesn't take control: the take fails, nobody was in control meanwhile
	deaf.Store(true)
	if _, _, err := e.TakeBrowserControl(context.Background(), th.ID, "v1", ""); !errors.Is(err, ErrControlNoMachine) {
		t.Fatalf("a take the launcher didn't confirm: %v", err)
	}
	if e.browserHeld(th.ID) || len(notes(e, th.ID)) != 0 {
		t.Fatalf("in control without the launcher: held %v, notes %v", e.browserHeld(th.ID), notes(e, th.ID))
	}
	deaf.Store(false)
	tok, _, err := e.TakeBrowserControl(context.Background(), th.ID, "v1", "")
	if err != nil {
		t.Fatal(err)
	}
	// (no waiting: the take's answer says the launcher has it)
	if l, _ := f.Control(unit); l == "" {
		t.Fatal("the take answered before the launcher had control")
	}
	if err := e.BrowserInput(th.ID, tok, 1, 3, json.RawMessage(click(10, 20))); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the input on the machine", func() bool { _, in := f.Control(unit); return len(in) == 1 })
	// a wrong machine or stream id gets nothing
	if err := e.BrowserInputStream(context.Background(), &store.Machine{ID: "other"}, th.ID, "x", io.Discard, nil, func() {}); err == nil {
		t.Fatal("another's stream served")
	}
	// the machine's end (its agent restarted) ends control
	(<-streamEnd)()
	waitUntil(t, "control ends", func() bool { return !e.browserHeld(th.ID) })
	dialed.Wait()
	waitUntil(t, "the launcher lets go", func() bool { l, _ := f.Control(unit); return l == "" })
	// the machine goes offline under a holder: control ends, and its stream with it
	if _, _, err := e.TakeBrowserControl(context.Background(), th.ID, "v1", ""); err != nil {
		t.Fatal(err)
	}
	c := e.conn(m.ID)
	c.mu.Lock()
	c.lastPoll = time.Now().Add(-time.Hour)
	c.mu.Unlock()
	waitUntil(t, "control ends with the machine", func() bool { return !e.browserHeld(th.ID) })
	if st := e.bctl.stateLocked(th.ID, v, time.Now()); st.Reason != ctlByMachine {
		t.Errorf("the holder is told %q", st.Reason)
	}
	dialed.Wait()
	waitUntil(t, "the launcher lets go again", func() bool { l, _ := f.Control(unit); return l == "" })
}
