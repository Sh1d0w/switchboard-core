package chatweb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// controlView is a view on the fake Chrome, watched (its cast on T1, session S<n>), with
// the frames' and the page's sizes set as a frame of that size would.
func controlView(t *testing.T) (*browserView, *castChrome) {
	t.Helper()
	f := newCastChrome(t, nil)
	v := newBrowserView("159.0.8154.59", 1280, 800)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go v.run(ctx, f.addr())
	stop := watchView(t, v)
	t.Cleanup(stop)
	waitFor(t, "the cast", func() bool { v.mu.Lock(); defer v.mu.Unlock(); return v.cast.sid != "" })
	return v, f
}

// sized sets the picture: frames fw×fh of a page cw×ch CSS pixels; its n.
func sized(v *browserView, fw, fh, cw, ch int) int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.cast.w, v.cast.h, v.cast.cssW, v.cast.cssH = fw, fh, cw, ch
	v.cast.n++
	return v.cast.n
}

func msg(m int64, events string) []byte {
	return []byte(fmt.Sprintf(`{"m":%d,"events":%s}`, m, events))
}

// sent is the fake Chrome's calls of these methods since from, each as {method, params}.
func sent(f *castChrome, from int, methods ...string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, r := range f.raws[min(from, len(f.raws)):] {
		var m map[string]any
		_ = json.Unmarshal([]byte(r), &m)
		for _, want := range methods {
			if m["method"] == want {
				out = append(out, m)
			}
		}
	}
	return out
}

func mark(f *castChrome) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.raws)
}

func near(a any, b float64) bool {
	x, ok := a.(float64)
	return ok && math.Abs(x-b) < 0.02
}

