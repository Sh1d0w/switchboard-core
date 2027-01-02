package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The net log: every host a chat's egress proxies let it reach or refused, recorded outside
// its container. Host, port, times, bytes and outcome only: a path, a query, a header or a
// body is never looked at for it. Connections are folded into stretches (store.NetLine) in
// memory and written every few seconds; a pool machine sends its own here (/netlog).

// Whose way out a connection took.
const (
	ViaContainer = "container"
	ViaBrowser   = "browser"
	ViaDevice    = "device"
	ViaDocker    = "docker"
)

// Outcomes and the reasons of those that aren't ok.
const (
	netOK      = "ok"
	netRefused = "refused" // by the network policy
	netFailed  = "failed"

	netOff       = "off"
	netNotListed = "allowlist"
	netPrivate   = "private"
	netNoAnswer  = "timeout"
	netNoHost    = "dns"
	netClosed    = "closed"
	netBroken    = "error"
)

// netWhy is a reason in words.
var netWhy = map[string]string{
	netOff:       "this project's network access is off",
	netNotListed: "not on this project's allowlist",
	netPrivate:   "a private or local address, always refused",
	netNoAnswer:  "no answer in time",
	netNoHost:    "no address found for this name",
	netClosed:    "the host closed the connection",
	netBroken:    "the connection failed",
}

// NetLogEvery is how often folded connections are written (and sent by a machine).
const NetLogEvery = 5 * time.Second

// LogEgress has an egress proxy (NewEgressProxy) record its connections.
func LogEgress(h http.Handler, via string, record func(store.NetLine)) {
	if x, ok := h.(*egressProxy); ok {
		x.via, x.record = via, record
	}
}

// EgressVia is an egress proxy as another's way out: the same policy, transport and refusal
// throttle, recorded as via (the chat's Docker shares the chat's).
func EgressVia(h http.Handler, via string) http.Handler {
	if x, ok := h.(*egressProxy); ok {
		return egressView{x, via}
	}
	return h
}

type egressView struct {
	x   *egressProxy
	via string
}

func (v egressView) ServeHTTP(w http.ResponseWriter, r *http.Request) { v.x.serve(w, r, v.via) }
func (v egressView) Allowed(host string) error                        { return v.x.allowed(host, v.via) }
func (v egressView) DialUpstream(ctx context.Context, _, addr string) (net.Conn, error) {
	return v.x.dialUpstream(ctx, addr, v.via)
}

// resolveError: a name without an address.
type resolveError struct{ host string }

func (r resolveError) Error() string { return "cannot resolve " + r.host }

// log records n connections to hostport that began then and end now.
func (x *egressProxy) log(via, hostport, scheme string, began time.Time, n int, up, down int64, err error) {
	if x.record == nil {
		return
	}
	l := store.NetLine{TS: began.UnixMilli(), Last: time.Now().UnixMilli(), Via: via, N: int64(n), Outcome: netOK, Up: up, Down: down}
	l.Host, l.Port = netHost(hostport, scheme)
	if err != nil {
		l.Outcome, l.Reason = netOutcome(err)
		l.Up, l.Down = 0, 0
	}
	x.record(l)
}

func netOutcome(err error) (outcome, reason string) {
	var pe policyError
	var re resolveError
	var ne net.Error
	switch {
	case errors.As(err, &pe):
		return netRefused, pe.code
	case errors.As(err, &re):
		return netFailed, netNoHost
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return netFailed, netNoAnswer // (cancelled: whoever asked stopped waiting)
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return netFailed, netClosed
	}
	return netFailed, netBroken
}

// maxNetHost: how much of a name is looked at (a real one has at most 253). Secrets are masked
// in it before it's cut to what is stored.
const maxNetHost = 1024

// hostCut marks a cut name's end for maskAtCuts.
const hostCut = "\n…(1 more chars)"

// netHost splits what a request named into the log's host and port.
func netHost(hostport, scheme string) (string, int) {
	host, p, err := net.SplitHostPort(hostport)
	if err != nil {
		host, p = strings.Trim(hostport, "[]"), ""
	}
	port, _ := strconv.Atoi(p)
	if p == "" {
		if port = 443; scheme == "http" {
			port = 80
		}
	}
	host = strings.TrimSuffix(strings.ToLower(strings.ToValidUTF8(host, "?")), ".")
	host = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) || r == ' ' {
			return '?'
		}
		return r
	}, host)
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if len(host) > maxNetHost {
		host = strings.ToValidUTF8(host[:maxNetHost], "")
	}
	return host, port
}

