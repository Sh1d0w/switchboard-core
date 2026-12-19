package core

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
	"github.com/Sh1d0w/switchboard-core/runner"
)

//go:embed pages/plan.css
var planCSS string

//go:embed pages/plan.js
var planJS string

// The visual blocks and the Lucide icons they draw with, shared with the runner's graphics
// (runner/graphic: icons.js, blocks.js, blocks.css).
var planIcons, planBlocksJS, planBlocksCSS = runnerFile("graphic/icons.js"), runnerFile("graphic/blocks.js"), runnerFile("graphic/blocks.css")

func runnerFile(name string) string {
	b, err := runner.Files.ReadFile(name)
	if err != nil {
		panic("runner/" + name + " isn't embedded: " + err.Error())
	}
	return string(b)
}

// PlanPage is the page the apps show for a plan: its markdown, rendered in the page by
// Switchboard's own renderer (pages/plan.js) into a structured, interactive document: a
// header, a card per "##" section with a contents list, callouts, tables with state pills
// and effort totals, flows, stats, timelines and tick-able task lists. The markdown goes
// in as JSON (Go escapes "<", so nothing in it can end the script); the page runs nothing
// the plan says.
func PlanPage(title, markdown string) string { return PlanPageAt(title, markdown, 0, "") }

// PlanPageAt is PlanPage for one version of the artifact: its header names the version, and
// "edited by you" when author is "user".
func PlanPageAt(title, markdown string, version int, author string) string {
	src, _ := json.Marshal(markdown)
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	b.WriteString("<meta name=\"switchboard-theme\" content=\"app\">\n<title>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</title>\n<style>\n")
	b.WriteString(planCSS)
	b.WriteString(planBlocksCSS)
	b.WriteString("</style>\n</head>\n<body>\n<div class=\"sbp\" id=\"sb-plan\"")
	if version > 0 {
		fmt.Fprintf(&b, " data-version=\"%d\"", version)
	}
	if author == "user" {
		b.WriteString(" data-by=\"user\"")
	}
	b.WriteString("></div>\n<script type=\"application/json\" id=\"sb-plan-json\">")
	b.Write(src)
	b.WriteString("</script>\n<script>\n(function(){var j=document.getElementById('sb-plan-json');var s=document.createElement('script');s.type='text/plain';s.id='sb-plan-src';s.textContent=JSON.parse(j.textContent);document.body.appendChild(s);})();\n")
	b.WriteString(planIcons)
	b.WriteString("\n")
	b.WriteString(planBlocksJS)
	b.WriteString("\n")
	b.WriteString(planJS)
	b.WriteString("</script>\n</body>\n</html>\n")
	return b.String()
}

// planFormat: the plan-format system skill's text (skills/plan-format.md), sent back with a plan
// that misses it.
var planFormat = systemSkills["plan-format"].Body

// planShort: a plan shorter than this is checked only for HTML
const planShort = 1500

// planRetry: how long after a plan was sent back the next one from that chat is saved as it
// comes (improved or insisted on: never a loop).
const planRetry = 15 * time.Minute