// Every event to its CDP call on the page shown, in the page's CSS pixels, at three
// scales: frames as large as the page, half its size (a page twice the frames' long edge),
// and a tall page whose long edge is past 1280.
func TestControlDispatchAndMapping(t *testing.T) {
	v, f := controlView(t)
	if !v.take("L1") || v.take("L2") {
		t.Fatal("take: one holder")
	}
	for _, sc := range []struct {
		name           string
		fw, fh, cw, ch int
	}{{"1:1", 1280, 800, 1280, 800}, {"½", 1280, 800, 2560, 1600}, {"tall", 889, 1280, 820, 1180}} {
		n := sized(v, sc.fw, sc.fh, sc.cw, sc.ch)
		sx, sy := float64(sc.cw)/float64(sc.fw), float64(sc.ch)/float64(sc.fh)
		from := mark(f)
		ok := v.input(msg(n, `[{"type":"move","x":100,"y":50},{"type":"down","x":100,"y":50,"button":"left","count":1},`+
			`{"type":"move","x":110,"y":60},{"type":"up","x":110,"y":60,"button":"left"},{"type":"wheel","x":5,"y":6,"dx":0,"dy":120},`+
			`{"type":"down","x":99999,"y":-5,"button":"right"},{"type":"up","x":99999,"y":-5,"button":"right"}]`))
		if !ok {
			t.Fatalf("%s: not done", sc.name)
		}
		waitFor(t, "the mouse", func() bool { return len(sent(f, from, "Input.dispatchMouseEvent")) == 7 })
		ms := sent(f, from, "Input.dispatchMouseEvent")
		want := []struct {
			typ, button string
			x, y        float64
			buttons     float64
		}{{"mouseMoved", "none", 100, 50, 0}, {"mousePressed", "left", 100, 50, 1}, {"mouseMoved", "left", 110, 60, 1},
			{"mouseReleased", "left", 110, 60, 0}, {"mouseWheel", "none", 5, 6, 0},
			{"mousePressed", "right", float64(sc.fw), 0, 2}, {"mouseReleased", "right", float64(sc.fw), 0, 0}}
		for i, w := range want {
			p := ms[i]["params"].(map[string]any)
			if p["type"] != w.typ || p["button"] != w.button || !near(p["x"], w.x*sx) || !near(p["y"], w.y*sy) || !near(p["buttons"], w.buttons) {
				t.Errorf("%s #%d: %v, want %+v at %g,%g", sc.name, i, p, w, w.x*sx, w.y*sy)
			}
			if ms[i]["sessionId"] == "" || ms[i]["sessionId"] == nil {
				t.Errorf("%s #%d: not on the page's session", sc.name, i)
			}
		}
		if p := ms[4]["params"].(map[string]any); !near(p["deltaY"], 120) {
			t.Errorf("%s: wheel %v", sc.name, p)
		}
		from = mark(f)
		v.input(msg(n, `[{"type":"touch","phase":"start","points":[{"id":0,"x":100,"y":50},{"id":3,"x":200,"y":300}]},{"type":"touch","phase":"end"}]`))
		waitFor(t, "the touch", func() bool { return len(sent(f, from, "Input.dispatchTouchEvent")) == 2 })
		tp := sent(f, from, "Input.dispatchTouchEvent")[0]["params"].(map[string]any)["touchPoints"].([]any)
		p0, p1 := tp[0].(map[string]any), tp[1].(map[string]any)
		if len(tp) != 2 || !near(p0["x"], 100*sx) || !near(p0["y"], 50*sy) || !near(p1["x"], 200*sx) || !near(p1["y"], 300*sy) || !near(p1["id"], 3) {
			t.Errorf("%s: touch %v", sc.name, tp)
		}
	}
	n := sized(v, 1280, 800, 1280, 800)
	from := mark(f)
	v.input(msg(n, `[{"type":"key","down":true,"code":"KeyA","key":"a"},{"type":"key","down":false,"code":"KeyA","key":"a"},`+
		`{"type":"key","down":true,"code":"Enter"},{"type":"key","down":false,"code":"Enter"},`+
		`{"type":"key","down":true,"code":"KeyA","key":"a","mods":2},{"type":"key","down":true,"code":"ShiftLeft","mods":8},`+
		`{"type":"text","text":"日本 ü"},{"type":"text","text":"pasted","paste":true},`+
		`{"type":"touch","phase":"start","points":[{"id":0,"x":10,"y":20}]},{"type":"touch","phase":"end","points":[]},`+
		`{"type":"go","url":"https://example.test/a?b=c"},{"type":"nav","to":"reload"},{"type":"dialog","accept":true,"text":"answer"}]`))
	waitFor(t, "the rest", func() bool {
		return len(sent(f, from, "Page.handleJavaScriptDialog")) == 1
	})
	keys := sent(f, from, "Input.dispatchKeyEvent")
	if len(keys) != 6 {
		t.Fatalf("keys: %v", keys)
	}
	kp := func(i int) map[string]any { return keys[i]["params"].(map[string]any) }
	if p := kp(0); p["type"] != "keyDown" || p["text"] != "a" || p["code"] != "KeyA" || !near(p["windowsVirtualKeyCode"], 65) {
		t.Errorf("a: %v", p)
	}
	if p := kp(1); p["type"] != "keyUp" || p["text"] != nil {
		t.Errorf("a up: %v", p)
	}
	if p := kp(2); p["type"] != "keyDown" || p["text"] != "\r" || p["key"] != "Enter" || !near(p["windowsVirtualKeyCode"], 13) {
		t.Errorf("Enter: %v", p)
	}
	if p := kp(4); p["type"] != "rawKeyDown" || p["text"] != nil || !near(p["modifiers"], 2) {
		t.Errorf("Ctrl+A: %v", p)
	}
	if p := kp(5); p["key"] != "Shift" || !near(p["location"], 1) || !near(p["windowsVirtualKeyCode"], 16) {
		t.Errorf("Shift: %v", p)
	}
	texts := sent(f, from, "Input.insertText")
	if len(texts) != 2 || texts[0]["params"].(map[string]any)["text"] != "日本 ü" {
		t.Errorf("text: %v", texts)
	}
	touch := sent(f, from, "Input.dispatchTouchEvent")
	if len(touch) != 2 || touch[0]["params"].(map[string]any)["type"] != "touchStart" || touch[1]["params"].(map[string]any)["type"] != "touchEnd" {
		t.Errorf("touch: %v", touch)
	}
	if nav := sent(f, from, "Page.navigate"); len(nav) != 1 || nav[0]["params"].(map[string]any)["url"] != "https://example.test/a?b=c" {
		t.Errorf("go: %v", nav)
	}
	if r := sent(f, from, "Page.reload"); len(r) != 1 {
		t.Errorf("reload: %v", r)
	}
	if d := sent(f, from, "Page.handleJavaScriptDialog")[0]["params"].(map[string]any); d["accept"] != true || d["promptText"] != "answer" {
		t.Errorf("dialog: %v", d)
	}

	// a message for another picture: nothing done
	from = mark(f)
	if v.input(msg(n-1, `[{"type":"down","x":1,"y":1,"button":"left"}]`)) {
		t.Error("a message for a replaced picture was done")
	}
	// refused whole: an unknown key, too many events
	if v.input(msg(n, `[{"type":"down","x":1,"y":1,"button":"left"},{"type":"key","down":true,"code":"AudioVolumeUp"}]`)) {
		t.Error("an unknown key was done")
	}
	time.Sleep(200 * time.Millisecond)
	if got := sent(f, from, "Input.dispatchMouseEvent", "Input.dispatchKeyEvent"); len(got) != 0 {
		t.Errorf("sent: %v", got)
	}

	// hand back: the keys and buttons still held are let go (Ctrl+A's a and Shift above,
	// and a button pressed now)
	v.input(msg(n, `[{"type":"down","x":3,"y":4,"button":"middle"}]`))
	waitFor(t, "the press", func() bool { return len(sent(f, from, "Input.dispatchMouseEvent")) == 1 })
	from = mark(f)
	v.release("other") // (another lease's release changes nothing)
	if !v.held() {
		t.Fatal("released by another lease")
	}
	v.release("L1")
	waitFor(t, "the let-go", func() bool { return len(sent(f, from, "Input.dispatchKeyEvent", "Input.dispatchMouseEvent")) == 3 })
	for _, m := range sent(f, from, "Input.dispatchKeyEvent", "Input.dispatchMouseEvent") {
		p := m["params"].(map[string]any)
		if p["type"] != "keyUp" && p["type"] != "mouseReleased" {
			t.Errorf("let go with %v", p)
		}
	}
	if v.input(msg(n, `[{"type":"down","x":1,"y":1,"button":"left"}]`)) {
		t.Error("input after the hand back")
	}
	if !v.take("L3") {
		t.Fatal("taken again")
	}
}

