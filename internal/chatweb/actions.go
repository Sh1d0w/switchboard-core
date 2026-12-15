package chatweb

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The action log (browser-sidecar plan §3.4): what the agent did in its browser, for the
// people watching it, one line at a time. The lines come from the agent's CDP traffic as the
// launcher reads it (agent.go) and from Chrome's own events; a click's and a field's label
// from the launcher's own look at the page afterwards (view.go). A line never holds what was
// typed (a count at most, none for a password field or a field the launcher couldn't name),
// a script's source, or an address's query values.
//
// The labels, titles, dialog texts and file names are the page's words: they go to viewers
// only, through the live screen's A records, and nowhere else (no state, no status, no note,
// no model). Lines keep the order the actions came in, a line waiting for its label holding
// the ones after it (at most labelWait); runs of the same thing (keys typed into one field,
// scripts, scrolls, screenshots) are one line.

const (
	labelWait  = 1500 * time.Millisecond // a line waits this long for its label at most
	quietClose = 1200 * time.Millisecond // a run ends after this long without more of it
	runMax     = 8 * time.Second         // and is said after this long at the latest
	logTick    = 250 * time.Millisecond
	labelMax   = 40
	linesMax   = 256 // lines waiting to be said (past them none waits for its label or its run)
)

// logLine is one line of the log, said when ready.
type logLine struct {
	a       sidecar.BrowserAction
	key     string // a run's ("": none): lines of one key in a row are one
	count   int    // in the run
	ready   bool   // its label is there (or won't come)
	open    bool   // the run may still grow
	started time.Time
	lastAt  time.Time
	// render makes the line's text from its count and label (nil: a.Text as it is)
	render func(l *logLine) string
	label  *fieldLabel
	// user: a line of the user's in control (typing: no count); paste: what it typed was a paste
	user, paste bool
	// a typing run's looks at its field (one at a time, again while the run grows: a page may
	// move the focus): looking, those under way (the line waits for them, labelWait each);
	// again, one asked for while one was under way; pw, a look saw a password field, or input
	// into one since the run began; blind, a look saw nothing. Either: no count.
	looking int
	lookAt  time.Time
	again   bool
	pw      bool
	blind   bool
}

// fieldLabel is what the launcher found at a click's point or in the focused field.
type fieldLabel struct {
	Name     string `json:"name"` // its accessible name or text, clipped
	Tag      string `json:"tag"`
	ID       string `json:"id"`
	Field    string `json:"field"` // a field's name attribute
	Password bool   `json:"password"`
	Select   bool   `json:"select"` // a <select>: its list is open
	Frame    bool   `json:"frame"`  // inside a frame the launcher didn't look into
	None     bool   `json:"none"`   // no field has the focus
	// the page's password input as the launcher's own listener saw it (jsTrack, a field's
	// look only): PwAgo ms since a password field last got input (nil or -1: none since the
	// listener was put there); Fresh, the listener was put there by this look (it knows
	// nothing before it), HasPw, the page has a password field
	PwAgo *int `json:"pw_ago"`
	Fresh bool `json:"fresh"`
	HasPw bool `json:"has_pw"`
}

// passwordIn: the look says the run's keys may have gone to a password field: the focused
// one is, one got input since the run began (elapsed ago; a page that moved the focus on
// after it), or the page has one and nothing is known of its input before this look. (A
// look that knows nothing of the input before it gives no count either way: labelled.)
func (f *fieldLabel) passwordIn(elapsed time.Duration) bool {
	if f == nil {
		return false
	}
	return f.Password || f.PwAgo != nil && *f.PwAgo >= 0 && time.Duration(*f.PwAgo)*time.Millisecond <= elapsed+20*time.Millisecond || f.Fresh && f.HasPw
}

// actionLog orders, coalesces and says the lines.
type actionLog struct {
	out func(payload []byte) // the hub's Log
	now func() time.Time
	// onTick is called at every tick of run (the view's own count of lines held back)
	onTick func()
	outMu  sync.Mutex // one flush at a time: the lines go out in their order
	mu     sync.Mutex
	lines  []*logLine
}

func newActionLog(out func([]byte)) *actionLog {
	return &actionLog{out: out, now: time.Now}
}

// add appends a line (ready: it needs no label). A line whose key is the open run's at the
// end joins it instead (n more of it) and add returns nil.
func (g *actionLog) add(l *logLine, n int) *logLine {
	g.mu.Lock()
	now := g.now()
	if l.key != "" && len(g.lines) > 0 {
		if last := g.lines[len(g.lines)-1]; last.open && last.key == l.key && now.Sub(last.started) < runMax {
			last.count += n
			last.lastAt = now
			g.mu.Unlock()
			return nil
		}
	}
	full := len(g.lines) >= linesMax
	for _, x := range g.lines { // (another kind of line ends every run)
		x.open = false
		x.ready = x.ready || full
	}
	l.count, l.started, l.lastAt = n, now, now
	l.open = l.key != ""
	if l.a.T == 0 {
		l.a.T = now.UnixMilli()
	}
	g.lines = append(g.lines, l)
	g.mu.Unlock()
	g.flush()
	return l
}

