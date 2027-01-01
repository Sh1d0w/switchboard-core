// Package link carries a helper's calls to its control plane through the computer that holds the
// machine's token: HTTP/2 over one stream (a `docker exec -i`), the helper the client.
package link

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// maxCalls is how many calls the link carries at once (the rest wait): past the server's stream
// limit the transport would dial a second connection, and there is one stream only.
const maxCalls, maxStreams = 128, 250

// pingAfter is how long the link may be silent before it is asked whether it still works.
const pingAfter = 15 * time.Second

// ErrDown: no link is attached now.
var ErrDown = errors.New("the link to this machine's control plane is down")

func http2Only() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return p
}

// Serve answers the calls that come over stream with h, until stream or ctx ends.
func Serve(ctx context.Context, stream io.ReadWriteCloser, h http.Handler) error {
	c := newConn(stream)
	srv := &http.Server{Handler: h, Protocols: http2Only(), BaseContext: func(net.Listener) context.Context { return ctx },
		HTTP2: &http.HTTP2Config{MaxConcurrentStreams: maxStreams, SendPingTimeout: pingAfter, PingTimeout: pingAfter}}
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	defer stop()
	defer srv.Close()
	err := srv.Serve(&oneListener{c: c, done: c.closed})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// oneListener hands out one connection, then waits for its end.
type oneListener struct {
	c    net.Conn
	done chan struct{}
	once sync.Once
}

func (l *oneListener) Accept() (c net.Conn, err error) {
	l.once.Do(func() { c = l.c })
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *oneListener) Close() error   { return l.c.Close() }
func (l *oneListener) Addr() net.Addr { return addr{} }

// conn is a stream as a net.Conn. Its deadlines do nothing: HTTP/2's pings end a dead one.
type conn struct {
	io.ReadWriteCloser
	once   sync.Once
	closed chan struct{}
}

func newConn(s io.ReadWriteCloser) *conn {
	return &conn{ReadWriteCloser: s, closed: make(chan struct{})}
}

func (c *conn) Close() (err error) {
	c.once.Do(func() { err = c.ReadWriteCloser.Close(); close(c.closed) })
	return err
}
func (c *conn) LocalAddr() net.Addr              { return addr{} }
func (c *conn) RemoteAddr() net.Addr             { return addr{} }
func (c *conn) SetDeadline(time.Time) error      { return nil }
func (c *conn) SetReadDeadline(time.Time) error  { return nil }
func (c *conn) SetWriteDeadline(time.Time) error { return nil }

type addr struct{}

func (addr) Network() string { return "link" }
func (addr) String() string  { return "link" }

// Client makes calls over the newest stream attached to it.
type Client struct {
	sem chan struct{}

	mu  sync.Mutex
	cur *attached // nil: down
}

type attached struct {
	conn net.Conn
	rt   *http.Transport
}

func NewClient() *Client {
	return &Client{sem: make(chan struct{}, maxCalls)}
}

// Attach makes stream the link once greet, its first call, succeeded; the one before it is
// closed. The first call is alone: two at once would each dial.
func (c *Client) Attach(stream io.ReadWriteCloser, greet func(http.RoundTripper) error) error {
	nc := newConn(stream)
	given := make(chan net.Conn, 1)
	given <- nc
	a := &attached{conn: nc, rt: &http.Transport{Protocols: http2Only(), DisableCompression: true,
		HTTP2: &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingAfter},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			select {
			case nc := <-given:
				return nc, nil
			default:
				return nil, ErrDown
			}
		}}}
	if err := greet(a.rt); err != nil {
		nc.Close()
		return err
	}
	c.mu.Lock()
	old := c.cur
	c.cur = a
	c.mu.Unlock()
	if old != nil {
		old.conn.Close()
	}
	go func() {
		<-nc.closed
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.cur == a {
			c.cur = nil
		}
	}()
	return nil
}

// RoundTrip makes a call over the link (ErrDown: none is attached).
func (c *Client) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case c.sem <- struct{}{}:
	case <-r.Context().Done():
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, r.Context().Err()
	}
	release := sync.OnceFunc(func() { <-c.sem })
	c.mu.Lock()
	a := c.cur
	c.mu.Unlock()
	if a == nil {
		release()
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, ErrDown
	}
	resp, err := a.rt.RoundTrip(r)
	if err != nil {
		release()
		return nil, err
	}
	resp.Body = &body{resp.Body, release}
	return resp, nil
}

// body gives its call's place back when it is closed.
type body struct {
	io.ReadCloser
	release func()
}

func (b *body) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}
