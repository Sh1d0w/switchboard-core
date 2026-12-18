package sidecar

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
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
// draw as plain text. Addresses keep to the launcher's rules here too (ViewerURL): a machine
// that didn't follow them still can't show a query's values.

const (
	BrowserURLMax  = 300
	BrowserTextMax = 200
	// BrowserAddrMax: an address longer than this is shown as its scheme and host only
	BrowserAddrMax = 4 << 10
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
	// Dialog: a JavaScript dialog open on the page shown (take control answers it)
	Dialog *BrowserDialog `json:"dialog,omitempty"`
}

// BrowserDialog is a JavaScript dialog open on the page shown.
type BrowserDialog struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// dialogTypes are a dialog's types (another: none said).
var dialogTypes = map[string]bool{"alert": true, "confirm": true, "prompt": true, "beforeunload": true}

// BrowserAction is one line of a browser's action log (an A record).
type BrowserAction struct {
	T    int64  `json:"t"` // ms since the epoch
	Kind string `json:"kind"`
	// By: "user" a viewer in control (the plane writes "you" in that viewer's own stream);
	// absent: the agent
	By   string `json:"by,omitempty"`
	Text string `json:"text,omitempty"`
	X    *int   `json:"x,omitempty"` // a click's, in the frame's pixels
	Y    *int   `json:"y,omitempty"`
	URL  string `json:"url,omitempty"`
	// Lease: the control lease a user's line was done in (the launcher's; the plane reads it
	// and never passes it on)
	Lease string `json:"lease,omitempty"`
}

// BrowserControl is a C record: who is in control (the plane writes it, per viewer).
type BrowserControl struct {
	Held   bool   `json:"held"`
	You    bool   `json:"you"`
	IdleS  int    `json:"idle_s"`
	Reason string `json:"reason,omitempty"`
}

// The A records' kinds the launcher writes (client-contract.md): navigate, click, type, key,
// scroll, script, shot, tab, dialog, download, blocked, more. A kind a newer machine writes
// passes too (the apps show its text); only one that isn't a short lower-case word is dropped.
var browserKindRe = regexp.MustCompile(`^[a-z]{1,16}$`)

// chromeVersionRe: Chrome's version as M says it (digits and dots only; anything else: none).
var chromeVersionRe = regexp.MustCompile(`^[0-9]{1,5}(\.[0-9]{1,6}){0,3}$`)

// screenBys are an E record's `by` (another is dropped).
var screenBys = map[string]bool{"": true, "idle": true, "chat": true, "user": true, "agent": true, "machine": true, "error": true, "limit": true}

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

// ShownOrigin is the scheme and host of an address that is too long, or that Go's parser
// refuses (Chrome keeps a bare "%" in a path, say), as "scheme://host/…": the page's address
// is never shown empty, which a page could use to put its own in the picture. The host is what
// stands before the path, after any user: an address whose path doesn't start within
// BrowserAddrMax has none shown ("": a user cut short would read as a host).
func ShownOrigin(raw string) string {
	scheme, rest, ok := strings.Cut(raw[:min(len(raw), BrowserAddrMax)], "://")
	if !ok {
		return ""
	}
	if i := strings.IndexAny(rest, "/?#\\"); i >= 0 {
		rest = rest[:i]
	} else if len(raw) > BrowserAddrMax {
		return ""
	}
	rest = rest[strings.LastIndex(rest, "@")+1:]
	u, err := url.Parse(scheme + "://" + rest + "/")
	if err != nil || u.Host == "" {
		return ""
	}
	return PlainText(u.Scheme+"://"+u.Host+"/…", BrowserURLMax)
}

var urlSchemeRe = regexp.MustCompile(`^[a-z][a-z0-9+.-]{0,31}$`)

