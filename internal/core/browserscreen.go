package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The browser's live view (client-contract.md, "The browser's live view"): the device's record
// stream, with the page's frames, M's page fields and the action log's A records, and the C
// records this server writes itself (who is in control: browsercontrol.go). What the launcher writes is the page's words: the plane never passes
// a browser's M, A, C or E on as bytes. Each viewer's stream goes through its own
// sidecar.BrowserFilter (plan §2.3): it parses each record, keeps the known fields, clips
// every string to plain text, holds addresses to the launcher's rules, writes the record
// again, and lets the log's last 200 lines through to a viewer that joins, then about 20 a
// second, the rest counted in one "…and N more" line.

// ErrBrowserNotRunning: the chat's browser isn't running (409).
var ErrBrowserNotRunning error = resErr{"the browser isn't running", store.ErrConflict}

// watchBrowser streams a chat's browser's page to w: from this server's manager or from its
// machine's upload, through the sanitizer either way.
func (e *Engine) watchBrowser(ctx context.Context, r Resource, wf ScreenFlusher, begin func()) error {
	vid := make([]byte, 8)
	_, _ = rand.Read(vid)
	san := sidecar.NewBrowserFilter(hex.EncodeToString(vid))
	// (take control: this stream is a viewer that may take it; its C records are written
	// beside the records passed on, browsercontrol.go)
	view := e.browserView(r.ThreadID, hex.EncodeToString(vid))
	defer e.browserUnview(r.ThreadID, view)
	san.Mine = e.mineFn(view)
	w := &lockedFlusher{w: wf}
	cctx, cancelC := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait() // (no write after the answer's handler returns)
	defer cancelC()
	started := func() {
		begin()
		if e.ctlRecord(r.ThreadID, view, w) != nil { // (the stream's first record)
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.ctlRecords(cctx, r.ThreadID, view, w)
		}()
	}
	if r.MachineID == store.LocalMachine {
		if e.webs == nil {
			return ErrScreenUnavailable
		}
		pr, pw := io.Pipe()
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { pw.CloseWithError(e.webs.Screen(cctx, r.ThreadID, pw, func() {})) }()
		defer pr.Close()
		started()
		return copyBrowser(ctx, san, pr, w) // (a browser that stopped meanwhile: the stream's end record)
	}
	if !e.machineReady(ctx, r.MachineID) {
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
	e.screens.m[id] = screenWait{thread: r.ThreadID, machine: r.MachineID, ch: ch}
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
	finish := func() { once.Do(func() { close(up.done) }) }
	defer finish()
	stop := context.AfterFunc(ctx, finish)
	defer stop()
	started()
	return copyBrowser(ctx, san, up.body, w)
}

// copyBrowser passes src's records on to w through one viewer's filter
// (sidecar.BrowserFilter), until the end record, the source's end or ctx's. A record that
// isn't one of a browser's, or that can't be read, ends the stream with an end record.
func copyBrowser(ctx context.Context, f *sidecar.BrowserFilter, src io.Reader, w *lockedFlusher) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		typ, p, err := sidecar.ReadRecord(src)
		if ctx.Err() != nil {
			return nil
		}
		var out [][]byte
		cut := err != nil
		if !cut {
			out, cut = f.Filter(typ, p)
		}
		if cut {
			return w.record(sidecar.RecEnd, sidecar.StreamCutEnd)
		}
		for _, rec := range out {
			if _, err := w.Write(rec); err != nil {
				return err
			}
		}
		if len(out) > 0 {
			if err := w.Flush(); err != nil {
				return err
			}
		}
		if typ == sidecar.RecEnd {
			return nil
		}
	}
}
