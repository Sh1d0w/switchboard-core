package core

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A design looks the same on the canvas as it does as a page of its own: each artboard, drawn in
// the canvas (the page expandCanvas builds, in the apps' themed sandbox), is the same picture,
// pixel for pixel, as its HTML and CSS drawn as a standalone page at the artboard's width (the
// agent's own flat preview, and what the website or app it designs looks like). On 2026-12-10 an
// agent's screenshots of its design were right and the canvas the user reviewed wasn't.
//
// The pictures are taken over the DevTools protocol on a pipe (--remote-debugging-pipe: no
// websocket, no dependency): the page's viewport is the artboard's (so vh, breakpoints and the
// page's own height are the artboard's), and the screenshot is the artboard's box, beyond the
// viewport too.

// cdp is a DevTools protocol connection to a headless Chromium over its pipe.
type cdp struct {
	cmd    *exec.Cmd
	w      *os.File
	mu     sync.Mutex
	id     int
	wait   map[int]chan cdpMsg
	events chan cdpMsg
	done   chan struct{} // its answers ended
	exited chan struct{} // its process ended

	lessMotion bool // its tabs say the user wants less motion
}

type cdpMsg struct {
	ID        int             `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *struct{ Message string }
	SessionID string `json:"sessionId"`
}

// A browser's first start on a machine reads it from the disk, on the thread that answers: 7 to
// 32 s on fresh GitHub runners, over a command's 60 s on a slow disk.
const (
	cdpStart  = 5 * time.Minute
	cdpAnswer = 60 * time.Second
)

// startCDP starts the browser and returns once it runs a page's script.
func startCDP(t *testing.T, browser string) *cdp {
	t.Helper()
	inR, inW, err := os.Pipe() // the browser reads commands from fd 3
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe() // and writes answers to fd 4
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cmd := exec.Command(browser, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
		"--hide-scrollbars", "--force-device-scale-factor=1", "--font-render-hinting=none", "--disable-lcd-text",
		"--user-data-dir="+filepath.Join(dir, "profile"), "--remote-debugging-pipe", "about:blank")
	cmd.ExtraFiles = []*os.File{inR, outW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}  // killed with its helpers
	stderr, err := os.Create(filepath.Join(dir, "stderr")) // a file: a helper holding it open can't hold up Wait
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	inR.Close()
	outW.Close()
	c := &cdp{cmd: cmd, w: inW, wait: map[int]chan cdpMsg{}, events: make(chan cdpMsg, 4096), done: make(chan struct{}), exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(c.exited) }()
	go func() {
		defer close(c.done)
		r := bufio.NewReaderSize(outR, 1<<20)
		for {
			b, err := r.ReadBytes(0)
			if err != nil {
				return
			}
			var m cdpMsg
			if json.Unmarshal(bytes.TrimSuffix(b, []byte{0}), &m) != nil {
				continue
			}
			if m.ID != 0 {
				c.mu.Lock()
				ch := c.wait[m.ID]
				delete(c.wait, m.ID)
				c.mu.Unlock()
				if ch != nil {
					ch <- m
				}
				continue
			}
			select {
			case c.events <- m:
			default:
			}
		}
	}()
	// The browser is asked to close and given time to: its other processes end with it, and none
	// is still writing to the profile when the test's directory is removed. Killed only if it
	// doesn't.
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(c.state(stderr.Name()))
		}
		_ = c.send(map[string]any{"id": 1 << 30, "method": "Browser.close"})
		select {
		case <-c.exited:
		case <-time.After(10 * time.Second):
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // (and what a crash left behind)
		<-c.exited
		inW.Close()
		outR.Close()
	})
	t0 := time.Now()
	if err := c.ready(t0.Add(cdpStart)); err != nil {
		t.Fatalf("%s didn't start: %v (after %s)", browser, err, time.Since(t0).Round(time.Second))
	}
	return c
}

// ready opens a tab, runs a script in it and closes it.
func (c *cdp) ready(by time.Time) error {
	var tgt struct{ TargetID string }
	if err := c.callIn(time.Until(by), "", "Target.createTarget", map[string]any{"url": "about:blank"}, &tgt); err != nil {
		return err
	}
	var att struct{ SessionID string }
	if err := c.callIn(time.Until(by), "", "Target.attachToTarget", map[string]any{"targetId": tgt.TargetID, "flatten": true}, &att); err != nil {
		return err
	}
	if err := c.callIn(time.Until(by), att.SessionID, "Runtime.evaluate", map[string]any{"expression": "1"}, nil); err != nil {
		return err
	}
	return c.callIn(time.Until(by), "", "Target.closeTarget", map[string]any{"targetId": tgt.TargetID}, nil)
}

// state: what the browser's process is doing (a main thread in D waits for the disk), how much it
// has read, and the end of what it said on stderr.
func (c *cdp) state(stderr string) string {
	var b strings.Builder
	select {
	case <-c.done: // (its pipe closes just before its exit is known)
		select {
		case <-c.exited:
		case <-time.After(time.Second):
		}
	default:
	}
	select {
	case <-c.exited:
		fmt.Fprintf(&b, "the browser ended: %s\n", c.cmd.ProcessState)
	default:
		p := fmt.Sprintf("/proc/%d/", c.cmd.Process.Pid)
		status, _ := os.ReadFile(p + "status")
		wchan, _ := os.ReadFile(p + "wchan")
		io, _ := os.ReadFile(p + "io")
		fmt.Fprintf(&b, "the browser is running, its main thread in %s\n", wchan)
		for line := range strings.Lines(string(status) + string(io)) {
			if strings.HasPrefix(line, "State:") || strings.HasPrefix(line, "read_bytes:") {
				b.WriteString(line)
			}
		}
	}
	said, _ := os.ReadFile(stderr)
	fmt.Fprintf(&b, "its stderr:\n%s", said[max(0, len(said)-8<<10):])
	return b.String()
}

func (c *cdp) send(msg map[string]any) error {
	b, _ := json.Marshal(msg)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.w.Write(append(b, 0))
	return err
}

func (c *cdp) call(session, method string, params any, out any) error {
	return c.callIn(cdpAnswer, session, method, params, out)
}

func (c *cdp) callIn(d time.Duration, session, method string, params any, out any) error {
	c.mu.Lock()
	c.id++
	id := c.id
	ch := make(chan cdpMsg, 1)
	c.wait[id] = ch
	c.mu.Unlock()
	msg := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		msg["sessionId"] = session
	}
	if err := c.send(msg); err != nil {
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	case <-time.After(d):
		return fmt.Errorf("%s: no answer", method)
	case <-c.done:
		return fmt.Errorf("%s: the browser went away", method)
	case <-c.exited:
		return fmt.Errorf("%s: the browser ended", method)
	}
}

// waitEvent waits for an event of the session (others are dropped).
func (c *cdp) waitEvent(session, method string, d time.Duration) error {
	end := time.After(d)
	for {
		select {
		case m := <-c.events:
			if m.SessionID == session && m.Method == method {
				return nil
			}
		case <-end:
			return fmt.Errorf("no %s", method)
		case <-c.done:
			return fmt.Errorf("%s: the browser went away", method)
		case <-c.exited:
			return fmt.Errorf("%s: the browser ended", method)
		}
	}
}

// shot loads a page in a tab of the given viewport, runs prep (a script whose promise answers the
// box to take, {x, y, w, h}), and takes that box.
func (c *cdp) shot(file string, vw, vh int, prep string) (image.Image, map[string]any, error) {
	var tgt struct{ TargetID string }
	if err := c.call("", "Target.createTarget", map[string]any{"url": "about:blank"}, &tgt); err != nil {
		return nil, nil, err
	}
	defer c.call("", "Target.closeTarget", map[string]any{"targetId": tgt.TargetID}, nil)
	var att struct{ SessionID string }
	if err := c.call("", "Target.attachToTarget", map[string]any{"targetId": tgt.TargetID, "flatten": true}, &att); err != nil {
		return nil, nil, err
	}
	s := att.SessionID
	for _, m := range []string{"Page.enable", "Runtime.enable"} {
		if err := c.call(s, m, map[string]any{}, nil); err != nil {
			return nil, nil, err
		}
	}
	_ = c.call(s, "Page.bringToFront", map[string]any{}, nil)
	_ = c.call(s, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}, nil)
	_ = c.call(s, "Page.setBypassCSP", map[string]any{"enabled": true}, nil)
	if err := c.call(s, "Emulation.setDeviceMetricsOverride", map[string]any{"width": vw, "height": vh, "deviceScaleFactor": 1, "mobile": false}, nil); err != nil {
		return nil, nil, err
	}
	if c.lessMotion {
		if err := c.call(s, "Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil); err != nil {
			return nil, nil, err
		}
	}
	// (events from before the page: the empty tab's own load is not this page's)
	for drained := false; !drained; {
		select {
		case <-c.events:
		default:
			drained = true
		}
	}
	if err := c.call(s, "Page.navigate", map[string]any{"url": "file://" + file}, nil); err != nil {
		return nil, nil, err
	}
	if err := c.waitEvent(s, "Page.loadEventFired", 60*time.Second); err != nil {
		return nil, nil, err
	}
	// the load, then the fonts and pictures, then two frames (what a size observer and the
	// canvas's own next frame do is done by then; a tab that draws no frames goes on after 400 ms)
	const settle = `new Promise(function (ok) {
	  function frames() { return Promise.race([new Promise(function (r) { requestAnimationFrame(function () { requestAnimationFrame(r); }); }), new Promise(function (r) { setTimeout(r, 400); })]); }
	  function cap(p) { return Promise.race([p, new Promise(function (r) { setTimeout(r, 5000); })]); }
	  function go() { cap(document.fonts ? document.fonts.ready : Promise.resolve()).then(function () {
	    var imgs = Array.prototype.slice.call(document.images);
	    document.querySelectorAll('.artboard').forEach(function (ab) { if (ab.shadowRoot) imgs = imgs.concat(Array.prototype.slice.call(ab.shadowRoot.querySelectorAll('img'))); });
	    imgs.forEach(function (i) { if (i.loading === 'lazy') i.loading = 'eager'; }); // (both pictures alike: one below the fold loads)
	    return Promise.race([new Promise(function (r) { setTimeout(r, 5000); }),
	      Promise.all(imgs.map(function (i) { return (i.complete ? Promise.resolve() : new Promise(function (r) { i.onload = i.onerror = r; }))
	        .then(function () { return i.decode ? i.decode().catch(function () {}) : 0; }); }))]); // (decoding="async": decoded, so it is painted)
	  }).then(frames).then(function () { setTimeout(function () { ok(true); }, 60); }); }
	  if (document.readyState === 'complete') go(); else addEventListener('load', go);
	})`
	var res struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails *struct {
			Text      string
			Exception struct{ Description string }
		}
	}
	eval := func(expr string) error {
		res.ExceptionDetails = nil
		if err := c.call(s, "Runtime.evaluate", map[string]any{"expression": expr, "awaitPromise": true, "returnByValue": true}, &res); err != nil {
			return err
		}
		if res.ExceptionDetails != nil {
			return fmt.Errorf("%s %s", res.ExceptionDetails.Text, res.ExceptionDetails.Exception.Description)
		}
		return nil
	}
	if err := eval(settle); err != nil {
		return nil, nil, err
	}
	if err := eval(prep); err != nil {
		return nil, nil, err
	}
	var box map[string]any
	if err := json.Unmarshal(res.Result.Value, &box); err != nil {
		return nil, nil, fmt.Errorf("the page's box: %v (%s)", err, res.Result.Value)
	}
	if err := eval(settle); err != nil {
		return nil, nil, err
	}
	num := func(k string) float64 { f, _ := box[k].(float64); return f }
	if num("w") < 1 || num("h") < 1 {
		return nil, box, fmt.Errorf("an empty box: %v", box)
	}
	var cap struct{ Data string }
	if err := c.call(s, "Page.captureScreenshot", map[string]any{"format": "png", "captureBeyondViewport": true,
		"clip": map[string]any{"x": num("x"), "y": num("y"), "width": num("w"), "height": num("h"), "scale": 1}}, &cap); err != nil {
		return nil, box, err
	}
	b, err := base64.StdEncoding.DecodeString(cap.Data)
	if err != nil {
		return nil, box, err
	}
	img, err := png.Decode(bytes.NewReader(b))
	return img, box, err
}

// flatArtboards: each artboard of a canvas source as the page of its own it stands for: the
// design's CSS (as the canvas styles it with), the artboard's <section> with the SVG definitions
// it uses, in a body; a dark artboard (data-theme="dark") in a dark page.
func flatArtboards(src string) map[string]string {
	boards := canvasBoards(src)
	design := canvasPageDesign(src, boards)
	defs, _ := canvasDefs(src)
	cssRefs := canvasCSSRefs(design)
	out := map[string]string{}
	for _, bd := range boards {
		head := `<!doctype html><html><head><meta charset="utf-8">`
		if strings.EqualFold(boardAttr(bd, "data-theme"), "dark") {
			head += `<meta name="color-scheme" content="dark">`
		}
		out[bd.id] = head + "<style>\n" + design + "\n</style></head><body>\n" + canvasWithDefs(bd.html, defs, cssRefs) + "\n</body></html>\n"
	}
	return out
}

// canvasAppHead: the head the apps' sandboxes open a page that asks for their theme with
// (Sh1d0w/switchboard:src/previewsandbox.cpp themed; switchboard-android Sandbox.kt head): the
// desktop's Tokyo Night, with the app's own font.
const canvasAppHead = `<!doctype html><html data-sb-theme="dark"><head><meta charset="utf-8"><style id="sb-theme">:root{color-scheme:dark;--sb-bg:#1a1b26;--sb-surface:#16161e;--sb-surface-2:#1f2030;--sb-line:#292e42;--sb-text:#c0caf5;--sb-strong:#c0caf5;--sb-muted:#565f89;--sb-accent:#7aa2f7;--sb-on-accent:#10131f;--sb-accent-soft:rgba(122,162,247,0.14);--sb-ok:#9ece6a;--sb-warn:#e0af68;--sb-bad:#f7768e;--sb-info:#7dcfff;--sb-magenta:#bb9af7;--sb-blue:#7aa2f7;--sb-orange:#ff9e64;--sb-radius:6px;--sb-font:"Adwaita Sans", system-ui, sans-serif;--sb-mono:ui-monospace, monospace;--sb-font-size:13px}</style>`

// the flat page's box: the document as tall as its content (its body's margins too) and as far as
// it scrolls (what a full-page screenshot takes), at least a fixed-height screen's height
const flatBox = `(function () { var still = '*,*::before,*::after{animation:none!important;transition:none!important;caret-color:transparent!important}'; var st = document.createElement('style'); st.textContent = still; document.head.appendChild(st);
  var r = document.documentElement.getBoundingClientRect(), cs = getComputedStyle(document.documentElement);
  var h = Math.ceil(r.bottom + (parseFloat(cs.marginBottom) || 0) - 0.001), sh = document.documentElement.scrollHeight; // (html's own margins too)
  if (sh > window.innerHeight) h = Math.max(h, sh);
  var fixed = +(document.querySelector('.artboard') || {getAttribute: function () { return 0; }}).getAttribute('data-height') || 0;
  return { x: 0, y: 0, w: document.documentElement.clientWidth, h: fixed > 0 ? Math.max(fixed, h) : h }; })()`

// the artboard's frame alone in the canvas, at full size where the page starts: the rest of the
// page hidden, the frame's rounded corners, shadow, caption and region numbers off (the canvas's
// own, not the design's). The artboard keeps a transform, as the canvas's zoomed world gives it
// one: a fixed box that isn't held in the artboard's window is placed by the artboard there.
func canvasBox(id string) string {
	return `(function () { var ab = Array.prototype.filter.call(document.querySelectorAll('.artboard'), function (a) { return a.getAttribute('data-artboard') === ` + strconv.Quote(id) + `; })[0];
  Array.prototype.forEach.call(document.body.children, function (c) { c.style.setProperty('display', 'none', 'important'); });
  document.body.appendChild(ab);
  document.documentElement.style.cssText = 'overflow:visible;height:auto;background:#808080'; document.body.style.cssText = 'overflow:visible;height:auto;margin:0;padding:0;background:#808080';
  ab.style.cssText = 'display:block;position:absolute;left:0;top:0;margin:0;padding:0;transform:translate(0);width:auto;height:auto';
  var sr = ab.shadowRoot, sh = new CSSStyleSheet();
  var still = '*,*::before,*::after{animation:none!important;transition:none!important;caret-color:transparent!important}';
  sh.replaceSync(still + '.sb-cap,.sb-labs{display:none!important}.sb-frame{border-radius:0!important;box-shadow:none!important;margin:0!important}');
  sr.adoptedStyleSheets = sr.adoptedStyleSheets.concat([sh]);
  var f = sr.querySelector('.sb-frame').getBoundingClientRect();
  return { x: f.left, y: f.top, w: f.width, h: f.height }; })()`
}

// pixelDiff: how many pixels of the two pictures' common part differ (by more than tol in a
// channel), the picture of where (the flat one dimmed, the differences red), and the sizes.
func pixelDiff(a, b image.Image, tol int) (int, *image.RGBA) {
	ab, bb := a.Bounds(), b.Bounds()
	w, h := max(ab.Dx(), bb.Dx()), max(ab.Dy(), bb.Dy())
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), &image.Uniform{color.RGBA{255, 0, 255, 255}}, image.Point{}, draw.Src) // (outside one of them)
	n := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			inA, inB := x < ab.Dx() && y < ab.Dy(), x < bb.Dx() && y < bb.Dy()
			if !inA || !inB {
				n++
				continue
			}
			r1, g1, b1, _ := a.At(ab.Min.X+x, ab.Min.Y+y).RGBA()
			r2, g2, b2, _ := b.At(bb.Min.X+x, bb.Min.Y+y).RGBA()
			d := max(absDiff(r1, r2), absDiff(g1, g2), absDiff(b1, b2)) >> 8
			if int(d) > tol {
				n++
				out.Set(x, y, color.RGBA{255, 0, 0, 255})
			} else {
				out.Set(x, y, color.RGBA{uint8(r1 >> 9), uint8(g1 >> 9), uint8(b1 >> 9), 255})
			}
		}
	}
	return n, out
}

