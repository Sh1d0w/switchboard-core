package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// Proxy is the proxy half of a sidecar's relay: the HTTP proxy its program is told to use
// (the emulator's -http-proxy, Chrome's --proxy-server), in the unit's empty network
// namespace, the program's only way out. Each CONNECT and absolute-URI request goes on to the
// chat's egress proxy (Egress), which decides as it does for the chat itself, once Target
// has said where it goes: the kind's rule (a device's fake addresses back to names; a
// browser's host names) refuses the rest. A browser's proxy has a second way, Local: the
// chat's own loopback.
type Proxy struct {
	// Target is where a request for hostport goes (an error: refused, 403).
	Target func(hostport string) (host, port string, err error)
	// Egress connects to the chat's egress proxy (nil, or failing: refused, 502).
	Egress func(ctx context.Context) (net.Conn, error)
	// Local, when set, takes the hosts it claims (as Target named them) to the program's own
	// side instead of the egress, each request checked first (nil: everything goes out).
	Local Local
	sem   chan struct{}
}

// Local is a proxy's way to the chat's own side (a browser's: the chat container's loopback).
// It is chosen by the name a request carries, never by what the name resolves to.
type Local interface {
	// Claims: host (Target's answer) goes this way.
	Claims(host string) bool
	// Dial connects to port there.
	Dial(ctx context.Context, port string) (net.Conn, error)
	// Request checks a plain request before it goes (an error: refused, with its words).
	Request(r *http.Request) error
	// Tunnel checks a tunnel by its first bytes, which it may only Peek: they go on as they
	// came (an error: refused).
	Tunnel(br *bufio.Reader) error
}

// MaxProxyConns: connections at once; more are refused. (As many reach the egress socket this
// process serves for the proxy: LimitListener.)
const MaxProxyConns = 512

// NewProxy makes a Proxy.
func NewProxy(target func(string) (string, string, error), egress func(ctx context.Context) (net.Conn, error)) *Proxy {
	return &Proxy{Target: target, Egress: egress, sem: make(chan struct{}, MaxProxyConns)}
}

// Serve accepts the program's proxy connections on ln until it's closed.
func (p *Proxy) Serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case p.sem <- struct{}{}:
		default: // (too many at once: refused)
			c.Close()
			continue
		}
		go func() {
			defer func() { <-p.sem }()
			p.conn(c)
		}()
	}
}

// Refuse answers a proxy request with status and closes.
func Refuse(c net.Conn, status string) {
	_, _ = io.WriteString(c, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
}

// RefuseWhy answers a proxy request with status and a line of plain text saying why (what
// the program shows for it), and closes.
func RefuseWhy(w io.Writer, status, why string) {
	body := "Switchboard: " + oneLine(why) + "\n"
	_, _ = fmt.Fprintf(w, "HTTP/1.1 %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, len(body), body)
}

// oneLine keeps a reason to printable text of a line (it may hold a runner's words).
func oneLine(s string) string {
	if len(s) > 300 {
		s = s[:300]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// refuse answers a request Target refused: with its reason where there is a page to show it
// (a browser's), as it always was otherwise (a device's).
func (p *Proxy) refuse(c net.Conn, err error) {
	if p.Local == nil {
		Refuse(c, "403 Forbidden")
		return
	}
	RefuseWhy(c, "403 Forbidden", err.Error())
}

// headMax bounds what the proxy peeks of a tunnel's first bytes (a WebSocket's handshake, a
// browser's cookies included): the reader's size.
const headMax = 16 << 10

// requestHeadMax bounds a request's head (its line and headers; a browser's address may be
// long, and its cookies many). http.ReadRequest reads a line of any length by itself: past
// this the connection is closed.
const requestHeadMax = 256 << 10

func (p *Proxy) conn(c net.Conn) {
	defer c.Close()
	lim := &io.LimitedReader{R: c, N: requestHeadMax}
	br := bufio.NewReaderSize(lim, headMax)
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	req, err := http.ReadRequest(br)
	if err != nil {
		return // (the emulator's own probe at start: a connection closed at once)
	}
	lim.N = math.MaxInt64 // (a body, a tunnel: as long as they are)
	_ = c.SetReadDeadline(time.Time{})
	if req.Method == http.MethodConnect {
		p.connect(c, br, req)
		return
	}
	for {
		if !p.forward(c, br, req) {
			return
		}
		lim.N = requestHeadMax
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Minute))
		if req, err = http.ReadRequest(br); err != nil {
			return
		}
		lim.N = math.MaxInt64
		_ = c.SetReadDeadline(time.Time{})
	}
}

// goneIdle: how long a request whose program has ended its side waits for more of its answer
// (as the chat's egress does: core's halfCloseIdle).
const goneIdle = time.Minute

// watchGone watches the program's connection while one of its requests waits upstream, from
// the request's last byte to its answer's: nothing reads the connection then, so a program
// that left (a page closed, a fetch given up) would go unseen while the server says nothing
// (a long poll, an event stream), and its place here and upstream be held for as long. Once
// the program's end is seen the request lasts while its answer moves (a client that only ends
// its sending side still gets its answer): an upstream silent for idle is closed. touch notes
// that the answer moved; stop ends the watch and leaves the connection ready for the next
// request (what the program sent meanwhile stays in br).
func watchGone(c net.Conn, br *bufio.Reader, up net.Conn, idle time.Duration) (touch, stop func()) {
	var last atomic.Int64
	touch = func() { last.Store(time.Now().UnixNano()) }
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		// (the next request's first byte, left in br: the program is there. stop's deadline
		// ends the wait)
		if _, err := br.Peek(1); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			return
		}
		touch()
		t := time.NewTicker(idle / 4)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				if time.Since(time.Unix(0, last.Load())) > idle {
					_ = up.Close()
					return
				}
			}
		}
	}()
	stop = func() {
		close(quit)
		_ = c.SetReadDeadline(time.Now())
		<-done
		_ = c.SetReadDeadline(time.Time{})
	}
	return touch, stop
}

