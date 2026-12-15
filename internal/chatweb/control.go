package chatweb

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Take control, the launcher's side (browser-sidecar plan §13; client-contract.md "Take
// control"). The control plane holds the lease (one holder, its timeouts, the C record); the
// launcher hears of it as one request on ctl.sock whose body is the input stream (POST
// /control: an L record, the lease's id, then I records), and control lasts as long as that
// request does. While it lasts:
//
//   - the picture is pinned to the page control was taken on, and follows a page it opens (a
//     pop-up, a target=_blank link) until that one closes (castTarget);
//   - each message is checked again (sidecar.ParseInput, the rate and the text budget), its
//     coordinates mapped from the frame's pixels to the page's CSS pixels by the picture it
//     names (m: a message for another picture is dropped whole), and its events sent on the
//     launcher's own CDP session to the page shown: Input.dispatchMouseEvent, KeyEvent,
//     insertText, dispatchTouchEvent; history, Page.navigate and a dialog's answer;
//   - the agent's clicks, keys, text and navigation on that page are answered with a CDP error
//     instead (agent.go's gate); its reading, scripts and screenshots go on;
//   - the user's actions are in the log with by "user" and the lease (the plane makes it
//     "you" in the holder's own stream), never with what was typed, nor a count of it.
//
// When it ends, the launcher lets go of every key and button it holds down for the user
// itself. Input is never logged here, nor anywhere: it can hold passwords.

// ctlRefusal is the CDP error the agent's refused commands get (client-contract.md).
const ctlRefusal = "the user is in control of this browser"

// ctlState is control as the launcher has it (browserView.mu).
type ctlState struct {
	held  bool
	lease string
	// chain: the page control was taken on, then the pages opened from it since (the last
	// is shown)
	chain []string
	// keys: the keys held down for the user, by code, with the session they went to;
	// buttons: the mouse buttons held down (CDP's bits), on btnSid at (bx, by)
	// touchSid: the session a touch of the user's is down on ("": none)
	keys     map[string]string
	buttons  int
	btnSid   string
	bx, by   float64
	touchSid string
	rate     *sidecar.Rate
	text     *sidecar.TextBudget
}

var buttonBits = map[string]int{"left": 1, "right": 2, "middle": 4}

// take gives control to a lease (false: another holds it).
func (v *browserView) take(lease string) bool {
	now := v.now()
	v.mu.Lock()
	if v.ctl.held {
		v.mu.Unlock()
		return false
	}
	target := v.cast.target
	if _, ok := v.targets[target]; !ok {
		target = v.castTargetLocked()
	}
	v.ctl = ctlState{held: true, lease: lease, keys: map[string]string{}, rate: sidecar.NewRate(now), text: sidecar.NewTextBudget(now)}
	if target != "" {
		v.ctl.chain = []string{target}
	}
	v.mu.Unlock()
	v.poke()
	return true
}

// release ends control: the keys and buttons held for the user are let go.
func (v *browserView) release(lease string) {
	v.mu.Lock()
	if !v.ctl.held || v.ctl.lease != lease {
		v.mu.Unlock()
		return
	}
	v.letGoLocked()
	v.ctl = ctlState{}
	v.mu.Unlock()
	v.poke()
}

// letGoLocked lets go of what is held down for the user: its keys, its buttons and its touch
// (mu held; the commands go without waiting).
func (v *browserView) letGoLocked() {
	s := v.sess
	if s == nil { // (Chrome's session went, and what was held with it)
		clear(v.ctl.keys)
		v.ctl.buttons, v.ctl.btnSid, v.ctl.touchSid = 0, "", ""
		return
	}
	if v.ctl.touchSid != "" {
		s.notify(v.ctl.touchSid, "Input.dispatchTouchEvent", map[string]any{"type": "touchCancel", "touchPoints": []any{}})
		v.ctl.touchSid = ""
	}
	for code, sid := range v.ctl.keys {
		def := sidecar.InputKeys[code]
		key := def.Named
		if key == "" {
			key = code
		}
		s.notify(sid, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "code": code, "key": key,
			"windowsVirtualKeyCode": def.VK, "nativeVirtualKeyCode": def.VK, "location": def.Location})
	}
	clear(v.ctl.keys)
	for name, bit := range buttonBits {
		if v.ctl.buttons&bit != 0 && v.ctl.btnSid != "" {
			v.ctl.buttons &^= bit
			s.notify(v.ctl.btnSid, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": v.ctl.bx, "y": v.ctl.by,
				"button": name, "buttons": v.ctl.buttons, "clickCount": 1})
		}
	}
	v.ctl.buttons, v.ctl.btnSid = 0, ""
}

