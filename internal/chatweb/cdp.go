package chatweb

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A small client of Chrome's DevTools protocol, for the launcher's own session (its start
// gate now; its screencast, action log and take-control input are built on it later). Plain
// WebSocket (RFC 6455) over the unit's loopback to Chrome's debugging port, no Origin (Chrome
// refuses a debugging WebSocket that carries a page's: spike S3), one message at a time.

// cdpAddr is Chrome's debugging port, in the unit's own network namespace.
const cdpAddr = "127.0.0.1:9222"

// writeWait bounds the writing of one frame to Chrome.
const writeWait = 10 * time.Second

// maxCDPMessage bounds one message from Chrome (a screenshot's base64 is the largest).
const maxCDPMessage = 32 << 20

// cdpVersion is GET /json/version's answer.
type cdpVersion struct {
	Browser string `json:"Browser"`
	WS      string `json:"webSocketDebuggerUrl"`
}

// cdpConn is one WebSocket session with Chrome's browser target.
type cdpConn struct {
	c    net.Conn
	br   *bufio.Reader
	mu   sync.Mutex // one call at a time
	wmu  sync.Mutex // one frame written at a time (a pong among a session's calls)
	next int64
	wait time.Duration // a frame's write deadline (0: writeWait)
}

// write writes one frame.
func (c *cdpConn) write(op byte, p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	// (Chrome reads what it is sent at once; one that doesn't must not hold the writer, and
	// the session's reader with it, for ever)
	_ = c.c.SetWriteDeadline(time.Now().Add(cmp.Or(c.wait, writeWait)))
	return writeFrame(c.c, op, p)
}

// browserVersion asks Chrome's debugging port for its version and browser target.
func browserVersion(ctx context.Context, addr string) (cdpVersion, error) {
	var v cdpVersion
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/json/version", nil)
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return v, fmt.Errorf("/json/version: %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&v); err != nil {
		return v, err
	}
	return v, nil
}

// dialCDP opens a WebSocket to wsURL (Chrome's ws://127.0.0.1:9222/devtools/browser/<id>).
func dialCDP(ctx context.Context, wsURL string) (*cdpConn, error) {
	u, err := url.Parse(wsURL)
	if err != nil || u.Scheme != "ws" || u.Host == "" {
		return nil, fmt.Errorf("not a debugging address: %q", wsURL)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	keyB := make([]byte, 16)
	_, _ = rand.Read(keyB)
	key := base64.StdEncoding.EncodeToString(keyB)
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		u.RequestURI(), u.Host, key)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		c.Close()
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != wsAccept(key) {
		c.Close()
		return nil, fmt.Errorf("the debugging port refused the WebSocket: %s", resp.Status)
	}
	_ = c.SetDeadline(time.Time{})
	return &cdpConn{c: c, br: br}, nil
}

// wsAccept is the server's answer to a WebSocket key (RFC 6455 §4.2.2).
func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h[:])
}

func (c *cdpConn) Close() error { return c.c.Close() }

// WebSocket opcodes.
const (
	opCont  = 0x0
	opText  = 0x1
	opBin   = 0x2
	opClose = 0x8
	opPing  = 0x9
	opPong  = 0xA
)