// movingBody is an answer's body that notes when it moved.
type movingBody struct {
	io.ReadCloser
	touch func()
}

func (m movingBody) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	if n > 0 {
		m.touch()
	}
	return n, err
}

// readAnswer reads the answer to req from an upstream, sending the informational ones before
// it (103 Early Hints) on to the program; a 101 is returned as it is.
func readAnswer(ubr *bufio.Reader, req *http.Request, c net.Conn) (*http.Response, error) {
	for {
		resp, err := http.ReadResponse(ubr, req)
		if err != nil || resp.StatusCode < 100 || resp.StatusCode >= 200 || resp.StatusCode == http.StatusSwitchingProtocols {
			return resp, err
		}
		if err := resp.Write(c); err != nil {
			return nil, err
		}
	}
}

func (p *Proxy) dialEgress() (net.Conn, error) {
	if p.Egress == nil {
		return nil, errors.New("no network")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.Egress(ctx)
}

func (p *Proxy) connect(c net.Conn, br *bufio.Reader, req *http.Request) {
	host, port, err := p.Target(req.Host)
	if err != nil {
		p.refuse(c, err)
		return
	}
	if p.Local != nil && p.Local.Claims(host) {
		p.connectLocal(c, br, port)
		return
	}
	up, err := p.dialEgress()
	if err != nil {
		Refuse(c, "502 Bad Gateway")
		return
	}
	defer up.Close()
	target := net.JoinHostPort(host, port)
	fmt.Fprintf(up, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	ubr := bufio.NewReader(up)
	resp, err := http.ReadResponse(ubr, &http.Request{Method: http.MethodConnect})
	if err != nil {
		Refuse(c, "502 Bad Gateway")
		return
	}
	if resp.StatusCode != http.StatusOK {
		Refuse(c, fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode)))
		return
	}
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	if n := br.Buffered(); n > 0 {
		b, _ := br.Peek(n)
		if _, err := up.Write(b); err != nil {
			return
		}
	}
	if n := ubr.Buffered(); n > 0 {
		b, _ := ubr.Peek(n)
		if _, err := c.Write(b); err != nil {
			return
		}
	}
	Splice(c, up)
}

// forward sends one absolute-URI request (plain http) on to the egress proxy and its answer
// back; false: the connection is done.
func (p *Proxy) forward(c net.Conn, br *bufio.Reader, req *http.Request) bool {
	hp := req.URL.Host
	if hp == "" {
		hp = req.Host
	}
	if _, _, err := net.SplitHostPort(hp); err != nil {
		// (no port: plain http's. An IPv6 address comes in its brackets, which JoinHostPort adds)
		hp = net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(hp, "["), "]"), "80")
	}
	host, port, err := p.Target(hp)
	if err != nil {
		p.refuse(c, err)
		return false
	}
	if req.URL.Scheme != "http" {
		Refuse(c, "403 Forbidden")
		return false
	}
	if p.Local != nil && p.Local.Claims(host) {
		return p.forwardLocal(c, br, req, port)
	}
	up, err := p.dialEgress()
	if err != nil {
		Refuse(c, "502 Bad Gateway")
		return false
	}
	defer up.Close()
	req.URL.Host = net.JoinHostPort(host, port)
	if port == "80" { // (an IPv6 address keeps its brackets)
		req.URL.Host = strings.TrimSuffix(req.URL.Host, ":80")
	}
	req.Host = req.URL.Host
	req.Header.Del("Proxy-Connection")
	if err := req.WriteProxy(up); err != nil {
		return false
	}
	touch, stop := watchGone(c, br, up, goneIdle)
	defer stop()
	resp, err := readAnswer(bufio.NewReader(up), req, c)
	if err != nil {
		Refuse(c, "502 Bad Gateway")
		return false
	}
	defer resp.Body.Close()
	resp.Body = movingBody{resp.Body, touch}
	keep := !resp.Close && !req.Close
	if !keep {
		resp.Close = true
	}
	if err := resp.Write(c); err != nil {
		return false
	}
	return keep
}

