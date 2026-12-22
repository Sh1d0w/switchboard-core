package chatweb

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// fakeRunner is the chat's runner as webrelay.ts is: it keeps two connections parked on the
// chat's web.sock and answers each dial line, refusing the ports in refuse and connecting the
// rest to the test's loopback.
type fakeRunner struct {
	sock   string
	refuse map[int]bool
	dials  atomic.Int32
	stop   chan struct{}
	wg     sync.WaitGroup
}

func startFakeRunner(t *testing.T, sock string, refuse ...int) *fakeRunner {
	r := &fakeRunner{sock: sock, refuse: map[int]bool{}, stop: make(chan struct{})}
	for _, p := range refuse {
		r.refuse[p] = true
	}
	for i := 0; i < 2; i++ {
		r.wg.Add(1)
		go r.park()
	}
	t.Cleanup(func() { close(r.stop); r.wg.Wait() })
	return r
}

func (r *fakeRunner) park() {
	defer r.wg.Done()
	for {
		select {
		case <-r.stop:
			return
		default:
		}
		c, err := sidecar.DialUnix(context.Background(), r.sock)
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		go func() { <-r.stop; c.Close() }()
		br := bufio.NewReader(c)
		line, err := readLine(br)
		if err != nil {
			c.Close()
			continue
		}
		r.dials.Add(1)
		port, ok := parseDial(line)
		if !ok || r.refuse[port] {
			io.WriteString(c, "ERR refused by the runner\n")
			c.Close()
			continue
		}
		go func() {
			defer c.Close()
			up, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				fmt.Fprintf(c, "ERR nothing listens on port %d of the chat's localhost\n", port)
				return
			}
			defer up.Close()
			io.WriteString(c, "OK\n")
			sidecar.Splice(&sidecar.BufConn{Conn: c, R: br}, up)
		}()
	}
}

// echoServer echoes each connection on the test's loopback; conns counts them.
func echoServer(t *testing.T) (int, *atomic.Int32) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, &n
}

// webChain is a running browser's chat with its way to the chat's loopback: the manager's
// sockets, a fake runner and the launcher's proxy (no egress: a chat without network).
func webChain(t *testing.T) (m *Manager, proxy string, r *fakeRunner, sockDir string) {
	m, _, _ = newTestManager(t, debian13)
	sockDir = t.TempDir()
	if err := m.Attach("c1", "p1", sockDir, Owner{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), "c1", "p1", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	r = startFakeRunner(t, filepath.Join(sockDir, webSock), 7777)
	px := sidecar.NewProxy(proxyTarget, nil)
	px.Local = loopRoute{sock: filepath.Join(m.chatDir("c1"), "net", loopSock)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go px.Serve(ln)
	return m, ln.Addr().String(), r, sockDir
}

func TestBrowserReachesTheChatsLocalhost(t *testing.T) {
	_, proxy, r, _ := webChain(t)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, "%s %s %s", req.Method, req.URL.RequestURI(), req.Host)
	}))
	defer app.Close()
	appPort := app.Listener.Addr().(*net.TCPAddr).Port
	pu, _ := url.Parse("http://" + proxy)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	get := func(u string, h ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", u, nil)
		for i := 0; i < len(h); i += 2 {
			req.Header.Set(h[i], h[i+1])
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	nav := []string{"Sec-Fetch-Site", "none", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"}
	// the agent's navigation reaches the app as the agent's curl would: origin form, its Host
	host := fmt.Sprintf("localhost:%d", appPort)
	if code, body := get("http://"+host+"/a?b=1", nav...); code != 200 || body != "GET /a?b=1 "+host {
		t.Fatalf("%d %q", code, body)
	}
	if code, body := get(fmt.Sprintf("http://app.localhost:%d/x", appPort), nav...); code != 200 || !strings.HasSuffix(body, "app.localhost:"+fmt.Sprint(appPort)) {
		t.Fatalf("app.localhost: %d %q", code, body)
	}
	// a public page's image: refused before anything reaches the chat
	before := r.dials.Load()
	code, body := get("http://"+host+"/img", "Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "image", "Referer", "http://example.com/")
	if code != 403 || !strings.Contains(body, "Switchboard:") || r.dials.Load() != before {
		t.Errorf("a public page's image: %d %q (dials %d → %d)", code, body, before, r.dials.Load())
	}
	// no Sec-Fetch-* at all
	if code, _ := get("http://" + host + "/"); code != 403 {
		t.Errorf("no Sec-Fetch: %d", code)
	}
	// Switchboard's own ports: refused by the launcher's proxy, nothing asked of the chat
	if code, body := get("http://localhost:4000/v1/models", nav...); code != 403 || !strings.Contains(body, "Switchboard's own") || r.dials.Load() != before {
		t.Errorf("the gateway: %d %q", code, body)
	}
	// a port the runner refuses, and one where nothing listens: said
	if code, body := get("http://localhost:7777/", nav...); code != 502 || !strings.Contains(body, "refused by the runner") {
		t.Errorf("the runner's own: %d %q", code, body)
	}
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadPort := dead.Addr().(*net.TCPAddr).Port
	dead.Close()
	if code, body := get(fmt.Sprintf("http://localhost:%d/", deadPort), nav...); code != 502 || !strings.Contains(body, "nothing listens") {
		t.Errorf("nothing there: %d %q", code, body)
	}
	// a public name, lvh.me's kind included, never goes to the chat (here: no network)
	before = r.dials.Load()
	if code, _ := get("http://lvh.me:"+fmt.Sprint(appPort)+"/", nav...); code != 502 || r.dials.Load() != before {
		t.Errorf("lvh.me: %d", code)
	}
}

func TestBrowserTunnelsToTheChatsLocalhost(t *testing.T) {
	_, proxy, _, _ := webChain(t)
	echo, conns := echoServer(t)
	tunnel := func(first string) (string, error) {
		c, err := net.Dial("tcp", proxy)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(c, "CONNECT localhost:%d HTTP/1.1\r\nHost: localhost:%d\r\n\r\n", echo, echo)
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("CONNECT: %v %v", resp, err)
		}
		io.WriteString(c, first)
		b := make([]byte, len(first))
		_, err = io.ReadFull(br, b)
		return string(b), err
	}
	ws := "GET /hmr HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nOrigin: http://localhost:5173\r\n\r\n"
	if got, err := tunnel(ws); err != nil || got != ws {
		t.Errorf("a loopback page's WebSocket: %q %v", got, err)
	}
	tls := "\x16\x03\x01\x00\x05hello"
	if got, err := tunnel(tls); err != nil || got != tls {
		t.Errorf("TLS: %q %v", got, err)
	}
	n := conns.Load()
	evil := strings.Replace(ws, "http://localhost:5173", "https://example.com", 1)
	if got, _ := tunnel(evil); !strings.HasPrefix(got, "HTTP/1.1 403") {
		t.Errorf("a public page's WebSocket: %q", got)
	}
	if conns.Load() != n {
		t.Error("a refused tunnel reached the chat's port")
	}
}

// The manager refuses Switchboard's ports on its own, whatever the unit writes on loop.sock,
// and passes over the runner's dead connections.
func TestManagerLoopSocket(t *testing.T) {
	m, _, r, _ := webChain(t)
	echo, _ := echoServer(t)
	loop := filepath.Join(m.chatDir("c1"), "net", loopSock)
	dial := func(line string) (string, net.Conn) {
		t.Helper()
		c, err := sidecar.DialUnix(context.Background(), loop)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(15 * time.Second))
		io.WriteString(c, line)
		l, _ := readLine(bufio.NewReader(c))
		return l, c
	}
	before := r.dials.Load()
	for _, p := range SwitchboardPorts {
		if l, c := dial(fmt.Sprintf("DIAL %d\n", p)); !strings.HasPrefix(l, "ERR") {
			t.Errorf("port %d: %q", p, l)
		} else {
			c.Close()
		}
	}
	for _, bad := range []string{"DIAL 0\n", "CONNECT x\n", "DIAL 80 81\n"} {
		if l, c := dial(bad); !strings.HasPrefix(l, "ERR") {
			t.Errorf("%q: %q", bad, l)
		} else {
			c.Close()
		}
	}
	if r.dials.Load() != before {
		t.Error("the runner was asked for a port the manager refuses")
	}
	l, c := dial(fmt.Sprintf("DIAL %d\n", echo))
	if l != "OK" {
		t.Fatalf("%q", l)
	}
	io.WriteString(c, "ping")
	b := make([]byte, 4)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
		t.Errorf("%q %v", b, err)
	}
	c.Close()
}

