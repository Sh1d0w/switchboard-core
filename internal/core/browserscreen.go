package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The browser's live view (client-contract.md, "The browser's live view"): the device's record
// stream, with the page's frames, M's page fields and the action log's A records (C, take
// control's, reserved). What the launcher writes is the page's words: the plane never passes
// a browser's M, A, C or E on as bytes, it parses each, keeps the known fields, clips every
// string, drops control characters and writes the record again (plan §2.3), and lets at most
// 20 A records a second through per stream, the rest counted in one "…and N more" line.

// ErrBrowserNotRunning: the chat's browser isn't running (409).
var ErrBrowserNotRunning error = resErr{"the browser isn't running", store.ErrConflict}

const (
	recAction  = 'A'
	recControl = 'C'
	// maxActionsPerSec: A records a viewer gets a second (the rest: one "more" line)
	maxActionsPerSec = 20
)

// watchBrowser streams a chat's browser's page to w: from this server's manager or from its
// machine's upload, through the sanitizer either way.
func (e *Engine) watchBrowser(ctx context.Context, r Resource, w ScreenFlusher, started func()) error {
	vid := make([]byte, 8)
	_, _ = rand.Read(vid)
	san := newScreenSanitizer(hex.EncodeToString(vid))
	if r.MachineID == store.LocalMachine {
		if e.webs == nil {
			return ErrScreenUnavailable
		}
		pr, pw := io.Pipe()
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { pw.CloseWithError(e.webs.Screen(cctx, r.ThreadID, pw, func() {})) }()
		defer pr.Close()
		started()
		return san.copy(ctx, pr, w) // (a browser that stopped meanwhile: the stream's end record)
	}
	if !e.machineReady(ctx, r.MachineID) {
		return ErrScreenUnavailable
	}
	sid := make([]byte, 16)
	_, _ = rand.Read(sid)
	id := hex.EncodeToString(sid)
	ch := make(chan screenUpload, 1)
	e.screens.mu.Lock()
	if e.screens.m == nil {
		e.screens.m = map[string]screenWait{}
	}
	e.screens.m[id] = screenWait{thread: r.ThreadID, machine: r.MachineID, ch: ch}
	e.screens.mu.Unlock()
	defer func() {
		e.screens.mu.Lock()
		delete(e.screens.m, id)
		e.screens.mu.Unlock()
	}()
	up, err := e.screenFromMachine(ctx, r, id, ch)
	if err != nil || up.body == nil {
		return err
	}
	var once sync.Once
	finish := func() { once.Do(func() { close(up.done) }) }
	defer finish()
	stop := context.AfterFunc(ctx, finish)
	defer stop()
	started()
	return san.copy(ctx, up.body, w)
}

// screenSanitizer re-encodes one browser stream's records for one viewer.
type screenSanitizer struct {
	viewer   string // this stream's id, in its first M
	sentMeta bool
	winStart time.Time
	inWin    int
	dropped  int
	now      func() time.Time
}

func newScreenSanitizer(viewer string) *screenSanitizer {
	return &screenSanitizer{viewer: viewer, now: time.Now}
}

// copy passes src's records on, re-encoded, until the end record, the source's end or ctx's.
// A record it can't read ends the stream with an end record, as copyRecords does.
func (s *screenSanitizer) copy(ctx context.Context, src io.Reader, w ScreenFlusher) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		typ, p, err := sidecar.ReadRecord(src)
		if ctx.Err() != nil {
			return nil
		}
		var out []byte
		if err == nil {
			out, err = s.record(typ, p)
		}
		if err != nil {
			if werr := sidecar.WriteRecord(w, sidecar.RecEnd, sidecar.StreamCutEnd); werr != nil {
				return werr
			}
			return w.Flush()
		}
		if out != nil {
			if _, err := w.Write(out); err != nil {
				return err
			}
			if err := w.Flush(); err != nil {
				return err
			}
		}
		if typ == sidecar.RecEnd {
			return nil
		}
	}
}

