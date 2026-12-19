package core

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// SB_PLAN_RENDER=in.md:out.html writes the page for a plan (for looking at it in a browser).
func TestPlanPageRender(t *testing.T) {
	io := os.Getenv("SB_PLAN_RENDER")
	if io == "" {
		t.Skip("SB_PLAN_RENDER not set")
	}
	in, out, _ := strings.Cut(io, ":")
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte(PlanPage("Plan", string(b))), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPlanPageEscapes(t *testing.T) {
	p := PlanPage("a</title><script>x()</script>", "# T\n\n</script><script>alert(1)</script>")
	if strings.Count(p, "<script") != 2 || !strings.Contains(p, `\u003c/script\u003e\u003cscript\u003ealert`) || strings.Contains(p, "<title>a</title>") {
		t.Fatalf("the plan broke out of its frame:\n%s", p[:300])
	}
	if p := PlanPageAt("T", "# T", 3, "user"); !strings.Contains(p, `id="sb-plan" data-version="3" data-by="user"></div>`) {
		t.Error("the page doesn't carry its version and author")
	}
	if p := PlanPageAt("T", "# T", 0, "agent\" onload=\"x"); !strings.Contains(p, `id="sb-plan"></div>`) {
		t.Error("an agent's or an unknown version leaks into the page")
	}
}

// SB_CANVAS_RENDER=in.html:out.html checks a canvas source and writes its page.
func TestCanvasPageRender(t *testing.T) {
	io := os.Getenv("SB_CANVAS_RENDER")
	if io == "" {
		t.Skip("SB_CANVAS_RENDER not set")
	}
	in, out, _ := strings.Cut(io, ":")
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	if p := checkCanvas(string(b)); p != "" {
		t.Fatalf("check: %s", p)
	}
	if err := os.WriteFile(out, []byte(expandCanvas(string(b))), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The format's own example passes the checks; a wall of text doesn't, and is sent back once per
// chat in 15 minutes: sent again, and any other in that while, it's saved as it is.
func TestPlanGate(t *testing.T) {
	_, ex, _ := strings.Cut(systemSkills["plan-format"].Body, "````markdown\n")
	ex, _, _ = strings.Cut(ex, "\n````")
	if p := planProblems(ex); len(p) != 0 {
		t.Errorf("the plan-format example fails the checks: %v", p)
	}
	wall := "# Plan\n\n## Background\n\n" + strings.Repeat("This is a long sentence about the plan. ", 20) + "\n\n" + strings.Repeat("More of the same, in a second paragraph. ", 20) + "\n\n" + strings.Repeat("And a third one, as long. ", 25) + "\n"
	if p := planProblems("# Steps\nAdd rate limiting."); len(p) != 0 {
		t.Errorf("a short plan: %v", p)
	}
	if p := planProblems("# Steps\n<div>x</div>"); len(p) != 1 {
		t.Errorf("a short plan with HTML: %v", p)
	}
	p := planProblems(wall)
	if len(p) != 3 {
		t.Errorf("a wall of text: %v", p)
	}
	e := newTestEngine(t)
	th := &store.Thread{ID: "th_plan"}
	if _, err := e.shapeArtifact(th, "plan", wall, ""); err == nil || !strings.Contains(err.Error(), "## Summary") {
		t.Fatalf("first wall of text: %v", err)
	}
	if got, err := e.shapeArtifact(th, "plan", wall, ""); err != nil || got != wall {
		t.Fatalf("sent again: %v", err)
	}
	if _, err := e.shapeArtifact(th, "plan", wall, ""); err != nil {
		t.Fatalf("refused twice in 15 minutes: %v", err)
	}
	e.planRefused.Store(th.ID, time.Now().Add(-planRetry-time.Second))
	if _, err := e.shapeArtifact(th, "plan", wall, ""); err == nil {
		t.Fatal("a plan 15 minutes later isn't checked again")
	}
	// code is code: HTML in a code span or a fence, or a generic type, is no HTML on the page
	for _, ok := range []string{"# Steps\nWrap it in `<div class=\"x\">`.", "# Steps\n```tsx\n<Table rows={rows}>\n<div>x</div>\n```", "# Steps\nReturn a Promise<Section> from function A<P>()."} {
		if p := planProblems(ok); len(p) != 0 {
			t.Errorf("%q: %v", ok, p)
		}
	}
	// another language: a summary by its heading's word, or by being short
	ru := "# План\n\n## Резюме\n\n" + strings.Repeat("Коротко. ", 10) + "\n\n## Шаги\n\n| Шаг | Что |\n|---|---|\n| 1 | " + strings.Repeat("слово ", 10) + "|\n\n" + strings.Repeat(strings.Repeat("Ещё одна строка текста. ", 20)+"\n\n", 4) // (each paragraph 480 characters, 900 bytes)
	if utf8.RuneCountInString(ru) < planShort {
		t.Fatal("the Russian plan is too short to be checked")
	}
	if p := planProblems(ru); len(p) != 0 {
		t.Errorf("a plan in Russian: %v", p)
	}
	if p := planProblems(strings.Replace(ru, "Резюме", "Начало", 1)); len(p) != 0 {
		t.Errorf("a short first section under another heading: %v", p)
	}
	if _, err := e.shapeArtifact(th, "plan", ex, ""); err != nil {
		t.Fatalf("a good plan: %v", err)
	}
	if _, err := e.shapeArtifact(th, "markdown", "", ""); err == nil {
		t.Fatal("empty content saved")
	}
}

// A canvas source is checked, built into its page, read back as its source (the built CSS as a
// placeholder) and updated with the placeholder kept.
func TestCanvasRoundTrip(t *testing.T) {
	css := ".card{color:red}" + strings.Repeat("/* pad */", 1000) + " .x::after{content:'</script>'}"
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T &amp; U</title>
<style id="design">` + css + `</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · One" data-group="Current"><div class="card" data-region="A1" data-label="Card">Hi<img alt="logo" src="data:image/png;base64,` + strings.Repeat("QUJD", 300) + `"></div></section>
<section class="artboard" data-artboard="B" data-title="B · Two" data-width="390" data-group="Proposed"><div data-region="B1" data-label="Card">Yo</div></section>
</body></html>`
	e := newTestEngine(t)
	th := &store.Thread{ID: "th_canvas"}
	page, err := e.shapeArtifact(th, "html", src, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page, "content:'</script>'") {
		t.Error("the design CSS can end its <script type=text/css>")
	}
	back := compactCanvas(page)
	if !strings.Contains(back, "data-kept") || strings.Contains(back, "/* pad */") || strings.Contains(back, "QUJDQUJD") || !strings.Contains(back, "data:kept/") {
		t.Errorf("read back with the whole CSS: %d bytes", len(back))
	}
	if !strings.Contains(back, `data-region="A1"`) || !strings.Contains(back, `data-width="390"`) || !strings.Contains(back, `data-group="Proposed"`) {
		t.Errorf("read back without the artboards:\n%s", back)
	}
	edited := strings.Replace(back, ">Hi<", ">Hello<", 1)
	page2, err := e.shapeArtifact(th, "html", edited, page)
	if err != nil {
		t.Fatal(err)
	}
	if pageDesign(page2) != pageDesign(page) || pageDesign(page) != css {
		t.Error("the kept CSS changed")
	}
	if !strings.Contains(page2, ">Hello<") || !strings.Contains(page2, strings.Repeat("QUJD", 300)) {
		t.Error("the edit or the image was lost")
	}
	if _, err := e.shapeArtifact(th, "html", edited, ""); err == nil {
		t.Error("a placeholder with nothing before it was saved")
	}
	for bad, want := range map[string]string{
		strings.Replace(src, `data-region="B1" data-label="Card"`, `data-region="A1" data-label="Card"`, 1):     "start it with B",
		strings.Replace(src, `data-label="Card">Hi`, `>Hi`, 1):                                                  "no data-label",
		strings.Replace(src, `>Hi<`, `><img src="https://x.test/a.png"><`, 1):                                   "network",
		strings.Replace(src, `>Hi<`, `><script>1</script><`, 1):                                                 "<script>",
		strings.Replace(src, `>Hi<`, `><img src="data:," alt="" onerror="x()"><`, 1):                            "an onerror= handler",
		strings.Replace(src, `>Hi<`, `><svg><rect ONLOAD='x()'/></svg><`, 1):                                    "an onload= handler",
		strings.Replace(src, `>Hi<`, `><iframe srcdoc="&lt;script&gt;parent.x()&lt;/script&gt;"></iframe><`, 1): "a <iframe>",
		strings.Replace(src, `>Hi<`, `><a href="java&#x09;script:x()">go</a><`, 1):                              "a javascript: URL (href=)",
		strings.Replace(src, `>Hi<`, `><a href=" JAVASCRIPT:x()">go</a><`, 1):                                   "a javascript: URL (href=)",
		strings.Replace(src, `>Hi<`, `><svg><a><set attributeName="href" to="javascript:x()"/></a></svg><`, 1):  "a javascript: URL (to=)",
		strings.Replace(src, `>Hi<`, `><meta http-equiv="refresh" content="0;url=data:text/html,x"><`, 1):       "a <meta>",
		// (read as a browser reads tags and comments: "/" and a closing quote separate
		// attributes, and "<!-->", "<!--->" and "--!>" end a comment)
		strings.Replace(src, `>Hi<`, `><img/src="data:,"/onerror="x()"><`, 1):                                                      "an onerror= handler",
		strings.Replace(src, `>Hi<`, `><img src="data:,"/onerror=x()><`, 1):                                                        "an onerror= handler",
		strings.Replace(src, `>Hi<`, `><img src="data:,"onerror="x()"><`, 1):                                                       "an onerror= handler",
		strings.Replace(src, `>Hi<`, `><!--><img src="data:," onerror="x()">--><`, 1):                                              "an onerror= handler",
		strings.Replace(src, `>Hi<`, `><!---><img src="data:," onerror="x()">--><`, 1):                                             "an onerror= handler",
		strings.Replace(src, `>Hi<`, `><!-- a --!><img src="data:," onerror="x()">--><`, 1):                                        "an onerror= handler",
		strings.Replace(src, `>Hi<`, `><!--><iframe srcdoc="&lt;script&gt;x()&lt;/script&gt;"></iframe>--><`, 1):                   "a <iframe>",
		strings.Replace(src, `>Hi<`, `><a/href="javascript:x()">go</a><`, 1):                                                       "a javascript: URL (href=)",
		strings.Replace(src, `>Hi<`, `><textarea><!--</textarea><img src="data:," onerror="x()">--><`, 1):                          "a comment holding </textarea",
		strings.Replace(src, `>Hi<`, `><xmp><a title="</xmp><img src='data:,' onerror=x()>">x</a><`, 1):                            "an attribute value holding </xmp",
		strings.Replace(src, `>Hi<`, `><style><!--</style><img src="data:," onerror="x()">--><`, 1):                                "a comment holding </style",
		strings.Replace(src, `>Hi<`, `><title><a title="</TITLE><img src=x onerror=x()>">t</a><`, 1):                               "an attribute value holding </title",
		strings.Replace(src, `data-title="A · One"`, `data-title="A > B" onclick="x()"`, 1):                                        "an onclick= handler",
		strings.Replace(src, `data-title="A · One"`, `data-title="A > B"/onclick="x()"`, 1):                                        "an onclick= handler",
		strings.Replace(src, `>Hi<`, `><button/formaction="javascript:x()">go</button><`, 1):                                       "a javascript: URL (formaction=)",
		strings.Replace(src, `>Hi<`, `><svg><a><animate attributeName="href" values="#a;javascript:x()"/></a></svg><`, 1):          "a javascript: URL (values=)",
		strings.Replace(src, `>Hi<`, `><svg><a><animate attributeName="href" from="#a" by="java&#x0A;script:x()"/></a></svg><`, 1): "a javascript: URL (by=)",
		strings.Replace(src, `>Yo</div>`, `>Yo<img src="data:," alt="x" class="</div>`, 1):                                         "ends inside a tag",
		// (one artboard leaves a tag open, the next one's text would be its attributes)
		strings.Replace(strings.Replace(src, `>Hi<`, `><img src="data:," alt='<`, 1), `>Yo<`, `>' onerror=x() y='<`, 1): "a tag",
		strings.Replace(src, `>Hi<`, `>Lorem ipsum dolor<`, 1):                                                          "lorem",
		strings.Replace(src, `>Hi<`, `><img data-asset="logo.svg" alt=""><`, 1):                                         "design_kit",
		strings.Replace(src, `data-artboard="B"`, `data-artboard="A"`, 1):                                               "two artboards",
	} {
		if p := checkCanvas(bad); !strings.Contains(p, want) {
			t.Errorf("want %q, got %q", want, p)
		}
	}
	// a definition outside the artboards is copied into each one that draws it: checked there
	for sym, want := range map[string]string{
		`<symbol id="i-x"><script>x()</script><path d="M0 0"/></symbol>`:          "artboard A has a <script>",
		`<symbol id="i-x" onload="x()"><path d="M0 0"/></symbol>`:                 "artboard A has an onload= handler",
		`<symbol id="i-x"><a href="javascript:x()"><path d="M0 0"/></a></symbol>`: "artboard A has a javascript: URL",
	} {
		bad := strings.Replace(src, `<section class="artboard" data-artboard="A"`, `<svg style="display:none"><defs>`+sym+`</defs></svg>
<section class="artboard" data-artboard="A"`, 1)
		bad = strings.Replace(bad, `>Hi<`, `><svg><use href="#i-x"/></svg><`, 1)
		if p := checkCanvas(bad); !strings.Contains(p, want) || strings.Contains(p, "artboard B has") {
			t.Errorf("want %q (and not B, which doesn't draw it), got %q", want, p)
		}
	}
	// text that only reads like a URL is text
	if p := checkCanvas(strings.Replace(src, `data-label="Card">Hi`, `data-label="javascript: tips" title="javascript:">Hi`, 1)); p != "" {
		t.Errorf("a label was taken for a URL: %q", p)
	}
}

// SB_SHAPE=kind:in:out[:prev] runs an artifact's content through the server's checks and writes
// what would be stored, or "ERROR: why" (for the eval harnesses; the plan's send-back-once is
// theirs to keep).
func TestShapeCLI(t *testing.T) {
	spec := os.Getenv("SB_SHAPE")
	if spec == "" {
		t.Skip("SB_SHAPE not set")
	}
	f := strings.SplitN(spec, ":", 4)
	if len(f) < 3 {
		t.Fatal("SB_SHAPE=kind:in:out[:prev]")
	}
	b, err := os.ReadFile(f[1])
	if err != nil {
		t.Fatal(err)
	}
	prev := ""
	if len(f) == 4 {
		p, err := os.ReadFile(f[3])
		if err != nil {
			t.Fatal(err)
		}
		prev = string(p)
	}
	e := newTestEngine(t)
	out, err := e.shapeArtifact(&store.Thread{ID: "th_cli"}, f[0], string(b), prev)
	if err != nil {
		out = "ERROR: " + err.Error()
	}
	if err := os.WriteFile(f[2], []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The desktop app's canvas tests drive pages the server built: testdata/server-canvas.html from
// testdata/canvas-fernwood.html, and the README's picture testdata/readme-canvas-v2.html from
// testdata/canvas-readme.html. Each must be what expandCanvas makes today.
// SB_UPDATE_FIXTURES=1 writes them again. They are contract fixtures: a release ships them in
// contract-fixtures.tar.gz, and the app vendors them (docs/RELEASING.md).
func TestDesktopCanvasFixture(t *testing.T) {
	for _, f := range [][2]string{
		{"testdata/canvas-fernwood.html", "testdata/server-canvas.html"},
		{"testdata/canvas-readme.html", "testdata/readme-canvas-v2.html"},
	} {
		src, err := os.ReadFile(f[0])
		if err != nil {
			t.Fatal(err)
		}
		if p := checkCanvas(string(src)); p != "" {
			t.Fatalf("%s fails the check: %s", f[0], p)
		}
		page := expandCanvas(string(src))
		if os.Getenv("SB_UPDATE_FIXTURES") != "" {
			if err := os.WriteFile(f[1], []byte(page), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := os.ReadFile(f[1]); err != nil || string(got) != page {
			t.Fatalf("%s is out of date with expandCanvas: run this test with SB_UPDATE_FIXTURES=1 (%v)", f[1], err)
		}
	}
}

// Real app markup checks as it is: a > inside a quoted class (Tailwind), text whose lowercase
// changes its length (İ, Ⱥ), a link to a website; remote CSS and an @import in the CSS don't.
func TestCanvasRealMarkup(t *testing.T) {
	board := func(id, body string) string {
		return `<section class="artboard" data-artboard="` + id + `" data-title="` + id + ` · x"><div class="[&>svg]:size-4 flex" data-region="` + id + `1" data-label="Header">` + body + `</div></section>`
	}
	head := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">.x{color:red}</style></head><body>`
	src := head + board("A", `İptal <a href="https://github.com/acme">GitHub</a> @import is a word here`) +
		`<section class="[&>*]:p-2 artboard" data-artboard="B" data-title="B · y"><div data-label="Ⱥ menu" class="a>b" data-region="B1">Ⱥ</div></section></body></html>`
	if p := checkCanvas(src); p != "" {
		t.Fatalf("real markup refused: %s", p)
	}
	bs := canvasBoards(src)
	if len(bs) != 2 || bs[0].id != "A" || bs[1].id != "B" || !strings.HasSuffix(bs[0].html, "</section>") || !strings.HasPrefix(bs[1].html, "<section") {
		t.Fatalf("boards: %+v", bs)
	}
	// an unclosed artboard with Ⱥ before it: no panic, the board runs to the end
	if bs := canvasBoards("Ⱥ" + `<section class="artboard" data-artboard="A"><div>`); len(bs) != 1 {
		t.Errorf("unclosed: %+v", bs)
	}
	for _, bad := range []string{
		`<style id="design">@import url("https://fonts.googleapis.com/css2?family=Inter");</style>`,
		`<style id="design">.h{background:url(https://cdn.example.com/a.png)}</style>`,
		`<style id="design">@import "./other.css";</style>`,
		`<link rel="stylesheet" href="https://cdn.example.com/x.css">`,
		`<img alt="" src="https://cdn.example.com/a.png">`,
		`<div style="background:url(//cdn.example.com/a.png)"></div>`,
	} {
		s := strings.Replace(src, `<style id="design">.x{color:red}</style>`, bad, 1)
		if !strings.Contains(s, bad) {
			s = strings.Replace(src, "İptal", bad, 1)
		}
		if p := checkCanvas(s); !strings.Contains(p, "loads from the network") {
			t.Errorf("%s: %q", bad, p)
		}
	}
}

// The kept CSS comes back however the tag is written: its attributes in another order, or
// data-kept dropped with the placeholder left; rules written beside the placeholder stay; an
// artifact that isn't html is read back as it is.
func TestCanvasKeptVariants(t *testing.T) {
	css := ".card{color:red}" + strings.Repeat("/* pad */", 1000)
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">` + css + `</style></head><body>` +
		`<section class="artboard" data-artboard="A" data-title="A · x"><div data-region="A1" data-label="Card">Hi</div></section></body></html>`
	page := expandCanvas(src)
	back := compactCanvas(page)
	kept := regexp.MustCompile(`(?s)<style id="design" data-kept>(.*?)</style>`).FindStringSubmatch(back)
	if kept == nil {
		t.Fatal("no kept tag")
	}
	for name, tag := range map[string]string{
		"reordered":    `<style data-kept id="design">` + kept[1] + `</style>`,
		"no data-kept": `<style id="design">` + kept[1] + `</style>`,
		"with a rule":  `<style id="design" data-kept>` + kept[1] + "\n.new{color:blue}</style>",
	} {
		got, err := keepDesign(strings.Replace(back, kept[0], tag, 1), page)
		if err != nil || !strings.Contains(got, ".card{color:red}") || strings.Contains(got, "is kept as it is") {
			t.Errorf("%s: %v", name, err)
		}
		if name == "with a rule" && !strings.Contains(got, ".new{color:blue}") {
			t.Error("a rule beside the placeholder was dropped")
		}
	}
	md := &store.Artifact{Kind: "markdown", Content: "Notes on the canvas: " + page}
	if readBack(md) != md.Content {
		t.Error("a markdown artifact quoting a canvas was read back as a canvas")
	}
}

// renderPlanJS runs plan.js in node with a stub DOM and returns the HTML it renders for md.
func renderPlanJS(t *testing.T, md string, env ...string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	stub := `
const any = () => new Proxy(function () {}, { get: (t, k) => k === "forEach" ? () => {} : k === Symbol.iterator ? [][Symbol.iterator] : k === "length" ? 0 : any(), apply: () => any(), set: () => true });
let html = "";
const root = new Proxy({}, { get: (t, k) => k === "querySelectorAll" ? () => [] : k === "getAttribute" ? (a) => process.env["ATTR_" + a.replace(/-/g, "_")] || null : k === "innerHTML" ? html : any(), set: (t, k, v) => { if (k === "innerHTML") html = v; return true; } });
globalThis.location = { hash: "" };
globalThis.document = new Proxy({}, { get: (t, k) => k === "getElementById" ? (id) => id === "sb-plan-src" ? { textContent: process.env.MD } : id === "sb-plan" ? root : any() : any() });
globalThis.window = globalThis; globalThis.addEventListener = () => {}; globalThis.setTimeout = () => {};
try { const fs = require("fs"); (0, eval)(fs.readFileSync(process.env.ICONS, "utf8") + "\n" + fs.readFileSync(process.env.BLOCKS, "utf8") + "\n" + fs.readFileSync(process.env.JS, "utf8")); } catch (e) { if (!html) throw e; }
process.stdout.write(html);
`
	cmd := exec.Command(node, "-e", stub)
	cmd.Env = append(append(os.Environ(), "MD="+md, "JS=pages/plan.js", "ICONS=../../runner/graphic/icons.js", "BLOCKS=../../runner/graphic/blocks.js"), env...) // (as PlanPage puts them)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return string(b)
}

// plan.js itself, run in node with a stub DOM: what it renders for markdown that has tripped it
// (pills by their column, emphasis markers in a link's address, HTML in the plan).
func TestPlanJSRenders(t *testing.T) {
	md := "# P\n\n## Summary\n\n| Item | Risk | Confidence | Impact |\n|---|---|---|---|\n| A | high | high | high |\n| B | low | low | low |\n\n" +
		"See [the module](https://example.com/pkg/__init__.py) and <script>alert(1)</script> `<b>`.\n"
	page := renderPlanJS(t, md)
	for _, want := range []string{
		`<span class="pill bad">high</span></td><td><span class="pill good">high</span></td><td><span class="pill bad">high</span>`, // (a high risk, confidence, impact)
		`<span class="pill good">low</span></td><td><span class="pill bad">low</span></td><td><span class="pill good">low</span>`,
		`href="https://example.com/pkg/__init__.py"`,
		`&lt;script&gt;`,
		`<code>&lt;b&gt;</code>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Contains(page, "<script>") {
		t.Error("the plan's HTML ran")
	}
}

// Second review: comments are no markup (a commented-out artboard, an @import in a CSS comment),
// framework attributes take their own values, and SVG or <object> loads count as network.
func TestCanvasCommentsAndAttrs(t *testing.T) {
	head := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">/* fonts come in via @import in index.html */ .x{color:red}</style></head><body>`
	src := head + `<!-- <section class="artboard" data-artboard="Z"> -->` +
		`<section class="artboard" data-artboard="A" data-title="A · x"><div data-region="A1" data-label="Head"><!-- </section> -->` +
		`<button @click="open = true; src = '//cdn/y.png'" x-on:click.prevent="a = 1; data-region = 'Q'">Go</button></div></section>` +
		`<section class="artboard" data-artboard="B" data-title="B · y"><div data-region="B1" data-label="Body" style="/* @import */ color:red">y</div></section></body></html>`
	if p := checkCanvas(src); p != "" {
		t.Fatalf("refused: %s", p)
	}
	if bs := canvasBoards(src); len(bs) != 2 || bs[0].id != "A" || !strings.Contains(bs[0].html, "<button") {
		t.Fatalf("boards: %+v", bs)
	}
	for _, bad := range []string{
		`<svg><image href="https://cdn.example.com/a.png"/></svg>`,
		`<svg><use xlink:href="//cdn.example.com/s.svg#i"/></svg>`,
		`<object data="https://cdn.example.com/a.pdf"></object>`,
		`<div style="background-image: image-set('https://cdn.example.com/a.png' 1x)"></div>`,
	} {
		if p := checkCanvas(strings.Replace(src, "<button", bad+"<button", 1)); !strings.Contains(p, "loads from the network") {
			t.Errorf("%s: %q", bad, p)
		}
	}
	// a "/*" in a CSS string is no comment: what follows it is still checked
	if p := checkCanvas(strings.Replace(src, ".x{color:red}", `.u::after{content:"/*"} .v::after{content:"a\\
/*"} .h{background:url(https://cdn.example.com/a.png)}`, 1)); !strings.Contains(p, "loads from the network") {
		t.Errorf("a remote url() after a string with /*: %q", p)
	}
	if p := checkCanvas(strings.Replace(src, "<button", `<svg><symbol id="icon"><path d="M0 0"/></symbol><use href="#icon"/></svg><button`, 1)); p != "" {
		t.Errorf("a local <use>: %s", p)
	}
}

// The page opens on its lead: title, status and version on one line, the plan's fields as
// tiles, the decision and the first flow moved up out of their sections (once, escaped); a short
// table with sizes reads as steps; a long reference table and a reference section start folded.
func TestPlanJSLead(t *testing.T) {
	md := "# Export chats\nStatus: Proposed\nSize: M · 2 days\nRisk: Low\nOwner: planner\nRepos: switchboard-core, switchboard, switchboard-android\n\nOne file per chat.\n\n" +
		"## Summary\n\n- Zipped on the server.\n\n> [!DECISION] Ship <b>B</b>\n> One JSON Lines file per chat plus a manifest.\n\n" +
		"## Files\n\n```flow\nchat -> events -> manifest.json -> export.zip (new)\n```\n\n" +
		"## Steps\n\n| # | Step | Size | Risk |\n|---|---|---|---|\n| 1 | Writer for chat lines | S · 1 d | low |\n| 2 | Zip on the server | M · 2–3 d | medium |\n\n" +
		"## Reference\n\n### Fields\n\n| Field | Meaning |\n|---|---|\n" + strings.Repeat("| id | the chat's id |\n", 12)
	page := renderPlanJS(t, md, "ATTR_data_version=2", "ATTR_data_by=user")
	for _, want := range []string{
		`<div class="line"><h1>Export chats</h1><span class="pill new">Proposed</span><span class="ver">v2 · edited by you</span></div>`,
		`<div class="meta">Repos switchboard-core, switchboard, switchboard-android</div>`,
		`<div class="fact"><b>M</b><span>size · 2 days</span></div>`, `<div class="fact"><b class="good">Low</b><span>risk</span></div>`,
		`<div class="callout lead decision">`, `<div class="k">Decision for you</div>`, `Ship &lt;b&gt;B&lt;/b&gt;`,
		`<div class="leadflow"><div class="cap">Files</div><div class="chain"><span class="node2">chat</span>`, `<span class="node2 t-new">export.zip</span>`,
		`<div class="tbl as-steps"`, `<span class="sn">1</span><div class="stx"><b>Writer for chat lines</b><small>1 d</small></div><span class="sr"><span class="pill good">low</span><span class="size s">S</span></span>`,
		`<details class="fold"><summary>`, `<span>Fields (12 rows)</span><span class="f">folded</span>`,
		`<section class="card shut" id="reference">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Count(page, "One JSON Lines file") != 1 || strings.Contains(page, `id="files"`) {
		t.Error("the decision or the flow stayed in its section (or the section it emptied stayed)")
	}
	if strings.Index(page, "callout lead") > strings.Index(page, `<section class="card`) {
		t.Error("the decision isn't before the sections")
	}
	if !strings.Contains(page, `<div class="stot"><span>Total</span><span>3–4 days</span></div>`) {
		t.Error("the step view lost the effort total")
	}
	// a decision paragraph ends where a list starts; an Evidence section starts open
	dec := renderPlanJS(t, "# P\n\n## Summary\n\n**Decision:** Ship B\n- option one\n\n## Evidence\n\nLogs.\n")
	if strings.Contains(dec[strings.Index(dec, `class="opener"`):strings.Index(dec, `<section`)], "option one") || !strings.Contains(dec, `<li>option one</li>`) {
		t.Errorf("the list after a decision moved into the lead: %s", dec)
	}
	if !strings.Contains(dec, `<section class="card" id="evidence">`) {
		t.Errorf("an Evidence section starts shut: %s", dec)
	}
	// an older plan without fields, decision or flow: no lead, its sections as they were
	old := renderPlanJS(t, "# Old plan\n\nSome text.\n\n## Summary\n\n- one\n")
	if strings.Contains(old, `class="opener"`) || strings.Contains(old, `class="ver"`) || !strings.Contains(old, `<section class="card summary" id="summary">`) {
		t.Errorf("an older plan changed: %s", old)
	}
}

// The visual blocks: each draws its own markup; a steps block with an arrow in a detail stays
// numbered steps; icons come from the words or a :name:; nothing in a block runs.
func TestPlanJSBlocks(t *testing.T) {
	md := "# P\n\n## Summary\n\n```stats\n240 ms | p95 checkout time | -87%\n3 of 5 | Steps shipped\n```\n\n" +
		"```flow\nToday: Open cart -> Load each item (removed) -> Pay\nProposed: Open cart -> :rocket: Batch-load (new) -> Pay | Save card (optional)\n```\n\n" +
		"```steps\nReview PR #214 | The loader | you\nTurn on the flag | Settings → Flags → batch | done\n```\n\n" +
		"```compare\n| Today | Proposed\nQueries | One per item | One per cart\n```\n\n" +
		"```bars\nItem loads | 1,320 ms | 40 queries\nPricing | 310 ms\n```\n\n" +
		"```layers\nData | Postgres, Redis <img src=x onerror=alert(1)>\n```\n\n" +
		"```timeline\nWeek 1 | Loader behind a flag (done) | backend\nWeek 2 | Shadow traffic (now) | backend + QA\n```\n\n" +
		"```diagram\nuser: Shoppers\nbrowser: Storefront :: shop.example.com\ndatabase: Postgres\n:credit-card: Payments :: card charge\nShoppers -> Storefront : browse\nStorefront --> Postgres : one query\nbrowser -> Payments : pay\n```\n\n" +
		"```architecture\nCache | Redis\n```\n\n" +
		// names every object has are no blocks, icons or kinds: the fence is code, the things boxes
		"```constructor\n<img src=x onerror=alert(2)>\nsecond line\n```\n\n" +
		"```diagram\nconstructor: Foo\n:constructor: Bar\n__proto__: Baz\ntoString -> valueOf : hasOwnProperty\nFoo -> Bar\n```\n\n" +
		"## Constructor\n\nThe end.\n"
	page := renderPlanJS(t, md)
	for _, want := range []string{
		`<div class="d up">`,                           // (a time going down is good)
		`class="lane pc0 old"`, `class="lane pc1 new"`, // (today and proposed)
		`<div class="node t-removed">`, `<div class="grp par">`, `<div class="node t-optional">`,
		`<ol class="stepper">`, `<li class="st s-done">`, // (the arrows in a detail are text)
		`<div class="ch b">`, `<div class="cx b">One per cart</div>`,
		`<i style="width:100%">`, `<i style="width:23%">`, // (310 of 1,320)
		`<div class="layers">`, `&lt;img src=x onerror=alert(1)&gt;`,
		`<div class="diagram" id="sbd1" data-edges="[[0,1,0,0],[1,2,1,0],[1,3,0,0]]">`, `class="dn k-user pc0"`, `class="dn k-browser pc1"`, // (--> is dashed)
		`<span class="dl" data-k="1">one query</span>`, `<span class="dl" data-k="2">pay</span>`, `<small>card charge</small>`, // (an icon thing; an arrow by kind)
		`<span>Cache</span></div><div class="lp"><span class="part">`, // (architecture without arrows: layers)
		"<pre><code>&lt;img src=x onerror=alert(2)&gt;\nsecond line</code></pre>",
		`id="sbd2" data-edges="[[3,4,0,0],[0,1,0,0]]"`, `class="dn k-thing pc0"`, `<span class="dl" data-k="0">hasOwnProperty</span>`,
		`<section class="card" id="constructor">`, `The end.`, // (the page goes on after them)
		`<div class="timeline row" style="--n:2">`, `<div class="tl s-done">`, `<div class="tl s-now">`, `<span class="who pc`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if !strings.Contains(page, `<path d="M12 15v5s3.03-.55 4-2`) { // (:rocket:)
		t.Error("a named icon isn't drawn")
	}
	if strings.Contains(page, "<img") {
		t.Error("the plan's HTML ran")
	}
	if strings.Contains(page, "native code") || strings.Contains(page, "[object") {
		t.Error("something every object has was drawn as a block, an icon or a kind")
	}
}

// A diagram's arrow labels (blocks.js placeLabels, run in node on boxes as a page measures them):
// a chain whose labels are wider than its gaps has them all in one lane just above the arrows,
// each centred on its arrow, a step smaller before wrapped; with room they're on the middles of
// their arrows as written; a label on a curve is on or beside it; none is on a thing, another
// label, an arrow's end or outside the diagram, nor further from its arrow than a caption sits;
// and one with no clear place there is told, not put far away (the graphic's report says it,
// TestGraphic).
func TestDiagramLabelPlacement(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	b, err := exec.Command(node, "-e", diagramLabelScript).CombinedOutput()
	if err != nil || string(b) != "ok" {
		t.Fatalf("%v: %s", err, b)
	}
}

const diagramLabelScript = `
const fs = require("fs");
(0, eval)(fs.readFileSync("../../runner/graphic/icons.js", "utf8") + "\n" + fs.readFileSync("../../runner/graphic/blocks.js", "utf8") + "\nglobalThis.SBB = SBB;");
const hit = (a, b) => a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;
const line = (x1, y1, x2, y2) => [[x1, y1], [(x1 + x2) / 2, y1], [(x1 + x2) / 2, y2], [x2, y2]];
const bez = (c, t) => [0, 1].map((i) => (1 - t) ** 3 * c[0][i] + 3 * (1 - t) ** 2 * t * c[1][i] + 3 * (1 - t) * t * t * c[2][i] + t ** 3 * c[3][i]);
const far = (a, c) => Math.min(...Array.from({ length: 201 }, (_, i) => { const p = bez(c, i / 200); return Math.hypot(Math.max(a.x - p[0], 0, p[0] - a.x - a.w), Math.max(a.y - p[1], 0, p[1] - a.y - a.h)); }));
const inside = (p, a) => p[0] > a.x && p[0] < a.x + a.w && p[1] > a.y && p[1] < a.y + a.h;
const shapes = (w, w2) => [{ w, h: 20 }, { w: w2, h: 36, wrap: true }, { w: w - 10, h: 18, small: true }, { w: w2 - 8, h: 32, small: true, wrap: true }];
const out = [];
const check = (name, o, wantBad) => {
  const r = SBB.placeLabels(o);
  if (JSON.stringify(r.bad) !== JSON.stringify(wantBad)) out.push(name + ": bad " + JSON.stringify(r.bad) + ", want " + JSON.stringify(wantBad));
  const at = o.labels.map((l) => r.at[l.k]);
  at.forEach((a, i) => {
    if (!a) return out.push(name + ": label " + i + " has no place");
    const c = o.curves[o.labels[i].k];
    if (far(a, c) > 10.6) out.push(name + ": label " + i + " is " + far(a, c).toFixed(1) + " px from its arrow"); // (never past LABEL_FAR, clear or not)
    if (wantBad.length) return;
    if (a.x < 0 || a.y < 0 || a.x + a.w > o.w || a.y + a.h > o.h) out.push(name + ": label " + i + " is outside the diagram");
    o.things.forEach((t, j) => { if (hit(a, t)) out.push(name + ": label " + i + " covers thing " + j); });
    o.curves.forEach((cv, j) => { if (cv && (inside(cv[3], a) || inside(cv[0], a) || inside(bez(cv, 0.94), a))) out.push(name + ": label " + i + " covers an end of arrow " + j); });
    at.slice(i + 1).forEach((b, j) => { if (hit(a, b)) out.push(name + ": labels " + i + " and " + (i + 1 + j) + " overlap"); });
    const sh = o.labels[i].shapes[a.shape];
    if (!sh || sh.w !== a.w || sh.h !== a.h) out.push(name + ": label " + i + " isn't one of its shapes");
  });
  return r;
};
// a chain of three, its pictures 74 px apart, labels 90, 60 and 96 px wide (the 2026-12-09 graphic): no room on the
// arrows, so all three in one lane just above them, each centred on its arrow, bottoms 6 px over it, in one size
const pics = [{ x: 40, y: 60, w: 58, h: 64 }, { x: 172, y: 60, w: 54, h: 64 }, { x: 300, y: 60, w: 58, h: 64 }, { x: 432, y: 60, w: 58, h: 64 }];
const chain = { w: 530, h: 200, things: pics.concat([{ x: 29, y: 130, w: 80, h: 36 }, { x: 169, y: 130, w: 60, h: 18 }]),
  curves: [line(106, 92, 162, 92), line(234, 92, 290, 92), line(366, 92, 422, 92)], labels: [{ k: 0, shapes: shapes(90, 62) }, { k: 1, shapes: shapes(60, 44) }, { k: 2, shapes: shapes(96, 66) }] };
const ch = check("chain", chain, []);
[134, 262, 394].forEach((mid, k) => {
  const a = ch.at[k];
  if (Math.abs(a.x + a.w / 2 - mid) > 0.01 || Math.abs(a.y + a.h - 86) > 0.01) out.push("chain: label " + k + " isn't in the lane over its arrow: " + JSON.stringify(a));
});
if (JSON.stringify([0, 1, 2].map((k) => ch.at[k].shape)) !== "[1,0,1]") out.push("chain: shapes " + JSON.stringify([0, 1, 2].map((k) => ch.at[k].shape)) + ", want the first size that fits them all (as written, wrapped where it must)");
if (ch.mixed) out.push("chain: mixed " + ch.mixed);
// a step smaller before wrapped: a 76 px label in a 74 px gap fits at 66
const smaller = check("smaller", Object.assign({}, chain, { labels: [{ k: 0, shapes: shapes(76, 62) }, { k: 1, shapes: shapes(60, 44) }] }), []);
if (JSON.stringify([smaller.at[0].shape, smaller.at[1].shape]) !== "[2,2]") out.push("smaller: shapes " + JSON.stringify([smaller.at[0].shape, smaller.at[1].shape]));
// with room on every arrow of the row, each label is on the middle of its arrow, as written
const roomy = check("roomy", { w: 900, h: 200, things: [{ x: 40, y: 60, w: 58, h: 64 }, { x: 372, y: 60, w: 54, h: 64 }, { x: 702, y: 60, w: 54, h: 64 }], curves: [line(106, 92, 362, 92), line(434, 92, 692, 92)], labels: [{ k: 0, shapes: shapes(90, 62) }, { k: 1, shapes: shapes(120, 80) }] }, []);
if (JSON.stringify(roomy.at[0]) !== JSON.stringify({ x: 189, y: 82, w: 90, h: 20, shape: 0 }) || roomy.at[1].y !== 82 || roomy.at[1].x !== 503) out.push("roomy: " + JSON.stringify(roomy.at));
if (roomy.poor.length) out.push("roomy: poor " + JSON.stringify(roomy.poor));
// two arrows into one thing (curves), an arrow without a label and one without ends: each label on or beside its own arrow
check("fan", { w: 400, h: 260, things: [{ x: 20, y: 30, w: 58, h: 58 }, { x: 20, y: 160, w: 58, h: 58 }, { x: 300, y: 95, w: 58, h: 64 }, { x: 5, y: 222, w: 90, h: 18 }],
  curves: [line(86, 59, 290, 127), null, line(86, 189, 290, 127)], labels: [{ k: 0, shapes: shapes(110, 70) }, { k: 2, shapes: shapes(110, 70) }] }, []);
// no room at all: the least covered place, on its arrow, and told
check("full", { w: 120, h: 60, things: [{ x: 0, y: 0, w: 120, h: 60 }], curves: [line(10, 30, 110, 30)], labels: [{ k: 0, shapes: [{ w: 90, h: 20 }] }] }, [0]);
// a gap narrower than any shape of the label: not put far away where it would be clear, but told (and the row is tight)
const tight = SBB.placeLabels({ w: 260, h: 400, things: [{ x: 40, y: 160, w: 58, h: 64 }, { x: 132, y: 160, w: 58, h: 64 }], curves: [line(106, 192, 122, 192)], labels: [{ k: 0, shapes: shapes(120, 80) }] });
if (JSON.stringify(tight.bad) !== "[0]" || tight.mixed !== 1) out.push("tight: " + JSON.stringify(tight));
// more labels than fit between two things: the ones without a place are told
const many = { w: 260, h: 90, things: [{ x: 10, y: 13, w: 58, h: 64 }, { x: 192, y: 13, w: 58, h: 64 }], curves: [], labels: [] };
for (let k = 0; k < 6; k++) { many.curves.push(line(76, 45, 182, 45)); many.labels.push({ k, shapes: [{ w: 100, h: 36 }] }); }
const m = SBB.placeLabels(many);
if (!m.bad.length) out.push("many: bad " + JSON.stringify(m.bad));
process.stdout.write(out.length ? out.join("\n") : "ok");
`

// The gate's block checks: a flow line of one step, a diagram fence the page shows as code, and
// a long plan without a visual.
func TestPlanBlockProblems(t *testing.T) {
	if p := planBlockProblems("```flow\nRelease: build -> upload\nRollout: status / halt / resume\n```"); len(p) != 1 || !strings.Contains(p[0], "1 flow line") {
		t.Errorf("a one-step lane: %v", p)
	}
	if p := planBlockProblems("```steps\nReview | the PR | you\nShip | Settings -> Flags | me\n```"); len(p) != 0 {
		t.Errorf("numbered steps with an arrow in a detail: %v", p)
	}
	if p := planBlockProblems("```mermaid\ngraph TD; A-->B\n```"); len(p) != 1 || !strings.Contains(p[0], "```mermaid") {
		t.Errorf("mermaid: %v", p)
	}
	long := "# P\n\n## Summary\n\n- a\n\n" + strings.Repeat("| a | b |\n|---|---|\n| one | two |\n\n", 300)
	if p := planBlockProblems(long); len(p) != 1 || !strings.Contains(p[0], "no visual block") {
		t.Errorf("a long plan without a visual: %v", p)
	}
	if p := planBlockProblems(strings.Replace(long, "# P", "# Research notes: checkout", 1)); len(p) != 0 {
		t.Errorf("evidence notes without a visual: %v", p)
	}
	if p := planBlockProblems(long + "```bars\nA | 1\n```\n"); len(p) != 0 {
		t.Errorf("a long plan with bars: %v", p)
	}
	// a diagram's arrows go inside its fence; an arrow in a thing's detail isn't one
	outside := "```diagram\nbrowser: Cart\ndatabase: Items :: 40 trips -> 1\n```\nbrowser -> database : load\n"
	if p := planBlockProblems(outside); len(p) != 1 || !strings.Contains(p[0], "1 diagram block(s) without arrows") {
		t.Errorf("a diagram with its arrows outside the fence: %v", p)
	}
	if p := planBlockProblems("```diagram\nbrowser: Cart\ndatabase: Items\nbrowser -> database : load\n```\n"); len(p) != 0 {
		t.Errorf("a diagram with an arrow by kind: %v", p)
	}
	// every arrow blocks.js draws counts ("..>" too); an architecture block with kinds is a diagram
	if p := planBlockProblems("```diagram\nbrowser: Cart\ndatabase: Items\nCart ..> Items : later\n```\n"); len(p) != 0 {
		t.Errorf("a diagram with a dotted arrow: %v", p)
	}
	if p := planBlockProblems("```architecture\nbrowser: Cart\ndatabase: Items\n```\n"); len(p) != 1 || !strings.Contains(p[0], "1 diagram block(s) without arrows") {
		t.Errorf("an architecture of kinds without arrows: %v", p)
	}
	if p := planBlockProblems("```architecture\nData | Postgres, Redis\nApp | API, Workers\n```\n"); len(p) != 0 {
		t.Errorf("an architecture of layers: %v", p)
	}
}

// Second review: <br> in a table cell and uppercase tags are HTML; a ~~~ fence is code; the
// first section is measured by its own heading, not a ### before it.
func TestPlanGateEdges(t *testing.T) {
	for _, bad := range []string{"# P\n| a | one<br>two |", "# P\n| a | one<BR/>two |"} {
		if p := planProblems(bad); len(p) != 1 {
			t.Errorf("%q: %v", bad, p)
		}
	}
	if p := planProblems("# P\nReplace the <Table> component with <DataGrid>; wrap in <Section> and <P>."); len(p) != 0 {
		t.Errorf("component names in prose: %v", p)
	}
	if p := planProblems("# P\n~~~html\n<div>x</div>\n~~~\n"); len(p) != 0 {
		t.Errorf("a ~~~ fence: %v", p)
	}
	md := "# P\n\n### Notes\n\nshort\n\n## Notes\n\n" + strings.Repeat("Long. ", 200) + "\n\n## Next\n\nx"
	if planShortFirst(md) {
		t.Error("the first ## section is long, but a ### before it was measured")
	}
}

// A canvas page built by an older server gets this build's chrome when it's read: the artboards,
// the design and the rest stay byte for byte; anything else comes back as it is.
func TestCanvasPageFresh(t *testing.T) {
	src, err := os.ReadFile("testdata/canvas-fernwood.html")
	if err != nil {
		t.Fatal(err)
	}
	page := expandCanvas(string(src))
	if CanvasPageFresh(page) != page {
		t.Fatal("a page with this build's chrome changed")
	}
	old := strings.Replace(page, canvasCSS, "#bar{height:34px}\n", 1)
	old = strings.Replace(old, canvasBar, "<div id=\"bar\"><span id=\"tabs\"></span></div>\n", 1)
	old = strings.Replace(old, canvasJS, "console.log('old');\n", 1)
	if old == page || !strings.Contains(old, "console.log('old')") {
		t.Fatal("the old page wasn't made")
	}
	if got := CanvasPageFresh(old); got != page {
		t.Errorf("an old page wasn't refreshed to this build's (%d vs %d bytes)", len(got), len(page))
	}
	// an artboard that quotes the chrome's markers can't move where the script goes
	tricky := strings.Replace(old, canvasBoardsOpen+"\n", canvasBoardsOpen+"\n<pre>&lt;pre id=check&gt;</pre><!-- <pre id=\"check\"></pre>\n<script>\n -->\n", 1)
	if got := CanvasPageFresh(tricky); !strings.Contains(got, canvasJS) || !strings.Contains(got, "<!-- <pre id=\"check\"></pre>\n<script>\n -->") || strings.Contains(got, "console.log('old')") {
		t.Error("a page whose artboard quotes the markers wasn't refreshed in place")
	}
	for _, other := range []string{
		"<!doctype html><p>hello</p>",
		strings.TrimSuffix(old, "</html>\n"),                    // cut short
		strings.Replace(old, "<pre id=\"check\"></pre>", "", 1), // no self-check line
		strings.Replace(old, canvasMeta, "<meta name=\"x\"", 1), // not a canvas
	} {
		if CanvasPageFresh(other) != other {
			t.Errorf("changed a page that isn't a whole built canvas: %.60q", other)
		}
	}
}

// An icon sprite beside the artboards (or in one of them) and a <style> outside them reach every
// artboard that uses them: each artboard is its own shadow root, where <use href="#i"> finds only
// what it defines. A <use> nothing defines is sent back.
func TestCanvasSpriteAndOutsideStyles(t *testing.T) {
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title>
<style id="design">.card{color:red}</style>
<style>@font-face{font-family:Lexend;src:url(data:font/woff2;base64,AAAA)} .x{color:blue}</style>
</head><body>
<svg style="display:none"><symbol id="i-speed" viewBox="0 0 24 24"><path fill="url(#g1)" d="M1 1h2"/></symbol><linearGradient id="g1"><stop offset="0"/></linearGradient><symbol id="i-unused"><path d="M0 0"/></symbol></svg>
<section class="artboard" data-artboard="A" data-title="A · One"><div data-region="A1" data-label="Nav"><svg><use href="#i-speed"/></svg><svg><use href="#i-logo"/></svg></div>
<svg width="0" height="0"><symbol id="i-logo"><circle r="2"/></symbol></svg></section>
<section class="artboard" data-artboard="B" data-title="B · Two"><div data-region="B1" data-label="Nav"><svg><use xlink:href="#i-logo"/></svg> <a href="#top">top</a></div></section>
</body></html>`
	if p := checkCanvas(src); p != "" {
		t.Fatalf("check: %s", p)
	}
	page := expandCanvas(src)
	board := func(id string) string {
		i := strings.Index(page, `data-artboard="`+id+`"`)
		j := strings.Index(page[i:], "</section>")
		return page[i : i+j]
	}
	a, b := board("A"), board("B")
	if !strings.Contains(a, `<symbol id="i-speed"`) || !strings.Contains(a, `<linearGradient id="g1"`) || strings.Count(a, `<symbol id="i-logo"`) != 1 || strings.Contains(a, "i-unused") {
		t.Errorf("artboard A lacks what it draws (or has more):\n%s", a)
	}
	if !strings.Contains(b, `<symbol id="i-logo"`) || strings.Contains(b, "i-speed") {
		t.Errorf("artboard B lacks the logo from A (or has more):\n%s", b)
	}
	design := pageDesign(page)
	if !strings.Contains(design, ".card{color:red}") || !strings.Contains(design, "@font-face{font-family:Lexend") || !strings.Contains(design, ".x{color:blue}") {
		t.Errorf("the styles beside the design are lost: %q", design)
	}
	// saved again from what it reads back: nothing added twice
	again := expandCanvas(compactCanvas(page))
	if strings.Count(again, `<symbol id="i-logo"`) != 2 || strings.Count(again, `<symbol id="i-speed"`) != 1 {
		t.Errorf("a second save copies again: %d logos, %d speeds", strings.Count(again, `<symbol id="i-logo"`), strings.Count(again, `<symbol id="i-speed"`))
	}
	// a sprite that only an agent's own render put in: named, not saved blank
	bad := strings.Replace(src, `<symbol id="i-speed"`, `<symbol id="i-other"`, 1)
	bad = strings.Replace(bad, `<linearGradient id="g1">`, `<linearGradient id="g2">`, 1)
	if p := checkCanvas(bad); !strings.Contains(p, "#i-speed: drawn") {
		t.Errorf("an icon defined nowhere isn't caught: %q", p)
	}
}

// The review's cases: copy whose bytes change when lowercased, a self-closing gradient, references
// in CSS or text (never refused), an outside style over saves that keep the design, a shared
// <path>, unquoted and empty hrefs, custom elements named like a definition, and the read-back.
func TestCanvasDefsEdgeCases(t *testing.T) {
	head := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">.c{color:red}</style></head><body>`
	icon := `<svg style="display:none"><symbol id="i"><path d="M0 0"/></symbol></svg>`
	for _, word := range []string{"İptal ", "Ⱥ"} {
		src := head + icon + `<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X">` + strings.Repeat(word, 14) + `<svg><use href="#i"/></svg></div></section></body></html>`
		page := expandCanvas(src)
		if !strings.Contains(page, `</div>`+canvasCopiesOpen) || !strings.Contains(page, canvasCopiesClose+`</section>`) {
			t.Errorf("%q: the copy isn't at the artboard's end", word)
		}
	}
	// a self-closing gradient that inherits another: itself only
	src := head + `<svg style="display:none"><defs><linearGradient id="g1"><stop offset="0"/></linearGradient><linearGradient id="g2" href="#g1" x1="0"/></defs></svg>
<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X"><svg><linearGradient id="own"></linearGradient><rect fill="url(#g2)"/></svg></div></section>
<section class="artboard" data-artboard="B" data-title="B"><div data-region="B1" data-label="X"><svg><rect fill="url(#g2)"/></svg></div></section></body></html>`
	if p := checkCanvas(src); p != "" {
		t.Fatalf("check: %s", p)
	}
	page := expandCanvas(src)
	if strings.Count(page, `data-artboard="A"`) != 1 || strings.Count(page, `<linearGradient id="g2" href="#g1" x1="0"/>`) != 2 || strings.Count(page, `<linearGradient id="g1">`) != 2 {
		t.Errorf("a self-closing gradient took more (or less) than itself:\n%s", page[strings.Index(page, "<!--sb-artboards-->"):strings.Index(page, "<!--/sb-artboards-->")])
	}
	// references in CSS, comments and text are never refused (the design kept over saves may have them)
	ok := head + `<style>/* .old{fill:url(#gone)} */ .chart{filter:url(#app-blur)}</style>
<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X"><code>fill: url(#grad)</code><a href="#top">top</a><svg><use href="#"/></svg><filter-bar id="fb"></filter-bar></div></section></body></html>`
	if p := checkCanvas(ok); p != "" {
		t.Errorf("refused for a reference in CSS or text: %s", p)
	}
	// a shared <path>, an unquoted href: copied; one that is nowhere: refused
	src = head + `<svg style="display:none"><defs><path id="p1" d="M0 0"/><g id="g"><g><circle r="1"/></g></g></defs></svg>
<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X"><svg><use href="#p1"/><use href=#g /><rect style="fill:url(#nope)"/></svg></div></section></body></html>`
	if p := checkCanvas(src); !strings.Contains(p, "#nope: drawn") || strings.Contains(p, "#p1") || strings.Contains(p, "#g,") {
		t.Errorf("the check: %q", p)
	}
	page = expandCanvas(strings.Replace(src, `<rect style="fill:url(#nope)"/>`, "", 1))
	if !strings.Contains(page, `<path id="p1" d="M0 0"/>`+`<g id="g"><g><circle r="1"/></g></g>`+canvasCopiesClose) {
		t.Errorf("a shared path or nested group isn't copied whole:\n%s", page[strings.Index(page, "<!--sb-artboards-->"):strings.Index(page, "<!--/sb-artboards-->")])
	}
	// the read-back: the copies become one sprite again, and an edit to it reaches the artboards
	two := head + icon + `<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X"><svg><use href="#i"/></svg></div></section>
<section class="artboard" data-artboard="B" data-title="B"><div data-region="B1" data-label="X"><svg><use href="#i"/></svg></div></section></body></html>`
	back := compactCanvas(expandCanvas(two))
	if strings.Count(back, `<symbol id="i">`) != 1 || strings.Contains(back, "data-sb-defs") {
		t.Errorf("the read-back keeps the copies:\n%s", back)
	}
	again := expandCanvas(strings.Replace(back, `<path d="M0 0"/>`, `<path d="M9 9"/>`, 1))
	if strings.Count(again, `<path d="M9 9"/>`) != 2 || strings.Contains(again, `M0 0`) {
		t.Errorf("an edit to the sprite doesn't reach the artboards")
	}
	// a logo one artboard defines and another uses: after a read-back an edit to it still reaches both
	logo := head + `<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X"><svg><symbol id="logo"><circle r="1"/></symbol><use href="#logo"/></svg></div></section>
<section class="artboard" data-artboard="B" data-title="B"><div data-region="B1" data-label="X"><svg><use href="#logo"/></svg></div></section></body></html>`
	back = compactCanvas(expandCanvas(logo))
	if strings.Count(back, `<symbol id="logo">`) != 1 {
		t.Errorf("the read-back copies a definition an artboard has itself:\n%s", back)
	}
	again = expandCanvas(strings.Replace(back, `<circle r="1"/>`, `<circle r="7"/>`, 1))
	if strings.Count(again, `<circle r="7"/>`) != 2 || strings.Contains(again, `r="1"`) {
		t.Errorf("an edit to the owning artboard's logo doesn't reach the other")
	}
	// a gradient the design's CSS uses: copied (never refused); one nested in a symbol: once on read-back
	css := strings.Replace(head, ".c{color:red}", ".c{color:red} .ic{fill:url(#grad)} /* .x{fill:url(#old)} */", 1)
	src = css + `<svg style="display:none"><symbol id="s"><linearGradient id="sg"><stop/></linearGradient><rect fill="url(#sg)"/></symbol><linearGradient id="grad"><stop/></linearGradient></svg>
<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X"><svg><rect class="ic"/><use href="#s"/></svg></div></section></body></html>`
	if p := checkCanvas(src); p != "" {
		t.Fatalf("check: %s", p)
	}
	page = expandCanvas(src)
	if !strings.Contains(page, `<linearGradient id="grad"><stop/></linearGradient>`+canvasCopiesClose) {
		t.Errorf("a gradient the design's CSS uses isn't copied")
	}
	if back = compactCanvas(page); strings.Count(back, `id="sg"`) != 1 {
		t.Errorf("the read-back repeats a gradient nested in a symbol:\n%s", back)
	}
	// an outside style, saved again with the design kept from the version before: once
	big := strings.Replace(head, ".c{color:red}", ".c{color:red}"+strings.Repeat("/* pad */", 1000), 1)
	font := `<style>@font-face{font-family:L;src:url(data:font/woff2;base64,AAAA)}</style>`
	first := expandCanvas(strings.Replace(big, "</head>", font+"</head>", 1) + `<section class="artboard" data-artboard="A" data-title="A"><div data-region="A1" data-label="X">x</div></section></body></html>`)
	pg := first
	for i := 0; i < 3; i++ {
		file := strings.Replace(compactCanvas(pg), "</head>", font+"</head>", 1)
		kept, err := keepDesign(file, pg)
		if err != nil {
			t.Fatal(err)
		}
		pg = expandCanvas(kept)
	}
	if n := strings.Count(pageDesign(pg), "@font-face"); n != 1 {
		t.Errorf("the outside style grows with each save: %d", n)
	}
}

// The second review's cases: the read-back keeps a sprite definition an artboard only shares an id
// with, an <a href> copies nothing, tag-like text in attributes and CSS isn't markup, pathological
// sources stay fast, more referable elements, unclosed ones named, and pages built before the copies'
// end marker.
func TestCanvasDefsSecondReview(t *testing.T) {
	head := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">.c{color:red}</style></head><body>`
	board := func(id, inner string) string {
		return `<section class="artboard" data-artboard="` + id + `" data-title="` + id + `"><div data-region="` + id + `1" data-label="X">` + inner + `</div></section>`
	}
	tail := `</body></html>`
	// A: an artboard's <div id="logo"> doesn't own the sprite's logo
	src := head + `<svg style="display:none"><symbol id="logo"><circle r="1"/></symbol></svg>` + board("A", `<div id="logo">x</div>`) + board("B", `<svg><use href="#logo"/></svg>`) + tail
	back := compactCanvas(expandCanvas(src))
	if p := checkCanvas(back); p != "" {
		t.Errorf("an unedited read-back is refused: %s", p)
	}
	// B: an artboard's own same-id gradient (another one) doesn't replace what the others got
	src = head + `<svg style="display:none"><linearGradient id="g1"><stop stop-color="blue"/></linearGradient></svg>` + board("A", `<svg><linearGradient id="g1"><stop stop-color="red"/></linearGradient><rect fill="url(#g1)"/></svg>`) + board("B", `<svg><rect fill="url(#g1)"/></svg>`) + tail
	first := expandCanvas(src)
	again := expandCanvas(compactCanvas(first))
	boardOf := func(p, id string) string {
		p = p[strings.Index(p, `data-artboard="`+id+`"`):]
		return p[:strings.Index(p, "</section>")]
	}
	bOf := func(p string) string { return boardOf(p, "B") }
	if !strings.Contains(bOf(first), "blue") || !strings.Contains(bOf(again), "blue") || strings.Contains(bOf(again), "red") {
		t.Errorf("B's gradient changed over a read-back")
	}
	// an <a href="#…"> in another artboard copies nothing
	src = head + board("C", `<svg><g id="chart" data-region="C2" data-label="Chart"><rect/></g></svg>`) + board("D", `<a href="#chart">see</a>`) + tail
	if strings.Contains(boardOf(expandCanvas(src), "D"), "data-sb-defs") {
		t.Errorf("a link copied the group it points at")
	}
	// tag-like text in an attribute or in CSS isn't markup
	src = head + `<svg style="display:none"><g id="grp"><image href="data:image/svg+xml;utf8,<svg><g></svg>"/><rect/></g><g id="t"><rect title="a </g> b"/><circle/></g></svg>` + board("A", `<svg><use href="#grp"/><use href="#t"/></svg>`) + tail
	if p := checkCanvas(src); p != "" {
		t.Errorf("refused for tags inside an attribute: %s", p)
	}
	if page := expandCanvas(src); !strings.Contains(page, `<g id="t"><rect title="a </g> b"/><circle/></g>`) {
		t.Errorf("a </g> in an attribute cut the copy short")
	}
	css := strings.Replace(head, ".c{color:red}", `.c{background:url("data:image/svg+xml;utf8,<svg><linearGradient id='a'><stop stop-color='pink'/></linearGradient></svg>")}`, 1)
	src = css + `<svg style="display:none"><linearGradient id="a"><stop stop-color="teal"/></linearGradient></svg>` + board("A", `<svg><rect fill="url(#a)"/></svg>`) + tail
	if page := expandCanvas(src); !strings.Contains(page, `<linearGradient id="a"><stop stop-color="teal"/></linearGradient>`+canvasCopiesClose) {
		t.Errorf("a gradient inside a CSS data URL was taken for the real one")
	}
	// pathological sources stay fast: linear, so 4× the elements costs ~4× the work (a quadratic
	// scan ~16×). Judged by the work's own CPU time, which the machine's load doesn't stretch
	// like wall time; the race detector slows it ~15×, so its sources are 8× smaller.
	n := 40000
	if raceOn {
		n /= 8
	}
	for _, name := range []string{"unclosed", "nested"} {
		src := func(n int) string {
			var b strings.Builder
			if name == "unclosed" {
				for i := 0; i < n; i++ {
					fmt.Fprintf(&b, `<circle id="c%d" r="1">`, i)
				}
			} else {
				for i := 0; i < n/2; i++ {
					fmt.Fprintf(&b, `<g id="g%d">`, i)
				}
				b.WriteString(strings.Repeat("</g>", n/2))
			}
			return head + board("A", `<svg>`+b.String()+`</svg>`) + tail
		}
		small, large := canvasWorkCPU(src(n/4)), canvasWorkCPU(src(n))
		ratio := float64(large) / float64(small)
		t.Logf("%s: %d elements %v CPU, %d elements %v CPU (×%.1f)", name, n/4, small, n, large, ratio)
		if ratio >= 8 {
			t.Errorf("%s: not linear: 4× the elements took ×%.1f the CPU (%v → %v)", name, ratio, small, large)
		}
		// (a catastrophe guard, not a speed spec: linear is ~2 s of CPU here)
		if large > time.Minute {
			t.Errorf("%s: %d elements took %v of CPU", name, n, large)
		}
	}
	// an <image>, <text> or <svg> with an id can be drawn with <use>; one left open is named so
	src = head + `<svg style="display:none"><image id="pic" href="x.png"/><text id="lbl">Hi</text><svg id="sv"><rect/></svg></svg>` + board("A", `<svg><use href="#pic"/><use href="#lbl"/><use href="#sv"/><rect title="fill: url(#nope)"/></svg>`) + tail
	if p := checkCanvas(src); p != "" {
		t.Errorf("refused: %s", p)
	}
	src = head + `<svg style="display:none"><path id="p1" d="M0 0"></svg>` + board("A", `<svg><use href="#p1"/></svg>`) + tail
	if p := checkCanvas(src); !strings.Contains(p, "#p1: drawn, but the element with that id is never closed") {
		t.Errorf("an unclosed definition: %q", p)
	}
	// a page built before the end marker: its copies still go back to the sprite
	old := strings.ReplaceAll(expandCanvas(head+`<svg style="display:none"><symbol id="i"><rect/></symbol></svg>`+board("A", `<svg><use href="#i"/></svg>`)+tail), "<!--/sb-defs-->", "")
	if back := compactCanvas(old); strings.Contains(back, "data-sb-defs") || strings.Count(back, `<symbol id="i">`) != 1 {
		t.Errorf("an older page's copies stay in its artboard:\n%s", back)
	}
}

// canvasWorkCPU is the least CPU time of three runs of checkCanvas and expandCanvas on src, each
// on one locked thread (the work runs on it alone).
func canvasWorkCPU(src string) time.Duration {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	least := time.Duration(-1)
	for range 3 {
		start := threadCPUTime()
		checkCanvas(src)
		expandCanvas(src)
		if d := threadCPUTime() - start; least < 0 || d < least {
			least = d
		}
	}
	return least
}

func threadCPUTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_THREAD, &ru); err != nil {
		panic(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// The third review's cases: a copied <svg> that ends in "</defs></svg>" itself (minified exports),
// <animate> and Tailwind url()s, the unquoted "/" refusal, and the size refusal's reason.
func TestCanvasDefsThirdReview(t *testing.T) {
	head := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">.c{color:red}</style></head><body>`
	board := func(id, inner string) string {
		return `<section class="artboard" data-artboard="` + id + `" data-title="` + id + `"><div data-region="` + id + `1" data-label="X">` + inner + `</div></section>`
	}
	tail := `</body></html>`
	logo := `<svg id="logo" viewBox="0 0 9 9"><rect fill="url(#lg)"/><defs><linearGradient id="lg"><stop/></linearGradient></defs></svg>`
	for name, src := range map[string]string{
		"owned":  head + board("A", logo) + board("B", `<svg><use href="#logo"/></svg>`) + tail,
		"sprite": head + `<svg style="display:none"><symbol id="s">` + logo + `</symbol></svg>` + board("A", `<svg><use href="#s"/></svg>`) + board("B", `<svg><use href="#s"/></svg>`) + tail,
	} {
		page := expandCanvas(src)
		back := compactCanvas(page)
		if strings.Contains(back, "sb-defs") || strings.Contains(back, "data-sb-defs") {
			t.Errorf("%s: the read-back keeps a piece of a copy:\n%s", name, back)
		}
		if p := checkCanvas(back); p != "" {
			t.Errorf("%s: an unedited read-back is refused: %s", name, p)
		}
		if again := expandCanvas(back); again != page {
			t.Errorf("%s: expand → compact → expand changed the page", name)
		}
	}
	// an <animate>'s values and a Tailwind class draw with a gradient too
	src := head + `<svg style="display:none"><linearGradient id="ga"><stop/></linearGradient><linearGradient id="gt"><stop/></linearGradient></svg>` + board("A", `<svg><rect><animate attributeName="fill" values="url(#ga);red"/></rect><rect class="fill-[url(#gt)]"/></svg>`) + tail
	page := expandCanvas(src)
	if !strings.Contains(page, `<linearGradient id="ga"><stop/></linearGradient><linearGradient id="gt"><stop/></linearGradient>`+canvasCopiesClose) {
		t.Errorf("an <animate> or Tailwind gradient isn't copied")
	}
	// an unquoted value's "/" is the value's: the refusal says so
	if p := checkCanvas(head + `<svg style="display:none"><path id=pp d=M0,0/></svg>` + board("A", `<svg><use href="#pp"/></svg>`) + tail); !strings.Contains(p, "after an unquoted one") {
		t.Errorf("the unquoted refusal: %q", p)
	}
	// a page over the cap: refused, and the icons blamed only when their copies are a real share
	big := head + board("A", strings.Repeat("words ", (store.MaxArtifactSize-30<<10)/6)) + tail
	if _, err := (&Engine{}).shapeArtifact(nil, "html", big, ""); err == nil || !strings.Contains(err.Error(), "split it into two canvases") || strings.Contains(err.Error(), "icons") {
		t.Errorf("a page over the cap: %v", err)
	}
	var sym strings.Builder
	sym.WriteString(`<svg style="display:none">`)
	uses := ""
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&sym, `<symbol id="i%d"><path d="%s"/></symbol>`, i, strings.Repeat("M0 0L9 9", 60))
		uses += fmt.Sprintf(`<use href="#i%d"/>`, i)
	}
	sym.WriteString(`</svg>`)
	var boards strings.Builder
	for _, id := range "ABCDEFGHIJKL" {
		boards.WriteString(board(string(id), `<svg>`+uses+`</svg>`))
	}
	if _, err := (&Engine{}).shapeArtifact(nil, "html", head+sym.String()+boards.String()+tail, ""); err == nil || !strings.Contains(err.Error(), "copies of the icons") {
		t.Errorf("a page over the cap by its copies: %v", err)
	}
}

// A canvas whose own CSS was lost (design_kit swapped it for a server page's) is refused with
// the classes that have no rule; a styled one, an escaped Tailwind class and a real canvas pass.
func TestCanvasUnstyledClasses(t *testing.T) {
	board := func(css string) string {
		return `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">` + css + `</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · Header" data-width="800"><div class="sb-header" data-region="A1" data-label="Header">
<div class="sb-hrow"><span class="sb-pill"><span class="sb-dot"></span>Idle</span><span class="sb-crumb">base</span>
<span class="sb-gauge"><span class="sb-gauge-track"><span class="sb-gauge-fill"></span></span><span class="sb-gauge-text">43k</span></span>
<span class="sb-chip"><svg viewBox="0 0 24 24"><path d="M1 1h2"/></svg>Pull requests</span><span class="md:flex hook"></span></div></div></section></body></html>`
	}
	chrome := `#bar { display: flex } #bar button { height: 24px } .sep { width: 1px }`
	if p := checkCanvas(board(chrome)); !strings.Contains(p, "class names the artboards use have no CSS rule") || !strings.Contains(p, "sb-header") {
		t.Fatalf("lost CSS not refused: %q", p)
	}
	styled := `.sb-header{} .sb-hrow{} .sb-pill{} .sb-dot{} .sb-crumb{} .sb-gauge{} .sb-gauge-track{} .sb-gauge-fill{} .sb-gauge-text{} .sb-chip svg{width:14px} .md\:flex{display:flex}`
	if p := checkCanvas(board(styled)); strings.Contains(p, "no CSS rule") {
		t.Fatalf("styled canvas refused: %q", p)
	}
	fern, err := os.ReadFile("testdata/canvas-fernwood.html")
	if err != nil {
		t.Fatal(err)
	}
	if p := checkCanvas(string(fern)); strings.Contains(p, "no CSS rule") {
		t.Fatalf("a real canvas refused: %q", p)
	}
}

// The unstyled check keys on the real symptom (the design's CSS lost): inline-styled labels,
// attribute selectors, Tailwind's escapes and classes named only in descendant selectors all
// count as styled; a source with no CSS rule and no inline style is refused at any class count.
func TestCanvasUnstyledLegitimate(t *testing.T) {
	page := func(head, body string) string {
		return `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title>` + head + `</head><body>
<section class="artboard" data-artboard="A" data-title="A · x" data-width="800"><div data-region="A1" data-label="Main">` + body + `</div></section></body></html>`
	}
	nine := func(f func(i int) string) string {
		var b strings.Builder
		for i := range 9 {
			b.WriteString(f(i))
		}
		return b.String()
	}
	for name, src := range map[string]string{
		"inline-styled labels": page(`<style id="design">.wrap{display:flex}</style>`,
			`<div class="wrap">`+nine(func(i int) string {
				return fmt.Sprintf(`<span class="lbl-%d" style="color:#333;font-size:12px">x</span>`, i)
			})+`</div>`),
		"attribute selectors": page(`<style id="design">[class^=btn-]{padding:4px} [class*="chip" i]{border-radius:9px}</style>`,
			nine(func(i int) string { return fmt.Sprintf(`<b class="btn-%d CHIP-%d">x</b>`, i, i) })),
		"tailwind escapes": page(`<style id="design">.\32 xl\:p-4{padding:1rem} .grid-cols-\[1fr\2c 2fr\]{display:grid} .w-1\/2{width:50%} .\[\&\>svg\]\:size-4>svg{width:1rem} .md\:flex{display:flex} .hover\:bg-x:hover{color:red} .\31 0{top:0} .a\.b{x:y} .p-\[3px\]{padding:3px}</style>`,
			`<div class="2xl:p-4 grid-cols-[1fr,2fr] w-1/2 [&amp;>svg]:size-4 md:flex hover:bg-x 10 a.b p-[3px]">x</div>`),
		"descendant only": page(`<style id="design">.list > span{color:red} .card .title{font-weight:600} .row>.cell+.cell{margin:0} :is(.a,.b) .c{x:y} .nav-item:not(.on){x:y}</style>`,
			`<ul class="list card row nav-item"><span class="title cell a b c on">x</span></ul>`),
		"[class]": page(`<style id="design">[ class ]{x:y}</style>`, `<b class="any">x</b>`),
		"an artboard's own style": `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title></head><body>
<section class="artboard" data-artboard="A" data-title="A · x"><style>` + nine(func(i int) string { return fmt.Sprintf(".k%d{x:y}", i) }) + `</style><div data-region="A1" data-label="M">` + nine(func(i int) string { return fmt.Sprintf(`<b class="k%d">x</b>`, i) }) + `</div></section></body></html>`,
		"unquoted id": page(`<style id=design>`+nine(func(i int) string { return fmt.Sprintf(".u%d{x:y}", i) })+`</style>`, nine(func(i int) string { return fmt.Sprintf(`<b class="u%d">x</b>`, i) })),
	} {
		if p := checkCanvas(src); strings.Contains(p, "no CSS rule") {
			t.Errorf("%s: refused: %s", name, p)
		}
		if bare, used, _, _ := canvasClasses(src, canvasBoards(src)); len(bare) > 0 || len(used) == 0 {
			t.Errorf("%s: unstyled %v of %v", name, bare, used)
		}
	}
	// the original case (CSS for a toolbar, none for the classes, no inline styles) still is
	lost := page(`<style id="design">#bar{display:flex} .sep{width:1px}</style>`, nine(func(i int) string {
		return fmt.Sprintf(`<span class="sb-c%d"><svg viewBox="0 0 24 24"></svg></span>`, i)
	}))
	if p := checkCanvas(lost); !strings.Contains(p, "9 of the 9 class names") {
		t.Errorf("lost CSS: %q", p)
	}
	// no CSS rule and no inline style at all: refused with seven classes too (or one)
	for _, n := range []int{1, 7} {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `<span class="c%d">x</span>`, i)
		}
		if p := checkCanvas(page(`<style id="design">/* .c0 {} */</style>`, b.String())); !strings.Contains(p, "no CSS rule and no inline style") {
			t.Errorf("%d classes, no CSS: %q", n, p)
		}
	}
	// what the page drops doesn't count: CSS in a <script type="text/css">, a commented-out
	// design, a [class] in a comment
	for name, head := range map[string]string{
		"script":    `<script type="text/css">` + nine(func(i int) string { return fmt.Sprintf(".sb-c%d{x:y}", i) }) + `</script>`,
		"commented": `<!-- <style id="design">` + nine(func(i int) string { return fmt.Sprintf(".sb-c%d{x:y}", i) }) + `</style> -->`,
		"comment":   `<style id="design">#bar{x:y} /* [class] .sb-c1 */</style>`,
	} {
		if p := checkCanvas(page(head, nine(func(i int) string { return fmt.Sprintf(`<span class="sb-c%d">x</span>`, i) }))); !strings.Contains(p, "class names") {
			t.Errorf("%s: CSS the page drops counted: %q", name, p)
		}
	}
	if got := cssUnescape(`\32 xl\:p-4\2c x\\\0 y`); got != "2xl:p-4,x\\�y" {
		t.Errorf("cssUnescape: %q", got)
	}
}

// The design stylesheet: id=design unquoted is it, data-id="design" isn't, and a second
// <style id="design"> is kept (after the first), never dropped; the check reads the same CSS.
func TestCanvasDesignTags(t *testing.T) {
	boards := `<section class="artboard" data-artboard="A" data-title="A · x"><div data-region="A1" data-label="M"><b class="one two">x</b></div></section>`
	for name, c := range map[string]struct{ head, first string }{
		"unquoted":  {`<style id=design>.one{color:red}</style><style>.two{x:y}</style>`, ".one{color:red}"},
		"data-id":   {`<style data-id="design">.two{x:y}</style><style id="design">.one{color:red}</style>`, ".one{color:red}"},
		"designer":  {`<style id=designer>.two{x:y}</style><style id='design'>.one{color:red}</style>`, ".one{color:red}"},
		"second":    {`<style id="design">.one{color:red}</style><style id="design">.two{x:y}</style>`, ".one{color:red}"},
		"commented": {`<!--<style id="design">.zero{}</style>--><style id="design">.one{color:red}</style><style id="design" data-x>.two{x:y}</style>`, ".one{color:red}"},
	} {
		src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title>` + c.head + `</head><body>` + boards + `</body></html>`
		design := pageDesign(expandCanvas(src))
		if !strings.HasPrefix(design, c.first) || !strings.Contains(design, ".two{x:y}") || strings.Contains(design, ".zero") {
			t.Errorf("%s: the page's design: %q", name, design)
		}
		if got := canvasPageDesign(src, canvasBoards(src)); got != design {
			t.Errorf("%s: the check reads %q, the page has %q", name, got, design)
		}
	}
}

// Saved, read back and saved again (the read-back is what an agent writes into its source):
// the design doesn't grow, big (the data-kept placeholder) or small (the whole CSS read back).
func TestCanvasDesignCycles(t *testing.T) {
	for _, big := range []bool{false, true} {
		repo := ".btn{color:red}\n"
		if big {
			repo = strings.Repeat(".btn{color:red}\n", 600)
		}
		src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">` + repo + "/* the canvas's own */\n.mine{x:y}\n" + `</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · x"><div class="btn mine" data-region="A1" data-label="M">x</div></section></body></html>`
		page := expandCanvas(src)
		size := len(pageDesign(page))
		for i := range 4 {
			back := compactCanvas(page)
			if big != strings.Contains(back, "data-kept") {
				t.Fatalf("big %v: read back %q", big, back)
			}
			kept, err := keepDesign(back, page)
			if err != nil {
				t.Fatal(err)
			}
			if p := checkCanvas(kept); p != "" {
				t.Fatalf("big %v, cycle %d: %s", big, i, p)
			}
			page = expandCanvas(kept)
			if n := len(pageDesign(page)); n != size {
				t.Fatalf("big %v, cycle %d: the design went from %d to %d bytes", big, i, size, n)
			}
		}
	}
}

// The marks drawn over a part (hover ring, the picked part, the marquee) stay see-through
// whatever the host gives --sb-accent-soft: Android gives it opaque, and a fill made of it
// hid the very part being commented on.
func TestCanvasMarksDontHideTheirPart(t *testing.T) {
	for _, sel := range []string{"#sbHover {", "#sbActive {", "#marquee {"} {
		i := strings.Index(canvasCSS, sel)
		if i < 0 {
			t.Fatalf("canvas.css has no %s rule", sel)
		}
		rule := canvasCSS[i : i+strings.Index(canvasCSS[i:], "}")]
		if strings.Contains(rule, "accent-soft") {
			t.Errorf("%s fills with --sb-accent-soft, which a host may give opaque: %s", sel, rule)
		}
	}
}

// The built page's own policy is the first thing in its head and lets only the canvas's script
// run, by the hash of its text as the page has it; a page from before it gets it on read.
func TestCanvasPagePolicy(t *testing.T) {
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title><style id="design">.c{color:red}</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · One"><p class="c" data-region="A1" data-label="Hi">Hi</p></section></body></html>`
	page := expandCanvas(src)
	if !strings.HasPrefix(page, "<!doctype html>\n<html lang=\"en\">\n<head>\n"+canvasCSPOpen) {
		t.Fatalf("the policy isn't first in the head:\n%.200s", page)
	}
	i, j := strings.LastIndex(page, "<script>"), strings.LastIndex(page, "</script>")
	sum := sha256.Sum256([]byte(page[i+len("<script>") : j]))
	if want := "script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "';"; !strings.Contains(page, want) {
		t.Errorf("the policy doesn't allow the page's script by its hash: want %s", want)
	}
	scriptSrc := regexp.MustCompile(`script-src [^;]*`).FindString(canvasCSP)
	for _, no := range []string{"'unsafe-inline'", "'unsafe-eval'", "'unsafe-hashes'", "'self'", "data:", "https:", "*"} {
		if strings.Contains(scriptSrc, no) || (no != "'unsafe-inline'" && no != "data:" && strings.Contains(canvasCSP, no)) {
			t.Errorf("the policy allows %s: %s", no, canvasCSP)
		}
	}
	if !strings.Contains(canvasCSP, "default-src 'none'") || !strings.Contains(canvasCSP, "object-src 'none'") ||
		!strings.Contains(canvasCSP, "frame-src 'none'") || !strings.Contains(canvasCSP, "base-uri 'none'") || !strings.Contains(canvasCSP, "form-action 'none'") {
		t.Errorf("policy: %s", canvasCSP)
	}
	if strings.Count(page, "<script") != 2 { // (canvas.js, and the design's inert text/css)
		t.Errorf("%d scripts", strings.Count(page, "<script"))
	}
	if CanvasPageFresh(page) != page {
		t.Error("an up-to-date page was changed")
	}
	if got := CanvasPageFresh(strings.Replace(page, canvasCSPMeta, "", 1)); got != page {
		t.Error("a page from before the policy didn't get it")
	}
	if got := CanvasPageFresh(strings.Replace(page, canvasCSP, "default-src 'none'; script-src 'sha256-old'", 1)); got != page {
		t.Error("a page with an older policy didn't get this one")
	}
	// what a stored page has before its <head> would come before the policy: it isn't served
	forged := strings.Replace(page, "<html lang=\"en\">\n", "<html lang=\"en\" onload=\"x()\">\n<script>x()</script>\n", 1)
	if got := CanvasPageFresh(forged); got != page {
		t.Errorf("a page with markup before its head: served as %.200q", got)
	}
}

// An end tag of an element a browser reads as text, inside a comment or a quoted value, is
// refused only where that element was started before (there a browser could end it early);
// elsewhere it is text like any other, as in an SVG written into a data: URL.
func TestCanvasRawTextEnds(t *testing.T) {
	for h, want := range map[string]string{
		`<img alt="" src="data:image/svg+xml;utf8,<svg><style>.a{fill:red}</style></svg>">`: "",
		`<p>x</p><!-- </style> and </title> -->`:                                            "",
		`<textarea title="</textarea>">x</textarea>`:                                        "",
		`<textarea><!--</textarea><img src="data:," onerror="x()">-->`:                      "a comment holding </textarea",
		`<xmp><a title="</xmp><img src='data:,' onerror=x()>">x</a>`:                        "an attribute value holding </xmp",
		`<STYLE><!--</Style><img src="data:," onerror="x()">-->`:                            "a comment holding </style",
	} {
		if got := canvasActive(h); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", h, got, want)
		}
	}
}
