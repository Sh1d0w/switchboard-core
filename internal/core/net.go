package core

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Containers run with --network none. Their only ways out are two unix sockets the
// runner exposes on 127.0.0.1 inside the container:
//   gw.sock     → the LLM gateway (adds the provider's API key, which never enters the container)
//   egress.sock → an HTTP(S) proxy enforcing the project's network policy
// Private, loopback, link-local and CGNAT (tailnet) destinations are always refused, and
// the networks of the server's mesh listeners (netdeny.go).

// Presets expand "@name" entries in a restricted allowlist.
var Presets = map[string][]string{
	"@npm":    {"registry.npmjs.org", "*.npmjs.org", "registry.yarnpkg.com"},
	"@pypi":   {"pypi.org", "files.pythonhosted.org"},
	"@docker": {"registry-1.docker.io", "auth.docker.io", "production.cloudflare.docker.com", "*.docker.io"},
	"@github": {"github.com", "*.github.com", "*.githubusercontent.com", "codeload.github.com"},
	"@gitlab": {"gitlab.com", "*.gitlab.com"},
	"@go":     {"proxy.golang.org", "sum.golang.org", "storage.googleapis.com"},
	"@crates": {"crates.io", "static.crates.io", "index.crates.io"},
	"@pub":    {"pub.dev", "pub.dartlang.org", "storage.googleapis.com"},
	"@debian": {"deb.debian.org", "security.debian.org"},
	"@unity":  {"*.unity.com", "*.unity3d.com"},
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")
var thisNet = netip.MustParsePrefix("0.0.0.0/8")

// reserved are global-looking ranges that aren't the public internet: benchmarking, future
// use, documentation, and IPv6 ranges that embed an IPv4 address (NAT64, 6to4, Teredo),
// which could lead back to a private one.
var reserved = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/32", "2001:db8::/32", "2002::/16"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || cgnat.Contains(a) || thisNet.Contains(a) || extraDenied(a) {
		return false
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return false
		}
	}
	// this computer's own addresses and the networks it's on (a public IPv4 on a server, the
	// LAN's global IPv6 prefix): reaching them from here would get around their firewalls
	for _, p := range localNets() {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var localNetsCache struct {
	sync.Mutex
	at   time.Time
	nets []netip.Prefix
}

// localNets lists the networks of this computer's interfaces (refreshed every 30 seconds).
func localNets() []netip.Prefix {
	c := &localNetsCache
	c.Lock()
	defer c.Unlock()
	if time.Since(c.at) < 30*time.Second {
		return c.nets
	}
	c.at, c.nets = time.Now(), nil
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if p, err := netip.ParsePrefix(n.String()); err == nil {
				c.nets = append(c.nets, p.Masked())
			}
		}
	}
	return c.nets
}

// hostAllowed applies the allowlist (exact host, *.suffix wildcard, @preset).
func hostAllowed(host string, allow []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	var rules []string
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		if exp, ok := Presets[a]; ok {
			rules = append(rules, exp...)
		} else if a != "" {
			rules = append(rules, a)
		}
	}
	for _, r := range rules {
		if r == host {
			return true
		}
		if strings.HasPrefix(r, "*.") && strings.HasSuffix(host, r[1:]) {
			return true
		}
	}
	return false
}

// policyError is a refusal by the network policy (as opposed to an upstream failure).
type policyError struct{ msg, code string } // code: the net log's reason (netlog.go)

func (p policyError) Error() string { return p.msg }

func denied(code, format string, a ...any) error { return policyError{fmt.Sprintf(format, a...), code} }

// NetPolicy is a project's network policy, as the egress proxy applies it.
type NetPolicy struct {
	Network string   `json:"network"` // open | restricted | none
	Allow   []string `json:"allow"`
	// Grants: the hosts the user let this one chat through (a card's "Allow for this
	// chat"; core/netask.go). They're this chat's alone, checked at every dial like the
	// allowlist is, and expire on their own — so they're kept apart from Allow, which the
	// project's policy pushes replace whole.
	Grants []NetGrantEntry `json:"grants,omitempty"`
}

