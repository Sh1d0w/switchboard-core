package sidecar

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// Proxy is the proxy half of a sidecar's relay: the HTTP proxy its program is told to use
// (the emulator's -http-proxy, Chrome's --proxy-server), in the unit's empty network
// namespace, the program's only way out. Each CONNECT and absolute-URI request goes on to the
// chat's egress proxy (Egress), which decides as it does for the chat itself, once Target
// has said where it goes: the kind's rule (a device's fake addresses back to names; a
// browser's host names) refuses the rest.
type Proxy struct {
	// Target is where a request for hostport goes (an error: refused, 403).
	Target func(hostport string) (host, port string, err error)
	// Egress connects to the chat's egress proxy (nil, or failing: refused, 502).
	Egress func(ctx context.Context) (net.Conn, error)
	sem    chan struct{}
}

// maxProxyConns: connections at once; more are refused.
const maxProxyConns = 512

// NewProxy makes a Proxy.
func NewProxy(target func(string) (string, string, error), egress func(ctx context.Context) (net.Conn, error)) *Proxy {
	return &Proxy{Target: target, Egress: egress, sem: make(chan struct{}, maxProxyConns)}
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

func (p *Proxy) conn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	req, err := http.ReadRequest(br)
	if err != nil {
		return // (the emulator's own probe at start: a connection closed at once)
	}
	_ = c.SetReadDeadline(time.Time{})
	if req.Method == http.MethodConnect {
		p.connect(c, br, req)
		return
	}
	for {
		if !p.forward(c, req) {
			return
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Minute))
		if req, err = http.ReadRequest(br); err != nil {
			return
		}
		_ = c.SetReadDeadline(time.Time{})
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
		Refuse(c, "403 Forbidden")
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
func (p *Proxy) forward(c net.Conn, req *http.Request) bool {
	hp := req.URL.Host
	if hp == "" {
		hp = req.Host
	}
	if _, _, err := net.SplitHostPort(hp); err != nil {
		hp = net.JoinHostPort(hp, "80")
	}
	host, port, err := p.Target(hp)
	if err != nil || req.URL.Scheme != "http" {
		Refuse(c, "403 Forbidden")
		return false
	}
	up, err := p.dialEgress()
	if err != nil {
		Refuse(c, "502 Bad Gateway")
		return false
	}
	defer up.Close()
	req.URL.Host = net.JoinHostPort(host, port)
	if port == "80" {
		req.URL.Host = host
	}
	req.Host = req.URL.Host
	req.Header.Del("Proxy-Connection")
	if err := req.WriteProxy(up); err != nil {
		return false
	}
	resp, err := http.ReadResponse(bufio.NewReader(up), req)
	if err != nil {
		Refuse(c, "502 Bad Gateway")
		return false
	}
	defer resp.Body.Close()
	keep := !resp.Close && !req.Close
	if !keep {
		resp.Close = true
	}
	if err := resp.Write(c); err != nil {
		return false
	}
	return keep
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