// record is one record re-encoded (nil: dropped, an action past the second's cap).
func (s *screenSanitizer) record(typ byte, p []byte) ([]byte, error) {
	switch typ {
	case sidecar.RecFrame:
		if len(p) < 8 {
			return nil, errors.New("a short frame")
		}
		return sidecar.Record(typ, p), nil
	case sidecar.RecKeep:
		return s.withMore(sidecar.Record(typ, nil)), nil
	case sidecar.RecMeta:
		var m browserMeta
		if json.Unmarshal(p, &m) != nil {
			return nil, errors.New("bad meta")
		}
		m.tidy()
		if !s.sentMeta {
			m.Viewer, s.sentMeta = s.viewer, true
		}
		b, _ := json.Marshal(m)
		return s.withMore(sidecar.Record(typ, b)), nil
	case recAction:
		var a browserAction
		if json.Unmarshal(p, &a) != nil {
			return nil, errors.New("bad action")
		}
		if !a.tidy() {
			return nil, nil
		}
		now := s.now()
		if now.Sub(s.winStart) >= time.Second {
			out := s.more()
			s.winStart, s.inWin = now, 0
			s.inWin++
			b, _ := json.Marshal(a)
			return append(out, sidecar.Record(typ, b)...), nil
		}
		if s.inWin >= maxActionsPerSec {
			s.dropped++
			return nil, nil
		}
		s.inWin++
		b, _ := json.Marshal(a)
		return sidecar.Record(typ, b), nil
	case recControl:
		var c struct {
			Held  bool `json:"held"`
			You   bool `json:"you"`
			IdleS int  `json:"idle_s"`
		}
		if json.Unmarshal(p, &c) != nil {
			return nil, errors.New("bad control")
		}
		c.IdleS = min(max(c.IdleS, 0), 3600)
		b, _ := json.Marshal(c)
		return sidecar.Record(typ, b), nil
	case sidecar.RecEnd:
		var end sidecar.ScreenEnd
		if json.Unmarshal(p, &end) != nil {
			return nil, errors.New("bad end")
		}
		end.Reason = pageText(end.Reason, 300)
		if !slices.Contains(resBys, end.By) {
			end.By = ""
		}
		b, _ := json.Marshal(end)
		return s.withMore(sidecar.Record(typ, b)), nil
	}
	return nil, fmt.Errorf("record %q", typ)
}

// more is the "…and N more" line for the actions past the last second's cap (nil: none).
func (s *screenSanitizer) more() []byte {
	if s.dropped == 0 {
		return nil
	}
	b, _ := json.Marshal(browserAction{T: s.now().UnixMilli(), Kind: "more", Text: fmt.Sprintf("…and %d more", s.dropped)})
	s.dropped = 0
	return sidecar.Record(recAction, b)
}

// withMore puts the pending "more" line before rec.
func (s *screenSanitizer) withMore(rec []byte) []byte {
	if m := s.more(); m != nil {
		return append(m, rec...)
	}
	return rec
}

// browserMeta is an M record of kind browser: the known fields only.
type browserMeta struct {
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	CSSWidth  int    `json:"css_width,omitempty"`
	CSSHeight int    `json:"css_height,omitempty"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	Tabs      int    `json:"tabs"`
	Chrome    string `json:"chrome,omitempty"`
	MaxFPS    int    `json:"max_fps,omitempty"`
	Viewers   int    `json:"viewers"`
	N         int64  `json:"n"`
	Viewer    string `json:"viewer,omitempty"`
}

func (m *browserMeta) tidy() {
	m.Width, m.Height = bound(m.Width, 16384), bound(m.Height, 16384)
	m.CSSWidth, m.CSSHeight = bound(m.CSSWidth, 16384), bound(m.CSSHeight, 16384)
	m.Tabs, m.MaxFPS, m.Viewers = bound(m.Tabs, 1000), bound(m.MaxFPS, 120), bound(m.Viewers, 100)
	m.N = max(m.N, 0)
	m.URL, m.Title = plainURL(m.URL), pageText(m.Title, 200)
	if !chromeVersionOK(m.Chrome) {
		m.Chrome = ""
	}
	m.Viewer = ""
}

// browserAction is an A record: one line of the action log.
type browserAction struct {
	T    int64  `json:"t"`
	Kind string `json:"kind"`
	By   string `json:"by,omitempty"`
	Text string `json:"text,omitempty"`
	X    *int   `json:"x,omitempty"`
	Y    *int   `json:"y,omitempty"`
	URL  string `json:"url,omitempty"`
}

var actionKindRe = regexp.MustCompile(`^[a-z]{1,16}$`)

// tidy bounds an action (false: dropped, a kind that isn't one).
func (a *browserAction) tidy() bool {
	if !actionKindRe.MatchString(a.Kind) {
		return false
	}
	if a.By != "user" {
		a.By = ""
	}
	a.T = max(a.T, 0)
	a.Text, a.URL = pageText(a.Text, 200), plainURL(a.URL)
	for _, v := range []*int{a.X, a.Y} {
		if v != nil {
			*v = bound(*v, 16384)
		}
	}
	return true
}

func bound(n, hi int) int { return min(max(n, 0), hi) }

// pageText is a page's string for people: one line, no control or format characters,
// clipped to n characters.
func pageText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029': // (line and paragraph separators too)
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		s = string(r[:n-1]) + "…"
	}
	return s
}

// plainURL is an address for the log: plain text, 300 characters, without its query values
// and fragment (the launcher strips them; this holds if it didn't).
func plainURL(u string) string {
	u = pageText(u, 2048)
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		rest := u[i:]
		u = u[:i]
		if strings.HasPrefix(rest, "?") {
			u += "?…"
		}
	}
	return pageText(u, 300)
}