// looking: a look at the line's field starts.
func (g *actionLog) looking(l *logLine) {
	g.mu.Lock()
	l.looking++
	l.lookAt = g.now()
	g.mu.Unlock()
}

// relook: a typing run grew; true when a look at its field may start now (none under way:
// otherwise the one under way is followed by another, again).
func (g *actionLog) relook(l *logLine) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !l.open {
		return false
	}
	if l.looking > 0 {
		l.again = true
		return false
	}
	return true
}

// takeAgain: a look ended, and the run asked for another meanwhile.
func (g *actionLog) takeAgain(l *logLine) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	again := l.again && l.open
	l.again = false
	return again
}

// labelled gives a line what a look found (nil: nothing) and says what can be said. The
// first look's label names the field; any look that saw a password, or saw nothing, holds
// for the whole run.
func (g *actionLog) labelled(l *logLine, f *fieldLabel) {
	g.mu.Lock()
	if !l.ready || l.label == nil && !l.blind {
		l.label = f
	}
	l.pw = l.pw || f.passwordIn(g.now().Sub(l.started))
	// (a look whose listener was only just put on the page knows nothing of the keys before
	// it: a password field in a frame, a shadow root or gone already may have had them)
	l.blind = l.blind || f == nil || f.Frame || f.None || f.Fresh
	l.looking = max(l.looking-1, 0)
	l.ready = true
	g.mu.Unlock()
	g.flush()
}

// tick ends quiet runs and lines that waited too long for their label.
func (g *actionLog) tick() {
	g.mu.Lock()
	now := g.now()
	for _, l := range g.lines {
		if l.open && (now.Sub(l.lastAt) >= quietClose || now.Sub(l.started) >= runMax) {
			l.open = false
		}
		if !l.ready && now.Sub(l.started) >= labelWait {
			l.ready = true
		}
		if l.looking > 0 && now.Sub(l.lookAt) >= labelWait { // (a look that doesn't end: nothing seen)
			l.looking, l.blind, l.ready = 0, true, true
		}
	}
	g.mu.Unlock()
	g.flush()
}

// flush says the lines at the head that are done.
func (g *actionLog) flush() {
	g.outMu.Lock()
	defer g.outMu.Unlock()
	g.mu.Lock()
	var out [][]byte
	for len(g.lines) > 0 {
		l := g.lines[0]
		if !l.ready || l.open || l.looking > 0 {
			break
		}
		g.lines = g.lines[1:]
		if l.render != nil {
			l.a.Text = l.render(l)
		}
		if l.a.Text == "" && l.a.URL == "" {
			continue
		}
		l.a.Text = sidecar.PlainText(l.a.Text, sidecar.BrowserTextMax)
		b, _ := json.Marshal(l.a)
		out = append(out, b)
	}
	g.mu.Unlock()
	for _, b := range out {
		g.out(b)
	}
}

// run ticks the log until stop is closed.
func (g *actionLog) run(stop <-chan struct{}) {
	t := time.NewTicker(logTick)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			g.tick()
			if g.onTick != nil {
				g.onTick()
			}
		}
	}
}

// ---------- the lines' words ----------

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// named is how a line names what was clicked: its name in quotes, else its tag and #id.
func (f *fieldLabel) named() string {
	if f == nil {
		return ""
	}
	if n := sidecar.PlainText(f.Name, labelMax); n != "" {
		return "'" + n + "'"
	}
	tag := sidecar.PlainText(f.Tag, 16)
	if id := sidecar.PlainText(f.ID, labelMax); id != "" {
		return tag + "#" + id
	}
	switch tag {
	case "a":
		return "a link"
	case "", "html", "body":
		return ""
	}
	return "a " + tag
}

// fieldNamed is how a typing line names its field ("": it can't).
func (f *fieldLabel) fieldNamed() string {
	if f == nil || f.Frame {
		return ""
	}
	if n := sidecar.PlainText(f.Name, labelMax); n != "" {
		return "'" + n + "'"
	}
	if id := sidecar.PlainText(f.ID, labelMax); id != "" {
		return "#" + id
	}
	if n := sidecar.PlainText(f.Field, labelMax); n != "" {
		return "the field " + n
	}
	return ""
}

func clickText(verb string) func(*logLine) string {
	return func(l *logLine) string {
		if n := l.label.named(); n != "" {
			return verb + " " + n
		}
		return verb
	}
}