// ViewerURL holds an address a machine sent to the launcher's rules (chatweb's shownURL),
// which the plane can't take on trust: no user or password, no fragment, a query's names
// without their values (/reset?token=…, a value without a name "…"), an address that isn't
// scheme://host/path as its scheme only (data:…, blob:…, view-source:…; about: pages by
// name), one longer than BrowserAddrMax as its scheme and host (ShownOrigin), and plain text
// of at most BrowserURLMax characters. The launcher's own addresses come out as they went in.
func ViewerURL(s string) string {
	if len(s) > BrowserAddrMax {
		return ShownOrigin(s)
	}
	s = PlainText(s, BrowserAddrMax)
	scheme, rest, ok := strings.Cut(s, ":")
	scheme = strings.ToLower(scheme)
	if !ok || !urlSchemeRe.MatchString(scheme) {
		return ""
	}
	if scheme == "about" {
		name, _, _ := strings.Cut(rest, "?")
		name, _, _ = strings.Cut(name, "#")
		return PlainText("about:"+name, BrowserURLMax)
	}
	switch {
	case !strings.HasPrefix(rest, "//"), scheme == "data", scheme == "javascript", scheme == "blob", scheme == "filesystem":
		return scheme + ":…"
	}
	rest = rest[2:]
	end := strings.IndexAny(rest, "/?#\\")
	if end < 0 {
		end = len(rest)
	}
	host := rest[:end]
	host = host[strings.LastIndex(host, "@")+1:]
	tail, _, _ := strings.Cut(rest[end:], "#")
	path, query, hasQuery := strings.Cut(tail, "?")
	out := scheme + "://" + host + path
	if hasQuery {
		var names []string
		for _, kv := range strings.Split(query, "&") {
			k, _, named := strings.Cut(kv, "=")
			switch {
			case kv == "":
			case !named || k == "":
				names = append(names, "…")
			default:
				names = append(names, k+"=…")
			}
		}
		if len(names) > 0 {
			out += "?" + strings.Join(names, "&")
		}
	}
	return PlainText(out, BrowserURLMax)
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
	m.URL, m.Title = ViewerURL(m.URL), PlainText(m.Title, BrowserTextMax)
	if !chromeVersionRe.MatchString(m.Chrome) {
		m.Chrome = ""
	}
	m.Viewer = PlainText(viewer, 64)
	if m.Dialog != nil {
		if !dialogTypes[m.Dialog.Type] {
			m.Dialog = nil
		} else {
			m.Dialog = &BrowserDialog{Type: m.Dialog.Type, Text: PlainText(m.Dialog.Text, BrowserTextMax)}
		}
	}
	b, _ := json.Marshal(m)
	return b, true
}

// SanitizeBrowserAction re-encodes an A record's payload. ok false: not one (or a kind that
// isn't a short lower-case word). mine (nil: none) says whether a user's line was done in a
// lease of this viewer's: its by is "you" then.
func SanitizeBrowserAction(p []byte, mine func(lease string) bool) ([]byte, bool) {
	var a BrowserAction
	if len(p) > browserLineMax || !decodeStrict(p, &a) || !browserKindRe.MatchString(a.Kind) {
		return nil, false
	}
	if a.By != "user" {
		a.By = ""
	} else if mine != nil && a.Lease != "" && mine(a.Lease) {
		a.By = "you"
	}
	a.Lease = ""
	a.Text, a.URL = PlainText(a.Text, BrowserTextMax), ViewerURL(a.URL)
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
	e.Reason = PlainText(e.Reason, 400)
	if !screenBys[e.By] {
		e.By = ""
	}
	b, _ := json.Marshal(e)
	return b
}

// BrowserFilter re-encodes one viewer's stream of a browser's records.
type BrowserFilter struct {
	viewer string
	// Mine (nil: none) says whether a lease was this viewer's (its user lines read "you")
	Mine   func(lease string) bool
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

// SetFilterClockForTests gives a filter its clock (a test's), its bucket filled at now().
func SetFilterClockForTests(f *BrowserFilter, now func() time.Time) { f.now, f.last = now, now() }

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
		b, ok := SanitizeBrowserAction(p, f.Mine)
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
	case RecControl: // (the plane's own: who is in control is known there, not on a machine)
		return nil, false
	case RecKeep:
		flushMore()
		return append(out, Record(RecKeep, nil)), false
	case RecEnd:
		flushMore()
		return append(out, Record(RecEnd, SanitizeScreenEnd(p))), false
	}
	return nil, true
}
