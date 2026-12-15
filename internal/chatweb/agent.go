package chatweb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// What the launcher reads of one relayed debugging connection of the agent's (wstap.go): the
// commands its client sends (input, navigation, screenshots, scripts) and the few answers and
// events of Chrome's that say which page a command was for (sessions) or that the agent
// should see in its log (dialogs, downloads). The reading runs beside the relay, on a queue
// of its own: nothing waits for it, and what doesn't fit the queue isn't read.
//
// The log is for the people who watch the agent, so what the launcher can't read is said
// too, as a count ("3 commands the log couldn't read"): a message too large, a binary one,
// one that isn't the JSON it reads, one the queue had no room for, a connection whose frames
// it can't follow. And it reads a command as Chrome does, by its members' exact names
// (encoding/json alone takes "Type" for "type", and the last one wins).

const (
	agentMsgMax     = 1 << 20   // the agent's messages read whole (a script's source past it isn't)
	chromeMsgMax    = 256 << 10 // Chrome's (its large answers, screenshots and DOM, aren't of interest)
	agentQueue      = 512
	agentQueueBytes = 4 << 20 // the queue's messages together
	agentMapsMax    = 4096
	pendingMax      = 4096
	sessionIDMax    = 128 // a session's id (Chrome's are 32 characters)
	targetIDMax     = 64  // a target's
	nestMax         = 3   // Target.sendMessageToTarget inside itself
)

// agentMarks: an agent's message is read only when it may be one of these (a cheap look
// before the queue).
var agentMarks = [][]byte{[]byte(`"Input.`), []byte(`"Page.navigate`), []byte(`"Page.reload"`),
	[]byte(`"Page.captureScreenshot"`), []byte(`"Runtime.evaluate"`), []byte(`"Runtime.callFunctionOn"`),
	[]byte(`"Target.attachToTarget"`), []byte(`"Target.createTarget"`), []byte(`"Target.activateTarget"`),
	[]byte(`"Emulation.setDeviceMetricsOverride"`), []byte(`"Emulation.clearDeviceMetricsOverride"`),
	// (a name may be written with escapes, "\u0049nput.…": anything escaped that way is read)
	[]byte(`\u`)}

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
	unread    bool // one the taps couldn't read (in the queue for its place in the log)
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
	queued   atomic.Int64  // the bytes in q
	offSaid  atomic.Bool   // the connection's frames can't be read: said once
	done     chan struct{} // closed when everything queued is read (after close)

	// The gate (take control, control.go): the client's sessions as Chrome's events name
	// them, kept as the bytes pass (the queue's record is behind them), and the way to answer
	// the agent (out: its side of the launcher's relay; nil: the manager's, which doesn't).
	gmu       sync.Mutex
	gsessions map[string]string
	gpending  map[pendingKey]string // its Target.attachToTarget calls → their pages
	out       *wsOut
}

type pendingKey struct {
	session string
	id      int64
}

type pendingCall struct{ method, target string }

func (v *browserView) newAgentConn() *agentConn {
	c := &agentConn{v: v, sessions: map[string]string{}, pending: map[pendingKey]pendingCall{}, q: make(chan agentMsg, agentQueue), done: make(chan struct{}),
		gsessions: map[string]string{}, gpending: map[pendingKey]string{}}
	go c.work()
	return c
}