// connectLocal runs a tunnel to the program's own side: answered at once (the program sends
// nothing before), then checked by its first bytes, and only then connected.
func (p *Proxy) connectLocal(c net.Conn, br *bufio.Reader, port string) {
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	err := p.Local.Tunnel(br)
	_ = c.SetReadDeadline(time.Time{})
	plain := false // (an HTTP request in the tunnel is answered in kind; TLS is just closed)
	// (only what has come: a tunnel that sent nothing in its time isn't waited for again)
	if br.Buffered() > 0 {
		if b, perr := br.Peek(1); perr == nil && b[0] >= 'A' && b[0] <= 'Z' {
			plain = true
		}
	}
	if err != nil {
		if plain {
			RefuseWhy(c, "403 Forbidden", err.Error())
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	up, err := p.Local.Dial(ctx, port)
	cancel()
	if err != nil {
		if plain {
			RefuseWhy(c, "502 Bad Gateway", err.Error())
		}
		return
	}
	defer up.Close()
	if n := br.Buffered(); n > 0 {
		b, _ := br.Peek(n)
		if _, err := up.Write(b); err != nil {
			return
		}
	}
	Splice(c, up)
}

// forwardLocal sends one plain request to the program's own side, as its server gets it from
// a client there (origin form, the Host the program gave), on a connection of its own;
// false: the program's connection is done.
func (p *Proxy) forwardLocal(c net.Conn, br *bufio.Reader, req *http.Request, port string) bool {
	return p.forwardLocalIdle(c, br, req, port, goneIdle)
}

func (p *Proxy) forwardLocalIdle(c net.Conn, br *bufio.Reader, req *http.Request, port string, idle time.Duration) bool {
	if err := p.Local.Request(req); err != nil {
		RefuseWhy(c, "403 Forbidden", err.Error())
		return false
	}
	if req.Header.Get("Upgrade") != "" { // (a program upgrades through a tunnel: never here)
		RefuseWhy(c, "403 Forbidden", "an upgrade is made through a tunnel")
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	up, err := p.Local.Dial(ctx, port)
	cancel()
	if err != nil {
		RefuseWhy(c, "502 Bad Gateway", err.Error())
		return false
	}
	defer up.Close()
	keep := !req.Close
	req.Header.Del("Proxy-Connection")
	req.Header.Del("Proxy-Authorization")
	req.Close = true // (one request on each connection there)
	if err := req.Write(up); err != nil {
		return false
	}
	touch, stop := watchGone(c, br, up, idle)
	defer stop()
	resp, err := readAnswer(bufio.NewReader(up), req, c)
	if err != nil {
		RefuseWhy(c, "502 Bad Gateway", "no answer from the chat's port "+port)
		return false
	}
	defer resp.Body.Close()
	resp.Body = movingBody{resp.Body, touch}
	if resp.StatusCode == http.StatusSwitchingProtocols { // (asked for nothing of the kind)
		return false
	}
	// (the answer's Connection is the server's with this proxy, not the program's: the
	// program's connection is kept when the answer's length is known)
	if resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 {
		keep = false
	}
	resp.Close = !keep
	if err := resp.Write(c); err != nil {
		return false
	}
	return keep
}

// PeekHead peeks an HTTP request's head (through its blank line) without taking it from br,
// at most br's size (an error: no whole head in that).
func PeekHead(br *bufio.Reader) ([]byte, error) {
	for {
		// (what is buffered first: a Peek past it waits for more, which may never come)
		b, _ := br.Peek(br.Buffered())
		if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 {
			return b[:i+4], nil
		}
		if len(b) >= br.Size() {
			return nil, errors.New("a request's head too long")
		}
		if _, err := br.Peek(len(b) + 1); err != nil {
			if b, _ := br.Peek(br.Buffered()); bytes.Contains(b, []byte("\r\n\r\n")) {
				continue
			}
			return nil, err
		}
	}
}

// BufConn is a connection whose first bytes were read into R (a peek, a reply's line):
// reads take them first.
type BufConn struct {
	net.Conn
	R *bufio.Reader
}

func (b *BufConn) Read(p []byte) (int, error) { return b.R.Read(p) }

// CloseWrite ends the sending half (the whole connection when it has none).
func (b *BufConn) CloseWrite() error {
	CloseWrite(b.Conn)
	return nil
}

// Splice copies both ways until both ends are done.
func Splice(a, b net.Conn) {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(b, a)
		CloseWrite(b)
		close(done)
	}()
	_, _ = io.Copy(a, b)
	CloseWrite(a)
	<-done
}

// CloseWrite ends c's sending half (the whole connection when it has none).
func CloseWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}
