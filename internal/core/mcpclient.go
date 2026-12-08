package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Connected tools: the control plane is the MCP client (Streamable HTTP only). Containers
// never talk to MCP servers; agents reach them through switchboard_mcp_tools and
// switchboard_mcp_call (mcp.go), and the credential (mcpoauth.go) stays here.
//
// Two eras of the protocol are spoken. The current one (2026-07-28) has no initialize and no
// sessions: each request carries its version, capabilities and client info in _meta, mirrored
// in the MCP-Protocol-Version, Mcp-Method and Mcp-Name headers. Servers from before need
// initialize, notifications/initialized and an Mcp-Session-Id. A server's era is found on
// first contact (a modern request first; a rejection that isn't a modern JSON-RPC error
// falls back) and remembered.

const (
	mcpModernVersion = "2026-07-28"
	mcpLegacyVersion = "2025-11-25"
	mcpMaxResponse   = 4 << 20  // a call's response body
	mcpMaxMetadata   = 1 << 20  // discovery documents, token responses
	mcpMaxArgs       = 64 << 10 // what an agent may send in one call
	mcpConcurrency   = 4        // calls at once, per server
)

// mcpLoopback: a development and testing aid only, never reachable through the API. With
// SB_MCP_LOOPBACK=1 in the daemon's environment, MCP servers (and their sign-in servers) on
// this computer's loopback addresses are allowed, over plain http too. Go tests set it.
var mcpLoopback = os.Getenv("SB_MCP_LOOPBACK") == "1"

func init() {
	if mcpLoopback {
		log.Printf("!!! SB_MCP_LOOPBACK: connected tool servers on this computer (127.0.0.1, ::1, localhost) are allowed, over plain http too. For development only !!!")
	}
}

// mcpAddrOK: an address the plane may send connected-tool traffic to.
func mcpAddrOK(a netip.Addr) bool {
	if mcpLoopback && a.Unmap().IsLoopback() {
		return true
	}
	return publicAddr(a)
}

// errNotPublic: a URL whose host is (or resolves to) a private, local or reserved address.
var errNotPublic = errors.New("this address isn't public: connected tool servers must be on the public internet")

// checkMcpURL validates any URL the plane will fetch for connected tools (the server, and
// every address its metadata names): https only (plain http only to this computer in
// loopback mode), no user info, no fragment, and no literal private address.
func checkMcpURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, fmt.Errorf("%q isn't a web address", clip(raw, 120))
	}
	host := u.Hostname()
	loop := mcpLoopback && isLoopbackHost(host)
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && loop:
	default:
		return nil, fmt.Errorf("the address must start with https://")
	}
	if u.User != nil {
		return nil, fmt.Errorf("the address may not carry a user name or password")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, fmt.Errorf("the address may not have a #fragment")
	}
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil && !mcpAddrOK(a) {
		return nil, errNotPublic
	}
	if host == "localhost" && !loop {
		return nil, errNotPublic
	}
	return u, nil
}

// resolveMcpHost resolves a host and refuses it unless every address is public (the check
// made when a server is saved; every connection checks again, see mcpDial).
func resolveMcpHost(ctx context.Context, host string) error {
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if !mcpAddrOK(a) {
			return errNotPublic
		}
		return nil
	}
	if mcpLoopback && host == "localhost" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("%s can't be found (check the address)", host)
	}
	for _, a := range ips {
		if !mcpAddrOK(a) {
			return errNotPublic
		}
	}
	return nil
}

