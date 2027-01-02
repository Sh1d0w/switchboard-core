package core

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A design canvas an agent writes is only its designs: artboards (sections with numbered
// regions) and the app's own CSS. Switchboard builds the page around them (canvasShell):
// the pan-and-zoom chrome, the feedback bridge the apps talk to, the fallback panel and the
// self-check, the same on every canvas. An agent once had to copy a 400-line template and
// keep it intact; a small model drew placeholders instead of designs.

//go:embed pages/canvas.css
var canvasCSS string

//go:embed pages/canvas.js
var canvasJS string

//go:embed pages/canvas-bar.html
var canvasBar string

// The page's own content security policy, the first thing in its head: only the canvas's
// script runs (allowed by the hash of its text exactly as the page has it: the line break
// after <script> is its first character), so whatever the check missed in an artboard (an
// on…= handler, a javascript: link) is inert. Styles inline; images, fonts and media as
// data: URLs only (design_kit embeds them); no frames, plugins, forms, base or network.
// The apps' sandboxes add policies of their own: a page meets all of them.
const (
	canvasCSPOpen    = `<meta http-equiv="Content-Security-Policy" content="`
	canvasPagePrefix = "<!doctype html>\n<html lang=\"en\">\n<head>\n" // (what a built page starts with, the policy next)
)

var (
	canvasScriptText = "\n" + canvasJS
	canvasCSP        = func() string {
		h := sha256.Sum256([]byte(canvasScriptText))
		return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(h[:]) + "'; style-src 'unsafe-inline'; " +
			"img-src data:; font-src data:; media-src data:; connect-src 'none'; object-src 'none'; frame-src 'none'; " +
			"child-src 'none'; worker-src 'none'; manifest-src 'none'; base-uri 'none'; form-action 'none'"
	}()
	canvasCSPMeta = canvasCSPOpen + canvasCSP + "\">\n"
)

const (
	canvasMeta       = `<meta name="switchboard-canvas"`
	canvasBoardsOpen = "<!--sb-artboards-->"
	canvasBoardsEnd  = "<!--/sb-artboards-->"
	canvasMaxBytes   = 2 << 20
)

// isCanvasSource: an html artifact's content is a canvas as an agent writes it.
func isCanvasSource(content string) bool {
	return strings.Contains(content, canvasMeta) && !strings.Contains(content, canvasBoardsOpen)
}

// tagAttrs: a tag's attributes, a quoted value whole (Tailwind's class="[&>svg]:size-4" has a >)
const tagAttrs = `(?:"[^"]*"|'[^']*'|[^>"'])*`

var (
	canvasTitleRe = lazyRegexp(`(?is)<title>(.*?)</title>`)
	// (id="design", 'design' or unquoted: never data-id="design" or id=designer)
	canvasDesignRe = lazyRegexp(`(?is)<style\b` + tagAttrs + `\sid\s*=\s*(?:"design"|'design'|design)(?:[\s/]` + tagAttrs + `)?>(.*?)</style>`)
	// (any name, @click and x-on:click.prevent too, so every attribute takes its own value)
	canvasAttrRe    = lazyRegexp(`(?:^|\s)([^\s"'>=/]+)\s*=\s*("([^"]*)"|'([^']*)'|([^\s"'>]+))`)
	canvasTagRe     = lazyRegexp(`(?i)<([a-z][\w-]*)\b(` + tagAttrs + `)>`)
	canvasSectionRe = lazyRegexp(`(?i)<(/?)section\b(` + tagAttrs + `)>`)
	canvasStyleRe   = lazyRegexp(`(?is)<style\b` + tagAttrs + `>(.*?)</style>`)
	canvasRemoteRe  = lazyRegexp(`(?i)^\s*(https?:)?//`)
	canvasCSSNetRe  = lazyRegexp(`(?i)url\(\s*["']?\s*(https?:)?//[^)]*\)|image-set\([^)]*?["']\s*(https?:)?//[^)]*\)|(?:^|[;{}])\s*@import\b[^;{}]*;?`)
	// a comment, or a string kept whole (content: "/*" is no comment): cssNoComments
	cssCommentRe  = lazyRegexp(`"(?:[^"\\\n]|\\(?s:.))*"|'(?:[^'\\\n]|\\(?s:.))*'|(?s:/\*.*?\*/)`)
	canvasLoremRe = lazyRegexp(`(?i)\blorem ipsum\b`)
	canvasBoardRe = lazyRegexp(`^[A-Z]$`)
	canvasRegIDRe = lazyRegexp(`^[A-Z][0-9]{1,3}$`)
	canvasClassRe = lazyRegexp(`(?i)(^|\s)artboard(\s|$)`)
)

// tagAttr: the value of a tag's attribute (attrs as canvasTagRe captured them), unescaped;
// ok false when it has none.
func tagAttr(attrs, name string) (string, bool) {
	for _, m := range canvasAttrRe.FindAllStringSubmatch(attrs, -1) {
		if strings.EqualFold(m[1], name) {
			return html.UnescapeString(m[3] + m[4] + m[5]), true
		}
	}
	return "", false
}

// maskComments: src with each HTML comment blanked out, at the same length (offsets stay those
// of src): a commented-out artboard or </section> is no tag. The comments are the browser's
// (htmlScan): "<!-->" and "<!--->" end at once, "--!>" ends one too.
func maskComments(src string) string {
	_, comments, _ := htmlScan(src)
	if len(comments) == 0 {
		return src
	}
	b := []byte(src)
	for _, c := range comments {
		for i := c[0]; i < c[1]; i++ {
			b[i] = ' '
		}
	}
	return string(b)
}

// cssNoComments: CSS without its comments (strings kept)
func cssNoComments(css string) string {
	return cssCommentRe.ReplaceAllStringFunc(css, func(m string) string {
		if strings.HasPrefix(m, "/*") {
			return ""
		}
		return m
	})
}

// hrefLoads: tags whose href loads what it names (an <a>'s is only a link)
var hrefLoads = map[string]bool{"link": true, "image": true, "use": true, "feimage": true}

// canvasNetUse is the first thing in the source that would load from the network ("" when
// nothing does): a tag's src, srcset, poster, an <object>'s data, a form's action, the href of a
// <link> or an SVG <image> or <use> (an <a>'s href is only a link), a remote url() or
// image-set() or an @import in the CSS (a <style> or a style=""), comments left out.
func canvasNetUse(src string) string {
	tags, _, _ := htmlScan(src)
	loads := map[string]bool{"src": true, "srcset": true, "poster": true, "data": true, "action": true, "href": true, "xlink:href": true, "style": true, "ping": true}
	for _, t := range tags {
		tag := t.name
		for _, at := range t.attrs {
			a, v := at.name, at.value
			switch {
			case !loads[a], (a == "href" || a == "xlink:href") && !hrefLoads[tag], a == "data" && tag != "object":
			case a == "style":
				if n := canvasCSSNetRe.FindString(cssNoComments(v)); n != "" {
					return strings.TrimLeft(n, ";{} \t\n")
				}
			case canvasRemoteRe.MatchString(v) || (a == "srcset" && strings.Contains(v, "//")):
				return a + `="` + v + `"`
			}
		}
	}
	for _, m := range canvasStyleRe.FindAllStringSubmatch(maskComments(src), -1) {
		if n := canvasCSSNetRe.FindString(cssNoComments(m[1])); n != "" {
			return strings.TrimLeft(n, ";{} \t\n")
		}
	}
	return ""
}

type canvasBoard struct {
	html, id, title, group, note string
	start, end                   int // (where html is in the source)
}

// canvasBoards splits the source's artboards: each <section class="artboard" …> with the
// sections nested in it (one left open runs to the end). The source is matched as it is,
// never a lowercased copy: lowercasing can change a text's length in bytes (İ, Ⱥ).
func canvasBoards(src string) []canvasBoard {
	var out []canvasBoard
	tags := canvasSectionRe.FindAllStringSubmatchIndex(maskComments(src), -1)
	for t := 0; t < len(tags); t++ {
		m := tags[t]
		attrs := src[m[4]:m[5]]
		if m[3] > m[2] { // a closing tag outside any artboard
			continue
		}
		class, _ := tagAttr(attrs, "class")
		if !canvasClassRe.MatchString(class) {
			continue
		}
		depth, end := 0, len(src)
		for ; t < len(tags); t++ {
			if tags[t][3] > tags[t][2] {
				depth--
			} else {
				depth++
			}
			if depth == 0 {
				end = tags[t][1]
				break
			}
		}
		b := canvasBoard{html: src[m[0]:end], start: m[0], end: end}
		b.id, _ = tagAttr(attrs, "data-artboard")
		b.title, _ = tagAttr(attrs, "data-title")
		b.group, _ = tagAttr(attrs, "data-group")
		b.note, _ = tagAttr(attrs, "data-group-note")
		out = append(out, b)
	}
	return out
}

// checkCanvas: what keeps a canvas source from working, in words an agent acts on ("" when
// nothing does).
// an icon or image design_kit hasn't put in: an empty <i data-icon>, an <img data-asset>
var canvasUnbuiltRe = lazyRegexp(`(?i)<i\b` + tagAttrs + `\bdata-icon\s*=\s*["'][^"']*["']` + tagAttrs + `>\s*</i>|<img\b` + tagAttrs + `\bdata-asset\s*=` + tagAttrs + `>`) // (design_kit swaps data-asset for the src)

// canvasHandler: the first inline event handler (onclick=, onerror=…) in a tag of h, "" when
// there's none. A canvas runs only its own script: the page talks to the app (canvas.js).
func canvasHandler(h string) string {
	tags, _, _ := htmlScan(h)
	for _, t := range tags {
		for _, a := range t.attrs {
			if canvasHandlerRe.MatchString(a.name) {
				return a.name
			}
		}
	}
	return ""
}

var (
	canvasHandlerRe  = lazyRegexp(`(?i)^on[a-z]+$`)
	canvasTextAttrRe = lazyRegexp(`^(data-.*|aria-.*|alt|title|placeholder|value|label|class|id)$`)
	canvasSMILRe     = lazyRegexp(`^(values|to|from|by)$`)
	// canvasRawEndRe: the end tag of an element whose content a browser reads as text (a
	// textarea, a title, an HTML <style>…). The check reads everything as markup (an SVG
	// <style> holds markup), so a comment or a quoted value it reads past could, in a browser,
	// hold the text's end and let what follows be markup: `<textarea><!--</textarea><img onerror>-->`.
	canvasRawEndRe = lazyRegexp(`(?i)</(textarea|title|style|xmp|noscript|noembed|noframes|iframe|plaintext|script)`)
)

// canvasActive: what in an artboard's markup would run or load a page of its own, "" when
// nothing does: a <script>, an on…= handler, a frame (an <iframe srcdoc> runs what its
// entities spell), a <meta> or <base>, or a javascript: URL in any attribute (browsers drop
// whitespace and control characters in it and read its entities). checkCanvas runs it on each
// artboard as the page will have it, with the definitions copied in from elsewhere.
//
// The markup is read as a browser reads it (htmlScan): "/" separates attributes, one may start
// right after a closing quote, and "<!-->" ends a comment. Markup that ends inside a tag or a
// comment is refused too: on the page, what follows would be read into it.
func canvasActive(h string) string {
	if strings.Contains(strings.ToLower(h), "<script") {
		return "a <script>"
	}
	if a := canvasHandler(h); a != "" {
		return "an " + a + "= handler"
	}
	tags, comments, open := htmlScan(h)
	// (only where such an element was started before: an SVG written into a data: URL, with its
	// <style> and </style>, is a value like any other)
	opened := map[string]int{}
	for _, t := range tags {
		if _, ok := opened[t.name]; !ok {
			opened[t.name] = t.start
		}
	}
	rawEnd := func(text string, at int) string {
		for _, m := range canvasRawEndRe.FindAllStringSubmatch(text, -1) {
			if o, ok := opened[strings.ToLower(m[1])]; ok && o < at {
				return strings.ToLower(m[0])
			}
		}
		return ""
	}
	for _, c := range comments {
		if m := rawEnd(h[c[0]:c[1]], c[0]); m != "" {
			return "a comment holding " + m + " (a browser can end the element there, not the comment)"
		}
	}
	for _, t := range tags {
		switch t.name {
		case "script", "iframe", "frame", "frameset", "object", "embed", "portal", "meta", "base":
			return "a <" + t.name + ">"
		}
		for _, a := range t.attrs {
			if m := rawEnd(a.value, t.start); m != "" {
				return "an attribute value holding " + m + " (a browser can end the element there, not the value)"
			}
			if canvasTextAttrRe.MatchString(a.name) {
				continue // (text the page shows or reads, never a URL it follows)
			}
			v := strings.ToLower(strings.Map(func(r rune) rune {
				if r <= ' ' {
					return -1
				}
				return r
			}, a.value))
			if strings.HasPrefix(v, "javascript:") {
				return "a javascript: URL (" + a.name + "=)"
			}
			// (SMIL sets an attribute to these: values="#;javascript:…" makes a link of it)
			if canvasSMILRe.MatchString(a.name) && strings.Contains(v, "javascript:") {
				return "a javascript: URL (" + a.name + "=)"
			}
		}
	}
	if open {
		return "markup that ends inside a tag or a comment"
	}
	return ""
}

// canvasActiveIn: what of checkCanvas's refusals a canvas source has that would run or load a
// page of its own (canvasActive, on each artboard with its definitions and on them all as the
// page has them), "" when none: the part of the check that keeps a hosted page inert.
func canvasActiveIn(src string) string {
	defs, _ := canvasDefs(src)
	boards := canvasBoards(src)
	cssRefs := canvasCSSRefs(canvasPageDesign(src, boards))
	together := make([]string, 0, len(boards))
	for _, b := range boards {
		withDefs := canvasWithDefs(b.html, defs, cssRefs)
		if a := canvasActive(withDefs); a != "" {
			return "artboard " + b.id + " has " + a
		}
		together = append(together, withDefs)
	}
	if a := canvasActive(strings.Join(together, "\n")); a != "" {
		return "the artboards together have " + a
	}
	return ""
}

// CanvasServe gives the page a canvas version is served as (CanvasPageFresh) and whether it is
// hosted: only a page whose start (the policy first in its head) and script the server wrote,
// this build's. One it can't rebuild (a page written by hand with the marks, or one with more
// after its end) is served as it is stored, without either: never hosted, whatever the table says.
func CanvasServe(content string) (page string, hosted bool) {
	page = CanvasPageFresh(content)
	return page, strings.HasPrefix(page, canvasPagePrefix+canvasCSPMeta) && strings.HasSuffix(page, canvasPageJSOpen+canvasJS+canvasPageJSClose)
}

// canvasStoredActive: what a stored canvas page has, outside its artboards, that would run or
// load: the regions the server serves as they are stored (CanvasPageFresh): the head after
// its start (the server writes metas, a title and the CSS's start there), the design (inert
// text in its own script element) and the wrappers around the artboards. "" when none, or
// when the page isn't one CanvasPageFresh serves as built.
func canvasStoredActive(page string) string {
	boards := strings.Index(page, canvasPageBarClose)
	jsOpen := strings.LastIndex(page, canvasPageJSOpen)
	if boards < 0 || jsOpen < boards {
		return ""
	}
	cssOpen := strings.Index(page[:boards], canvasPageCSSOpen)
	cssClose := strings.Index(page[:boards], canvasPageCSSClose)
	barOpen := strings.Index(page[:boards], canvasPageBarOpen)
	if cssOpen < 0 || cssClose < cssOpen || barOpen < cssClose {
		return ""
	}
	if a := canvasActive(page[boards:jsOpen]); a != "" {
		return "around its artboards, " + a
	}
	head := page[:cssOpen+len(canvasPageCSSOpen)]
	if h := strings.Index(head, "<head>\n"); h >= 0 {
		head = head[h:] // (before it, CanvasPageFresh writes its own)
	}
	if a := canvasHandler(head); a != "" {
		return "in its head, an " + a + "= handler"
	}
	tags, comments, open := htmlScan(head)
	for _, c := range comments {
		if m := canvasRawEndRe.FindString(head[c[0]:c[1]]); m != "" {
			return "in its head, a comment holding " + strings.ToLower(m)
		}
	}
	for _, t := range tags {
		switch t.name {
		case "html", "head", "title", "style":
		case "meta":
			for _, a := range t.attrs {
				if a.name == "http-equiv" && !strings.EqualFold(strings.TrimSpace(a.value), "content-security-policy") {
					return "in its head, a <meta http-equiv=\"" + a.value + "\">"
				}
			}
		default:
			return "in its head, a <" + t.name + ">"
		}
	}
	if open {
		return "in its head, markup that ends inside a tag or a comment"
	}
	// (the design is the text of a script element the browser doesn't run: one that closes it
	// early makes what follows markup)
	if strings.Contains(strings.ToLower(page[cssClose+len(canvasPageCSSClose):barOpen]), "</script") {
		return "a design that closes its script element"
	}
	return ""
}

// recheckCanvases runs once, on the first start after the canvas field came in: the versions
// the migration took as built canvases by their marks (those from before) are read back and
// checked as a save is now; one with something that would run (a page an agent once wrote by
// hand with the marks) isn't hosted any more (canvas 0). Its other checks (style, lorem…)
// aren't reasons: they came later, and only what runs matters to hosting.
func (e *Engine) recheckCanvases() {
	const done = "canvas_rechecked"
	if e.st.Setting(done) != "" {
		return
	}
	start, n, demoted, failed := time.Now(), 0, 0, false
	err := e.st.CanvasVersions(func(v store.CanvasVersion) {
		n++
		why := ""
		if _, hosted := CanvasServe(v.Content); !hosted {
			why = "it isn't a page this server can serve as one it built (its start and script its own)"
		}
		if why == "" {
			why = canvasActiveIn(compactCanvas(v.Content))
		}
		if why == "" {
			why = canvasStoredActive(v.Content)
		}
		if why != "" {
			if err := e.st.SetVersionCanvas(v.ArtifactID, v.Version, 0); err != nil {
				failed = true // (tried again at the next start)
				log.Printf("canvas: %s v%d: %v", v.ArtifactID, v.Version, err)
				return
			}
			demoted++
			log.Printf("canvas: %s v%d isn't hosted any more: %s", v.ArtifactID, v.Version, why)
		}
	})
	if err != nil {
		log.Printf("canvas: rechecking the canvases: %v", err)
		return
	}
	if !failed {
		_ = e.st.SetSetting(done, "1")
	}
	log.Printf("canvas: rechecked %d canvas versions, %d no longer hosted (%s)", n, demoted, time.Since(start).Round(time.Millisecond))
}

// canvasLostParts names what a canvas's version before had and its new source hasn't, in the order
// it had them: regions (A3), and a whole artboard once (artboard B) in place of its regions.
func canvasLostParts(prev, src string) []string {
	parts := func(s string) (ids []string, have map[string]bool) {
		have = map[string]bool{}
		for _, b := range canvasBoards(compactCanvas(s)) {
			ids = append(ids, b.id)
			have[b.id] = true
			for _, m := range canvasTagRe.FindAllStringSubmatch(maskComments(b.html), -1) {
				if id, ok := tagAttr(m[2], "data-region"); ok && id != "" {
					ids = append(ids, id)
					have[id] = true
				}
			}
		}
		return ids, have
	}
	before, _ := parts(prev)
	_, now := parts(src)
	var lost []string
	for _, id := range before {
		switch {
		case now[id]:
		case canvasBoardRe.MatchString(id):
			lost = append(lost, "artboard "+id)
		case now[id[:1]]:
			lost = append(lost, id)
		}
	}
	return lost
}

// canvasLostNote is what artifact_update adds about them: a note, since removing a part can be right.
func canvasLostNote(prev, src string, from, to int) string {
	lost := canvasLostParts(prev, src)
	if len(lost) == 0 {
		return ""
	}
	const why = "the user's comments and pins name parts by id."
	n := len(lost)
	if n == 1 {
		return fmt.Sprintf(" %s was in v%d and isn't in v%d. If it only moved, give it its id back: %s", lost[0], from, to, why)
	}
	list := strings.Join(lost[:n-1], ", ") + " and " + lost[n-1]
	if n > 12 {
		list = fmt.Sprintf("%s and %d more", strings.Join(lost[:12], ", "), n-12)
	}
	return fmt.Sprintf(" %s were in v%d and aren't in v%d. If they only moved, give them their ids back: %s", list, from, to, why)
}

func checkCanvas(src string) string {
	var probs []string
	boards := canvasBoards(src)
	if len(boards) == 0 {
		return `no artboards: put each screen in <section class="artboard" data-artboard="A" data-title="A · Sign-up" data-width="1440">…</section>`
	}
	seenB, seenR := map[string]bool{}, map[string]bool{}
	active := false
	var together []string // (each artboard with its definitions)
	defs, _ := canvasDefs(src)
	cssRefs := canvasCSSRefs(canvasPageDesign(src, boards))
	for _, b := range boards {
		if !canvasBoardRe.MatchString(b.id) {
			probs = append(probs, fmt.Sprintf("artboard %q: data-artboard must be one capital letter (A, B, C…)", b.title))
		} else if seenB[b.id] {
			probs = append(probs, "two artboards are "+b.id)
		}
		seenB[b.id] = true
		var regions [][2]string // (id, the tag's attributes)
		for _, m := range canvasTagRe.FindAllStringSubmatch(maskComments(b.html), -1) {
			if id, ok := tagAttr(m[2], "data-region"); ok {
				regions = append(regions, [2]string{id, m[2]})
			}
		}
		if len(regions) == 0 {
			probs = append(probs, fmt.Sprintf("artboard %s has no regions: mark the parts to review with data-region=\"%s1\" data-label=\"Header\"", b.id, b.id))
		}
		for _, r := range regions {
			id := r[0]
			switch {
			case !canvasRegIDRe.MatchString(id):
				probs = append(probs, fmt.Sprintf("region %q: ids are the artboard's letter and a number (%s1, %s2…)", id, b.id, b.id))
			case id[:1] != b.id:
				probs = append(probs, fmt.Sprintf("region %s is in artboard %s: start it with %s", id, b.id, b.id))
			case seenR[id]:
				probs = append(probs, "two regions are "+id)
			}
			seenR[id] = true
			if l, _ := tagAttr(r[1], "data-label"); strings.TrimSpace(l) == "" {
				probs = append(probs, fmt.Sprintf("region %s has no data-label (a short name: \"Sign-up form\")", id))
			}
		}
		// (as the page will have it: with the definitions it draws copied in from elsewhere)
		withDefs := canvasWithDefs(b.html, defs, cssRefs)
		together = append(together, withDefs)
		if a := canvasActive(withDefs); a != "" {
			probs = append(probs, fmt.Sprintf("artboard %s has %s: designs are markup and CSS only (the canvas runs its own script)", b.id, a))
			active = true
		}
	}
	// and the artboards together, one after another as the page has them (between them only
	// the server's own wrappers): one can't finish what another starts (a tag left open in A
	// reading B's text as its attributes)
	if !active {
		if a := canvasActive(strings.Join(together, "\n")); a != "" {
			probs = append(probs, fmt.Sprintf("the artboards together have %s: designs are markup and CSS only (the canvas runs its own script)", a))
		}
	}
	if m := canvasNetUse(src); m != "" {
		if len(m) > 120 {
			m = m[:120] + "…"
		}
		probs = append(probs, fmt.Sprintf("%q loads from the network, which the sandbox blocks: design_kit embeds the repo's images, fonts and CSS (an <img data-asset=\"path\">); otherwise inline <svg> or a data: URL, and no @import", strings.TrimSpace(m)))
	}
	if m := canvasUnbuiltRe.FindString(src); m != "" {
		probs = append(probs, fmt.Sprintf("%s isn't built in yet: call design_kit with repo and html set to the source file (it puts in the real icon or image), or draw it as inline <svg>", strings.TrimSpace(m)))
	}
	miss, unclosed := canvasMissingRefs(src, boards)
	ids := func(l []string) string {
		if len(l) > 4 {
			return "#" + strings.Join(l[:4], ", #") + fmt.Sprintf(" and %d more", len(l)-4)
		}
		return "#" + strings.Join(l, ", #")
	}
	if len(unclosed) > 0 {
		probs = append(probs, fmt.Sprintf(`%s: drawn, but the element with that id is never closed (a <path id="…" …> needs its end tag, or "/>" after a quoted value: after an unquoted one the "/" belongs to the value), so it can't be copied to the artboards that use it`, ids(unclosed)))
	}
	if len(miss) > 0 {
		list := ids(miss)
		probs = append(probs, fmt.Sprintf(`%s: drawn (<use href="#…"> or url(#…)) but defined nowhere in the source, so nothing shows there: put each <symbol id="…"> (or gradient) in the source, in an <svg> beside the artboards or in any artboard (each artboard gets the ones it uses), or draw the icon inline`, list))
	}
	if bare, n, none := canvasUnstyled(src, boards); len(bare) > 0 {
		list := strings.Join(bare[:min(len(bare), 5)], ", ")
		if len(bare) > 5 {
			list += fmt.Sprintf(" and %d more", len(bare)-5)
		}
		what := fmt.Sprintf("%d of the %d class names the artboards use have no CSS rule (%s)", len(bare), n, list)
		if none {
			what = fmt.Sprintf("the artboards use %d class names (%s) and the source has no CSS rule and no inline style", n, list)
		}
		probs = append(probs, what+`, so they show unstyled (icons at full size, no layout): the design's CSS is missing. Write it in <style id="design"> in the source (design_kit keeps it, after the repository's), build again and save the built copy`)
	}
	if canvasLoremRe.MatchString(src) {
		probs = append(probs, "lorem ipsum: use the app's real copy (or text the user would see)")
	}
	if len(src) > canvasMaxBytes {
		probs = append(probs, fmt.Sprintf("%d KB, over the 2 MB a canvas may be (fonts and images are most of it: design_kit's build line gives the sizes): fewer or smaller images, fewer fonts, or fewer artboards", len(src)>>10))
	}
	if len(probs) > 8 {
		probs = append(probs[:8], fmt.Sprintf("and %d more", len(probs)-8))
	}
	return strings.Join(probs, "; ")
}

// SVG definitions an artboard may draw from: an icon sprite's <symbol>s, gradients, clip paths,
// a shared <path id> or <g id>. Each artboard sits in its own shadow root, where <use href="#i-x">
// and url(#g) find only what the same artboard has: the page gives each artboard a hidden copy of
// the ones it uses (canvasWithDefs), from wherever the source defines them (a sprite beside the
// artboards, or another artboard). Elements are matched with their nesting, a self-closing one
// whole; references are read from tag attributes only (never CSS rules or text).
var (
	canvasDefTagRe  = lazyRegexp(`(?i)<(/?)(symbol|lineargradient|radialgradient|clippath|mask|pattern|filter|marker|g|path|circle|rect|ellipse|line|polyline|polygon|image|svg|text|use)((?:\s|/)` + tagAttrs + `)?>`)
	canvasURLRe     = lazyRegexp(`(?i)url\(\s*["']?\s*#([^"'\s)]+)`)
	canvasEndRe     = lazyRegexp(`(?i)</section\s*>`)
	canvasSecOpenRe = lazyRegexp(`(?i)<section\b`)
	canvasRawRe     = []*lazyRE{canvasStyleRe, lazyRegexp(`(?is)<script\b` + tagAttrs + `>(.*?)</script>`)}
	// the hidden copies in a built artboard, which a read-back gathers into one sprite again, up to
	// their end marker (a copied <svg> may end in "</defs></svg>" itself); a page built before the
	// marker has none, and its copies end at the first "</defs></svg>"
	canvasCopiesRe    = lazyRegexp(`(?s)<svg aria-hidden="true" data-sb-defs[^>]*><defs>(.*?)</defs><!--/sb-defs--></svg>`)
	canvasOldCopiesRe = lazyRegexp(`(?s)<svg aria-hidden="true" data-sb-defs[^>]*><defs>(.*?)</defs></svg>`)
)

// the tags whose href="#x" uses x's drawing (an <a>'s only links), and the attributes whose
// url(#x) draws with x (a title's text doesn't)
var (
	canvasHrefTags = map[string]bool{"use": true, "lineargradient": true, "radialgradient": true, "pattern": true, "filter": true, "textpath": true, "mpath": true, "feimage": true, "tref": true}
	canvasURLAttrs = map[string]bool{"fill": true, "stroke": true, "clip-path": true, "mask": true, "filter": true, "marker": true, "marker-start": true, "marker-mid": true, "marker-end": true, "style": true,
		"class": true, "from": true, "to": true, "values": true} // (a class="fill-[url(#g)]", an <animate>)
)

const (
	canvasCopiesOpen  = `<svg aria-hidden="true" data-sb-defs style="position:absolute;width:0;height:0;overflow:hidden"><defs>`
	canvasCopiesClose = `</defs><!--/sb-defs--></svg>`
)

// canvasMarkup: s with its comments and the bodies of its <style>s and <script>s blanked (the same
// length: offsets hold), so what looks like a tag in there (an SVG in a CSS data URL) isn't one;
// values: the tags' attribute values blanked too (a "</g>" in a title).
func canvasMarkup(s string, values bool) string {
	b := []byte(maskComments(s))
	blank := func(i, j int) {
		for k := i; k < j; k++ {
			b[k] = ' '
		}
	}
	for _, re := range canvasRawRe {
		for _, m := range re.FindAllSubmatchIndex(b, -1) {
			blank(m[2], m[3])
		}
	}
	if values {
		for _, m := range canvasTagRe.FindAllSubmatchIndex(b, -1) {
			for _, a := range canvasAttrRe.FindAllSubmatchIndex(b[m[4]:m[5]], -1) {
				for g := 6; g+1 < len(a); g += 2 {
					if a[g] >= 0 {
						blank(m[4]+a[g], m[4]+a[g+1])
					}
				}
			}
		}
	}
	return string(b)
}

// canvasDefs: the definitions in s with an id, by id (the first of an id), in the order they come.
// One left open, or one that would hold an artboard, is none.
func canvasDefs(s string) (map[string]string, []string) {
	defs, order, _ := canvasDefsOpen(s)
	return defs, order
}

// canvasDefsOpen: canvasDefs, and the ids found only on elements left open. Each element's end
// comes from one pass: the nearest later closing tag of its name not taken by one inside it.
func canvasDefsOpen(s string) (map[string]string, []string, map[string]bool) {
	mk := canvasMarkup(s, true)
	tags := canvasDefTagRe.FindAllStringSubmatchIndex(mk, -1)
	ends := make([]int, len(tags))
	open := map[string][]int{}
	for i, t := range tags {
		ends[i] = -1
		name := strings.ToLower(mk[t[4]:t[5]])
		switch {
		case t[3] > t[2]: // a closing tag
			if st := open[name]; len(st) > 0 {
				ends[st[len(st)-1]] = t[1]
				open[name] = st[:len(st)-1]
			}
		case t[6] >= 0 && strings.HasSuffix(strings.TrimSpace(mk[t[6]:t[7]]), "/"):
			ends[i] = t[1]
		default:
			open[name] = append(open[name], i)
		}
	}
	var sections []int
	for _, m := range canvasSecOpenRe.FindAllStringIndex(mk, -1) {
		sections = append(sections, m[0])
	}
	defs, order, unclosed := map[string]string{}, []string(nil), map[string]bool{}
	for i, t := range tags {
		if t[3] > t[2] || t[6] < 0 {
			continue
		}
		id, _ := tagAttr(s[t[6]:t[7]], "id")
		if id = strings.TrimSpace(id); id == "" || defs[id] != "" {
			continue
		}
		if ends[i] < 0 {
			unclosed[id] = true
			continue
		}
		if k := sort.SearchInts(sections, t[0]); k < len(sections) && sections[k] < ends[i] {
			continue // (it would hold an artboard)
		}
		defs[id] = s[t[0]:ends[i]]
		order = append(order, id)
		delete(unclosed, id)
	}
	return defs, order, unclosed
}

// canvasRefs: the ids s's tags refer to, each once: href="#x" (only a <use>'s when draws, else
// any tag's that uses its drawing, as a gradient inheriting another) and url(#x) in an attribute
// that draws with it (fill, clip-path, style…).
func canvasRefs(s string, draws bool) []string {
	var out []string
	seen := map[string]bool{}
	note := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, m := range canvasTagRe.FindAllStringSubmatch(canvasMarkup(s, false), -1) {
		tag := strings.ToLower(m[1])
		for _, a := range canvasAttrRe.FindAllStringSubmatch(m[2], -1) {
			name, v := strings.ToLower(a[1]), strings.TrimSpace(html.UnescapeString(a[3]+a[4]+a[5]))
			if (name == "href" || name == "xlink:href") && strings.HasPrefix(v, "#") && (tag == "use" || !draws && canvasHrefTags[tag]) {
				note(v[1:])
			}
			if canvasURLAttrs[name] {
				for _, u := range canvasURLRe.FindAllStringSubmatch(v, -1) {
					note(u[1])
				}
			}
		}
	}
	return out
}

// canvasCSSRefs: the ids CSS refers to with url(#x), each once (copied where used, never refused:
// what a rule styles may not be drawn at all).
func canvasCSSRefs(css string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range canvasURLRe.FindAllStringSubmatch(cssNoComments(css), -1) {
		if id := strings.TrimSpace(m[1]); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// canvasIDs: every id an element in s has.
func canvasIDs(s string) map[string]bool {
	ids := map[string]bool{}
	for _, m := range canvasTagRe.FindAllStringSubmatch(canvasMarkup(s, false), -1) {
		if id, ok := tagAttr(m[2], "id"); ok {
			ids[strings.TrimSpace(id)] = true
		}
	}
	return ids
}

// canvasWithDefs: the artboard with a hidden copy of the definitions it uses (in its tags, its own
// <style>s, the design's css) and has no element of its own for (and those they use), before its
// end. Nothing to add: the artboard as it is.
func canvasWithDefs(board string, defs map[string]string, css []string) string {
	own := canvasIDs(board)
	var add []string
	seen := map[string]bool{}
	joined := ""
	queue := canvasRefs(board, false)
	masked := maskComments(board)
	for _, m := range canvasStyleRe.FindAllStringSubmatchIndex(masked, -1) {
		queue = append(queue, canvasCSSRefs(board[m[2]:m[3]])...)
	}
	for queue = append(queue, css...); len(queue) > 0; queue = queue[1:] {
		id := queue[0]
		if seen[id] || own[id] || defs[id] == "" {
			continue
		}
		seen[id] = true
		queue = append(queue, canvasRefs(defs[id], false)...)
		if strings.Contains(joined, defs[id]) { // (a gradient inside a symbol already copied)
			continue
		}
		add = append(add, defs[id])
		joined += defs[id]
	}
	if len(add) == 0 {
		return board
	}
	sprite := canvasCopiesOpen + strings.Join(add, "") + canvasCopiesClose
	if ends := canvasEndRe.FindAllStringIndex(maskComments(board), -1); len(ends) > 0 {
		i := ends[len(ends)-1][0]
		return board[:i] + sprite + board[i:]
	}
	return board + sprite // (an artboard left open)
}

// canvasMissingRefs: what artboards draw (a <use>, a url(#…) in a drawing attribute) that neither
// the artboard itself nor a definition anywhere in the source has (a sprite only an agent's own
// render script put in), each id once; and, apart, those found only on an element left open.
func canvasMissingRefs(src string, boards []canvasBoard) (missing, unclosed []string) {
	defs, _, open := canvasDefsOpen(src)
	seen := map[string]bool{}
	for _, b := range boards {
		own := canvasIDs(b.html)
		for _, id := range canvasRefs(b.html, true) {
			if !own[id] && defs[id] == "" && !seen[id] {
				seen[id] = true
				if open[id] {
					unclosed = append(unclosed, id)
				} else {
					missing = append(missing, id)
				}
			}
		}
	}
	return missing, unclosed
}

// canvasOutsideStyles: the CSS of the source's <style> tags outside its artboards, other than the
// design's (the tag starting at skip: an @font-face beside the design, say, or a second
// id="design", which is kept so), and not already in design (an update that keeps the design of
// the version before, which has it): it styles every artboard, after the design.
func canvasOutsideStyles(src string, boards []canvasBoard, design string, skip int) string {
	var css []string
	for _, m := range canvasStyleRe.FindAllStringSubmatchIndex(maskComments(src), -1) {
		in := m[0] == skip
		for _, b := range boards {
			in = in || (m[0] >= b.start && m[0] < b.end)
		}
		if c := strings.TrimSpace(src[m[2]:m[3]]); !in && c != "" && !strings.Contains(design, c) {
			css = append(css, c)
		}
	}
	return strings.Join(css, "\n")
}

// canvasPageDesign: the CSS the page built from src styles every artboard with, as expandCanvas
// puts it in: the design (the first <style id="design"> outside comments), then the source's
// other <style>s outside the artboards. (The artboards' own <style>s stay in them.)
func canvasPageDesign(src string, boards []canvasBoard) string {
	design, skip := "", -1
	if m := canvasDesignRe.FindStringSubmatchIndex(maskComments(src)); m != nil {
		design, skip = src[m[2]:m[3]], m[0]
	}
	if extra := canvasOutsideStyles(src, boards, design, skip); extra != "" {
		design = strings.TrimRight(design, "\n") + "\n" + extra + "\n"
	}
	return design
}

// expandCanvas builds the page around a canvas source.
func expandCanvas(src string) string {
	title := "Design canvas"
	if m := canvasTitleRe.FindStringSubmatch(src); m != nil && strings.TrimSpace(m[1]) != "" {
		title = strings.TrimSpace(html.UnescapeString(m[1]))
	}
	boards := canvasBoards(src)
	design := canvasPageDesign(src, boards)
	defs, _ := canvasDefs(src)
	cssRefs := canvasCSSRefs(design) // (the design's url(#…): every artboard may draw with it)
	var b strings.Builder
	b.WriteString(canvasPagePrefix + canvasCSPMeta + "<meta charset=\"utf-8\">\n<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	b.WriteString("<meta name=\"switchboard-theme\" content=\"app\">\n" + canvasMeta + " content=\"2\">\n<title>" + html.EscapeString(title) + "</title>\n<style>\n")
	b.WriteString(canvasCSS)
	b.WriteString("</style>\n<script type=\"text/css\" id=\"sb-design\">")
	b.WriteString(strings.ReplaceAll(design, "</", "<\\/")) // (inert text: it styles the artboards only, through the script)
	b.WriteString("</script>\n</head>\n<body>\n")
	b.WriteString(canvasBar)
	b.WriteString("<div id=\"viewport\">\n  <div id=\"world\">\n" + canvasBoardsOpen + "\n")
	// a row per group, in the order the groups first appear (Current's desktop and phone
	// artboards side by side however they were written); ungrouped artboards in a row of
	// their own, as they come
	type row struct {
		name, note string
		boards     []canvasBoard
	}
	var rows []*row
	byName := map[string]*row{}
	for _, bd := range boards {
		bd.html = canvasWithDefs(bd.html, defs, cssRefs)
		r := byName[bd.group]
		if bd.group == "" && len(rows) > 0 && rows[len(rows)-1].name == "" {
			r = rows[len(rows)-1]
		} else if r == nil || bd.group == "" {
			r = &row{name: bd.group}
			rows = append(rows, r)
			if bd.group != "" {
				byName[bd.group] = r
			}
		}
		if r.note == "" {
			r.note = bd.note
		}
		r.boards = append(r.boards, bd)
	}
	for _, r := range rows {
		b.WriteString("<div class=\"sb-row\">")
		if r.name != "" {
			b.WriteString("<div class=\"sb-row-title\">" + html.EscapeString(r.name) + "</div>")
			if r.note != "" {
				b.WriteString("<div class=\"sb-row-note\">" + html.EscapeString(r.note) + "</div>")
			}
		}
		b.WriteString("<div class=\"sb-row-boards\">\n")
		for _, bd := range r.boards {
			b.WriteString(bd.html + "\n")
		}
		b.WriteString("</div></div>\n")
	}
	b.WriteString(canvasBoardsEnd + "\n  </div>\n  <div id=\"marquee\"></div>\n</div>\n")
	b.WriteString("<div id=\"fb\">\n  <span class=\"hint\">Pick Comment in the bar (C), click regions (Shift+drag for several) and write a note on each. Then select the text below and paste it into the chat, or just quote the ids.</span>\n  <div id=\"chips\"></div>\n  <pre id=\"payload\" tabindex=\"0\"></pre>\n</div>\n<pre id=\"check\"></pre>\n<script>\n")
	b.WriteString(canvasJS)
	b.WriteString("</script>\n</body>\n</html>\n")
	return b.String()
}

// canvasKeepOver: a design CSS longer than this is read back as a placeholder, and an update that
// leaves the placeholder keeps the CSS of the version before
const canvasKeepOver = 6 << 10

var (
	canvasPageDesignRe = lazyRegexp(`(?s)<script type="text/css" id="sb-design">(.*?)</script>`)
	canvasKeptRe       = lazyRegexp(`(?is)<style\b(` + tagAttrs + `)>(.*?)</style>`)
	canvasKeptAttrRe   = lazyRegexp(`(?i)(^|\s)data-kept(\s|=|/|$)`)
	canvasKeptNoteRe   = lazyRegexp(`(?s)/\* The design's CSS \(\d+ KB\) is kept as it is:.*?\*/`)
	canvasStyleEndRe   = lazyRegexp(`(?i)</(style)`)
	canvasDataURLRe    = lazyRegexp(`(?i)data:[a-z0-9.+/-]+(?:;[a-z0-9=.+-]+)*,[^"')\s]+`)
	canvasKeptURLRe    = lazyRegexp(`data:kept/([0-9a-f]{12}),`)
)

// keptURL is the placeholder an image's data: URL is read back as (a picture or a logo needn't
// travel back and forth through the agent's context either).
func keptURL(u string) string {
	sum := sha256.Sum256([]byte(u))
	return "data:kept/" + hex.EncodeToString(sum[:6]) + ","
}

// pageDesign is the design CSS of a page expandCanvas built, as it goes in a source's <style>
// (which a "</style" in a CSS string would end: that one stays escaped, as the source had it).
func pageDesign(page string) string {
	if m := canvasPageDesignRe.FindStringSubmatch(page); m != nil {
		return canvasStyleEndRe.ReplaceAllString(strings.ReplaceAll(m[1], "<\\/", "</"), `<\/$1`)
	}
	return ""
}

// keepDesign puts the CSS of the version before (prev, a built page) back in place of the
// placeholder compactCanvas read out.
func keepDesign(src, prev string) (string, error) {
	if canvasKeptURLRe.MatchString(src) {
		urls := map[string]string{}
		for _, u := range canvasDataURLRe.FindAllString(prev, -1) {
			urls[keptURL(u)] = u
		}
		var missing []string
		src = canvasKeptURLRe.ReplaceAllStringFunc(src, func(k string) string {
			if u, ok := urls[k]; ok {
				return u
			}
			missing = append(missing, k)
			return k
		})
		if len(missing) > 0 {
			return "", fmt.Errorf("%s stands for an image of the version before, and it has none: build the source again with design_kit (or put the image in)", missing[0])
		}
	}
	for _, loc := range canvasKeptRe.FindAllStringSubmatchIndex(src, -1) {
		attrs, body := src[loc[2]:loc[3]], src[loc[4]:loc[5]]
		id, _ := tagAttr(attrs, "id")
		// data-kept anywhere in the tag, or the placeholder's words with it removed
		if id != "design" || (!canvasKeptAttrRe.MatchString(attrs) && !canvasKeptNoteRe.MatchString(body)) {
			continue
		}
		design := pageDesign(prev)
		if design == "" {
			return "", fmt.Errorf(`the <style id="design" data-kept> placeholder stands for the CSS of the version before, and there is none: put the CSS in <style id="design">, or build it with design_kit`)
		}
		// rules written in the tag beside the placeholder are kept too, after the design's
		if extra := strings.TrimSpace(canvasKeptNoteRe.ReplaceAllString(body, "")); extra != "" {
			design += "\n" + extra
		}
		return src[:loc[0]] + "<style id=\"design\">" + design + "</style>" + src[loc[1]:], nil
	}
	return src, nil
}

// compactCanvas is the source of a page expandCanvas built, as the agent wrote it (what it
// reads back and edits), long CSS and images as placeholders; any other content as it is.
func compactCanvas(page string) string { return canvasSource(page, false) }

// canvasSource is compactCanvas, or with whole the source with all its CSS and images.
func canvasSource(page string, whole bool) string {
	i, j := strings.Index(page, canvasBoardsOpen), strings.Index(page, canvasBoardsEnd)
	if !strings.Contains(page, canvasMeta) || i < 0 || j < i {
		return page
	}
	title := "Design canvas"
	if m := canvasTitleRe.FindStringSubmatch(page); m != nil {
		title = m[1]
	}
	design := pageDesign(page)
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html>\n<head>\n" + canvasMeta + " content=\"1\">\n<title>" + title + "</title>\n")
	switch {
	case len(design) > canvasKeepOver && !whole: // (built CSS: the agent needn't carry it back and forth)
		fmt.Fprintf(&b, "<style id=\"design\" data-kept>/* The design's CSS (%d KB) is kept as it is: leave this tag unchanged, or replace it whole (design_kit does). To read the CSS, call artifact_read with save: true. */</style>\n", len(design)>>10)
	case design != "":
		b.WriteString("<style id=\"design\">" + design + "</style>\n")
	}
	b.WriteString("</head>\n<body>\n")
	// the definitions each artboard was given a copy of, once, in a sprite beside the artboards
	// (where the next save finds them for the artboards that use them then)
	// (not those an artboard has itself, which the next save copies from there, edited or not;
	// nor one already inside another: a gradient in a symbol)
	boards := canvasBoards(page[i:j])
	var copies []string
	owned := map[string]bool{} // (an id and its definition, as an artboard has it itself)
	for k := range boards {
		re := canvasCopiesRe
		if !strings.Contains(boards[k].html, "<!--/sb-defs-->") {
			re = canvasOldCopiesRe
		}
		boards[k].html = re.ReplaceAllStringFunc(boards[k].html, func(c string) string {
			copies = append(copies, re.FindStringSubmatch(c)[1])
			return ""
		})
		own, _ := canvasDefs(boards[k].html)
		for id, d := range own {
			owned[id+"\x00"+d] = true
		}
	}
	var sprite []string
	have, joined := map[string]bool{}, ""
	for _, c := range copies {
		defs, order := canvasDefs(c)
		for _, id := range order {
			if !have[id] && !owned[id+"\x00"+defs[id]] && !strings.Contains(joined, defs[id]) {
				have[id] = true
				sprite = append(sprite, defs[id])
				joined += defs[id]
			}
		}
	}
	keep := func(h string) string {
		return canvasDataURLRe.ReplaceAllStringFunc(h, func(u string) string {
			if whole || len(u) < 512 {
				return u
			}
			return keptURL(u)
		})
	}
	if len(sprite) > 0 {
		b.WriteString(keep(`<svg aria-hidden="true" style="display:none"><defs>`+strings.Join(sprite, "")+"</defs></svg>") + "\n\n")
	}
	for _, bd := range boards {
		b.WriteString(keep(bd.html) + "\n\n")
	}
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

// Where the chrome sits in a page expandCanvas built: the page's own CSS (the first style in
// its head, before the design), the bar (the body's first element, before the viewport) and
// the script (the last one, after the self-check line).
const (
	canvasPageCSSOpen  = "</title>\n<style>\n"
	canvasPageCSSClose = "</style>\n<script type=\"text/css\" id=\"sb-design\">"
	canvasPageBarOpen  = "</script>\n</head>\n<body>\n"
	canvasPageBarClose = "<div id=\"viewport\">\n  <div id=\"world\">\n" + canvasBoardsOpen
	canvasPageJSOpen   = "<pre id=\"check\"></pre>\n<script>\n"
	canvasPageJSClose  = "</script>\n</body>\n</html>\n"
)

// UserCanvasPage is what the user's own edit of an html artifact is stored as: a canvas (its
// source, or a page the server built, edited) is checked and built again, so the version is
// one the server built (canvas 2: the apps host the comment bridge); anything else is stored
// as it is with canvas 0. A canvas the check refuses is stored as it is too (saved, shown as a
// page, not hosted), and refused says why (the apps say "Saved as a plain page: …"); it is ""
// for a page that isn't a canvas at all. prev: the version before, whose kept design CSS and
// images a page read back refers to. err: the edit can't be saved at all (a page sent back with
// its SVG definitions once, DeflateCanvasDefs, whose marks no longer read: errCanvasDefs).
func UserCanvasPage(content, prev string) (page string, canvas int, refused string, err error) {
	// (the page as it was sent: its SVG definitions once, DeflateCanvasDefs)
	if strings.Contains(content, canvasMeta) {
		if content, err = InflateCanvasDefs(content); err != nil {
			return "", 0, "", err
		}
	}
	src := content
	if !isCanvasSource(src) {
		if !strings.Contains(content, canvasMeta) || !strings.Contains(content, canvasBoardsOpen) {
			return content, 0, "", nil
		}
		src = compactCanvas(content)
	}
	src, kerr := keepDesign(src, prev)
	if kerr != nil {
		return content, 0, kerr.Error(), nil
	}
	if p := checkCanvas(src); p != "" {
		return content, 0, p, nil
	}
	page = expandCanvas(src)
	if len(page) > store.MaxArtifactSize {
		return content, 0, fmt.Sprintf("the canvas built is over %d MB", store.MaxArtifactSize>>20), nil
	}
	return page, 2, "", nil
}

// CanvasPageFresh gives a built canvas page the chrome of this build (its CSS, bar and script),
// so a canvas saved before a fix to them (the bar on a phone, a smoother pan) gets the fix
// without being saved again. The artboards, the design and everything else stay as they are;
// a page that isn't one expandCanvas built, or whose chrome is already this build's, is
// returned unchanged.
func CanvasPageFresh(page string) string {
	if !strings.Contains(page, canvasMeta) || !strings.Contains(page, canvasBoardsOpen) || !strings.HasSuffix(page, canvasPageJSClose) {
		return page
	}
	// (the head and the bar come before the artboards; the script after them all)
	boards := strings.Index(page, canvasPageBarClose)
	if boards < 0 {
		return page
	}
	cssOpen := strings.Index(page[:boards], canvasPageCSSOpen)
	cssClose := strings.Index(page[:boards], canvasPageCSSClose)
	barOpen := strings.Index(page[:boards], canvasPageBarOpen)
	jsOpen := strings.LastIndex(page, canvasPageJSOpen)
	if cssOpen < 0 || cssClose < cssOpen || barOpen < cssClose || jsOpen < boards {
		return page
	}
	cssOpen += len(canvasPageCSSOpen)
	barOpen += len(canvasPageBarOpen)
	jsOpen += len(canvasPageJSOpen)
	jsClose := len(page) - len(canvasPageJSClose)
	// (the policy first in the head, for this build's script: a page from before it had none)
	head := page[:cssOpen]
	if i := strings.Index(head, canvasCSPOpen); i >= 0 {
		if j := strings.Index(head[i:], "\">\n"); j >= 0 {
			head = head[:i] + head[i+j+3:]
		}
	}
	// (and before it only what the server writes: what a page stored before its <head> would
	// come before the policy, which holds only from where it is)
	h := strings.Index(head, "<head>\n")
	if h < 0 {
		return page
	}
	head = canvasPagePrefix + canvasCSPMeta + head[h+7:]
	if head == page[:cssOpen] && page[cssOpen:cssClose] == canvasCSS && page[barOpen:boards] == canvasBar && page[jsOpen:jsClose] == canvasJS {
		return page
	}
	var b strings.Builder
	b.Grow(len(page) + len(canvasCSS) + len(canvasJS) + len(canvasCSPMeta))
	b.WriteString(head)
	b.WriteString(canvasCSS)
	b.WriteString(page[cssClose:barOpen])
	b.WriteString(canvasBar)
	b.WriteString(page[boards:jsOpen])
	b.WriteString(canvasJS)
	b.WriteString(page[jsClose:])
	return b.String()
}

// canvasUnstyled: the class names the artboards use that no CSS of the page mentions, when the
// design's CSS looks lost (n: how many the artboards use). A canvas whose CSS was lost (design_kit
// once swapped the agent's own for a server page's) saves as bare markup: its <svg> icons fill
// the artboard. none: the source has no CSS rule and no inline style at all, refused at any
// count; otherwise most of the classes have to lack a rule (a few hook-only ones are normal).
// The CSS read is what the page will have (canvasPageDesign, and each artboard's own <style>s).
// A class counts as styled wherever a selector names it (.list > span styles list), or an
// attribute selector matches it ([class^=btn-]); one on an element with a style="" isn't
// counted (its look is inline).
func canvasUnstyled(src string, boards []canvasBoard) (bare []string, n int, none bool) {
	bare, used, rules, inline := canvasClasses(src, boards)
	switch {
	case len(used) == 0:
		return nil, 0, false
	case !rules && !inline:
		return used, len(used), true
	case len(used) < 8 || len(bare)*10 < len(used)*6:
		return nil, len(used), false
	}
	return bare, len(used), false
}

// canvasClasses: the class names the artboards use (on an element without a style=""), those of
// them no CSS of the page styles, whether that CSS has any rule, and whether an artboard has an
// inline style.
func canvasClasses(src string, boards []canvasBoard) (bare, used []string, rules, inline bool) {
	var b strings.Builder
	b.WriteString(canvasPageDesign(src, boards))
	for _, bd := range boards {
		for _, m := range canvasStyleRe.FindAllStringSubmatchIndex(maskComments(bd.html), -1) {
			b.WriteString("\n" + bd.html[m[2]:m[3]])
		}
	}
	css := cssNoComments(b.String())
	styled := map[string]bool{}
	for _, m := range canvasCSSClassRe.FindAllStringSubmatch(css, -1) {
		styled[cssUnescape(m[1])] = true
	}
	var attrs []func(string) bool
	for _, m := range canvasCSSClassAttrRe.FindAllStringSubmatch(css, -1) {
		if m[1] == "" {
			m[2] = "*" // ([class]: whatever has a class is styled)
		}
		op, v, fold := m[2], cssUnescape(m[3]+m[4]+m[5]), m[6] != ""
		if fold {
			v = strings.ToLower(v)
		}
		attrs = append(attrs, func(c string) bool {
			if fold {
				c = strings.ToLower(c)
			}
			switch op {
			case "^":
				return v != "" && strings.HasPrefix(c, v)
			case "$":
				return v != "" && strings.HasSuffix(c, v)
			case "*":
				return m[1] == "" || v != "" && strings.Contains(c, v)
			case "|":
				return c == v || strings.HasPrefix(c, v+"-")
			case "~":
				return c == v
			}
			return slicesContains(strings.Fields(v), c)
		})
	}
	seen := map[string]bool{}
	for _, bd := range boards {
		for _, m := range canvasTagRe.FindAllStringSubmatch(canvasMarkup(bd.html, false), -1) {
			if st, _ := tagAttr(m[2], "style"); strings.TrimSpace(st) != "" {
				inline = true
				continue
			}
			class, _ := tagAttr(m[2], "class")
			for _, c := range strings.Fields(class) {
				if seen[c] || c == "artboard" {
					continue
				}
				seen[c] = true
				used = append(used, c)
				ok := styled[c]
				for _, f := range attrs {
					ok = ok || f(c)
				}
				if !ok {
					bare = append(bare, c)
				}
			}
		}
	}
	return bare, used, strings.Contains(css, "{"), inline
}

var (
	// a class in a selector, escapes and all (.md\:flex, .\32 xl\:p-4)
	canvasCSSClassRe = lazyRegexp(`\.((?:[A-Za-z0-9_\-\x{80}-\x{10FFFF}]|\\[0-9A-Fa-f]{1,6}[ \t\n\r\f]?|\\[^\n\r\f0-9A-Fa-f])+)`)
	// [class], [class="x"], [class~=x], [class^='btn-' i]…
	canvasCSSClassAttrRe = lazyRegexp(`(?i)\[\s*class\s*(([~|^$*]?)=\s*(?:"([^"]*)"|'([^']*)'|([^\s\]]+))\s*([is])?\s*)?\]`)
	cssEscapeRe          = lazyRegexp(`\\(?:([0-9A-Fa-f]{1,6})[ \t\n\r\f]?|([^\n\r\f]))`)
)

// cssUnescape: a CSS identifier as written in the markup (\32 xl\:p-4 is 2xl:p-4, \2c a comma)
func cssUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	return cssEscapeRe.ReplaceAllStringFunc(s, func(e string) string {
		m := cssEscapeRe.FindStringSubmatch(e)
		if m[1] == "" {
			return m[2]
		}
		var r rune
		fmt.Sscanf(m[1], "%x", &r)
		if r == 0 || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
			r = 0xFFFD
		}
		return string(r)
	})
}
