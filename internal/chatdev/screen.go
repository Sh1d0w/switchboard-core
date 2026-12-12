package chatdev

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/fnv"
	"image"
	"image/jpeg"
	"io"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// The live screen, launcher side (design §4, mechanism as measured in spike S5). The
// emulator's streamScreenshot costs the guest a read-back of every rendered frame (+36 % on a
// test run, against a 10 % gate), so the launcher polls getScreenshot instead: at most 5 a
// second while the picture changes, once a second after 3 s without a change, nothing at all
// without a viewer. A frame identical to the last one sent isn't sent. Frames are JPEG,
// quality 70, scaled so the long edge is at most 1280 px; a token bucket holds the stream
// under 4 Mbit/s. One capture serves every viewer; each viewer has a one-frame slot (newest
// wins), so a slow one skips frames and never falls behind.
//
// Records (the wire the apps read, design §4.3): one type byte, a 4-byte big-endian length,
// the payload. M: JSON meta; F: 8 bytes of time (ms) then a JPEG; K: empty keep-alive;
// E: JSON {reason, by}, the last.

const (
	recMeta  = 'M'
	recFrame = 'F'
	recKeep  = 'K'
	recEnd   = 'E'

	maxEdge     = 1280
	jpegQuality = 70
	fastEvery   = 200 * time.Millisecond // 5 a second while changing
	slowEvery   = time.Second            // once still for stillAfter
	stillAfter  = 3 * time.Second
	keepEvery   = 5 * time.Second
	capBits     = 4_000_000 // bits a second
	maxViewers  = 4         // per device (the control plane enforces it for apps)
)

// ScreenMeta is the M record.
type ScreenMeta struct {
	Width        int `json:"width"`
	Height       int `json:"height"`
	Rotation     int `json:"rotation"`
	DeviceWidth  int `json:"device_width"`
	DeviceHeight int `json:"device_height"`
	MaxFPS       int `json:"max_fps"`
	Viewers      int `json:"viewers"`
}

// ScreenEnd is the E record.
type ScreenEnd struct {
	Reason string `json:"reason"`
	By     string `json:"by,omitempty"`
}

// WriteRecord writes one record.
func WriteRecord(w io.Writer, typ byte, payload []byte) error {
	var h [5]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], uint32(len(payload)))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// MaxRecord bounds a record's payload (a frame is far under it).
const MaxRecord = 4 << 20

// ReadRecord reads one record.
func ReadRecord(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > MaxRecord {
		return 0, nil, io.ErrUnexpectedEOF
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, nil, err
	}
	return h[0], b, nil
}

// streamSize is the size frames are asked at: the device's, scaled so the long edge is at
// most maxEdge, even numbers.
func streamSize(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	long := max(w, h)
	if long <= maxEdge {
		return w &^ 1, h &^ 1
	}
	return (w * maxEdge / long) &^ 1, (h * maxEdge / long) &^ 1
}

