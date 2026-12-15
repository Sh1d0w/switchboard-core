package chatweb

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Before its gate has passed, the launcher's proxy takes nothing anywhere; it only notes the
// gate's own probe, which only Chrome's requests through the proxy can bring.
func TestGateChecksTheProxyIsInEffect(t *testing.T) {
	l := &launcher{}
	srv := fakeChromeVisits(t, "", "", func(u string) {
		if p, err := url.Parse(u); err == nil {
			_, _, _ = l.target(p.Host)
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
