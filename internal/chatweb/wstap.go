package chatweb

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// The reading of a relayed debugging connection (browser-sidecar plan §3.2, §3.4): what the
// agent's client sends Chrome and what Chrome answers pass through the launcher (and the
// manager) as bytes, copied as they come and never changed, held back or answered. A wsTap
// beside each direction reads the same bytes as they pass: the HTTP head, then, once Chrome
// has answered the upgrade, WebSocket frames (RFC 6455), and hands each whole message of at
// most max bytes to onMsg. What it can't read (a frame with reserved bits, as a compression
// extension would send, a masking the wrong way, an opcode out of place, a message past max)
// is simply not interpreted: a message too large is skipped to its end (onSkip is told),
// anything else stops the reading of that connection (onOff is told of what passes after).
// The relay is the same either way.
//
// The agent's side doesn't wait for Chrome's yes to read frames: a client that sends its
// first frame along with its request (Chrome reads it once it has answered) is read like any
// other. Only Chrome's no (another answer than 101) keeps frames from being read.

const (
	tapHead   = iota // reading an HTTP head
	tapWaitUp        // the agent asked for a WebSocket: frames once Chrome has said yes
	tapFrames
	tapOff // not read any more

	tapHeadMax = 16 << 10

	// Chrome's answer to the agent's upgrade (wsTap.up)
	upAsked = iota
	upYes
	upNo
)

// wsTap reads one direction of a debugging connection.
type wsTap struct {
	client bool          // the agent's side: its frames are masked, Chrome's aren't
	max    int           // the largest message handed on
	up     *atomic.Int32 // shared by both directions: Chrome's answer to the upgrade (upAsked…)
	// onHead is told of each HTTP head (a request from the agent, an answer from Chrome)
	onHead func(head []byte)
	// onData is told of each data message's start (text or binary: real use, unlike a ping)
	onData func()
	// onMsg is handed each whole message of at most max bytes; p is its own.
	onMsg func(op byte, p []byte)
	// onSkip is told of each data message too large to read
	onSkip func()
	// onOff is told of bytes that pass once the reading has stopped
	onOff func()
	// panicked: the reading stopped on a panic (never expected: the tests look)
	panicked bool

	state     int
	head      []byte
	bodyLeft  int64
	hdr       []byte
	inPayload bool
	left      uint64
	op        byte
	fin       bool
	mask      [4]byte
	masked    bool
	maskPos   uint64
	inMsg     bool
	msgOp     byte
	msg       []byte
	skip      bool
}

// feed reads p, the next bytes of its direction (before they are written on).
func (t *wsTap) feed(p []byte) {
	if len(p) == 0 {
		return
	}
	defer func() { // (bytes passed that weren't read)
		if t.state == tapOff && t.onOff != nil {
			t.onOff()
		}
	}()
	defer func() { // (it reads what anyone sends: whatever happens, the relay goes on)
		if recover() != nil {
			t.state, t.panicked, t.msg, t.head = tapOff, true, nil, nil
		}
	}()
	for len(p) > 0 && t.state != tapOff {
		switch t.state {
		case tapHead:
			p = t.feedHead(p)
		case tapWaitUp:
			if t.up != nil && t.up.Load() == upNo { // (Chrome refused the WebSocket: these aren't frames)
				t.state = tapOff
				return
			}
			t.state = tapFrames
		case tapFrames:
			p = t.feedFrames(p)
		}
	}
}

func (t *wsTap) feedHead(p []byte) []byte {
	if t.bodyLeft > 0 {
		n := min(int64(len(p)), t.bodyLeft)
		t.bodyLeft -= n
		return p[n:]
	}
	old := len(t.head)
	t.head = append(t.head, p...)
	from := max(old-3, 0)
	i := bytes.Index(t.head[from:], []byte("\r\n\r\n"))
	if i < 0 {
		if len(t.head) > tapHeadMax {
			t.state, t.head = tapOff, nil
		}
		return nil
	}
	end := from + i + 4
	if end > tapHeadMax {
		t.state, t.head = tapOff, nil
		return nil
	}
	head := t.head[:end]
	rest := p[end-old:]
	t.head = nil
	if t.onHead != nil {
		t.onHead(head)
	}
	if t.client {
		req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(head)))
		if err != nil || req.TransferEncoding != nil {
			t.state = tapOff
			return nil
		}
		if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			if t.up != nil {
				t.up.Store(upAsked)
			}
			t.state = tapWaitUp
		} else if req.ContentLength > 0 {
			t.bodyLeft = req.ContentLength
		}
		return rest
	}
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(head)), nil)
	if err != nil {
		t.state = tapOff
		return nil
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if t.up != nil {
			t.up.Store(upYes)
		}
		t.state = tapFrames
		return rest
	}
	if t.up != nil {
		t.up.Store(upNo)
	}
	switch {
	case resp.TransferEncoding != nil, resp.ContentLength < 0 && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified:
		t.state = tapOff // (a body to its end, or in chunks: nothing more of interest)
		return nil
	case resp.ContentLength > 0:
		t.bodyLeft = resp.ContentLength
	}
	return rest
}

