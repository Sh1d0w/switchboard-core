package chatweb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// What the launcher reads of one relayed debugging connection of the agent's (wstap.go): the
// commands its client sends (input, navigation, screenshots, scripts) and the few answers and
// events of Chrome's that say which page a command was for (sessions) or that the agent
// should see in its log (dialogs, downloads). The reading runs beside the relay, on a queue
// of its own: nothing waits for it, and what doesn't fit the queue isn't read.

const (
	agentMsgMax  = 1 << 20   // the agent's messages read whole (a script's source past it isn't)
	chromeMsgMax = 256 << 10 // Chrome's (its large answers, screenshots and DOM, aren't of interest)
	agentQueue   = 512
	agentMapsMax = 4096
	pendingMax   = 4096
)

// agentMarks: an agent's message is read only when it may be one of these (a cheap look
// before the queue).
var agentMarks = [][]byte{[]byte(`"Input.`), []byte(`"Page.navigate`), []byte(`"Page.reload"`),
	[]byte(`"Page.captureScreenshot"`), []byte(`"Runtime.evaluate"`), []byte(`"Runtime.callFunctionOn"`),
	[]byte(`"Target.attachToTarget"`), []byte(`"Target.createTarget"`), []byte(`"Target.activateTarget"`),
	[]byte(`"Emulation.setDeviceMetricsOverride"`), []byte(`"Emulation.clearDeviceMetricsOverride"`)}

// chromeMarks: Chrome's message is read only when it may be one of these.
var chromeMarks = [][]byte{[]byte(`"Target.attachedToTarget"`), []byte(`"Target.detachedFromTarget"`),
	[]byte(`"Page.javascriptDialogOpening"`), []byte(`ownloadWillBegin"`),
	[]byte(`"result":{"sessionId"`), []byte(`"result":{"targetId"`)}

func marked(p []byte, marks [][]byte) bool {
	for _, m := range marks {
		if bytes.Contains(p, m) {
			return true
		}
	}
	return false
}

type agentMsg struct {
	fromAgent bool
	p         []byte
}

// agentConn reads one connection.
type agentConn struct {
	v    *browserView
	page string // a connection to one page's target (/devtools/page/<id>)
	// sessions: the client's flat sessions → their targets; pending: its calls whose answers
	// name a session or a target
	sessions map[string]string
	pending  map[pendingKey]pendingCall
	q        chan agentMsg
	lost     atomic.Int64 // messages the queue had no room for
}

type pendingKey struct {
	session string
	id      int64
}

type pendingCall struct{ method, target string }

func (v *browserView) newAgentConn() *agentConn {
	c := &agentConn{v: v, sessions: map[string]string{}, pending: map[pendingKey]pendingCall{}, q: make(chan agentMsg, agentQueue)}
	go c.work()
	return c
}

// taps are the two readers of the connection; use is told of the agent's real use (a request
// or a data message: not a ping).
func (c *agentConn) taps(use func()) (fromAgent, fromChrome *wsTap) {
	up := &atomic.Bool{}
	fromAgent = &wsTap{client: true, max: agentMsgMax, up: up,
		onHead: func(h []byte) { use(); c.head(h) }, onData: use,
		onMsg: func(op byte, p []byte) {
			if op == opText && marked(p, agentMarks) {
				c.queue(agentMsg{fromAgent: true, p: p})
			}
		}}
	fromChrome = &wsTap{max: chromeMsgMax, up: up,
		onMsg: func(op byte, p []byte) {
			if op == opText && marked(p, chromeMarks) {
				c.queue(agentMsg{p: p})
			}
		}}
	return
}

func (c *agentConn) queue(m agentMsg) {
	select {
	case c.q <- m:
	default:
		c.lost.Add(1)
	}
}

// close ends the reading once what's queued is read.
func (c *agentConn) close() { close(c.q) }

func (c *agentConn) work() {
	for m := range c.q {
		if m.fromAgent {
			c.fromAgent(m.p)
		} else {
			c.fromChrome(m.p)
		}
	}
}

// head reads the agent's request head: a page's own connection names its target.
func (c *agentConn) head(h []byte) {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(h)))
	if err != nil {
		return
	}
	if id, ok := strings.CutPrefix(req.URL.Path, "/devtools/page/"); ok && validTargetID(id) {
		c.page = id // (read on the worker too: before any frame is queued, the head is read)
	}
}

func validTargetID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'A' && r <= 'F' || r >= 'a' && r <= 'f' || r == '-') {
			return false
		}
	}
	return true
}

// targetOf is the page a message of a session is for ("": the browser's, or not known).
func (c *agentConn) targetOf(session string) string {
	if session == "" {
		return c.page
	}
	return c.sessions[session]
}

