package core

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A client that half-closes after its request (busybox wget through a proxy) gets its answer.
func TestEgressHalfClose(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("UPSTREAM-OK"))
	}))
	defer up.Close()
	x := NewEgressProxy(func() (NetPolicy, error) { return NetPolicy{Network: "open"}, nil }, func(string, string) {}).(*egressProxy)
	x.tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", up.Listener.Addr().String())
	}
	px := httptest.NewServer(x)
	defer px.Close()
	c, err := net.Dial("tcp", px.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("GET http://example.test/ HTTP/1.1\r\nHost: example.test\r\n\r\n"))
	_ = c.(*net.TCPConn).CloseWrite()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	_, _ = bufio.NewReader(resp.Body).WriteTo(&b)
	if resp.StatusCode != 200 || b.String() != "UPSTREAM-OK" {
		t.Fatalf("%d %q", resp.StatusCode, b.String())
	}
}

// A client that leaves altogether while the upstream sends nothing: the upstream request is
// given up (it isn't held open for ever on the client's behalf).
func TestEgressClientGone(t *testing.T) {
	ended := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // (a long poll: nothing more until it's given up)
		close(ended)
	}))
	defer up.Close()
	defer up.CloseClientConnections() // (first: a failed test doesn't hang on the stalled one)
	x := NewEgressProxy(func() (NetPolicy, error) { return NetPolicy{Network: "open"}, nil }, func(string, string) {}).(*egressProxy)
	x.idle = 200 * time.Millisecond
	x.tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", up.Listener.Addr().String())
	}
	px := httptest.NewServer(x)
	defer px.Close()
	c, err := net.Dial("tcp", px.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("GET http://example.test/poll HTTP/1.1\r\nHost: example.test\r\n\r\n"))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if resp, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	c.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream request outlived its client")
	}
}