// NetGrantEntry is one chat's leave to reach one host, until Expires (unix ms).
type NetGrantEntry struct {
	Host    string `json:"host"`
	Expires int64  `json:"expires"`
}

// granted tells whether the policy lets this chat reach host by its chat grant (exact host,
// not yet expired).
func (p NetPolicy) granted(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	now := time.Now().UnixMilli()
	for _, g := range p.Grants {
		if g.Expires > now && strings.EqualFold(g.Host, host) {
			return true
		}
	}
	return false
}

// policyDial resolves host, refuses non-public addresses, and dials the checked IP
// (so a DNS answer cannot change between the check and the connection).
// allows tells whether the policy lets a chat reach host by name (its addresses are checked
// when dialing: policyDial).
func (p NetPolicy) allows(host string) error {
	switch p.Network {
	case "none":
		return denied(netOff, "network access is disabled for this project")
	case "restricted":
		if !hostAllowed(host, p.Allow) && !p.granted(host) {
			return denied(netNotListed, "%s is not in this project's allowlist", host)
		}
	}
	return nil
}

func policyDial(ctx context.Context, p NetPolicy, hostport string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	if err := p.allows(host); err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, resolveError{host}
		}
		addrs = ips
	}
	d := net.Dialer{Timeout: 15 * time.Second}
	var lastErr error = fmt.Errorf("no usable address for %s", host)
	for _, a := range addrs {
		if !publicAddr(a) {
			lastErr = denied(netPrivate, "%s resolves to a private or local address; refused", host)
			continue
		}
		c, err := d.DialContext(ctx, "tcp", netip.AddrPortFrom(a.Unmap(), mustPort(port)).String())
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func mustPort(p string) uint16 {
	var n uint16
	for _, c := range p {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + uint16(c-'0')
	}
	return n
}

// ---------- egress proxy (one handler per chat socket) ----------

// egressProxy is a chat's way out: an HTTP(S) proxy applying its project's network policy.
// It runs where the chat's container runs (the control plane or a machine).
type egressProxy struct {
	policy   func() (NetPolicy, error) // the policy now (it can change while a chat runs)
	report   func(host, reason string) // a refusal, for the chat to show
	tr       *http.Transport           // plain-HTTP forwarding; dials through policyDial
	idle     time.Duration             // halfCloseIdle (tests shorten it)
	mu       sync.Mutex
	reported map[string]time.Time // host -> last report (rate limit)
	// download: told once, the first time the chat asks for a browser download
	// (NoteBrowserDownloads)
	download func()
	noted    atomic.Bool
	via      string              // whose way out it is, for the net log
	record   func(store.NetLine) // (nil: not logged)
}

// browserHosts serve only browsers' downloads (Playwright's builds, Chrome for Testing's
// list of versions). storage.googleapis.com, where Puppeteer and Chrome for Testing download
// from, is Go's and Dart's too: it counts only where the path shows (plain HTTP); an HTTPS
// request is a host and nothing else to the proxy.
var browserHosts = map[string]bool{
	"cdn.playwright.dev": true, "playwright.download.prss.microsoft.com": true, "playwright.azureedge.net": true,
	"playwright-akamai.azureedge.net": true, "playwright-verizon.azureedge.net": true, "googlechromelabs.github.io": true,
}

// BrowserDownload: a request to host (and path, "" when it doesn't show) is a browser's
// download.
func BrowserDownload(host, path string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if browserHosts[host] {
		return true
	}
	return host == "storage.googleapis.com" && (strings.HasPrefix(path, "/chrome-for-testing-public/") || strings.HasPrefix(path, "/chromium-browser-snapshots/"))
}

// NoteBrowserDownloads has a chat's egress proxy (NewEgressProxy) call note once, the first
// time the chat asks for a browser's download (allowed or not; the request goes on as the
// policy says: it is a note, not a block).
func NoteBrowserDownloads(h http.Handler, note func()) {
	if x, ok := h.(*egressProxy); ok {
		x.download = note
	}
}

func (x *egressProxy) sawHost(host, path string) {
	if x.download != nil && BrowserDownload(host, path) && x.noted.CompareAndSwap(false, true) {
		go x.download()
	}
}

// NewEgressProxy makes a chat's egress proxy.
func NewEgressProxy(policy func() (NetPolicy, error), report func(host, reason string)) http.Handler {
	x := &egressProxy{policy: policy, report: report, reported: map[string]time.Time{}, idle: halfCloseIdle}
	x.tr = &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			p, err := x.policy()
			if err != nil {
				return nil, err
			}
			return policyDial(ctx, p, addr)
		},
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
	}
	return x
}