// refuses: control is held and the agent's command isn't for a page of its own. known false:
// the command named a session the launcher hasn't seen attached (it may be the page's).
// A target that isn't one of the browser's pages (a frame or a worker of a page, which may
// be the one under control) is refused too.
func (v *browserView) refuses(target string, known bool) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.ctl.held {
		return false
	}
	if !known || slices.Contains(v.ctl.chain, target) {
		return true
	}
	_, page := v.targets[target]
	return !page
}

// held says whether a user is in control.
func (v *browserView) held() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.ctl.held
}

// opened: a page was opened by another (Target.targetCreated's openerId); one opened from a
// page under control is shown from now on (a sign-in window).
func (v *browserView) openedLocked(target, opener string) {
	if v.ctl.held && opener != "" && slices.Contains(v.ctl.chain, opener) && !slices.Contains(v.ctl.chain, target) && len(v.ctl.chain) < 16 {
		v.ctl.chain = append(v.ctl.chain, target)
	}
}

// goneLocked: a page under control closed (the picture goes back to the one before it).
func (v *browserView) goneLocked(target string) {
	if i := slices.Index(v.ctl.chain, target); i >= 0 {
		v.ctl.chain = slices.Delete(v.ctl.chain, i, i+1)
	}
}

// inputMsg is an I record as the launcher reads it.
type inputMsg struct {
	M      int64           `json:"m"`
	Events json.RawMessage `json:"events"`
}

// input does one input message (an I record's payload) on the page shown, if it is the
// picture the message names. It returns whether anything was done.
func (v *browserView) input(p []byte) bool {
	var msg inputMsg
	if len(p) > sidecar.InputRecordMax || json.Unmarshal(p, &msg) != nil {
		return false
	}
	evs, text, err := sidecar.ParseInput(msg.Events)
	if err != nil {
		return false
	}
	now := v.now()
	v.mu.Lock()
	ok := v.ctl.held && v.ctl.rate.Take(now) && v.ctl.text.Take(now, text) && v.sess != nil
	sid, target, n := v.cast.sid, v.cast.target, v.cast.n
	fw, fh, cw, ch := v.cast.w, v.cast.h, v.cast.cssW, v.cast.cssH
	lease := v.ctl.lease
	shown := len(v.ctl.chain) > 0 && v.ctl.chain[len(v.ctl.chain)-1] == target
	v.mu.Unlock()
	if !ok || msg.M != n || sid == "" || !shown || fw < 1 || fh < 1 || cw < 1 || ch < 1 {
		return false
	}
	d := &dispatch{v: v, sid: sid, target: target, lease: lease, fw: float64(fw), fh: float64(fh), sx: float64(cw) / float64(fw), sy: float64(ch) / float64(fh)}
	for _, e := range evs {
		d.event(e)
	}
	return true
}

// dispatch sends one message's events to the page shown.
type dispatch struct {
	v              *browserView
	sid, target    string
	lease          string
	fw, fh, sx, sy float64
}

// css maps a point in the frame's pixels to the page's CSS pixels (clamped to the frame).
func (d *dispatch) css(x, y *float64) (float64, float64) {
	fx, fy := min(max(*x, 0), d.fw), min(max(*y, 0), d.fh)
	return math.Round(fx*d.sx*100) / 100, math.Round(fy*d.sy*100) / 100
}

func (d *dispatch) send(method string, params map[string]any) {
	d.v.session().notify(d.sid, method, params)
}