// taps are the two readers of the connection; use is told of the agent's real use (a request
// or a data message: not a ping).
func (c *agentConn) taps(use func()) (fromAgent, fromChrome *wsTap) {
	up := &atomic.Int32{}
	fromAgent = &wsTap{client: true, max: agentMsgMax, up: up,
		onHead: func(h []byte) { use(); c.head(h) }, onData: use,
		onMsg: func(op byte, p []byte) {
			if op == opText && bytes.Contains(p, []byte(`attachToTarget`)) {
				c.gateAttach(p)
			}
			switch {
			case op != opText: // (CBOR, which Chrome's port may take: not read)
				c.queue(agentMsg{fromAgent: true, unread: true})
			case marked(p, agentMarks):
				c.queue(agentMsg{fromAgent: true, p: p})
			}
		},
		onSkip: func() { c.queue(agentMsg{fromAgent: true, unread: true}) },
		// (a connection that can't be read: its bytes count as use, and the log says so once)
		onOff: func() {
			use()
			if c.offSaid.CompareAndSwap(false, true) {
				c.queue(agentMsg{fromAgent: true, unread: true})
			}
		}}
	fromChrome = &wsTap{max: chromeMsgMax, up: up,
		onMsg: func(op byte, p []byte) {
			if op == opText && marked(p, gateMarks) {
				c.gateSee(p)
			}
			if op == opText && marked(p, chromeMarks) {
				c.queue(agentMsg{p: p})
			}
		}}
	return
}

func (c *agentConn) queue(m agentMsg) {
	n := int64(len(m.p))
	if c.queued.Add(n) > agentQueueBytes && n < c.queued.Load() { // (one message alone always fits)
		c.queued.Add(-n)
		c.lost(m)
		return
	}
	select {
	case c.q <- m:
	default:
		c.queued.Add(-n)
		c.lost(m)
	}
}

// lost: the queue had no room for m.
func (c *agentConn) lost(m agentMsg) {
	if m.fromAgent {
		c.v.unread(1)
	}
}

// close ends the reading once what's queued is read.
func (c *agentConn) close() { close(c.q) }

func (c *agentConn) work() {
	defer close(c.done)
	for m := range c.q {
		c.queued.Add(-int64(len(m.p)))
		c.read(m)
	}
}

func (c *agentConn) read(m agentMsg) {
	defer func() { // (it reads what anyone sends: whatever happens, the launcher goes on)
		if recover() != nil && m.fromAgent {
			c.v.unread(1)
		}
	}()
	switch {
	case m.unread:
		c.v.unread(1)
	case m.fromAgent:
		c.fromAgent(m.p)
	default:
		c.fromChrome(m.p)
	}
}

// exact unmarshals a JSON object into the struct v points to, taking only the members named
// exactly as v's fields are tagged: as Chrome reads a command.
func exact(p []byte, v any) error {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(p, &all); err != nil {
		return err
	}
	t := reflect.TypeOf(v).Elem()
	keep := make(map[string]json.RawMessage, t.NumField())
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if raw, ok := all[name]; ok {
			keep[name] = raw
		}
	}
	b, err := json.Marshal(keep)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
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
func (c *agentConn) fromAgent(p []byte) { c.command(p, nil, 0) }

