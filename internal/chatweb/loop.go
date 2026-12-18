package chatweb

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The browser's two ways out (browser-sidecar plan §4.3). Chrome sends every request, its
// loopback's included (--proxy-bypass-list=<-loopback>, spike S3), to the launcher's proxy,
// which routes by the name it was given, never by what that name resolves to:
//
//   - the chat's localhost (loopbackHost: localhost, *.localhost, 127.0.0.0/8 and ::1 as
//     written) goes to the chat container's loopback: net/loop.sock, served by the manager,
//     which asks the chat's runner over its web.sock to connect there (webrelay.go);
//   - everything else goes to the chat's egress (net/egress.sock), which applies the chat's
//     network policy, resolves the name itself and dials only public addresses: a public name
//     that resolves to 127.0.0.1 (lvh.me) is refused there, so a rebinding has nothing to
//     rebind to.
//
// What a page may ask of the chat's localhost is the loopback rule (D14), from headers a page
// can't set (loopRequest, loopTunnel).

// SwitchboardPorts are the chat's own listeners of Switchboard's on its loopback, refused to
// its browser whatever asks: the egress proxy (3128) and the model gateway, which adds the
// provider's key (4000) (runner/main.ts), adb (5555, runner/adbrelay.ts) and the browser's
// debugging port (9222, runner/cdprelay.ts). The runner refuses them and the ports its tools
// open (runner/listeners.ts, which a test keeps equal to this list); the manager refuses
// these again, outside the unit, and the launcher for a clear page.
var SwitchboardPorts = []int{3128, 4000, 5555, 9222}

func switchboardPort(port int) bool {
	for _, p := range SwitchboardPorts {
		if p == port {
			return true
		}
	}
	return false
}

// loopbackHost: host (as proxyTarget gives it: lower case, no brackets, no trailing dot)
// names the chat's own loopback. Only the forms Chrome itself sends for its loopback (spike
// S3: localhost, 127.0.0.1, [::1], app.localhost); 127.1, 2130706433 and the like reach the
// proxy in canonical form already. An IPv4-mapped ::ffff:127.0.0.1 isn't one: it goes to the
// egress, which refuses it.
func loopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return a.Is4() && a.IsLoopback() || a == netip.IPv6Loopback()
}

// errNoFetchHeaders: Chrome sends Sec-Fetch-* with every request to a loopback name, the
// agent's own navigation included (spike S3, 66 cases); without them a request is Chrome's
// own or a broken client's.
var errNoFetchHeaders = errors.New("the chat's localhost takes only a page's or the agent's requests (this one carries no Sec-Fetch headers)")

// loopRequest is the loopback rule for a plain request to the chat's localhost (D14 (b),
// browser-sidecar plan §4.5): the agent's own navigation (Sec-Fetch-Site: none) and requests
// of pages on the same site go; from another site only a page on the chat's localhost itself
// (by Origin, else Referer) and a top-level GET navigation (links and redirects back to a dev
// server) go. A public page's subresource, fetch, form POST or frame is refused.
func loopRequest(r *http.Request) error {
	site := strings.ToLower(r.Header.Get("Sec-Fetch-Site"))
	switch site {
	case "":
		return errNoFetchHeaders
	case "none", "same-origin", "same-site":
		return nil
	case "cross-site":
	default:
		return fmt.Errorf("the chat's localhost refused a request it can't place (Sec-Fetch-Site: %q)", clip(site, 40))
	}
	// (a link from a public page carries that page's Referer when it is http: a top-level
	// navigation is taken first, spike S3's B rows)
	if r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Sec-Fetch-Mode"), "navigate") &&
		strings.EqualFold(r.Header.Get("Sec-Fetch-Dest"), "document") {
		// (a link the page only tells Chrome to load ahead, speculation rules' prefetch or
		// prerender, looks the same and nobody opened it: refused, and loaded when opened)
		if r.Header.Get("Sec-Purpose") != "" || r.Header.Get("Purpose") != "" {
			return errors.New("a page of another site may not load the chat's localhost ahead of a link being opened")
		}
		return nil
	}
	if loopbackInitiator(r.Header) {
		return nil
	}
	return errors.New("a page of another site may only open the chat's localhost by a link, not load from it, post to it or frame it")
}

// loopbackInitiator: the page that asked is itself on the chat's localhost, by its Origin or,
// without one (a GET subresource carries only Referer, spike S3), its Referer. Origin "null"
// (a form POST from an https page) is no page's.
func loopbackInitiator(h http.Header) bool {
	if o := h.Get("Origin"); o != "" && o != "null" {
		return loopbackURL(o)
	}
	if ref := h.Get("Referer"); ref != "" {
		return loopbackURL(ref)
	}
	return false
}

