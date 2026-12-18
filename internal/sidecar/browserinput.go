package sidecar

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Take control's input (browser-sidecar plan §13.5; client-contract.md, "Take control"): the
// events an app sends while it is in control of a chat's browser, checked by the control
// plane and again by the launcher beside the browser, with one function (ParseInput): a
// message is done whole or not at all. Both re-encode what they read: no byte of the app's
// goes on as it came. Input is never logged by either: it can hold passwords.

const (
	// RecInput is one input message on the control stream (plane → machine → launcher).
	RecInput = 'I'
	// RecLease is the control stream's first record: the lease's id (the user's log lines
	// carry it, so the plane can tell an app its own).
	RecLease = 'L'

	// InputMsgMax: an app's message, as sent. A text event's 16 KB fits whatever its JSON
	// escapes are (a control character is six bytes, \u0001: 96 KB at most), with its events
	// around it.
	InputMsgMax = 128 << 10
	// InputRecordMax: an I record, a message as the plane wrote it again (escapes can make
	// its text longer than it came: six bytes for one at most, and the events' own members)
	InputRecordMax  = 8 * InputMsgMax
	InputEventsMax  = 64
	InputTextMax    = 16 << 10 // a text event's UTF-8
	InputTextPerMin = 256 << 10
	InputRate       = 60 // messages a second per holder
	InputURLMax     = 4 << 10
	InputAnswerMax  = 4 << 10 // a prompt's answer
	InputWheelMax   = 10000
	inputTouchMax   = 5
	inputTouchIDMax = 31
	// InputIdle: control lapses after this long without input; InputViewerGone: after the
	// holder's stream has been gone this long.
	InputIdle       = 5 * time.Minute
	InputViewerGone = 10 * time.Second
	// inputCoordMax: coordinates past this are clamped (the plane: it doesn't know the
	// frame; the launcher clamps to the frame itself)
	inputCoordMax = browserCoord
)

// CDP's modifier bits, as the events' mods.
const (
	ModAlt   = 1
	ModCtrl  = 2
	ModMeta  = 4
	ModShift = 8
)

// InputEvent is one event, re-encoded (the fields of its type only).
type InputEvent struct {
	Type   string       `json:"type"`
	X      *float64     `json:"x,omitempty"`
	Y      *float64     `json:"y,omitempty"`
	Button string       `json:"button,omitempty"`
	Count  int          `json:"count,omitempty"`
	Mods   int          `json:"mods,omitempty"`
	DX     float64      `json:"dx,omitempty"`
	DY     float64      `json:"dy,omitempty"`
	Down   bool         `json:"down,omitempty"`
	Code   string       `json:"code,omitempty"`
	Key    string       `json:"key,omitempty"`
	Repeat bool         `json:"repeat,omitempty"`
	Text   string       `json:"text,omitempty"`
	Paste  bool         `json:"paste,omitempty"`
	Phase  string       `json:"phase,omitempty"`
	Points []TouchPoint `json:"points,omitempty"`
	To     string       `json:"to,omitempty"`
	URL    string       `json:"url,omitempty"`
	Accept bool         `json:"accept,omitempty"`
}

// TouchPoint is one finger of a touch event.
type TouchPoint struct {
	ID int     `json:"id"`
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
}

// InputMsg is what goes on from the plane: the picture the coordinates belong to (M's n) and
// the events.
type InputMsg struct {
	M      int64        `json:"m"`
	Events []InputEvent `json:"events"`
}

// KeyDef is one row of the key table: Chrome's windowsVirtualKeyCode, the DOM key a named
// key has (""): a character key, whose key the app sends), and a modifier's location.
type KeyDef struct {
	VK       int
	Named    string
	Location int // 1 left, 2 right (modifiers)
	Mod      int // the modifier bit it is
}