// command reads a command: the connection's own (on nil), or one inside
// Target.sendMessageToTarget for the page *on (the sessions of before "flatten").
func (c *agentConn) command(p []byte, on *string, depth int) {
	var m cdpMessage
	if exact(p, &m) != nil || len(m.SessionID) > sessionIDMax {
		c.v.unread(1)
		return
	}
	if m.Method == "" {
		return
	}
	v, target := c.v, c.targetOf(m.SessionID)
	if on != nil {
		target = *on
	}
	// params reads the command's (false, said as not read: Chrome may still have taken it)
	params := func(a any) bool {
		if len(m.Params) == 0 {
			return true
		}
		if exact(m.Params, a) != nil {
			v.unread(1)
			return false
		}
		return true
	}
	switch m.Method {
	case "Target.sendMessageToTarget":
		var a struct {
			Message   string `json:"message"`
			SessionID string `json:"sessionId"`
			TargetID  string `json:"targetId"`
		}
		if !params(&a) {
			return
		}
		if depth >= nestMax || len(a.SessionID) > sessionIDMax {
			v.unread(1)
			return
		}
		to := c.sessions[a.SessionID]
		if to == "" && len(a.TargetID) <= targetIDMax {
			to = a.TargetID
		}
		c.command([]byte(a.Message), &to, depth+1)
	case "Target.attachToTarget", "Target.createTarget":
		var a struct {
			TargetID string `json:"targetId"`
		}
		if on != nil || !params(&a) { // (an answer inside a message isn't read)
			return
		}
		if len(a.TargetID) > targetIDMax {
			a.TargetID = ""
		}
		if len(c.pending) >= pendingMax {
			clear(c.pending)
		}
		c.pending[pendingKey{m.SessionID, m.ID}] = pendingCall{method: m.Method, target: a.TargetID}
	case "Target.activateTarget":
		var a struct {
			TargetID string `json:"targetId"`
		}
		if params(&a) {
			v.actedOn(a.TargetID)
		}
	case "Page.navigate", "Page.reload", "Page.navigateToHistoryEntry":
		v.navigated(target)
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
		if !params(&a) {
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
		if params(&a) && a.Type == "touchStart" && len(a.TouchPoints) > 0 {
			v.click(target, a.TouchPoints[0].X, a.TouchPoints[0].Y, "tapped")
		}
	case "Input.dispatchKeyEvent":
		var a struct {
			Type      string `json:"type"`
			Key       string `json:"key"`
			Text      string `json:"text"`
			Modifiers int    `json:"modifiers"`
		}
		if !params(&a) {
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
		if params(&a) && a.Text != "" {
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
		if params(&a) {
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

// ---------- the gate: the agent's input refused while the user is in control ----------

// gateMarks: Chrome's messages the gate reads (a session attached or gone).
var gateMarks = [][]byte{[]byte(`"Target.attachedToTarget"`), []byte(`"Target.detachedFromTarget"`), []byte(`"result":{"sessionId"`)}

// gateAttach notes the agent's Target.attachToTarget call (the answer names its session).
func (c *agentConn) gateAttach(p []byte) {
	var m struct {
		ID        int64  `json:"id"`
		Method    string `json:"method"`
		SessionID string `json:"sessionId"`
		Params    struct {
			TargetID string `json:"targetId"`
		} `json:"params"`
	}
	if exact(p, &m) != nil || m.Method != "Target.attachToTarget" || m.Params.TargetID == "" || len(m.Params.TargetID) > targetIDMax || len(m.SessionID) > sessionIDMax {
		return
	}
	c.gmu.Lock()
	defer c.gmu.Unlock()
	if len(c.gpending) >= pendingMax {
		clear(c.gpending)
	}
	c.gpending[pendingKey{m.SessionID, m.ID}] = m.Params.TargetID
}

// gateSee keeps the gate's record of the client's sessions (on Chrome's side's goroutine, as
// the bytes pass).
func (c *agentConn) gateSee(p []byte) {
	var m struct {
		ID        int64  `json:"id"`
		SessionID string `json:"sessionId"`
		Method    string `json:"method"`
		Result    struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
		Params struct {
			SessionID  string `json:"sessionId"`
			TargetInfo struct {
				TargetID string `json:"targetId"`
			} `json:"targetInfo"`
		} `json:"params"`
	}
	if json.Unmarshal(p, &m) != nil {
		return
	}
	c.gmu.Lock()
	defer c.gmu.Unlock()
	if m.ID != 0 { // (an answer to the agent's attachToTarget)
		k := pendingKey{m.SessionID, m.ID}
		if t, ok := c.gpending[k]; ok {
			delete(c.gpending, k)
			if s := m.Result.SessionID; s != "" && len(s) <= sessionIDMax {
				if len(c.gsessions) >= agentMapsMax {
					clear(c.gsessions)
				}
				c.gsessions[s] = t
			}
		}
		return
	}
	if m.Params.SessionID == "" || len(m.Params.SessionID) > sessionIDMax {
		return
	}
	switch m.Method {
	case "Target.attachedToTarget":
		if t := m.Params.TargetInfo.TargetID; t != "" && len(t) <= targetIDMax {
			if len(c.gsessions) >= agentMapsMax {
				clear(c.gsessions)
			}
			c.gsessions[m.Params.SessionID] = t
		}
	case "Target.detachedFromTarget":
		delete(c.gsessions, m.Params.SessionID)
	}
}

// gateTarget is the page a command is for, and whether the gate knows it (a session it
// hasn't seen attached: not known).
func (c *agentConn) gateTarget(session string) (string, bool) {
	if session == "" {
		return c.page, true
	}
	c.gmu.Lock()
	defer c.gmu.Unlock()
	t, ok := c.gsessions[session]
	return t, ok
}

// gate is asked about each of the agent's messages while a user is in control (wsTap.gate):
// input, navigation, closing or a dialog's answer on a page under control is dropped and
// answered with the CDP error (gateDrop); a message that can't be read as Chrome would read
// it, or whose refusal can't be sent, ends the connection (gateEnd); the rest passes. Nothing
// passes because it couldn't be read.
func (c *agentConn) gate(p []byte) int {
	if c.out == nil {
		return gatePass
	}
	var m struct {
		ID        json.RawMessage `json:"id"`
		Method    string          `json:"method"`
		SessionID string          `json:"sessionId"`
		Params    json.RawMessage `json:"params"`
	}
	// (Chrome's reader takes comments, and a member said twice isn't read the same by all:
	// what Go's reader and Chrome's may not agree on isn't judged)
	if !utf8.Valid(p) || dupKeys(p) || exact(p, &m) != nil || !cdpID(m.ID) || len(m.SessionID) > sessionIDMax {
		return gateEnd
	}
	refuse := func() int {
		if !c.out.send(opText, refusalFrame(m.ID, m.SessionID)) {
			return gateEnd
		}
		return gateDrop
	}
	method, params, session, target, known := m.Method, m.Params, m.SessionID, "", false
	for depth := 0; method == "Target.sendMessageToTarget"; depth++ {
		var a struct {
			Message   string `json:"message"`
			SessionID string `json:"sessionId"`
			TargetID  string `json:"targetId"`
		}
		var inner struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if depth >= nestMax || len(params) == 0 || dupKeys(params) || exact(params, &a) != nil ||
			dupKeys([]byte(a.Message)) || exact([]byte(a.Message), &inner) != nil || len(a.SessionID) > sessionIDMax {
			return refuse()
		}
		method, params = inner.Method, inner.Params
		if a.SessionID != "" {
			session, target, known = a.SessionID, "", false
		} else if a.TargetID != "" {
			session, target, known = "", a.TargetID, true
		}
	}
	if !refusedMethod(method) {
		return gatePass
	}
	switch {
	case method == "Target.closeTarget" || method == "Target.activateTarget":
		var a struct {
			TargetID string `json:"targetId"`
		}
		if len(params) == 0 || dupKeys(params) || exact(params, &a) != nil {
			return refuse()
		}
		target, known = a.TargetID, true
	case !known:
		target, known = c.gateTarget(session)
	}
	if !c.v.refuses(target, known) {
		return gatePass
	}
	return refuse()
}

// refuseHead says whether an HTTP request of the agent's is refused while a user is in
// control: Chrome's /json/close and /json/activate for a page under control.
func (c *agentConn) refuseHead(h []byte) bool {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(h)))
	if err != nil {
		return false // (the tap stops reading there, which ends the connection under control)
	}
	for _, pre := range []string{"/json/close/", "/json/activate/"} {
		if id, ok := strings.CutPrefix(req.URL.Path, pre); ok {
			return c.v.refuses(id, true)
		}
	}
	return false
}

// dupKeys: a JSON object says one of its members twice.
func dupKeys(p []byte) bool {
	d := json.NewDecoder(bytes.NewReader(p))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		k, ok := t.(string)
		if err != nil || !ok {
			return false
		}
		if seen[k] {
			return true
		}
		seen[k] = true
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return false
		}
	}
	return false
}

// cdpID: a command's id as Chrome may take it: a JSON number (Chrome reads 1.0 and 1e0 as 1),
// said back as it came.
func cdpID(id json.RawMessage) bool {
	if len(id) == 0 || len(id) > 32 || !(id[0] == '-' || id[0] >= '0' && id[0] <= '9') {
		return false
	}
	var n json.Number
	return json.Unmarshal(id, &n) == nil
}
