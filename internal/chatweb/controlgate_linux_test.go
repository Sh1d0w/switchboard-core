package chatweb

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// rawChrome stands where Chrome does behind the launcher's relay and keeps what reaches it:
// each HTTP request's path ("HTTP /json/…") and each WebSocket message's bytes, put together
// from its frames whatever they are (text, binary, with reserved bits).
type rawChrome struct {
	ln  net.Listener
	mu  sync.Mutex
	got []string
}

func newRawChrome(t *testing.T) *rawChrome {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &rawChrome{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *rawChrome) add(s string) {
	f.mu.Lock()
	f.got = append(f.got, s)
	f.mu.Unlock()
}

// saw says whether anything that reached Chrome holds mark.
func (f *rawChrome) saw(mark string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.got {
		if strings.Contains(g, mark) {
			return true
		}
	}
	return false
}

func (f *rawChrome) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		f.add("HTTP " + req.URL.Path)
		if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			continue
		}
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+wsAccept(req.Header.Get("Sec-WebSocket-Key"))+"\r\n\r\n")
		var msg []byte
		for {
			var h [2]byte
			if _, err := io.ReadFull(br, h[:]); err != nil {
				f.add(string(msg)) // (what came of a message that never ended)
				return
			}
			n := uint64(h[1] & 0x7F)
			switch n {
			case 126:
				var b [2]byte
				io.ReadFull(br, b[:])
				n = uint64(binary.BigEndian.Uint16(b[:]))
			case 127:
				var b [8]byte
				io.ReadFull(br, b[:])
				n = binary.BigEndian.Uint64(b[:])
			}
			var mask [4]byte
			io.ReadFull(br, mask[:])
			p := make([]byte, n)
			got, _ := io.ReadFull(br, p)
			p = p[:got]
			for i := range p {
				p[i] ^= mask[i%4]
			}
			msg = append(msg, p...)
			if uint64(got) < n {
				f.add(string(msg))
				return
			}
			if h[0]&0x80 != 0 {
				f.add(string(msg))
				msg = nil
			}
		}
	}
}

// agentFrame is one frame as an agent's client sends it (masked), with its first byte as
// given (fin, reserved bits and opcode).
func agentFrame(first byte, p []byte) []byte {
	h := []byte{first}
	switch n := len(p); {
	case n < 126:
		h = append(h, 0x80|byte(n))
	case n <= 0xFFFF:
		h = append(h, 0x80|126, byte(n>>8), byte(n))
	default:
		h = append(h, 0x80|127)
		h = binary.BigEndian.AppendUint64(h, uint64(n))
	}
	mask := [4]byte{1, 2, 3, 4}
	h = append(h, mask[:]...)
	b := make([]byte, len(p))
	for i := range p {
		b[i] = p[i] ^ mask[i%4]
	}
	return append(h, b...)
}

// gateRelay is the launcher's relay in front of a rawChrome; dial opens an agent's
// WebSocket through it to a page's own address.
func gateRelay(t *testing.T, v *browserView, f *rawChrome) (addr string, dial func(page string) (net.Conn, *bufio.Reader)) {
	l := &launcher{view: v}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", f.ln.Addr().String())
				if err != nil {
					return
				}
				defer up.Close()
				l.relayAgent(c, up)
			}()
		}
	}()
	return ln.Addr().String(), func(page string) (net.Conn, *bufio.Reader) {
		t.Helper()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		fmt.Fprintf(c, "GET /devtools/page/%s HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: a2V5a2V5a2V5a2V5a2V5a2U=\r\nSec-WebSocket-Version: 13\r\n\r\n", page)
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != 101 {
			t.Fatalf("the upgrade: %v", err)
		}
		return c, br
	}
}

// agentReads reads what the relay sends the agent next: a text message, or "" when the
// connection ended (a close frame or the connection's end).
func agentReads(br *bufio.Reader) string {
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return ""
	}
	n := int(h[1] & 0x7F)
	if n == 126 {
		var b [2]byte
		io.ReadFull(br, b[:])
		n = int(binary.BigEndian.Uint16(b[:]))
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(br, p); err != nil || h[0]&0x0F == opClose {
		return ""
	}
	return string(p)
}