// InputKeys is the key table, by the DOM's code (client-contract.md "The keys").
var InputKeys = func() map[string]KeyDef {
	k := map[string]KeyDef{
		"Minus": {VK: 189}, "Equal": {VK: 187}, "BracketLeft": {VK: 219}, "BracketRight": {VK: 221},
		"Backslash": {VK: 220}, "Semicolon": {VK: 186}, "Quote": {VK: 222}, "Backquote": {VK: 192},
		"Comma": {VK: 188}, "Period": {VK: 190}, "Slash": {VK: 191}, "IntlBackslash": {VK: 226}, "Space": {VK: 32},
		"Enter": {VK: 13, Named: "Enter"}, "Tab": {VK: 9, Named: "Tab"}, "Escape": {VK: 27, Named: "Escape"},
		"Backspace": {VK: 8, Named: "Backspace"}, "Delete": {VK: 46, Named: "Delete"}, "Insert": {VK: 45, Named: "Insert"},
		"ArrowUp": {VK: 38, Named: "ArrowUp"}, "ArrowDown": {VK: 40, Named: "ArrowDown"},
		"ArrowLeft": {VK: 37, Named: "ArrowLeft"}, "ArrowRight": {VK: 39, Named: "ArrowRight"},
		"Home": {VK: 36, Named: "Home"}, "End": {VK: 35, Named: "End"}, "PageUp": {VK: 33, Named: "PageUp"}, "PageDown": {VK: 34, Named: "PageDown"},
		"ShiftLeft": {VK: 16, Named: "Shift", Location: 1, Mod: ModShift}, "ShiftRight": {VK: 16, Named: "Shift", Location: 2, Mod: ModShift},
		"ControlLeft": {VK: 17, Named: "Control", Location: 1, Mod: ModCtrl}, "ControlRight": {VK: 17, Named: "Control", Location: 2, Mod: ModCtrl},
		"AltLeft": {VK: 18, Named: "Alt", Location: 1, Mod: ModAlt}, "AltRight": {VK: 18, Named: "Alt", Location: 2, Mod: ModAlt},
		"MetaLeft": {VK: 91, Named: "Meta", Location: 1, Mod: ModMeta}, "MetaRight": {VK: 92, Named: "Meta", Location: 2, Mod: ModMeta},
	}
	for c := 'A'; c <= 'Z'; c++ {
		k["Key"+string(c)] = KeyDef{VK: int(c)}
	}
	for d := '0'; d <= '9'; d++ {
		k["Digit"+string(d)] = KeyDef{VK: int(d)}
	}
	for i := 1; i <= 12; i++ {
		n := "F" + itoa(i)
		k[n] = KeyDef{VK: 111 + i, Named: n}
	}
	return k
}()

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return "1" + string(rune('0'+i-10))
}

// ErrInput is every refusal of an input message's contents (one text: nothing of the
// message is said back, it may hold a password).
var ErrInput = errors.New("not an input message Switchboard can send")

// rawEvent reads an event's members (case as JSON reads them; the re-encoding is exact).
type rawEvent struct {
	Type   string           `json:"type"`
	X      *float64         `json:"x"`
	Y      *float64         `json:"y"`
	Button string           `json:"button"`
	Count  *int             `json:"count"`
	Mods   int              `json:"mods"`
	DX     float64          `json:"dx"`
	DY     float64          `json:"dy"`
	Down   *bool            `json:"down"`
	Code   string           `json:"code"`
	Key    string           `json:"key"`
	Repeat bool             `json:"repeat"`
	Text   *string          `json:"text"`
	Paste  bool             `json:"paste"`
	Phase  string           `json:"phase"`
	Points []map[string]any `json:"points"`
	To     string           `json:"to"`
	URL    string           `json:"url"`
	Accept *bool            `json:"accept"`
}

// ParseInput reads a message's events and returns them checked and bounded (coordinates
// clamped to 0..32768), with the UTF-8 bytes of text they carry; ErrInput: refused whole.
func ParseInput(events json.RawMessage) ([]InputEvent, int, error) {
	var raw []json.RawMessage
	if len(events) == 0 || json.Unmarshal(events, &raw) != nil || len(raw) == 0 || len(raw) > InputEventsMax {
		return nil, 0, ErrInput
	}
	out := make([]InputEvent, 0, len(raw))
	text := 0
	for _, r := range raw {
		var e rawEvent
		d := json.NewDecoder(bytes.NewReader(r))
		if d.Decode(&e) != nil {
			return nil, 0, ErrInput
		}
		ev, n, ok := checkEvent(e)
		if !ok {
			return nil, 0, ErrInput
		}
		text += n
		out = append(out, ev)
	}
	return out, text, nil
}

func coord(p *float64) (*float64, bool) {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return nil, false
	}
	v := min(max(*p, 0), inputCoordMax)
	return &v, true
}

