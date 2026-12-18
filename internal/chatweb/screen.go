package chatweb

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The live view of a chat's browser, the machine agent's side: the launcher's records
// (ctl.sock GET /screen, view.go) passed on as they come, the same wire as an Android
// device's screen. The control plane re-encodes them (sidecar.BrowserFilter) before any
// viewer sees them; nothing from the caller reaches the launcher but the request itself.

// ErrNotRunning: the chat's browser doesn't run.
var ErrNotRunning = errors.New("the browser isn't running")

// ScreenType is the stream's content type.
const ScreenType = sidecar.ScreenType

// Screen streams a chat's browser's records to w (flush after each) until ctx ends or the
// stream does.
func (m *Manager) Screen(ctx context.Context, thread string, w io.Writer, flush func()) error {
	m.mu.Lock()
	d := m.webs[thread]
	running := d != nil && d.state == Running
	m.mu.Unlock()
	if !running {
		return ErrNotRunning
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://browser/screen", nil)
	resp, err := m.ctlClient(thread).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ErrNotRunning
	}
	for {
		typ, p, err := sidecar.ReadRecord(resp.Body)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// (the launcher's stream ended without its end record: the viewer still gets one)
			_ = sidecar.WriteRecord(w, sidecar.RecEnd, sidecar.StreamCutEnd)
			if flush != nil {
				flush()
			}
			return nil
		}
		if err := sidecar.WriteRecord(w, typ, p); err != nil {
			return err
		}
		if flush != nil {
			flush()
		}
		if typ == sidecar.RecEnd {
			return nil
		}
	}
}
