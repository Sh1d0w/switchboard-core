package chatweb

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

func TestShownURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://x.test/reset?token=abc123":                              "https://x.test/reset?token=…",
		"https://u:pw@x.test/a?b=1&c=2&d#frag":                           "https://x.test/a?b=…&c=…&…",
		"https://x.test/a#access_token=s3cret":                           "https://x.test/a",
		"http://127.0.0.1:3000/":                                         "http://127.0.0.1:3000/",
		"data:text/html,<script>secret</script>":                         "data:…",
		"javascript:alert(document.cookie)":                              "javascript:…",
		"blob:https://x.test/0b1e-secret":                                "blob:…",
		"about:blank":                                                    "about:blank",
		"https://x.test/a?%E2%80%AEevil=1&=x":                            "https://x.test/a?%E2%80%AEevil=…&…",
		"https://x.test/unsubscribe?s3cret0001":                          "https://x.test/unsubscribe?…",
		"view-source:https://u:pw@x.test/a?t=s3cret":                     "view-source:…",
		"mailto:someone@x.test?subject=s3cret":                           "mailto:…",
		"https://u:pw@x.test/100%?token=s3cret":                          "https://x.test/…",
		"https://x.test/%zz#s3cret":                                      "https://x.test/…",
		"about:blank?\u202es3cret":                                       "about:blank",
		"%":                                                              "",
		"https://u:pw@x.test/a?" + strings.Repeat("k=v&", addrMax):       "https://x.test/…",
		"https://x.test:" + strings.Repeat("1", addrMax) + "@real.test/": "",
		"https://x.test/" + strings.Repeat("a", 400):                     "https://x.test/" + strings.Repeat("a", 284) + "…",
	} {
		if got := shownURL(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
		// (the plane holds a machine's addresses to the same rules: the launcher's pass as
		// they are)
		if got := sidecar.ViewerURL(want); got != want {
			t.Errorf("the plane makes %q of the launcher's %q", got, want)
		}
	}
	for title, want := range map[[2]string]string{
		{"127.0.0.1:3000/?token=s3cret#f", "http://127.0.0.1:3000/?token=s3cret#f"}: "",
		{"http://x.test/?token=s3cret", "http://x.test/?token=s3cret"}:              "",
		{"Reset s3cret0001", "https://x.test/?s3cret0001"}:                          "",
		// (as Chrome 159 says an untitled page: no user, escapes decoded)
		{"127.0.0.1:38211/a b.html?token=s3cret&x=é#frag", "http://user:pw@127.0.0.1:38211/a%20b.html?token=s3cret&x=%C3%A9#frag"}: "",
		{"x.test/cb?next=/a b", "https://x.test/cb?next=%2Fa%20b"}:                                                                 "",
		{"bücher.example/r?token=s3cret", "https://xn--bcher-kva.example/r?token=s3cret"}:                                          "",
		{"bücher.example/cb#access_token=s3cret", "https://xn--bcher-kva.example/cb#access_token=s3cret"}:                          "",
		{"x.test", "https://x.test/"}:                                     "",
		{"x.test/100%?token=s3cret", "https://x.test/100%?token=s3cret"}:  "",
		{"Sign in", "https://x.test/login?next=%2Fhome#top"}:              "Sign in",
		{"x.test news: the latest", "https://x.test/"}:                    "x.test news: the latest",
		{"A title", "https://x.test/?" + strings.Repeat("k=v&", addrMax)}: "",
		{"Sign <b>in</b>\n", "https://x.test/"}:                           "Sign <b>in</b>",
		{"about:blank", "about:blank"}:                                    "",
	} {
		if got := shownTitle(title[0], title[1]); got != want {
			t.Errorf("%q: %q", title, got)
		}
	}
}

func TestKeyName(t *testing.T) {
	for c, want := range map[[2]any]string{
		{"Enter", 0}: "Enter", {"Tab", modShift}: "Shift+Tab", {"a", modCtrl}: "Ctrl+A", {"v", modMeta}: "Meta+V",
		{"a", 0}: "", {"a", modShift}: "", {"é", modCtrl}: "", {";", modCtrl}: "", {"Control", modCtrl}: "", {"Dead", 0}: "",
	} {
		if got := keyName(c[0].(string), c[1].(int)); got != want {
			t.Errorf("%v: %q", c, got)
		}
	}
}

