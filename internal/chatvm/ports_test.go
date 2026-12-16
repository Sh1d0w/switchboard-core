package chatvm_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// raw sends one request on the chat's socket and returns the connection and its answer.
func raw(t *testing.T, sock, req string) (net.Conn, *http.Response, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, resp, br
}

func portsOf(t *testing.T, resp *http.Response) []uint16 {
	t.Helper()
	var out struct{ Ports []uint16 }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Ports
}

// The runner learns the ports the VM's containers publish (at once when its list is old, when
// they change otherwise), and connects to them; not to others, nor without a running VM.
func TestPorts(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	_, resp, _ := raw(t, sock, "GET /_switchboard/ports?known=1 HTTP/1.1\r\nHost: docker\r\n\r\n")
	if p := portsOf(t, resp); len(p) != 0 { // (no VM: none, and it didn't start one)
		t.Fatalf("ports without a VM: %v", p)
	}
	if _, ok := r.m.Get("t1"); ok {
		t.Fatal("asking for ports started the VM")
	}
	ping(t, sock, "/_ping")
	unit := r.m.UnitName("t1")
	r.f.SetPorts(unit, 8080)
	_, resp, _ = raw(t, sock, "GET /_switchboard/ports?known= HTTP/1.1\r\nHost: docker\r\n\r\n")
	if p := portsOf(t, resp); fmt.Sprint(p) != "[8080]" {
		t.Fatalf("ports: %v", p)
	}
	// a waiting call answers when they change
	done := make(chan []uint16, 1)
	go func() {
		_, resp, _ := raw(t, sock, "GET /_switchboard/ports?known=8080 HTTP/1.1\r\nHost: docker\r\n\r\n")
		done <- portsOf(t, resp)
	}()
	time.Sleep(500 * time.Millisecond)
	select {
	case p := <-done:
		t.Fatalf("answered with no change: %v", p)
	default:
	}
	r.f.SetPorts(unit, 9090, 8080)
	select {
	case p := <-done:
		if fmt.Sprint(p) != "[8080 9090]" {
			t.Fatalf("changed ports: %v", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer to the change")
	}
	c, resp, br := raw(t, sock, "CONNECT /_switchboard/port/9090 HTTP/1.1\r\nHost: docker\r\n\r\n")
	if resp.StatusCode != 200 {
		t.Fatalf("connect: %d", resp.StatusCode)
	}
	_, _ = io.WriteString(c, "hello")
	_ = c.(*net.UnixConn).CloseWrite()
	b, _ := io.ReadAll(br)
	if string(b) != "PORT 9090: hello" {
		t.Fatalf("through the port: %q", b)
	}
	if _, resp, _ := raw(t, sock, "CONNECT /_switchboard/port/7000 HTTP/1.1\r\nHost: docker\r\n\r\n"); resp.StatusCode != 404 {
		t.Fatalf("a port not published: %d", resp.StatusCode)
	}
	_ = r.m.Stop(r.ctx, "t1", chatvm.ByUser)
	if _, resp, _ := raw(t, sock, "CONNECT /_switchboard/port/9090 HTTP/1.1\r\nHost: docker\r\n\r\n"); resp.StatusCode != 404 {
		t.Fatalf("a stopped VM's port: %d", resp.StatusCode)
	}
	if s := r.state(t, "t1"); s.State != chatvm.Stopped {
		t.Fatalf("a port call started it: %s", s.State)
	}
}

// One chat's socket takes a bounded number of connections at once; the next is told why.
func TestConnectionCap(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	var held []net.Conn
	for range 128 { // (each waits: a ports call with nothing to change)
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c, "GET /_switchboard/ports?known= HTTP/1.1\r\nHost: docker\r\n\r\n")
		held = append(held, c)
	}
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	time.Sleep(300 * time.Millisecond)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n") // (it may be answered and closed first)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 503 || !strings.Contains(string(body), "too many Docker connections") {
		t.Fatalf("over the cap: %d %s", resp.StatusCode, body)
	}
}

// One guest slow to answer doesn't hold back the others' stats.
func TestTickParallel(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	ping(t, r.attach(t, "t2"), "/_ping")
	r.f.SetStatsDelay(r.m.UnitName("t1"), 3*time.Second)
	r.f.SetPorts(r.m.UnitName("t2"), 5000)
	go chatvm.TickForTests(r.m, r.ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s := r.state(t, "t2"); fmt.Sprint(s.Ports) == "[5000]" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("a slow guest held the others back")
}

// A request to Switchboard's own calls on a chat's socket is read by the server itself: one
// that goes on without end is given up (it was read into memory whole, however long).
func TestOwnRequestBounded(t *testing.T) {
	r := newRig(t, time.Hour)
	sock := r.attach(t, "t1")
	for _, first := range []string{"GET /_switchboard/ports?known=", "GET /_switchboard/prepare HTTP/1.1\r\nX-Long: ", "CONNECT /_switchboard/port/80 HTTP/1.1\r\nX-Long: "} {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		_, _ = io.WriteString(c, first)
		chunk := []byte(strings.Repeat("1", 32<<10))
		sent, werr := 0, error(nil)
		for sent < 8<<20 && werr == nil {
			var n int
			n, werr = c.Write(chunk)
			sent += n
		}
		c.Close()
		if werr == nil {
			t.Fatalf("%q: took %d bytes of one request", first, sent)
		}
	}
	// (and a call of the usual size still answers)
	_, resp, _ := raw(t, sock, "GET /_switchboard/ports?known=1,2,3 HTTP/1.1\r\nHost: sb\r\n\r\n")
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
}

// A VM adopted after a restart of Switchboard is connected to at once: its published ports are
// asked of the guest then, not only at the runner's next list (the chat's curl, and its
// browser, failed for seconds after every restart).
func TestPortAfterAdopt(t *testing.T) {
	r := newRig(t, time.Hour)
	ping(t, r.attach(t, "t1"), "/_ping")
	r.f.SetPorts(r.m.UnitName("t1"), 8080)
	exe, _ := os.Executable()
	m2, err := chatvm.New(chatvm.Config{Dir: filepath.Join(r.dir, "vm"), Program: exe, Units: r.f, Dial: r.f.Dial, MemMB: 4096, CPUs: 2, IdleAfter: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	chatvm.AdoptForTests(m2, r.ctx)
	r.m = m2
	sock := r.attach(t, "t1")
	c, resp, br := raw(t, sock, "CONNECT /_switchboard/port/8080 HTTP/1.1\r\nHost: docker\r\n\r\n")
	if resp.StatusCode != 200 {
		t.Fatalf("connect after the restart: %d", resp.StatusCode)
	}
	_, _ = io.WriteString(c, "hello")
	_ = c.(*net.UnixConn).CloseWrite()
	if b, _ := io.ReadAll(br); string(b) != "PORT 8080: hello" {
		t.Fatalf("through the port: %q", b)
	}
	if _, resp, _ := raw(t, sock, "CONNECT /_switchboard/port/7000 HTTP/1.1\r\nHost: docker\r\n\r\n"); resp.StatusCode != 404 {
		t.Fatalf("a port not published: %d", resp.StatusCode)
	}
}
