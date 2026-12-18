package chatweb

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Take control, the manager's side (control.go): the input stream of the user in control,
// passed to the launcher's ctl.sock as one request (POST /control) for as long as control
// lasts. The stream comes from the control plane (its own records: an L record, the lease's
// id, then I records); the launcher checks every message again.

// ErrControlHeld: the launcher has another viewer's control.
var ErrControlHeld = errors.New("another viewer is in control")

// Control passes src (the control stream) to a chat's launcher until src ends, ctx does or
// the browser stops; ready is called once the launcher has taken control. An error before
// ready: control wasn't taken.
func (m *Manager) Control(ctx context.Context, thread string, src io.Reader, ready func()) error {
	m.mu.Lock()
	d := m.webs[thread]
	running := d != nil && d.state == Running
	m.mu.Unlock()
	if !running {
		return ErrNotRunning
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	go func() {
		_, err := io.Copy(pw, src)
		pw.CloseWithError(err)
	}()
	defer pr.Close()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://browser/control", pr)
	req.Header.Set("Content-Type", sidecar.ScreenType)
	resp, err := m.ctlClient(thread).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusConflict:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		if strings.Contains(string(b), "another viewer") {
			return ErrControlHeld
		}
		return ErrNotRunning
	default:
		return ErrNotRunning
	}
	ready()
	_, _ = io.Copy(io.Discard, resp.Body) // (until the launcher lets go: the stream ended, or the browser stopped)
	return nil
}