func TestLineWords(t *testing.T) {
	l := &logLine{count: 12, label: &fieldLabel{Name: "Email", ID: "email"}}
	if got := typeText(l); got != "typed 12 characters into 'Email'" {
		t.Error(got)
	}
	for f, want := range map[*fieldLabel]string{
		nil:                                      "typed into a field",
		{Password: true, Name: "Password"}:       "typed into a password field",
		{Frame: true}:                            "typed into a field",
		{ID: "q"}:                                "typed 1 character into #q",
		{Field: "user[name]"}:                    "typed 1 character into the field user[name]",
		{Tag: "textarea"}:                        "typed 1 character into a field",
		{Name: strings.Repeat("n", 99), ID: "x"}: "typed 1 character into '" + strings.Repeat("n", 39) + "…'",
	} {
		if got := typeText(&logLine{count: 1, label: f}); got != want {
			t.Errorf("%+v: %q", f, got)
		}
	}
	for f, want := range map[*fieldLabel]string{
		nil: "clicked", {Name: "Sign in"}: "clicked 'Sign in'", {Tag: "button", ID: "go"}: "clicked button#go",
		{Tag: "a"}: "clicked a link", {Tag: "body"}: "clicked", {Tag: "div"}: "clicked a div",
	} {
		if got := clickText("clicked")(&logLine{label: f}); got != want {
			t.Errorf("%+v: %q", f, got)
		}
	}
	if got := dialogText("confirm", "Delete\nall?"); got != "the page asked to confirm: Delete all?" {
		t.Error(got)
	}
}

// testView is a view with no session to Chrome (labels: none found), its log on a clock of
// the test's (and kept for logged too).
func testView() (*browserView, *time.Time) {
	v := newBrowserView("159.0.8154.59", 1280, 800)
	v.log.out = func(b []byte) {
		testLinesMu.Lock()
		testLines[v] = append(testLines[v], b)
		testLinesMu.Unlock()
		v.hub.Log(b)
	}
	now := time.Unix(1_000_000, 0)
	v.now = func() time.Time { testClockMu.RLock(); defer testClockMu.RUnlock(); return now }
	v.log.now = v.now
	v.mu.Lock()
	v.synced = true
	v.mu.Unlock()
	return v, &now
}

// testClockMu guards the tests' clocks: a view reads its clock from goroutines of its own (a
// click's label, looked up beside the relay) while the test moves it on.
var testClockMu sync.RWMutex

// advance moves a testView's clock on.
func advance(now *time.Time, d time.Duration) {
	testClockMu.Lock()
	*now = now.Add(d)
	testClockMu.Unlock()
}

