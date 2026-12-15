package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The live screen (docs/site/reference/client-contract.md, "The live screen"): a view-only
// stream of a chat's Android device's screen, as records (chatdev.WriteRecord: M meta, F a
// JPEG frame, K keep-alive, E the end). A viewer's GET ends here; this server asks the
// device's machine for the stream (its own manager's, or a machine's upload, which it dials
// out to send) and passes on well-formed records only. Nothing a viewer sends goes on to the
// machine: the screen command carries the chat and a random stream id, nothing else.

const maxScreenViewers = 4

type viewerCount struct{ n atomic.Int32 }

// screenUpload is a machine's upload of one stream, handed to the viewer waiting for it.
type screenUpload struct {
	body io.Reader
	done chan struct{} // closed when the viewer is done with it (the machine's POST returns)
}

type screenWaits struct {
	mu sync.Mutex
	m  map[string]screenWait // sid → the viewer's
}

type screenWait struct {
	thread, machine string
	ch              chan screenUpload
}

// Screen errors, answered before the stream (the API maps them).
var (
	ErrScreenNotRunning  error = resErr{"the device isn't running", store.ErrConflict}
	ErrScreenTooMany           = errors.New("4 are watching already")
	ErrScreenUnavailable       = errors.New("the device's machine isn't answering")
)

// ScreenFlusher is what the stream writes to.
type ScreenFlusher interface {
	io.Writer
	Flush() error
}

// WatchScreen streams a chat's device's screen to w until ctx ends or the stream does.
// started is called once, right before the first byte (the API writes its headers then);
// an error returned before it is the answer's.
func (e *Engine) WatchScreen(ctx context.Context, thread string, w ScreenFlusher, started func()) error {
	return e.WatchScreenKind(ctx, thread, KindAndroid, w, started)
}

// WatchScreenKind is WatchScreen for a chat's resource of a kind: its Android device, or its
// browser (the page, with the action log: its records re-encoded, screenSanitizer).
func (e *Engine) WatchScreenKind(ctx context.Context, thread, kind string, w ScreenFlusher, started func()) error {
	if kind != KindAndroid && kind != KindBrowser {
		return ErrNoResource
	}
	r, err := e.resourceOf(thread, kind)
	if err != nil {
		return err
	}
	if r.State != ResRunning {
		if kind == KindBrowser {
			return ErrBrowserNotRunning
		}
		return ErrScreenNotRunning
	}
	v, _ := e.screenViewers.LoadOrStore(viewerKey(thread, kind), &viewerCount{})
	vc := v.(*viewerCount)
	if vc.n.Add(1) > maxScreenViewers {
		vc.n.Add(-1)
		return ErrScreenTooMany
	}
	e.viewersChangedKind(thread, kind)
	defer func() {
		vc.n.Add(-1)
		e.viewersChangedKind(thread, kind)
	}()
	if kind == KindBrowser {
		return e.watchBrowser(ctx, r, w, started)
	}
	flush := func() { _ = w.Flush() }
	if r.MachineID == store.LocalMachine {
		if e.devs == nil {
			return ErrScreenUnavailable
		}
		started()
		if err := e.devs.Screen(ctx, thread, w, flush); err != nil && ctx.Err() == nil {
			// (the headers are out and the device went, or its launcher didn't answer, before
			// the stream's own end record: the viewer still gets one, with the device's reason)
			end := chatdev.StreamCutEnd
			if s, ok := e.devs.Get(thread); !ok || s.State != chatdev.Running {
				end, _ = json.Marshal(chatdev.ScreenEnd{Reason: cmp.Or(s.Reason, "the device stopped"), By: s.By})
			}
			if chatdev.WriteRecord(w, 'E', end) == nil {
				flush()
			}
		}
		return nil
	}
	if !e.machineReady(ctx, r.MachineID) { // (restarting: back within seconds)
		return ErrScreenUnavailable
	}
	sid := make([]byte, 16)
	_, _ = rand.Read(sid)
	id := hex.EncodeToString(sid)
	ch := make(chan screenUpload, 1)
	e.screens.mu.Lock()
	if e.screens.m == nil {
		e.screens.m = map[string]screenWait{}
	}
	e.screens.m[id] = screenWait{thread: thread, machine: r.MachineID, ch: ch}
	e.screens.mu.Unlock()
	defer func() {
		e.screens.mu.Lock()
		delete(e.screens.m, id)
		e.screens.mu.Unlock()
	}()
	up, err := e.screenFromMachine(ctx, r, id, ch)
	if err != nil || up.body == nil {
		return err
	}
	var once sync.Once
	finish := func() { once.Do(func() { close(up.done) }) } // (the machine's POST ends: its body with it)
	defer finish()
	stop := context.AfterFunc(ctx, finish) // (a viewer that goes ends the upload at once, not at the next record)
	defer stop()
	started()
	return copyRecords(ctx, up.body, w)
}