func absDiff(a, b uint32) uint32 {
	if a > b {
		return a - b
	}
	return b - a
}

// sideBySide: flat | canvas | differences, on grey.
func sideBySide(imgs ...image.Image) *image.RGBA {
	w, h := 0, 0
	for _, im := range imgs {
		w += im.Bounds().Dx() + 16
		h = max(h, im.Bounds().Dy())
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), &image.Uniform{color.RGBA{60, 60, 60, 255}}, image.Point{}, draw.Src)
	x := 0
	for _, im := range imgs {
		draw.Draw(out, image.Rect(x, 0, x+im.Bounds().Dx(), im.Bounds().Dy()), im, im.Bounds().Min, draw.Src)
		x += im.Bounds().Dx() + 16
	}
	return out
}

// boardAttr: an attribute of the artboard's own <section> tag.
func boardAttr(bd canvasBoard, name string) string {
	end := strings.IndexByte(bd.html, '>')
	if end < 0 {
		return ""
	}
	v, _ := tagAttr(strings.TrimPrefix(bd.html[:end], "<section"), name)
	return v
}

// snapshotOf: the artboard's picture as the app copies it (window.sbCanvas.snapshot), at the
// artboard's own size (it is drawn at twice that, or less for a large one: each pixel the
// average of the picture's pixels it covers)
func (c *cdp) snapshotOf(file string, vw, vh int, id string) (image.Image, error) {
	_, box, err := c.shot(file, vw, vh, `new Promise(function (ok, fail) {
  var tok = window.sbCanvas.snapshot(`+strconv.Quote(id)+`, {});
  (function poll() { var r = window.sbCanvas.snapshotResult(tok); if (!r) return setTimeout(poll, 50);
    if (!r.ok) return fail(new Error(r.error)); var f = document.querySelector('.artboard[data-artboard=' + JSON.stringify(`+strconv.Quote(id)+`) + ']').shadowRoot.querySelector('.sb-frame');
    ok({x: 0, y: 0, w: 1, h: 1, data: r.data, fw: f.offsetWidth, fh: f.offsetHeight}); })();
})`)
	if err != nil {
		return nil, err
	}
	data, _ := box["data"].(string)
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(data, "data:image/png;base64,"))
	if err != nil {
		return nil, err
	}
	big, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	fw, _ := box["fw"].(float64)
	fh, _ := box["fh"].(float64)
	r := big.Bounds()
	if fw < 1 || fh < 1 {
		return nil, fmt.Errorf("no frame: %v", box["fw"])
	}
	kx, ky := float64(r.Dx())/fw, float64(r.Dy())/fh
	out := image.NewRGBA(image.Rect(0, 0, int(fw), int(fh)))
	for y := 0; y < int(fh); y++ {
		for x := 0; x < int(fw); x++ {
			x0, x1 := int(float64(x)*kx), max(int(float64(x)*kx)+1, int(float64(x+1)*kx))
			y0, y1 := int(float64(y)*ky), max(int(float64(y)*ky)+1, int(float64(y+1)*ky))
			var sum [4]uint32
			n := uint32(0)
			for sy := y0; sy < min(y1, r.Dy()); sy++ {
				for sx := x0; sx < min(x1, r.Dx()); sx++ {
					cr, cg, cb, ca := big.At(r.Min.X+sx, r.Min.Y+sy).RGBA()
					sum[0] += cr >> 8
					sum[1] += cg >> 8
					sum[2] += cb >> 8
					sum[3] += ca >> 8
					n++
				}
			}
			if n == 0 {
				continue
			}
			o := out.PixOffset(x, y)
			for i := range 4 {
				out.Pix[o+i] = uint8(sum[i] / n)
			}
		}
	}
	return out, nil
}