// logged is the view's log so far, after its runs have ended.
func logged(t *testing.T, v *browserView, now *time.Time) []sidecar.BrowserAction {
	t.Helper()
	advance(now, runMax)
	v.log.tick()
	testLinesMu.Lock()
	defer testLinesMu.Unlock()
	var out []sidecar.BrowserAction
	for _, rec := range testLines[v] {
		var a sidecar.BrowserAction
		if err := json.Unmarshal(rec, &a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// testLines: what each test's view said (one lock: a test's late lookups still say theirs).
var (
	testLinesMu sync.Mutex
	testLines   = map[*browserView][][]byte{}
)

func texts(as []sidecar.BrowserAction) string {
	var b strings.Builder
	for _, a := range as {
		fmt.Fprintf(&b, "%s: %s\n", a.Kind, a.Text)
	}
	return b.String()
}

// The agent's traffic, read: its sessions name the page; input, keys, scripts and
// screenshots become lines in order, runs as one; nothing typed is ever in a line.
func TestAgentTrafficToLines(t *testing.T) {
	v, now := testView()
	v.event(cdpEvent{Method: "Target.targetCreated", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"about:blank","title":""}}`)})
	v.event(cdpEvent{Method: "Target.targetCreated", Params: json.RawMessage(`{"targetInfo":{"targetId":"W1","type":"service_worker","url":"chrome-extension://x/bg.js"}}`)})
	c := &agentConn{v: v, sessions: map[string]string{}, pending: map[pendingKey]pendingCall{}}
	agent := func(s string) { c.fromAgent([]byte(s)) }
	chrome := func(s string) { c.fromChrome([]byte(s)) }
	agent(`{"id":1,"method":"Target.attachToTarget","params":{"targetId":"T1","flatten":true}}`)
	chrome(`{"id":1,"result":{"sessionId":"S1"}}`)
	v.event(cdpEvent{Method: "Target.targetInfoChanged", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"https://x.test/login?next=%2Fsecret-canary#f","title":"x.test/login?next=%2Fsecret-canary#f"}}`)})
	agent(`{"id":2,"sessionId":"S1","method":"Input.dispatchMouseEvent","params":{"type":"mousePressed","x":100.4,"y":50,"button":"left","clickCount":1}}`)
	agent(`{"id":3,"sessionId":"S1","method":"Input.dispatchMouseEvent","params":{"type":"mouseReleased","x":100,"y":50}}`)
	agent(`{"id":4,"sessionId":"S1","method":"Input.insertText","params":{"text":"hunter2-canary"}}`)
	for i, k := range "pw-canary" {
		agent(fmt.Sprintf(`{"id":%d,"sessionId":"S1","method":"Input.dispatchKeyEvent","params":{"type":"keyDown","key":%q,"text":%q}}`, 10+i, string(k), string(k)))
		agent(fmt.Sprintf(`{"id":%d,"sessionId":"S1","method":"Input.dispatchKeyEvent","params":{"type":"keyUp","key":%q}}`, 30+i, string(k)))
	}
	agent(`{"id":50,"sessionId":"S1","method":"Input.dispatchKeyEvent","params":{"type":"keyDown","key":"Enter","text":"\r"}}`)
	agent(`{"id":51,"sessionId":"S1","method":"Input.dispatchKeyEvent","params":{"type":"rawKeyDown","key":"a","modifiers":2}}`)
	for i := range 7 {
		agent(fmt.Sprintf(`{"id":%d,"sessionId":"S1","method":"Runtime.callFunctionOn","params":{"functionDeclaration":"() => 'source-canary'"}}`, 60+i))
	}
	agent(`{"id":70,"sessionId":"S1","method":"Page.captureScreenshot","params":{}}`)
	agent(`{"id":71,"sessionId":"S1","method":"Input.dispatchMouseEvent","params":{"type":"mouseWheel","x":1,"y":1,"deltaX":0,"deltaY":-120}}`)
	chrome(`{"method":"Page.javascriptDialogOpening","sessionId":"S1","params":{"type":"alert","message":"Hello <script>x</script>"}}`)
	v.event(cdpEvent{Method: "Page.javascriptDialogOpening", Params: json.RawMessage(`{"type":"alert","message":"Hello <script>x</script>"}`)})
	chrome(`{"method":"Page.downloadWillBegin","sessionId":"S1","params":{"guid":"g1","suggestedFilename":"report.pdf"}}`)
	chrome(`{"method":"Browser.downloadWillBegin","params":{"guid":"g1","suggestedFilename":"report.pdf"}}`)
	agent(`{"id":72,"sessionId":"S9","method":"Input.dispatchMouseEvent","params":{"type":"mousePressed","x":5,"y":5}}`)
	v.blocked("ads.example", "not in the allowlist", 0)
	v.blocked("", "", 12)
	v.event(cdpEvent{Method: "Target.targetDestroyed", Params: json.RawMessage(`{"targetId":"T1"}`)})
	got := logged(t, v, now)
	want := `tab: opened a tab
navigate: went to https://x.test/login?next=…
click: clicked
type: typed into a field
pressed: pressed Enter
key: pressed Ctrl+A
script: 7 scripts run
shot: took a screenshot
scroll: scrolled up
dialog: the page said: Hello <script>x</script>
download: started a download: report.pdf
click: clicked
blocked: blocked ads.example · not in the allowlist
blocked: blocked 12 more hosts
tab: closed a tab
`
	want = strings.Replace(want, "pressed: pressed Enter", "key: pressed Enter", 1)
	if texts(got) != want {
		t.Errorf("lines:\n%s\nwant\n%s", texts(got), want)
	}
	if c := got[2]; c.X == nil || *c.X != 100 || *c.Y != 50 {
		t.Errorf("the click's ring: %+v", c)
	}
	if c := got[11]; c.X != nil {
		t.Errorf("a click on a session nobody knows has a ring: %+v", c)
	}
	b, _ := json.Marshal(got)
	for _, s := range []string{"canary", "#f"} {
		if strings.Contains(string(b), s) {
			t.Errorf("%q in the log", s)
		}
	}
	if v.castTarget() != "" {
		t.Error("a closed page is still shown")
	}
}

