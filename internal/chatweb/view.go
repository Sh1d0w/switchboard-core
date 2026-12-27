package chatweb

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image/jpeg"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// What the user sees of the agent's browser (browser-sidecar plan §2.2, §2.3, §3.4): the
// page the agent last acted on, cast by the launcher's own CDP session while someone watches,
// and the action log. The view never changes what a page observes: it doesn't bring a page
// to the front, emulate focus, answer a dialog or set download behaviour; it reads labels in
// an isolated world of its own, which the page's script can't see.
//
// The picture. Page.startScreencast sends frames only when the page changes. With
// everyNthFrame 6 (S5: about 15 % of a core to watch a page that animates every frame,
// against 48 % for every frame) Chrome sends only every sixth of the page's own frames,
// which measured on Chrome 159 means none at all for a page that changes once or twice and
// then stands still. So the cast starts at every frame and steps down to every sixth while
// the page sends more than castBusy a second; at castQuiet without a frame it steps back up,
// and the new start sends the page as it is now. A page that is hidden (another tab of its
// window is newer: Page.screencastVisibilityChanged) gets no frames, and an open <select>
// list is never in one (S3): those are shown by Page.captureScreenshot at the device's
// rhythm (D20 (a)), as is one shot asked for after an input (take control's, shotSoon).

const (
	castEvery   = 6                      // everyNthFrame while the page is busy
	castBusy    = 15                     // frames a second that make it busy
	castQuiet   = 700 * time.Millisecond // no frame this long: every frame again
	castSwitch  = time.Second            // the page shown changes at most this often
	castTick    = 100 * time.Millisecond
	infoEvery   = 2 * time.Second // the page's title and address asked again while watched
	shotFast    = 200 * time.Millisecond
	shotSlow    = time.Second
	shotStill   = 3 * time.Second
	selectShots = 10 * time.Second // shots after a click on a <select>
	maxEdge     = 1280
	jpegQuality = 70
	castFPS     = 10 // the M record's max_fps
	castBurst   = 2  // frames at once
	worldName   = "switchboard-view"
	maxTargets  = 1024
	sawMax      = 256
	lookupsMax  = 8 // labels looked up at once (a line past them has none)
	// pageRate, pageBurst: the lines a page can cause by itself (tabs, addresses, dialogs,
	// downloads) a second; past them they are counted in one "more" line, so a page can't
	// push the agent's own actions out of the log
	pageRate  = 2
	pageBurst = 20
	navWait   = 10 * time.Second // a page's new address this long after the agent's navigation is the agent's
)

// pageTarget is one of Chrome's page targets (its tabs).
type pageTarget struct {
	id string
	// addr, title: its address and title as viewers see them (shownURL, shownTitle: clipped,
	// what Chrome says of them may be megabytes)
	addr, title string
	shownURL    string    // the last address said in the log
	seq         int64     // its creation's order
	cssW, cssH  int       // its viewport, when the agent set one (0: the launch's)
	navAt       time.Time // the agent's last navigation of it (navigated)
	navLease    string    // that navigation was the user's, in control (its lease)
	sid         string    // the launcher's session on it ("": none yet)
	world       int64     // the launcher's isolated world there (0: none)
}

// callWait is how long a command to Chrome may take (tests shrink it).
var callWait = 3 * time.Second

// browserView is the launcher's view of its browser.
type browserView struct {
	chrome     string
	defW, defH int
	hub        *sidecar.Hub
	log        *actionLog
	now        func() time.Time

	mu      sync.Mutex
	sess    *cdpSession
	targets map[string]*pageTarget
	seq     int64
	synced  bool
	acted   string // the page the agent last acted on
	// shots: a <select>'s list is open on shotsFor until shotsUntil
	shotsFor   string
	shotsUntil time.Time
	shotNow    bool
	saw        map[string]time.Time // dialogs and downloads already said (both sessions see them)
	cast       castState
	frames     chan castFrame
	wake       chan struct{}
	// capMu: one capture at a time (a new viewer's waits for the last one's stop)
	capMu      sync.Mutex
	lookups    chan struct{}
	typingLine *logLine // the last typing run's line (mu)
	// ctl: take control (control.go); dialogs: the JavaScript dialogs open, by page (the
	// launcher's own session sees those of the page it shows)
	ctl     ctlState
	dialogs map[string]*sidecar.BrowserDialog
	// the page's own lines (pageLine)
	pageTokens float64
	pageLast   time.Time
	pageMore   int
}

// castState is the picture being sent (mu).
type castState struct {
	target, sid string
	w, h        int // the frames' pixels
	cssW, cssH  int // the page's CSS pixels
	n           int64
	hidden      bool
}

type castFrame struct {
	sid  string
	data string // a screencast frame's base64
	jpeg []byte // a held picture's bytes
	cssW int
	cssH int
}

func newBrowserView(chrome string, w, h int) *browserView {
	v := &browserView{chrome: chrome, defW: w, defH: h, now: time.Now, targets: map[string]*pageTarget{},
		saw: map[string]time.Time{}, dialogs: map[string]*sidecar.BrowserDialog{}, frames: make(chan castFrame, 2), wake: make(chan struct{}, 1),
		lookups: make(chan struct{}, lookupsMax), pageTokens: pageBurst}
	v.hub = sidecar.NewHub(v.capture, v.metaRecord)
	v.log = newActionLog(v.hub.Log)
	v.log.onTick = v.pageMoreSaid
	return v
}

func (v *browserView) poke() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}

// ---------- the launcher's session ----------

