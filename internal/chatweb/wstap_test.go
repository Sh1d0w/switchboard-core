package chatweb

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"sync/atomic"
	"testing"
)

// frame is one WebSocket frame as a client (masked) or Chrome (not) sends it.
func frame(op byte, fin, masked bool, p []byte, rsv byte) []byte {
	b0 := op | rsv
	if fin {
		b0 |= 0x80
	}
	h := []byte{b0}
	m := byte(0)
	if masked {
		m = 0x80
	}
	switch n := len(p); {
	case n < 126:
		h = append(h, m|byte(n))
	case n <= 0xFFFF:
		h = append(h, m|126, byte(n>>8), byte(n))
	default:
		h = append(h, m|127)
		h = binary.BigEndian.AppendUint64(h, uint64(n))
	}
	if !masked {
		return append(h, p...)
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	h = append(h, mask[:]...)
	for i, c := range p {
		h = append(h, c^mask[i%4])
	}
	return h
}

const upgradeReq = "GET /devtools/page/ABC123 HTTP/1.1\r\nHost: 127.0.0.1:9222\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: x\r\nSec-WebSocket-Version: 13\r\n\r\n"
const upgradeResp = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: y\r\n\r\n"

type tapped struct {
	msgs  []string
	heads int
	data  int
	off   int
}

func newTaps(max int) (*wsTap, *wsTap, *tapped, *tapped) {
	up := &atomic.Int32{}
	ca, cc := &tapped{}, &tapped{}
	mk := func(client bool, got *tapped) *wsTap {
		return &wsTap{client: client, max: max, up: up,
			onHead: func([]byte) { got.heads++ }, onData: func() { got.data++ }, onOff: func() { got.off++ },
			onMsg: func(op byte, p []byte) { got.msgs = append(got.msgs, string(p)) }}
	}
	return mk(true, ca), mk(false, cc), ca, cc
}

// feedAll feeds b in pieces of n bytes (n ≤ 0: whole), and checks that tapCopy passes the
// bytes unchanged.
func feedAll(t *testing.T, tap *wsTap, b []byte, n int) {
	t.Helper()
	if n <= 0 {
		n = len(b)
	}
	for len(b) > 0 {
		k := min(n, len(b))
		var out bytes.Buffer
		tapCopy(&out, bytes.NewReader(b[:k]), tap)
		if !bytes.Equal(out.Bytes(), b[:k]) {
			t.Fatal("the relay changed the bytes")
		}
		b = b[k:]
	}
}

func TestTapReadsBothWays(t *testing.T) {
	for _, step := range []int{0, 1, 3, 7} {
		fa, fc, ga, gc := newTaps(64)
		feedAll(t, fa, []byte(upgradeReq), step)
		feedAll(t, fc, []byte(upgradeResp), step)
		var agent []byte
		agent = append(agent, frame(opText, true, true, []byte(`{"id":1}`), 0)...)
		agent = append(agent, frame(opPing, true, true, []byte("hi"), 0)...)
		// a message in three parts with a ping between
		agent = append(agent, frame(opText, false, true, []byte(`{"id":`), 0)...)
		agent = append(agent, frame(opPing, true, true, nil, 0)...)
		agent = append(agent, frame(opCont, false, true, []byte(`2,"x":`), 0)...)
		agent = append(agent, frame(opCont, true, true, []byte(`3}`), 0)...)
		// too large: passed over, the next one read
		agent = append(agent, frame(opText, true, true, []byte(strings.Repeat("x", 200)), 0)...)
		agent = append(agent, frame(opBin, true, true, bytes.Repeat([]byte("y"), 70000), 0)...)
		agent = append(agent, frame(opText, true, true, []byte(`{"id":4}`), 0)...)
		agent = append(agent, frame(opText, true, true, nil, 0)...)
		feedAll(t, fa, agent, step)
		feedAll(t, fc, frame(opText, true, false, []byte(`{"id":1,"result":{}}`), 0), step)
		want := []string{`{"id":1}`, `{"id":2,"x":3}`, `{"id":4}`, ``}
		if strings.Join(ga.msgs, "|") != strings.Join(want, "|") {
			t.Errorf("step %d: agent's %q", step, ga.msgs)
		}
		if ga.heads != 1 || ga.data != 6 || ga.off != 0 {
			t.Errorf("step %d: heads %d data %d off %d", step, ga.heads, ga.data, ga.off)
		}
		if len(gc.msgs) != 1 || gc.msgs[0] != `{"id":1,"result":{}}` {
			t.Errorf("step %d: Chrome's %q", step, gc.msgs)
		}
	}
}

func TestTapStopsReadingWhatItCant(t *testing.T) {
	for name, c := range map[string]struct {
		resp  string
		agent []byte
	}{
		"no 101":                 {"HTTP/1.1 403 Forbidden\r\nContent-Length: 3\r\n\r\nno\n", frame(opText, true, true, []byte(`{"id":1}`), 0)},
		"compressed":             {upgradeResp, frame(opText, true, true, []byte(`{"id":1}`), 0x40)},
		"unmasked from a client": {upgradeResp, frame(opText, true, false, []byte(`{"id":1}`), 0)},
		"a continuation first":   {upgradeResp, frame(opCont, true, true, []byte(`{"id":1}`), 0)},
		"an unknown opcode":      {upgradeResp, frame(0x3, true, true, []byte(`{"id":1}`), 0)},
		"a long ping":            {upgradeResp, frame(opPing, true, true, bytes.Repeat([]byte("p"), 126), 0)},
		"a length past 2^63":     {upgradeResp, []byte{0x81, 0xFF, 0x80, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4}},
		"garbage":                {upgradeResp, []byte("\x00\x01\x02 not a frame at all")},
	} {
		fa, fc, ga, _ := newTaps(1 << 10)
		feedAll(t, fa, []byte(upgradeReq), 0)
		feedAll(t, fc, []byte(c.resp), 0)
		feedAll(t, fa, c.agent, 0)
		feedAll(t, fa, frame(opText, true, true, []byte(`{"id":2}`), 0), 0)
		if len(ga.msgs) != 0 || fa.state != tapOff {
			t.Errorf("%s: read %q", name, ga.msgs)
		}
		if ga.off == 0 {
			t.Errorf("%s: what passed after isn't counted", name)
		}
	}
	// plain HTTP requests (with a body) are heads, one after another
	fa, _, ga, _ := newTaps(1 << 10)
	feedAll(t, fa, []byte("PUT /json/new?about:blank HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nbodyGET /json/version HTTP/1.1\r\nHost: x\r\n\r\n"), 2)
	if ga.heads != 2 || fa.state != tapHead {
		t.Errorf("heads %d", ga.heads)
	}
	// a head past its bound
	fa, _, _, _ = newTaps(1 << 10)
	feedAll(t, fa, []byte("GET / HTTP/1.1\r\nX: "+strings.Repeat("a", tapHeadMax)+"\r\n\r\n"), 0)
	if fa.state != tapOff {
		t.Error("an endless head is read on")
	}
}

// Whatever comes, the relay passes it as it is and the reading never fails.
func FuzzTap(f *testing.F) {
	f.Add([]byte(upgradeReq), []byte(upgradeResp), frame(opText, true, true, []byte(`{"id":1,"method":"Input.insertText"}`), 0), 5)
	f.Add([]byte("GET /json HTTP/1.1\r\n\r\n"), []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n[]"), []byte{0x81}, 1)
	f.Fuzz(func(t *testing.T, req, resp, agent []byte, step int) {
		if step < 1 || step > 64 {
			step = 1
		}
		fa, fc, ga, gc := newTaps(256)
		feedAll(t, fa, req, step)
		feedAll(t, fc, resp, step)
		feedAll(t, fa, agent, step)
		feedAll(t, fc, agent, step)
		// (feed recovers from a panic so that the relay goes on: one is a bug all the same)
		if fa.panicked || fc.panicked {
			t.Fatal("the reading panicked")
		}
		for _, m := range append(ga.msgs, gc.msgs...) {
			if len(m) > 256 {
				t.Fatalf("a message of %d bytes past the bound", len(m))
			}
		}
		if len(fa.msg) > 256 || len(fc.msg) > 256 || len(fa.head) > tapHeadMax+64 || len(fc.head) > tapHeadMax+64 {
			t.Fatal("more kept than the bounds")
		}
	})
}

// A client that sends its first frames along with its request is read like any other: no
// connection goes unread for the order its bytes came in.
func TestTapReadsFramesSentWithTheRequest(t *testing.T) {
	for _, step := range []int{0, 1, 5} {
		fa, fc, ga, _ := newTaps(64)
		b := append([]byte(upgradeReq), frame(opPing, true, true, nil, 0)...)
		b = append(b, frame(opText, true, true, []byte(`{"id":1}`), 0)...)
		feedAll(t, fa, b, step)
		feedAll(t, fc, []byte(upgradeResp), step)
		feedAll(t, fa, frame(opText, true, true, []byte(`{"id":2}`), 0), step)
		if strings.Join(ga.msgs, "|") != `{"id":1}|{"id":2}` || ga.off != 0 {
			t.Errorf("step %d: read %q, off %d", step, ga.msgs, ga.off)
		}
	}
}

// A message too large is told (the log says what it couldn't read).
func TestTapTellsWhatItSkips(t *testing.T) {
	fa, fc, ga, _ := newTaps(16)
	skipped := 0
	fa.onSkip = func() { skipped++ }
	feedAll(t, fa, []byte(upgradeReq), 0)
	feedAll(t, fc, []byte(upgradeResp), 0)
	feedAll(t, fa, frame(opText, false, true, []byte(`0123456789`), 0), 3)
	feedAll(t, fa, frame(opCont, true, true, []byte(`0123456789`), 0), 3)
	feedAll(t, fa, frame(opText, true, true, []byte(`{"id":1}`), 0), 3)
	if skipped != 1 || strings.Join(ga.msgs, "|") != `{"id":1}` {
		t.Errorf("skipped %d, read %q", skipped, ga.msgs)
	}
}

// The launcher's side writes the agent's request on without its offer of compression
// (Playwright offers permessage-deflate: a compressed frame can't be read, and under a user in
// control it would end the connection), the rest of the head and what follows as they came,
// however the bytes arrive.
func TestGatedTapDropsTheOfferOfCompression(t *testing.T) {
	req := "GET /devtools/browser/B1 HTTP/1.1\r\nHost: 127.0.0.1:9222\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"sec-websocket-extensions: permessage-deflate;\r\n client_max_window_bits\r\nSec-WebSocket-Key: x\r\nSec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Extensions: x-webkit-deflate-frame\r\n\r\n"
	want := "GET /devtools/browser/B1 HTTP/1.1\r\nHost: 127.0.0.1:9222\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: x\r\nSec-WebSocket-Version: 13\r\n\r\n"
	msg := frame(opText, true, true, []byte(`{"id":1,"method":"Input.insertText","params":{"text":"a"}}`), 0)
	for _, n := range []int{0, 1, 7, 64} {
		tap, _, got, _ := newTaps(1 << 20)
		tap.up.Store(upYes)
		var out bytes.Buffer
		b := append([]byte(req), msg...)
		if n <= 0 {
			n = len(b)
		}
		r, w := io.Pipe()
		go func() {
			for len(b) > 0 {
				k := min(n, len(b))
				_, _ = w.Write(b[:k])
				b = b[k:]
			}
			w.Close()
		}()
		gatedCopy(&out, r, tap)
		if g := out.String(); g != want+string(msg) {
			t.Fatalf("pieces of %d: written on\n%q\nwant\n%q", n, g, want+string(msg))
		}
		if len(got.msgs) != 1 || got.heads != 1 {
			t.Fatalf("pieces of %d: read %d heads, messages %q", n, got.heads, got.msgs)
		}
	}
	// a head without an offer is written on as it came
	if g := string(withoutOffers([]byte(upgradeReq))); g != upgradeReq {
		t.Fatalf("a head without an offer: %q", g)
	}
}
