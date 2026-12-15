package chatweb

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The live view against a real Chrome (SB_TEST_CHROME: its binary, Chrome for Testing of the
// pinned version; without it the test is skipped, on CI too: no Chrome there). Chrome runs
// with the launcher's own flags (but its debugging port, profile and proxy), the agent drives
// it through the launcher's relay, and a viewer watches the launcher's hub.
func TestViewWithChrome(t *testing.T) {
	bin := os.Getenv("SB_TEST_CHROME")
	if bin == "" {
		t.Skip("set SB_TEST_CHROME to a Chrome for Testing binary")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/file.txt":
			w.Header().Set("Content-Disposition", `attachment; filename="report.txt"`)
			io.WriteString(w, "hello")
		default:
			io.WriteString(w, testPage)
		}
	}))
	defer page.Close()
	profile, err := os.MkdirTemp("", "chrome")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(profile) // (after Chrome is gone: deferred first)
	var args []string
	for _, a := range chromeArgs("159.0.8154.59", 1280, 800, false) {
		switch {
		case strings.HasPrefix(a, "--user-data-dir"), strings.HasPrefix(a, "--disk-cache-dir"), strings.HasPrefix(a, "--remote-debugging-port"),
			strings.HasPrefix(a, "--proxy-"), strings.HasPrefix(a, "--breakpad-dump-location"), a == "about:blank":
			continue
		}
		args = append(args, a)
	}
	args = append(args, "--user-data-dir="+profile, "--remote-debugging-port=0", "about:blank")
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var addr string
	for end := time.Now().Add(20 * time.Second); addr == "" && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort")); err == nil {
			if port, _, ok := strings.Cut(string(b), "\n"); ok {
				addr = "127.0.0.1:" + port
			}
		}
	}
	if addr == "" {
		t.Fatal("Chrome's debugging port didn't come up")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := newBrowserView("159.0.8154.59", 1280, 800)
	go v.run(ctx, addr)
	waitFor(t, "the launcher's session", func() bool { v.mu.Lock(); defer v.mu.Unlock(); return v.synced })

	// the launcher's relay of the agent's connections
	l := &launcher{view: v}
	var ln net.Listener
	ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", addr)
				if err != nil {
					return
				}
				defer up.Close()
				l.relayAgent(c, up)
			}()
		}
	}()
	bv, err := browserVersion(ctx, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ws := strings.Replace(bv.WS, addr, ln.Addr().String(), 1)
	agent := newTestAgent(t, ws)

	// the agent's page: the user agent is a plain Chrome's, navigator.webdriver stays true
	tid := agent.newPage(page.URL + "/?token=secret-canary#frag")
	if ua := agent.evalString("navigator.userAgent"); strings.Contains(ua, "Headless") || !strings.Contains(ua, "Chrome/159.0.0.0") {
		t.Errorf("user agent %q", ua)
	}
	if wd := agent.evalString("String(navigator.webdriver)"); wd != "true" {
		t.Errorf("navigator.webdriver %s", wd)
	}
	before := agent.evalString("document.visibilityState+' '+document.hasFocus()")

	// a viewer
	w := &recBuf{}
	wctx, wcancel := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() { _ = v.hub.Watch(wctx, w, nil); close(watched) }()
	waitFor(t, "a frame", func() bool { return w.count('F') > 0 })
	if during := agent.evalString("document.visibilityState+' '+document.hasFocus()"); during != before {
		t.Errorf("watching changed what the page sees: %q, then %q", before, during)
	}
	use0 := l.lastUse.Load()
	time.Sleep(1500 * time.Millisecond) // (watching alone isn't use)
	if l.lastUse.Load() != use0 {
		t.Error("watching counted as use")
	}

	// what the agent does
	agent.click(agent.center("#b"))
	agent.click(agent.center("#email"))
	agent.call("Input.insertText", map[string]any{"text": "hunter2-canary"}, nil)
	// (the run's look at its field before the focus moves on: one that comes after the next
	// field, a password, got the keys can't tell whose they were, and keeps the count out)
	time.Sleep(300 * time.Millisecond)
	agent.key("Tab", "Tab", 9, "")
	for _, c := range "pw-canary" {
		agent.key(string(c), "Key"+strings.ToUpper(string(c)), 0, string(c))
	}
	agent.key("Enter", "Enter", 13, "\r")
	// a PIN field that moves the focus on by itself once full: what follows goes to 'Name',
	// and the line still counts none of it (a password's length never under another's name)
	agent.click(agent.center("#pin"))
	agent.call("Input.insertText", map[string]any{"text": "4321"}, nil)
	agent.call("Input.insertText", map[string]any{"text": "zed-canary"}, nil)
	if f := agent.evalString("document.activeElement.id"); f != "nm" {
		t.Errorf("the PIN didn't move the focus on: %q", f)
	}
	agent.call("Page.captureScreenshot", map[string]any{"format": "png"}, nil)
	for range 3 {
		agent.evalString("'x'")
	}
	agent.evalString("setTimeout(()=>alert('hi <b>there</b>'),0);'ok'")
	time.Sleep(500 * time.Millisecond)
	agent.call("Page.handleJavaScriptDialog", map[string]any{"accept": true}, nil)
	agent.evalString("document.getElementById('dl').click();'ok'")
	if l.lastUse.Load() == use0 {
		t.Error("the agent's commands didn't count as use")
	}
	time.Sleep(3 * time.Second) // (runs end after 1.2 s quiet)
	lines := w.lines(t)
	for _, want := range []string{
		"went to " + page.URL + "/?token=…",
		"clicked 'Sign in'",
		"clicked 'Email address'",
		"typed 14 characters into 'Email address'",
		"pressed Tab",
		"typed into a password field",
		"pressed Enter",
		"took a screenshot",
		"the page said: hi <b>there</b>",
		"started a download: report.txt",
	} {
		if !strings.Contains(lines, "\n"+want+"\n") {
			t.Errorf("no line %q in\n%s", want, lines)
		}
	}
	if n := strings.Count(lines, "\ntyped into a password field\n"); n != 2 || strings.Contains(lines, "'Name'") {
		t.Errorf("the PIN's run: %d password lines, or a count under 'Name', in\n%s", n, lines)
	}
	if !strings.Contains(lines, "scripts run") {
		t.Errorf("no scripts line in\n%s", lines)
	}
	clicks := w.actions(t, "click")
	if len(clicks) < 1 || clicks[0].X == nil || *clicks[0].X < 20 || *clicks[0].X > 300 {
		t.Errorf("a click's ring: %+v", clicks)
	}
	meta := w.lastMeta(t)
	if meta.URL != page.URL+"/?token=…" || meta.Title != "Test <b>page</b>" || meta.CSSWidth != 1280 || meta.CSSHeight != 800 ||
		meta.Width != 1280 || meta.Tabs < 1 || meta.Chrome != "159.0.8154.59" || meta.N < 1 {
		t.Errorf("M: %+v", meta)
	}
	f := w.lastFrame(t)
	if cfg, err := jpeg.DecodeConfig(bytes.NewReader(f)); err != nil || cfg.Width != 1280 || cfg.Height != 800 {
		t.Errorf("a frame: %v %+v", err, cfg)
	}

	// a page that animates: every sixth frame after a second; still again: its last picture
	agent.evalString("window.anim=true;(function f(){document.body.style.background='hsl('+(Date.now()/5%360)+',50%,90%)';if(window.anim)requestAnimationFrame(f)})();'ok'")
	time.Sleep(2500 * time.Millisecond)
	n0 := w.count('F')
	time.Sleep(time.Second)
	if fps := w.count('F') - n0; fps < 4 || fps > 14 {
		t.Errorf("%d frames a second of an animated page", fps)
	}
	agent.evalString("window.anim=false;'ok'")
	time.Sleep(time.Second)
	n0 = w.count('F')
	agent.evalString("document.body.style.background='rgb(10,200,10)';'ok'")
	waitFor(t, "the change after the animation", func() bool { return w.count('F') > n0 })

	// a hidden page: another tab of its window is newer; the agent acts on the first again
	second := agent.createTarget("about:blank")
	time.Sleep(1500 * time.Millisecond)
	if vis := agent.evalString("document.visibilityState"); vis != "hidden" {
		t.Errorf("the first page is %s", vis)
	}
	agent.click(agent.center("#b"))
	waitFor(t, "the first page shown again", func() bool { m := w.lastMeta(t); return m.Tabs >= 2 && m.URL == page.URL+"/?token=…" })
	n0 = w.count('F')
	for i := range 3 {
		agent.evalString(fmt.Sprintf("document.body.style.background='rgb(%d,10,10)';'ok'", 100+i*50))
		time.Sleep(400 * time.Millisecond)
	}
	if w.count('F') <= n0 {
		t.Error("no pictures of the hidden page")
	}
	agent.call("Target.closeTarget", map[string]any{"targetId": second}, nil)
	_ = tid

	// an open <select>: shown by screenshots
	agent.click(agent.center("#s"))
	n0 = w.count('F')
	waitFor(t, "a picture of the open list", func() bool { return w.count('F') > n0 })

	// the page's words and the agent's secrets
	all := w.raw()
	for _, s := range []string{"hunter2", "pw-canary", "secret-canary", "#frag", "zed-canary"} {
		if bytes.Contains(all, []byte(s)) {
			t.Errorf("%q is in the stream", s)
		}
	}
	wcancel()
	<-watched
	t.Logf("log:\n%s", lines)
}