// mcpDial resolves the host and dials an address it checked (so DNS can't change between the
// check and the connection), refusing private ones.
func mcpDial(ctx context.Context, network, hostport string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("cannot resolve %s", host)
		}
		addrs = ips
	}
	d := net.Dialer{Timeout: 15 * time.Second}
	var lastErr error = fmt.Errorf("no usable address for %s", host)
	for _, a := range addrs {
		if !mcpAddrOK(a) {
			lastErr = errNotPublic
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

// mcpHTTP is the one client every connected-tool request goes through: the MCP endpoint,
// resource and authorization-server metadata, registration, tokens and revocation. No
// proxy from the environment (it would bypass the pinned dial), no cookies, no redirects.
var mcpHTTP = &http.Client{
	Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           mcpDial,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   mcpConcurrency,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// mcpFetch sends one request through mcpHTTP after checking its URL, and reads at most max
// bytes of the answer (more is an error). The body is closed.
func mcpFetch(ctx context.Context, method, rawURL string, hdr http.Header, body []byte, max int64) (*http.Response, []byte, error) {
	if _, err := checkMcpURL(rawURL); err != nil {
		return nil, nil, err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "Switchboard")
	resp, err := mcpHTTP.Do(req)
	if err != nil {
		return nil, nil, mcpNetErr(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return resp, nil, mcpNetErr(err)
	}
	if int64(len(b)) > max {
		return resp, nil, fmt.Errorf("the answer is too large (over %d KB)", max>>10)
	}
	return resp, b, nil
}

// mcpNetErr words a transport error without its URL (which could carry a query the user
// shouldn't see in an event) and keeps "not public" refusals recognisable.
func mcpNetErr(err error) error {
	if errors.Is(err, errNotPublic) {
		return errNotPublic
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return errors.New(cleanLabel(redactURL(err.Error()), 200))
}

// ---------- JSON-RPC over Streamable HTTP ----------

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("%s (code %d)", cleanLabel(e.Message, 200), e.Code)
}

type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// Modern JSON-RPC errors that mean "this server speaks the current protocol" (no fallback).
const (
	rpcHeaderMismatch     = -32020
	rpcMissingCapability  = -32021
	rpcUnsupportedVersion = -32022
	rpcMethodNotFound     = -32601
)

// httpStatusError: the server answered with an HTTP error and no JSON-RPC response.
type httpStatusError struct {
	Status int
	Header http.Header
	RPC    *rpcError // the JSON-RPC error that came with it, if any
}

func (e *httpStatusError) Error() string {
	if e.RPC != nil {
		return fmt.Sprintf("%s (HTTP %d)", e.RPC.Error(), e.Status)
	}
	return fmt.Sprintf("the server answered HTTP %d", e.Status)
}

// errLegacyOnly: the server supports only protocol versions that need initialize.
var errLegacyOnly = errors.New("the server supports only the protocol from before 2026-07-28")

// statusErr is an HTTP error answer, with its JSON-RPC error when it carried one.
func statusErr(x *mcpExchange) *httpStatusError {
	e := &httpStatusError{Status: x.status, Header: x.header}
	if x.resp != nil {
		e.RPC = x.resp.Error
	}
	return e
}

// errOutcomeUnknown: the request was sent but no answer came in time. It is never resent.
var errOutcomeUnknown = errors.New("no answer in time: whether it ran is unknown (it was not sent again)")

// mcpExchange is one HTTP request with one JSON-RPC message and its answer.
type mcpExchange struct {
	status  int
	header  http.Header
	resp    *rpcResponse // nil when the body held none
	sentAll bool         // the request reached the server (a timeout after it: outcome unknown)
}

// postRPC POSTs one JSON-RPC message and reads the answer with its id, as JSON or as an SSE
// stream (read until that response; notifications and other messages are ignored). For a
// notification (id 0) any 2xx is enough.
func postRPC(ctx context.Context, endpoint string, hdr http.Header, body []byte, id int64) (*mcpExchange, error) {
	if _, err := checkMcpURL(endpoint); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "Switchboard")
	resp, err := mcpHTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return &mcpExchange{sentAll: true}, errOutcomeUnknown
		}
		return nil, mcpNetErr(err)
	}
	defer resp.Body.Close()
	x := &mcpExchange{status: resp.StatusCode, header: resp.Header, sentAll: true}
	if id == 0 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return x, nil
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	lim := &io.LimitedReader{R: resp.Body, N: mcpMaxResponse + 1}
	wantID := fmt.Sprint(id)
	if ct == "text/event-stream" && resp.StatusCode < 300 {
		r, err := readSSE(lim, wantID)
		if lim.N <= 0 {
			return x, fmt.Errorf("the answer is too large (over %d MB)", mcpMaxResponse>>20)
		}
		if err != nil {
			if ctx.Err() != nil {
				return x, errOutcomeUnknown
			}
			return x, err
		}
		x.resp = r
		return x, nil
	}
	b, err := io.ReadAll(lim)
	if lim.N <= 0 {
		return x, fmt.Errorf("the answer is too large (over %d MB)", mcpMaxResponse>>20)
	}
	if err != nil {
		if ctx.Err() != nil {
			return x, errOutcomeUnknown
		}
		return x, mcpNetErr(err)
	}
	var r rpcResponse
	if json.Unmarshal(bytes.TrimSpace(b), &r) == nil && (r.Result != nil || r.Error != nil) {
		x.resp = &r
	}
	return x, nil
}

// readSSE reads server-sent events until the JSON-RPC response with the id.
func readSSE(r io.Reader, wantID string) (*rpcResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), mcpMaxResponse+1)
	var data strings.Builder
	dispatch := func() *rpcResponse {
		defer data.Reset()
		if data.Len() == 0 {
			return nil
		}
		var m rpcResponse
		if json.Unmarshal([]byte(data.String()), &m) != nil || (m.Result == nil && m.Error == nil) {
			return nil // a notification, a request from the server, or not JSON: ignored
		}
		if strings.Trim(string(m.ID), `"`) != wantID {
			return nil
		}
		return &m
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if m := dispatch(); m != nil {
				return m, nil
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(v, " "))
		}
	}
	if m := dispatch(); m != nil {
		return m, nil
	}
	if err := sc.Err(); err != nil {
		return nil, mcpNetErr(err)
	}
	return nil, errors.New("the server closed the stream without an answer")
}