// requestSize is about what a plain HTTP request's line and headers took.
func requestSize(r *http.Request) int64 {
	return int64(len(r.Method)+len(r.URL.RequestURI())+len(r.Host)+20) + headerSize(r.Header)
}

func headerSize(h http.Header) (n int64) {
	for k, vs := range h {
		for _, v := range vs {
			n += int64(len(k) + len(v) + 4)
		}
	}
	return n
}

type countedBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// countedConn counts a connection's bytes: in read from it, out written to it.
type countedConn struct {
	net.Conn
	in, out *atomic.Int64
	used    atomic.Int64 // ms: when it last carried something
	closed  func(c *countedConn)
	once    sync.Once
}

func (c *countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.in.Add(int64(n))
	if n > 0 {
		c.used.Store(time.Now().UnixMilli())
	}
	return n, err
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.out.Add(int64(n))
	if n > 0 {
		c.used.Store(time.Now().UnixMilli())
	}
	return n, err
}

func (c *countedConn) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return errors.ErrUnsupported
}

func (c *countedConn) Close() error {
	c.once.Do(func() {
		if c.closed != nil {
			c.closed(c)
		}
	})
	return c.Conn.Close()
}

// loggedConn records a dialed connection's bytes when it closes, as lasting until it last
// carried something (the registry cache keeps idle ones a while).
func (x *egressProxy) loggedConn(c net.Conn, via, addr string, began time.Time) net.Conn {
	if x.record == nil {
		return c
	}
	cc := &countedConn{Conn: c, in: new(atomic.Int64), out: new(atomic.Int64)}
	cc.used.Store(time.Now().UnixMilli())
	cc.closed = func(cc *countedConn) {
		l := store.NetLine{TS: began.UnixMilli(), Last: cc.used.Load(), Via: via, Outcome: netOK, Up: cc.out.Load(), Down: cc.in.Load()}
		l.Host, l.Port = netHost(addr, "https")
		x.record(l)
	}
	return cc
}

// ---------- folding ----------

// maxNetPending: stretches a chat may have waiting to be written; past it new ones lose
// their host (store.NetLine.Hostless).
const maxNetPending = 10_000

type netKey struct {
	via, host       string
	port            int
	outcome, reason string
}

// NetRecorder folds chats' connections into stretches until they're taken to be written. A
// nil one records nothing.
type NetRecorder struct {
	mu    sync.Mutex
	chats map[string]*netPending
}

type netPending struct {
	lines map[netKey][]*store.NetLine
	n     int
}

// Add records a line of a chat's.
func (r *NetRecorder) Add(threadID string, l store.NetLine) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.chats == nil {
		r.chats = map[string]*netPending{}
	}
	p := r.chats[threadID]
	if p == nil {
		p = &netPending{lines: map[netKey][]*store.NetLine{}}
		r.chats[threadID] = p
	}
	if !p.join(l) {
		if p.n >= maxNetPending {
			if l = l.Hostless(); p.join(l) {
				return
			}
		}
		k := netKey{l.Via, l.Host, l.Port, l.Outcome, l.Reason}
		p.lines[k] = append(p.lines[k], &l)
		p.n++
	}
}

func (p *netPending) join(l store.NetLine) bool {
	for _, x := range p.lines[netKey{l.Via, l.Host, l.Port, l.Outcome, l.Reason}] {
		if x.Joins(&l) {
			x.Join(&l)
			return true
		}
	}
	return false
}

// Chats are the chats with lines waiting.
func (r *NetRecorder) Chats() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.chats))
	for id := range r.chats {
		out = append(out, id)
	}
	return out
}

// Take removes and returns a chat's waiting lines.
func (r *NetRecorder) Take(threadID string) []store.NetLine {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.chats[threadID]
	delete(r.chats, threadID)
	if p == nil {
		return nil
	}
	out := make([]store.NetLine, 0, p.n)
	for _, ls := range p.lines {
		for _, l := range ls {
			out = append(out, *l)
		}
	}
	return out
}

// Forget drops a chat's waiting lines.
func (r *NetRecorder) Forget(threadID string) { _ = r.Take(threadID) }

// ---------- the engine's ----------

func (e *Engine) netLogger(threadID string) func(store.NetLine) {
	return func(l store.NetLine) { e.netlog.Add(threadID, l) }
}