type cdpMessage struct {
	ID        int64           `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
}

// fromAgent reads one of the agent's commands.
func (c *agentConn) fromAgent(p []byte) {
	var m cdpMessage
	if json.Unmarshal(p, &m) != nil || m.Method == "" {
		return
	}
	v, target := c.v, c.targetOf(m.SessionID)
	switch m.Method {
	case "Target.attachToTarget", "Target.createTarget":
		var a struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(m.Params, &a)
		if len(c.pending) >= pendingMax {
			clear(c.pending)
		}
		c.pending[pendingKey{m.SessionID, m.ID}] = pendingCall{method: m.Method, target: a.TargetID}
	case "Target.activateTarget":
		var a struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(m.Params, &a)
		v.actedOn(a.TargetID)
	case "Page.navigate", "Page.reload", "Page.navigateToHistoryEntry":
		v.actedOn(target)
	case "Input.dispatchMouseEvent":
		var a struct {
			Type       string  `json:"type"`
			X          float64 `json:"x"`
			Y          float64 `json:"y"`
			Button     string  `json:"button"`
			ClickCount int     `json:"clickCount"`
			DeltaX     float64 `json:"deltaX"`
			DeltaY     float64 `json:"deltaY"`
		}
		if json.Unmarshal(m.Params, &a) != nil {
			return
		}
		switch a.Type {
		case "mousePressed":
			verb := "clicked"
			switch {
			case a.Button == "right":
				verb = "right-clicked"
			case a.ClickCount == 2:
				verb = "double-clicked"
			}
			v.click(target, a.X, a.Y, verb)
		case "mouseWheel":
			v.scroll(target, a.DeltaX, a.DeltaY)
		}
	case "Input.dispatchTouchEvent":
		var a struct {
			Type        string `json:"type"`
			TouchPoints []struct {
				X float64 `json:"x"`
				Y float64 `json:"y"`
			} `json:"touchPoints"`
		}
		if json.Unmarshal(m.Params, &a) == nil && a.Type == "touchStart" && len(a.TouchPoints) > 0 {
			v.click(target, a.TouchPoints[0].X, a.TouchPoints[0].Y, "tapped")
		}
	case "Input.dispatchKeyEvent":
		var a struct {
			Type      string `json:"type"`
			Key       string `json:"key"`
			Text      string `json:"text"`
			Modifiers int    `json:"modifiers"`
		}
		if json.Unmarshal(m.Params, &a) != nil {
			return
		}
		down := a.Type == "keyDown" || a.Type == "rawKeyDown"
		if (a.Type == "keyDown" || a.Type == "char") && printable(a.Text) && a.Modifiers&(modCtrl|modMeta) == 0 {
			v.typed(target, utf8.RuneCountInString(a.Text))
		} else if down {
			if name := keyName(a.Key, a.Modifiers); name != "" {
				v.key(target, name)
			}
		}
	case "Input.insertText":
		var a struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(m.Params, &a) == nil && a.Text != "" {
			v.typed(target, utf8.RuneCountInString(a.Text))
		}
	case "Page.captureScreenshot":
		v.shot(target)
	case "Runtime.evaluate", "Runtime.callFunctionOn":
		v.script(target)
	case "Emulation.setDeviceMetricsOverride":
		var a struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		}
		if json.Unmarshal(m.Params, &a) == nil {
			v.viewport(target, a.Width, a.Height)
		}
	case "Emulation.clearDeviceMetricsOverride":
		v.viewport(target, 0, 0)
	}
}

// printable: text a key press types (not Enter's "\r", not a control character).
func printable(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) && r != ' ' {
			return false
		}
	}
	return true
}

// fromChrome reads one of Chrome's answers or events to the agent.
func (c *agentConn) fromChrome(p []byte) {
	var m cdpMessage
	if json.Unmarshal(p, &m) != nil {
		return
	}
	if m.ID != 0 {
		k := pendingKey{m.SessionID, m.ID}
		pc, ok := c.pending[k]
		if !ok {
			return
		}
		delete(c.pending, k)
		var r struct {
			SessionID string `json:"sessionId"`
			TargetID  string `json:"targetId"`
		}
		_ = json.Unmarshal(m.Result, &r)
		switch pc.method {
		case "Target.attachToTarget":
			c.attached(r.SessionID, pc.target)
		case "Target.createTarget":
			c.v.actedOn(r.TargetID)
		}
		return
	}
	switch m.Method {
	case "Target.attachedToTarget":
		var a struct {
			SessionID  string `json:"sessionId"`
			TargetInfo struct {
				TargetID string `json:"targetId"`
			} `json:"targetInfo"`
		}
		if json.Unmarshal(m.Params, &a) == nil {
			c.attached(a.SessionID, a.TargetInfo.TargetID)
		}
	case "Target.detachedFromTarget":
		var a struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(m.Params, &a) == nil {
			delete(c.sessions, a.SessionID)
		}
	case "Page.javascriptDialogOpening":
		var a struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(m.Params, &a) == nil {
			c.v.dialog(c.targetOf(m.SessionID), a.Type, a.Message)
		}
	case "Page.downloadWillBegin", "Browser.downloadWillBegin":
		var a struct {
			GUID string `json:"guid"`
			Name string `json:"suggestedFilename"`
		}
		if json.Unmarshal(m.Params, &a) == nil {
			c.v.download(a.GUID, a.Name)
		}
	}
}

func (c *agentConn) attached(session, target string) {
	if session == "" || target == "" {
		return
	}
	if len(c.sessions) >= agentMapsMax {
		clear(c.sessions)
	}
	c.sessions[session] = target
}