// egressFor is the egress proxy of a chat running on this machine.
func (e *Engine) egressFor(threadID string) http.Handler {
	h := e.chatEgress(threadID)
	LogEgress(h, ViaContainer, e.netLogger(threadID))
	NoteBrowserDownloads(h, func() { e.browserDownloadNote(threadID) })
	return h
}

func (e *Engine) chatEgress(threadID string) http.Handler {
	return NewEgressProxy(func() (NetPolicy, error) {
		t, err := e.st.Thread(threadID)
		if err != nil {
			return NetPolicy{}, err
		}
		p, err := e.st.Project(t.ProjectID)
		if err != nil {
			return NetPolicy{}, err
		}
		return e.policyFor(t, p), nil // the project's policy with this chat's grants (netask.go)
	}, func(host, reason string) { e.egressBlocked(threadID, host, reason) })
}

// egressBlocked tells a chat its network policy refused a host. An allowlist refusal is
// kept as a record the chat can ask the user about (netask.go); the others (a private
// address, the network off) aren't askable.
func (e *Engine) egressBlocked(threadID, host, reason string) {
	if strings.Contains(reason, netAllowlistWord) {
		e.recordNetBlock(threadID, host)
	}
	if t, err := e.st.Thread(threadID); err == nil {
		e.Emit(t.ProjectID, t.ID, "egress_blocked", map[string]string{"host": host, "reason": reason}, false)
	}
}

// fail answers a refused or failed request: 403 for policy refusals (reported to the
// chat once a minute per host), 502 for upstream errors.
func (x *egressProxy) fail(w http.ResponseWriter, host string, err error) {
	var pe policyError
	if !errors.As(err, &pe) {
		http.Error(w, "upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	x.mu.Lock()
	now := time.Now()
	report := now.Sub(x.reported[host]) > time.Minute
	if report {
		x.reported[host] = now
		if len(x.reported) > 256 {
			for h, t := range x.reported {
				if now.Sub(t) > time.Minute {
					delete(x.reported, h)
				}
			}
		}
	}
	x.mu.Unlock()
	if report {
		x.report(host, pe.msg)
	}
	http.Error(w, "Blocked by Switchboard network policy: "+pe.msg, http.StatusForbidden)
}

func (x *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) { x.serve(w, r, x.via) }

func (x *egressProxy) serve(w http.ResponseWriter, r *http.Request, via string) {
	p, err := x.policy()
	if err != nil {
		http.Error(w, "unknown chat", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		x.connect(w, r, p, via)
		return
	}
	if r.URL.Host == "" || (r.URL.Scheme != "http" && r.URL.Scheme != "https") {
		http.Error(w, "this is a forward proxy; send absolute URLs", http.StatusBadRequest)
		return
	}
	host := r.URL.Hostname()
	x.sawHost(host, r.URL.Path)
	// A client that ends its sending side once its request is out (busybox wget does, for
	// an https URL through a proxy) still waits for the answer: the server's reading that
	// end mustn't cancel the request. (A context of its own that can end: without one, the
	// reverse proxy would cancel on the connection's close notice instead, which that end
	// also sets off.) Once the client's end is seen, the request lasts while its answer
	// moves: an upstream that sends nothing for x.idle is given up, each write is flushed
	// (so one to a client that left altogether fails), and none lasts more than ten times
	// x.idle after that.
	client := r.Context()
	ctx, cancel := context.WithCancel(context.WithoutCancel(client))
	defer cancel()
	aw := &movingWriter{ResponseWriter: w}
	aw.touch()
	began, sent, failed := time.Now(), requestSize(r), error(nil)
	if r.Body != nil {
		r.Body = &countedBody{ReadCloser: r.Body, n: &aw.up}
	}
	defer func() { // (deferred: the reverse proxy panics when an answer breaks off)
		x.log(via, r.URL.Host, r.URL.Scheme, began, 1, sent+aw.up.Load(), aw.down.Load(), failed)
	}()
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-client.Done():
		}
		aw.gone.Store(true) // (each write is flushed from now on: one to a closed connection fails)
		cap := time.NewTimer(x.idle * 10)
		defer cap.Stop()
		t := time.NewTicker(x.idle / 4)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-cap.C: // (however it trickles)
				cancel()
				return
			case <-t.C:
				if aw.idle() > x.idle {
					cancel()
					return
				}
			}
		}
	}()
	r = r.WithContext(ctx)
	rp := &httputil.ReverseProxy{
		Rewrite:   func(pr *httputil.ProxyRequest) { pr.Out.URL = r.URL; pr.Out.Host = r.URL.Host },
		Transport: x.tr,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			failed = err
			x.fail(w, host, err)
		},
	}
	rp.ServeHTTP(aw, r)
}