// run keeps the launcher's session to Chrome (addr: its debugging port) until ctx ends.
func (v *browserView) run(ctx context.Context, addr string) {
	stop := make(chan struct{})
	defer close(stop)
	go v.log.run(stop)
	for ctx.Err() == nil {
		if err := v.connect(ctx, addr); err == nil {
			v.mu.Lock()
			s := v.sess
			v.mu.Unlock()
			select {
			case <-s.Done():
			case <-ctx.Done():
				s.Close()
			}
			v.mu.Lock()
			v.sess, v.synced = nil, false
			clear(v.targets) // (the next session's discovery says the ones still there)
			clear(v.dialogs)
			v.cast.sid = ""
			v.ctl.keys, v.ctl.buttons, v.ctl.btnSid, v.ctl.touchSid = map[string]string{}, 0, "", "" // (gone with Chrome's session)
			v.mu.Unlock()
			v.poke()
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (v *browserView) connect(ctx context.Context, addr string) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	bv, err := browserVersion(cctx, addr)
	if err != nil {
		return err
	}
	c, err := dialCDP(cctx, bv.WS)
	if err != nil {
		return err
	}
	s := newSession(c, v.event)
	v.mu.Lock()
	v.sess = s
	v.mu.Unlock()
	if err := s.call(cctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil); err != nil {
		s.Close()
		return err
	}
	v.mu.Lock()
	v.synced = true // (the pages there already were said by the call's events: no line for them)
	v.mu.Unlock()
	v.poke()
	return nil
}

func (v *browserView) session() *cdpSession {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.sess
}

type targetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	URL      string `json:"url"`
	Title    string `json:"title"`
	OpenerID string `json:"openerId"`
}

// event is one of Chrome's events on the launcher's session (on its reading goroutine).
func (v *browserView) event(ev cdpEvent) {
	switch ev.Method {
	case "Target.targetCreated", "Target.targetInfoChanged":
		var p struct {
			TargetInfo targetInfo `json:"targetInfo"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.TargetInfo.Type == "page" {
			v.targetInfo(p.TargetInfo, ev.Method == "Target.targetCreated")
		}
	case "Target.targetDestroyed", "Target.targetCrashed":
		var p struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			v.targetGone(p.TargetID, ev.Method == "Target.targetCrashed")
		}
	case "Target.detachedFromTarget":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			v.mu.Lock()
			for _, t := range v.targets {
				if t.sid == p.SessionID {
					t.sid, t.world = "", 0
				}
			}
			if v.cast.sid == p.SessionID {
				v.cast.sid = ""
			}
			v.mu.Unlock()
			v.poke()
		}
	case "Page.screencastFrame":
		var p struct {
			Data      string `json:"data"`
			SessionID int64  `json:"sessionId"`
			Metadata  struct {
				DeviceWidth  float64 `json:"deviceWidth"`
				DeviceHeight float64 `json:"deviceHeight"`
			} `json:"metadata"`
		}
		if json.Unmarshal(ev.Params, &p) != nil {
			return
		}
		if s := v.session(); s != nil { // (acked at once, whatever becomes of it: Chrome waits for it)
			s.notify(ev.SessionID, "Page.screencastFrameAck", map[string]any{"sessionId": p.SessionID})
		}
		f := castFrame{sid: ev.SessionID, data: p.Data, cssW: int(math.Round(p.Metadata.DeviceWidth)), cssH: int(math.Round(p.Metadata.DeviceHeight))}
		select { // (newest wins)
		case v.frames <- f:
		default:
			select {
			case <-v.frames:
			default:
			}
			select {
			case v.frames <- f:
			default:
			}
		}
	case "Page.screencastVisibilityChanged":
		var p struct {
			Visible bool `json:"visible"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			v.mu.Lock()
			if v.cast.sid == ev.SessionID {
				v.cast.hidden = !p.Visible
			}
			v.mu.Unlock()
			v.poke()
		}
	case "Page.javascriptDialogOpening":
		var p struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			target := v.targetOfSession(ev.SessionID)
			v.dialog(target, p.Type, p.Message)
			v.dialogOpen(target, &sidecar.BrowserDialog{Type: p.Type, Text: sidecar.PlainText(p.Message, sidecar.BrowserTextMax)})
		}
	case "Page.javascriptDialogClosed":
		v.dialogOpen(v.targetOfSession(ev.SessionID), nil)
	case "Page.downloadWillBegin", "Browser.downloadWillBegin":
		var p struct {
			GUID string `json:"guid"`
			Name string `json:"suggestedFilename"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			v.download(p.GUID, p.Name)
		}
	}
}

func (v *browserView) targetOfSession(sid string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, t := range v.targets {
		if t.sid == sid && sid != "" {
			return t.id
		}
	}
	return ""
}

func (v *browserView) targetInfo(ti targetInfo, created bool) {
	v.mu.Lock()
	t := v.targets[ti.TargetID]
	if t == nil {
		if len(v.targets) >= maxTargets || ti.TargetID == "" {
			v.mu.Unlock()
			return
		}
		v.seq++
		t = &pageTarget{id: ti.TargetID, seq: v.seq}
		v.targets[ti.TargetID] = t
		created = true
		v.openedLocked(ti.TargetID, ti.OpenerID)
	}
	shown := shownURL(ti.URL)
	t.addr, t.title = shown, shownTitle(ti.Title, ti.URL)
	synced := v.synced
	nav := shown != "" && shown != "about:blank" && shown != t.shownURL
	byAgent, lease := false, ""
	if nav {
		t.shownURL = shown
		// (the agent's own navigation is always said: a page's flood doesn't count it away)
		byAgent = !t.navAt.IsZero() && v.now().Sub(t.navAt) < navWait
		if byAgent {
			lease = t.navLease
		}
		t.navAt, t.navLease = time.Time{}, ""
	}
	isCast := v.cast.target == ti.TargetID
	v.mu.Unlock()
	if !synced {
		return
	}
	if created {
		v.pageLine(sidecar.BrowserAction{Kind: "tab", Text: "opened a tab"})
		v.hub.MetaChanged() // (the count of tabs)
		v.poke()
	}
	a := sidecar.BrowserAction{Kind: "navigate", Text: "went to " + shown, URL: shown}
	if lease != "" {
		a.By, a.Lease = "user", lease
	}
	if nav && byAgent {
		v.log.add(&logLine{a: a, ready: true}, 1)
	} else if nav {
		v.pageLine(a)
	}
	if isCast {
		v.hub.MetaChanged()
	}
}

func (v *browserView) targetGone(id string, crashed bool) {
	v.mu.Lock()
	t := v.targets[id]
	if t == nil {
		v.mu.Unlock()
		return
	}
	title := t.title
	if !crashed {
		delete(v.targets, id)
		delete(v.dialogs, id)
		v.goneLocked(id)
		if v.acted == id {
			v.acted = ""
		}
	}
	synced := v.synced
	v.mu.Unlock()
	if !synced {
		return
	}
	text := "closed a tab"
	if crashed {
		text = "a tab crashed"
	}
	if title = sidecar.PlainText(title, 80); title != "" {
		text += ": " + title
	}
	v.pageLine(sidecar.BrowserAction{Kind: "tab", Text: text})
	v.hub.MetaChanged()
	v.poke()
}

// pageLine says a line a page can cause by itself, at most pageRate a second on average.
func (v *browserView) pageLine(a sidecar.BrowserAction) {
	v.mu.Lock()
	if v.pageTake(); v.pageTokens < 1 {
		v.pageMore++
		v.mu.Unlock()
		return
	}
	v.pageTokens--
	more := v.pageMore
	v.pageMore = 0
	v.mu.Unlock()
	v.saidMore(more)
	v.log.add(&logLine{a: a, ready: true}, 1)
}

// pageTake fills the page's lines' bucket (mu).
func (v *browserView) pageTake() {
	now := v.now()
	v.pageTokens = min(pageBurst, v.pageTokens+now.Sub(v.pageLast).Seconds()*pageRate)
	v.pageLast = now
}

func (v *browserView) saidMore(n int) {
	if n > 0 {
		v.log.add(&logLine{a: sidecar.BrowserAction{Kind: "more", Text: fmt.Sprintf("…and %d more", n)}, ready: true}, 1)
	}
}

// pageMoreSaid says the count of the page's lines held back, once there is room for a line
// (the log's tick: no later line of the page's is needed for it).
func (v *browserView) pageMoreSaid() {
	v.mu.Lock()
	more := 0
	if v.pageTake(); v.pageMore > 0 && v.pageTokens >= 1 {
		v.pageTokens--
		more, v.pageMore = v.pageMore, 0
	}
	v.mu.Unlock()
	v.saidMore(more)
}

// navigated: the agent sent a page somewhere (its next address is the agent's doing).
func (v *browserView) navigated(target string) { v.navigatedBy(target, "") }

// navigatedBy: the agent or the user in control (lease) sent a page somewhere.
func (v *browserView) navigatedBy(target, lease string) {
	v.actedOn(target)
	v.mu.Lock()
	if t := v.targets[target]; t != nil {
		t.navAt, t.navLease = v.now(), lease
	}
	v.mu.Unlock()
}

// look gives a line its label from a lookup of its own, when there is room for one more.
func (v *browserView) look(l *logLine, target, expr string, then func(*fieldLabel)) {
	v.log.looking(l)
	select {
	case v.lookups <- struct{}{}:
	default:
		v.log.labelled(l, nil)
		return
	}
	go func() {
		var f *fieldLabel
		defer func() {
			if recover() != nil { // (whatever a page answers, the launcher goes on)
				f = nil
			}
			<-v.lookups
			v.log.labelled(l, f)
			if v.log.takeAgain(l) { // (the run grew while this look was under way)
				v.look(l, target, expr, then)
			}
		}()
		if f = v.lookup(target, expr); f != nil && then != nil {
			then(f)
		}
	}()
}

// ---------- what the agent did (agent.go) ----------

// actedOn: the agent sent an input or a navigation to a page (the one the cast shows).
func (v *browserView) actedOn(target string) {
	if target == "" || len(target) > targetIDMax {
		return
	}
	v.mu.Lock()
	if v.acted != target {
		v.acted = target
		defer v.poke()
	}
	v.shotsUntil = time.Time{} // (a <select>'s list closes with the next action elsewhere)
	v.mu.Unlock()
}

// framePoint is a page's CSS point in the pixels of the frames that show it.
func (v *browserView) framePoint(target string, x, y float64) (*int, *int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	t := v.targets[target]
	if t == nil { // (a page nobody knows: no ring, the picture may be another's)
		return nil, nil
	}
	w, h := v.defW, v.defH
	if t.cssW > 0 {
		w, h = t.cssW, t.cssH
	}
	if v.cast.target == target && v.cast.cssW > 0 {
		w, h = v.cast.cssW, v.cast.cssH
	}
	s := 1.0
	if long := max(w, h); long > maxEdge {
		s = float64(maxEdge) / float64(long)
	}
	if math.IsNaN(x) || math.IsNaN(y) || x < 0 || y < 0 || x > float64(w) || y > float64(h) {
		return nil, nil
	}
	fx, fy := int(math.Round(x*s)), int(math.Round(y*s))
	return &fx, &fy
}

func (v *browserView) click(target string, x, y float64, verb string) {
	v.clickBy(target, x, y, verb, "")
}

// by is a line's mark: the agent's (""), or the user's in control (its lease).
func by(a sidecar.BrowserAction, lease string) sidecar.BrowserAction {
	if lease != "" {
		a.By, a.Lease = "user", lease
	}
	return a
}

// clickBy: a click at a page's CSS point, the agent's or the user's (lease).
func (v *browserView) clickBy(target string, x, y float64, verb, lease string) {
	v.actedOn(target)
	fx, fy := v.framePoint(target, x, y)
	l := v.log.add(&logLine{a: by(sidecar.BrowserAction{Kind: "click", X: fx, Y: fy}, lease), render: clickText(verb)}, 1)
	if l == nil {
		return
	}
	v.look(l, target, fmt.Sprintf("(%s)(%g,%g)", jsAt, x, y), func(f *fieldLabel) {
		if f.Select {
			v.mu.Lock()
			v.shotsFor, v.shotsUntil = target, v.now().Add(selectShots)
			v.mu.Unlock()
			v.poke()
		}
	})
}

// typed: keys typed into a page. A run's field is looked at as it starts and again as it
// grows (one look at a time), so a page that moves the focus from a password field to
// another (or back) can't put a password's count under the other's name: any look that sees
// a password field, or the page's input into one since the run began, keeps the count out.
func (v *browserView) typed(target string, n int) { v.typing(target, n, "", false) }

// typedBy: the user in control typed (or pasted) into a page: its line has no count.
func (v *browserView) typedBy(target, lease string, paste bool) { v.typing(target, 1, lease, paste) }

func (v *browserView) typing(target string, n int, lease string, paste bool) {
	v.actedOn(target)
	key := "type/" + target
	if lease != "" {
		key = "utype/" + lease + "/" + strconvBool(paste) + "/" + target
	}
	l := v.log.add(&logLine{a: by(sidecar.BrowserAction{Kind: "type"}, lease), key: key, render: typeText, user: lease != "", paste: paste}, n)
	v.mu.Lock()
	if l != nil {
		v.typingLine = l
	} else {
		l = v.typingLine
	}
	v.mu.Unlock()
	if l == nil || l.key != key || !v.log.relook(l) {
		return
	}
	v.look(l, target, "("+jsFocus+")()", nil)
}

func strconvBool(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (v *browserView) key(target, name string) { v.keyBy(target, name, "") }

func (v *browserView) keyBy(target, name, lease string) {
	v.actedOn(target)
	v.log.add(&logLine{a: by(sidecar.BrowserAction{Kind: "key"}, lease), key: "key/" + lease + "/" + target + "/" + name, render: keyText(name), ready: true}, 1)
}

func (v *browserView) scroll(target string, dx, dy float64) { v.scrollBy(target, dx, dy, "") }

func (v *browserView) scrollBy(target string, dx, dy float64, lease string) {
	v.actedOn(target)
	dir := "down"
	switch {
	case math.Abs(dx) > math.Abs(dy) && dx > 0:
		dir = "right"
	case math.Abs(dx) > math.Abs(dy):
		dir = "left"
	case dy < 0:
		dir = "up"
	}
	v.log.add(&logLine{a: by(sidecar.BrowserAction{Kind: "scroll", Text: "scrolled " + dir}, lease), key: "scroll/" + lease + "/" + target + "/" + dir, ready: true}, 1)
}

func (v *browserView) script(target string) {
	v.log.add(&logLine{a: sidecar.BrowserAction{Kind: "script"}, key: "script/" + target, render: countText("ran a script", "scripts run"), ready: true}, 1)
}

func (v *browserView) shot(target string) {
	v.log.add(&logLine{a: sidecar.BrowserAction{Kind: "shot"}, key: "shot/" + target, render: countText("took a screenshot", "screenshots taken"), ready: true}, 1)
}

// unread: n of the agent's commands the launcher couldn't read (agent.go), said as a count.
func (v *browserView) unread(n int) {
	v.log.add(&logLine{a: sidecar.BrowserAction{Kind: "more"}, key: "unread",
		render: countText("a command the log couldn't read", "commands the log couldn't read"), ready: true}, n)
}

// seen: a dialog or download both sessions report is said once.
func (v *browserView) seen(key string, within time.Duration) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	if t, ok := v.saw[key]; ok && now.Sub(t) < within {
		return true
	}
	if len(v.saw) >= sawMax {
		clear(v.saw)
	}
	v.saw[key] = now
	return false
}

func (v *browserView) dialog(target, typ, message string) {
	// (the agent's session and the launcher's see one dialog: said once, whichever names
	// its page)
	text := dialogText(typ, message) // (clipped: the key too, a page's text may be megabytes)
	if v.seen("dialog/"+text, 3*time.Second) {
		return
	}
	v.pageLine(sidecar.BrowserAction{Kind: "dialog", Text: text})
}

func (v *browserView) download(guid, name string) {
	if guid == "" || len(guid) > 64 || v.seen("download/"+guid, time.Hour) {
		return
	}
	text := "started a download"
	if n := sidecar.PlainText(name, 120); n != "" {
		text += ": " + n
	}
	v.pageLine(sidecar.BrowserAction{Kind: "download", Text: text})
}

// blocked: the chat's network refused a host the browser asked for (the manager says it,
// coalesced: refusals.go).
func (v *browserView) blocked(host, reason string, more int) {
	text := "blocked " + host
	if more > 0 {
		text = fmt.Sprintf("blocked %d more hosts", more)
	} else if reason != "" {
		text += " · " + reason
	}
	v.log.add(&logLine{a: sidecar.BrowserAction{Kind: "blocked", Text: text}, ready: true}, 1)
}

func (v *browserView) viewport(target string, w, h int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if t := v.targets[target]; t != nil {
		if w < minSide || h < minSide || w > maxSide || h > maxSide {
			w, h = 0, 0
		}
		t.cssW, t.cssH = w, h
	}
}

// shotSoon asks for one screenshot of the page shown, now (after an input the launcher
// sends: take control's clicks).
func (v *browserView) shotSoon() {
	v.mu.Lock()
	v.shotNow = true
	v.mu.Unlock()
	v.poke()
}

// ---------- labels ----------

// jsDescribe names an element the way a line says it: its accessible name (aria-label, the
// elements aria-labelledby names, its <label>), a button's value or an image's alt, else its
// text when it is short, else its title; never a field's value, an editable element's text
// or the text of an element with an editable one inside (what was typed). A field whose
// autocomplete names a password is a password field whatever its type (one being shown).
const jsDescribe = `function(t){const clip=s=>(s||'').replace(/\s+/g,' ').trim().slice(0,80);` +
	`const tag=t.tagName.toLowerCase(),type=(t.getAttribute('type')||'').toLowerCase(),edit=t.isContentEditable;` +
	`let n=t.getAttribute('aria-label')||'';` +
	`if(!n){const lb=t.getAttribute('aria-labelledby');if(lb)n=lb.split(/\s+/).map(i=>{const x=document.getElementById(i);return x?x.textContent:''}).join(' ')}` +
	`if(!n&&t.labels&&t.labels.length)n=t.labels[0].textContent;` +
	`if(!n){if(tag==='input'){if(['submit','button','reset'].includes(type))n=t.value;else if(type==='image')n=t.alt;else n=t.placeholder||''}` +
	`else if(tag==='textarea')n=t.placeholder||'';` +
	`else if(tag!=='select'&&!edit&&t.textContent.length<2000&&!t.querySelector('[contenteditable]:not([contenteditable=false])'))n=t.innerText}` +
	`if(!n)n=t.getAttribute('alt')||t.getAttribute('title')||'';` +
	`return {name:clip(n),tag,id:clip(t.id),field:clip(t.getAttribute('name')),password:tag==='input'&&(type==='password'||/password/i.test(t.getAttribute('autocomplete')||'')),select:tag==='select'}}`

// jsTrack puts the launcher's listener on the page once (in its own world: the page can't
// see or change it): the time a password field last got input, so a look after a page moved
// the focus on still knows (fieldLabel.PwAgo). fresh: put there by this look.
const jsTrack = `let fresh=false;if(globalThis.__sbPw===undefined){fresh=true;globalThis.__sbPw=-1;` +
	`const pw=t=>!!t&&t.tagName==='INPUT'&&((t.getAttribute('type')||'').toLowerCase()==='password'||/password/i.test(t.getAttribute('autocomplete')||''));` +
	`const on=e=>{const t=e.composedPath?e.composedPath()[0]:e.target;if(pw(t))globalThis.__sbPw=Date.now()};` +
	`for(const k of ['keydown','beforeinput','input'])document.addEventListener(k,on,true)}`

// jsAt describes the element at a point (its clickable ancestor).
const jsAt = `function(x,y){` + jsTrack + `;const d=` + jsDescribe + `;const e=document.elementFromPoint(x,y);if(!e)return null;` +
	`if(e.tagName==='IFRAME'||e.tagName==='FRAME')return {tag:'iframe',frame:true};` +
	`return d(e.closest('a,button,input,select,textarea,label,summary,option,[role=button],[role=link],[role=menuitem],[role=tab],[role=checkbox],[role=radio],[role=option],[role=switch]')||e)}`

// jsFocus describes the focused field, with what the listener saw of password input.
const jsFocus = `function(){` + jsTrack + `;const d=` + jsDescribe + `;let e=document.activeElement;` +
	`while(e&&e.shadowRoot&&e.shadowRoot.activeElement)e=e.shadowRoot.activeElement;` +
	`const r=(!e||e===document.body||e===document.documentElement)?{none:true}:(e.tagName==='IFRAME'||e.tagName==='FRAME')?{tag:'iframe',frame:true}:d(e);` +
	`r.pw_ago=globalThis.__sbPw<0?-1:Math.max(0,Date.now()-globalThis.__sbPw);r.fresh=fresh;` +
	`r.has_pw=!!document.querySelector('input[type=password i],input[autocomplete*=password i]');return r}`

// lookup evaluates expr in the launcher's isolated world on a page (nil: no answer).
func (v *browserView) lookup(target, expr string) *fieldLabel {
	if target == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), labelWait)
	defer cancel()
	var f *fieldLabel
	for try := 0; try < 2; try++ {
		sid, world, err := v.world(ctx, target)
		if err != nil {
			return nil
		}
		var r struct {
			Result struct {
				Value json.RawMessage `json:"value"`
			} `json:"result"`
			Exception json.RawMessage `json:"exceptionDetails"`
		}
		err = v.session().call(ctx, sid, "Runtime.evaluate", map[string]any{"expression": expr, "contextId": world, "returnByValue": true, "silent": true}, &r)
		var ce *cdpError
		if errors.As(err, &ce) { // (the world went with a navigation: made again once)
			v.mu.Lock()
			if t := v.targets[target]; t != nil && t.world == world {
				t.world = 0
			}
			v.mu.Unlock()
			continue
		}
		if err != nil || r.Exception != nil || json.Unmarshal(r.Result.Value, &f) != nil {
			return nil
		}
		return f
	}
	return nil
}

// attach is the launcher's session on a page (attached once).
func (v *browserView) attach(ctx context.Context, target string) (string, error) {
	s := v.session()
	if s == nil {
		return "", errSessionClosed
	}
	v.mu.Lock()
	t := v.targets[target]
	if t == nil {
		v.mu.Unlock()
		return "", errors.New("no such page")
	}
	if t.sid != "" {
		sid := t.sid
		v.mu.Unlock()
		return sid, nil
	}
	v.mu.Unlock()
	var r struct {
		SessionID string `json:"sessionId"`
	}
	if err := s.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &r); err != nil {
		return "", err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if t := v.targets[target]; t != nil {
		if t.sid != "" { // (another attached meanwhile: that one is kept)
			go s.notify("", "Target.detachFromTarget", map[string]any{"sessionId": r.SessionID})
			return t.sid, nil
		}
		t.sid = r.SessionID
	}
	return r.SessionID, nil
}

// world is the launcher's isolated world in a page's main frame (a page's target id is its
// main frame's id), made once per document.
func (v *browserView) world(ctx context.Context, target string) (string, int64, error) {
	sid, err := v.attach(ctx, target)
	if err != nil {
		return "", 0, err
	}
	v.mu.Lock()
	if t := v.targets[target]; t != nil && t.world != 0 {
		w := t.world
		v.mu.Unlock()
		return sid, w, nil
	}
	v.mu.Unlock()
	var r struct {
		ID int64 `json:"executionContextId"`
	}
	if err := v.session().call(ctx, sid, "Page.createIsolatedWorld", map[string]any{"frameId": target, "worldName": worldName}, &r); err != nil {
		return "", 0, err
	}
	v.mu.Lock()
	if t := v.targets[target]; t != nil {
		t.world = r.ID
	}
	v.mu.Unlock()
	return sid, r.ID, nil
}

// ---------- the picture ----------

// castTarget is the page to show: while the user is in control, the last page of control's
// chain still there (control.go); else the one the agent last acted on, else the newest.
func (v *browserView) castTarget() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ctl.held {
		for i := len(v.ctl.chain) - 1; i >= 0; i-- {
			if _, ok := v.targets[v.ctl.chain[i]]; ok {
				return v.ctl.chain[i]
			}
		}
	}
	return v.castTargetLocked()
}

// castTargetLocked is castTarget without control's chain (mu held).
func (v *browserView) castTargetLocked() string {
	if _, ok := v.targets[v.acted]; ok {
		return v.acted
	}
	best, seq := "", int64(-1)
	for id, t := range v.targets {
		if t.seq > seq {
			best, seq = id, t.seq
		}
	}
	return best
}

// shownTitle is a page's title as viewers see it. A page without a title of its own has its
// address as its title in Chrome's target list: that isn't shown, since it holds what
// shownURL leaves out. Chrome writes it for reading (measured, Chrome 159:
// http://user:pw@127.0.0.1:38211/a%20b.html?token=s3cret&x=%C3%A9#frag has the title
// "127.0.0.1:38211/a b.html?token=s3cret&x=é#frag"): no scheme, no user, escapes decoded, a
// host in its own letters. So a title that looks like the page's address in any of these
// ways isn't shown.
func shownTitle(title, rawURL string) string {
	if title == "" || title == rawURL || title == "about:blank" || len(rawURL) > addrMax {
		return ""
	}
	title = title[:min(len(title), addrMax)]
	if _, rest, ok := strings.Cut(rawURL, "://"); ok && title == rest {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil { // (an address Go can't read: a title with an address's marks isn't shown)
		if strings.ContainsAny(title, "?#") || strings.Contains(title, "://") {
			return ""
		}
		return sidecar.PlainText(title, sidecar.BrowserTextMax)
	}
	t := strings.TrimPrefix(title, u.Scheme+"://")
	if rest, ok := strings.CutPrefix(t, u.Host); ok && u.Host != "" && (rest == "" || strings.ContainsRune("/?#", rune(rest[0]))) {
		return "" // (it starts as the address does)
	}
	says := func(s string) bool { return len(s) >= 4 && strings.Contains(title, s) }
	if q, _ := url.QueryUnescape(u.RawQuery); says(u.RawQuery) || says(q) {
		return "" // (a title that says the address's query: not shown either)
	}
	for _, kv := range strings.Split(u.RawQuery, "&") { // (or one of its names, as an address has it)
		k, _, _ := strings.Cut(kv, "=")
		if k, err := url.QueryUnescape(k); err == nil && k != "" && (strings.Contains(title, "?"+k+"=") || strings.Contains(title, "&"+k+"=")) {
			return ""
		}
	}
	if says("#"+u.Fragment) || says("#"+u.EscapedFragment()) {
		return ""
	}
	return sidecar.PlainText(title, sidecar.BrowserTextMax)
}

// tabs counts the browser's pages.
func (v *browserView) tabsLocked() int { return len(v.targets) }

// metaRecord is the M record's payload.
func (v *browserView) metaRecord(viewers int) []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	m := sidecar.BrowserMeta{Width: v.cast.w, Height: v.cast.h, CSSWidth: v.cast.cssW, CSSHeight: v.cast.cssH,
		Tabs: v.tabsLocked(), Chrome: v.chrome, MaxFPS: castFPS, Viewers: viewers, N: v.cast.n}
	if t := v.targets[v.cast.target]; t != nil {
		m.URL, m.Title = t.addr, t.title
	}
	m.Dialog = v.dialogs[v.cast.target]
	b, _ := json.Marshal(m)
	return b
}

// frameSize is the frames' size for a page of cssW × cssH (the long edge at most maxEdge).
func frameSize(cssW, cssH int) (int, int) {
	if long := max(cssW, cssH); long > maxEdge {
		return cssW * maxEdge / long, cssH * maxEdge / long
	}
	return cssW, cssH
}

// castRun is one capture's (Hub's capture: while anyone watches) own state.
type castRun struct {
	v          *browserView
	ctx        context.Context
	bucket     *sidecar.Bucket
	lastSum    uint64
	lastChange time.Time
	every      int       // everyNthFrame now (0: no screencast)
	lastFrame  time.Time // the screencast's last frame
	inWindow   int       // its frames since winStart
	winStart   time.Time
	nextShot   time.Time
	lastInfo   time.Time
	switched   time.Time
	shot       bool // the last poll took the picture from screenshots
	// held: the newest picture not sent yet (over the stream's cap or its rate), sent by a
	// later poll: a page that then stands still sends no other
	held    *castFrame
	fps     float64 // frames that may go now (castFPS a second, castBurst at once)
	fpsLast time.Time
}

// capture shows the page while anyone watches (ctx ends when nobody does).
func (v *browserView) capture(ctx context.Context, gen int) {
	// (one at a time: the last capture's stop of the screencast, sent as its viewer left,
	// must not land after this one's start)
	v.capMu.Lock()
	defer v.capMu.Unlock()
	r := &castRun{v: v, ctx: ctx, bucket: sidecar.NewBucket(v.now()), fps: castBurst}
	tick := time.NewTicker(castTick)
	defer tick.Stop()
	defer r.stop()
	for {
		r.follow()
		select {
		case <-ctx.Done():
			return
		case f := <-v.frames:
			r.screencastFrame(f)
		case <-v.wake:
		case <-tick.C:
			r.poll()
		}
	}
}

func (r *castRun) call(sid, method string, params, result any) error {
	s := r.v.session()
	if s == nil {
		return errSessionClosed
	}
	ctx, cancel := context.WithTimeout(r.ctx, callWait)
	defer cancel()
	return s.call(ctx, sid, method, params, result)
}

// follow moves the cast to the page it should show (at most once a second, unless the one
// shown went).
func (r *castRun) follow() {
	v := r.v
	want := v.castTarget()
	now := v.now()
	v.mu.Lock()
	cur, sid := v.cast.target, v.cast.sid
	_, curThere := v.targets[cur]
	held := v.ctl.held
	v.mu.Unlock()
	if want == cur && (sid != "" || want == "") {
		return
	}
	// (the user's own switches, to a pop-up and back, aren't held back)
	if want != cur && curThere && sid != "" && now.Sub(r.switched) < castSwitch && !held {
		return
	}
	if want == cur && now.Sub(r.switched) < castSwitch { // (its session couldn't be had: not tried at every tick)
		return
	}
	r.stop()
	r.switched = now
	v.mu.Lock()
	if v.ctl.held && want != cur { // (keys and buttons held on the page left are let go there)
		v.letGoLocked()
	}
	v.cast = castState{target: want, n: v.cast.n + 1}
	t := v.targets[want]
	if t != nil {
		w, h := t.cssW, t.cssH
		if w == 0 {
			w, h = v.defW, v.defH
		}
		v.cast.cssW, v.cast.cssH = w, h
		v.cast.w, v.cast.h = frameSize(w, h)
	}
	v.mu.Unlock()
	v.hub.NewPicture()
	r.lastSum, r.lastChange = 0, now
	if want != "" {
		ctx, cancel := context.WithTimeout(r.ctx, callWait)
		nsid, err := v.attach(ctx, want)
		cancel()
		if err == nil {
			_ = r.call(nsid, "Page.enable", nil, nil) // (its dialogs and downloads reach this session too)
			v.mu.Lock()
			if v.cast.target == want {
				v.cast.sid = nsid
			}
			v.mu.Unlock()
			r.start(1)
		}
	}
	v.hub.MetaChanged() // (the new page's M before its first frame)
}

// start (re)starts the screencast at every n-th frame.
func (r *castRun) start(n int) {
	r.v.mu.Lock()
	sid := r.v.cast.sid
	r.v.mu.Unlock()
	if sid == "" {
		return
	}
	if r.every != 0 {
		_ = r.call(sid, "Page.stopScreencast", nil, nil)
	}
	if err := r.call(sid, "Page.startScreencast", map[string]any{"format": "jpeg", "quality": jpegQuality,
		"maxWidth": maxEdge, "maxHeight": maxEdge, "everyNthFrame": n}, nil); err != nil {
		r.every = 0
		return
	}
	r.every, r.lastFrame, r.inWindow, r.winStart = n, r.v.now(), 0, r.v.now()
}

// stop ends the screencast of the page shown.
func (r *castRun) stop() {
	r.v.mu.Lock()
	sid := r.v.cast.sid
	r.v.mu.Unlock()
	// (always: a start whose answer didn't come in time may have started it all the same)
	if s := r.v.session(); sid != "" && s != nil {
		s.notify(sid, "Page.stopScreencast", nil)
	}
	r.every, r.held = 0, nil
}

// shooting: the picture comes from screenshots now (a hidden page, an open <select>).
func (r *castRun) shooting() bool {
	v := r.v
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cast.hidden || v.cast.target != "" && v.shotsFor == v.cast.target && v.now().Before(v.shotsUntil)
}

func (r *castRun) screencastFrame(f castFrame) {
	v := r.v
	v.mu.Lock()
	ours := f.sid != "" && f.sid == v.cast.sid
	v.mu.Unlock()
	if !ours || r.shooting() {
		return
	}
	now := v.now()
	r.lastFrame = now
	r.inWindow++
	b, err := base64.StdEncoding.DecodeString(f.data)
	if err != nil {
		return
	}
	r.offerJPEG(b, f.cssW, f.cssH)
}

// poll takes the screenshots the picture needs and steps the screencast's rate.
func (r *castRun) poll() {
	v := r.v
	now := v.now()
	v.mu.Lock()
	sid, target, shotNow := v.cast.sid, v.cast.target, v.shotNow
	v.shotNow = false
	v.mu.Unlock()
	if sid == "" {
		return
	}
	if h := r.held; h != nil {
		r.held = nil
		if h.sid == sid {
			r.offerJPEG(h.jpeg, h.cssW, h.cssH)
		}
	}
	shooting := r.shooting()
	if r.shot && !shooting && r.every != 0 { // (the screencast again: its start sends the page as it is now)
		r.start(1)
	}
	r.shot = shooting
	if shotNow || shooting && !now.Before(r.nextShot) {
		r.screenshot(sid)
		every := shotFast
		if now.Sub(r.lastChange) > shotStill {
			every = shotSlow
		}
		r.nextShot = now.Add(every)
	} else if !shooting {
		switch {
		case r.every == 0:
			r.start(1)
		case r.every == 1 && now.Sub(r.winStart) >= time.Second:
			if r.inWindow >= castBusy {
				r.start(castEvery)
			}
			r.inWindow, r.winStart = 0, now
		case r.every > 1 && now.Sub(r.lastFrame) >= castQuiet:
			r.start(1) // (the new start sends the page as it is: what every sixth frame missed)
		}
	}
	if now.Sub(r.lastInfo) >= infoEvery {
		r.lastInfo = now
		var ti struct {
			TargetInfo targetInfo `json:"targetInfo"`
		}
		if r.call("", "Target.getTargetInfo", map[string]any{"targetId": target}, &ti) == nil && ti.TargetInfo.TargetID == target {
			addr, title := shownURL(ti.TargetInfo.URL), shownTitle(ti.TargetInfo.Title, ti.TargetInfo.URL)
			v.mu.Lock()
			t := v.targets[target]
			changed := t != nil && (t.title != title || t.addr != addr)
			if changed {
				t.title, t.addr = title, addr
			}
			v.mu.Unlock()
			if changed {
				v.hub.MetaChanged()
			}
		}
	}
}

// screenshot takes one picture of the page shown.
func (r *castRun) screenshot(sid string) {
	v := r.v
	var lm struct {
		CSS struct {
			W float64 `json:"clientWidth"`
			H float64 `json:"clientHeight"`
		} `json:"cssVisualViewport"`
	}
	if r.call(sid, "Page.getLayoutMetrics", nil, &lm) != nil {
		return
	}
	cw, ch := int(math.Round(lm.CSS.W)), int(math.Round(lm.CSS.H))
	if cw < 1 || ch < 1 {
		return
	}
	p := map[string]any{"format": "jpeg", "quality": jpegQuality, "optimizeForSpeed": true}
	if long := max(cw, ch); long > maxEdge {
		p["clip"] = map[string]any{"x": 0, "y": 0, "width": cw, "height": ch, "scale": float64(maxEdge) / float64(long)}
	}
	var shot struct {
		Data string `json:"data"`
	}
	if r.call(sid, "Page.captureScreenshot", p, &shot) != nil {
		return
	}
	b, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return
	}
	v.mu.Lock()
	still := sid == v.cast.sid
	v.mu.Unlock()
	if still {
		r.offerJPEG(b, cw, ch)
	}
}

// offerJPEG sends a JPEG of the page shown: a new size first in an M record (a new picture
// number); a picture like the last one isn't sent again; the bucket holds the stream under
// its cap and the frames under castFPS a second, and a picture that must wait is held for
// the next poll (the newest only).
func (r *castRun) offerJPEG(b []byte, cssW, cssH int) {
	v := r.v
	r.held = nil
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 {
		return
	}
	now := v.now()
	v.mu.Lock()
	changed := cfg.Width != v.cast.w || cfg.Height != v.cast.h || cssW > 0 && (cssW != v.cast.cssW || cssH != v.cast.cssH)
	if changed {
		v.cast.w, v.cast.h = cfg.Width, cfg.Height
		if cssW > 0 {
			v.cast.cssW, v.cast.cssH = cssW, cssH
		}
		v.cast.n++
		if v.ctl.held { // (the user's "up" for the old picture is dropped: nothing stays held down)
			v.letGoLocked()
		}
	}
	v.mu.Unlock()
	if changed {
		v.hub.MetaChanged()
	}
	h := fnv.New64a()
	h.Write(b)
	sum := h.Sum64()
	if sum == r.lastSum {
		return
	}
	r.lastChange = now
	r.fps = min(castBurst, r.fps+now.Sub(r.fpsLast).Seconds()*castFPS)
	r.fpsLast = now
	if r.fps < 1 || !r.bucket.Take(now, len(b)) {
		v.mu.Lock()
		r.held = &castFrame{sid: v.cast.sid, jpeg: b, cssW: cssW, cssH: cssH}
		v.mu.Unlock()
		return
	}
	r.fps--
	r.lastSum = sum
	v.hub.Offer(sidecar.FrameRecord(now, b))
}

// end ends every viewer's stream: the browser stopped.
func (v *browserView) end(by, reason string) {
	// (the contract: the reason names the browser; a stop's reason is one of the launcher's
	// and the manager's fixed phrases, a failure's may be anything: not passed on)
	switch {
	case by == ByError:
		reason = "the browser stopped with an error"
	case reason == "":
		reason = "the browser stopped"
	default:
		reason = "the browser stopped: " + reason
	}
	v.hub.End(sidecar.ScreenEnd{Reason: reason, By: by})
	v.hub.Drained(2 * time.Second)
}