// runNetLog writes this server's chats' connections every few seconds, until ctx ends.
func (e *Engine) runNetLog(ctx context.Context) {
	t := time.NewTicker(NetLogEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.flushNetLog()
		}
	}
}

func (e *Engine) flushNetLog() {
	for _, id := range e.netlog.Chats() {
		e.flushNetChat(id)
	}
}

func (e *Engine) flushNetChat(id string) {
	e.netFlush.Lock() // (a reader waits for the lines another flush has taken)
	defer e.netFlush.Unlock()
	lines := e.netlog.Take(id)
	if err := e.addNetLines(id, "", lines); err != nil {
		log.Printf("net log of %s: %v (trying again)", id, err)
		for _, l := range lines {
			e.netlog.Add(id, l)
		}
	}
}

// addNetLines stores lines with the project's secrets masked in the hosts: an agent can put
// one in a name it looks up.
func (e *Engine) addNetLines(threadID, batch string, lines []store.NetLine) error {
	if len(lines) == 0 {
		return nil
	}
	t, err := e.st.Thread(threadID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	vals := lowerAll(e.secretValues(t.ProjectID))
	masked := make([]store.NetLine, len(lines))
	for i, l := range lines {
		l.ID = 0
		if len(l.Host) >= maxNetHost-utf8.UTFMax { // (cut, perhaps in a secret)
			l.Host = strings.TrimSuffix(maskString(l.Host+hostCut, vals), hostCut)
		}
		l.Host = clip(maskString(l.Host, vals), 255)
		masked[i] = l
	}
	return e.st.AddNetBatch(threadID, batch, masked)
}

func lowerAll(vals []string) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = strings.ToLower(v)
	}
	return out
}

// NetBatch is what a machine sends of a chat's connections. ID is the batch's: sent again
// when its answer was lost, it isn't added twice.
type NetBatch struct {
	ID     string          `json:"id"`
	SentAt int64           `json:"sent_at"` // the machine's clock, ms
	Lines  []store.NetLine `json:"lines"`
}

// maxNetBatch: lines a batch holds at most, which keeps it under 1 MB (what a reverse proxy
// lets through by default) whatever names a program makes up.
const (
	maxNetBatch = 125
	maxNetBody  = 16 << 20
)

// NetBatches splits a chat's lines into batches to send.
func NetBatches(lines []store.NetLine, id func() string) (out []*NetBatch) {
	for ls := range slices.Chunk(lines, maxNetBatch) {
		out = append(out, &NetBatch{ID: id(), Lines: ls})
	}
	return out
}

// maxNetSkew (ms): a machine's clock further off than this is corrected.
const maxNetSkew = 2000

func (e *Engine) addNetBatch(threadID string, b NetBatch) error {
	skew := int64(0)
	if d := time.Now().UnixMilli() - b.SentAt; b.SentAt > 0 && (d > maxNetSkew || d < -maxNetSkew) {
		skew = d
	}
	lines := make([]store.NetLine, 0, len(b.Lines))
	for _, l := range b.Lines {
		if !validNetLine(l) {
			continue
		}
		l.TS, l.Last = l.TS+skew, l.Last+skew
		lines = append(lines, l)
	}
	return e.addNetLines(threadID, b.ID, lines)
}

func validNetLine(l store.NetLine) bool {
	switch l.Via {
	case ViaContainer, ViaBrowser, ViaDevice, ViaDocker:
	default:
		return false
	}
	switch l.Outcome {
	case netOK:
	case netRefused, netFailed:
		if l.N == 0 {
			return false
		}
	default:
		return false
	}
	return l.N >= 0 && l.Port >= 0 && l.Port <= 65535 && l.Up >= 0 && l.Down >= 0 && l.TS <= l.Last && len(l.Reason) <= 32
}

// serveNetBatch is POST /machine/v1/t/{tid}/netlog. The chat may have stopped already: its
// last connections end with its container.
func (e *Engine) serveNetBatch(w http.ResponseWriter, r *http.Request, m *store.Machine) {
	t, err := e.st.Thread(r.PathValue("tid"))
	if errors.Is(err, store.ErrNotFound) || err == nil && t.MachineID != m.ID {
		http.Error(w, "this chat isn't this machine's", http.StatusGone)
		return
	}
	var b NetBatch
	if err == nil {
		if json.NewDecoder(io.LimitReader(r.Body, maxNetBody)).Decode(&b) != nil {
			http.Error(w, "bad batch", http.StatusBadRequest)
			return
		}
		err = e.addNetBatch(t.ID, b)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