// ---------- a server's protocol state ----------

// mcpPeer is what the plane remembers about talking to one server (in memory): its era,
// the version agreed, and a legacy session. Calls at once share it (mu), and are limited.
type mcpPeer struct {
	mu      sync.Mutex
	era     string // modern | legacy | ""
	version string // modern: the version sent; legacy: the one initialize agreed
	session string // legacy Mcp-Session-Id
	inited  bool   // legacy: initialized
	nextID  int64
	sem     chan struct{}
}

var mcpPeers sync.Map // server id -> *mcpPeer

func peerFor(id, era string) *mcpPeer {
	v, _ := mcpPeers.LoadOrStore(id, &mcpPeer{era: era, version: mcpModernVersion, sem: make(chan struct{}, mcpConcurrency)})
	return v.(*mcpPeer)
}

// forgetPeer drops what the plane knew about a server (its URL or credential changed).
func forgetPeer(id string) { mcpPeers.Delete(id) }

func (p *mcpPeer) id() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	return p.nextID
}

// mcpRequest is one call to a server: what to send and how to sign it.
type mcpRequest struct {
	url     string
	auth    func(http.Header) // adds the credential (only ever to url itself)
	method  string
	params  map[string]any
	name    string            // Mcp-Name (tools/call: the tool)
	headers map[string]string // Mcp-Param-* values, already encoded
}

func clientMeta(version string) map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    version,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{}, // none: no elicitation, sampling or roots
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "Switchboard", "version": buildVersion()},
	}
}

func buildVersion() string {
	if Build == "" {
		return "dev"
	}
	return Build
}

// call sends one request in the server's era (finding it on first contact) and returns its
// result. eraFound is called when the era is learnt or changes. A 401 comes back as an
// *httpStatusError for the caller to refresh the credential and try once more.
func (p *mcpPeer) call(ctx context.Context, rq mcpRequest, eraFound func(string)) (json.RawMessage, error) {
	p.mu.Lock()
	era := p.era
	p.mu.Unlock()
	if era != "legacy" {
		res, fallback, err := p.modern(ctx, rq)
		if !fallback {
			if err == nil && era != "modern" {
				p.setEra("modern", eraFound)
			}
			return res, err
		}
		if era == "modern" && !errors.Is(err, errLegacyOnly) { // a server known to be modern turned the request down
			return nil, err
		}
		p.setEra("legacy", eraFound) // (re-probed when legacy fails the same way)
		res, err = p.legacy(ctx, rq, true)
		if err != nil {
			var he *httpStatusError
			if errors.As(err, &he) && he.Status != 401 && he.Status != 403 {
				p.setEra("", eraFound) // neither worked: look again next time
			}
		}
		return res, err
	}
	res, err := p.legacy(ctx, rq, false)
	var he *httpStatusError
	if err != nil && errors.As(err, &he) && he.Status >= 400 && he.Status < 500 && he.Status != 401 && he.Status != 403 && he.Status != 404 {
		// the cached assumption failed: perhaps the server moved on to the current protocol
		res2, fallback, err2 := p.modern(ctx, rq)
		if !fallback {
			if err2 == nil {
				p.setEra("modern", eraFound)
			}
			return res2, err2
		}
	}
	return res, err
}

func (p *mcpPeer) setEra(era string, found func(string)) {
	p.mu.Lock()
	changed := p.era != era
	p.era = era
	if era != "legacy" {
		p.session, p.inited = "", false
	}
	p.mu.Unlock()
	if changed && found != nil {
		found(era)
	}
}

