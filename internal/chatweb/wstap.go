package chatweb

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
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

	// Take control (control.go): on the agent's side of the launcher's relay the tap writes
	// the bytes on itself (emit, gatedCopy). It holds every message it can read (in one
	// frame or several, at most max bytes) until it has all of it; if holdIf then says a user
	// is in control, gate says whether the message goes on (gatePass), is dropped (gateDrop:
	// its answer is the gate's to give) or ends the connection (gateEnd). While a user is in
	// control nothing passes unread: a message too large, a binary one, a request to an
	// address refuseHead names, or a connection the tap can't follow ends the connection
	// (errTapHeld; onEnd is told first) instead of passing as if it were allowed. With no
	// one in control all of that passes as it comes.
	emit       func(p []byte) error
	holdIf     func() bool
	gate       func(p []byte) int
	refuseHead func(head []byte) bool
	onEnd      func()
	holding    bool
	held       []byte
	// headDone: the agent's request head, whole, to write on (emit's agent side holds a head
	// until it has all of it, and writes it without its offer of compression: withoutOffers)
	headDone []byte
	werr     error // emit's error, the reading's panic, or errTapHeld: the copy ends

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
			if t.emit != nil { // (where the bytes stood isn't known: the connection ends)
				t.werr = errTapPanic
			}
		}
	}()
	for len(p) > 0 && t.state != tapOff && t.werr == nil {
		switch t.state {
		case tapHead:
			hold := t.client && t.emit != nil && t.bodyLeft == 0
			rest := t.feedHead(p)
			if !hold {
				t.out(p[:len(p)-len(rest)])
			} else if h := t.headDone; h != nil {
				t.headDone = nil
				if t.state == tapOff && t.inControl() { // (a head that isn't read, under a user in control: none of it goes)
					t.end()
				} else {
					t.out(h)
				}
			}
			p = rest
		case tapWaitUp:
			if t.up != nil && t.up.Load() == upNo { // (Chrome refused the WebSocket: these aren't frames)
				t.state = tapOff
				continue
			}
			t.state = tapFrames
		case tapFrames:
			p = t.feedFrames(p)
		}
	}
	if t.state == tapOff && t.emit != nil && t.werr == nil { // (what isn't read passes as it comes: never under a user in control)
		if t.inControl() {
			t.end()
			return
		}
		if t.holding {
			t.out(t.held)
			t.holding, t.held = false, nil
		}
		t.out(p)
	}
}

var (
	errTapPanic = errors.New("the relay's reading failed")
	// errTapHeld: bytes the tap couldn't read came while a user was in control
	errTapHeld = errors.New("the user is in control of this browser")
)

// The gate's answers (wsTap.gate).
const (
	gatePass = iota
	gateDrop
	gateEnd
)

// heldMax bounds what is held of one message: its payload (max) and its frames' headers.
func (t *wsTap) heldMax() int { return 2*t.max + 64 }

func (t *wsTap) inControl() bool { return t.holdIf != nil && t.holdIf() }

// end ends the connection: nothing more is written on (what was held is dropped).
func (t *wsTap) end() {
	if t.werr != nil {
		return
	}
	t.werr = errTapHeld
	t.holding, t.held = false, nil
	if t.onEnd != nil {
		t.onEnd()
	}
}

// out writes bytes on (emit's tap only).
func (t *wsTap) out(p []byte) {
	if t.emit != nil && t.werr == nil && len(p) > 0 {
		t.werr = t.emit(p)
	}
}

// boundary: the bytes passed so far end between two messages' frames (a frame of the tap's
// own may go now).
func (t *wsTap) boundary() bool {
	return t.state == tapFrames && !t.inPayload && len(t.hdr) == 0 && !t.inMsg
}