// call sends one command and waits a moment for its answer.
func (d *dispatch) call(method string, params map[string]any, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), callWait)
	defer cancel()
	return d.v.session().call(ctx, d.sid, method, params, result)
}

func (d *dispatch) event(e sidecar.InputEvent) {
	v := d.v
	switch e.Type {
	case "move", "down", "up", "wheel":
		x, y := d.css(e.X, e.Y)
		v.mu.Lock()
		if !v.ctl.held {
			v.mu.Unlock()
			return
		}
		btns := v.ctl.buttons
		bit := buttonBits[e.Button]
		switch e.Type {
		case "down":
			btns |= bit
		case "up":
			btns &^= bit
		}
		v.ctl.buttons, v.ctl.bx, v.ctl.by = btns, x, y
		if btns != 0 {
			v.ctl.btnSid = d.sid
		}
		v.mu.Unlock()
		p := map[string]any{"x": x, "y": y, "modifiers": e.Mods, "buttons": btns}
		switch e.Type {
		case "move":
			p["type"], p["button"] = "mouseMoved", "none"
			for _, name := range []string{"left", "right", "middle"} {
				if btns&buttonBits[name] != 0 {
					p["button"] = name // (a drag)
					break
				}
			}
		case "down":
			p["type"], p["button"], p["clickCount"] = "mousePressed", e.Button, e.Count
		case "up":
			p["type"], p["button"], p["clickCount"] = "mouseReleased", e.Button, e.Count
		case "wheel":
			p["type"], p["button"], p["deltaX"], p["deltaY"] = "mouseWheel", "none", e.DX, e.DY
		}
		d.send("Input.dispatchMouseEvent", p)
		switch e.Type {
		case "down":
			verb := "clicked"
			switch {
			case e.Button == "right":
				verb = "right-clicked"
			case e.Count == 2:
				verb = "double-clicked"
			}
			if e.Count <= 2 {
				v.clickBy(d.target, x, y, verb, d.lease)
			}
		case "up":
			v.shotSoon() // (an open <select>'s list isn't in the screencast)
		case "wheel":
			v.scrollBy(d.target, e.DX, e.DY, d.lease)
		}
	case "key":
		def := sidecar.InputKeys[e.Code]
		p := map[string]any{"code": e.Code, "key": e.Key, "windowsVirtualKeyCode": def.VK, "nativeVirtualKeyCode": def.VK,
			"modifiers": e.Mods, "location": def.Location, "autoRepeat": e.Repeat}
		typed := ""
		if e.Down {
			p["type"] = "rawKeyDown"
			text := ""
			switch {
			case e.Mods&(sidecar.ModCtrl|sidecar.ModAlt|sidecar.ModMeta) != 0:
			case def.Named == "Enter":
				text = "\r"
			case def.Named == "":
				text, typed = e.Key, e.Key
			}
			if text != "" {
				p["type"], p["text"], p["unmodifiedText"] = "keyDown", text, text
			}
		} else {
			p["type"] = "keyUp"
		}
		v.mu.Lock()
		if !v.ctl.held {
			v.mu.Unlock()
			return
		}
		if e.Down {
			v.ctl.keys[e.Code] = d.sid
		} else {
			delete(v.ctl.keys, e.Code)
		}
		v.mu.Unlock()
		d.send("Input.dispatchKeyEvent", p)
		switch {
		case !e.Down:
		case typed != "":
			v.typedBy(d.target, d.lease, false)
		default:
			if name := keyName(e.Key, e.Mods); name != "" && def.Mod == 0 {
				v.keyBy(d.target, name, d.lease)
			}
		}
	case "text":
		d.send("Input.insertText", map[string]any{"text": e.Text})
		v.typedBy(d.target, d.lease, e.Paste)
	case "touch":
		typ := map[string]string{"start": "touchStart", "move": "touchMove", "end": "touchEnd", "cancel": "touchCancel"}[e.Phase]
		pts := make([]map[string]any, 0, len(e.Points))
		for _, pt := range e.Points {
			x, y := d.css(&pt.X, &pt.Y)
			pts = append(pts, map[string]any{"x": x, "y": y, "id": pt.ID})
		}
		v.mu.Lock()
		if !v.ctl.held {
			v.mu.Unlock()
			return
		}
		v.ctl.touchSid = ""
		if e.Phase == "start" || e.Phase == "move" {
			v.ctl.touchSid = d.sid // (let go with a touchCancel if control ends under it)
		}
		v.mu.Unlock()
		d.send("Input.dispatchTouchEvent", map[string]any{"type": typ, "touchPoints": pts})
		if e.Phase == "start" && len(pts) > 0 {
			v.clickBy(d.target, pts[0]["x"].(float64), pts[0]["y"].(float64), "tapped", d.lease)
		}
		if e.Phase == "end" {
			v.shotSoon()
		}
	case "nav":
		v.navigatedBy(d.target, d.lease)
		switch e.To {
		case "reload":
			d.send("Page.reload", map[string]any{})
			v.log.add(&logLine{a: sidecar.BrowserAction{Kind: "navigate", Text: "reloaded the page", By: "user", Lease: d.lease}, ready: true}, 1)
		default:
			var h struct {
				Current int `json:"currentIndex"`
				Entries []struct {
					ID int64 `json:"id"`
				} `json:"entries"`
			}
			if d.call("Page.getNavigationHistory", nil, &h) != nil {
				return
			}
			i := h.Current - 1
			if e.To == "forward" {
				i = h.Current + 1
			}
			if i < 0 || i >= len(h.Entries) {
				return
			}
			d.send("Page.navigateToHistoryEntry", map[string]any{"entryId": h.Entries[i].ID})
		}
	case "go":
		v.navigatedBy(d.target, d.lease)
		d.send("Page.navigate", map[string]any{"url": e.URL})
	case "dialog":
		p := map[string]any{"accept": e.Accept}
		if e.Text != "" {
			p["promptText"] = e.Text
		}
		d.send("Page.handleJavaScriptDialog", p)
	}
}