// encodeJPEG makes a JPEG of an RGBA frame.
func encodeJPEG(f frame) ([]byte, error) {
	img := &image.RGBA{Pix: f.Pix, Stride: f.W * 4, Rect: image.Rect(0, 0, f.W, f.H)}
	for i := 3; i < len(img.Pix); i += 4 { // (opaque: the emulator's alpha isn't meaningful)
		img.Pix[i] = 0xff
	}
	var b bytes.Buffer
	b.Grow(128 << 10)
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Upright frames. The emulator's getScreenshot is the display's buffer in the device's
// natural orientation: an app or a setting that turns the screen (a game in landscape,
// user_rotation) is drawn sideways in it, and the screenshot's own rotation only follows the
// emulator's virtual sensor. The guest's rotation comes from the chat's own adb server (the
// manager asks while someone watches: Config.Rotation, POST /rotation on ctl.sock) and the
// capture turns each frame upright before encoding it.

// rotationRe finds the guest's rotation in `dumpsys window displays`.
var rotationRe = regexp.MustCompile(`mCurrentRotation=ROTATION_(0|90|180|270)\b`)

// ParseRotation reads the guest's display rotation (0, 1, 2, 3 for 0°, 90°, 180°, 270°) from
// what the chat's adb answered; it's the chat's to forge, so anything else is no answer.
func ParseRotation(out string) (int, bool) {
	m := rotationRe.FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	deg, _ := strconv.Atoi(m[1])
	return deg / 90, true
}

// rotateFrame turns a frame drawn for the guest's rotation r upright: Android's ROTATION_90
// lays the picture on its side clockwise in the buffer, so it's turned back counter-clockwise
// (ROTATION_270 the other way, ROTATION_180 upside down). The frame's Rotation is set to r.
func rotateFrame(f frame, r int) frame {
	if r <= 0 || r > 3 || f.W <= 0 || f.H <= 0 || len(f.Pix) != f.W*f.H*4 {
		return f
	}
	w, h := f.W, f.H
	out := frame{W: w, H: h, Rotation: r, Pix: make([]byte, len(f.Pix))}
	if r != 2 {
		out.W, out.H = h, w
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch r {
			case 1: // counter-clockwise
				dx, dy = y, w-1-x
			case 2:
				dx, dy = w-1-x, h-1-y
			case 3: // clockwise
				dx, dy = h-1-y, x
			}
			si, di := (y*w+x)*4, (dy*out.W+dx)*4
			copy(out.Pix[di:di+4], f.Pix[si:si+4])
		}
	}
	return out
}

// adbUse is a device's last adb use (unix ms), less the manager's own rotation questions:
// they go through the device's adb relay like the chat's adb, but watching isn't the chat's
// use (the quiet rule). The manager says when a question starts (begin) and ends (end);
// meanwhile the use reported is the one from before it, and at its end the use since its
// start is taken back when it was no more than a question's own (questionBytes each way
// together: the question is one short shell command and its one line). More than that was the
// chat's (an install, a test run's output, logcat: a question that meets them takes seconds
// and they'd be lost with it, question after question) and stays. A chat's own small use in
// that moment (a tap) is lost with the question. A question not ended within askFor counts as
// over.
type adbUse struct {
	last      atomic.Int64
	moved     atomic.Int64 // bytes relayed since the question began
	mu        sync.Mutex
	askAt     int64 // ms; 0: no question
	askBefore int64
}

const (
	askFor = 10 * time.Second
	// questionBytes: more than a question moves. Its answer is one line (the device's shell
	// filters it, core's rotationCmd): a few hundred bytes of adb packets over a connection
	// the chat's adb server already has, and a connection's opening (banners, the key, its
	// signature) more when the question is what starts that server. Measured on an API 35
	// device (the chat's relay connection, both ways): 481 bytes with the chat's adb server up,
	// 725 when the question started it.
	questionBytes = 8 << 10
)

func (u *adbUse) touch(ms int64) { u.last.Store(ms) }

// used is n bytes relayed at ms.
func (u *adbUse) used(ms int64, n int) {
	u.last.Store(ms)
	u.moved.Add(int64(n))
}

func (u *adbUse) begin(now int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.askAt, u.askBefore = now, u.last.Load()
	u.moved.Store(0)
}

func (u *adbUse) asking(now int64) bool {
	return u.askAt > 0 && now >= u.askAt && now-u.askAt < askFor.Milliseconds()
}

func (u *adbUse) end(now int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.asking(now) && u.moved.Load() <= questionBytes {
		if cur := u.last.Load(); cur >= u.askAt && u.askBefore < cur {
			u.last.CompareAndSwap(cur, u.askBefore)
		}
	}
	u.askAt = 0
}

// reported is the last use as the launcher tells it (status, its idle rule).
func (u *adbUse) reported(now int64) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.asking(now) && u.moved.Load() <= questionBytes {
		return u.askBefore
	}
	return u.last.Load()
}

// shot is what the capture loop reads (the emulator's getScreenshot; tests replace it).
type shot func(ctx context.Context, w, h int) (frame, error)