var (
	planSectionRe = lazyRegexp(`(?m)^##\s+(.+)$`)
	planSummaryRe = lazyRegexp(`(?i)^\s*(\d+[.)]?\s*)?(summary|tl;?dr|overview|at a glance|executive summary|zusammenfassung|überblick|résumé|resumen|resumo|sommario|riepilogo|samenvatting|sammanfattning|podsumowanie|shrnutí|резюме|обобщение|обзор|кратко|概要|摘要|要約|요약)`)
	// HTML a page would show as text: a lowercase tag as a word of its own (not Promise<Section>),
	// outside code (planCodeRe)
	planHTMLRe = lazyRegexp(`(^|[^\w])<(div|span|table|section|p|style|script|img|iframe|font|center)(\s|>|/)|(?i:<br\s*/?>)`)
	planCodeRe = lazyRegexp("(?s)```.*?(```|$)|~~~.*?(~~~|$)|`[^`\n]*`")

	// One line of a plan, as pages/plan.js reads it: a list item's marker; a line that ends a
	// paragraph (a heading, a fence, a quote, a table row, a list item); a fence; a rule; a
	// fenced block it draws as a visual.
	planMarkerRe  = lazyRegexp(`^\s*(?:[-*+]|\d+[.)])[ \t]+`)
	planParaEndRe = lazyRegexp("^\\s*(#{1,6}\\s|```|~~~|>|\\|.*\\|\\s*$|(?:[-*+]|\\d+[.)])[ \\t]+)")
	planFenceRe   = lazyRegexp("^\\s*(```+|~~~+)\\s*([\\w-]*)")
	planRuleRe    = lazyRegexp(`^\s*(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	planVisuals   = map[string]bool{"stats": true, "metrics": true, "kpis": true, "flow": true, "process": true, "steps": true, "timeline": true,
		"phases": true, "milestones": true, "roadmap": true, "cards": true, "swatches": true, "colors": true, "colours": true, "compare": true,
		"versus": true, "bars": true, "chart": true, "layers": true, "stack": true, "architecture": true, "diagram": true, "system": true}
	// fences a model writes for a diagram that a plan page doesn't draw (it shows them as code)
	planUndrawn = map[string]bool{"mermaid": true, "flowchart": true, "graph": true, "gantt": true, "sequence": true,
		"infographic": true, "plantuml": true, "dot": true}
	planArrowRe = lazyRegexp(`->|→|=>`)
	// a diagram's arrows (blocks.js FENCES.diagram: "..>" too), and the lines that make an
	// architecture or system block a diagram instead of layers (blocks.js FENCES.architecture)
	planDiagramArrowRe = lazyRegexp(`->|→|=>|\.\.>`)
	planDrawnRe        = lazyRegexp(`(?i)->|→|^\s*[a-z]+\s*:`)
	planLaneRe         = lazyRegexp("^\\s*[^:>|`]{1,40}:\\s+")
	// the title of a plan that holds evidence (plan-format: "Research notes: …"): tables and quotes, no visual needed
	planNotesRe = lazyRegexp(`(?im)\A\s*#\s+.*\b(notes|evidence|research|sources|appendix|findings)\b`)
)

// Past these a run of text is a wall: a paragraph, and one list item with the lines under it.
const (
	planParaMax = 600
	planItemMax = 1000
)

// planProblems: where a plan's markdown misses the plan format (pages/plan-format.md).
func planProblems(md string) []string {
	var probs []string
	prose := planCodeRe.ReplaceAllString(md, "") // (code shows as code: any HTML in it is fine)
	if utf8.RuneCountInString(md) < planShort {  // (a short plan is no wall of text: only what would show wrong)
		if planHTMLRe.MatchString(prose) {
			probs = append(probs, "it has HTML, which shows as text: use markdown and the blocks")
		}
		return probs
	}
	secs := planSectionRe.FindAllStringSubmatch(md, -1)
	switch {
	case len(secs) == 0:
		probs = append(probs, "it has no `##` sections")
	case !planSummaryRe.MatchString(secs[0][1]) && !planShortFirst(md):
		probs = append(probs, fmt.Sprintf("its first section is %q, not the summary", strings.TrimSpace(secs[0][1])))
	}
	if planHTMLRe.MatchString(prose) {
		probs = append(probs, "it has HTML, which shows as text: use markdown and the blocks")
	}
	paras, items, structured := planWalls(md)
	if !structured {
		probs = append(probs, "it's all prose: no list, table, quote, block (stats, flow, timeline, cards) or callout")
	}
	cells := 0
	for _, l := range strings.Split(md, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "|") {
			for _, c := range strings.Split(strings.Trim(l, "|"), "|") {
				if len(strings.Fields(c)) > 40 {
					cells++
				}
			}
		}
	}
	if paras > 0 {
		probs = append(probs, fmt.Sprintf("%d paragraph(s) over %d characters: make them bullets or a table", paras, planParaMax))
	}
	if items > 0 {
		probs = append(probs, fmt.Sprintf("%d list item(s) over %d characters: one idea per item, so split them or make a table", items, planItemMax))
	}
	if cells > 0 {
		probs = append(probs, fmt.Sprintf("%d table cell(s) over 40 words: keep a cell to a phrase, details in a callout or the notes", cells))
	}
	probs = append(probs, planBlockProblems(md)...)
	if n := utf8.RuneCountInString(md); n > 30000 {
		probs = append(probs, fmt.Sprintf("%d characters: keep it under 30,000: split it in two", n))
	}
	return probs
}

