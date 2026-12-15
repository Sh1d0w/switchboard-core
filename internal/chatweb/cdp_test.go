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
func fakeChrome(t *testing.T, text string) *httptest.Server {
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
			}
			if json.Unmarshal(p, &req) != nil {
				return
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Target.createTarget":
				result = map[string]string{"targetId": "T1"}
			case "Target.attachToTarget":
				result = map[string]string{"sessionId": "S1"}
			case "Runtime.evaluate":
				if req.SessionID != "S1" {
					t.Errorf("evaluate outside the page's session")
				}
				evals++
				v := text
				if evals == 1 { // (the page isn't there yet)
					v = ""
				}
				result = map[string]any{"result": map[string]string{"type": "string", "value": v}}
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
	srv := fakeChrome(t, spikeSandbox)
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
