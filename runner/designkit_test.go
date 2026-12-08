package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// design_kit (designkit.ts), run by Node on a small repository: the survey finds the styling,
// tokens, logo and icon set; the build puts the app's stylesheets, fonts, logo and icons into a
// canvas source (lucide-react's and tabler's file shapes are copied from their published
// packages, 0.460.0 and 3.20.0).
func TestDesignKit(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	work := t.TempDir()
	repo := filepath.Join(work, "shop")
	files := map[string]string{
		"package.json": `{"dependencies":{"react":"19.0.0","next":"15.0.0","lucide-react":"0.460.0","@tabler/icons":"3.20.0","@mdi/js":"7.4.47","@fontsource-variable/inter":"5.0.0"}}`,
		"src/app/layout.tsx": `import { Lexend } from "next/font/google";
import localFont from "next/font/local";
const lexend = Lexend({ subsets: ["latin"], variable: "--font-lexend" });
const brand = localFont({ src: "../fonts/Brand.woff2", variable: "--font-brand" });`,
		"src/fonts/Brand.woff2": "wOF2brand",
		"node_modules/@mdi/js/mdi.js": `export var mdiAccount = "M12,4A4,4 0 0,1 16,8Z";
export var mdiAccountBox = "M6,17C6,15Z";`,
		"src/styles/app.css": `@import "./tokens.css";
.btn { background: var(--color-brand); border-radius: var(--radius-lg); font-family: "Inter Variable", sans-serif; }`,
		"src/styles/tokens.css":          `:root { --color-brand: #0fa489; --radius-lg: 12px; --font-sans: "Inter Variable", sans-serif; }`,
		"legacy/old.css":                 `:root { --old-noise: #123456; } .legacy-rule { color: red }`,
		"public/brand/logo.svg":          `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10"/></svg>`,
		"public/logos/customer-logo.svg": `<svg xmlns="http://www.w3.org/2000/svg"/>`,
		"src/components/Header.tsx":      `export const Header = () => <header className="btn" />;`,
		"src/components/Icon.tsx":        `export const Icon = () => <svg />;`,
		".scratch/cv/A.html":             `<!doctype html><html><head><title>Two parts</title></head><body><section class="artboard" data-artboard="A"><p class="btn">One</p></section></body></html>`,
		".scratch/cv/B.html":             `<section class="artboard" data-artboard="B"><img data-asset="public/brand/logo.svg" alt="x"></section>`,
		".scratch/cv/C.html":             `<section class="artboard" data-artboard="C"><section data-region="C1"><p>Open</p></section><!-- </section> -->`,
		"../tw/package.json":             `{"devDependencies":{"tailwindcss":"4.0.0"}}`,
		"../tw/src/app.css":              `@import "tailwindcss";`,
		"../tw/.scratch/c.html":          `<section class="artboard" data-artboard="A"></section>`,
		"../plain/package.json":          `{"dependencies":{"@heroicons/react":"2.0.0"}}`,
		"../plain/src/styles/site.css":   `@import url("https://fonts.googleapis.com/css2?family=Inter"); @import "./parts.css"; /* fonts come in via @import in index.html */ .hero { background: url(https://cdn.example.com/a.png) } .pic { background-image: image-set("https://cdn.example.com/a.png" 1x) } .card { color: red }`,
		"../plain/src/styles/theme.css":  "/*! Theme v1 | MIT */\n@import url(\"https://fonts.googleapis.com/css2?family=Inter\");\n.u::after { content: \"/*\" } .after-string { color: teal }",
		"../plain/src/styles/mixins.css": `@import "./extra.css"; .m { @apply flex; }`,
		"../plain/src/styles/extra.css":  `.extra { color: green }`,
		"../plain/src/styles/parts.css":  `.part { color: blue }`,
		".scratch/plain.html":            `<section class="artboard" data-artboard="A" data-title="A · x"><div class="card" data-region="A1" data-label="Head"><img data-asset="/etc/hostname" alt=""></div></section>`,
		".scratch/gt.html":               `<section class="artboard" data-artboard="A" data-title="A · x"><div data-region="A1" data-label="Head"><i class="[&>svg]:size-4" data-icon="arrow-right"></i></div></section>`,
		"node_modules/@fontsource-variable/inter/index.css": `@font-face { font-family: 'Inter Variable'; font-weight: 100 900; src: url(./files/inter-latin-wght-normal.woff2) format('woff2-variations'); unicode-range: U+0000-00FF, U+0131; }
@font-face { font-family: 'Inter Variable'; src: url(./files/inter-greek-wght-normal.woff2) format('woff2-variations'); unicode-range: U+0370-03FF; }`,
		"node_modules/@fontsource-variable/inter/files/inter-latin-wght-normal.woff2": "wOF2fake",
		"node_modules/lucide-react/dist/esm/icons/arrow-right.js": `import createLucideIcon from '../createLucideIcon.js';

const ArrowRight = createLucideIcon("ArrowRight", [
  ["path", { d: "M5 12h14", key: "1ays0h" }],
  ["path", { d: "m12 5 7 7-7 7", key: "xquz4c" }]
]);

export { ArrowRight as default };`,
		"node_modules/@tabler/icons/icons/outline/bell.svg": `<!-- tabler -->
<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" class="icon icon-tabler"><path d="M10 5a2 2 0 1 1 4 0" /></svg>`,
		".scratch/canvas.html": `<!doctype html><html><head><title>Shop</title></head><body>
<section class="artboard" data-artboard="A" data-title="A · Home"><div data-region="A1" data-label="Header">
<img data-asset="public/brand/logo.svg" alt="Shop"> <i data-icon="ArrowRight" class="size-4"></i> <i data-icon="tabler:bell"></i> <i data-icon="mdi:account"></i> <i data-icon="no-such-icon"></i>
</div></section></body></html>`,
	}
	for name, body := range files {
		dir := work
		if !strings.HasPrefix(name, ".scratch/") {
			dir = repo
		}
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(work, ".scratch", "canvas.html")
	_ = os.Symlink("/etc", filepath.Join(work, ".scratch", "etc"))
	// a repository linked into the workspace: its files are the workspace's
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "package.json"), []byte(`{}`), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "c.html"), []byte(`<section class="artboard" data-artboard="A"><p>x</p></section>`), 0o644)
	_ = os.Symlink(outside, filepath.Join(work, "linked"))
	// links that aren't a repository: a folder such as /etc, a file
	_ = os.Symlink("/etc", filepath.Join(work, "etclink"))
	_ = os.Symlink("/etc/hostname", filepath.Join(work, "top.html"))
	big := `<section class="artboard" data-artboard="A"><p>` + strings.Repeat("Lots of markup. ", 120000) + `</p></section>`
	_ = os.WriteFile(filepath.Join(work, ".scratch", "big.html"), []byte(big), 0o644)
	script := `
import { designKit } from "./designkit.ts";
const out = {};
out.survey = await designKit({ repo: "shop" });
out.build = await designKit({ repo: "shop", html: ` + "`" + src + "`" + ` });
out.outside = await designKit({ repo: "shop", html: "/etc/passwd" });
out.norepo = await designKit({ repo: "nope" });
out.built = await designKit({ repo: "shop", html: ` + "`" + src + "`" + `.replace(/\.html$/, ".built.html") });
out.tw = await designKit({ repo: "tw", html: "tw/.scratch/c.html" });
out.folder = await designKit({ repo: "/work/shop", html: "/work/.scratch/cv" });
out.plainSurvey = await designKit({ repo: "plain" });
out.plain = await designKit({ repo: "plain", html: "/work/.scratch/plain.html" });
out.gt = await designKit({ repo: "shop", html: "/work/.scratch/gt.html" });
out.link = await designKit({ repo: "shop", html: "/work/.scratch/etc/hostname" });
out.big = await designKit({ repo: "plain", html: "/work/.scratch/big.html" });
out.linked = await designKit({ repo: "linked", html: "/work/linked/c.html" });
out.etclink = await designKit({ repo: "shop", html: "/work/etclink/hostname" });
out.top = await designKit({ repo: "shop", html: "/work/top.html" });
out.nodir = await designKit({ repo: "shop", html: "/work/.scratch/nope/c.html" });
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "SB_GOOGLE_FONTS=http://127.0.0.1:1") // (no network)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	var out map[string]struct {
		Text    string `json:"text"`
		IsError bool   `json:"isError"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	sv := out["survey"].Text
	for _, want := range []string{"react", "--color-brand: #0fa489", "--radius-lg: 12px", "public/brand/logo.svg", "lucide-react", "@fontsource-variable/inter", "src/components/Header.tsx"} {
		if !strings.Contains(sv, want) {
			t.Errorf("survey doesn't mention %q:\n%s", want, sv)
		}
	}
	for _, bad := range []string{"--old-noise", "customer-logo"} {
		if strings.Contains(sv, bad) {
			t.Errorf("survey mentions %q:\n%s", bad, sv)
		}
	}
	bd := out["build"]
	if bd.IsError || !strings.Contains(bd.Text, "icons NOT found: no-such-icon") || !strings.Contains(bd.Text, "Inter Variable") || !strings.Contains(bd.Text, "fonts NOT found: Lexend") {
		t.Errorf("build: %+v", bd)
	}
	if s, _ := os.ReadFile(src); strings.Contains(string(s), "<style") {
		t.Error("the source was overwritten: the build goes to a copy")
	}
	page, _ := os.ReadFile(strings.TrimSuffix(src, ".html") + ".built.html")
	p := string(page)
	for _, want := range []string{
		`<meta name="switchboard-canvas"`, `<style id="design">`, "--color-brand: #0fa489", ".btn {",
		"data:font/woff2;base64,", `src="data:image/svg+xml;base64,`, `d="M5 12h14"`, `class="size-4"`, `d="M10 5a2 2 0 1 1 4 0"`, `data-icon="no-such-icon"`,
		`d="M12,4A4,4 0 0,1 16,8Z"`, `--font-brand: "brand"`, `--font-lexend: "Lexend"`, "d09GMmJyYW5k", // (Brand.woff2)
	} {
		if !strings.Contains(p, want) {
			t.Errorf("built source lacks %q", want)
		}
	}
	for _, bad := range []string{"inter-greek", ".legacy-rule", "data-asset=", "icon-tabler", "<!-- tabler"} {
		if strings.Contains(p, bad) {
			t.Errorf("built source has %q", bad)
		}
	}
	if n := strings.Count(p, `<style id="design">`); n != 1 {
		t.Errorf("%d design stylesheets", n)
	}
	if !strings.Contains(sv, "src/components/Icon.tsx") {
		t.Errorf("survey doesn't point at the app's own icons:\n%s", sv)
	}
	if !out["outside"].IsError || !out["norepo"].IsError || !out["built"].IsError {
		t.Errorf("refusals: %+v %+v %+v", out["outside"], out["norepo"], out["built"])
	}
	// a folder of artboard files is joined: one head, its title, both artboards, the design CSS
	if f := out["folder"]; f.IsError || !strings.Contains(f.Text, "cv.built.html") {
		t.Errorf("folder: %+v", f)
	}
	joined, _ := os.ReadFile(filepath.Join(work, ".scratch", "cv.built.html"))
	for _, want := range []string{"<title>Two parts</title>", `data-artboard="A"`, `data-artboard="B"`, ".btn {", `src="data:image/svg+xml;base64,`} {
		if !strings.Contains(string(joined), want) {
			t.Errorf("joined folder lacks %q", want)
		}
	}
	// C.html left its artboard open: closed at its end, and the build says so
	if c := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(joined), ""); strings.Count(c, "<section") != strings.Count(c, "</section>") || !strings.Contains(out["folder"].Text, "C.html left a <section> open") {
		t.Errorf("an unclosed artboard: %s", out["folder"].Text)
	}
	if strings.Count(string(joined), "<head>") != 1 || strings.Count(string(joined), "<body") != 1 {
		t.Error("the folder's files kept their own documents")
	}
	// Tailwind that can't compile is an error, not a canvas without its CSS
	if tw := out["tw"]; !tw.IsError || !strings.Contains(tw.Text, "install its dependencies") {
		t.Errorf("tailwind without node_modules: %+v", tw)
	}
	// icons it can't put in by name aren't promised
	if ps := out["plainSurvey"].Text; !strings.Contains(ps, "can't put in by name") || strings.Contains(ps, "<i data-icon") {
		t.Errorf("heroicons survey: %s", ps)
	}
	// no Tailwind: the app's CSS with its local @import put in, nothing remote; an image outside
	// the workspace isn't read; a source of only artboards still builds as a canvas
	plain, _ := os.ReadFile(filepath.Join(work, ".scratch", "plain.built.html"))
	for _, want := range []string{".part { color: blue }", ".card { color: red }", `<meta name="switchboard-canvas" content="1">`, `data-asset="/etc/hostname"`} {
		if !strings.Contains(string(plain), want) {
			t.Errorf("plain build lacks %q", want)
		}
	}
	if !strings.Contains(string(plain), ".extra { color: green }") {
		t.Error("a stylesheet imported by one left out (@apply) was dropped too")
	}
	for _, want := range []string{"/*! Theme v1 | MIT */", `content: "/*"`, ".after-string { color: teal }"} {
		if !strings.Contains(string(plain), want) {
			t.Errorf("plain build lacks %q", want)
		}
	}
	for _, k := range []string{"etclink", "top"} {
		if r := out[k]; !r.IsError || !strings.Contains(r.Text, "must be a file under") {
			t.Errorf("%s: %+v", k, r)
		}
	}
	if _, err := os.Stat("/etc/hostname.built.html"); err == nil {
		t.Error("a built copy was written through a link out")
	}
	if l := out["linked"]; l.IsError {
		t.Errorf("a source in a linked repository: %+v", l)
	}
	if n := out["nodir"]; !n.IsError || !strings.Contains(n.Text, "write the canvas source there first") {
		t.Errorf("a missing folder: %+v", n)
	}
	if strings.Count(string(plain), ".part { color: blue }") != 1 {
		t.Error("an imported stylesheet went in twice")
	}
	if strings.Contains(string(plain), "@import") || strings.Contains(string(plain), "https://") {
		t.Errorf("plain build loads from the network: %s", plain)
	}
	if p := out["plain"].Text; !strings.Contains(p, "left out of the CSS") || !strings.Contains(p, "images NOT found: /etc/hostname") {
		t.Errorf("plain notes: %s", p)
	}
	// a > in a quoted class doesn't hide the icon
	if gt, _ := os.ReadFile(filepath.Join(work, ".scratch", "gt.built.html")); !strings.Contains(string(gt), "<svg") {
		t.Errorf("icon with a > in its class: %s", gt)
	}
	// a source through a link out of the workspace is refused
	if l := out["link"]; !l.IsError || !strings.Contains(l.Text, "must be a file under") {
		t.Errorf("a link out: %+v", l)
	}
	// over the size a canvas is saved at: an error with what it's made of
	if bg := out["big"]; !bg.IsError || !strings.Contains(bg.Text, "markup") {
		t.Errorf("too big: %+v", bg)
	}
}

