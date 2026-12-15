package chatweb

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Before its gate has passed, the launcher's proxy takes nothing anywhere; it only notes the
// gate's own probe, which only Chrome's requests through the proxy can bring.
func TestGateChecksTheProxyIsInEffect(t *testing.T) {
	l := &launcher{}
	// (the launcher's proxy as it is served, and the request as Chrome sends it there: the
	// probe is known by the proxy's own reading of it, and one not known is no browser at all)
	px := sidecar.NewProxy(l.target, nil)
	px.Local = loopRoute{sock: filepath.Join(t.TempDir(), loopSock)}
	pln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pln.Close()
	go px.Serve(pln)
	srv := fakeChromeVisits(t, "", "", func(u string) {
		p, err := url.Parse(u)
		if err != nil {
			t.Error(err)
			return
		}
		c, err := net.Dial("tcp", pln.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nProxy-Connection: keep-alive\r\nUpgrade-Insecure-Requests: 1\r\nSec-Fetch-Site: none\r\nSec-Fetch-Mode: navigate\r\nSec-Fetch-Dest: document\r\n\r\n", u, p.Host)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden { // (nothing goes anywhere before the gate)
			t.Errorf("the probe was answered %s", resp.Status)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := browserVersion(ctx, strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := dialCDP(ctx, v.WS)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := l.proxyInEffect(ctx, c); err != nil {
		t.Fatal(err)
	}
	// a page that doesn't reach the proxy (no --proxy-server, a bypass for loopback)
	quiet := &launcher{}
	srv2 := fakeChromeVisits(t, "", "", nil)
	v2, _ := browserVersion(ctx, strings.TrimPrefix(srv2.URL, "http://"))
	c2, err := dialCDP(ctx, v2.WS)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	sctx, scancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer scancel()
	if err := quiet.proxyInEffect(sctx, c2); err == nil {
		t.Fatal("a Chrome whose requests don't reach the proxy passed")
	}
	// before the gate, every request is refused, the probe's too
	if _, _, err := l.target("example.com:443"); err == nil {
		t.Error("a request went out before the gate")
	}
	l.open.Store(true)
	if h, p, err := l.target("localhost:3000"); err != nil || h != "localhost" || p != "3000" {
		t.Errorf("%s %s %v", h, p, err)
	}
	if _, _, err := l.target("localhost:9222"); err == nil {
		t.Error("the chat's debugging port")
	}
}

// A cold first start: the probe's first page brings nothing to the proxy in its try's time
// (Chrome's network service still coming up); the gate asks again in a new page, within the
// start's deadline, and passes when the probe comes. One that never comes fails at that
// deadline, with how many tries it made.
func TestGateProbeTriesAgainOnAColdStart(t *testing.T) {
	defer func(d time.Duration) { gateProbeWait = d }(gateProbeWait)
	gateProbeWait = 150 * time.Millisecond
	l := &launcher{spec: LaunchSpec{StartS: 60}}
	var mu sync.Mutex
	visits := 0
	srv := fakeChromeVisits(t, "", "", func(u string) {
		mu.Lock()
		visits++
		n := visits
		mu.Unlock()
		if n < 3 { // (the first two pages never send their request)
			return
		}
		l.gateMu.Lock()
		if strings.Contains(u, l.gateWant) {
			l.gateSeen = true
		}
		l.gateMu.Unlock()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := browserVersion(ctx, strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := dialCDP(ctx, v.WS)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := l.proxyInEffect(ctx, c); err != nil {
		t.Fatalf("a slow first page failed the gate: %v", err)
	}
	mu.Lock()
	if visits != 3 {
		t.Errorf("%d pages for the probe, want 3", visits)
	}
	mu.Unlock()
	// never: the start's deadline ends it, closed
	quiet := &launcher{spec: LaunchSpec{StartS: 1}}
	srv2 := fakeChromeVisits(t, "", "", nil)
	v2, _ := browserVersion(ctx, strings.TrimPrefix(srv2.URL, "http://"))
	c2, err := dialCDP(ctx, v2.WS)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	sctx, scancel := context.WithTimeout(ctx, time.Second)
	defer scancel()
	err = quiet.proxyInEffect(sctx, c2)
	if err == nil || !strings.Contains(err.Error(), "didn't reach the browser's proxy in 1 s (") || !strings.Contains(err.Error(), " tries)") {
		t.Fatalf("a probe that never came: %v", err)
	}
}