// screenHub runs one capture for every viewer of the device.
type screenHub struct {
	shot         shot
	devW, devH   int
	mu           sync.Mutex
	viewers      map[*viewer]struct{}
	cancel       context.CancelFunc
	meta         ScreenMeta
	last         []byte // the last frame record sent (a viewer joining gets it at once)
	gen          int    // the capture's generation (one ending on its own clears only itself)
	ended        *ScreenEnd
	now          func() time.Time
	captureCalls int           // (tests: how many shots were taken)
	rot          atomic.Int32  // the guest's display rotation, 0..3 (setRotation)
	rotChanged   chan struct{} // (one waiting: the capture takes the next frame at once)
}

type viewer struct {
	slot   chan []byte // one record (newest wins)
	meta   chan []byte // meta records (rare, never dropped while there's room)
	done   chan struct{}
	closed bool
}

func newScreenHub(s shot, devW, devH int) *screenHub {
	return &screenHub{shot: s, devW: devW, devH: devH, viewers: map[*viewer]struct{}{}, now: time.Now, rotChanged: make(chan struct{}, 1)}
}

// setRotation is the guest's display rotation (0..3; anything else is ignored). A change
// makes the capture send the next frame at once, upright, with its new size in an M record.
func (h *screenHub) setRotation(r int) {
	if r < 0 || r > 3 || h.rot.Swap(int32(r)) == int32(r) {
		return
	}
	select {
	case h.rotChanged <- struct{}{}:
	default:
	}
}

var errTooMany = &ScreenEnd{Reason: "4 are watching already", By: "limit"}

// StreamCutEnd is the end record's payload for a stream cut before its own end record.
var StreamCutEnd = []byte(`{"reason":"the screen's stream was cut","by":"error"}`)

// watch adds a viewer and streams records to w until ctx ends, the device stops or a write
// fails. flush is called after each record.
func (h *screenHub) watch(ctx context.Context, w io.Writer, flush func()) error {
	v := &viewer{slot: make(chan []byte, 1), meta: make(chan []byte, 8), done: make(chan struct{})}
	h.mu.Lock()
	if h.ended != nil {
		e := *h.ended
		h.mu.Unlock()
		b, _ := json.Marshal(e)
		return WriteRecord(w, recEnd, b)
	}
	if len(h.viewers) >= maxViewers {
		h.mu.Unlock()
		b, _ := json.Marshal(errTooMany)
		return WriteRecord(w, recEnd, b)
	}
	h.viewers[v] = struct{}{}
	if h.cancel == nil {
		cctx, cancel := context.WithCancel(context.Background())
		h.gen++
		h.cancel, h.last = cancel, nil
		go h.capture(cctx, h.gen)
	}
	h.metaChangedLocked()
	if h.last != nil { // (a still screen sends nothing new: the newcomer gets what the others see)
		v.slot <- h.last
	}
	h.mu.Unlock()
	defer h.leave(v)

	keep := time.NewTicker(keepEvery)
	defer keep.Stop()
	write := func(rec []byte) error {
		if _, err := w.Write(rec); err != nil {
			return err
		}
		if flush != nil {
			flush()
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case m := <-v.meta:
			if err := write(m); err != nil {
				return err
			}
		case f := <-v.slot:
			for pending := true; pending; { // (a frame's meta goes first: a turned frame after its new size)
				select {
				case m := <-v.meta:
					if err := write(m); err != nil {
						return err
					}
				default:
					pending = false
				}
			}
			if err := write(f); err != nil {
				return err
			}
			if f[0] == recEnd {
				return nil
			}
			keep.Reset(keepEvery)
		case <-keep.C:
			if err := write([]byte{recKeep, 0, 0, 0, 0}); err != nil {
				return err
			}
		}
	}
}

func (h *screenHub) leave(v *viewer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.viewers[v]; !ok {
		return
	}
	delete(h.viewers, v)
	if len(h.viewers) == 0 && h.cancel != nil {
		h.cancel() // (nobody watches: no capture)
		h.cancel, h.last = nil, nil
		return
	}
	h.metaChangedLocked()
}

func record(typ byte, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:], uint32(len(payload)))
	copy(b[5:], payload)
	return b
}

