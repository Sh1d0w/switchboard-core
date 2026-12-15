package sidecar

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A head that has all come, on a connection that stays open, is read without waiting for more;
// one that comes in pieces is read once whole; the bytes stay for whoever reads next.
func TestPeekHead(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	head := "GET /json/version HTTP/1.1\r\nHost: 127.0.0.1:9222\r\n\r\n"
	go func() {
		b.Write([]byte(head[:10]))
		time.Sleep(50 * time.Millisecond)
		b.Write([]byte(head[10:] + "body"))
	}()
	br := bufio.NewReaderSize(a, 4096)
	a.SetDeadline(time.Now().Add(5 * time.Second))
	got, err := PeekHead(br)
	if err != nil || string(got) != head {
		t.Fatalf("%q %v", got, err)
	}
	if first, _ := br.Peek(3); string(first) != "GET" {
		t.Errorf("taken: %q", first)
	}
	// too long, and a connection that ends first
	if _, err := PeekHead(bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", 5000)), 4096)); err == nil {
		t.Error("a head past the buffer")
	}
	if _, err := PeekHead(bufio.NewReader(strings.NewReader("GET / HTTP/1.1\r\n"))); err == nil {
		t.Error("half a head")
	}
}

// fakeLocal is a proxy's own side: every host, each connection to the test's server at addr.
type fakeLocal struct {
	addr   string
	tunnel func(*bufio.Reader) error
}

func (fakeLocal) Claims(string) bool          { return true }
func (fakeLocal) Request(*http.Request) error { return nil }
func (f fakeLocal) Tunnel(br *bufio.Reader) error {
	if f.tunnel != nil {
		return f.tunnel(br)
	}
	return nil
}
func (f fakeLocal) Dial(ctx context.Context, _ string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", f.addr)
}

func localProxy(t *testing.T, l Local) string {
	t.Helper()
	p := NewProxy(func(hp string) (string, string, error) { return net.SplitHostPort(hp) }, nil)
	p.Local = l
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go p.Serve(ln)
	return ln.Addr().String()
}

// A program that leaves while its request waits for an answer that doesn't come (a long poll,
// a silent event stream) is seen: the request upstream ends, its place isn't held.
func TestProxySeesTheProgramGone(t *testing.T) {
	for _, headers := range []bool{false, true} {
		got, ended := make(chan struct{}), make(chan struct{})
		up, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer up.Close()
		go func() {
			c, err := up.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			if _, err := http.ReadRequest(br); err != nil {
				return
			}
			if headers { // (an event stream: its head, then nothing)
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
			}
			close(got)
			_, _ = br.ReadByte() // (until the proxy gives the request up)
			close(ended)
		}()
		p := NewProxy(func(hp string) (string, string, error) { return net.SplitHostPort(hp) }, nil)
		p.Local = fakeLocal{addr: up.Addr().String()}
		a, b := net.Pipe()
		done := make(chan struct{})
		go func() {
			br := bufio.NewReader(b)
			req, err := http.ReadRequest(br)
			if err != nil {
				t.Error(err)
				return
			}
			touch, stop := watchGone(b, br, nil, time.Hour)
			touch()
			stop() // (a watch that ends leaves the connection as it was)
			p.forwardLocalIdle(b, br, req, "80", 200*time.Millisecond)
			close(done)
		}()
		io.WriteString(a, "GET http://localhost/events HTTP/1.1\r\nHost: localhost\r\n\r\n")
		<-got
		if headers {
			a.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := http.ReadResponse(bufio.NewReader(a), nil); err != nil {
				t.Fatal(err)
			}
		}
		a.Close()
		for _, ch := range []chan struct{}{ended, done} {
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				t.Fatalf("headers %v: the request outlived its program", headers)
			}
		}
	}
}

// The next request of a program that stayed is served after one that was watched.
func TestProxyKeepsTheConnectionAfterAWatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		io.WriteString(w, "ok "+r.URL.Path)
	}))
	defer srv.Close()
	addr := localProxy(t, fakeLocal{addr: srv.Listener.Addr().String()})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	// (an IPv6 address without a port among them: http://[::1]/ is port 80's)
	for host, path := range map[string]string{"localhost": "/1", "[::1]": "/2", "[::1]:8080": "/3", "127.0.0.1": "/4"} {
		io.WriteString(c, "GET http://"+host+path+" HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "ok "+path {
			t.Errorf("%s: %q", path, b)
		}
	}
}

// A request's head has a bound: a line that never ends closes the connection.
func TestProxyBoundsARequestsHead(t *testing.T) {
	addr := localProxy(t, fakeLocal{})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	go func() {
		chunk := []byte("GET http://localhost/" + strings.Repeat("a", 64<<10))
		for i := 0; i < 16; i++ { // (1 MiB, four times the bound)
			if _, err := c.Write(chunk); err != nil {
				return
			}
			chunk = chunk[21:]
		}
	}()
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("answered")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("a head past the bound was read on")
	}
}

// A tunnel that sends nothing in its time is closed, not waited for again.
func TestProxyClosesASilentTunnel(t *testing.T) {
	addr := localProxy(t, fakeLocal{tunnel: func(br *bufio.Reader) error {
		return errors.New("the tunnel sent nothing") // (as after its wait)
	}})
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(c, "CONNECT localhost:3000 HTTP/1.1\r\nHost: localhost:3000\r\n\r\n")
	br := bufio.NewReader(c)
	if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("the silent tunnel wasn't closed: %v", err)
	}
}