// planWalls reads a plan line by line as pages/plan.js lays it out, and counts the walls of text
// on the page: paragraphs over planParaMax and list items (a marker's line and the indented lines
// under it) over planItemMax. A quote, a table, a heading and code are no wall. structured: it
// has a list, a table, a quote or callout, or a visual block, outside code.
func planWalls(md string) (paras, items int, structured bool) {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	fence := ""              // the open fence's marker
	para, inPara := 0, false // the open paragraph's length in characters
	item, inList := 0, false // the open list item's length
	ordered := false         // the open list is numbered
	endPara := func() {
		if inPara && para > planParaMax {
			paras++
		}
		para, inPara = 0, false
	}
	endItem := func() {
		if inList && item > planItemMax {
			items++
		}
		item = 0
	}
	endList := func() { endItem(); inList = false }
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }
	numbered := func(marker string) bool { return strings.ContainsAny(marker, "0123456789") }
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if fence != "" { // (code: plan.js closes it at a line that starts with its marker)
			if strings.HasPrefix(t, fence) {
				fence = ""
			}
			continue
		}
		if t == "" {
			endPara()
			if inList { // (plan.js goes on with the list after a blank line when an item or an indented line follows)
				next := ""
				if i+1 < len(lines) {
					next = lines[i+1]
				}
				m := planMarkerRe.FindString(next)
				item := m != "" && (indent(next) > 0 || numbered(m) == ordered) // (an unindented one: of the same kind)
				if !item && (indent(next) < 2 || strings.TrimSpace(next) == "") {
					endList()
				}
			}
			continue
		}
		if f := planFenceRe.FindStringSubmatch(l); f != nil {
			endPara()
			if planVisuals[strings.ToLower(f[2])] {
				structured = true
			}
			if inList && indent(l) < 2 {
				endList()
			}
			fence = f[1]
			continue
		}
		if inList {
			if m := planMarkerRe.FindString(l); m != "" {
				endItem()
				item = utf8.RuneCountInString(strings.TrimSpace(l[len(m):]))
				continue
			}
			if indent(l) >= 2 {
				item += 1 + utf8.RuneCountInString(t)
				continue
			}
			endList()
		}
		if inPara {
			if !planParaEndRe.MatchString(l) {
				para += 1 + utf8.RuneCountInString(t)
				continue
			}
			endPara()
		}
		switch {
		case strings.HasPrefix(t, "#") && planParaEndRe.MatchString(l), planRuleRe.MatchString(l):
		case strings.HasPrefix(t, ">"), strings.HasPrefix(t, "|") && strings.HasSuffix(t, "|"):
			structured = true
		case planMarkerRe.MatchString(l):
			m := planMarkerRe.FindString(l)
			structured, inList, ordered = true, true, numbered(m)
			item = utf8.RuneCountInString(strings.TrimSpace(l[len(m):]))
		default:
			para, inPara = utf8.RuneCountInString(t), true
		}
	}
	endPara()
	endList()
	return paras, items, structured
}

// planVisualsFrom: a long plan this many characters long has at least one visual block
const planVisualsFrom = 6000