// The user's lines: marked with the lease, never with what was typed.
func TestControlLines(t *testing.T) {
	v, now := testView()
	v.targetInfo(targetInfo{TargetID: "T1", Type: "page", URL: "https://x.test/"}, true)
	for len(v.lookups) < cap(v.lookups) { // (no page to look at: the lines are labelled at once)
		v.lookups <- struct{}{}
	}
	v.typedBy("T1", "L1", false)
	v.typedBy("T1", "L1", false)
	v.typedBy("T1", "L1", true)
	v.keyBy("T1", "Enter", "L1")
	v.scrollBy("T1", 0, 5, "L1")
	v.typed("T1", 3)
	var user, agent []string
	for _, a := range logged(t, v, now) {
		switch {
		case a.By == "user" && a.Lease == "L1":
			user = append(user, a.Text)
		case a.By == "":
			agent = append(agent, a.Text)
		default:
			t.Errorf("a line marked %q %q", a.By, a.Lease)
		}
	}
	if got := strings.Join(user, "|"); got != "typed into a field|pasted into a field|pressed Enter|scrolled down" {
		t.Errorf("the user's lines: %s", got)
	}
	if got := strings.Join(agent, "|"); !strings.HasSuffix(got, "|typed into a field") {
		t.Errorf("the agent's: %s", got)
	}
}

// The pinned page: the agent acting elsewhere doesn't move the picture while the user is in
// control; a page opened from it is shown, and the picture goes back when it closes.
func TestControlPinAndPopups(t *testing.T) {
	v, _ := testView()
	v.targetInfo(targetInfo{TargetID: "T1", Type: "page"}, true)
	v.targetInfo(targetInfo{TargetID: "T2", Type: "page"}, true)
	v.actedOn("T1")
	v.mu.Lock()
	v.cast.target = "T1"
	v.mu.Unlock()
	if !v.take("L") {
		t.Fatal("take")
	}
	v.actedOn("T2")
	if got := v.castTarget(); got != "T1" {
		t.Fatalf("the agent moved the picture: %s", got)
	}
	v.targetInfo(targetInfo{TargetID: "P1", Type: "page", OpenerID: "T1"}, true)
	v.targetInfo(targetInfo{TargetID: "X", Type: "page", OpenerID: "T2"}, true) // (not from a page under control)
	if got := v.castTarget(); got != "P1" {
		t.Fatalf("the pop-up isn't shown: %s", got)
	}
	if !v.refuses("P1", true) || !v.refuses("T1", true) || v.refuses("T2", true) || v.refuses("X", true) || !v.refuses("", false) || !v.refuses("FRAME-OF-T1", true) {
		t.Error("the pages under control")
	}
	v.targetGone("P1", false)
	if got := v.castTarget(); got != "T1" {
		t.Fatalf("back from the pop-up: %s", got)
	}
	v.release("L")
	if got := v.castTarget(); got != "T2" {
		t.Fatalf("after: %s", got)
	}
	if v.refuses("T1", true) || v.refuses("", false) {
		t.Error("refused with nobody in control")
	}
}