// A parked connection that died (its container was made again) is passed over; the next is
// taken.
func TestManagerPassesOverDeadConnections(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	sockDir := t.TempDir()
	if err := m.Attach("c1", "p1", sockDir, Owner{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), "c1", "p1", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	echo, _ := echoServer(t)
	web := filepath.Join(sockDir, webSock)
	dead, err := sidecar.DialUnix(context.Background(), web)
	if err != nil {
		t.Fatal(err)
	}
	waitParked(t, m, "c1", 1) // (taken in first)
	dead.Close()
	live, err := sidecar.DialUnix(context.Background(), web)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	go func() {
		br := bufio.NewReader(live)
		if l, err := readLine(br); err != nil || l != fmt.Sprintf("DIAL %d", echo) {
			t.Errorf("the runner got %q %v", l, err)
			return
		}
		up, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", echo))
		if err != nil {
			return
		}
		io.WriteString(live, "OK\n")
		sidecar.Splice(&sidecar.BufConn{Conn: live, R: br}, up)
	}()
	waitParked(t, m, "c1", 2)
	c, err := sidecar.DialUnix(context.Background(), filepath.Join(m.chatDir("c1"), "net", loopSock))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	fmt.Fprintf(c, "DIAL %d\n", echo)
	br := bufio.NewReader(c)
	if l, err := readLine(br); l != "OK" {
		t.Fatalf("%q %v", l, err)
	}
	io.WriteString(c, "ping")
	b := make([]byte, 4)
	if _, err := io.ReadFull(br, b); err != nil || string(b) != "ping" {
		t.Errorf("%q %v", b, err)
	}
	// Release drops the chat's parked connections and its socket
	m.Release("c1")
	if _, err := sidecar.DialUnix(context.Background(), web); err == nil {
		t.Error("web.sock outlived Release")
	}
}

// waitParked waits until the chat's web.sock has taken n connections in.
func waitParked(t *testing.T, m *Manager, chat string, n int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		m.mu.Lock()
		got := 0
		if d := m.webs[chat]; d != nil {
			got = len(d.parked)
		}
		m.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d of %d connections parked", got, n)
		}
	}
}
