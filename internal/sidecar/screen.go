package sidecar

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"
)

// The live screen's stream, launcher side, for every sidecar kind (an Android device's
// polled screen, a browser's page): one capture serves every viewer; each viewer has a
// one-frame slot (newest wins), so a slow one skips frames and never falls behind; nothing is
// captured without a viewer. The capture itself is the kind's (Hub's capture func).
//
// Records (the wire the apps read, client-contract.md "The live screen"): one type byte, a
// 4-byte big-endian length, the payload. M: JSON meta; F: 8 bytes of time (ms) then a JPEG;
// K: empty keep-alive; E: JSON {reason, by}, the last.

const (
	RecMeta  = 'M'
	RecFrame = 'F'
	RecKeep  = 'K'
	RecEnd   = 'E'

	// KeepEvery: a keep-alive after this long without a record.
	KeepEvery = 5 * time.Second
	// MaxViewers per sidecar (the control plane enforces it for apps).
	MaxViewers = 4
	// CapBits: a stream's frames stay under this many bits a second (Bucket).
	CapBits = 4_000_000
)

// ScreenType is the screen stream's content type.
const ScreenType = "application/vnd.switchboard.screen"

// ScreenEnd is the E record.
type ScreenEnd struct {
	Reason string `json:"reason"`
	By     string `json:"by,omitempty"`
}

// StreamCutEnd is the end record's payload for a stream cut before its own end record.
var StreamCutEnd = []byte(`{"reason":"the screen's stream was cut","by":"error"}`)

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

// Record is one record's bytes.
func Record(typ byte, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:], uint32(len(payload)))
	copy(b[5:], payload)
	return b
}

// FrameRecord is an F record: the time, then the JPEG.
func FrameRecord(at time.Time, jpeg []byte) []byte {
	p := make([]byte, 8+len(jpeg))
	binary.BigEndian.PutUint64(p, uint64(at.UnixMilli()))
	copy(p[8:], jpeg)
	return Record(RecFrame, p)
}

// Bucket holds a stream under CapBits: a frame goes when there are bits for it (or the bucket
// is full: a frame larger than a second's worth still goes, now and then).
type Bucket struct {
	tokens float64
	last   time.Time
}

// NewBucket is a full bucket (one second's worth).
func NewBucket(now time.Time) *Bucket { return &Bucket{tokens: CapBits, last: now} }

// Take: a frame of n bytes may go now (its bits are taken).
func (b *Bucket) Take(now time.Time, n int) bool {
	b.tokens = min(float64(CapBits), b.tokens+now.Sub(b.last).Seconds()*CapBits)
	b.last = now
	if bits := float64(n * 8); b.tokens >= bits || b.tokens == float64(CapBits) {
		b.tokens -= bits
		return true
	}
	return false
}

// Hub runs one capture for every viewer of a sidecar's screen.
type Hub struct {
	mu      sync.Mutex
	viewers map[*viewer]struct{}
	cancel  context.CancelFunc
	last    []byte // the last frame record sent (a viewer joining gets it at once)
	gen     int    // the capture's generation (one ending on its own clears only itself)
	ended   *ScreenEnd
	// capture runs while anyone watches (ctx ends when nobody does), offering records
	// through Offer; gen names it for Fail.
	capture func(ctx context.Context, gen int)
	// meta is the M record's payload, told how many watch.
	meta func(viewers int) []byte
}

type viewer struct {
	slot chan []byte // one record (newest wins)
	meta chan []byte // meta records (rare, never dropped while there's room)
}

// NewHub makes a hub: capture is the kind's capture loop, meta its M record.
func NewHub(capture func(ctx context.Context, gen int), meta func(viewers int) []byte) *Hub {
	return &Hub{viewers: map[*viewer]struct{}{}, capture: capture, meta: meta}
}

var errTooMany = &ScreenEnd{Reason: fmt.Sprintf("%d are watching already", MaxViewers), By: "limit"}

// Watch adds a viewer and streams records to w until ctx ends, the sidecar stops or a write
// fails. flush is called after each record.
func (h *Hub) Watch(ctx context.Context, w io.Writer, flush func()) error {
	v := &viewer{slot: make(chan []byte, 1), meta: make(chan []byte, 8)}
	h.mu.Lock()
	if h.ended != nil {
		e := *h.ended
		h.mu.Unlock()
		b, _ := json.Marshal(e)
		return WriteRecord(w, RecEnd, b)
	}
	if len(h.viewers) >= MaxViewers {
		h.mu.Unlock()
		b, _ := json.Marshal(errTooMany)
		return WriteRecord(w, RecEnd, b)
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

	keep := time.NewTicker(KeepEvery)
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
			if f[0] == RecEnd {
				return nil
			}
			keep.Reset(KeepEvery)
		case <-keep.C:
			if err := write([]byte{RecKeep, 0, 0, 0, 0}); err != nil {
				return err
			}
		}
	}
}

func (h *Hub) leave(v *viewer) {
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

// MetaChanged sends every viewer the current meta.
func (h *Hub) MetaChanged() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.metaChangedLocked()
}

func (h *Hub) metaChangedLocked() {
	rec := Record(RecMeta, h.meta(len(h.viewers)))
	for v := range h.viewers {
		select {
		case v.meta <- rec:
		default:
		}
	}
}

// Offer gives every viewer the record, replacing a frame it hasn't taken yet.
func (h *Hub) Offer(rec []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if rec[0] == RecFrame {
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

// Fail ends the viewers' streams with e because the capture gen can't go on (a new viewer
// starts a new one).
func (h *Hub) Fail(gen int, e ScreenEnd) {
	h.mu.Lock()
	if h.cancel != nil && h.gen == gen {
		h.cancel()
		h.cancel, h.last = nil, nil
	}
	h.mu.Unlock()
	b, _ := json.Marshal(e)
	h.Offer(Record(RecEnd, b))
}

// End ends every viewer's stream with the sidecar's reason; later viewers get it at once.
func (h *Hub) End(e ScreenEnd) {
	b, _ := json.Marshal(e)
	h.mu.Lock()
	h.ended = &e
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
	h.mu.Unlock()
	h.Offer(Record(RecEnd, b))
}