// Allowed tells whether the chat's network policy lets it reach host (the registry cache
// asks before serving what it keeps: chatvm.UpstreamDialer). A refusal is reported as the
// proxy's are.
func (x *egressProxy) Allowed(host string) error { return x.allowed(host, x.via) }

func (x *egressProxy) allowed(host, via string) error {
	p, err := x.policy()
	if err != nil {
		return denied("", "unknown chat")
	}
	name := host
	if h, _, serr := net.SplitHostPort(host); serr == nil {
		name = h
	}
	n := 0 // (what the cache answers itself reaches no host: only the dials count)
	if err = p.allows(name); err != nil {
		x.refused(name, err)
		n = 1
	}
	x.log(via, host, "https", time.Now(), n, 0, 0, err)
	return err
}

// DialUpstream connects out under the chat's policy (the registry cache's fetches).
func (x *egressProxy) DialUpstream(ctx context.Context, _, addr string) (net.Conn, error) {
	return x.dialUpstream(ctx, addr, x.via)
}

func (x *egressProxy) dialUpstream(ctx context.Context, addr, via string) (net.Conn, error) {
	p, err := x.policy()
	if err != nil {
		return nil, denied("", "unknown chat")
	}
	began := time.Now()
	c, err := policyDial(ctx, p, addr)
	x.log(via, addr, "https", began, 1, 0, 0, err)
	if err != nil {
		if host, _, herr := net.SplitHostPort(addr); herr == nil {
			x.refused(host, err)
		}
		return nil, err
	}
	return x.loggedConn(c, via, addr, began), nil
}

// refused reports a policy refusal to the chat, once a minute per host.
func (x *egressProxy) refused(host string, err error) {
	var pe policyError
	if !errors.As(err, &pe) {
		return
	}
	x.mu.Lock()
	now := time.Now()
	report := now.Sub(x.reported[host]) > time.Minute
	if report {
		x.reported[host] = now
	}
	x.mu.Unlock()
	if report {
		x.report(host, pe.msg)
	}
}

// halfCloseIdle: how long a request whose client has ended its side waits for more of its
// answer (egressProxy.ServeHTTP).
const halfCloseIdle = time.Minute

// movingWriter is a ResponseWriter that notes when its answer last moved.
type movingWriter struct {
	http.ResponseWriter
	last atomic.Int64 // unix nanoseconds
	gone atomic.Bool  // the client's end was seen: flush each write
	up   atomic.Int64 // bytes, for the net log
	down atomic.Int64
}