// planBlockProblems: the fenced blocks pages/plan.js would draw wrong or not at all: a flow line
// with one step (no arrow: one box), a diagram fence it shows as code (mermaid…), and a long plan
// with no visual at all (but one of evidence: planNotesRe).
func planBlockProblems(md string) []string {
	var probs []string
	visuals, single, unlinked := 0, 0, 0
	undrawn := map[string]bool{}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		f := planFenceRe.FindStringSubmatch(lines[i])
		if f == nil {
			continue
		}
		lang := strings.ToLower(f[2])
		var body []string
		for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), f[1]); i++ {
			if strings.TrimSpace(lines[i]) != "" {
				body = append(body, lines[i])
			}
		}
		switch {
		case planUndrawn[lang]:
			undrawn[lang] = true
		case planVisuals[lang]:
			visuals++
			// (a steps block is a flow only when no line has fields: plan.js)
			flow := lang == "flow" || lang == "process"
			if lang == "steps" {
				flow = true
				for _, l := range body {
					if strings.Contains(l, "|") {
						flow = false
					}
				}
				flow = flow && planArrowRe.MatchString(strings.Join(body, "\n"))
			}
			for _, l := range body {
				if flow && !planArrowRe.MatchString(planLaneRe.ReplaceAllString(l, "")) {
					single++
				}
			}
			// a diagram is things and arrows between them, inside its fence (blocks.js: an
			// arrow line has no ":" before its arrow; "kind: Name :: a -> b" is a thing)
			diagram := lang == "diagram"
			if lang == "architecture" || lang == "system" {
				for _, l := range body {
					if planDrawnRe.MatchString(l) && !strings.Contains(l, "|") {
						diagram = true
					}
				}
			}
			if diagram {
				arrows := false
				for _, l := range body {
					if loc := planDiagramArrowRe.FindStringSubmatchIndex(l); loc != nil && !strings.Contains(l[:loc[0]], ":") {
						arrows = true
					}
				}
				if !arrows {
					unlinked++
				}
			}
		}
	}
	if single > 0 {
		probs = append(probs, fmt.Sprintf("%d flow line(s) with one step: a flow line is `Lane: step -> step -> step` (a list of things is a `cards` or `steps` block)", single))
	}
	if unlinked > 0 {
		probs = append(probs, fmt.Sprintf("%d diagram block(s) without arrows: put the `A -> B : label` lines inside the fence, after the `kind: Name` lines", unlinked))
	}
	if len(undrawn) > 0 {
		names := make([]string, 0, len(undrawn))
		for n := range undrawn {
			names = append(names, "```"+n)
		}
		sort.Strings(names)
		probs = append(probs, fmt.Sprintf("%s isn't drawn on a plan page (it shows as code): use the blocks (flow, steps, timeline, compare, bars, layers, cards, stats, diagram)", strings.Join(names, ", ")))
	}
	if visuals == 0 && utf8.RuneCountInString(md) >= planVisualsFrom && !planNotesRe.MatchString(md) {
		probs = append(probs, "no visual block in a long plan: show the process as a flow or steps, the dates as a timeline, the numbers as stats or bars, the choice as compare or cards")
	}
	return probs
}

// planShortFirst: the first section is short enough to be the summary, whatever its heading
// says (a plan in another language).
func planShortFirst(md string) bool {
	locs := planSectionRe.FindAllStringIndex(md, 2)
	if len(locs) == 0 {
		return false
	}
	end := len(md)
	if len(locs) > 1 {
		end = locs[1][0]
	}
	return utf8.RuneCountInString(strings.TrimSpace(md[locs[0][1]:end])) <= 900
}

// shapeArtifact is what an artifact's content is stored as, or why it isn't: a plan that
// misses the format is sent back once with the format (planProblems); a canvas source is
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
		probs := planProblems(content)
		if len(probs) == 0 {
			e.planRefused.Delete(t.ID)
			return content, nil
		}
		if at, ok := e.planRefused.Load(t.ID); ok && time.Since(at.(time.Time)) < planRetry {
			return content, nil // (sent back once in this while: saved as it is)
		}
		e.planRefused.Store(t.ID, time.Now())
		return "", fmt.Errorf("plan not saved: %s. Rewrite it in the plan format below and send it again (sent as it is again, it's saved as it is).\n\n%s",
			strings.Join(probs, "; "), planFormat)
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