func checkEvent(e rawEvent) (InputEvent, int, bool) {
	if e.Mods < 0 || e.Mods > 15 {
		return InputEvent{}, 0, false
	}
	ev := InputEvent{Type: e.Type, Mods: e.Mods}
	point := func() bool {
		var okx, oky bool
		ev.X, okx = coord(e.X)
		ev.Y, oky = coord(e.Y)
		return okx && oky
	}
	switch e.Type {
	case "move":
		return ev, 0, point()
	case "down", "up":
		if e.Button != "left" && e.Button != "middle" && e.Button != "right" {
			return ev, 0, false
		}
		ev.Button, ev.Count = e.Button, 1
		if e.Count != nil {
			if *e.Count < 1 || *e.Count > 3 {
				return ev, 0, false
			}
			ev.Count = *e.Count
		}
		return ev, 0, point()
	case "wheel":
		if math.IsNaN(e.DX) || math.IsNaN(e.DY) {
			return ev, 0, false
		}
		ev.DX, ev.DY = min(max(e.DX, -InputWheelMax), InputWheelMax), min(max(e.DY, -InputWheelMax), InputWheelMax)
		return ev, 0, point()
	case "key":
		def, ok := InputKeys[e.Code]
		if !ok || e.Down == nil {
			return ev, 0, false
		}
		ev.Code, ev.Down, ev.Repeat = e.Code, *e.Down, e.Repeat && *e.Down
		if def.Named != "" {
			ev.Key = def.Named
			return ev, 0, true
		}
		k := e.Key
		if e.Code == "Space" && k == "" {
			k = " "
		}
		if r, size := utf8.DecodeRuneInString(k); size == 0 || size != len(k) || r == utf8.RuneError || !unicode.IsPrint(r) && r != ' ' {
			return ev, 0, false
		}
		ev.Key = k
		return ev, len(k), true
	case "text":
		if e.Text == nil || *e.Text == "" || len(*e.Text) > InputTextMax || !utf8.ValidString(*e.Text) || strings.ContainsRune(*e.Text, 0) {
			return ev, 0, false
		}
		ev.Mods, ev.Text, ev.Paste = 0, *e.Text, e.Paste
		return ev, len(ev.Text), true
	case "touch":
		ev.Mods = 0
		switch e.Phase {
		case "start", "move":
			if len(e.Points) < 1 || len(e.Points) > inputTouchMax {
				return ev, 0, false
			}
		case "end", "cancel":
			if len(e.Points) > inputTouchMax {
				return ev, 0, false
			}
		default:
			return ev, 0, false
		}
		ev.Phase = e.Phase
		seen := map[int]bool{}
		for _, p := range e.Points {
			id, okID := p["id"].(float64)
			x, okX := p["x"].(float64)
			y, okY := p["y"].(float64)
			if !okID || !okX || !okY || id != math.Trunc(id) || id < 0 || id > inputTouchIDMax || seen[int(id)] {
				return ev, 0, false
			}
			seen[int(id)] = true
			cx, okX := coord(&x)
			cy, okY := coord(&y)
			if !okX || !okY {
				return ev, 0, false
			}
			ev.Points = append(ev.Points, TouchPoint{ID: int(id), X: *cx, Y: *cy})
		}
		if e.Phase == "end" || e.Phase == "cancel" {
			ev.Points = nil
		}
		return ev, 0, true
	case "nav":
		ev.Mods = 0
		if e.To != "back" && e.To != "forward" && e.To != "reload" {
			return ev, 0, false
		}
		ev.To = e.To
		return ev, 0, true
	case "go":
		ev.Mods = 0
		u, ok := InputURL(e.URL)
		if !ok {
			return ev, 0, false
		}
		ev.URL = u
		return ev, 0, true
	case "dialog":
		ev.Mods = 0
		if e.Accept == nil {
			return ev, 0, false
		}
		ev.Accept = *e.Accept
		if e.Text != nil {
			if len(*e.Text) > InputAnswerMax || !utf8.ValidString(*e.Text) || strings.ContainsRune(*e.Text, 0) {
				return ev, 0, false
			}
			ev.Text = *e.Text
		}
		return ev, len(ev.Text), true
	}
	return ev, 0, false
}

// MarshalJSON writes an event as ParseInput reads it again: a key's down and a dialog's
// accept are always written (false too: without them the event isn't one Switchboard sends,
// and beside the browser a key's release or a dialog's Cancel took its whole message down).
func (e InputEvent) MarshalJSON() ([]byte, error) {
	type plain InputEvent
	w := struct {
		plain
		Down   *bool `json:"down,omitempty"`
		Accept *bool `json:"accept,omitempty"`
	}{plain: plain(e)}
	switch e.Type {
	case "key":
		w.Down = &e.Down
	case "dialog":
		w.Accept = &e.Accept
	}
	return json.Marshal(w)
}

// EncodeInput writes a message again as the plane passes it on (no HTML escapes: they'd only
// make it longer).
func EncodeInput(m InputMsg) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(m)
	return bytes.TrimRight(b.Bytes(), "\n")
}

// InputURL is an address the address line may go to: http or https, with a host and without
// a user or password (they'd sign in where the address line shows the host alone), at most
// InputURLMax, written again by Go's parser (false: refused).
func InputURL(s string) (string, bool) {
	if s == "" || len(s) > InputURLMax || strings.ContainsAny(s, "\x00\r\n\t") {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return "", false
	}
	out := u.String()
	if len(out) > InputURLMax {
		return "", false
	}
	return out, true
}

// TextBudget counts the text a holder sent in the last minute (InputTextPerMin), as a
// bucket that fills at that rate.
type TextBudget struct {
	left float64
	last time.Time
}

// NewTextBudget is a full budget.
func NewTextBudget(now time.Time) *TextBudget { return &TextBudget{left: InputTextPerMin, last: now} }

// Take takes n bytes of text (false: past the budget, nothing taken).
func (b *TextBudget) Take(now time.Time, n int) bool {
	b.left = min(InputTextPerMin, b.left+now.Sub(b.last).Seconds()*InputTextPerMin/60)
	b.last = now
	if float64(n) > b.left {
		return false
	}
	b.left -= float64(n)
	return true
}

// Rate counts messages a second (InputRate, a second's worth at once).
type Rate struct {
	left float64
	last time.Time
}

// NewRate is a full one.
func NewRate(now time.Time) *Rate { return &Rate{left: InputRate, last: now} }

// Take takes one message (false: too fast).
func (r *Rate) Take(now time.Time) bool {
	r.left = min(InputRate, r.left+now.Sub(r.last).Seconds()*InputRate)
	r.last = now
	if r.left < 1 {
		return false
	}
	r.left--
	return true
}
