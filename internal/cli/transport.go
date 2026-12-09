package cli

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/listen"
)

// How swbctl reaches the server at SB_ADDR (base), whatever it sends: provider keys, project
// secrets and machine tokens travel this way (review S2). Like the machine agent
// (listen.ServerTransport): never through a proxy; https as usual; plain http only to this
// computer (127.0.0.1, ::1, localhost) or to an IP address in a private, CGNAT or unique-local
// range, which is then reached only out of a mesh interface (or this computer's own address),
// the socket bound to it; never plain http to any other name. A redirect to another address is
// not followed. swbctl keeps no saved address: SB_ADDR is the only one (setup's `export
// SB_ADDR=…` prints one of these forms).

// checkAddr refuses a server address plain http shouldn't go to.
func checkAddr(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("SB_ADDR %q isn't a server's address: http(s)://host[:port]", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if host == "localhost" {
		return nil
	}
	if a, err := netip.ParseAddr(host); err == nil && listen.PlainHTTPAddr(a) {
		return nil
	}
	return fmt.Errorf("SB_ADDR %s: plain http goes only to this computer (127.0.0.1, localhost) or to the server's mesh "+
		"address (a private, CGNAT or unique-local IP address, reached only through a mesh interface), since keys and "+
		"secrets travel this way; for a name, use https:// (tailscale serve)", raw)
}

// srvTransport is the transport for base, made once per base (tests change base).
var srvTransport struct {
	mu   sync.Mutex
	base string
	tr   *http.Transport
	err  error
}

// serverTransport is base's transport, or why base is refused.
func serverTransport() (*http.Transport, error) {
	s := &srvTransport
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base != base || s.tr == nil && s.err == nil {
		if s.tr != nil {
			s.tr.CloseIdleConnections()
		}
		s.base, s.tr, s.err = base, nil, checkAddr(base)
		if s.err == nil {
			s.tr = listen.ServerTransport(http.DefaultTransport.(*http.Transport).Clone(), base)
		}
	}
	return s.tr, s.err
}

// serverRoundTripper sends each request through base's transport.
type serverRoundTripper struct{}

func (serverRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	tr, err := serverTransport()
	if err != nil {
		return nil, err
	}
	return tr.RoundTrip(r)
}

// sameServer follows a redirect only within the server's own address (scheme and host): never to
// another host, nor from https down to http.
func sameServer(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("the server redirected to %s, another address: not followed", req.URL.Redacted())
	}
	return nil
}

// serverClient is an HTTP client for the server at base (timeout 0: none).
func serverClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: serverRoundTripper{}, CheckRedirect: sameServer, Timeout: timeout}
}
