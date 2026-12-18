package chatweb

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

const versionReq = "GET /json/version HTTP/1.1\r\nHost: 127.0.0.1:9222\r\n\r\n"

// ask sends what on the chat's cdp.sock and reads n bytes of the answer (all of it, n < 0).
func ask(t *testing.T, sock, what string, n int) string {
	t.Helper()
	c, err := sidecar.DialUnix(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(c, what)
	if n < 0 {
		b, _ := io.ReadAll(c)
		return string(b)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("%v (%q)", err, b)
	}
	return string(b)
}

func TestLazyStart(t *testing.T) {
	m, f, _ := newTestManager(t, debian13)
	ctx := context.Background()
	dir := t.TempDir()
	if err := m.Attach("c1", "p1", dir, Owner{}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, cdpSock)
	// no lazy start on this machine: said, nothing started
	if got := ask(t, sock, versionReq, -1); !strings.Contains(got, " 503 ") || !strings.Contains(got, "switchboard_browser_start") {
		t.Errorf("%q", got)
	}
	var asked atomic.Int32
	var refuse atomic.Value
	refuse.Store("")
	m.cfg.LazyStart = func(ctx context.Context, thread string) (StartOpts, error) {
		asked.Add(1)
		if thread != "c1" {
			t.Errorf("thread %q", thread)
		}
		if r := refuse.Load().(string); r != "" {
			return StartOpts{}, errors.New(r)
		}
		return StartOpts{}, nil
	}
	// a bare connection (a port scan), a request that isn't a debugging one: nothing starts
	c, err := sidecar.DialUnix(ctx, sock)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	c.Close()
	for _, probe := range []string{"HELLO\r\n\r\n", "GET / HTTP/1.1\r\nHost: x\r\n\r\n", "GET /admin HTTP/1.1\r\nHost: x\r\n\r\n", "DELETE /json/version HTTP/1.1\r\nHost: x\r\n\r\n"} {
		if got := ask(t, sock, probe, -1); strings.Contains(got, " 503 ") {
			t.Errorf("%q: %q", probe, got)
		}
	}
	if asked.Load() != 0 || len(f.Started()) != 0 {
		t.Fatalf("started by a probe: %d %d", asked.Load(), len(f.Started()))
	}
	// the control plane says no (the project's browser is off): said
	refuse.Store("this project's browser is off")
	if got := ask(t, sock, versionReq, -1); !strings.Contains(got, " 503 ") || !strings.Contains(got, "this project's browser is off") {
		t.Errorf("%q", got)
	}
	refuse.Store("")
	// a debugging request starts it, and goes on to Chrome's port (the fake's echoes)
	if got := ask(t, sock, versionReq, len(versionReq)); got != versionReq {
		t.Fatalf("%q", got)
	}
	if s, _ := m.Get("c1"); s.State != Running || len(f.Started()) != 1 {
		t.Fatalf("%+v", s)
	}
	// a WebSocket to a target while it runs: relayed as it is
	ws := "GET /devtools/browser/x HTTP/1.1\r\nUpgrade: websocket\r\n\r\n"
	if got := ask(t, sock, ws, len(ws)); got != ws {
		t.Errorf("%q", got)
	}
	// the user's Stop holds: no request starts it, the agent is told why
	if err := m.Stop(ctx, "c1", ByUser); err != nil {
		t.Fatal(err)
	}
	if got := ask(t, sock, versionReq, -1); !strings.Contains(got, " 503 ") || !strings.Contains(got, "the user stopped") {
		t.Errorf("held: %q", got)
	}
	if len(f.Started()) != 1 || !m.Held("c1") {
		t.Fatal("started past the user's Stop")
	}
	// a Stop of the user's on a browser already stopped holds too
	if err := m.Stop(ctx, "c2", ByUser); err != nil || m.Held("c2") {
		t.Errorf("a chat without a browser: %v", err)
	}
	if err := m.Attach("c3", "p1", t.TempDir(), Owner{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(ctx, "c3", ByUser); err != nil || !m.Held("c3") {
		t.Errorf("a stopped browser's Stop didn't hold: %v", err)
	}
	if _, err := os.Stat(m.statePath("c3")); err == nil {
		t.Error("a chat that never had a browser got a state")
	}
	// one that starts (its boot is cancelled, by this Stop): held, and saved
	if err := m.Attach("c4", "p1", t.TempDir(), Owner{}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	d := m.webs["c4"]
	boot := make(chan struct{})
	d.state, d.boot = Starting, boot
	d.cancelBoot = func() { d.state, d.boot = Stopped, nil; close(boot) } // (called under m.mu)
	m.mu.Unlock()
	if err := m.Stop(ctx, "c4", ByUser); err != nil || !m.Held("c4") {
		t.Errorf("a Stop during the start didn't hold: %v", err)
	}
	if _, err := os.Stat(m.statePath("c4")); err != nil {
		t.Errorf("the hold wasn't saved: %v", err)
	}
	// and after this machine's agent restarts
	m2, err := New(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	m2.adopt(ctx)
	if !m2.Held("c1") {
		t.Error("the hold was forgotten")
	}
	// the agent's own start ends it; a stop by idle doesn't hold
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	if m.Held("c1") {
		t.Error("held after the agent's start")
	}
	if err := m.Stop(ctx, "c1", ByIdle); err != nil {
		t.Fatal(err)
	}
	if got := ask(t, sock, versionReq, len(versionReq)); got != versionReq {
		t.Fatalf("after an idle stop: %q", got)
	}
	if len(f.Started()) != 3 {
		t.Errorf("%d starts", len(f.Started()))
	}
}

// A lazy start takes the browser that runs, whatever its viewport.
func TestLazyStartTakesTheRunningOne(t *testing.T) {
	m, f, _ := newTestManager(t, debian13)
	if _, err := m.Start(context.Background(), "c1", "p1", StartOpts{Width: 390, Height: 844}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.startFor(context.Background(), "c1", "", StartOpts{}, true); err != nil {
		t.Fatal(err)
	}
	if len(f.Started()) != 1 {
		t.Errorf("%d starts", len(f.Started()))
	}
}

// A page's request for the debugging port (in a browser of the chat's own) isn't a debugging
// client's: it starts nothing.
func TestLazyStartNotByAPage(t *testing.T) {
	for _, c := range []struct {
		name   string
		header [2]string
		page   bool
	}{
		{"Playwright, curl", [2]string{}, false},
		{"node's fetch", [2]string{"Sec-Fetch-Mode", "cors"}, false},
		{"an address typed into a browser", [2]string{"Sec-Fetch-Site", "none"}, false},
		{"a public page's <img>", [2]string{"Sec-Fetch-Site", "cross-site"}, true},
		{"a localhost page's fetch", [2]string{"Sec-Fetch-Site", "same-site"}, true},
		{"a page's WebSocket", [2]string{"Origin", "https://example.com"}, true},
		{"a sandboxed page's WebSocket", [2]string{"Origin", "null"}, true},
	} {
		r := httptest.NewRequest("GET", "/json/version", nil)
		if c.header[0] != "" {
			r.Header.Set(c.header[0], c.header[1])
		}
		if got := pageRequest(r); got != c.page {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	m, f, _ := newTestManager(t, debian13)
	dir := t.TempDir()
	if err := m.Attach("c1", "p1", dir, Owner{}); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	m.cfg.LazyStart = func(ctx context.Context, thread string) (StartOpts, error) {
		asked.Add(1)
		return StartOpts{}, nil
	}
	req := "GET /json/version HTTP/1.1\r\nHost: 127.0.0.1:9222\r\nSec-Fetch-Site: cross-site\r\nSec-Fetch-Mode: no-cors\r\nSec-Fetch-Dest: image\r\n\r\n"
	if got := ask(t, filepath.Join(dir, cdpSock), req, -1); !strings.Contains(got, " 403 ") {
		t.Errorf("%q", got)
	}
	if asked.Load() != 0 || len(f.Started()) != 0 {
		t.Errorf("a page started the browser: asked %d, %d starts", asked.Load(), len(f.Started()))
	}
}

func TestCDPRequest(t *testing.T) {
	for _, c := range []struct {
		line string
		want bool
	}{
		{"GET /json/version", true}, {"GET /json", true}, {"GET /json/list", true}, {"PUT /json/new?about:blank", true},
		{"GET /devtools/browser/abc", true}, {"HEAD /json/version", true},
		{"GET /", false}, {"GET /jsonx", false}, {"GET /devtools", false}, {"DELETE /json/version", false}, {"OPTIONS /json", false},
	} {
		method, path, _ := strings.Cut(c.line, " ")
		if got := cdpRequest(httptest.NewRequest(method, path, nil)); got != c.want {
			t.Errorf("%s: %v", c.line, got)
		}
	}
}

// The agent's start ends the user's hold for good, also when it fails before the browser's
// state is written again: the next run of this machine's agent doesn't bring the hold back.
func TestHoldEndedByAFailedStartStaysEnded(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	ctx := context.Background()
	if _, err := m.Start(ctx, "c1", "p1", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(ctx, "c1", ByUser); err != nil || !m.Held("c1") {
		t.Fatalf("not held: %v", err)
	}
	// (the cache folder, which a stop removes, in the way as a file: the start fails on the
	// chat's folders, before the launch)
	if err := os.WriteFile(filepath.Join(m.chatDir("c1"), "cache"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err == nil {
		t.Fatal("started")
	}
	if m.Held("c1") {
		t.Fatal("held after the agent's start")
	}
	m2, err := New(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	m2.adopt(ctx)
	if m2.Held("c1") {
		t.Error("the hold came back after a restart")
	}
}