const testPage = `<!doctype html><title>Test &lt;b&gt;page&lt;/b&gt;</title>
<style>body{margin:0;font:16px sans-serif}button,input,select{display:block;margin:12px;width:200px;height:32px}</style>
<button id="b" onclick="window.clicked=(window.clicked||0)+1">Sign <b>in</b></button>
<input id="email" name="email" aria-label="Email address"><input id="pw" type="password">
<input id="pin" type="password" maxlength="4" aria-label="PIN" oninput="if(this.value.length>=4)document.getElementById('nm').focus()"><input id="nm" aria-label="Name">
<select id="s"><option>one</option><option>two</option><option>three</option></select>
<a id="dl" href="/file.txt" download="report.txt">download</a>`

// recBuf is a viewer's stream.
type recBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *recBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *recBuf) raw() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buf.Bytes()...)
}

func (w *recBuf) records() (types []byte, ps [][]byte) {
	r := bytes.NewReader(w.raw())
	for {
		typ, p, err := sidecar.ReadRecord(r)
		if err != nil {
			return
		}
		types = append(types, typ)
		ps = append(ps, p)
	}
}

func (w *recBuf) count(typ byte) int {
	types, _ := w.records()
	return bytes.Count(types, []byte{typ})
}

func (w *recBuf) actions(t *testing.T, kind string) []sidecar.BrowserAction {
	types, ps := w.records()
	var out []sidecar.BrowserAction
	for i, typ := range types {
		if typ != 'A' {
			continue
		}
		var a sidecar.BrowserAction
		if err := json.Unmarshal(ps[i], &a); err != nil {
			t.Fatal(err)
		}
		if kind == "" || a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

// lines is every A record's text, one a line.
func (w *recBuf) lines(t *testing.T) string {
	s := "\n"
	for _, a := range w.actions(t, "") {
		s += a.Text + "\n"
	}
	return s
}

func (w *recBuf) lastMeta(t *testing.T) sidecar.BrowserMeta {
	types, ps := w.records()
	var m sidecar.BrowserMeta
	for i, typ := range types {
		if typ == 'M' {
			m = sidecar.BrowserMeta{} // (the last one alone: a member it doesn't have is absent)
			if err := json.Unmarshal(ps[i], &m); err != nil {
				t.Fatal(err)
			}
		}
	}
	return m
}

func (w *recBuf) lastFrame(t *testing.T) []byte {
	types, ps := w.records()
	for i := len(types) - 1; i >= 0; i-- {
		if types[i] == 'F' {
			return ps[i][8:]
		}
	}
	t.Fatal("no frame")
	return nil
}

// testAgent is an agent's CDP client on one page (flat session).
type testAgent struct {
	t   *testing.T
	c   *cdpConn
	sid string
}

func newTestAgent(t *testing.T, ws string) *testAgent {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := dialCDP(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &testAgent{t: t, c: c}
}

func (a *testAgent) callOn(sid, method string, params, result any) {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.c.call(ctx, sid, method, params, result); err != nil {
		a.t.Fatalf("%s: %v", method, err)
	}
}

func (a *testAgent) call(method string, params, result any) {
	a.t.Helper()
	a.callOn(a.sid, method, params, result)
}

func (a *testAgent) createTarget(url string) string {
	var r struct {
		TargetID string `json:"targetId"`
	}
	a.callOn("", "Target.createTarget", map[string]any{"url": url}, &r)
	return r.TargetID
}

func (a *testAgent) newPage(url string) string {
	a.t.Helper()
	id := a.createTarget("about:blank")
	var s struct {
		SessionID string `json:"sessionId"`
	}
	a.callOn("", "Target.attachToTarget", map[string]any{"targetId": id, "flatten": true}, &s)
	a.sid = s.SessionID
	a.call("Page.enable", nil, nil)
	a.call("Page.navigate", map[string]any{"url": url}, nil)
	time.Sleep(time.Second)
	return id
}

func (a *testAgent) evalString(expr string) string {
	a.t.Helper()
	var r struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	a.call("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, &r)
	return fmt.Sprint(r.Result.Value)
}

func (a *testAgent) center(sel string) (float64, float64) {
	a.t.Helper()
	var x, y float64
	s := a.evalString(fmt.Sprintf("(()=>{const r=document.querySelector(%q).getBoundingClientRect();return (r.x+r.width/2)+' '+(r.y+r.height/2)})()", sel))
	fmt.Sscan(s, &x, &y)
	return x, y
}

func (a *testAgent) click(x, y float64) {
	for _, typ := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		a.call("Input.dispatchMouseEvent", map[string]any{"type": typ, "x": x, "y": y, "button": "left", "clickCount": 1}, nil)
	}
	time.Sleep(300 * time.Millisecond)
}

func (a *testAgent) key(key, code string, vk int, text string) {
	down := map[string]any{"type": "keyDown", "key": key, "code": code}
	if vk != 0 {
		down["windowsVirtualKeyCode"] = vk
	}
	if text != "" {
		down["text"] = text
	} else {
		down["type"] = "rawKeyDown"
	}
	a.call("Input.dispatchKeyEvent", down, nil)
	a.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code}, nil)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("no %s", what)
}