// loopbackURL: u is an http(s) address on the chat's localhost.
func loopbackURL(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "http" && p.Scheme != "https" {
		return false
	}
	return loopbackHost(strings.TrimSuffix(strings.ToLower(p.Hostname()), "."))
}

// loopTunnel is the loopback rule for a tunnel to the chat's localhost, by its first bytes:
// TLS (https://localhost, wss://) goes, since nothing in it can be read (left open by D14 and
// documented); a WebSocket handshake goes when its Origin is the chat's localhost (Chrome
// tunnels ws:// through the proxy and sends Origin, never Sec-Fetch-*, spike S3); nothing
// else does.
func loopTunnel(br *bufio.Reader) error {
	b, err := br.Peek(1)
	if err != nil {
		return errors.New("the tunnel sent nothing")
	}
	if b[0] == 0x16 { // (a TLS handshake record)
		return nil
	}
	head, err := sidecar.PeekHead(br)
	if err != nil {
		return errors.New("the chat's localhost takes TLS or a WebSocket through a tunnel, nothing else")
	}
	r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(head)))
	if err != nil || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return errors.New("the chat's localhost takes TLS or a WebSocket through a tunnel, nothing else")
	}
	if o := r.Header.Get("Origin"); o != "" && o != "null" && loopbackURL(o) {
		return nil
	}
	return errors.New("a page of another site may not open a WebSocket to the chat's localhost")
}

// ---------- the dial line ----------

// A connection to the chat's loopback, on loop.sock (launcher → manager) and on web.sock
// (manager → runner), starts with one line, "DIAL <port>\n", and is answered with one line,
// "OK\n" (then the connection is the port's) or "ERR <why>\n".

const dialLineMax = 256

// readLine reads one line of at most dialLineMax bytes (without its "\n").
func readLine(br *bufio.Reader) (string, error) {
	var b []byte
	for {
		c, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		if c == '\n' {
			return strings.TrimSuffix(string(b), "\r"), nil
		}
		if len(b) >= dialLineMax {
			return "", errors.New("a line too long")
		}
		b = append(b, c)
	}
}

// parseDial reads a dial line's port (1 to 65535, digits only).
func parseDial(line string) (int, bool) {
	p, ok := strings.CutPrefix(line, "DIAL ")
	if !ok || p == "" || len(p) > 5 {
		return 0, false
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(p)
	return n, err == nil && n >= 1 && n <= 65535
}

// dialThrough sends a dial line on c and reads its answer: c itself on "OK" (with whatever
// came after the line), else the error the answer says.
func dialThrough(c net.Conn, port int, wait time.Duration) (net.Conn, error) {
	_ = c.SetDeadline(time.Now().Add(wait))
	if _, err := fmt.Fprintf(c, "DIAL %d\n", port); err != nil {
		return nil, err
	}
	br := bufio.NewReader(c)
	line, err := readLine(br)
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Time{})
	if line == "OK" {
		return &sidecar.BufConn{Conn: c, R: br}, nil
	}
	why, _ := strings.CutPrefix(line, "ERR ")
	return nil, &dialRefused{why: clip(strings.TrimSpace(why), 200)}
}

// dialRefused: the other side answered, and said no.
type dialRefused struct{ why string }

func (e *dialRefused) Error() string {
	if e.why == "" {
		return "the chat refused the connection"
	}
	return e.why
}

// ---------- the launcher's side ----------

// loopRoute is the launcher's way to the chat's localhost (sidecar.Local): the rule first,
// then net/loop.sock.
type loopRoute struct {
	sock string // the manager's loop.sock
}

func (loopRoute) Claims(host string) bool       { return loopbackHost(host) }
func (loopRoute) Request(r *http.Request) error { return loopRequest(r) }
func (loopRoute) Tunnel(br *bufio.Reader) error { return loopTunnel(br) }
func (l loopRoute) Dial(ctx context.Context, port string) (net.Conn, error) {
	n, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	c, err := sidecar.DialUnix(ctx, l.sock)
	if err != nil {
		return nil, errors.New("the chat's localhost isn't reachable now")
	}
	up, err := dialThrough(c, n, 20*time.Second)
	if err != nil {
		c.Close()
		var r *dialRefused
		if errors.As(err, &r) {
			return nil, err
		}
		return nil, errors.New("the chat's localhost didn't answer")
	}
	return up, nil
}