func (m *movingWriter) touch()                      { m.last.Store(time.Now().UnixNano()) }
func (m *movingWriter) idle() time.Duration         { return time.Since(time.Unix(0, m.last.Load())) }
func (m *movingWriter) Unwrap() http.ResponseWriter { return m.ResponseWriter }
func (m *movingWriter) WriteHeader(code int) {
	m.touch()
	m.down.Add(headerSize(m.Header()))
	m.ResponseWriter.WriteHeader(code)
}

// Hijack (an upgraded connection: a WebSocket) keeps counting its bytes.
func (m *movingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(m.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return &countedConn{Conn: c, in: &m.up, out: &m.down}, rw, nil
}
func (m *movingWriter) Write(b []byte) (int, error) {
	m.touch()
	n, err := m.ResponseWriter.Write(b)
	m.down.Add(int64(n))
	if err == nil && m.gone.Load() {
		err = http.NewResponseController(m.ResponseWriter).Flush()
	}
	return n, err
}

func (x *egressProxy) connect(w http.ResponseWriter, r *http.Request, p NetPolicy, via string) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "bad CONNECT target", http.StatusBadRequest)
		return
	}
	x.sawHost(host, "")
	began := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	up, err := policyDial(ctx, p, r.Host)
	cancel()
	x.log(via, r.Host, "https", began, 1, 0, 0, err) // (a tunnel can last: in the log from its start, its bytes at its end)
	if err != nil {
		x.fail(w, host, err)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	down, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	_, _ = down.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	early := 0
	if buf.Reader.Buffered() > 0 {
		b, _ := buf.Reader.Peek(buf.Reader.Buffered())
		early, _ = up.Write(b)
	}
	sent := make(chan int64, 1)
	go func() { n, _ := io.Copy(up, down); closeWrite(up); sent <- n }()
	got, _ := io.Copy(down, up)
	down.Close()
	up.Close()
	x.log(via, r.Host, "https", began, 0, int64(early)+<-sent, got, nil)
}

func closeWrite(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
}

// ---------- LLM gateway ----------

type gateway struct {
	e        *Engine
	threadID string
	slots    chan struct{}     // model requests a chat may have buffered at once
	base     http.RoundTripper // the transport to the vendor (nil: http.DefaultTransport; tests set it)
}

// maxModelRequest caps a model request's body (the conversation sent each step).
const maxModelRequest = 32 << 20

// sentBody is one sending of a model request's body: a reader that lets go of its bytes
// when it has been read to the end or closed. The request object outlives the sending: the
// proxy's copy of it, the transport's deferred Close and the response's Request all keep the
// reader for as long as the response streams, and a bytes.Reader would keep the whole body
// with it. The transport's write loop can still be reading when the response arrives and
// the proxy closes the body: hence the lock. A Close in the middle of that write ends it
// short, which is harmless: the vendor has answered, or the request is being given up.
// (The transport doesn't recognise this type as in-memory, as it does a bytes.Reader, so it
// flushes the headers before the body: one more TCP packet, accepted for letting go.)
type sentBody struct {
	mu sync.Mutex
	b  []byte
}

func (s *sentBody) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.b) == 0 {
		s.b = nil
		return 0, io.EOF
	}
	n := copy(p, s.b)
	if s.b = s.b[n:]; len(s.b) == 0 {
		s.b = nil
	}
	return n, nil
}

func (s *sentBody) Close() error {
	s.mu.Lock()
	s.b = nil
	s.mu.Unlock()
	return nil
}

// heldBody is a model request's body for as long as the transport may have to send it again:
// its GetBody opens a fresh sentBody. The transport rewinds a request (HTTP/1 on a reused
// connection that died, HTTP/2 on a GOAWAY or a connection it can't use) only before
// RoundTrip returns, closing the body it had first; without GetBody it either fails the call
// ("define Request.GetBody") or, on HTTP/2, sends the closed body again. So the body is held
// until the transport answers or fails (heldRelease), then released, and the request — kept
// with the response while it streams — no longer holds the bytes.
type heldBody struct {
	mu sync.Mutex
	b  []byte
}

var errBodyReleased = errors.New("the request's body was already let go")