// writeFrame writes one masked frame (a client's frames are masked).
func writeFrame(w io.Writer, op byte, p []byte) error {
	h := []byte{0x80 | op}
	switch n := len(p); {
	case n < 126:
		h = append(h, 0x80|byte(n))
	case n <= 0xFFFF:
		h = append(h, 0x80|126, byte(n>>8), byte(n))
	default:
		h = append(h, 0x80|127)
		h = binary.BigEndian.AppendUint64(h, uint64(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	h = append(h, mask[:]...)
	b := make([]byte, len(p))
	for i := range p {
		b[i] = p[i] ^ mask[i%4]
	}
	_, err := w.Write(append(h, b...))
	return err
}

var errWSClosed = errors.New("the debugging connection closed")

// readMessage reads one whole message (text or binary), answering pings.
func (c *cdpConn) readMessage() ([]byte, error) {
	var msg []byte
	started := false
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0F
		if h[0]&0x70 != 0 { // (no extension was asked for)
			return nil, errors.New("a WebSocket frame with reserved bits from Chrome")
		}
		if h[1]&0x80 != 0 {
			return nil, errors.New("a masked frame from Chrome")
		}
		n := uint64(h[1] & 0x7F)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > maxCDPMessage || uint64(len(msg))+n > maxCDPMessage {
			return nil, errors.New("a message from Chrome too large")
		}
		if op >= opClose && (n > 125 || !fin) { // (RFC 6455 §5.5: a control frame is short and whole)
			return nil, errors.New("a WebSocket control frame from Chrome too long, or in parts")
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(c.br, p); err != nil {
			return nil, err
		}
		switch op {
		case opPing:
			if err := c.write(opPong, p); err != nil {
				return nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			return nil, errWSClosed
		case opText, opBin, opCont:
			// (a message starts with a text or binary frame and goes on with continuations)
			if (op == opCont) != started {
				return nil, errors.New("WebSocket frames from Chrome out of order")
			}
			started = true
			msg = append(msg, p...)
			if fin {
				return msg, nil
			}
		default:
			return nil, fmt.Errorf("an unknown WebSocket opcode %d", op)
		}
	}
}

// cdpError is an error Chrome answered a call with.
type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpError) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

// call sends one command (on a session: sessionID, flat mode) and waits for its answer,
// passing over the events between.
func (c *cdpConn) call(ctx context.Context, sessionID, method string, params any, result any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	id := c.next
	req := map[string]any{"id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	if sessionID != "" {
		req["sessionId"] = sessionID
	}
	b, _ := json.Marshal(req)
	// (ctx's end, by its deadline or cancelled, ends the wait: the connection's deadline is
	// what interrupts a read)
	dl, _ := ctx.Deadline()
	_ = c.c.SetDeadline(dl)
	defer c.c.SetDeadline(time.Time{})
	stop := context.AfterFunc(ctx, func() { _ = c.c.SetDeadline(time.Now()) })
	defer stop()
	if err := c.write(opText, b); err != nil {
		return err
	}
	for {
		m, err := c.readMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		var resp struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *cdpError       `json:"error"`
		}
		if json.Unmarshal(m, &resp) != nil || resp.ID != id {
			continue // (an event, or another call's late answer)
		}
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil {
			return json.Unmarshal(resp.Result, result)
		}
		return nil
	}
}

// pageText opens url in a target of its own, waits for its text (at most until ctx ends) and
// closes it again. want says whether the text is complete yet. Only the text of url itself
// counts: the target is another client's to navigate too (the debugging port has no
// sessions of its own), and a page from elsewhere could say anything.
func (c *cdpConn) pageText(ctx context.Context, url string, want func(string) bool) (string, error) {
	var t struct {
		TargetID string `json:"targetId"`
	}
	if err := c.call(ctx, "", "Target.createTarget", map[string]any{"url": url, "newWindow": true}, &t); err != nil {
		return "", err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.call(cctx, "", "Target.closeTarget", map[string]any{"targetId": t.TargetID}, nil)
		cancel()
	}()
	var s struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": t.TargetID, "flatten": true}, &s); err != nil {
		return "", err
	}
	text := ""
	for {
		var r struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		err := c.call(ctx, s.SessionID, "Runtime.evaluate", map[string]any{
			"expression": "JSON.stringify([location.href, document.body ? document.body.innerText : ''])", "returnByValue": true}, &r)
		var ce *cdpError
		switch {
		case err == nil:
			var at [2]string
			if json.Unmarshal([]byte(r.Result.Value), &at) == nil && samePage(at[0], url) {
				text = at[1]
				if want(text) {
					return text, nil
				}
			} else {
				text = ""
			}
		case errors.As(err, &ce): // (the page isn't there to ask yet)
		case ctx.Err() == nil: // (the connection is gone: nothing more will come)
			return "", err
		}
		select {
		case <-ctx.Done():
			if text != "" {
				return text, nil
			}
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// visit opens url in a target of its own and closes it again once done says so, or ctx ends
// (what the page loads is the caller's to watch: the gate's proxy check).
func (c *cdpConn) visit(ctx context.Context, url string, done func() bool) error {
	var t struct {
		TargetID string `json:"targetId"`
	}
	if err := c.call(ctx, "", "Target.createTarget", map[string]any{"url": url, "newWindow": true}, &t); err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.call(cctx, "", "Target.closeTarget", map[string]any{"targetId": t.TargetID}, nil)
		cancel()
	}()
	for !done() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

// samePage: a page's address (location.href) is url's.
func samePage(href, url string) bool {
	return strings.TrimSuffix(href, "/") == strings.TrimSuffix(url, "/")
}

// sandboxCheck reads chrome://sandbox's text: whether Chrome's sandbox is active for its
// renderers, and if not, what it says. Active means what the spikes saw in every unit that
// passed (S1): the namespace sandbox as layer 1, PID and network namespaces, seccomp-BPF,
// and Chrome's own verdict. Anything else, a page that didn't load included, is not.
func sandboxCheck(text string) (bool, string) {
	lines := map[string]string{}
	verdict := ""
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if k, v, ok := strings.Cut(l, "\t"); ok {
			lines[strings.TrimSpace(k)] = strings.TrimSpace(v)
		} else if strings.HasPrefix(l, "You are ") {
			verdict = l
		}
	}
	for _, need := range [][2]string{{"Layer 1 Sandbox", "Namespace"}, {"PID namespaces", "Yes"},
		{"Network namespaces", "Yes"}, {"Seccomp-BPF sandbox", "Yes"}} {
		if got := lines[need[0]]; got != need[1] {
			if got == "" {
				got = "not reported"
			}
			return false, fmt.Sprintf("%s: %s", need[0], got)
		}
	}
	if verdict != "You are adequately sandboxed." {
		if verdict == "" {
			verdict = "no verdict"
		}
		return false, verdict
	}
	return true, ""
}

// sandboxDone: chrome://sandbox's text has its verdict.
func sandboxDone(text string) bool { return strings.Contains(text, "You are ") }
