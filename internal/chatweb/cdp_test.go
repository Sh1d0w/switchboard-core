package chatweb

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// spikeSandbox is chrome://sandbox's text as the start gate reads it, from the unit that
// passed (browser spike S1, evidence/s1-case1.txt).
const spikeSandbox = "Layer 1 Sandbox\tNamespace\nPID namespaces\tYes\nNetwork namespaces\tYes\nSeccomp-BPF sandbox\tYes\n" +
	"Seccomp-BPF sandbox supports TSYNC\tYes\nPtrace Protection with Yama LSM (Broker)\tNo\n" +
	"Ptrace Protection with Yama LSM (Non-broker)\tNo\nYou are adequately sandboxed."

func TestSandboxCheck(t *testing.T) {
	if ok, why := sandboxCheck(spikeSandbox); !ok {
		t.Fatalf("the spike's sandbox refused: %s", why)
	}
	for name, text := range map[string]string{
		"setuid sandbox":   strings.Replace(spikeSandbox, "Layer 1 Sandbox\tNamespace", "Layer 1 Sandbox\tSUID", 1),
		"no pid ns":        strings.Replace(spikeSandbox, "PID namespaces\tYes", "PID namespaces\tNo", 1),
		"no net ns":        strings.Replace(spikeSandbox, "Network namespaces\tYes", "Network namespaces\tNo", 1),
		"no seccomp":       strings.Replace(spikeSandbox, "Seccomp-BPF sandbox\tYes", "Seccomp-BPF sandbox\tNo", 1),
		"Chrome's verdict": strings.Replace(spikeSandbox, "You are adequately sandboxed.", "You are not adequately sandboxed.", 1),
		"no verdict":       strings.Replace(spikeSandbox, "You are adequately sandboxed.", "", 1),
		"empty page":       "",
		"no sandbox":       "Layer 1 Sandbox\tNone\nYou are not adequately sandboxed.",
	} {
		if ok, _ := sandboxCheck(text); ok {
			t.Errorf("%s: passed", name)
		}
	}
	if !sandboxDone(spikeSandbox) || sandboxDone("Layer 1 Sandbox\tNamespace") {
		t.Error("sandboxDone")
	}
}

// fakeChrome answers the debugging port as Chrome does, as far as the start gate goes: it
// sends an event, a ping and a fragmented answer among its answers.
func fakeChrome(t *testing.T, href, text string) *httptest.Server {
	return fakeChromeVisits(t, href, text, nil)
}

// fakeChromeVisits is fakeChrome, telling visit of each page a target is created for (as
// Chrome would ask the proxy for it).
func fakeChromeVisits(t *testing.T, href, text string, visit func(url string)) *httptest.Server {
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("GET /json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "HeadlessChrome/159.0.8154.59",
			"webSocketDebuggerUrl": "ws://" + strings.TrimPrefix(srv.URL, "http://") + "/devtools/browser/abc"})
	})
	mux.HandleFunc("GET /devtools/browser/abc", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "an Origin", http.StatusForbidden)
			return
		}
		c, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		key := r.Header.Get("Sec-WebSocket-Key")
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + wsAccept(key) + "\r\n\r\n")
		brw.Flush()
		evals := 0
		for {
			op, p, err := readClientFrame(brw.Reader)
			if err != nil || op == opClose {
				return
			}
			if op == opPong { // (the answer to its ping)
				if string(p) != "hi" {
					t.Errorf("pong %q", p)
				}
				continue
			}
			var req struct {
				ID        int64  `json:"id"`
				Method    string `json:"method"`
				SessionID string `json:"sessionId"`
				Params    struct {
					URL string `json:"url"`
				} `json:"params"`
			}
			if json.Unmarshal(p, &req) != nil {
				return
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Target.createTarget":
				result = map[string]string{"targetId": "T1"}
				if visit != nil {
					go visit(req.Params.URL)
				}
			case "Target.attachToTarget":
				result = map[string]string{"sessionId": "S1"}
			case "Runtime.evaluate":
				if req.SessionID != "S1" {
					t.Errorf("evaluate outside the page's session")
				}
				evals++
				at := [2]string{href, text}
				if evals == 1 { // (the page isn't there yet)
					at = [2]string{"about:blank", ""}
				}
				v, _ := json.Marshal(at)
				result = map[string]any{"result": map[string]string{"type": "string", "value": string(v)}}
			}
			serverFrame(c, opText, true, []byte(`{"method":"Target.targetCreated","params":{}}`))
			serverFrame(c, opPing, true, []byte("hi"))
			b, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
			half := len(b) / 2
			serverFrame(c, opText, false, b[:half])
			serverFrame(c, opCont, true, b[half:])
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func readClientFrame(r *bufio.Reader) (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		io.ReadFull(r, b[:])
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		io.ReadFull(r, b[:])
		n = binary.BigEndian.Uint64(b[:])
	}
	var mask [4]byte
	if h[1]&0x80 == 0 {
		return 0, nil, io.ErrUnexpectedEOF // (a client's frames are masked)
	}
	io.ReadFull(r, mask[:])
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	for i := range p {
		p[i] ^= mask[i%4]
	}
	return h[0] & 0x0F, p, nil
}

func serverFrame(w io.Writer, op byte, fin bool, p []byte) {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	h := []byte{b0}
	switch n := len(p); {
	case n < 126:
		h = append(h, byte(n))
	case n <= 0xFFFF:
		h = append(h, 126, byte(n>>8), byte(n))
	default:
		h = append(h, 127)
		h = binary.BigEndian.AppendUint64(h, uint64(n))
	}
	w.Write(append(h, p...))
}