// typeText: "typed 12 characters into #email"; a field that is or was a password one in the
// run (any look said so): no count; a field the launcher couldn't look at or name: no count
// either (it may be a password's).
//
// The user's own typing in control never has a count: "typed into #email", "pasted into
// 'Email'".
func typeText(l *logLine) string {
	f := l.label
	verb := "typed"
	if l.paste {
		verb = "pasted"
	}
	switch {
	case l.pw || f != nil && f.Password:
		return verb + " into a password field"
	case l.blind || f == nil || f.Frame || f.None:
		return verb + " into a field"
	}
	n := f.fieldNamed()
	if n == "" {
		n = "a field"
	}
	if l.user {
		return verb + " into " + n
	}
	return "typed " + plural(l.count, "1 character", "characters") + " into " + n
}

func countText(one, many string) func(*logLine) string {
	return func(l *logLine) string { return plural(l.count, one, many) }
}

// keyNames are the keys a line names (anything printable is typing, counted, never named).
var keyNames = map[string]bool{"Enter": true, "Tab": true, "Escape": true, "Backspace": true, "Delete": true,
	"ArrowUp": true, "ArrowDown": true, "ArrowLeft": true, "ArrowRight": true, "Home": true, "End": true,
	"PageUp": true, "PageDown": true, "Insert": true, "F1": true, "F2": true, "F3": true, "F4": true, "F5": true,
	"F6": true, "F7": true, "F8": true, "F9": true, "F10": true, "F11": true, "F12": true}

// CDP's modifier bits.
const (
	modAlt   = 1
	modCtrl  = 2
	modMeta  = 4
	modShift = 8
)

// keyName is a key press's name for its line ("": not one to name: typing, a modifier alone,
// or a key outside the table). A printable key is named only as a shortcut, with Ctrl or Meta
// (Ctrl+A), and then only a letter or digit.
func keyName(key string, mods int) string {
	var name string
	switch {
	case keyNames[key]:
		name = key
	case mods&(modCtrl|modMeta) != 0 && len(key) == 1 && (key[0] >= 'a' && key[0] <= 'z' || key[0] >= 'A' && key[0] <= 'Z' || key[0] >= '0' && key[0] <= '9'):
		name = strings.ToUpper(key)
	default:
		return ""
	}
	var b strings.Builder
	for _, m := range []struct {
		bit  int
		name string
	}{{modCtrl, "Ctrl"}, {modAlt, "Alt"}, {modShift, "Shift"}, {modMeta, "Meta"}} {
		if mods&m.bit != 0 {
			b.WriteString(m.name + "+")
		}
	}
	return b.String() + name
}

func keyText(name string) func(*logLine) string {
	return func(l *logLine) string {
		if l.count > 1 {
			return fmt.Sprintf("pressed %s ×%d", name, l.count)
		}
		return "pressed " + name
	}
}

// shownURL is an address as the log and the address line show it: no user or password, no
// fragment, and the query's names without their values (/reset?token=…): links that carry a
// secret stay out. data:, blob: and javascript: addresses show their scheme only.
func shownURL(raw string) string {
	if len(raw) > addrMax { // (read on the session's own goroutine: a long one isn't taken apart)
		return shownOrigin(raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return shownOrigin(raw)
	}
	switch {
	case u.Scheme == "about":
		return sidecar.PlainText("about:"+strings.SplitN(u.Opaque, "?", 2)[0], sidecar.BrowserURLMax)
	case u.Opaque != "", u.Scheme == "data", u.Scheme == "javascript", u.Scheme == "blob", u.Scheme == "filesystem":
		// (and any other address that isn't scheme://host/path, view-source:https://u:pw@… say)
		return sidecar.PlainText(u.Scheme, 32) + ":…"
	}
	u.User, u.Fragment, u.RawFragment = nil, "", ""
	var names []string
	for _, kv := range strings.Split(u.RawQuery, "&") {
		k, _, named := strings.Cut(kv, "=")
		k, err := url.QueryUnescape(k)
		switch {
		case kv == "":
		case !named || err != nil || k == "": // (?s3cret: a value without a name)
			names = append(names, "…")
		default:
			names = append(names, url.QueryEscape(k)+"=…")
		}
	}
	u.RawQuery, u.ForceQuery = "", false
	s := u.String()
	if len(names) > 0 {
		s += "?" + strings.Join(names, "&")
	}
	return sidecar.PlainText(s, sidecar.BrowserURLMax)
}

// addrMax: an address longer than this is shown as its scheme and host, and its page's title
// not at all.
const addrMax = sidecar.BrowserAddrMax

// shownOrigin is the scheme and host of an address too long, or that Go's parser refuses
// (sidecar.ShownOrigin: the plane holds machines' addresses to the same rule).
func shownOrigin(raw string) string { return sidecar.ShownOrigin(raw) }

// dialogText is a JavaScript dialog's line.
func dialogText(typ, message string) string {
	msg := sidecar.PlainText(message, 150)
	switch typ {
	case "confirm":
		return "the page asked to confirm: " + msg
	case "prompt":
		return "the page asked for an answer: " + msg
	case "beforeunload":
		return "the page asked whether to leave it"
	}
	return "the page said: " + msg
}