// The agent's commands while the user is in control, through the launcher's relay: input
// and navigation on the page under control answered with the error, in place of Chrome's
// answer and between its messages; reading and other pages go on; all of it again after.
func TestControlRefusesTheAgent(t *testing.T) {
	v, f := controlView(t)
	l := &launcher{view: v}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", f.addr())
				if err != nil {
					return
				}
				defer up.Close()
				l.relayAgent(c, up)
			}()
		}
	}()
	ctx := context.Background()
	c, err := dialCDP(ctx, "ws://"+ln.Addr().String()+"/devtools/browser/abc")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": "T1", "flatten": true}, &att); err != nil || att.SessionID == "" {
		t.Fatalf("attach: %v", err)
	}
	click := map[string]any{"type": "mousePressed", "x": 1, "y": 1, "button": "left", "clickCount": 1}
	if err := c.call(ctx, att.SessionID, "Input.dispatchMouseEvent", click, nil); err != nil {
		t.Fatalf("before: %v", err)
	}
	if !v.take("L") {
		t.Fatal("take")
	}
	from := mark(f)
	for _, m := range []struct {
		method string
		params map[string]any
	}{{"Input.dispatchMouseEvent", click}, {"Input.insertText", map[string]any{"text": "x"}},
		{"Page.navigate", map[string]any{"url": "https://x.test/"}}, {"Target.closeTarget", map[string]any{"targetId": "T1"}}} {
		sid := att.SessionID
		if strings.HasPrefix(m.method, "Target.") {
			sid = ""
		}
		err := c.call(ctx, sid, m.method, m.params, nil)
		if err == nil || !strings.Contains(err.Error(), ctlRefusal) {
			t.Errorf("%s while held: %v", m.method, err)
		}
	}
	// reading goes on; another page's input goes on
	if err := c.call(ctx, att.SessionID, "Runtime.evaluate", map[string]any{"expression": "1"}, nil); err != nil {
		t.Errorf("a script while held: %v", err)
	}
	v.targetInfo(targetInfo{TargetID: "OTHER", Type: "page"}, true)
	if err := c.call(ctx, "", "Target.closeTarget", map[string]any{"targetId": "OTHER"}, nil); err != nil {
		t.Errorf("another page while held: %v", err)
	}
	// (a target that isn't a page of the browser's: a frame of the page under control, maybe)
	if err := c.call(ctx, "", "Target.closeTarget", map[string]any{"targetId": "FRAME"}, nil); err == nil || !strings.Contains(err.Error(), ctlRefusal) {
		t.Errorf("a frame's target while held: %v", err)
	}
	if got := sent(f, from, "Input.dispatchMouseEvent", "Input.insertText", "Page.navigate"); len(got) != 0 {
		t.Errorf("Chrome got the agent's refused input: %v", got)
	}
	v.release("L")
	if err := c.call(ctx, att.SessionID, "Input.dispatchMouseEvent", click, nil); err != nil {
		t.Fatalf("after: %v", err)
	}
	if got := sent(f, from, "Input.dispatchMouseEvent"); len(got) != 1 {
		t.Errorf("after the hand back: %v", got)
	}
}

// Control through the launcher's ctl.sock, as the manager's request carries it: the L record
// takes it (a second request 409), I records are done, the request outlives the server's
// header timeout, and its end hands control back with the keys still held let go.
func TestControlOverCtlSock(t *testing.T) {
	was := ctlHeaderWait
	ctlHeaderWait = time.Second
	defer func() { ctlHeaderWait = was }()
	v, f := controlView(t)
	l := &launcher{view: v}
	l.open.Store(true)
	dir, err := os.MkdirTemp("", "ctl")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go l.serveCtl(ln)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "ctl.sock"))
		}}}
	open := func(lease string) (*io.PipeWriter, *http.Response) {
		pr, pw := io.Pipe()
		go func() { _ = sidecar.WriteRecord(pw, sidecar.RecLease, []byte(lease)) }()
		req, _ := http.NewRequest(http.MethodPost, "http://browser/control", pr)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return pw, resp
	}
	pw, resp := open("L1")
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !v.held() {
		t.Fatalf("take: %d", resp.StatusCode)
	}
	pw2, resp2 := open("L2")
	resp2.Body.Close()
	pw2.Close()
	if resp2.StatusCode != 409 {
		t.Fatalf("a second take: %d", resp2.StatusCode)
	}
	n := sized(v, 1280, 800, 1280, 800)
	from := mark(f)
	if err := sidecar.WriteRecord(pw, sidecar.RecInput, msg(n, `[{"type":"key","down":true,"code":"ShiftLeft","mods":8}]`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the key", func() bool { return len(sent(f, from, "Input.dispatchKeyEvent")) == 1 })
	time.Sleep(ctlHeaderWait + 500*time.Millisecond) // (past the server's ReadHeaderTimeout: control is still on)
	from = mark(f)
	if err := sidecar.WriteRecord(pw, sidecar.RecInput, msg(n, `[{"type":"down","x":5,"y":5,"button":"left"}]`)); err != nil {
		t.Fatalf("after its header wait: %v", err)
	}
	waitFor(t, "the press", func() bool { return len(sent(f, from, "Input.dispatchMouseEvent")) == 1 })
	from = mark(f)
	pw.Close()
	waitFor(t, "the hand back", func() bool { return !v.held() })
	waitFor(t, "the let-go", func() bool { return len(sent(f, from, "Input.dispatchKeyEvent", "Input.dispatchMouseEvent")) == 2 })
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Errorf("the response's end: %v", err)
	}
}