func TestGateReadsTheSandboxOverCDP(t *testing.T) {
	srv := fakeChrome(t, "chrome://sandbox/", spikeSandbox)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := browserVersion(ctx, strings.TrimPrefix(srv.URL, "http://"))
	if err != nil || v.Browser != "HeadlessChrome/159.0.8154.59" {
		t.Fatalf("%+v %v", v, err)
	}
	c, err := dialCDP(ctx, v.WS)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	text, err := c.pageText(ctx, "chrome://sandbox", sandboxDone)
	if err != nil {
		t.Fatal(err)
	}
	if ok, why := sandboxCheck(text); !ok {
		t.Fatalf("%q: %s", text, why)
	}
	// a long message (over 64 KB: the 8-byte length)
	big := strings.Repeat("x", 70<<10)
	var r struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := c.call(ctx, "S1", "Runtime.evaluate", map[string]string{"expression": big}, &r); err != nil {
		t.Fatal(err)
	}
}

// The gate reads Chrome's own page only: the sandbox's words on a page from anywhere else
// (a client of the debugging port that navigated the gate's target) are not an answer.
func TestGateTakesOnlyChromesOwnPage(t *testing.T) {
	srv := fakeChrome(t, "data:text/html,<pre>"+spikeSandbox, spikeSandbox)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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
	if text, err := c.pageText(ctx, "chrome://sandbox", sandboxDone); err == nil {
		t.Fatalf("another page's text was taken: %q", text)
	}
	if !samePage("chrome://sandbox/", "chrome://sandbox") || samePage("chrome://sandbox/x", "chrome://sandbox") || samePage("", "chrome://sandbox") {
		t.Error("samePage")
	}
}

// wsServer is a debugging port that, once the WebSocket is open, sends what frames writes.
func wsServer(t *testing.T, frames func(w io.Writer)) *cdpConn {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+wsAccept(req.Header.Get("Sec-WebSocket-Key"))+"\r\n\r\n")
		frames(c)
		_, _ = io.Copy(io.Discard, br) // (until the client hangs up)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := dialCDP(ctx, "ws://"+ln.Addr().String()+"/devtools/browser/x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Frames no Chrome sends end the connection instead of being taken: a control frame over
// 125 bytes or in parts, reserved bits, a continuation of nothing, a new message inside
// another, a masked frame, a message past the cap.
func TestReadMessageRefusesBadFrames(t *testing.T) {
	for name, frames := range map[string]func(w io.Writer){
		"long ping":     func(w io.Writer) { serverFrame(w, opPing, true, make([]byte, 126)) },
		"ping in parts": func(w io.Writer) { serverFrame(w, opPing, false, []byte("hi")) },
		"reserved bits": func(w io.Writer) { w.Write([]byte{0x80 | 0x40 | opText, 2, '{', '}'}) },
		"continuation":  func(w io.Writer) { serverFrame(w, opCont, true, []byte("{}")) },
		"message inside": func(w io.Writer) {
			serverFrame(w, opText, false, []byte("{"))
			serverFrame(w, opText, true, []byte("}"))
		},
		"masked":          func(w io.Writer) { w.Write([]byte{0x80 | opText, 0x80 | 2, 0, 0, 0, 0, '{', '}'}) },
		"too large":       func(w io.Writer) { w.Write(binary.BigEndian.AppendUint64([]byte{0x80 | opText, 127}, maxCDPMessage+1)) },
		"too large parts": func(w io.Writer) { w.Write(binary.BigEndian.AppendUint64([]byte{opText, 127}, 1<<62)) },
		"unknown opcode":  func(w io.Writer) { serverFrame(w, 0x3, true, []byte("{}")) },
	} {
		c := wsServer(t, frames)
		_ = c.c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if m, err := c.readMessage(); err == nil {
			t.Errorf("%s: taken as %q", name, m)
		} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Errorf("%s: waited for more instead of refusing", name)
		}
	}
	// (and what Chrome does send: a ping between a message's parts)
	c := wsServer(t, func(w io.Writer) {
		serverFrame(w, opText, false, []byte(`{"a"`))
		serverFrame(w, opPing, true, []byte("hi"))
		serverFrame(w, opCont, true, []byte(`:1}`))
	})
	if m, err := c.readMessage(); err != nil || string(m) != `{"a":1}` {
		t.Errorf("a message in parts around a ping: %q %v", m, err)
	}
}

// A call ends when its context does, deadline or not: a Chrome that never answers doesn't
// hold the launcher.
func TestCallEndsWithItsContext(t *testing.T) {
	c := wsServer(t, func(io.Writer) {})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() { done <- c.call(ctx, "", "Browser.getVersion", nil, nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a call nothing answered returned without an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call outlived its context")
	}
}

func TestDialCDPRefusesWhatIsNotLocal(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:9222/x", "wss://127.0.0.1/x", "ws:///x", "::"} {
		if _, err := dialCDP(context.Background(), u); err == nil {
			t.Errorf("%q dialled", u)
		}
	}
	// a server that doesn't answer the WebSocket key right is refused
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = http.ReadRequest(bufio.NewReader(c))
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: wrong\r\n\r\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := dialCDP(ctx, "ws://"+ln.Addr().String()+"/devtools/browser/x"); err == nil {
		t.Error("a wrong accept taken")
	}
}

func TestWSAccept(t *testing.T) {
	// RFC 6455 §1.3's example
	if got := wsAccept("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Errorf("%s", got)
	}
}
