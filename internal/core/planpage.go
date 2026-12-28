package core

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"html"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

//go:embed pages/plan.css
var planCSS string

//go:embed pages/plan.js
var planJS string

// planFormat: the plan-format system skill's text (skills/plan-format.md), sent back with a plan
// that misses it.
var planFormat = systemSkills["plan-format"].Body

// A plan's picture travels inside its page, as base64 (4 bytes for 3): 2 MB, an artifact's cap.
const (
	planImageMax  = 3 << 19
	planImageSide = 4096
)

// PlanButtonsAPI is the client level that sends a pick from a plan's page (POST
// /artifacts/{id}/answer): an older app gets the answers as text.
const PlanButtonsAPI = 5

// PlanPage is the page the apps show for a plan, or "" when its text isn't in the plan format
// (they show it as markdown then). Everything the plan says goes in as escaped text. live: the
// answers are buttons (the newest version, in an app that sends the pick).
func (e *Engine) PlanPage(ar *store.Artifact, live bool) string {
	d, _, unreadable := parsePlan(ar.Content)
	if unreadable {
		return ""
	}
	img := ""
	if d.Pic != nil && d.Pic.SHA != "" {
		img = e.planImage(d.Pic.SHA)
	}
	return renderPlan(d, ar, live, img)
}

func (e *Engine) planImageProblem(t *store.Thread, sha, prev string) string {
	shown, err := e.st.ThreadBlobs(t.ID)
	old, _, _ := parsePlan(prev)
	if err != nil || !shown[sha] && (old.Pic == nil || old.Pic.SHA != sha) {
		return "the screen's image isn't one of this chat's files: show it with attach first and use the image id it answers with"
	}
	b, err := e.st.Blob(sha)
	mime, w, h := e.blobImage(sha)
	switch {
	case err != nil || mime == "":
		return "the screen's file isn't a PNG, JPEG, GIF or WebP image"
	case b.Size > planImageMax || w > planImageSide || h > planImageSide:
		return fmt.Sprintf("the screen's image is %d KB, %d×%d (%d KB, %d a side): make it smaller and attach it again", b.Size>>10, w, h, planImageMax>>10, planImageSide)
	}
	return ""
}

// planImage is a plan's picture as a data: URL (a page loads nothing from outside), or "" when
// the file is gone or isn't one a plan may show (a user's own edit isn't checked on save).
func (e *Engine) planImage(sha string) string {
	mime, w, h := e.blobImage(sha)
	if st, err := os.Stat(e.BlobPath(sha)); err != nil || mime == "" || st.Size() > planImageMax || w > planImageSide || h > planImageSide {
		return ""
	}
	b, err := os.ReadFile(e.BlobPath(sha))
	if err != nil {
		return ""
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
}

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + one + "s"
}