// A line waits for its label (holding the ones after it) at most labelWait; a run of typing
// into one field is one line, and another action ends it.
func TestLogOrderAndRuns(t *testing.T) {
	var out []string
	g := newActionLog(func(b []byte) {
		var a sidecar.BrowserAction
		_ = json.Unmarshal(b, &a)
		out = append(out, a.Text)
	})
	now := time.Unix(0, 0)
	g.now = func() time.Time { return now }
	click := g.add(&logLine{a: sidecar.BrowserAction{Kind: "click"}, render: clickText("clicked")}, 1)
	g.add(&logLine{a: sidecar.BrowserAction{Kind: "navigate", Text: "went to x"}, ready: true}, 1)
	if len(out) != 0 {
		t.Fatalf("said before the click's label: %q", out)
	}
	g.labelled(click, &fieldLabel{Name: "Go"})
	typing := g.add(&logLine{a: sidecar.BrowserAction{Kind: "type"}, key: "type/T", render: typeText}, 3)
	if g.add(&logLine{a: sidecar.BrowserAction{Kind: "type"}, key: "type/T", render: typeText}, 4) != nil {
		t.Fatal("a run's second part is a line of its own")
	}
	g.labelled(typing, &fieldLabel{ID: "q"})
	now = now.Add(quietClose / 2)
	g.tick()
	if len(out) != 2 {
		t.Fatalf("a run was said while it went on: %q", out)
	}
	g.add(&logLine{a: sidecar.BrowserAction{Kind: "key"}, key: "key/T/Enter", render: keyText("Enter"), ready: true}, 1)
	g.add(&logLine{a: sidecar.BrowserAction{Kind: "key"}, key: "key/T/Enter", render: keyText("Enter"), ready: true}, 1)
	// a click whose label never comes
	g.add(&logLine{a: sidecar.BrowserAction{Kind: "click"}, render: clickText("clicked")}, 1)
	now = now.Add(labelWait)
	g.tick()
	want := []string{"clicked 'Go'", "went to x", "typed 7 characters into #q", "pressed Enter ×2", "clicked"}
	if strings.Join(out, "|") != strings.Join(want, "|") {
		t.Errorf("%q", out)
	}
}

// The picture follows the page the agent acted on, else the newest; a page's points are
// the frames' pixels (scaled to 1280 on the long edge).
func TestCastTargetAndPoints(t *testing.T) {
	v, _ := testView()
	for i, id := range []string{"A", "B"} {
		v.event(cdpEvent{Method: "Target.targetCreated", Params: json.RawMessage(fmt.Sprintf(`{"targetInfo":{"targetId":%q,"type":"page","url":"https://x.test/%d"}}`, id, i))})
	}
	if v.castTarget() != "B" {
		t.Error("not the newest")
	}
	v.actedOn("A")
	if v.castTarget() != "A" {
		t.Error("not the one acted on")
	}
	v.viewport("A", 2560, 1600)
	if x, y := v.framePoint("A", 2560, 800); x == nil || *x != 1280 || *y != 400 {
		t.Errorf("%v %v", x, y)
	}
	if x, _ := v.framePoint("A", -1, 5); x != nil {
		t.Error("a point off the page")
	}
	if x, y := v.framePoint("B", 640, 400); *x != 640 || *y != 400 {
		t.Errorf("%v %v", *x, *y)
	}
	var m sidecar.BrowserMeta
	_ = json.Unmarshal(v.metaRecord(2), &m)
	if m.Tabs != 2 || m.Viewers != 2 || m.Chrome != "159.0.8154.59" || m.MaxFPS != castFPS {
		t.Errorf("%+v", m)
	}
}