// modern sends rq in the current protocol. fallback: the server rejected it in a way that
// isn't a modern JSON-RPC error, so it may only speak the legacy protocol.
func (p *mcpPeer) modern(ctx context.Context, rq mcpRequest) (json.RawMessage, bool, error) {
	version := mcpModernVersion
	for attempt := 0; attempt < 2; attempt++ {
		id := p.id()
		params := map[string]any{}
		for k, v := range rq.params {
			params[k] = v
		}
		params["_meta"] = clientMeta(version)
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": rq.method, "params": params})
		if err != nil {
			return nil, false, err
		}
		h := http.Header{}
		h.Set("MCP-Protocol-Version", version)
		h.Set("Mcp-Method", rq.method)
		if rq.name != "" {
			h.Set("Mcp-Name", encodeHeaderValue(rq.name))
		}
		for k, v := range rq.headers {
			h.Set("Mcp-Param-"+k, v)
		}
		if rq.auth != nil {
			rq.auth(h)
		}
		x, err := postRPC(ctx, rq.url, h, body, id)
		if err != nil {
			return nil, false, err
		}
		if x.status == 401 || x.status == 403 {
			return nil, false, &httpStatusError{Status: x.status, Header: x.header}
		}
		if x.resp != nil && x.resp.Error != nil {
			switch x.resp.Error.Code {
			case rpcUnsupportedVersion:
				var d struct {
					Supported []string `json:"supported"`
				}
				_ = json.Unmarshal(x.resp.Error.Data, &d)
				next := ""
				for _, v := range d.Supported {
					if v > mcpLegacyVersion && v != version { // a later revision of the modern protocol
						next = v
					}
				}
				if next != "" && attempt == 0 {
					version = next
					continue
				}
				return nil, true, errLegacyOnly // only versions from before: the legacy handshake
			case rpcHeaderMismatch, rpcMissingCapability, rpcMethodNotFound:
				return nil, false, x.resp.Error
			}
			if x.status < 300 { // an ordinary error from a server that understood the request
				return nil, false, x.resp.Error
			}
		}
		if x.status == 429 { // busy, not a different protocol
			return nil, false, statusErr(x)
		}
		if x.status >= 400 && x.status < 500 { // (the caller falls back only when the era isn't known)
			return nil, true, statusErr(x)
		}
		if x.status >= 500 {
			return nil, false, statusErr(x)
		}
		if x.resp == nil {
			return nil, false, errors.New("the server's answer wasn't a JSON-RPC response")
		}
		p.mu.Lock()
		p.version = version
		p.mu.Unlock()
		return x.resp.Result, false, nil
	}
	return nil, true, errLegacyOnly
}

// legacy sends rq in the protocol from before 2026-07-28, initialising a session first when
// there is none. A 404 on a session starts a new one, once.
func (p *mcpPeer) legacy(ctx context.Context, rq mcpRequest, fresh bool) (json.RawMessage, error) {
	for attempt := 0; attempt < 2; attempt++ {
		p.mu.Lock()
		inited := p.inited && !fresh
		p.mu.Unlock()
		if !inited {
			if err := p.initialize(ctx, rq); err != nil {
				return nil, err
			}
			fresh = false
		}
		p.mu.Lock()
		session, version := p.session, p.version
		p.mu.Unlock()
		id := p.id()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": rq.method, "params": rq.params})
		if err != nil {
			return nil, err
		}
		h := http.Header{}
		h.Set("MCP-Protocol-Version", version)
		if session != "" {
			h.Set("Mcp-Session-Id", session)
		}
		if rq.auth != nil {
			rq.auth(h)
		}
		x, err := postRPC(ctx, rq.url, h, body, id)
		if err != nil {
			return nil, err
		}
		if x.status == 404 && session != "" && attempt == 0 {
			p.mu.Lock()
			p.inited, p.session = false, ""
			p.mu.Unlock()
			continue
		}
		if x.status >= 300 { // (a 401 first of all: whatever its body, the credential was refused)
			return nil, statusErr(x)
		}
		if x.resp == nil {
			return nil, errors.New("the server's answer wasn't a JSON-RPC response")
		}
		if x.resp.Error != nil {
			return nil, x.resp.Error
		}
		return x.resp.Result, nil
	}
	return nil, errors.New("the server keeps ending its session")
}