func renderPlan(d *planDoc, ar *store.Artifact, live bool, img string) string {
	var b strings.Builder
	x := html.EscapeString
	// w writes a template, every %s argument escaped
	w := func(f string, a ...any) {
		for i := range a {
			if s, ok := a[i].(string); ok {
				a[i] = x(s)
			}
		}
		fmt.Fprintf(&b, f, a...)
	}
	level := func(l string) {
		w(`<i class="pp-dot"></i>%s`, upperFirst(l))
	}
	w("<!doctype html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n<meta name=\"switchboard-theme\" content=\"app\">\n<title>%s</title>\n<style>\n", ar.Title)
	b.WriteString(planCSS)
	b.WriteString("</style>\n</head>\n<body>\n<main class=\"pp\">\n")

	w(`<header class="pp-head"><div class="pp-kicker">`)
	if d.Status != "" {
		w(`<span class="pp-status">%s</span>`, d.Status)
	}
	w(`<span>Plan · v%d</span></div><h1>%s</h1><dl class="pp-facts">`, ar.Version, d.Title)
	if d.Effort != "" {
		w(`<div><dt>Effort</dt><dd>%s</dd></div>`, d.Effort)
	}
	if d.PRs != "" {
		n, note, _ := strings.Cut(d.PRs, ",")
		w(`<div><dt>Pull requests</dt><dd>%s <small>%s</small></dd></div>`, strings.TrimSpace(n), strings.TrimSpace(note))
	}
	if d.Risk != "" {
		w(`<div><dt>Risk</dt><dd class="pp-lvl-%s">`, planLevel(d.Risk))
		level(d.Risk)
		w(`</dd></div>`)
	}
	needs := "Nothing"
	if n := d.open(); n > 0 {
		needs = plural(n, "decision")
	}
	w(`<div><dt>Needs you</dt><dd>%s</dd></div></dl></header>`+"\n", needs)

	if d.What+d.Why+d.How != "" {
		w(`<section class="pp-short"><h2 class="pp-label">In short</h2><dl>`)
		for _, r := range [][2]string{{"What", d.What}, {"Why", d.Why}, {"How", d.How}} {
			if r[1] != "" {
				w(`<div><dt>%s</dt><dd>%s</dd></div>`, r[0], r[1])
			}
		}
		w("</dl></section>\n")
	}
	for q, a := range d.Asks {
		d.renderAsk(w, q, a, live)
	}

	w(`<div class="pp-main">` + "\n")
	if d.Pic != nil {
		d.Pic.render(w, img)
	}
	if len(d.Changes)+len(d.Out) > 0 {
		area := 0
		var areas []string
		for _, r := range d.Changes {
			area = max(area, utf8.RuneCountInString(r.A))
			if !containsFold(areas, r.A) {
				areas = append(areas, r.A)
			}
		}
		w(`<section class="pp-sec pp-chg" style="--a:%d"><header><h2>Changes</h2><span class="pp-count">%d</span><span class="pp-tot">%s</span></header><ul>`, min(area, 16), len(d.Changes), d.Effort)
		for _, r := range d.Changes {
			w(`<li class="pp-row"><span class="pp-area a%d">%s</span><span class="pp-t">%s</span><span class="pp-size"><b>%s</b>%s</span></li>`, indexFold(areas, r.A)%3, r.A, r.B, r.Size, r.Days)
		}
		w(`</ul>`)
		if len(d.Out) > 0 {
			w(`<div class="pp-out"><span class="pp-label">Not in this change</span>`)
			for _, o := range d.Out {
				w(`<span class="pp-chip">%s</span>`, o)
			}
			w(`</div>`)
		}
		w("</section>\n")
	}
	if d.NotesID != "" {
		detail := d.NotesDetail
		if detail == "" {
			detail = "For whoever builds it."
		}
		w(`<a class="pp-more" href="artifact:%s"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 22a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h8a2.4 2.4 0 0 1 1.704.706l3.588 3.588A2.4 2.4 0 0 1 20 8v12a2 2 0 0 1-2 2z"/><path d="M14 2v5a1 1 0 0 0 1 1h5"/><path d="M10 9H8"/><path d="M16 13H8"/><path d="M16 17H8"/></svg><div><b>%s</b><small>%s</small></div><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m9 18 6-6-6-6"/></svg></a>`+"\n", d.NotesID, d.NotesTitle, detail)
	}
	w("</div>\n<div class=\"pp-side\">\n")
	if len(d.Risks) > 0 {
		w(`<section class="pp-sec pp-risk"><header><h2>Risks</h2><span class="pp-count">%d</span></header><ul>`, len(d.Risks))
		for _, r := range d.Risks {
			w(`<li class="pp-row"><span class="pp-lvl pp-lvl-%s">`, planLevel(r.A))
			level(r.A)
			w(`</span><span class="pp-t">%s<small>%s</small></span></li>`, r.B, r.C)
		}
		w("</ul></section>\n")
	}
	if len(d.Proof) > 0 {
		w(`<section class="pp-sec pp-proof"><header><h2>Proof</h2><span class="pp-count">%d</span></header><ul>`, len(d.Proof))
		for _, r := range d.Proof {
			w(`<li class="pp-row"><i class="pp-ring"></i><span class="pp-t">%s</span><span class="pp-ev">%s</span></li>`, r.A, upperFirst(r.B))
		}
		w("</ul></section>\n")
	}
	w("</div>\n</main>\n")
	if live && d.open() > 0 {
		b.WriteString("<script>\n" + planJS + "</script>\n")
	}
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

func planLevel(l string) string {
	if l = strings.ToLower(l); l == "low" || l == "high" {
		return l
	}
	return "medium"
}

func indexFold(ss []string, s string) int {
	for i := range ss {
		if strings.EqualFold(ss[i], s) {
			return i
		}
	}
	return -1
}

func containsFold(ss []string, s string) bool { return indexFold(ss, s) >= 0 }

func (d *planDoc) renderAsk(w func(string, ...any), q int, a planAsk, live bool) {
	head, hint := "Needs your answer", "Pick one. Your answer goes to the chat as your message."
	if a.Answer >= 0 {
		head, hint = "Answered", "Your answer went to the chat. To change it, say so there."
	} else if !live {
		hint = "Answer in the chat."
	}
	w(`<section class="pp-ask"><div><span class="pp-label">%s</span><h2>%s</h2>`, head, a.Q)
	w(`<p class="pp-hint">%s</p></div><div class="pp-opts n%d">`, hint, len(a.Opts))
	for i, o := range a.Opts {
		tag, cls, badge, attr := "div", "", "", ""
		switch {
		case a.Answer == i:
			cls, badge = " picked", "Your answer"
		case a.Answer >= 0:
			cls = " off"
		case o.Rec:
			cls, badge = " rec", "Recommended"
		}
		if live && a.Answer < 0 {
			tag, attr = "button", fmt.Sprintf(` type="button" data-q="%d" data-a="%d"`, q, i)
		}
		w(`<`+tag+` class="pp-opt`+cls+`"`+attr+`><b>%s`, o.Label)
		if badge != "" {
			w(` <span class="pp-rec">%s</span>`, badge)
		}
		w(`</b><small>%s</small></`+tag+`>`, o.Why)
	}
	w("</div></section>\n")
}

func (p *planPic) render(w func(string, ...any), img string) {
	w(`<section class="pp-sec pp-pic"><header><h2>%s</h2><span class="pp-count">%s</span>`, p.Title, upperFirst(p.Kind))
	switch p.Kind {
	case "diagram":
		for _, b := range p.Boxes {
			if b.New {
				w(`<span class="pp-key"><i></i>Changes in this plan</span>`)
				break
			}
		}
		cls := "pp-dg"
		if len(p.Steps) > 4 { // (side by side they'd be too narrow to read)
			cls += " tall"
		}
		w(`</header><div class="`+cls+`" style="--n:%d">`, len(p.Steps))
		for i, step := range p.Steps {
			if i > 0 {
				w(`<i class="pp-ar"></i>`)
			}
			w(`<div class="pp-fan">`)
			for _, n := range step {
				b, cls := p.Boxes[n], "pp-n"
				if b.New {
					cls += " new"
				}
				w(`<div class="`+cls+`"><b>%s</b><small>%s</small></div>`, b.Name, b.Detail)
			}
			w(`</div>`)
		}
		w(`</div>`)
	case "chart":
		w(`</header><div class="pp-bars">`)
		top := 0.0
		for _, r := range p.Bars {
			n, _, _ := planNumber(r.B)
			top = max(top, n)
		}
		for _, r := range p.Bars {
			share := 0.0
			if n, _, _ := planNumber(r.B); top > 0 {
				share = 100 * n / top
			}
			w(`<b>%s</b><i style="--v:%.1f%%"></i><span>%s</span>`, r.A, share, r.B)
		}
		w(`</div>`)
	case "screen":
		w(`</header><figure class="pp-shot">`)
		if img != "" {
			w(`<img class="pp-img" src="%s" alt="%s">`, img, p.Title)
		} else {
			w(`<div class="pp-img gone">This picture is no longer available.</div>`)
		}
		if p.Caption != "" {
			w(`<figcaption>%s</figcaption>`, p.Caption)
		}
		w(`</figure>`)
	}
	w("</section>\n")
}

var planNumberRe = lazyRegexp(`^(\D*?)[~≈<>\s]*(\d+(?:[.,]\d+)?)(?:\s*[–-]\s*(\d+(?:[.,]\d+)?))?(\D*)$`)

// planNumber is what a bar's value is drawn as and its unit: "7–10 d" is 10, d. "1.200" isn't one:
// 1.2 or 1200, by the reader's language.
func planNumber(s string) (n float64, unit string, ok bool) {
	m := planNumberRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil || strings.ContainsAny(m[1], "-−–—‐‑") { // (a bar has no length below 0)
		return 0, "", false
	}
	for _, x := range m[2:4] {
		if x == "" {
			continue
		}
		whole, frac, _ := strings.Cut(strings.ReplaceAll(x, ",", "."), ".")
		if len(frac) == 3 && strings.Trim(whole, "0") != "" {
			return 0, "", false
		}
		v, err := strconv.ParseFloat(whole+"."+frac, 64)
		if err != nil {
			return 0, "", false
		}
		n = max(n, v)
	}
	return n, strings.TrimSpace(m[1]) + strings.TrimSpace(m[4]), true
}

// sameUnit: the same word, or one with a plural's ending (day and days, Tag and Tage).
func sameUnit(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	end, ok := strings.CutPrefix(b, a)
	word := utf8.RuneCountInString(a) >= 3 && !strings.ContainsFunc(a, func(r rune) bool { return !unicode.IsLetter(r) })
	return a == b || ok && word && slices.Contains([]string{"s", "es", "e", "n", "en"}, end)
}

// shapeArtifact is what an artifact's content is stored as, or why it isn't: a plan over
// its budget or out of its format is sent back, every time (planparse.go); a canvas source is
// checked and built into its page (canvaspage.go).
func (e *Engine) shapeArtifact(t *store.Thread, kind, content, prev string) (string, error) {
	if kind == store.VideoKind { // (only video_deliver writes one: video.go)
		return "", errVideoPage
	}
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("no content: give the artifact's content (or file, a file in your workspace that holds it)")
	}
	switch {
	case kind == "plan":
		d, probs, _ := parsePlan(content)
		if q := planForged(d, prev); q != "" {
			probs = append(probs, fmt.Sprintf("%q has an answer (`= …`) the user didn't give: only their pick writes one, and its question stays as they answered it", clip(q, 60)))
		}
		if d.Pic != nil && d.Pic.SHA != "" {
			if why := e.planImageProblem(t, d.Pic.SHA, prev); why != "" {
				probs = append(probs, why)
			}
		}
		if len(probs) > 0 {
			return "", fmt.Errorf("plan not saved: %s. Cut it, or for larger work move the rest to a markdown artifact titled \"Implementation notes: …\", and send the plan again. A report, spec, review or notes isn't a plan: kind markdown.\n\n%s",
				strings.Join(probs, " · "), planFormat)
		}
		return content, nil
	case kind == "html" && isCanvasSource(content):
		content, err := keepDesign(content, prev)
		if err != nil {
			return "", err
		}
		if p := checkCanvas(content); p != "" {
			return "", fmt.Errorf("canvas not saved: %s", p)
		}
		page := expandCanvas(content)
		if len(page) > store.MaxArtifactSize {
			why := "" // (the viewer the page adds, and its design CSS, count too)
			copies := 0
			for _, m := range canvasCopiesRe.FindAllStringIndex(page, -1) {
				copies += m[1] - m[0]
			}
			if copies > len(page)/10 {
				why = fmt.Sprintf("%d KB of it are the copies of the icons and gradients each artboard uses, so use fewer or simpler ones, or ", copies>>10)
			}
			return "", fmt.Errorf("canvas not saved: the page it builds is %d KB, over the %d MB an artifact holds: %ssplit it into two canvases", len(page)>>10, store.MaxArtifactSize>>20, why)
		}
		return page, nil
	}
	return content, nil
}