// metaChangedLocked sends every viewer the current meta.
func (h *screenHub) metaChangedLocked() {
	h.meta.Viewers = len(h.viewers)
	h.meta.DeviceWidth, h.meta.DeviceHeight = h.devW, h.devH
	h.meta.MaxFPS = int(time.Second / fastEvery)
	if h.meta.Width == 0 {
		h.meta.Width, h.meta.Height = streamSize(h.devW, h.devH)
	}
	b, _ := json.Marshal(h.meta)
	rec := record(recMeta, b)
	for v := range h.viewers {
		select {
		case v.meta <- rec:
		default:
		}
	}
}

// offer gives every viewer the record, replacing a frame it hasn't taken yet.
func (h *screenHub) offer(rec []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if rec[0] == recFrame {
		h.last = rec
	}
	for v := range h.viewers {
		select {
		case v.slot <- rec:
		default:
			select {
			case <-v.slot:
			default:
			}
			select {
			case v.slot <- rec:
			default:
			}
		}
	}
}

// end ends every viewer's stream with the device's reason; later viewers get it at once.
func (h *screenHub) end(r stopReq) {
	e := ScreenEnd{Reason: r.reason, By: r.by}
	if e.Reason == "" {
		e.Reason = "the device stopped"
	}
	b, _ := json.Marshal(e)
	h.mu.Lock()
	h.ended = &e
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
	h.mu.Unlock()
	h.offer(record(recEnd, b))
}

// capture polls the screen while someone watches.
func (h *screenHub) capture(ctx context.Context, gen int) {
	var lastSum uint64
	lastChange := h.now()
	tokens := float64(capBits) // (the bucket starts full: one second's worth)
	lastFill := h.now()
	sw, sh := streamSize(h.devW, h.devH)
	fails := 0
	for {
		t0 := h.now()
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		f, err := h.shot(sctx, sw, sh)
		cancel()
		h.mu.Lock()
		h.captureCalls++
		h.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if fails++; fails >= 3 { // (the viewers' streams end; a new viewer tries again)
				h.mu.Lock()
				if h.cancel != nil && h.gen == gen {
					h.cancel()
					h.cancel, h.last = nil, nil
				}
				h.mu.Unlock()
				b, _ := json.Marshal(ScreenEnd{Reason: "can't read the device's screen", By: "error"})
				h.offer(record(recEnd, b))
				return
			}
		} else if fails = 0; f.W > 0 {
			if (f.W > f.H) == (h.devW > h.devH) { // (still drawn as the device stands: turned here)
				f = rotateFrame(f, int(h.rot.Load()))
			}
			h.mu.Lock()
			if f.W != h.meta.Width || f.H != h.meta.Height || f.Rotation != h.meta.Rotation {
				h.meta.Width, h.meta.Height, h.meta.Rotation = f.W, f.H, f.Rotation
				h.metaChangedLocked()
			}
			h.mu.Unlock()
			hs := fnv.New64a()
			hs.Write(f.Pix)
			if sum := hs.Sum64(); sum != lastSum {
				lastSum, lastChange = sum, h.now()
				if jp, err := encodeJPEG(f); err == nil {
					now := h.now()
					tokens = min(float64(capBits), tokens+now.Sub(lastFill).Seconds()*capBits)
					lastFill = now
					if bits := float64(len(jp) * 8); tokens >= bits || tokens == float64(capBits) {
						tokens -= bits
						p := make([]byte, 8+len(jp))
						binary.BigEndian.PutUint64(p, uint64(now.UnixMilli()))
						copy(p[8:], jp)
						h.offer(record(recFrame, p))
					} else {
						lastSum = 0 // (over the cap: this picture is sent when there's room)
					}
				}
			}
		}
		every := fastEvery
		if h.now().Sub(lastChange) > stillAfter {
			every = slowEvery
		}
		wait := every - h.now().Sub(t0)
		if wait < 10*time.Millisecond {
			wait = 10 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-h.rotChanged: // (turned: the next frame now, and quickly for a while)
			lastSum, lastChange = 0, h.now()
		}
	}
}