// D8: a watched browser waits up to 30 minutes for the agent; unwatched, its idle rule.
func TestWatchedIdle(t *testing.T) {
	l := &launcher{spec: LaunchSpec{IdleS: 300}, view: newBrowserView("159", 1280, 800)}
	if l.idleAfter() != 5*time.Minute {
		t.Error(l.idleAfter())
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = l.view.hub.Watch(ctx, &recBuf{}, nil) }()
	waitFor(t, "a viewer", func() bool { return l.view.hub.Viewers() == 1 })
	if l.idleAfter() != watchedIdle {
		t.Error(l.idleAfter())
	}
	l.spec.IdleS = 0
	if l.idleAfter() != 0 {
		t.Error("no idle rule became one")
	}
}

// What a page or the agent sends doesn't grow the launcher: the queue of an agent's messages
// is bounded in bytes, a dialog's text and a page's address and title are kept clipped, and
// the ids an agent names are bounded.
func TestViewKeepsLittle(t *testing.T) {
	v, _ := testView()
	c := &agentConn{v: v, sessions: map[string]string{}, pending: map[pendingKey]pendingCall{}, q: make(chan agentMsg, agentQueue)}
	big := []byte(`{"method":"Runtime.evaluate","params":{"expression":"` + strings.Repeat("x", agentMsgMax-100) + `"}}`)
	for range 64 {
		c.queue(agentMsg{fromAgent: true, p: big})
	}
	if n := len(c.q); n < 1 || n*len(big) > agentQueueBytes+len(big) {
		t.Errorf("%d messages of %d bytes queued", n, len(big))
	}
	long := strings.Repeat("A", 1<<20)
	for i := range 5 {
		v.dialog("", "alert", fmt.Sprint(i, long))
	}
	v.event(cdpEvent{Method: "Target.targetCreated", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"https://x.test/?` + long + `=1","title":"` + long + `"}}`)})
	c.fromAgent([]byte(`{"id":1,"method":"Target.attachToTarget","params":{"targetId":"` + long + `"}}`))
	c.fromAgent([]byte(`{"id":2,"method":"Target.activateTarget","params":{"targetId":"` + long + `"}}`))
	c.fromAgent([]byte(`{"id":3,"sessionId":"` + long + `","method":"Target.attachToTarget","params":{"targetId":"T1"}}`))
	v.mu.Lock()
	defer v.mu.Unlock()
	kept := len(v.acted)
	for k := range v.saw {
		kept += len(k)
	}
	for _, t := range v.targets {
		kept += len(t.addr) + len(t.title) + len(t.shownURL)
	}
	for k, p := range c.pending {
		kept += len(k.session) + len(p.target)
	}
	if kept > 8<<10 {
		t.Errorf("%d bytes kept of what was sent", kept)
	}
}

// A page can't flood the log (and push the agent's lines out of it): its own lines are held
// to a rate, the rest counted.
func TestPageLinesAreHeld(t *testing.T) {
	v, now := testView()
	v.event(cdpEvent{Method: "Target.targetCreated", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"about:blank"}}`)})
	for i := range 500 {
		v.event(cdpEvent{Method: "Target.targetInfoChanged", Params: json.RawMessage(fmt.Sprintf(`{"targetInfo":{"targetId":"T1","type":"page","url":"https://x.test/%d"}}`, i))})
	}
	if n := len(logged(t, v, now)); n != pageBurst {
		t.Fatalf("%d lines", n)
	}
	v.event(cdpEvent{Method: "Target.targetInfoChanged", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"https://x.test/last"}}`)})
	got := texts(logged(t, v, now))
	if !strings.HasSuffix(got, fmt.Sprintf("more: …and %d more\nnavigate: went to https://x.test/last\n", 500+1-pageBurst)) {
		t.Errorf("lines:\n%s", got)
	}
	// the count is said by the log's tick too (no later line of the page's needed), and the
	// agent's own navigation is said whatever the page does
	for i := range 100 {
		v.event(cdpEvent{Method: "Target.targetInfoChanged", Params: json.RawMessage(fmt.Sprintf(`{"targetInfo":{"targetId":"T1","type":"page","url":"https://x.test/again/%d"}}`, i))})
	}
	c := &agentConn{v: v, page: "T1", sessions: map[string]string{}, pending: map[pendingKey]pendingCall{}}
	c.fromAgent([]byte(`{"id":1,"method":"Page.navigate","params":{"url":"https://x.test/agent"}}`))
	v.event(cdpEvent{Method: "Target.targetInfoChanged", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"https://x.test/agent"}}`)})
	v.event(cdpEvent{Method: "Target.targetInfoChanged", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"https://x.test/page"}}`)})
	advance(now, time.Second)
	v.log.onTick()
	got = texts(logged(t, v, now))
	if !strings.HasSuffix(got, "navigate: went to https://x.test/agent\nmore: …and 81 more\n") || strings.Contains(got, "x.test/page") {
		t.Errorf("lines:\n%s", got)
	}
}

// Lines don't pile up waiting: past linesMax none waits for its label, and labels are looked
// up a few at a time.
func TestLogDoesntPileUp(t *testing.T) {
	said := 0
	g := newActionLog(func([]byte) { said++ })
	for range linesMax + 10 {
		g.add(&logLine{a: sidecar.BrowserAction{Kind: "click"}, render: clickText("clicked")}, 1)
	}
	if said < linesMax || len(g.lines) > linesMax {
		t.Errorf("%d said, %d waiting", said, len(g.lines))
	}
	v, now := testView()
	for range lookupsMax { // (lookups that don't end)
		v.lookups <- struct{}{}
	}
	v.click("T1", 1, 1, "clicked")
	testLinesMu.Lock()
	n := len(testLines[v])
	testLinesMu.Unlock()
	if n != 1 || texts(logged(t, v, now)) != "click: clicked\n" {
		t.Errorf("a click past the lookups waits for one: %d lines said", n)
	}
}

// Lines go out in the order they were added, whoever flushes.
func TestLogKeepsItsOrder(t *testing.T) {
	var mu sync.Mutex
	var out []int64
	g := newActionLog(func(b []byte) {
		var a sidecar.BrowserAction
		_ = json.Unmarshal(b, &a)
		mu.Lock()
		out = append(out, a.T)
		mu.Unlock()
		runtime.Gosched()
	})
	var clock int64 // (read under the log's lock as a line is added: a line's T is its place)
	g.now = func() time.Time { clock++; return time.UnixMilli(clock) }
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				g.add(&logLine{a: sidecar.BrowserAction{Kind: "key", Text: "x"}, ready: true}, 1)
			}
		}()
	}
	wg.Wait()
	if len(out) != 4000 || !slices.IsSorted(out) {
		t.Errorf("%d lines, in order: %v", len(out), slices.IsSorted(out))
	}
}

// The launcher's session between two of Chrome's connections is no session, not a crash.
func TestNoSessionIsAnError(t *testing.T) {
	v, _ := testView()
	if err := v.session().call(context.Background(), "", "Target.getTargets", nil, nil); err == nil {
		t.Error("a call without a session")
	}
	v.session().notify("", "Page.stopScreencast", nil)
	if f := v.lookup("T1", "1"); f != nil {
		t.Error(f)
	}
	v.event(cdpEvent{Method: "Target.targetCreated", Params: json.RawMessage(`{"targetInfo":{"targetId":"T1","type":"page","url":"about:blank"}}`)})
	v.mu.Lock()
	v.targets["T1"].sid = "S1" // (attached by the session that just ended)
	v.mu.Unlock()
	if f := v.lookup("T1", "1"); f != nil {
		t.Error(f)
	}
}

// A password's length never shows under another field's name: a typing run's field is
// looked at again as the run grows, and any look that saw a password field (focused, or given
// input since the run began, as the page's own listener saw it, or on a page the listener
// knew nothing of yet) keeps the count out of the whole run; so does a look that saw nothing.
// The line waits for a look under way.
func TestTypedCountNeverAPasswords(t *testing.T) {
	ms := func(n int) *int { return &n }
	email := func(ago *int) *fieldLabel { return &fieldLabel{Name: "Email", Tag: "input", PwAgo: ago} }
	for name, c := range map[string]struct {
		looks []*fieldLabel
		want  string
	}{
		"focus moved off the password before the look": {[]*fieldLabel{email(ms(50))}, "typed into a password field"},
		"focus moved onto the password":                {[]*fieldLabel{email(ms(-1)), {Name: "Password", Password: true}}, "typed into a password field"},
		"focus moved off the password":                 {[]*fieldLabel{{Name: "Password", Password: true}, email(ms(-1))}, "typed into a password field"},
		"a page the listener knew nothing of":          {[]*fieldLabel{{Name: "Email", Fresh: true, HasPw: true, PwAgo: ms(-1)}}, "typed into a password field"},
		"a password typed before the run":              {[]*fieldLabel{email(ms(5000)), email(ms(5100))}, "typed 5 characters into 'Email'"},
		"the focus gone at the second look":            {[]*fieldLabel{email(ms(-1)), {None: true, PwAgo: ms(-1)}}, "typed into a field"},
		"one look saw nothing":                         {[]*fieldLabel{email(ms(-1)), nil}, "typed into a field"},
		"a fresh look on a page without a password":    {[]*fieldLabel{{Name: "Email", Fresh: true, PwAgo: ms(-1)}}, "typed into a field"},
		"one field all along":                          {[]*fieldLabel{email(ms(-1)), email(ms(-1)), email(nil)}, "typed 7 characters into 'Email'"},
	} {
		var out []string
		g := newActionLog(func(b []byte) {
			var a sidecar.BrowserAction
			_ = json.Unmarshal(b, &a)
			out = append(out, a.Text)
		})
		now := time.Unix(0, 0)
		g.now = func() time.Time { return now }
		l := g.add(&logLine{a: sidecar.BrowserAction{Kind: "type"}, key: "type/T", render: typeText}, 3)
		for i, f := range c.looks {
			if i > 0 {
				if g.add(&logLine{a: sidecar.BrowserAction{Kind: "type"}, key: "type/T", render: typeText}, 2) != nil || !g.relook(l) {
					t.Fatalf("%s: the run's next keys don't look again", name)
				}
			}
			g.looking(l)
			now = now.Add(100 * time.Millisecond)
			g.labelled(l, f)
		}
		now = now.Add(quietClose)
		g.tick()
		if len(out) != 1 || out[0] != c.want {
			t.Errorf("%s: %q, want %q", name, out, c.want)
		}
	}

	// a look under way: the run's next keys ask for another after it; the run's end waits for it
	var out []string
	g := newActionLog(func(b []byte) { out = append(out, string(b)) })
	now := time.Unix(0, 0)
	g.now = func() time.Time { return now }
	l := g.add(&logLine{a: sidecar.BrowserAction{Kind: "type"}, key: "type/T", render: typeText}, 3)
	g.looking(l)
	g.add(&logLine{a: sidecar.BrowserAction{Kind: "type"}, key: "type/T", render: typeText}, 1)
	if g.relook(l) {
		t.Fatal("two looks at once")
	}
	g.labelled(l, email(ms(-1)))
	if !g.takeAgain(l) || g.takeAgain(l) {
		t.Fatal("the look asked for meanwhile: not once")
	}
	g.looking(l)
	now = now.Add(quietClose)
	g.tick() // (the run ends; its look is under way)
	if len(out) != 0 {
		t.Fatalf("said before its look ended: %q", out)
	}
	g.labelled(l, &fieldLabel{Name: "PIN", Password: true})
	if len(out) != 1 || !strings.Contains(out[0], "typed into a password field") {
		t.Fatalf("%q", out)
	}
	// a look that never ends: the line goes after labelWait, without a count
	out = nil
	l = g.add(&logLine{a: sidecar.BrowserAction{Kind: "type"}, key: "type/U", render: typeText}, 3)
	g.looking(l)
	now = now.Add(labelWait)
	g.tick()
	if len(out) != 1 || !strings.Contains(out[0], `"typed into a field"`) {
		t.Fatalf("a look that never ended: %q", out)
	}
}