// ---------- the agent's commands while the user is in control (agent.go) ----------

// refusedMethods are the agent's commands refused on a page under control, with all of
// Input's (refusedMethod): what moves, replaces or closes the page, and a dialog's answer
// (the user's to give: an agent's client that dismisses dialogs by itself would take it away).
var refusedMethods = map[string]bool{
	"Page.navigate": true, "Page.reload": true, "Page.navigateToHistoryEntry": true, "Page.close": true,
	"Page.crash": true, "Page.setDocumentContent": true, "Page.handleJavaScriptDialog": true,
	"Target.closeTarget": true, "Target.activateTarget": true}

func refusedMethod(method string) bool {
	return strings.HasPrefix(method, "Input.") || refusedMethods[method]
}

// refusalFrame is the answer to a refused command: its id (as it came) and session, with the
// error.
func refusalFrame(id json.RawMessage, session string) []byte {
	var b bytes.Buffer
	b.WriteString(`{"id":`)
	b.Write(id)
	if session != "" {
		s, _ := json.Marshal(session)
		b.WriteString(`,"sessionId":`)
		b.Write(s)
	}
	b.WriteString(`,"error":{"code":-32000,"message":"` + ctlRefusal + `"}}`)
	return b.Bytes()
}

// controlTouch: while control is held the browser counts as used (no idle stop under it):
// use is told every interval until done is closed.
func controlTouch(use func(), every time.Duration, done <-chan struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		use()
		select {
		case <-done:
			return
		case <-t.C:
		}
	}
}

// dialogOpen: a JavaScript dialog opened on a page (nil: closed). The page shown's is in M,
// for the user in control to answer.
func (v *browserView) dialogOpen(target string, d *sidecar.BrowserDialog) {
	if target == "" {
		return
	}
	v.mu.Lock()
	if d == nil {
		delete(v.dialogs, target)
	} else if _, ok := v.targets[target]; ok {
		v.dialogs[target] = d
	}
	shown := v.cast.target == target
	v.mu.Unlock()
	if shown {
		v.hub.MetaChanged()
		v.shotSoon() // (the page as the dialog's answer left it: it sent no frames meanwhile)
	}
}