func (t *wsTap) feedHead(p []byte) []byte {
	if t.bodyLeft > 0 {
		n := min(int64(len(p)), t.bodyLeft)
		t.bodyLeft -= n
		return p[n:]
	}
	holds := t.client && t.emit != nil // (feed writes the head on, once it is whole)
	old := len(t.head)
	t.head = append(t.head, p...)
	from := max(old-3, 0)
	i := bytes.Index(t.head[from:], []byte("\r\n\r\n"))
	if i < 0 {
		if len(t.head) > tapHeadMax {
			if holds {
				t.headDone = t.head // (not read: what was held goes as it came, never under a user in control)
			}
			t.state, t.head = tapOff, nil
		}
		return nil
	}
	end := from + i + 4
	head := t.head[:end]
	rest := p[end-old:]
	t.head = nil
	if end > tapHeadMax {
		if holds {
			t.headDone = head
		}
		t.state = tapOff
		return rest // (what follows it passes as it comes, after it)
	}
	if holds {
		t.headDone = withoutOffers(head)
	}
	if t.onHead != nil {
		t.onHead(head)
	}
	if t.client {
		if t.emit != nil && t.refuseHead != nil && t.inControl() && t.refuseHead(head) {
			t.end() // (none of the head went: it was held)
			return nil
		}
		req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(head)))
		if err != nil || req.TransferEncoding != nil {
			t.state = tapOff
			return rest // (not read from here: the head, then what follows it as it comes)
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

// withoutOffers is a request head without its Sec-WebSocket-Extensions lines. A client that
// offers compression (Playwright's: permessage-deflate for every message past 10 KB) would
// get it from Chrome, and a compressed frame can't be read: the log would stop at its first
// large message, and under a user in control the connection would end at the agent's next
// command (nothing passes unread) instead of the command being refused. Without the offer
// Chrome agrees to none, and every frame both ways is plain.
//
// It is a convenience, not the rule: a client that gets an offer past it (or a Chrome that
// compresses unasked) sends frames with reserved bits, which startFrame doesn't read, and what
// isn't read ends the connection under a user in control. Lines are taken as Chrome's server
// takes them (a bare line feed ends one too), so an offer isn't hidden behind another header.
func withoutOffers(head []byte) []byte {
	lines := bytes.SplitAfter(head, []byte("\n"))
	out := make([]byte, 0, len(head))
	drop := false
	for i, l := range lines {
		folded := i > 0 && len(l) > 0 && (l[0] == ' ' || l[0] == '\t') // (a header's value carried on)
		name, _, ok := bytes.Cut(l, []byte(":"))
		if i > 0 && ok && strings.EqualFold(string(bytes.TrimSpace(name)), "Sec-WebSocket-Extensions") {
			drop = true
		} else if !folded {
			drop = false
		}
		if !drop {
			out = append(out, l...)
		}
	}
	return out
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
		if !ok { // (not read from here: the header passes with the rest, after what is held)
			rest := append(append([]byte(nil), t.hdr...), p...)
			t.hdr = t.hdr[:0]
			t.state = tapOff
			return rest
		}
		if t.emit != nil {
			t.emitHeader()
		}
		t.hdr = t.hdr[:0]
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
	switch {
	case t.emit == nil:
	case t.holding && t.data():
		t.held = append(t.held, p[:n]...)
	case t.data() && t.inControl(): // (a message that isn't read, under a user in control)
		t.end()
	default:
		t.out(p[:n])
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

// emitHeader: a frame's header has been read (emit's tap). A control frame's goes on; a
// message's frames are held while the message can still be read whole, and pass as they come
// once it can't (never under a user in control).
func (t *wsTap) emitHeader() {
	if !t.data() {
		t.out(t.hdr)
		return
	}
	if t.op != opCont && !t.skip {
		t.holding, t.held = true, nil
	}
	if t.holding && !t.skip && uint64(len(t.held))+uint64(len(t.hdr))+t.left <= uint64(t.heldMax()) {
		t.held = append(t.held, t.hdr...)
		return
	}
	if !t.skip { // (too many frames to hold: not read either)
		t.skip, t.msg = true, nil
		if t.onSkip != nil {
			t.onSkip()
		}
	}
	if t.inControl() {
		t.end()
		return
	}
	if t.holding {
		t.out(t.held)
		t.holding, t.held = false, nil
	}
	t.out(t.hdr)
}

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
	dropped := false
	if t.holding {
		if t.inControl() {
			verdict := gateEnd // (a binary message isn't read)
			if t.msgOp == opText && !t.skip && t.gate != nil {
				verdict = t.gate(t.msg)
			}
			switch verdict {
			case gateEnd:
				t.end()
				dropped = true
			case gateDrop:
				dropped = true
			}
		}
		if !dropped {
			t.out(t.held)
		}
		t.holding, t.held = false, nil
	}
	if !t.skip && !dropped && t.onMsg != nil { // (a command refused isn't the agent's doing)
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

// gatedCopy copies src to dst through tap, which writes the bytes on itself (emit): a
// message it holds goes when the gate lets it.
func gatedCopy(dst io.Writer, src io.Reader, tap *wsTap) {
	tap.emit = func(p []byte) error {
		_, err := dst.Write(p)
		return err
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			tap.feed(buf[:n])
			if tap.werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// wsOut is the agent's side of the launcher's relay, Chrome's bytes copied to it: the
// launcher's own frames (a refused command's answer) go between Chrome's messages, never
// inside one.
type wsOut struct {
	mu    sync.Mutex
	w     io.Writer
	tap   *wsTap // Chrome's side's
	queue [][]byte
	err   error
}

// wsOutQueue bounds the frames waiting for a gap between Chrome's.
const wsOutQueue = 64

// copy copies Chrome's side to the agent's, every byte read by the tap first.
func (o *wsOut) copy(src io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			o.mu.Lock()
			o.tap.feed(buf[:n])
			_, werr := o.w.Write(buf[:n])
			if werr == nil && o.tap.boundary() {
				werr = o.flushLocked()
			}
			if o.err == nil {
				o.err = werr
			}
			o.mu.Unlock()
			if werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (o *wsOut) flushLocked() error {
	for len(o.queue) > 0 {
		f := o.queue[0]
		o.queue = o.queue[1:]
		if _, err := o.w.Write(f); err != nil {
			return err
		}
	}
	o.queue = nil
	return nil
}

// send writes one message of the launcher's to the agent (an unmasked frame: Chrome's
// side; a text message, or a close), now if Chrome's bytes are between two messages, else at the next gap. false: it
// can't (the connection's frames can't be followed, or too many wait).
func (o *wsOut) send(op byte, msg []byte) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil || o.tap.state != tapFrames || len(o.queue) >= wsOutQueue {
		return false
	}
	f := unmaskedFrame(op, msg)
	if o.tap.boundary() {
		if _, err := o.w.Write(f); err != nil {
			o.err = err
			return false
		}
		return true
	}
	o.queue = append(o.queue, f)
	return true
}

// unmaskedFrame is one frame as a server sends it (a server's frames aren't masked).
func unmaskedFrame(op byte, p []byte) []byte {
	h := []byte{0x80 | op}
	switch n := len(p); {
	case n < 126:
		h = append(h, byte(n))
	case n <= 0xFFFF:
		h = append(h, 126, byte(n>>8), byte(n))
	default:
		h = append(h, 127)
		h = binary.BigEndian.AppendUint64(h, uint64(n))
	}
	return append(h, p...)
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