// screenFromMachine asks a resource's machine for its stream (id, the upload's channel ch,
// registered by the caller) and waits for its upload (a nil body: ctx ended first).
func (e *Engine) screenFromMachine(ctx context.Context, r Resource, id string, ch chan screenUpload) (screenUpload, error) {
	cmd := map[string]string{"thread_id": r.ThreadID, "sid": id}
	if r.Kind != KindAndroid {
		cmd["kind"] = r.Kind
	}
	if err := e.command(nil, r.MachineID, "screen", cmd); err != nil {
		return screenUpload{}, ErrScreenUnavailable
	}
	var up screenUpload
	select {
	case up = <-ch:
	case <-time.After(15 * time.Second):
		return screenUpload{}, ErrScreenUnavailable
	case <-ctx.Done():
		return screenUpload{}, nil
	}
	return up, nil
}

// copyRecords passes well-formed records on, flushing each, until the end record, the
// source's end or ctx's.
func copyRecords(ctx context.Context, src io.Reader, w ScreenFlusher) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		typ, p, err := chatdev.ReadRecord(src)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil, typ != 'M' && typ != 'F' && typ != 'K' && typ != 'E':
			// (cut, or not a record this stream has: the viewer still gets an end record)
			if err := chatdev.WriteRecord(w, 'E', chatdev.StreamCutEnd); err != nil {
				return err
			}
			return w.Flush()
		}
		if err := chatdev.WriteRecord(w, typ, p); err != nil {
			return err
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if typ == 'E' {
			return nil
		}
	}
}

// ScreenUpload takes a machine's upload of a stream a viewer waits for (POST
// /machine/v1/t/{tid}/screen/{sid}); it returns when the viewer is done with it.
func (e *Engine) ScreenUpload(ctx context.Context, m *store.Machine, thread, sid string, body io.Reader) error {
	e.screens.mu.Lock()
	sw, ok := e.screens.m[sid]
	ok = ok && sw.thread == thread && sw.machine == m.ID
	if ok {
		delete(e.screens.m, sid) // (one upload per stream)
	}
	e.screens.mu.Unlock()
	if !ok {
		return errors.New("no viewer waits for this stream")
	}
	up := screenUpload{body: body, done: make(chan struct{})}
	select {
	case sw.ch <- up:
	default:
		return errors.New("no viewer waits for this stream")
	}
	select {
	case <-up.done:
	case <-ctx.Done():
	}
	return nil
}

// viewersChangedKind sends a resource again with its viewer count.
func (e *Engine) viewersChangedKind(thread, kind string) {
	if kind == KindAndroid {
		e.viewersChanged(thread)
		return
	}
	n := e.viewersOf(thread, kind)
	e.res.mu.Lock()
	var mid string
	var r Resource
	found := false
	for id, mr := range e.res.m {
		if x, ok := mr.res[ResourceID(thread, kind)]; ok && id != store.LocalMachine {
			mid, r, found = id, x, true
			break
		}
	}
	e.res.mu.Unlock()
	if !found && e.webs != nil {
		if s, ok := e.webs.Get(thread); ok {
			mid, r, found = store.LocalMachine, e.browserResource(store.LocalMachine, e.localMachineName(), s), true
		}
	}
	if !found || r.Browser == nil {
		return
	}
	d := *r.Browser
	d.Viewers, d.Control = n, e.browserControlOf(thread)
	r.Browser = &d
	e.resourceChanged(mid, r)
}

// viewersChanged sends the device's resource again with its viewer count.
func (e *Engine) viewersChanged(thread string) {
	n := e.viewers(thread)
	e.res.mu.Lock()
	var mid string
	var r Resource
	found := false
	for id, mr := range e.res.m {
		if x, ok := mr.res[ResourceID(thread, KindAndroid)]; ok {
			mid, r, found = id, x, true
			break
		}
	}
	e.res.mu.Unlock()
	if !found && e.devs != nil {
		if s, ok := e.devs.Get(thread); ok {
			mid, r, found = store.LocalMachine, DeviceResource(store.LocalMachine, e.localMachineName(), s, n), true
		}
	}
	if !found || r.Device == nil {
		return
	}
	d := *r.Device
	d.Viewers = n
	r.Device = &d
	e.resourceChanged(mid, r)
}

// ScreenHeaders are the stream's answer headers.
func ScreenHeaders(h http.Header) {
	h.Set("Content-Type", chatdev.ScreenType)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Accel-Buffering", "no")
}