// While a user is in control, nothing of the agent's passes the launcher's relay because it
// couldn't be read: a refused command sent in fragments is refused like any other, one taken
// mid-message too; a message too large, a binary one, a compressed one, one Go's reader and
// Chrome's may read differently end the connection, and Chrome gets none of it. Chrome's
// HTTP close and activate of the page are refused. With nobody in control all of it passes.
func TestControlNothingPassesUnread(t *testing.T) {
	v, _ := controlView(t)
	// (AA11: the page control is taken on; BB22: another page, the agent's own)
	v.targetInfo(targetInfo{TargetID: "AA11", Type: "page"}, true)
	v.targetInfo(targetInfo{TargetID: "BB22", Type: "page"}, true)
	f := newRawChrome(t)
	addr, dial := gateRelay(t, v, f)
	text := func(mark string) []byte {
		return []byte(`{"id":7,"method":"Input.insertText","params":{"text":"` + mark + `"}}`)
	}
	big := func(mark string) []byte {
		return []byte(`{"id":7,"method":"Input.insertText","params":{"text":"` + mark + strings.Repeat("x", agentMsgMax) + `"}}`)
	}
	split := func(p []byte) []byte { // (a message in three frames)
		a, b := len(p)/3, 2*len(p)/3
		return bytes.Join([][]byte{agentFrame(opText, p[:a]), agentFrame(opCont, p[a:b]), agentFrame(0x80|opCont, p[b:])}, nil)
	}
	nested := func(mark string, depth int) []byte {
		m := string(text(mark))
		for range depth {
			m = fmt.Sprintf(`{"id":7,"method":"Target.sendMessageToTarget","params":{"targetId":"AA11","message":%q}}`, m)
		}
		return []byte(m)
	}
	const refused, ended, passed = "refused", "ended", "passed"
	cases := []struct {
		name, mark string
		page       string
		bytes      func(mark string) []byte
		held       string
	}{
		{"one frame", "ONE", "AA11", func(m string) []byte { return agentFrame(0x80|opText, text(m)) }, refused},
		{"fragments", "FRAG", "AA11", func(m string) []byte { return split(text(m)) }, refused},
		{"too large", "BIG", "AA11", func(m string) []byte { return agentFrame(0x80|opText, big(m)) }, ended},
		{"too large in fragments", "BIGFRAG", "AA11", func(m string) []byte { return split(big(m)) }, ended},
		{"binary", "BIN", "AA11", func(m string) []byte { return agentFrame(0x80|opBin, text(m)) }, ended},
		{"reserved bits", "RSV", "AA11", func(m string) []byte { return agentFrame(0xC0|opText, text(m)) }, ended},
		{"a comment", "CMT", "AA11", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(`{/**/"id":7,"method":"Input.insertText","params":{"text":"`+m+`"}}`))
		}, ended},
		{"a method said twice", "DUP", "AA11", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(`{"id":7,"method":"Input.insertText","method":"Runtime.evaluate","params":{"text":"`+m+`"}}`))
		}, ended},
		{"a method in another case", "CASE", "AA11", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(`{"id":7,"method":"Input.insertText","Method":"Runtime.evaluate","params":{"text":"`+m+`"}}`))
		}, refused},
		{"an id with a fraction", "FLT", "AA11", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(`{"id":7.0,"method":"Input.insertText","params":{"text":"`+m+`"}}`))
		}, refused},
		{"an escaped method", "ESC", "AA11", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(`{"id":7,"method":"Input.insertText","params":{"text":"`+m+`"}}`))
		}, refused},
		{"Input's switch", "IGN", "AA11", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(`{"id":7,"method":"Input.setIgnoreInputEvents","params":{"ignore":true,"x":"`+m+`"}}`))
		}, refused},
		{"a dialog's answer", "DLG", "AA11", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(`{"id":7,"method":"Page.handleJavaScriptDialog","params":{"accept":true,"promptText":"`+m+`"}}`))
		}, refused},
		{"a frame's target", "FRM", "BB22", func(m string) []byte {
			return agentFrame(0x80|opText, []byte(fmt.Sprintf(`{"id":7,"method":"Target.sendMessageToTarget","params":{"targetId":"FRAME","message":%q}}`, text(m))))
		}, refused},
		{"nested", "NEST", "BB22", func(m string) []byte { return agentFrame(0x80|opText, nested(m, 2)) }, refused},
		{"nested too deep to read", "DEEP", "BB22", func(m string) []byte { return agentFrame(0x80|opText, nested(m, nestMax+1)) }, refused},
		{"another page of the agent's", "OWN", "BB22", func(m string) []byte { return agentFrame(0x80|opText, text(m)) }, passed},
		{"a script on the page", "JS", "AA11", func(m string) []byte {
			return split([]byte(`{"id":7,"method":"Runtime.evaluate","params":{"expression":"` + m + `"}}`))
		}, passed},
	}
	run := func(held bool) {
		for _, tc := range cases {
			mark := tc.mark
			want := tc.held
			if !held {
				mark, want = "FREE"+mark, passed // (as it came: Chrome's to answer)
			}
			c, br := dial(tc.page)
			if _, err := c.Write(tc.bytes(mark)); err != nil && want != ended {
				t.Fatalf("%s: %v", tc.name, err)
			}
			switch want {
			case refused:
				if got := agentReads(br); !strings.Contains(got, ctlRefusal) || !strings.Contains(got, `"id":7`) {
					t.Errorf("%s (held %v): the agent got %q, not the refusal", tc.name, held, got)
				}
			case ended:
				if got := agentReads(br); got != "" {
					t.Errorf("%s (held %v): the agent got %q, not the connection's end", tc.name, held, got)
				}
			case passed:
				waitFor(t, tc.name+" at Chrome", func() bool { return f.saw(mark) })
			}
			c.Close()
			if want != passed {
				time.Sleep(50 * time.Millisecond)
				if f.saw(mark) {
					t.Errorf("%s (held %v): Chrome got it", tc.name, held)
				}
			}
		}
	}
	take := func() { // (control of AA11, whatever the picture moved to meanwhile)
		t.Helper()
		v.actedOn("AA11")
		v.mu.Lock()
		v.cast.target = "AA11"
		v.mu.Unlock()
		if !v.take("L") {
			t.Fatal("take")
		}
		v.mu.Lock()
		chain := strings.Join(v.ctl.chain, ",")
		v.mu.Unlock()
		if chain != "AA11" {
			t.Fatalf("control is of %s", chain)
		}
	}
	take()
	run(true)

	// control taken while a message is on its way: its end is judged
	v.release("L")
	c, br := dial("AA11")
	p := text("MID")
	if _, err := c.Write(agentFrame(opText, p[:10])); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	take()
	if _, err := c.Write(agentFrame(0x80|opCont, p[10:])); err != nil {
		t.Fatal(err)
	}
	if got := agentReads(br); !strings.Contains(got, ctlRefusal) {
		t.Errorf("taken mid-message: the agent got %q", got)
	}
	// a message too large on its way when control is taken: the connection ends, Chrome
	// never has the whole of it
	v.release("L")
	c, br = dial("AA11")
	whole := agentFrame(0x80|opText, big("MIDBIG"))
	if _, err := c.Write(whole[:len(whole)/2]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	take()
	_, _ = c.Write(whole[len(whole)/2:])
	if got := agentReads(br); got != "" {
		t.Errorf("a large message taken midway: the agent got %q", got)
	}
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	for _, g := range f.got {
		if strings.Contains(g, "MIDBIG") && strings.HasSuffix(g, `"}}`) {
			t.Error("a large message taken midway reached Chrome whole")
		}
	}
	f.mu.Unlock()

	// Chrome's HTTP close and activate of the page under control (its own pages go on)
	get := func(path string) (int, error) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			return 0, err
		}
		return resp.StatusCode, nil
	}
	for _, path := range []string{"/json/close/AA11", "/json/activate/AA11", "/json/close/FRAME"} {
		if code, err := get(path); err == nil {
			t.Errorf("%s while held: answered %d", path, code)
		}
		time.Sleep(20 * time.Millisecond)
		if f.saw("HTTP " + path) {
			t.Errorf("%s while held: Chrome got it", path)
		}
	}
	if code, err := get("/json/close/BB22"); err != nil || code != 200 || !f.saw("HTTP /json/close/BB22") {
		t.Errorf("the agent's own page's close while held: %d %v", code, err)
	}
	if code, err := get("/json/list"); err != nil || code != 200 {
		t.Errorf("/json/list while held: %d %v", code, err)
	}

	// with nobody in control: all of it passes as it came
	v.release("L")
	run(false)
	if code, err := get("/json/close/AA11"); err != nil || code != 200 {
		t.Errorf("/json/close after the hand back: %d %v", code, err)
	}
}