// Tailwind runs in a child that can't hold the call: a config that leaves a process behind
// holding the output pipe answers when the compiler exits, and one that never finishes is
// stopped at the timeout (with everything it started).
func TestDesignKitCompileBounded(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	work := t.TempDir()
	mk := func(repo, body string) {
		for name, s := range map[string]string{
			"package.json": `{"devDependencies":{"tailwindcss":"4.0.0","@tailwindcss/node":"4.0.0"}}`,
			"src/app.css":  `@import "tailwindcss";`,
			"node_modules/@tailwindcss/node/package.json": `{"name":"@tailwindcss/node","main":"index.mjs"}`,
			"node_modules/@tailwindcss/node/index.mjs":    body,
		} {
			p := filepath.Join(work, repo, name)
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			_ = os.WriteFile(p, []byte(s), 0o644)
		}
	}
	// (a grandchild that keeps stdout open for 60 s)
	mk("lingers", `import { spawn } from "node:child_process";
spawn("sleep", ["60"], { stdio: ["ignore", "inherit", "inherit"] });
export async function compile() { return { build: () => ".ok { color: red }" }; }`)
	mk("hangs", `export async function compile() { return new Promise(() => { setInterval(() => {}, 1000); }); }`)
	_ = os.MkdirAll(filepath.Join(work, ".scratch"), 0o755)
	_ = os.WriteFile(filepath.Join(work, ".scratch", "c.html"), []byte(`<section class="artboard" data-artboard="A"><p class="ok">x</p></section>`), 0o644)
	script := `
import { designKit } from "./designkit.ts";
const t0 = Date.now();
const lingers = await designKit({ repo: "lingers", html: "/work/.scratch/c.html" });
const t1 = Date.now();
const hangs = await designKit({ repo: "hangs", html: "/work/.scratch/c.html" });
console.log(JSON.stringify({ lingers, hangs, a: t1 - t0, b: Date.now() - t1 }));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "SB_GOOGLE_FONTS=http://127.0.0.1:1", "SB_COMPILE_TIMEOUT=3000")
	done := make(chan struct{})
	var b []byte
	go func() { b, err = cmd.Output(); close(done) }()
	select {
	case <-done:
	case <-time.After(40 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("design_kit held the call past its timeout")
	}
	if err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	var out struct {
		Lingers, Hangs struct {
			Text    string `json:"text"`
			IsError bool   `json:"isError"`
		}
		A, B int
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	if out.Lingers.IsError || out.A > 10000 {
		t.Errorf("a compile that left a process behind: %d ms %+v", out.A, out.Lingers)
	}
	if built, _ := os.ReadFile(filepath.Join(work, ".scratch", "c.built.html")); !strings.Contains(string(built), ".ok { color: red }") {
		t.Errorf("its CSS: %s", built)
	}
	if !out.Hangs.IsError || !strings.Contains(out.Hangs.Text, "ran over 3 s") || out.B > 10000 {
		t.Errorf("a compile that never ends: %d ms %+v", out.B, out.Hangs)
	}
}

// The source's own CSS and the app's stylesheets: which sheets are the app's (decided per sheet,
// never a server's own pages, the docs' or tests'), a native app said so, every folder file's
// <style id="design"> kept, a read-back's placeholder or whole built CSS not stacked build after
// build, and the own CSS offline with its fonts embedded.
func TestDesignKitOwnCSS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	work := t.TempDir()
	files := map[string]string{
		// a static site: index.html and a root stylesheet
		"site/index.html": `<link rel="stylesheet" href="style.css">`,
		"site/style.css":  `:root { --site-ink: #112233; } .hero { color: var(--site-ink) }`,
		// Django: an app's static/ folder; its tests' and docs' sheets aren't the app's
		"dj/manage.py":                    ``,
		"dj/shop/static/shop/site.css":    `:root { --dj-brand: #aa0000; } .dj-card { color: red }`,
		"dj/shop/tests/fixtures/x.css":    `.dj-fixture { color: blue }`,
		"dj/docs/theme.css":               `.dj-docs { color: blue }`,
		"dj/shop/static/shop/vendor.scss": `$x: 1px; .dj-scss { width: $x }`,
		"dj/shop/static/shop/mixins.css":  `.dj-mix { @apply flex; }`,
		"aspnet/Web.csproj":               `<Project/>`,
		"aspnet/wwwroot/css/site.css":     `.asp-nav { color: navy }`,
		"goweb/go.mod":                    `module goweb`,
		"goweb/web/static/app.css":        `.go-app { color: green }`,
		"goweb/internal/server/admin.css": `.go-admin { color: red }`,
		"goweb/cmd/tool/page.css":         `.go-cmd { color: red }`,
		"mono/package.json":               `{}`,
		"mono/apps/web/package.json":      `{"dependencies":{"react":"19.0.0"}}`,
		"mono/apps/web/src/app.css":       `.mono-app { color: teal }`,
		"mono/apps/web/e2e/e2e.css":       `.mono-e2e { color: red }`,
		"mono/legacy/old.css":             `.mono-legacy { color: red }`,
		// this repository's shape: a Qt app whose only sheets are the server's own pages
		"qt/go.mod":                         `module qt`,
		"qt/clients/desktop/qml/Main.qml":   `import QtQuick`,
		"qt/internal/core/pages/canvas.css": `#bar { display: flex } .sep { width: 1px }`,
		"qt/internal/core/pages/plan.css":   `.plan { color: red }`,
		"qt/tools/package.json":             `{"devDependencies":{"prettier":"3.0.0"}}`,
		"qt/docs/site/extra.css":            `.qt-docs { color: red }`,
		"qt/fonts/Own.woff2":                "wOF2own",
		// nothing to tell it by
		"bare/README.md": `# bare`,
		// Tailwind v4 (a stand-in compiler that answers with the class names it was given)
		"tw/package.json": `{"devDependencies":{"tailwindcss":"4.0.0","@tailwindcss/node":"4.0.0"}}`,
		"tw/src/app.css":  `@import "tailwindcss";`,
		"tw/node_modules/@tailwindcss/node/package.json": `{"name":"@tailwindcss/node","main":"index.mjs"}`,
		"tw/node_modules/@tailwindcss/node/index.mjs":    `export async function compile() { return { build: (c) => ".tw-cands { content: " + JSON.stringify(c.join(" ")) + " }" }; }`,
		// a folder source: two files with their own CSS (and one repeating A's), a font of the
		// repository, a family it hasn't, a remote @import and image
		".scratch/canvas/A.html": `<!doctype html><html><head><title>Qt app</title><style id="design">
@font-face { font-family: "Own"; src: url(fonts/Own.woff2) format("woff2"); }
@import url("https://fonts.googleapis.com/css2?family=Ghostface");
.hdr { display: flex; font-family: "Own", sans-serif; } .hdr svg { width: 16px; height: 16px }
</style></head><body><section class="artboard" data-artboard="A" data-title="A · Header"><div class="hdr" data-region="A1" data-label="Header"><svg viewBox="0 0 24 24"><path d="M1 1h2"/></svg>Title</div></section></body></html>`,
		".scratch/canvas/B.html": `<style id=design>.side { width: 240px; font-family: "Ghostface", serif; background: url(https://cdn.example.com/b.png) }</style>
<style data-id="design">.not-design { color: red }</style>
<section class="artboard" data-artboard="B" data-title="B · Side"><nav class="side" data-region="B1" data-label="Side">Nav</nav></section>`,
		".scratch/canvas/C.html": `<style id="design">.side { width: 240px; font-family: "Ghostface", serif; background: url(https://cdn.example.com/b.png) }</style>
<section class="artboard" data-artboard="C" data-title="C · More"><p class="side" data-region="C1" data-label="More">More</p></section>`,
		".scratch/tw.html": `<style id="design">[class="from-css"] { color: red } .x::after { content: 'class="also-css"' }</style>
<section class="artboard" data-artboard="A" data-title="A · x"><p class="from-markup" data-region="A1" data-label="P">x</p></section>`,
		".scratch/plain.html": `<section class="artboard" data-artboard="A" data-title="A · x"><p class="hero" data-region="A1" data-label="P">x</p></section>`,
		// one file: a commented-out design (none, as the server reads it), then two live ones
		".scratch/multi.html": `<!doctype html><html><head><title>M</title>
<!-- <style id="design">.old { color: red }</style> -->
<style id="design">.live-one { color: blue }</style>
</head><body><style id=design>.live-two { color: green }</style>
<section class="artboard" data-artboard="A" data-title="A · x"><p class="live-one live-two" data-region="A1" data-label="P">x</p></section></body></html>`,
	}
	for name, body := range files {
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.MkdirAll(filepath.Join(work, "qt", "ios", "App.xcodeproj"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "qt", "ios", "App.xcodeproj", "project.pbxproj"), nil, 0o644)
	// the read-back cycles: the built copy read back as a saved canvas gives it (whole when small,
	// the data-kept placeholder when big) and written into the source, built again, four times
	script := `
import fs from "node:fs";
import { designKit } from "./designkit.ts";
const W = process.env.SB_WORK_DIR, out = {};
for (const r of ["site", "dj", "aspnet", "goweb", "mono", "qt", "bare"]) out["survey_" + r] = await designKit({ repo: r });
for (const r of ["site", "dj", "aspnet", "goweb", "mono", "qt", "bare"]) {
  out["build_" + r] = await designKit({ repo: r, html: "/work/.scratch/plain.html" });
  out["css_" + r] = { text: fs.readFileSync(W + "/.scratch/plain.built.html", "utf8"), isError: false };
}
out.folder = await designKit({ repo: "qt", html: "/work/.scratch/canvas" });
out.tw = await designKit({ repo: "tw", html: "/work/.scratch/tw.html" });
out.multi = await designKit({ repo: "qt", html: "/work/.scratch/multi.html" });
const design = (h) => h.match(/<style id="design">([\s\S]*?)<\/style>/)[1];
const boards = (h) => h.slice(h.indexOf("<section"), h.lastIndexOf("</section>") + 10);
for (const big of [false, true]) {
  const sizes = [];
  let built = fs.readFileSync(W + "/.scratch/canvas.built.html", "utf8");
  for (let i = 0; i < 4; i++) {
    const d = design(built);
    const tag = big ? '<style id="design" data-kept>/* The design\'s CSS (' + (d.length >> 10) + ' KB) is kept as it is: leave this tag unchanged, or replace it whole (design_kit does). */</style>' : '<style id="design">' + d + '</style>';
    fs.writeFileSync(W + "/.scratch/back.html", '<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title>' + tag + '</head><body>' + boards(built) + '</body></html>');
    const r = await designKit({ repo: "qt", html: "/work/.scratch/back.html" });
    if (i === 0) out["back_" + big] = r;
    built = fs.readFileSync(W + "/.scratch/back.built.html", "utf8");
    sizes.push(built.length);
  }
  out["sizes_" + big] = { text: sizes.join(","), isError: false };
  out["last_" + big] = { text: built, isError: false };
}
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "SB_GOOGLE_FONTS=http://127.0.0.1:1")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	var out map[string]struct {
		Text    string `json:"text"`
		IsError bool   `json:"isError"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	// which sheets are the app's: the survey lists, the tokens read and the build takes the same
	for repo, c := range map[string]struct{ in, out []string }{
		"site":   {[]string{"style.css", "--site-ink: #112233", ".hero {"}, nil},
		"dj":     {[]string{"shop/static/shop/site.css", "--dj-brand: #aa0000", ".dj-card {"}, []string{"fixture", "dj-docs", "vendor.scss", "dj-scss", "mixins.css", "dj-mix"}},
		"aspnet": {[]string{"wwwroot/css/site.css", ".asp-nav {"}, nil},
		"goweb":  {[]string{"web/static/app.css", ".go-app {"}, []string{"admin.css", "go-admin", "page.css", "go-cmd"}},
		"mono":   {[]string{"apps/web/src/app.css", ".mono-app {"}, []string{"e2e", "mono-legacy"}},
		"qt":     {nil, []string{"canvas.css", "plan.css", "#bar", ".plan", "qt-docs"}},
		"bare":   {nil, nil},
	} {
		sv, built := out["survey_"+repo].Text, out["css_"+repo].Text
		for _, w := range c.in {
			if !strings.Contains(sv+built, w) {
				t.Errorf("%s: %q isn't in the survey or the build:\n%s\n%s", repo, w, sv, built)
			}
		}
		for _, w := range c.out {
			if strings.Contains(sv, w) || strings.Contains(built, w) {
				t.Errorf("%s: %q is in the survey or the build:\n%s\n%s", repo, w, sv, built)
			}
		}
		if (c.in == nil) != strings.Contains(sv, "no app stylesheets") {
			t.Errorf("%s: survey: %s", repo, sv)
		}
	}
	if sv := out["survey_qt"].Text; !strings.Contains(sv, "Qt (QML)") || !strings.Contains(sv, "iOS/macOS (Xcode)") || !strings.Contains(sv, `<style id="design">`) {
		t.Errorf("a native app isn't said so: %s", sv)
	}
	if sv := out["survey_bare"].Text; !strings.Contains(sv, "no app stylesheets found") || strings.Contains(sv, "Qt") {
		t.Errorf("nothing to tell it by: %s", sv)
	}
	if bq := out["build_qt"].Text; !strings.Contains(bq, "no app stylesheets") || !strings.Contains(bq, "comes out unstyled") {
		t.Errorf("a Qt app's build without its own CSS: %s", bq)
	}
	// the folder: every file's design CSS, once, in order, offline, its font embedded
	f := out["folder"]
	joined, _ := os.ReadFile(filepath.Join(work, ".scratch", "canvas.built.html"))
	j := string(joined)
	if f.IsError || !strings.Contains(f.Text, "no app stylesheets") || !strings.Contains(f.Text, "your CSS in <style id=\"design\"> kept") {
		t.Errorf("folder: %+v", f)
	}
	if strings.Count(j, `<style id="design">`) != 1 || strings.Count(j, ".side {") != 1 || strings.Count(j, ".hdr {") != 1 || strings.Index(j, ".hdr {") > strings.Index(j, ".side {") {
		t.Errorf("the folder's design CSS: %s", j)
	}
	if strings.Contains(j, "#bar") || strings.Contains(j, "https://") || strings.Contains(j, "@import") || !strings.Contains(j, ".not-design { color: red }") {
		t.Errorf("the folder's build: %s", j)
	}
	if !strings.Contains(j, "d09GMm93bg") || !strings.Contains(f.Text, "fonts embedded: Own") || !strings.Contains(f.Text, "fonts NOT found: Ghostface") || !strings.Contains(f.Text, "left out of the CSS") {
		t.Errorf("the own CSS's fonts and network: %s\n%s", f.Text, j)
	}
	// one file's design tags: the live ones merged into one, where the first was; the commented-out
	// one stays a comment
	multi, _ := os.ReadFile(filepath.Join(work, ".scratch", "multi.built.html"))
	live := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(multi), "")
	if out["multi"].IsError || strings.Count(live, "<style id=") != 1 || strings.Count(live, ".live-one { color: blue }") != 1 || strings.Count(live, ".live-two { color: green }") != 1 ||
		strings.Contains(live, ".old") || strings.Index(live, "<style id=") > strings.Index(live, "</head>") {
		t.Errorf("a source's design tags: %+v\n%s", out["multi"], multi)
	}
	// Tailwind reads the markup, not the CSS's own text
	tw, _ := os.ReadFile(filepath.Join(work, ".scratch", "tw.built.html"))
	if out["tw"].IsError || !strings.Contains(string(tw), "from-markup") || strings.Contains(string(tw), `content: "from-css`) || strings.Contains(string(tw), "also-css artboard") {
		t.Errorf("tailwind's class names: %+v %s", out["tw"], tw)
	}
	if m := regexp.MustCompile(`\.tw-cands \{ content: "([^"]*)"`).FindStringSubmatch(string(tw)); m == nil || strings.Contains(m[1], "css") {
		t.Errorf("tailwind was given: %v", m)
	}
	// read back and built again: the same size every time; the small read-back keeps the own
	// CSS once, the placeholder is said and never built in
	for _, big := range []string{"false", "true"} {
		sizes := strings.Split(out["sizes_"+big].Text, ",")
		for _, s := range sizes[1:] {
			if s != sizes[0] {
				t.Errorf("big %s: the built copy grows: %v", big, sizes)
			}
		}
		last := out["last_"+big].Text
		if strings.Contains(last, "is kept as it is") || strings.Count(last, "the canvas's own") > 1 || strings.Count(last, `<style id="design"`) != 1 {
			t.Errorf("big %s: stacked: %s", big, last)
		}
	}
	if last := out["last_false"].Text; strings.Count(last, ".hdr {") != 1 || strings.Count(last, ".side {") != 1 {
		t.Errorf("a small read-back lost or doubled the own CSS: %s", last)
	}
	if bk := out["back_true"].Text; !strings.Contains(bk, "data-kept> is the saved canvas's placeholder") {
		t.Errorf("the placeholder isn't said: %s", bk)
	}
}
