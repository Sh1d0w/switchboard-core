package core

import (
	"context"
	"encoding/json"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// canvasBrowser finds a headless Chromium for the tests that draw the canvas page (the chat
// image has chromium, GitHub's runners google-chrome). Without one the test skips, except where
// there must be one: on GitHub's runners (GITHUB_ACTIONS; go test says nothing of a skip, so
// one there would hide the test for good) and with SB_TEST_BROWSER=1.
func canvasBrowser(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if os.Getenv("SB_TEST_BROWSER") == "1" || os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatal("no chromium or google-chrome on PATH, and this run must have one (GITHUB_ACTIONS or SB_TEST_BROWSER=1)")
	}
	t.Skip("no chromium or google-chrome on PATH")
	return ""
}

// canvasProbe runs in the page once it has settled and writes, per artboard, what the browser
// computed inside its shadow root (a page's own script is the only thing that can look there).
const canvasProbe = `<script>setTimeout(function () {
  var out = { check: (document.getElementById('check') || {}).textContent || '', page: getComputedStyle(document.body).color, boards: {} };
  Array.prototype.forEach.call(document.querySelectorAll('.artboard'), function (ab) {
    var sr = ab.shadowRoot, o = {};
    if (sr) ['button', 'p', 'select'].forEach(function (sel) {
      var el = sr.querySelector('.sb-body ' + sel);
      if (!el) return;
      var c = getComputedStyle(el);
      o[sel] = { color: c.color, background: c.backgroundColor, size: c.fontSize, scheme: c.colorScheme };
    });
    out.boards[ab.getAttribute('data-artboard')] = o;
  });
  var pre = document.createElement('pre'); pre.id = 'probe'; pre.textContent = JSON.stringify(out);
  document.body.appendChild(pre);
}, 1000);</script>`

var canvasProbeRe = regexp.MustCompile(`<pre id="probe">([^<]*)</pre>`)

// An artboard draws as its author wrote it, whatever the app's theme. The apps write
// :root{color-scheme:dark;--sb-…} into a page that asks for the theme, which a canvas page does
// for its bar; color-scheme, the page's text colour and its 12px font are inherited through a
// shadow root. A login design's "Continue with Google" buttons (white background, no colour of
// their own) drew their text in the dark scheme's ButtonText: white on white, in both apps,
// while the "copy as image" picture (a document of its own) showed them.
func TestCanvasArtboardsDontInheritTheAppTheme(t *testing.T) {
	browser := canvasBrowser(t)
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Login</title>
<style id="design">.w{background:#fff;border:1px solid #ccc}</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · Plain" data-width="320"><div data-region="A1" data-label="Social"><p>Bare</p><button class="w" type="button">Continue with Google</button><select class="w"><option>One</option></select></div></section>
<section class="artboard" data-artboard="B" data-title="B · Its root is dark" data-width="320"><style>:root{color-scheme:dark}</style><div data-region="B1" data-label="Social"><p>Bare</p><button type="button">Go</button></div></section>
<section class="artboard" data-artboard="C" data-title="C · Its body is dark" data-width="320"><style>body{color-scheme:dark;color:rgb(255,0,0);font-size:20px}</style><div data-region="C1" data-label="Social"><p>Bare</p><button type="button">Go</button></div></section>
<section class="artboard" data-artboard="D" data-title="D · A dark artboard" data-theme="dark" data-width="320"><div data-region="D1" data-label="Social"><p>Bare</p><button type="button">Go</button></div></section>
<section class="artboard" data-artboard="E" data-title="E · Dark, its root light" data-theme="dark" data-width="320"><style>html{color-scheme:light}</style><div data-region="E1" data-label="Social"><p>Bare</p><button type="button">Go</button></div></section>
</body></html>`
	page := expandCanvas(src)
	if !strings.Contains(page, canvasCSPMeta) {
		t.Fatal("the built page has no policy to take out")
	}
	// (the probe is a second script: the page's policy, which runs only the canvas's own, goes)
	page = strings.Replace(page, canvasCSPMeta, "", 1) + canvasProbe
	const black, white, lilac = "rgb(0, 0, 0)", "rgb(255, 255, 255)", "rgb(192, 202, 245)"
	type el struct{ Color, Background, Size, Scheme string }
	type probe struct {
		Check, Page string
		Boards      map[string]map[string]el
	}
	// as the apps' sandboxes wrap a page that asks for the theme (Sh1d0w/switchboard:src/previewsandbox.cpp
	// themed, switchboard-android feature/artifacts/…/Sandbox.kt), and as a browser shows it bare
	themes := map[string]string{
		"dark":  `<!doctype html><html data-sb-theme="dark"><head><meta charset="utf-8"><style id="sb-theme">:root{color-scheme:dark;--sb-bg:#1a1b26;--sb-text:#c0caf5;--sb-font:monospace}</style>`,
		"light": `<!doctype html><html data-sb-theme="light"><head><meta charset="utf-8"><style id="sb-theme">:root{color-scheme:light;--sb-bg:#f5f5f5;--sb-text:#c0caf5;--sb-font:monospace}</style>`,
		"none":  "",
	}
	for name, head := range themes {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "canvas.html")
			if err := os.WriteFile(file, []byte(head+page), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, browser, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
				"--user-data-dir="+filepath.Join(dir, "profile"), "--virtual-time-budget=8000", "--dump-dom", "file://"+file)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			dom, err := cmd.Output()
			if err != nil {
				t.Fatalf("%s: %v\n%s", browser, err, stderr.String())
			}
			m := canvasProbeRe.FindSubmatch(dom)
			if m == nil {
				t.Fatalf("the page's probe didn't run: %d bytes of DOM\n%s", len(dom), stderr.String())
			}
			var got probe
			if err := json.Unmarshal([]byte(html.UnescapeString(string(m[1]))), &got); err != nil {
				t.Fatalf("the probe's answer: %v: %s", err, m[1])
			}
			if got.Check != "PASS" {
				t.Errorf("the page's own check: %q", got.Check)
			}
			// the canvas's own chrome keeps the app's theme
			if name != "none" && got.Page != lilac {
				t.Errorf("the page around the artboards has colour %s, want the theme's %s", got.Page, lilac)
			}
			want := map[string]map[string]el{
				// nothing of the app's theme: light controls, black text at the browser's size
				"A": {"button": {black, white, "", "light"}, "select": {black, white, "", "light"}, "p": {black, "", "16px", "light"}},
				// what the design says of its own root or body holds
				"B": {"button": {white, "", "", "dark"}, "p": {white, "", "16px", "dark"}},
				"C": {"button": {white, "", "", "dark"}, "p": {"rgb(255, 0, 0)", "", "20px", "dark"}},
				// a dark artboard starts dark, unless its design says light
				"D": {"button": {white, "", "", "dark"}, "p": {white, "", "16px", "dark"}},
				"E": {"button": {black, "", "", "light"}, "p": {black, "", "16px", "light"}},
			}
			for id, els := range want {
				for sel, w := range els {
					g, ok := got.Boards[id][sel]
					if !ok {
						t.Errorf("artboard %s: no <%s> in its shadow root", id, sel)
						continue
					}
					if g.Color != w.Color || g.Scheme != w.Scheme || (w.Background != "" && g.Background != w.Background) || (w.Size != "" && g.Size != w.Size) {
						t.Errorf("artboard %s <%s>: colour %s on %s, %s, color-scheme %s; want colour %s, color-scheme %s (background %q, size %q)",
							id, sel, g.Color, g.Background, g.Size, g.Scheme, w.Color, w.Scheme, w.Background, w.Size)
					}
				}
			}
		})
	}
}