func (h *heldBody) open() (io.ReadCloser, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.b == nil {
		return nil, errBodyReleased
	}
	return &sentBody{b: h.b}, nil
}

func (h *heldBody) release() {
	h.mu.Lock()
	h.b = nil
	h.mu.Unlock()
}

// heldRelease sends a request whose body is held and releases the body once the transport
// has answered or failed: past that, nothing rewinds it.
type heldRelease struct {
	base http.RoundTripper
	held *heldBody
}

func (t heldRelease) RoundTrip(r *http.Request) (*http.Response, error) {
	defer t.held.release() // (a panic in the transport too)
	return t.base.RoundTrip(r)
}

func newGateway(e *Engine, threadID string) *gateway {
	return &gateway{e: e, threadID: threadID, slots: make(chan struct{}, 4)}
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, err := g.e.st.Thread(g.threadID)
	if err != nil {
		http.Error(w, "unknown chat", http.StatusForbidden)
		return
	}
	m, err := g.e.st.Model(t.ModelID)
	if err != nil {
		if strings.HasPrefix(t.ModelID, store.ChatGPTPlanID+"/") {
			g.e.refusePlan(w, t.ID, planStopSignIn(planDisconnected, ""))
			return
		}
		http.Error(w, "chat has no model selected", http.StatusBadGateway)
		return
	}
	pv, err := g.e.st.Provider(m.ProviderID)
	if err != nil {
		http.Error(w, "provider removed", http.StatusBadGateway)
		return
	}
	if pv.Kind == KindClaudeSub { // (its one-year token goes to Anthropic only, whatever the database says: a restore, a hand edit)
		if err := claudeSubAddress(pv); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if pv.APIKey == "" { // (a hand edit: never a bare "Bearer " in the placeholder's place)
			http.Error(w, "the Claude subscription has no token: replace it in Settings → Models", http.StatusBadGateway)
			return
		}
	}
	address := pv.BaseURL
	if pv.Kind == KindChatGPTPlan { // (likewise the plan's token: OpenAI only, whatever address is stored)
		address = planAPI.api
	}
	target, err := url.Parse(address)
	if err != nil {
		http.Error(w, "bad provider URL", http.StatusBadGateway)
		return
	}
	// Only the kind's inference and model-list routes are forwarded with the key. The path
	// is cleaned so "../" can't reach anything else on the provider host.
	k := kindOf(pv)
	wire := wireKind(pv.Kind) // (the API its requests speak: the subscription's is Anthropic's)
	suffix, ok := strings.CutPrefix(path.Clean(r.URL.Path), k.prefix)
	if !ok || !k.routes.MatchString(r.Method+" "+suffix) {
		log.Printf("gateway %s: refused %s %q", g.threadID, r.Method, path.Clean(r.URL.Path))
		http.Error(w, "this API call is not forwarded", http.StatusNotFound)
		return
	}
	in := r.URL.Query()
	query := url.Values{}
	if pv.Kind == KindChatGPTPlan {
		stop := g.e.planStopOfChat(t.ID) // (refused already this turn: OpenAI isn't asked again)
		if stop == nil {
			stop = g.e.planGate(t)
		}
		if stop != nil {
			g.e.refusePlan(w, t.ID, stop)
			return
		}
		token, err := g.e.planToken(r.Context(), pv.ID, "")
		if over := (errPlanSignIn{}); errors.As(err, &over) {
			g.e.refusePlan(w, t.ID, planStopSignIn(over.why, ""))
			return
		} else if err != nil {
			log.Printf("gateway %s: %v", g.threadID, err)
			if r.Context().Err() == nil {
				g.e.modelUnreachable(g.threadID, pv.ID, unreachableText(err))
			}
			http.Error(w, "model endpoint unreachable: "+err.Error(), http.StatusBadGateway)
			return
		}
		pv.APIKey = token // (this request's copy: renewed, maybe)
	}
	for _, q := range forwardQuery {
		if v, ok := in[q]; ok {
			query[q] = v
		}
	}
	p, _ := g.e.st.Project(t.ProjectID)
	openNetwork := p != nil && p.Network == "open"
	// The body is read (capped, a few at a time per chat) to check it and to tell the
	// agent's own steps (they carry tools) from side requests: titles, and the summary that
	// compacts the conversation. Only the chat's main session counts: OpenCode's own
	// subagents send their parent's session id.
	agentStep, compaction := false, false
	var estimate func() *categoryEstimate // an agent step's context breakdown: its body classified in the background (contextbreakdown.go)
	var capT *imageCapTransport           // (the images' retry, when there is one: it may send another body)
	tier := ""                            // the service tier this request was sent with (OpenRouter)
	transport := g.base                   // (nil: the default)
	if r.Method == http.MethodPost {
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		case <-r.Context().Done():
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxModelRequest))
		if err != nil {
			http.Error(w, "the request is too large", http.StatusRequestEntityTooLarge)
			return
		}
		req, err := parseRequest(wire, suffix, body)
		if err == nil {
			err = req.check(wire, m.Name, openNetwork)
		}
		if err != nil {
			log.Printf("gateway %s: refused POST %q: %v", g.threadID, suffix, err)
			// 400, not 403: OpenCode reads a 401 or 403 as the provider's key failing and
			// shows "Authentication required", not the reason
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		main := r.Header.Get("X-Opencode-Parent-Session-Id") == "" && !sideRoute(wire, suffix)
		isCompaction := req.Compaction || req.CompactAsk && g.e.compacting(t.ID) // (the runner says so before it asks: run_started)
		agentStep, compaction = main && len(req.Tools) > 0 && !isCompaction, main && isCompaction
		// then what Switchboard sets: the chat's effort on the agent's steps (requests with
		// tools; not titles or summaries), the provider's service tier on all
		if pv.Kind == KindOpenRouter && suffix == "/chat/completions" {
			tier = pv.ServiceTier
		}
		step := len(req.Tools) > 0 && !isCompaction
		if body, err = llm.Shape(wire, suffix, body, step, effortFor(t, m, p), tier); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// images: at most as many as the model takes (a limit its server told before), and
		// when it refuses a request for holding more, once more with the newest only (imagecap.go)
		if imageRoute(wire, suffix) && bytes.Contains(body, []byte("image")) {
			if limit := imageLimit(m.ID); limit > 0 {
				if capped, _, err := capImages(wire, suffix, body, limit); err == nil {
					body = capped
				}
			}
			base := g.base
			if base == nil {
				base = http.DefaultTransport
			}
			capT = &imageCapTransport{base: base, kind: wire, suffix: suffix, modelID: m.ID, chat: g.threadID, body: body}
			transport = capT
		}
		// The agent step's request, classified into context categories from the body as it
		// goes to the vendor (the images left out above don't count), behind the agentStep
		// gate so titles and summaries never touch the breakdown; the response's meter keeps
		// the estimate alone. What holds the body, and until when: the classification while
		// it runs; the request's GetBody until the transport has answered or failed (the
		// transport may send it again until then: heldBody), each sending's reader until it
		// has been read (sentBody), though the request itself lives as long as the response
		// streams; the image retry's copy until the response is in (ModifyResponse, below).
		// The body the retry sends again is held the same way (imageCapTransport). So once
		// the classifications are done, a streaming response keeps neither body.
		if agentStep {
			estimate = classifyAsync(wire, body)
		}
		if pv.Kind == KindChatGPTPlan { // (last: the breakdown reads the tools where OpenCode put them)
			if body, err = llm.ShapeChatGPTPlan(body, step, effortFor(t, m, p)); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			base := g.base
			if base == nil {
				base = http.DefaultTransport
			}
			transport = &planTransport{e: g.e, base: base, chat: t.ID, provider: pv.ID, token: pv.APIKey, side: !main}
		}
		held := &heldBody{b: body}
		r.Body, _ = held.open()
		r.GetBody = held.open // (the proxy's clone keeps it)
		r.ContentLength = int64(len(body))
		if transport == nil {
			transport = http.DefaultTransport
		}
		transport = heldRelease{base: transport, held: held} // (around the image retry too: its first sending is this body)
	}
	outOfCredits := func() { // OpenRouter: 402, before or inside a response
		if pv.Kind == KindOpenRouter {
			g.e.creditsRefused(t, pv)
		}
	}
	start := time.Now()
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + suffix
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = query.Encode()
			pr.Out.Host = target.Host
			// no Accept-Encoding: the transport asks for gzip itself and hands back plain
			// bytes, which the usage meter reads
			pr.Out.Header = forwardableHeaders(r.Header, openNetwork, k.forward...)
			// Switchboard's own (generic) attribution, never the chat's, and the key
			if k.auth != nil {
				k.auth(pr.Out.Header, pv.APIKey)
				if pv.Kind == KindChatGPTPlan {
					planSession(pr.Out.Header, r.Header, t.ID)
				}
			} else {
				llm.SetHeaders(pr.Out.Header, pv.Kind, pv.APIKey)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if keep := g.e.planLimitsOf(pv, resp); keep != nil {
				g.e.goBG(keep)
			}
			// whether the model's endpoint answers (modelwait.go): a 502, 503 or 504 is a server
			// in front of it, or the model's own, saying it can't serve now; anything else is it
			switch resp.StatusCode {
			case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				g.e.modelUnreachable(g.threadID, pv.ID, "the endpoint answered "+resp.Status)
			default:
				if resp.StatusCode < 500 {
					g.e.modelAnswered(g.threadID, pv.ID)
				}
			}
			if capT != nil { // the images' retry is over: its copies of the bodies go here
				if estimate != nil && capT.resent != nil { // (answered with fewer images: that body's split)
					estimate = classifyAsync(wire, capT.resent) // (the first body's classification is dropped)
				}
				capT.body, capT.resent = nil, nil
			}
			switch {
			case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == 529:
				g.e.rateLimited(t, pv, resp.Header.Get("Retry-After"))
			case resp.StatusCode == http.StatusPaymentRequired:
				outOfCredits()
			case resp.StatusCode == http.StatusForbidden && tier != "":
				// (its error says whether the tier was the reason: read the start, pass it all on)
				peek, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
				g.e.tierRefused(t, pv, tier, peek)
			case resp.StatusCode < 300 && r.Method == http.MethodPost:
				// Usage straight from the vendor's response, for every request and the
				// model it actually went to.
				mt := &meter{ReadCloser: resp.Body, sse: strings.Contains(resp.Header.Get("Content-Type"), "event-stream"), t: timing{start: start}, captureText: compaction}
				if pv.Kind == KindChatGPTPlan {
					mt.sse = true // (this route may leave the content type out)
					mt.onEvent = func(ev map[string]any) { g.e.planEvent(t.ID, ev) }
				}
				mt.done = func(u tokenUsage, tm timing) {
					switch mt.errCode { // a limit that arrived inside the stream counts like a 429
					case http.StatusTooManyRequests, 529:
						g.e.rateLimited(t, pv, "")
					case http.StatusPaymentRequired:
						outOfCredits()
					}
					u = u.Normalise(wire) // (the subscription's usage reads as Anthropic's)
					g.e.recordUsage(t, m, u)
					if compaction {
						g.e.compacted(t, mt.text.String())
					} else {
						// the step's estimate, fitted to the vendor's reported input (contextbreakdown.go)
						var est *categoryEstimate
						if estimate != nil {
							est = estimate()
						}
						g.e.modelStats(t, m, u, tm, agentStep, est)
					}
				}
				resp.Body = mt
			}
			return nil
		},
		FlushInterval: -1,
		Transport:     transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("gateway %s: %v", g.threadID, err)
			if gatewayUnreachable(r, err) { // (not the chat's own request going away: modelwait.go)
				g.e.modelUnreachable(g.threadID, pv.ID, unreachableText(err))
			}
			http.Error(w, "model endpoint unreachable: "+err.Error(), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}
