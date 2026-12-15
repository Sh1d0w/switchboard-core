package sidecar

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A browser's records as the control plane passes them to a viewer (browser-sidecar plan
// §2.3; client-contract.md, "The browser's live view"). The launcher is in the browser's unit
// and its log lines are the page's words, so the plane never passes M, A, C or E records on
// as bytes: it parses each, keeps the known fields only, clips every string, drops control
// and direction characters, and writes the record again. A frame goes on only as a JPEG.
// At most BrowserLogRate A records a second on average go to a viewer (a burst of
// BrowserLogBurst, the log a viewer gets when it joins); the rest are counted in one "more"
// line. Strings keep what they say: markup in a title stays its characters, which the apps
// draw as plain text.

const (
	BrowserURLMax  = 300
	BrowserTextMax = 200
	// BrowserLogRate and BrowserLogBurst bound a viewer's A records.
	BrowserLogRate  = 20
	BrowserLogBurst = LogKeep + BrowserLogRate
	// browserMetaMax, browserLineMax: a record larger than this isn't one of the launcher's.
	browserMetaMax = 16 << 10
	browserLineMax = 8 << 10
	browserCoord   = 1 << 15
)

// BrowserMeta is a browser's M record.
type BrowserMeta struct {
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	CSSWidth  int    `json:"css_width"`
	CSSHeight int    `json:"css_height"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	Tabs      int    `json:"tabs"`
	Chrome    string `json:"chrome"`
	MaxFPS    int    `json:"max_fps"`
	Viewers   int    `json:"viewers"`
	// N numbers the picture: it changes whenever the page shown or its size does (take
	// control names it; an event for another N is dropped)
	N      int64  `json:"n"`
	Viewer string `json:"viewer,omitempty"` // added by the plane, in a stream's first M
}

// BrowserAction is one line of a browser's action log (an A record).
type BrowserAction struct {
	T    int64  `json:"t"` // ms since the epoch
	Kind string `json:"kind"`
	By   string `json:"by,omitempty"` // "user": a viewer in control; absent: the agent
	Text string `json:"text,omitempty"`
	X    *int   `json:"x,omitempty"` // a click's, in the frame's pixels
	Y    *int   `json:"y,omitempty"`
	URL  string `json:"url,omitempty"`
}

// BrowserControl is a C record (take control: reserved).
type BrowserControl struct {
	Held  bool `json:"held"`
	You   bool `json:"you"`
	IdleS int  `json:"idle_s"`
}

// browserKinds are the A records' kinds (client-contract.md); another is dropped.
var browserKinds = map[string]bool{"navigate": true, "click": true, "type": true, "key": true, "scroll": true,
	"script": true, "shot": true, "tab": true, "dialog": true, "download": true, "blocked": true, "more": true}

// PlainText is s as a line of plain text, at most max characters: invalid UTF-8, control
// characters (line breaks become spaces), direction overrides and isolates, and other
// format characters (zero-width ones) go; runs of spaces become one. Nothing is escaped:
// "<b>" stays those three characters.
func PlainText(s string, max int) string {
	if max <= 0 {
		return ""
	}
	out := make([]rune, 0, min(len(s), max+1))
	space := false
	for _, r := range strings.ToValidUTF8(s, "") {
		switch {
		case r == '\u2028', r == '\u2029', unicode.IsSpace(r):
			space = len(out) > 0
			continue
		case unicode.IsControl(r), unicode.In(r, unicode.Cf, unicode.Co, unicode.Cs), r == utf8.RuneError:
			continue
		}
		if space {
			out = append(out, ' ')
			space = false
		}
		out = append(out, r)
		if len(out) > max {
			break
		}
	}
	if len(out) > max {
		out = append(out[:max-1], '…')
	}
	return string(out)
}

func clampCoord(p *int) *int {
	if p == nil {
		return nil
	}
	v := min(max(*p, 0), browserCoord)
	return &v
}

func decodeStrict(p []byte, v any) bool {
	d := json.NewDecoder(bytes.NewReader(p))
	return d.Decode(v) == nil
}

// SanitizeBrowserMeta re-encodes an M record's payload (viewer: the stream's id, "" for
// none). ok false: not one.
func SanitizeBrowserMeta(p []byte, viewer string) ([]byte, bool) {
	var m BrowserMeta
	if len(p) > browserMetaMax || !decodeStrict(p, &m) {
		return nil, false
	}
	side := func(v int) int { return min(max(v, 0), browserCoord) }
	m.Width, m.Height, m.CSSWidth, m.CSSHeight = side(m.Width), side(m.Height), side(m.CSSWidth), side(m.CSSHeight)
	m.Tabs, m.MaxFPS, m.Viewers = min(max(m.Tabs, 0), 1<<16), min(max(m.MaxFPS, 0), 60), min(max(m.Viewers, 0), 64)
	m.URL, m.Title, m.Chrome = PlainText(m.URL, BrowserURLMax), PlainText(m.Title, BrowserTextMax), PlainText(m.Chrome, 40)
	m.Viewer = PlainText(viewer, 64)
	b, _ := json.Marshal(m)
	return b, true
}

// SanitizeBrowserAction re-encodes an A record's payload. ok false: not one (or a kind no
// viewer knows).
func SanitizeBrowserAction(p []byte) ([]byte, bool) {
	var a BrowserAction
	if len(p) > browserLineMax || !decodeStrict(p, &a) || !browserKinds[a.Kind] {
		return nil, false
	}
	if a.By != "user" {
		a.By = ""
	}
	a.Text, a.URL = PlainText(a.Text, BrowserTextMax), PlainText(a.URL, BrowserURLMax)
	a.X, a.Y = clampCoord(a.X), clampCoord(a.Y)
	if a.X == nil || a.Y == nil {
		a.X, a.Y = nil, nil
	}
	if a.T < 0 {
		a.T = 0
	}
	b, _ := json.Marshal(a)
	return b, true
}

// SanitizeScreenEnd re-encodes an E record's payload; one that isn't is the stream's cut.
func SanitizeScreenEnd(p []byte) []byte {
	var e ScreenEnd
	if len(p) > browserLineMax || !decodeStrict(p, &e) {
		return StreamCutEnd
	}
	e.Reason, e.By = PlainText(e.Reason, 400), PlainText(e.By, 16)
	b, _ := json.Marshal(e)
	return b
}

// BrowserFilter re-encodes one viewer's stream of a browser's records.
type BrowserFilter struct {
	viewer string
	sent   bool // the first M (with the viewer's id) went
	tokens float64
	last   time.Time
	more   int
	now    func() time.Time
}

// NewBrowserFilter is a viewer's filter; viewer is the stream's id, put in its first M.
func NewBrowserFilter(viewer string) *BrowserFilter {
	return &BrowserFilter{viewer: viewer, tokens: BrowserLogBurst, now: time.Now}
}

// Filter takes one record read from the browser's machine and returns the records to write
// for it (none: dropped). cut: the record isn't one this stream has (the caller ends the
// viewer's stream with StreamCutEnd).
func (f *BrowserFilter) Filter(typ byte, p []byte) (out [][]byte, cut bool) {
	now := f.now()
	f.tokens = min(BrowserLogBurst, f.tokens+now.Sub(f.last).Seconds()*BrowserLogRate)
	f.last = now
	flushMore := func() {
		if f.more > 0 && f.tokens >= 1 {
			b, _ := json.Marshal(BrowserAction{T: now.UnixMilli(), Kind: "more", Text: fmt.Sprintf("…and %d more", f.more)})
			out = append(out, Record(RecAction, b))
			f.tokens--
			f.more = 0
		}
	}
	switch typ {
	case RecMeta:
		viewer := ""
		if !f.sent {
			viewer = f.viewer
		}
		b, ok := SanitizeBrowserMeta(p, viewer)
		if !ok {
			return nil, false // (a meta not understood: dropped, the stream goes on)
		}
		f.sent = true
		return [][]byte{Record(RecMeta, b)}, false
	case RecFrame:
		// (8 bytes of time, then a JPEG: its start of image and nothing else)
		if len(p) < 8+3 || p[8] != 0xFF || p[9] != 0xD8 || p[10] != 0xFF {
			return nil, false
		}
		flushMore()
		return append(out, Record(RecFrame, p)), false
	case RecAction:
		b, ok := SanitizeBrowserAction(p)
		if !ok {
			return nil, false
		}
		if f.tokens < 1 {
			f.more++
			return nil, false
		}
		flushMore()
		if f.tokens < 1 {
			f.more++
			return out, false
		}
		f.tokens--
		return append(out, Record(RecAction, b)), false
	case RecControl:
		var c BrowserControl
		if len(p) > browserLineMax || !decodeStrict(p, &c) {
			return nil, false
		}
		c.IdleS = min(max(c.IdleS, 0), 3600)
		b, _ := json.Marshal(c)
		return [][]byte{Record(RecControl, b)}, false
	case RecKeep:
		flushMore()
		return append(out, Record(RecKeep, nil)), false
	case RecEnd:
		flushMore()
		return append(out, Record(RecEnd, SanitizeScreenEnd(p))), false
	}
	return nil, true
}
