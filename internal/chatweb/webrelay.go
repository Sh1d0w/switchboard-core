package chatweb

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The way from a chat's browser to the chat container's loopback (browser-sidecar plan §4.3):
//
//	Chrome ─ launcher's proxy ─ net/loop.sock ─ manager ─ the chat's web.sock ─ runner ─ 127.0.0.1:P
//
// The chat's sockets are read-only in its container (the runner can't listen there), so the
// runner dials in: it keeps a few connections to web.sock parked (runner/webrelay.ts), and for
// each of the launcher's dial lines the manager takes one, sends the line on, and joins the two
// once the runner says OK. The manager refuses Switchboard's own ports itself (the launcher is
// inside the unit, beside Chrome: a Chrome that got out of its sandbox could write any dial
// line), the runner refuses them and its tools' ports again; the runner is the chat's own code
// and can only misdirect its own browser to its own ports.

const (
	// webSock is the chat's end (in its socket folder, as cdp.sock).
	webSock = "web.sock"
	// loopSock is the unit's end, in its net folder (the manager's; the unit's read-only).
	loopSock = "loop.sock"
	// maxParked: the runner's parked connections kept (more are closed).
	maxParked = 16
	// maxLoopConns: connections to the chat's loopback at once.
	maxLoopConns = 64
	// parkWait: how long a dial waits for the runner to park a connection.
	parkWait = 5 * time.Second
	// dialWait: how long the runner may take to connect and answer.
	dialWait = 15 * time.Second
)

// serveWebLocked serves the chat's web.sock in its socket folder (m.mu held, as Attach): the runner's
// parked connections.
func (m *Manager) serveWebLocked(d *browser, sockDir string, owner Owner) error {
	path := filepath.Join(sockDir, webSock)
	_ = os.Remove(path)
	ln, err := sidecar.ListenUnix(path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Lchown(path, owner.UID, owner.GID); err != nil {
			ln.Close()
			return err
		}
	}
	if d.parked == nil {
		d.parked = make(chan net.Conn, maxParked)
	}
	d.web = ln
	parked := d.parked
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case parked <- c:
			default: // (more than the runner needs: closed, it parks again later)
				c.Close()
			}
		}
	}()
	return nil
}

// closeWebLocked stops serving the chat's web.sock and drops its parked connections (m.mu held).
func (d *browser) closeWebLocked() {
	if d.web != nil {
		d.web.Close()
		d.web = nil
	}
	for d.parked != nil {
		select {
		case c := <-d.parked:
			c.Close()
		default:
			return
		}
	}
}

// dialChat connects to port on the chat container's loopback through the runner.
func (m *Manager) dialChat(ctx context.Context, d *browser, port int) (net.Conn, error) {
	if switchboardPort(port) {
		return nil, fmt.Errorf("port %d of the chat's localhost is Switchboard's own: its browser can't open it", port)
	}
	m.mu.Lock()
	parked := d.parked
	m.mu.Unlock()
	if parked == nil {
		return nil, errNoRunner
	}
	// (a parked connection may be dead: the container was made again, its runner restarted.
	// One that closes before answering is passed over; one that answers, OK or not, is final)
	for tries := 0; tries < maxParked+1; tries++ {
		var pc net.Conn
		wait := time.NewTimer(parkWait)
		select {
		case pc = <-parked:
			wait.Stop()
		case <-wait.C:
			return nil, errNoRunner
		case <-ctx.Done():
			wait.Stop()
			return nil, ctx.Err()
		}
		up, err := dialThrough(pc, port, dialWait)
		if err == nil {
			return up, nil
		}
		pc.Close()
		var r *dialRefused
		var ne net.Error
		switch {
		case errors.As(err, &r):
			return nil, err
		case errors.As(err, &ne) && ne.Timeout():
			return nil, errors.New("the chat's runner didn't answer")
		case errors.Is(err, io.EOF) || errors.As(err, &ne):
			// (closed before it answered: a dead one, the next)
		default:
			return nil, errors.New("the chat's runner answered nothing it should")
		}
	}
	return nil, errNoRunner
}

// errNoRunner: no parked connection of the chat's runner.
var errNoRunner = errors.New("the chat's container isn't reachable now (its runner hasn't connected)")

// serveLoop serves a browser's net/loop.sock: its launcher's dial lines.
func (m *Manager) serveLoop(d *browser) error {
	m.stopLoop(d)
	dir := filepath.Join(m.chatDir(d.thread), "net")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, loopSock)
	_ = os.Remove(path)
	ln, err := sidecar.ListenUnix(path)
	if err != nil {
		return err
	}
	if err := m.ownSocket(path); err != nil {
		ln.Close()
		return err
	}
	m.mu.Lock()
	d.loop = ln
	m.mu.Unlock()
	sem := make(chan struct{}, maxLoopConns)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case sem <- struct{}{}:
			default:
				_, _ = io.WriteString(c, "ERR too many connections to the chat's localhost at once\n")
				c.Close()
				continue
			}
			go func() {
				defer func() { <-sem }()
				m.loopConn(d, c)
			}()
		}
	}()
	return nil
}

func (m *Manager) stopLoop(d *browser) {
	m.mu.Lock()
	ln := d.loop
	d.loop = nil
	m.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
}

// loopConn answers one of the launcher's dial lines.
func (m *Manager) loopConn(d *browser, c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	line, err := readLine(br)
	if err != nil {
		return
	}
	port, ok := parseDial(line)
	if !ok {
		_, _ = io.WriteString(c, "ERR not a dial line\n")
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(context.Background(), parkWait+dialWait)
	up, err := m.dialChat(ctx, d, port)
	cancel()
	if err != nil {
		fmt.Fprintf(c, "ERR %s\n", oneLine(err.Error()))
		return
	}
	defer up.Close()
	if _, err := io.WriteString(c, "OK\n"); err != nil {
		return
	}
	sidecar.Splice(&sidecar.BufConn{Conn: c, R: br}, up)
}

// oneLine keeps a reason to one line of printable text.
func oneLine(s string) string {
	b := []byte(clip(s, 200))
	for i, c := range b {
		if c < 0x20 || c == 0x7f {
			b[i] = ' '
		}
	}
	return string(b)
}
