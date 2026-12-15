package chatweb

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Lazy start (decision D7, browser-sidecar plan §3.1): the chat's debugging port starts its
// browser on its first debugging request, an HTTP request for /json/… or a WebSocket to
// /devtools/…, so an agent's Playwright or Puppeteer needs no start call. A bare connection
// (a port scan in the chat, a page probing ports) starts nothing, and neither does a request
// a page made (pageRequest). After the user's Stop no
// request starts it until the agent starts it itself (Start): a test loop would otherwise
// start it again a second later.

const (
	// lazyHeadWait: how long a connection to a stopped browser has to send its request.
	lazyHeadWait = 30 * time.Second
	// lazyWait: how long a request waits for the start it made or found (plan §3.1: 30 s);
	// the start itself goes on.
	lazyWait = 30 * time.Second
)

// ErrHeld: the user stopped the chat's browser, and only the agent's own start starts it again.
var ErrHeld = errors.New("the user stopped this chat's browser: start it again with switchboard_browser_start if you still need it")

// errNoLazy: this machine's browsers start only when asked (no Config.LazyStart).
var errNoLazy = errors.New("this chat's browser isn't running: start it with switchboard_browser_start")

// errStillStarting: the start goes on past a request's wait.
var errStillStarting = errors.New("this chat's browser is still starting: try again in a moment")

// serveChat serves one connection to the chat's cdp.sock: relayed at once while the browser
// runs; otherwise its first request is read, and only a debugging request starts it.
func (m *Manager) serveChat(d *browser, c net.Conn) {
	m.mu.Lock()
	running := d.state == Running
	m.mu.Unlock()
	if running {
		m.relay(d, c)
		return
	}
	defer c.Close()
	br := bufio.NewReaderSize(c, 8<<10)
	_ = c.SetReadDeadline(time.Now().Add(lazyHeadWait))
	head, err := sidecar.PeekHead(br)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		return // (a bare connection, or not HTTP: nothing starts)
	}
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(head)))
	if err != nil || !cdpRequest(req) {
		sidecar.RefuseWhy(c, "404 Not Found", "this is the chat's browser's debugging port")
		return
	}
	if pageRequest(req) {
		sidecar.RefuseWhy(c, "403 Forbidden", "a page's request doesn't start the chat's browser")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), lazyWait)
	err = m.wake(ctx, d)
	cancel()
	if err != nil {
		sidecar.RefuseWhy(c, "503 Service Unavailable", err.Error())
		return
	}
	m.relay(d, &sidecar.BufConn{Conn: c, R: br})
}

// cdpRequest: r is one of Chrome's debugging requests (its discovery under /json, a
// WebSocket to a target under /devtools/).
func cdpRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost:
	default:
		return false
	}
	p := r.URL.Path
	return p == "/json" || strings.HasPrefix(p, "/json/") || strings.HasPrefix(p, "/devtools/")
}

// pageRequest: r comes from a page in some browser of the chat's (the agent's own Chromium on
// a public page: <img src="http://127.0.0.1:9222/json/version">), not from a debugging client.
// A browser marks a page's request to a loopback address with Sec-Fetch-Site, which a page
// can't set or leave out (only an address typed in says "none"), and a page's WebSocket with
// its Origin; Playwright, Puppeteer and curl send neither. Such a request starts nothing (a
// browser that runs gets it as Chrome's own debugging port would, with Chrome's own checks).
func pageRequest(r *http.Request) bool {
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && !strings.EqualFold(s, "none") {
		return true
	}
	return r.Header.Get("Origin") != ""
}

// wake starts a chat's browser for a debugging request: with the options the control plane
// gives (Config.LazyStart), unless the user's Stop holds.
func (m *Manager) wake(ctx context.Context, d *browser) error {
	if m.cfg.LazyStart == nil {
		return errNoLazy
	}
	m.mu.Lock()
	held, thread := d.held, d.thread
	m.mu.Unlock()
	if held {
		return ErrHeld
	}
	o, err := m.cfg.LazyStart(ctx, thread)
	if err != nil {
		return err
	}
	_, err = m.startFor(ctx, thread, "", o, true)
	if errors.Is(err, context.DeadlineExceeded) {
		return errStillStarting
	}
	return err
}

// Held tells whether the user's Stop holds a chat's browser (no request starts it).
func (m *Manager) Held(thread string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.webs[thread]
	return d != nil && d.held
}