type flatResult struct {
	ID          string
	Flat, Board image.Rectangle
	Diff        int
	Pct         float64
	// the picture the app copies (snap): its size and how far it is from the canvas's
	Copy     image.Rectangle
	CopyDiff int
	CopyPct  float64
}

// compareCanvas draws every artboard of a canvas page (or source) flat and in the canvas, and
// says how far apart they are; with dir, the pictures go there (<name>_<id>.png: flat | canvas |
// differences).
func compareCanvas(t *testing.T, c *cdp, name, page, dir string, snap bool) []flatResult {
	t.Helper()
	src := page
	if canvasPageDesignRe.MatchString(page) { // (a built page: its source, CSS and pictures in place)
		s, err := keepDesign(compactCanvas(page), page)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		src = s
	}
	work := t.TempDir()
	built := strings.Replace(expandCanvas(src), canvasCSPMeta, "", 1)
	canvasFile := filepath.Join(work, "canvas.html")
	if err := os.WriteFile(canvasFile, []byte(canvasAppHead+built), 0o600); err != nil {
		t.Fatal(err)
	}
	flats := flatArtboards(src)
	ids := make([]string, 0, len(flats))
	for id := range flats {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []flatResult
	for _, id := range ids {
		var bd canvasBoard
		for _, b := range canvasBoards(src) {
			if b.id == id {
				bd = b
			}
		}
		w, _ := strconv.Atoi(boardAttr(bd, "data-width"))
		if w <= 0 {
			w = 1440
		}
		w = max(240, min(3840, w))
		vh, _ := strconv.Atoi(boardAttr(bd, "data-height"))
		if vh <= 0 {
			vh = 900
			if w <= 480 {
				vh = 844
			}
		}
		ff := filepath.Join(work, "flat_"+id+".html")
		if err := os.WriteFile(ff, []byte(flats[id]), 0o600); err != nil {
			t.Fatal(err)
		}
		fi, _, err := c.shot(ff, w, vh, flatBox)
		if err != nil {
			t.Fatalf("%s %s flat: %v", name, id, err)
		}
		// (in a window of another size than the artboard's: nothing may go by the canvas's own)
		ci, _, err := c.shot(canvasFile, w+200, vh+173, canvasBox(id))
		if err != nil {
			t.Fatalf("%s %s canvas: %v", name, id, err)
		}
		n, d := pixelDiff(fi, ci, 24)
		total := max(fi.Bounds().Dx(), ci.Bounds().Dx()) * max(fi.Bounds().Dy(), ci.Bounds().Dy())
		r := flatResult{ID: id, Flat: fi.Bounds(), Board: ci.Bounds(), Diff: n, Pct: 100 * float64(n) / float64(max(total, 1))}
		var sd *image.RGBA
		var si image.Image
		if snap {
			si, err = c.snapshotOf(canvasFile, w+200, vh+173, id)
			if err != nil {
				t.Fatalf("%s %s copied: %v", name, id, err)
			}
			r.Copy = si.Bounds()
			r.CopyDiff, sd = pixelDiff(ci, si, 48) // (averaged from twice the size: edges are softer)
			r.CopyPct = 100 * float64(r.CopyDiff) / float64(max(1, max(ci.Bounds().Dx(), si.Bounds().Dx())*max(ci.Bounds().Dy(), si.Bounds().Dy())))
		}
		out = append(out, r)
		if dir != "" && si != nil {
			if f, err := os.Create(filepath.Join(dir, name+"_"+id+"_copy.png")); err == nil {
				_ = png.Encode(f, sideBySide(ci, si, sd))
				f.Close()
			}
		}
		if dir != "" {
			f, err := os.Create(filepath.Join(dir, name+"_"+id+".png"))
			if err == nil {
				_ = png.Encode(f, sideBySide(fi, ci, d))
				f.Close()
			}
		}
	}
	return out
}

// Real canvases (SB_CANVAS_DIR: artifacts as GET /artifacts/{id} answers them, *.json, or built
// pages, *.html), drawn flat and in the canvas; SB_CANVAS_OUT keeps the pictures. Not run
// otherwise: the canvases are someone's designs, not the repository's.
func TestRealCanvasesLookAsTheirPages(t *testing.T) {
	dir := os.Getenv("SB_CANVAS_DIR")
	if dir == "" {
		t.Skip("SB_CANVAS_DIR not set")
	}
	c := startCDP(t, canvasBrowser(t))
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	outDir := os.Getenv("SB_CANVAS_OUT")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		page := string(b)
		if strings.HasSuffix(f, ".json") {
			var a struct{ Content string }
			if json.Unmarshal(b, &a) != nil || a.Content == "" {
				continue
			}
			page = a.Content
		} else if !strings.HasSuffix(f, ".html") {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		for _, r := range compareCanvas(t, c, name, page, outDir, os.Getenv("SB_CANVAS_COPY") != "") {
			t.Logf("%s %s: flat %dx%d, canvas %dx%d, %d px differ (%.2f%%); copied %dx%d, %.2f%% from the canvas", name, r.ID, r.Flat.Dx(), r.Flat.Dy(), r.Board.Dx(), r.Board.Dy(), r.Diff, r.Pct, r.Copy.Dx(), r.Copy.Dy(), r.CopyPct)
		}
	}
}

// Every way an artboard drew otherwise than its page, each in an artboard of its own, drawn flat
// and in the canvas: the same picture (a few pixels of antialiasing aside).
func TestCanvasArtboardsLookAsTheirPages(t *testing.T) {
	c := startCDP(t, canvasBrowser(t))
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Pages</title>
<style id="design">
@layer base { *, ::before, ::after { box-sizing: border-box; margin: 0; padding: 0; } html, :host { line-height: 1.5; font-family: monospace; } }
.card { width: 200px; padding: 10px; border: 4px solid #345; background: #def; }
.abs { position: absolute; right: 0; bottom: 0; width: 40px; height: 40px; background: #c33; }
.mid { width: 30vmin; height: 10vh; background: #3a3; }
</style>
<style>.remmed { width: 10rem; height: 2rem; background: #93c; }</style>
</head><body>
<section class="artboard" data-artboard="A" data-title="A · no reset: body's margin, content-box" data-width="400"><div class="card" data-region="A1" data-label="Card"><p style="margin:12px 0">Text in a card</p></div></section>
<section class="artboard" data-artboard="B" data-title="B · body's background fills the page" data-width="400" data-height="300"><style>body { background: rgb(20, 30, 60); color: #eee; margin: 0 }</style><h1 data-region="B1" data-label="Title">Short page</h1></section>
<section class="artboard" data-artboard="C" data-title="C · the root's font size and rem" data-width="400"><style>html { font-size: 14px }</style><div class="remmed" data-region="C1" data-label="Box"></div><p style="font-size:1.5rem">One and a half rem</p></section>
<section class="artboard" data-artboard="D" data-title="D · absolute to the page, vmin, vh" data-width="390" data-height="500"><div class="mid" data-region="D1" data-label="Box"><div class="abs"></div></div></section>
<section class="artboard" data-artboard="E" data-title="E · a dark page" data-theme="dark" data-width="360"><p data-region="E1" data-label="Text">Dark by default</p><button>Button</button></section>
<section class="artboard" data-artboard="F" data-title="F · html's height and its background" data-width="400" data-height="260"><style>html, body { height: 100% } html { background: linear-gradient(#fdd, #ddf) } .fill { height: 50%; background: #0a0 }</style><div class="fill" data-region="F1" data-label="Half"></div></section>
<section class="artboard" data-artboard="H" data-title="H · the app's theme isn't the page's" data-width="400"><p style="font-family: var(--sb-font, serif); color: var(--sb-accent, rgb(160, 0, 0)); padding: var(--sb-radius, 4px)" data-region="H1" data-label="Text">The page's own fallbacks</p></section>
<section class="artboard" data-artboard="I" data-title="I · a breakpoint in rem, the root's size apart" data-width="640"><style>html { font-size: 10px } .bp { height: 20px; background: #c33 } @media (min-width: 40rem) { .bp { background: #3a3 } } @media (min-width: 41rem) { .bp { height: 60px } }</style><div class="bp" data-region="I1" data-label="Bar"></div></section>
<section class="artboard" data-artboard="J" data-title="J · a page taller than its fixed window" data-width="400" data-height="200"><style>body { margin: 0; background: #eef } .tall { height: 300px; border-bottom: 6px solid #36c }</style><div class="tall" data-region="J1" data-label="Tall">Scrolls in its window</div></section>
<section class="artboard" data-artboard="G" data-title="G · rules on the artboard itself" data-width="400" style="padding: 6px; border: 3px solid #f80"><style>.artboard { font: 18px serif; color: #333; background: #ffe } section.artboard[data-artboard="G"] p { letter-spacing: 2px }</style><p data-region="G1" data-label="Text">On the artboard</p></section>
<section class="artboard" data-artboard="K" data-title="K · the page's html and body are no div, nor the canvas's own boxes" data-width="400"><style>div { padding: 5px; border: 2px solid #c33 } span { display: block; height: 9px; background: #c33 } [class] { border-left: 3px solid #0a0 } [style] { border-right: 4px solid #00c } * + * { margin-top: 21px } :last-child { padding-bottom: 5px } :first-child { margin-top: 13px } section > * + * { margin-left: 30px } :host(.artboard) { display: none } :host-context(body) .card { background: #f00 }</style><div class="card" data-region="K1" data-label="Card">A div</div></section>
<section class="artboard" data-artboard="L" data-title="L · :root over html, wherever; an SVG's size in rem; its own @property" data-width="400"><style>:root { font-size: 20px } html { font-size: 10px } html:root .remmed { border-left: 1rem solid #333 } @property --own-w { syntax: "<length>"; inherits: false; initial-value: 120px } .prop { width: var(--own-w); height: 10px; background: #963 }</style><div class="remmed" data-region="L1" data-label="Box"></div><div class="prop"></div><svg width="5rem" height="1.5rem"><rect width="100%" height="100%" fill="#369"/></svg></section>
<section class="artboard" data-artboard="M" data-title="M · nested rules; a root font size in rem, said roundabout" data-width="400" data-height="300"><style>html:not(.x) { --fs: 1.25rem; font-size: var(--fs) } body { margin: 0 } .n { height: 50vh; width: 10rem; background: #c93; &:hover { color: red } border-bottom: 0.5rem solid #333; .in & { margin-left: 5vw } @media (min-width: 20rem) { padding-top: 1rem } }</style><div class="in"><div class="n" data-region="M1" data-label="Box">2em wide text</div></div></section>
<section class="artboard" data-artboard="N" data-title="N · strings, names and comments are left as they are" data-width="400"><style>.g { display: grid; grid-template-areas: "nav body"; grid-template-columns: 100px 1fr } .g .a { grid-area: nav; background: #fcc } .g .b { grid-area: body ; background: #ccf }
.s::before { content: "the body is 100vh; html { } /* 2rem" } .s::after { content: " */ }" } .v { --space-2rem: 40px; width: var(--space-2rem); height: 20px; background: #c3c; animation: body 1s }
html>body { border-top: 4px solid #393 } [data-kind="html body"] { color: #a00 } @keyframes body { from { opacity: 1 } to { opacity: 1 } } .w-\[10vw\] { width: 10vw; height: 1rem; background: url("data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg' width='8' height='8'><rect width='4' height='4' fill='%23c33'/></svg>") #eee }</style><div class="g" data-region="N1" data-label="Grid"><div class="a">nav</div><div class="b" data-kind="html body">body</div></div><p class="s"></p><div class="v"></div><div class="w-[10vw]"></div></section>
<section class="artboard" data-artboard="O" data-title="O · a gradient on a page shorter than its window" data-width="400" data-height="320"><style>body { margin: 0; background: linear-gradient(#f00, #00f) }</style><div style="height: 120px" data-region="O1" data-label="Short">Short</div></section>
<section class="artboard" data-artboard="P" data-title="P · fixed boxes and a fixed background in a longer page" data-width="400" data-height="300"><style>body { margin: 0; background: linear-gradient(#fc9, #9cf) fixed } .bar { position: fixed; left: 0; right: 0; bottom: 0; height: 40px; background: #333 } .tall { height: 500px; border-left: 8px solid #393 }</style><div class="tall" data-region="P1" data-label="Tall">Tall</div><div class="bar"></div></section>
<section class="artboard" data-artboard="Q" data-title="Q · a page as tall as its window, with more in it" data-width="400" data-height="200"><style>html, body { height: 100%; margin: 0 } .tall { height: 350px; background: linear-gradient(#eee, #999) }</style><div class="tall" data-region="Q1" data-label="Tall">Tall</div></section>
<section class="artboard" data-artboard="S" data-title="S · body's overflow is the window's: its margin still collapses" data-width="400"><style>body { margin: 8px; overflow-x: hidden; background: #eef } h1 { margin: 30px 0; background: #fee }</style><h1 data-region="S1" data-label="Title">Title</h1></section>
<section class="artboard" data-artboard="T" data-title="T · and what is longer than body still shows" data-width="400" data-height="200"><style>html, body { height: 100%; margin: 0 } body { overflow-x: hidden } .tall { height: 350px; background: linear-gradient(#eee, #999) }</style><div class="tall" data-region="T1" data-label="Tall">Tall</div></section>
<section class="artboard" data-artboard="R" data-title="R · html's own margin, border and padding" data-width="400" data-height="300"><style>html { margin: 20px; padding: 10px; border: 5px solid #c33; background: #eef url("data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg' width='40' height='40'><rect width='40' height='40' fill='%23393'/></svg>") no-repeat right 10px bottom 10px } body { background: #cfc } .abs { position: absolute; top: 0; left: 0; width: 30px; height: 30px; background: #c33 }</style><div class="card" data-region="R1" data-label="Card">Card</div><div class="abs"></div></section>
</body></html>`
	for _, r := range compareCanvas(t, c, "synthetic", src, os.Getenv("SB_CANVAS_OUT"), true) {
		if r.Flat.Dx() != r.Board.Dx() || r.Flat.Dy() != r.Board.Dy() || r.Diff > 8 {
			t.Errorf("artboard %s: flat %dx%d, in the canvas %dx%d, %d pixels differ (%.2f%%)", r.ID, r.Flat.Dx(), r.Flat.Dy(), r.Board.Dx(), r.Board.Dy(), r.Diff, r.Pct)
		}
		// (the picture copies it: the same, but for the softer edges of a picture drawn at twice the size)
		if r.Copy.Dx() != r.Board.Dx() || r.Copy.Dy() != r.Board.Dy() || r.CopyPct > 2 {
			t.Errorf("artboard %s copied as a picture: %dx%d, %d pixels differ from the canvas's (%.2f%%)", r.ID, r.Copy.Dx(), r.Copy.Dy(), r.CopyDiff, r.CopyPct)
		}
	}
}

// A region drawn on its own (the app's "Copy A3 as an image"): its part of the artboard with a
// margin, at twice its size however tall the artboard, never past the artboard; one scrolled out
// of its list is brought into it, and the user's scroll position stays.
func TestCanvasDrawsOneSection(t *testing.T) {
	c := startCDP(t, canvasBrowser(t))
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Sections</title>
<style id="design">body { margin: 0; background: #fff } .strip { scrollbar-width: none; position: absolute; margin: 0; left: 20px; width: 200px; height: 60px; overflow: auto; white-space: nowrap; font: 16px/20px monospace } .list { position: absolute; left: 20px; top: 200px; width: 200px; height: 120px; overflow: auto; scroll-behavior: smooth } .head { position: sticky; top: 0; height: 20px; background: rgb(0, 160, 0) } .row { height: 40px; background: rgb(220, 220, 220) } .row:last-child { height: 70px } .fade::after { content: 'x' } .bare { scrollbar-width: auto } .bare::-webkit-scrollbar { display: none } .last > :last-child { background: rgb(0, 0, 200) !important; height: 40px } .ends::before, .ends::after { content: ''; flex: 0 0 24px }</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · Parts" data-width="400" data-height="400">
<div data-region="A1" data-label="Red box" style="position:absolute;left:50px;top:50px;width:100px;height:40px;background:rgb(200,0,0)"></div>
<div class="list"><div class="head"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="A2" style="background:rgb(0,0,200)">Six</div><div class="row"></div></div>
<div data-region="A3" data-label="Reaches out" style="position:absolute;left:-30px;top:340px;width:80px;height:30px;background:rgb(200,0,200)"></div>
<div data-region="A4" data-label="Hidden" style="display:none">x</div></section>
<section class="artboard" data-artboard="C" data-title="C · Lists" data-width="400" data-height="400">
<div class="strip" style="top:0"><span>one one one one</span> <span>two two two two</span> <span>three three three</span> <span data-region="C1" style="background:rgb(0,0,200);color:rgb(0,0,200)">four four</span> <span>five five five five five</span></div>
<pre class="strip" style="top:80px">1
2
3
4
5
6
7
<span data-region="C2" style="background:rgb(0,0,200);color:rgb(0,0,200)">eight eight</span>
9
10
11
12</pre>
<div class="strip fade" style="top:160px;overflow:hidden"><div style="display:contents"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="C3" style="background:rgb(0,0,200)"></div><div class="row"></div></div></div>
<div class="strip" style="top:240px;scroll-snap-type:y mandatory"><div class="row" style="scroll-snap-align:start"></div><div class="row"></div><div class="row"></div><div data-region="C4" style="position:relative;left:50%;translate:-50% 0;width:80px;height:40px;background:rgb(0,0,200)"></div><div class="row" style="scroll-snap-align:start"></div></div></section>
<section class="artboard" data-artboard="D" data-title="D · More lists" data-width="500" data-height="500">
<div class="strip ends" style="top:0;display:flex"><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" data-region="D1" style="flex:none;width:90px;background:rgb(0,0,200)"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div></div>
<div class="strip " style="top:80px;display:flex;direction:rtl"><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" data-region="D2" style="flex:none;width:90px;background:rgb(0,0,200)"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div></div>
<div class="strip " style="top:160px;display:flex;flex-direction:column-reverse"><div class="row" style="flex:none"></div><div class="row" style="flex:none"></div><div class="row" style="flex:none"></div><div class="row" style="flex:none"></div><div class="row" data-region="D3" style="flex:none;background:rgb(0,0,200)"></div><div class="row" style="flex:none"></div></div>
<div class="strip " style="top:240px;transform:scale(.5);transform-origin:0 0"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="D4" style="background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div></div>
<div style="position:absolute;left:250px;top:20px;width:200px;height:60px"><div class="strip" style="position:static;box-sizing:border-box;padding:10px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="D5" style="background:rgb(0,0,200)"></div><i style="position:absolute;right:0;bottom:0;width:20px;height:10px;background:rgb(200,0,0)"></i></div></div>
</section>
<section class="artboard" data-artboard="E" data-title="E · Turned" data-width="500" data-height="600">
<div style="position:absolute;left:40px;top:40px;width:240px;height:200px;rotate:12deg"><div class="strip" style="height:160px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="E1" style="background:rgb(0,0,200)"></div><div class="row"></div></div></div>
<div class="strip" style="top:300px;transform:rotate(-8deg)"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="E2" style="background:rgb(0,0,200)"></div><div class="row"></div></div>
<div class="strip bare" style="top:420px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="E3" style="background:rgb(0,0,200)"></div><div class="row"></div></div>
<div class="strip ends last" style="top:500px;display:flex"><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" style="flex:none;width:90px"></div><div class="row" data-region="E4" style="flex:none;width:90px;background:rgb(200,0,0)"></div></div>
</section>
<section class="artboard" data-artboard="F" data-title="F · Both ways" data-width="500" data-height="500">
<div class="strip" style="top:0;display:flex"><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row" data-region="F1" style="background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div></div>
<div class="strip" style="top:80px;display:flex"><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="F2" style="background:rgb(0,0,200)"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div></div>
<pre class="strip" style="top:160px">line
line
line
line
line
line
line
line
xxxxxxxxxxxxxxxxxxxxxxxx<span data-region="F3" style="background:rgb(0,0,200);color:rgb(0,0,200)">marked</span>xxxxxxxxxxxxxxxxxxxx
line</pre>
<div id="tilt" style="position:absolute;left:40px;top:280px;width:200px;rotate:-8deg;transition:all 9s"><div class="strip" style="left:0"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="F4" style="background:rgb(0,0,200)"></div><div class="row"></div></div></div>
<div class="strip" style="top:400px;display:flex"><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div data-region="F5" style="writing-mode:vertical-rl;width:90px;height:40px;background:rgb(0,0,200)"></div><div style="height:120px"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div><div style="flex:none;width:90px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div></div>
<div class="strip" style="left:260px;height:120px;top:20px"><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row" data-region="F6" style="background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div style="position:sticky;bottom:0;height:30px;background:rgb(200,0,0)"></div></div>
<div class="strip" style="left:260px;top:160px;display:flex"><div style="position:sticky;left:0;flex:none;width:50px;height:40px;background:rgb(200,0,0)"></div><div class="row" style="flex:none;width:130px"></div><div class="row" style="flex:none;width:130px"></div><div class="row" style="flex:none;width:130px"></div><div class="row" data-region="F7" style="flex:none;width:130px;background:rgb(0,0,200)"></div><div class="row" style="flex:none;width:130px"></div><div class="row" style="flex:none;width:130px"></div><div class="row" style="flex:none;width:130px"></div></div>
<div class="strip" style="left:260px;top:240px;height:120px"><div style="position:sticky;top:0;height:30px;background:rgb(200,0,0)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div data-region="F8" style="height:80px;background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div>
<div class="strip" style="left:260px;top:380px;height:100px"><div class="row"></div><div class="row" data-region="F9" style="background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div style="position:sticky;bottom:0;height:40px;background:rgb(200,0,0)"></div></div>
</section>
<section class="artboard" data-artboard="G" data-title="G · Bars" data-width="500" data-height="600">
<div class="strip" style="top:0;height:140px;box-sizing:border-box;padding:16px 0"><div style="position:sticky;top:0;height:30px;background:rgb(200,0,0)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div data-region="G1" style="height:56px;background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div style="position:sticky;bottom:0;height:20px;background:rgb(200,0,0)"></div></div>
<div class="strip" style="top:160px;height:120px"><div style="position:sticky;top:0;height:70px;background:rgb(200,0,0)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div data-region="G2" style="height:40px;background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div></div>
<div class="strip" style="top:300px;height:140px"><div style="height:30px"></div><div style="position:sticky;top:0;height:20px;background:rgb(200,0,0)"></div><div data-region="G3" style="height:90px;background:rgb(0,0,200)"></div><div class="row"></div><div class="row"></div><div class="row"></div><div class="row"></div><div style="position:sticky;bottom:0;height:25px;background:rgb(200,0,0)"></div></div>
</section>
<section class="artboard" data-artboard="B" data-title="B · Tall" data-width="390"><div style="height:9000px"></div><div data-region="B1" data-label="Foot" style="height:50px;background:rgb(200,0,0)"></div></section>
</body></html>`
	file := filepath.Join(t.TempDir(), "canvas.html")
	if err := os.WriteFile(file, []byte(canvasAppHead+strings.Replace(expandCanvas(src), canvasCSPMeta, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, got, err := c.shot(file, 900, 700, `(async function () {
  var list = document.querySelector('.artboard[data-artboard=A]').shadowRoot.querySelector('.list');
  list.scrollTo({ top: 30, behavior: 'instant' });
  async function draw(id, o) { var tok = window.sbCanvas.snapshot(id, o || {}), r; if (!tok) return null;
    while (!(r = window.sbCanvas.snapshotResult(tok))) await new Promise(function (ok) { setTimeout(ok, 20); }); return r; }
  var out = { x: 0, y: 0, w: 1, h: 1, can: window.sbCanvas.can, parts: window.sbCanvas.parts('A'), none: window.sbCanvas.snapshot('A9') };
  for (var id of ['A1', 'A2', 'A3', 'A4', 'B', 'B1', 'C1', 'C2', 'C3', 'C4', 'D1', 'D2', 'D3', 'D4', 'D5', 'E1', 'E2', 'E3', 'E4', 'F1', 'F2', 'F3', 'F4', 'F5', 'F6', 'F7', 'F8', 'F9', 'G1', 'G2', 'G3']) out[id] = await draw(id);
  out.moving = document.querySelector('.artboard[data-artboard=F]').shadowRoot.querySelector('#tilt').getAnimations().length;
  out.mark = await draw('A1', { brand: true });
  out.scroll = list.scrollTop;
  return out; })()`)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got["can"]) != "[image part]" || got["none"] != "" || got["scroll"] != 30.0 {
		t.Errorf("can %v, a part that isn't there %v, the list's scroll after %v", got["can"], got["none"], got["scroll"])
	}
	if p := fmt.Sprint(got["parts"]); p != "[map[id:A1 label:Red box] map[id:A2 label:Six] map[id:A3 label:Reaches out] map[id:A4 label:Hidden]]" {
		t.Errorf("parts: %s", p)
	}
	picture := func(key, title string, w, h int) image.Image {
		t.Helper()
		r, _ := got[key].(map[string]any)
		data, _ := r["data"].(string)
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(data, "data:image/png;base64,"))
		if err != nil || r["ok"] != true {
			t.Fatalf("%s: %v %v", key, r["error"], err)
		}
		im, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if im.Bounds().Dx() != w || im.Bounds().Dy() != h || r["scale"] != 2.0 || r["title"] != title {
			t.Errorf("%s: %dx%d at %v, %q; want %dx%d at 2, %q", key, im.Bounds().Dx(), im.Bounds().Dy(), r["scale"], r["title"], w, h, title)
		}
		return im
	}
	at := func(key string, im image.Image, x, y int, want color.RGBA) {
		t.Helper()
		near := func(a, b uint8) bool { return max(a, b)-min(a, b) <= 2 } // (text on its own colour rounds)
		if g := color.RGBAModel.Convert(im.At(x, y)).(color.RGBA); !near(g.R, want.R) || !near(g.G, want.G) || !near(g.B, want.B) || g.A != want.A {
			t.Errorf("%s at %d,%d: %v, want %v", key, x, y, g, want)
		}
	}
	red, blue, pink, white := color.RGBA{200, 0, 0, 255}, color.RGBA{0, 0, 200, 255}, color.RGBA{200, 0, 200, 255}, color.RGBA{255, 255, 255, 255}
	a1 := picture("A1", "A1 · Red box", 264, 144)
	at("A1", a1, 34, 34, red)
	at("A1", a1, 229, 109, red)
	at("A1", a1, 29, 29, white)
	at("A1", a1, 234, 114, white)
	a2 := picture("A2", "A2 · Six", (200+32)*2, (40+32)*2)
	at("A2", a2, 232, 72, blue)
	at("A2", a2, 232, 36, blue)
	at("A2", a2, 232, 108, blue)
	at("A2", a2, 232, 130, color.RGBA{220, 220, 220, 255}) // (the next row: it is in the middle of the list)
	at("A3", picture("A3", "A3 · Reaches out", (50+16)*2, (30+32)*2), 2, 62, pink)
	at("B1", picture("B1", "B1 · Foot", 390*2, (50+16)*2), 390, 80, red)
	// inline, plain text around it, behind display: contents, with a translate of its own in a list
	// that snaps; between ::before and ::after, right to left, reversed, scaled, in a list that isn't positioned;
	// turned with what is around the list, or with it, no scrollbar by ::-webkit-scrollbar, a :last-child;
	// scrolled both ways, turned with a transition, written downwards, with a bar that sticks to the list's edge
	for _, key := range []string{"C1", "C2", "C3", "C4", "D1", "D2", "D3", "D4", "D5", "E1", "E2", "E3", "E4", "F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "G1", "G2", "G3"} {
		r, _ := got[key].(map[string]any)
		w, _ := r["w"].(float64)
		h, _ := r["h"].(float64)
		title, _ := r["title"].(string)
		im := picture(key, title, int(w), int(h))
		across := []int{40, int(w) / 2, int(w) - 40}
		if key == "E1" || key == "E2" || key == "F4" { // (turned: its ends aren't at that height)
			across = across[1:2]
		}
		if key >= "F7" { // (clear of the bars: a frozen column, a header, one at the foot it starts under,
			// two in a list with padding, one over half the list, one that comes to stick)
			for _, y := range []int{34, int(h) - 34} {
				at(key, im, 34, y, blue)
				at(key, im, int(w)-34, y, blue)
			}
		}
		for _, x := range across {
			at(key, im, x, int(h)/2, blue)
		}
	}
	d5, _ := got["D5"].(map[string]any)
	im := picture("D5", "D5", int(d5["w"].(float64)), int(d5["h"].(float64)))
	at("D5", im, im.Bounds().Dx()-36, im.Bounds().Dy()-20, red)                                                                                                                                           // (placed by the element around the list)
	if f4, e2 := got["F4"].(map[string]any), got["E2"].(map[string]any); got["moving"] != 0.0 || math.Abs(f4["w"].(float64)-e2["w"].(float64)) > 2 || math.Abs(f4["h"].(float64)-e2["h"].(float64)) > 2 { // (2: a pixel of the design's, by rounding)
		t.Errorf("turned with a transition: %v animations on the page, %vx%v (without one %vx%v)", got["moving"], f4["w"], f4["h"], e2["w"], e2["h"])
	}
	picture("mark", "A1 · Red box", 264, 144+88)
	if r, _ := got["A4"].(map[string]any); r["ok"] != false || r["error"] != "nothing of A4 shows" {
		t.Errorf("a hidden part: %v %v", r["ok"], r["error"])
	}
	if r, _ := got["B"].(map[string]any); r["ok"] != true || !(r["scale"].(float64) < 1) {
		t.Errorf("a very tall artboard: %v at %v", r["ok"], r["scale"])
	}
}

// What comes in on load (an animation, a pseudo-element's, a transition from @starting-style, one
// that plays as it comes into sight) is in the picture, whole, however early it is drawn; what ends
// hidden or is paused isn't, and the page's own animations go on as they were.
func TestCanvasDrawsWhatFadesIn(t *testing.T) {
	c := startCDP(t, canvasBrowser(t))
	// (600 s: still at their start when drawn, on any machine)
	cells := []struct {
		name, class, style string
		shows              bool
	}{
		{"fades in", "", "animation:in 600s both", true},
		{"after a delay", "", "animation:in 1s 600s both", true},
		{"hidden until it has", "", "opacity:0;animation:in 600s forwards", true},
		{"with no fill", "", "animation:in 600s", true},
		{"already in", "", "animation:in 1ms", true},
		{"and then loops", "", "animation:in 600s both,drift 600s infinite", true},
		{"a pseudo-element", "after", "background:none", true},
		{"a transition", "starts", "", true},
		{"as it comes into sight", "", "animation:in linear both;animation-timeline:view();animation-range:entry", true},
		{"on a named view timeline", "", "animation:in linear both;view-timeline:--seen;animation-timeline:--seen;animation-range:entry", true},
		{"leaves as it goes out of sight", "", "animation:out linear both;animation-timeline:view();animation-range:exit", true},
		{"comes and goes with its sight", "", "animation:through linear both;animation-timeline:view()", true},
		{"loops from its start", "", "animation:out 600s infinite", true},
		{"ends hidden", "", "animation:out 600s forwards", false},
		{"paused", "", "animation:in 600s both paused", false},
	}
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Entrances</title>
<style id="design">body { margin: 0; background: #fff } .c { position: absolute; left: 0; width: 100px; height: 40px; background: rgb(0,0,200) } @keyframes in { from { opacity: 0 } to { opacity: 1 } } @keyframes out { to { opacity: 0 } } @keyframes through { 0%, 100% { opacity: 0 } 25%, 75% { opacity: 1 } } @keyframes open { from { height: 0 } } @keyframes shut { from { height: 400px } to { height: 0 } } @keyframes drift { to { left: 9px } } @keyframes grow { from { transform: scale(0) } }
.after::after { content: ''; position: absolute; inset: 0; background: rgb(0,0,200); animation: in 600s both } .starts { transition: opacity 600s } @starting-style { .starts { opacity: 0 } }</style></head><body>
<section class="artboard" data-artboard="A" data-title="A" data-width="400" data-height="800">`
	for i, cell := range cells {
		src += fmt.Sprintf(`<div class="c %s" style="top:%dpx;%s"></div>`, cell.class, i*50, cell.style)
	}
	src += `<div data-region="A1" data-label="Grows" style="position:absolute;left:200px;top:100px;width:100px;height:40px;background:rgb(0,0,200);animation:grow 600s both"></div></section>
<section class="artboard" data-artboard="B" data-title="B" data-width="400"><div style="height:200px;background:#ddd;animation:open 600s both"></div><div data-region="B1" data-label="Below" style="height:60px;background:rgb(0,0,200)"></div><div class="list" style="position:absolute;left:0;top:0;width:50px;height:100px;overflow:auto"><div style="animation:shut 600s both"></div><div style="height:150px"></div></div></section></body></html>`
	file := filepath.Join(t.TempDir(), "canvas.html")
	if err := os.WriteFile(file, []byte(canvasAppHead+strings.Replace(expandCanvas(src), canvasCSPMeta, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, got, err := c.shot(file, 900, 800, `(async function () {
  var frames = [].map.call(document.querySelectorAll('.artboard'), function (a) { return a.shadowRoot.querySelector('.sb-frame'); }), out = { x: 0, y: 0, w: 1, h: 1 }, list = frames[1].querySelector('.list');
  list.scrollTop = 120;
  function live() { return JSON.stringify(frames.map(function (f) { return [f.getAttribute('style'), list.scrollTop, f.getAnimations({ subtree: true }).map(function (a) { return [a.animationName || a.transitionProperty, a.playState, String(a.startTime), String(a.currentTime)]; })]; })); }
  for (var id of ['A', 'A1', 'B', 'B1']) {
    var was = live(), tok = window.sbCanvas.snapshot(id, {}), r;
    out.same = out.same !== false && live() === was;
    while (!(r = window.sbCanvas.snapshotResult(tok))) await new Promise(function (ok) { setTimeout(ok, 20); });
    out[id] = r;
  }
  return out; })()`)
	if err != nil {
		t.Fatal(err)
	}
	if got["same"] != true {
		t.Error("drawing it moved the page's own animations, its height or a list's scroll")
	}
	picture := func(key string, w, h int) image.Image {
		t.Helper()
		r, _ := got[key].(map[string]any)
		data, _ := r["data"].(string)
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(data, "data:image/png;base64,"))
		if err != nil || r["ok"] != true {
			t.Fatalf("%s: %v %v", key, r["error"], err)
		}
		im, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if im.Bounds().Dx() != w || im.Bounds().Dy() != h {
			t.Errorf("%s: %v, want %dx%d", key, im.Bounds(), w, h)
		}
		return im
	}
	blue, white := color.RGBA{0, 0, 200, 255}, color.RGBA{255, 255, 255, 255}
	a := picture("A", 800, 1600)
	for i, cell := range cells {
		want := white
		if cell.shows {
			want = blue
		}
		if g := color.RGBAModel.Convert(a.At(100, i*100+40)).(color.RGBA); g != want {
			t.Errorf("%s: %v, want %v", cell.name, g, want)
		}
	}
	// (a section is measured as it ends too, not as the point it grows from)
	if g := color.RGBAModel.Convert(picture("A1", 264, 144).At(132, 72)).(color.RGBA); g != blue {
		t.Errorf("a section that grows in: %v", g)
	}
	// (an artboard is as tall as it ends, and so is what is under what opens in it)
	if g := color.RGBAModel.Convert(picture("B", 800, 520).At(400, 500)).(color.RGBA); g != blue {
		t.Errorf("the foot of an artboard that grows: %v", g)
	}
	if g := color.RGBAModel.Convert(picture("B1", 800, 152).At(400, 92)).(color.RGBA); g != blue {
		t.Errorf("a section under one that opens: %v", g)
	}
}

// A design that animates nothing for a user who wants less motion: its picture, which doesn't
// know the setting, doesn't either.
func TestCanvasPictureKeepsLessMotion(t *testing.T) {
	c := startCDP(t, canvasBrowser(t))
	c.lessMotion = true
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Calm</title>
<style id="design">body { margin: 0; background: #fff } @keyframes in { from { opacity: 0 } } .c { height: 80px; background: rgb(0,0,200); animation: in 600s both } @media (prefers-reduced-motion: reduce) { .c { animation: none } }</style></head><body>
<section class="artboard" data-artboard="A" data-title="A" data-width="300" data-height="200"><div class="c" data-region="A1" data-label="Box"></div></section></body></html>`
	file := filepath.Join(t.TempDir(), "canvas.html")
	if err := os.WriteFile(file, []byte(canvasAppHead+strings.Replace(expandCanvas(src), canvasCSPMeta, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	im, err := c.snapshotOf(file, 900, 700, "A")
	if err != nil {
		t.Fatal(err)
	}
	if g := color.RGBAModel.Convert(im.At(150, 40)).(color.RGBA); g != (color.RGBA{0, 0, 200, 255}) {
		t.Errorf("the box: %v", g)
	}
}