func (t *wsTap) feedFrames(p []byte) []byte {
	if !t.inPayload { // (a frame's header, which may come in parts)
		for {
			need := 2
			if len(t.hdr) >= 2 {
				switch t.hdr[1] & 0x7F {
				case 126:
					need = 4
				case 127:
					need = 10
				}
				if t.hdr[1]&0x80 != 0 {
					need += 4
				}
			}
			if len(t.hdr) >= need {
				break
			}
			if len(p) == 0 {
				return nil
			}
			take := min(need-len(t.hdr), len(p))
			t.hdr = append(t.hdr, p[:take]...)
			p = p[take:]
		}
		ok := t.startFrame()
		t.hdr = t.hdr[:0]
		if !ok {
			t.state = tapOff
			return nil
		}
		t.inPayload = true
		if t.left == 0 {
			t.inPayload = false
			t.endFrame()
		}
		return p
	}
	n := uint64(len(p))
	if n > t.left {
		n = t.left
	}
	if t.data() && !t.skip {
		at := len(t.msg)
		t.msg = append(t.msg, p[:n]...)
		if t.masked {
			for i := range t.msg[at:] {
				t.msg[at+i] ^= t.mask[(t.maskPos+uint64(i))%4]
			}
		}
	}
	t.maskPos += n
	t.left -= n
	if t.left == 0 {
		t.inPayload = false
		t.endFrame()
	}
	return p[n:]
}

func (t *wsTap) data() bool { return t.op == opText || t.op == opBin || t.op == opCont }

// startFrame reads a whole header (false: not one to read).
func (t *wsTap) startFrame() bool {
	h := t.hdr
	t.fin, t.op = h[0]&0x80 != 0, h[0]&0x0F
	if h[0]&0x70 != 0 { // (reserved bits: an extension's frame, compressed say)
		return false
	}
	if t.masked = h[1]&0x80 != 0; t.masked != t.client {
		return false
	}
	n := uint64(h[1] & 0x7F)
	i := 2
	switch n {
	case 126:
		n = uint64(binary.BigEndian.Uint16(h[2:4]))
		i = 4
	case 127:
		n = binary.BigEndian.Uint64(h[2:10])
		i = 10
		if n>>63 != 0 {
			return false
		}
	}
	if t.masked {
		copy(t.mask[:], h[i:i+4])
	}
	t.left, t.maskPos = n, 0
	switch t.op {
	case opText, opBin:
		if t.inMsg {
			return false
		}
		t.inMsg, t.msgOp, t.msg, t.skip = true, t.op, nil, false
		if t.onData != nil {
			t.onData()
		}
	case opCont:
		if !t.inMsg {
			return false
		}
	case opClose, opPing, opPong:
		if n > 125 || !t.fin {
			return false
		}
		return true
	default:
		return false
	}
	if !t.skip && uint64(len(t.msg))+n > uint64(t.max) {
		t.skip, t.msg = true, nil // (too large to read: passed over to its end)
		if t.onSkip != nil {
			t.onSkip()
		}
	}
	return true
}

// endFrame: the frame's payload has all passed.
func (t *wsTap) endFrame() {
	if !t.data() || !t.fin {
		return
	}
	t.inMsg = false
	if !t.skip && t.onMsg != nil {
		m := t.msg
		t.msg = nil
		t.onMsg(t.msgOp, m)
	}
	t.msg, t.skip = nil, false
}

// tapCopy copies src to dst, every byte read by tap first.
func tapCopy(dst io.Writer, src io.Reader, tap *wsTap) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			tap.feed(buf[:n])
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// every limits a function to once per interval (use, which is told of every message).
type every struct {
	last atomic.Int64
	d    time.Duration
}

func (e *every) do(f func()) {
	now := time.Now().UnixNano()
	if l := e.last.Load(); now-l >= int64(e.d) && e.last.CompareAndSwap(l, now) {
		f()
	}
}
