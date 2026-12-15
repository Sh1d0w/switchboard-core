package chatweb

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The browser's live view (client-contract.md "The browser's live view"): the device's record
// stream with the page's frames, M's page fields and the action log's A records. The
// launcher's cast (CDP's screencast, the screenshot path for a hidden page, the action log)
// is the CDP phase's: until it is there, a viewer of a running browser gets one end record
// saying so, and the control plane's routes, viewer counts and machine command already work.

// ErrNotRunning: the chat's browser isn't running.
var ErrNotRunning = errors.New("the browser isn't running")

// NoCastReason is the end record's reason while the launcher can't cast the page.
const NoCastReason = "the browser's live view isn't available on this machine yet"

// Screen streams a chat's browser's page to w (records) until ctx ends or the stream does.
func (m *Manager) Screen(ctx context.Context, thread string, w io.Writer, flush func()) error {
	s, ok := m.Get(thread)
	if !ok || s.State != Running {
		return ErrNotRunning
	}
	end, _ := json.Marshal(sidecar.ScreenEnd{Reason: NoCastReason, By: ByError})
	if err := sidecar.WriteRecord(w, sidecar.RecEnd, end); err != nil {
		return err
	}
	flush()
	return nil
}