// initialize is the legacy handshake: initialize, then notifications/initialized, with the
// session id the server gave. The server's instructions are never used.
func (p *mcpPeer) initialize(ctx context.Context, rq mcpRequest) error {
	id := p.id()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "initialize", "params": map[string]any{
		"protocolVersion": mcpLegacyVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "Switchboard", "version": buildVersion()}}})
	h := http.Header{}
	if rq.auth != nil {
		rq.auth(h)
	}
	x, err := postRPC(ctx, rq.url, h, body, id)
	if err != nil {
		return err
	}
	if x.status >= 300 {
		return statusErr(x)
	}
	if x.resp == nil {
		return errors.New("the server's answer to initialize wasn't a JSON-RPC response")
	}
	if x.resp.Error != nil {
		return x.resp.Error
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(x.resp.Result, &res)
	version := res.ProtocolVersion
	if version == "" || len(version) > 32 {
		version = mcpLegacyVersion
	}
	session := x.header.Get("Mcp-Session-Id")
	if len(session) > 256 || strings.ContainsAny(session, "\r\n") {
		session = ""
	}
	nb, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	nh := http.Header{}
	nh.Set("MCP-Protocol-Version", version)
	if session != "" {
		nh.Set("Mcp-Session-Id", session)
	}
	if rq.auth != nil {
		rq.auth(nh)
	}
	if _, err := postRPC(ctx, rq.url, nh, nb, 0); err != nil {
		return err
	}
	p.mu.Lock()
	p.version, p.session, p.inited = version, session, true
	p.mu.Unlock()
	return nil
}

// ---------- x-mcp-header ----------

// mcpHeaderParam is an argument the server wants mirrored into an Mcp-Param-<Name> header.
type mcpHeaderParam struct {
	Path []string `json:"path"` // property names from the arguments' root
	Name string   `json:"name"`
	Type string   `json:"type"` // string | integer | boolean
}

var tcharRe = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// headerParams finds the x-mcp-header annotations in a tool's input schema and checks them as
// the spec requires: a token, unique (any case), on a string, integer or boolean property
// reached only through "properties". ok is false when any annotation breaks a rule: the
// client MUST then leave the tool out.
func headerParams(schema map[string]any) (out []mcpHeaderParam, ok bool) {
	seen := map[string]bool{}
	ok = true
	var walk func(node any, path []string, reachable bool)
	walk = func(node any, path []string, reachable bool) {
		m, isMap := node.(map[string]any)
		if !isMap || !ok {
			if arr, isArr := node.([]any); isArr {
				for _, x := range arr {
					walk(x, path, false)
				}
			}
			return
		}
		if v, has := m["x-mcp-header"]; has {
			name, isStr := v.(string)
			typ, _ := m["type"].(string)
			if !isStr || !reachable || len(path) == 0 || name == "" || !tcharRe.MatchString(name) || seen[strings.ToLower(name)] ||
				(typ != "string" && typ != "integer" && typ != "boolean") {
				ok = false
				return
			}
			seen[strings.ToLower(name)] = true
			out = append(out, mcpHeaderParam{Path: append([]string(nil), path...), Name: name, Type: typ})
		}
		for k, v := range m {
			switch k {
			case "properties":
				if props, isMap := v.(map[string]any); isMap {
					for pk, pv := range props {
						walk(pv, append(append([]string(nil), path...), pk), reachable)
					}
				}
			case "x-mcp-header", "type", "description", "title", "enum", "const", "default", "examples", "required":
			default: // items, oneOf, anyOf, allOf, not, if/then/else, $ref, $defs…: not statically reachable
				walk(v, path, false)
			}
		}
	}
	walk(schema, nil, true)
	if !ok {
		return nil, false
	}
	return out, true
}

// encodeHeaderValue is a header value as the spec writes it: as is when it's plain ASCII
// without leading or trailing space, else (or when it looks like the sentinel) Base64 in
// =?base64?…?=.
func encodeHeaderValue(v string) string {
	plain := v != "" && strings.TrimSpace(v) == v && !(strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?="))
	for _, r := range v {
		if r < 0x20 || r > 0x7e {
			plain = false
			break
		}
	}
	if v == "" {
		plain = true
	}
	if plain {
		return v
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

// mirrorHeaders reads the annotated arguments for their headers; absent or null ones are left out.
func mirrorHeaders(params []mcpHeaderParam, args map[string]any) map[string]string {
	if len(params) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, hp := range params {
		var cur any = args
		for _, k := range hp.Path {
			m, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur = m[k]
		}
		switch v := cur.(type) {
		case nil:
			continue
		case string:
			out[hp.Name] = encodeHeaderValue(v)
		case bool:
			out[hp.Name] = fmt.Sprint(v)
		case json.Number:
			out[hp.Name] = v.String()
		case float64:
			out[hp.Name] = fmt.Sprint(v)
		default:
			b, _ := json.Marshal(v)
			out[hp.Name] = encodeHeaderValue(string(b))
		}
	}
	return out
}
