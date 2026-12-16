package chatweb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const controlPage = `<!doctype html><title>Control</title>
<style>body{margin:0;font:16px sans-serif}button,input{display:block;margin:12px;width:200px;height:32px}</style>
<button id="b" onclick="window.clicked=(window.clicked||0)+1">Sign in</button>
<form onsubmit="window.submitted=(window.submitted||0)+1;return false"><input id="email" aria-label="Email"></form>
<button id="pop" onclick="window.open('/popup','signin','width=500,height=400')">Open</button>
<button id="ask" onclick="window.answer=confirm('Sure?')">Ask</button>
<a id="blank" href="/popup" target="_blank" style="display:block;margin:12px;width:200px;height:32px">New tab</a>`

const popupPage = `<!doctype html><title>Popup</title><body style="margin:0">
<button id="close" style="position:fixed;left:0;top:0;width:200px;height:100px" onclick="window.close()">Close</button>`

// Take control against a real Chrome (SB_TEST_CHROME, as TestViewWithChrome): the user's
// click and typing land on the page shown (keys from the table, text, Backspace, an arrow,
// Ctrl+A); the agent's click is refused while the user is in control and works after; a
// pop-up the user's click opens is shown and the picture goes back when it closes; a dialog
// is in M and answered by the user alone; the log has the user's actions without what was typed.
func TestControlWithChrome(t *testing.T) {
	bin := os.Getenv("SB_TEST_CHROME")
	if bin == "" {
		t.Skip("set SB_TEST_CHROME to a Chrome for Testing binary")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/popup" {
			io.WriteString(w, popupPage)
			return
		}
		io.WriteString(w, controlPage)
	}))
	defer page.Close()
	profile, err := os.MkdirTemp("", "chrome")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(profile)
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
	l := &launcher{view: v}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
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
	agent := newTestAgent(t, strings.Replace(bv.WS, addr, ln.Addr().String(), 1))
	tid := agent.newPage(page.URL + "/")

	w := &recBuf{}
	go func() { _ = v.hub.Watch(ctx, w, nil) }()
	waitFor(t, "the page's picture", func() bool {
		m := w.lastMeta(t)
		return w.count('F') > 0 && m.CSSWidth > 0 && strings.HasPrefix(m.URL, page.URL)
	})
	if !v.take("L1") {
		t.Fatal("take")
	}
	seq := 0
	send := func(events ...string) {
		t.Helper()
		m := w.lastMeta(t)
		seq++
		if !v.input([]byte(fmt.Sprintf(`{"m":%d,"events":[%s]}`, m.N, strings.Join(events, ",")))) {
			t.Fatalf("input %d not done (m %d)", seq, m.N)
		}
		time.Sleep(150 * time.Millisecond)
	}
	// a point of the page shown, in the frame's pixels
	at := func(cssX, cssY float64) (float64, float64) {
		m := w.lastMeta(t)
		return cssX * float64(m.Width) / float64(m.CSSWidth), cssY * float64(m.Height) / float64(m.CSSHeight)
	}
	clickAt := func(cssX, cssY float64) {
		x, y := at(cssX, cssY)
		send(fmt.Sprintf(`{"type":"move","x":%g,"y":%g}`, x, y), fmt.Sprintf(`{"type":"down","x":%g,"y":%g,"button":"left","count":1}`, x, y),
			fmt.Sprintf(`{"type":"up","x":%g,"y":%g,"button":"left","count":1}`, x, y))
	}
	key := func(code, k string, mods int) {
		send(fmt.Sprintf(`{"type":"key","down":true,"code":%q,"key":%q,"mods":%d}`, code, k, mods), fmt.Sprintf(`{"type":"key","down":false,"code":%q,"key":%q,"mods":%d}`, code, k, mods))
	}

	// the user's click and typing
	clickAt(agent.center("#b"))
	if got := agent.evalString("String(window.clicked)"); got != "1" {
		t.Fatalf("the user's click: %s", got)
	}
	clickAt(agent.center("#email"))
	key("KeyH", "h", 0)
	key("KeyI", "i", 0)
	send(`{"type":"text","text":"ünï"}`)
	key("Backspace", "", 0)
	if got := agent.evalString("document.querySelector('#email').value"); got != "hiün" {
		t.Fatalf("typed: %q", got)
	}
	send(`{"type":"key","down":true,"code":"ControlLeft","mods":2}`)
	key("KeyA", "a", 2)
	send(`{"type":"key","down":false,"code":"ControlLeft"}`)
	send(`{"type":"text","text":"z"}`)
	key("ArrowLeft", "", 0)
	key("KeyY", "y", 0)
	if got := agent.evalString("document.querySelector('#email').value"); got != "yz" {
		t.Fatalf("Ctrl+A, an arrow: %q", got)
	}
	key("Enter", "", 0)
	if got := agent.evalString("String(window.submitted)"); got != "1" {
		t.Fatalf("Enter didn't submit the form: %s", got)
	}

	// a tap
	tx, ty := at(agent.center("#b"))
	send(fmt.Sprintf(`{"type":"touch","phase":"start","points":[{"id":0,"x":%g,"y":%g}]}`, tx, ty), `{"type":"touch","phase":"end","points":[]}`)
	waitFor(t, "the tap's click", func() bool { return agent.evalString("String(window.clicked)") == "2" })

	// the agent's click is refused meanwhile; its script isn't
	x, y := agent.center("#b")
	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	err = agent.c.call(cctx, agent.sid, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1}, nil)
	ccancel()
	if err == nil || !strings.Contains(err.Error(), ctlRefusal) {
		t.Fatalf("the agent's click while held: %v", err)
	}
	cctx, ccancel = context.WithTimeout(ctx, 5*time.Second)
	err = agent.c.call(cctx, agent.sid, "Page.navigate", map[string]any{"url": "about:blank"}, nil)
	ccancel()
	if err == nil || !strings.Contains(err.Error(), ctlRefusal) {
		t.Fatalf("the agent's navigation while held: %v", err)
	}
	if got := agent.evalString("String(window.clicked)"); got != "2" {
		t.Fatalf("the agent's click landed: %s", got)
	}

	// a dialog: in M, answered
	clickAt(agent.center("#ask"))
	waitFor(t, "the dialog in M", func() bool { d := w.lastMeta(t).Dialog; return d != nil && d.Type == "confirm" && d.Text == "Sure?" })
	// (the dialog is the user's to answer: the agent's answer, as a client that dismisses
	// dialogs by itself would send it, is refused)
	cctx, ccancel = context.WithTimeout(ctx, 5*time.Second)
	err = agent.c.call(cctx, agent.sid, "Page.handleJavaScriptDialog", map[string]any{"accept": false}, nil)
	ccancel()
	if err == nil || !strings.Contains(err.Error(), ctlRefusal) {
		t.Fatalf("the agent's answer to the user's dialog: %v", err)
	}
	if d := w.lastMeta(t).Dialog; d == nil {
		t.Fatal("the agent answered the user's dialog")
	}
	send(`{"type":"dialog","accept":true}`)
	waitFor(t, "the dialog gone", func() bool { return w.lastMeta(t).Dialog == nil })
	if got := agent.evalString("String(window.answer)"); got != "true" {
		t.Fatalf("the answer: %s", got)
	}

	// a pop-up the user's click opens is shown; its close brings the picture back
	n0 := w.lastMeta(t).N
	clickAt(agent.center("#pop"))
	waitFor(t, "the pop-up shown", func() bool {
		m := w.lastMeta(t)
		return strings.Contains(m.URL, "/popup") && m.N != n0 && m.CSSWidth > 0
	})
	waitFor(t, "the pop-up's frame", func() bool {
		types, _ := w.records()
		return len(types) > 0 && types[len(types)-1] == 'F' || w.lastMeta(t).Width > 0
	})
	time.Sleep(500 * time.Millisecond)
	clickAt(100, 50) // (its Close button)
	waitFor(t, "the picture back", func() bool {
		m := w.lastMeta(t)
		return !strings.Contains(m.URL, "/popup") && strings.HasPrefix(m.URL, page.URL)
	})
	// and a target=_blank link's tab (no opener for its page's script; Chrome still says who opened it)
	n0 = w.lastMeta(t).N
	clickAt(agent.center("#blank"))
	waitFor(t, "the new tab shown", func() bool {
		m := w.lastMeta(t)
		return strings.Contains(m.URL, "/popup") && m.N != n0 && m.CSSWidth > 0
	})
	time.Sleep(500 * time.Millisecond)
	clickAt(100, 50)
	waitFor(t, "the picture back from the tab", func() bool {
		m := w.lastMeta(t)
		return !strings.Contains(m.URL, "/popup") && strings.HasPrefix(m.URL, page.URL)
	})

	// hand back: the agent's click works again
	v.release("L1")
	agent.click(x, y)
	if got := agent.evalString("String(window.clicked)"); got != "3" {
		t.Fatalf("the agent's click after: %s", got)
	}
	if v.castTarget() != tid {
		t.Errorf("the picture after: %s, not the agent's page", v.castTarget())
	}

	// the log: the user's actions marked, nothing typed in them
	var user []string
	for _, a := range w.actions(t, "") {
		if a.By == "user" {
			if a.Lease != "L1" {
				t.Errorf("a user's line without its lease: %+v", a)
			}
			user = append(user, a.Text)
		}
	}
	got := strings.Join(user, "\n")
	for _, want := range []string{"clicked 'Sign in'", "typed into 'Email'", "pressed Backspace", "pressed Ctrl+A", "pressed Enter", "tapped 'Sign in'", "clicked 'Open'"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in the user's lines:\n%s", want, got)
		}
	}
	raw, _ := json.Marshal(w.actions(t, ""))
	for _, typed := range []string{"hiün", "ünï", "yz"} {
		if strings.Contains(string(raw), typed) {
			t.Errorf("%q is in the log", typed)
		}
	}
}
