package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"regexp"
	"strings"
	"testing"

	"fmt"
	"github.com/Sh1d0w/switchboard-core/internal/store"
	"html"
	"path/filepath"
)

// planExample is the plan the plan-format skill shows, which agents copy.
func planExample(t *testing.T) string {
	t.Helper()
	_, ex, _ := strings.Cut(systemSkills["plan-format"].Body, "````markdown\n")
	ex, _, ok := strings.Cut(ex, "\n````")
	if !ok {
		t.Fatal("the plan-format skill has no example")
	}
	return ex + "\n"
}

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
	d, probs, _ := parsePlan(string(b))
	t.Log(d.words, probs)
	if err := os.WriteFile(out, []byte(renderPlan(d, &store.Artifact{Title: d.Title, Version: 1}, true, "")), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPlanBudget(t *testing.T) {
	ex := planExample(t)
	if d, p, _ := parsePlan(ex); len(p) != 0 {
		t.Fatalf("the skill's example is refused: %v", p)
	} else if d.words < 100 || d.words > planWordsMax {
		t.Errorf("the example has %d words", d.words)
	}
	row := func(s string, n int) string { return strings.Repeat(s+"\n", n) }
	for _, c := range []struct{ name, old, new, want string }{
		{"words", "It would write into an agent's workspace, which this rules out.", strings.Repeat("word ", 300), "words (300)"},
		{"In short", "What: Attach", "What: " + strings.Repeat("word ", 40) + "Attach", "words in In short (40)"},
		{"another section", "## Risks", "## Background\nSome history.\n\n## Risks", "4 allowed: Decide, Changes, Risks, Proof; not Background"},
		{"two pictures", "## Changes", "## Picture\nchart: Effort\nCore | 3 d\nApps | 1 d\n\n## Changes", "2 pictures (1)"},
		{"seven boxes", "Both apps -> Server", "A :: a\nB :: b\nC :: c\nBoth apps -> A -> B -> C -> Server", "7 boxes in the diagram (6)"},
		{"a long box", "Pick, paste or drop a file", "Pick, paste or drop a file into the message box of either app", "words (10)"},
		{"changes", "out:", row("Core | One more | S · 1 d", 5) + "out:", "8 changes (7)"},
		{"a long change", "The same composer, the same rules", "The same composer with the same rules and the same limits as the desktop", "change 3 has 14 words (10)"},
		{"risks", "low | Documents", row("low | More | Guard.", 3) + "low | Documents", "5 risks (4)"},
		{"proof", "Desktop: attach", row("Another check | transcript", 4) + "Desktop: attach", "6 checks in Proof (5)"},
		{"questions", "## Picture", row("? Another?\n- A (recommended) :: a\n- B :: b", 2) + "\n## Picture", "3 questions (2)"},
		{"no recommendation", " (recommended)", "", "it has 2, 0 recommended"},
		{"one answer", "- Build as a follow-up :: Its own card field and approval text, once this has shipped.\n", "", "needs 2 or 3 answers"},
		{"a long label", "M · 1–2 d\nAndroid", "M · 1–2 d if the server part lands first\nAndroid", "a size has 8 words (5)"},
		{"a path", "Reuse chat uploads", "Reuse internal/core/uploads.go", "1 file paths (0)"},
		{"a file and line", "Reuse chat uploads", "Reuse Makefile.am:12", "1 file paths (0)"},
		{"a path with a dotted folder", "Reuse chat uploads", "Reuse ../foo/bar.yml, my.app/config.yaml and src/App.js", "3 file paths (0)"},
		{"a function", "Reuse chat uploads", "Reuse PutBlob()", "1 function names (0)"},
		{"code marks", "Reuse chat uploads", "Reuse `chat` uploads", "2 code, bold or link marks"},
		{"a fence", "## Changes\n", "## Changes\n```mermaid\ngraph TD\n```\n", "no code blocks"},
		{"no size", "M · 1–2 d\nAndroid", "soon\nAndroid", "ends in a size"},
		{"no risk level", "Risk: medium", "Risk: some", "`Risk:` low, medium or high"},
		{"no Proof", "## Proof", "## Risks", "rows in Proof"},
		{"an empty section", "medium | Images are resent on every step | Capped at 4 and counted in the estimate.\nlow | Documents need Docker on the server | Without it, Operator says why.\n", "", "Risks is empty"},
		{"an unknown box", "-> File store", "-> Disk", `"Disk"`},
		{"two What lines", "Why: Operator", "What: Something else.\nWhy: Operator", "its line is there twice"},
		{"two Status lines", "Effort: 9", "Status: Draft\nEffort: 9", "its line is there twice"},
		{"the same answer twice", "- Build as a follow-up", "- leave out", "each needs a different label"},
		{"the same question twice", "## Picture", "? Should files also travel on the cards that start an agent?\n- A (recommended) :: a\n- B :: b\n\n## Picture", "asked twice"},
		{"glued words", "It would write into", strings.Repeat("a—b/c\u200bd", 80) + " into", "words (300)"},
		{"a box left out", "-> File store, Model provider", "-> File store", `leaves out the box "Model provider"`},
	} {
		if !strings.Contains(ex, c.old) {
			t.Fatalf("%s: the example has no %q", c.name, c.old)
		}
		_, p, _ := parsePlan(strings.Replace(ex, c.old, c.new, 1))
		if !strings.Contains(strings.Join(p, " · "), c.want) {
			t.Errorf("%s: %v, want %q", c.name, p, c.want)
		}
	}
	for _, ok := range []string{"Reuse Node.js and README.md, 24/7, and/or v1.2.3", "Reuse https://example.com/docs/index.html", "Next.js/Node.js at 9 a.m./p.m., e.g./i.e. any", "React/Next.js"} {
		if _, p, _ := parsePlan(strings.Replace(ex, "Reuse chat uploads", ok, 1)); len(p) != 0 {
			t.Errorf("%q: %v", ok, p)
		}
	}
}

// 300 words pass, 301 don't.
func TestPlanWordLimit(t *testing.T) {
	ex := planExample(t)
	d, _, _ := parsePlan(ex)
	pad := func(n int) string {
		return strings.Replace(ex, "which this rules out.", "which this rules out."+strings.Repeat(" word", n), 1)
	}
	if _, p, _ := parsePlan(pad(planWordsMax - d.words)); len(p) != 0 {
		t.Errorf("300 words: %v", p)
	}
	if _, p, _ := parsePlan(pad(planWordsMax - d.words + 1)); len(p) != 1 || p[0] != "301 words (300)" {
		t.Errorf("301 words: %v", p)
	}
	for s, want := range map[string]int{"": 0, "a · b | c": 3, "9–14 days": 2, "don't stop": 2, "— → 5": 1, "これは計画です": 4, "Кратко и ясно": 3, "and/or": 2, "2.5 s, v1.2.3, follow-up": 4,
		"one,two;three(four)five|six": 6, "a.b.c.d.e": 5, "state-of-the-art": 4, "2,5 Tage": 2, "日本語-日本語-日本語-日本語": 8, "یک می‌روم": 2} {
		if n := planWords(s); n != want {
			t.Errorf("%q: %d words, want %d", s, n, want)
		}
	}
}

func TestPlanPageShows(t *testing.T) {
	ar := &store.Artifact{ID: "ar_1", Title: "a</title><script>x()</script>", Version: 3, Kind: "plan"}
	e := newTestEngine(t)
	ar.Content = strings.Replace(planExample(t), "Reuse chat uploads", "<script>alert(1)</script> Reuse", 1)
	p := e.PlanPage(ar, true)
	order := []string{"Plan · v3", "1 decision", ">In short<", "Needs your answer", ">Recommended<", ">How a file travels<", ">Changes<", "Not in this change", `href="artifact:ar_5d02c7e1a4"`, ">Risks<", ">Proof<"}
	at := 0
	for _, s := range order {
		n := strings.Index(p[at:], s)
		if n < 0 {
			t.Fatalf("no %q after %q", s, p[max(0, at-40):at])
		}
		at += n
	}
	if strings.Contains(p, "<script>x()") || strings.Contains(p, "<script>alert") {
		t.Error("the plan's text runs in its page")
	}
	if n := strings.Count(p, "<button"); n != 2 {
		t.Errorf("%d answer buttons", n)
	}
	// an older app, or an older version: the answers without buttons, no script
	if p := e.PlanPage(ar, false); strings.Contains(p, "<button") || strings.Contains(p, "<script") || !strings.Contains(p, "Answer in the chat.") {
		t.Error("a page that can't send an answer has buttons")
	}
	// another shape has no page: the apps show its markdown
	for _, md := range []string{"# Old plan\n\n## Summary\n- A bullet\n\n## Steps\n| a | b |\n|---|---|\n", "# Just a title", ""} {
		if e.PlanPage(&store.Artifact{Kind: "plan", Content: md}, true) != "" {
			t.Errorf("%q has a plan page", md)
		}
	}
	ar.Content = strings.Replace(planExample(t), regexp.MustCompile(`(?s)diagram:.*?\n\n`).FindString(ar.Content), "chart: Effort by app\nCore | 7–10 d\nDesktop | 1–2 d\n\n", 1)
	if p := e.PlanPage(ar, true); !strings.Contains(p, "--v:100.0%") || !strings.Contains(p, "--v:20.0%") {
		t.Error("the bars aren't drawn to the largest value")
	}
}

// A bar is as long as its number, however the language writes it; one it can't tell is refused.
func TestPlanNumber(t *testing.T) {
	for s, want := range map[string]struct {
		n    float64
		unit string
	}{"2,5 s": {2.5, "s"}, "0,75 s": {.75, "s"}, "0.125 s": {.125, "s"}, "1200 €": {1200, "€"}, "$12": {12, "$"}, "7–10 d": {10, "d"},
		"~3 days": {3, "days"}, "1 day": {1, "day"}, "240 ms": {240, "ms"}, "1.5k": {1.5, "k"}, "40": {40, ""}} {
		if n, unit, ok := planNumber(s); !ok || n != want.n || unit != want.unit {
			t.Errorf("%q: %v %q %v", s, n, unit, ok)
		}
	}
	for _, s := range []string{"1.200 €", "1,200", "1 200", "1.2.3", "-5 ms", "−5 ms", "-$5", "–20%", "soon", ""} {
		if n, _, ok := planNumber(s); ok {
			t.Errorf("%q is drawn as %v", s, n)
		}
	}
	ex := planExample(t)
	diagram := regexp.MustCompile(`(?s)diagram:.*?\n\n`).FindString(ex)
	if _, p, _ := parsePlan(strings.Replace(ex, diagram, "chart: Start\nNow | 1.8 s\nNew | 240 ms\n\n", 1)); !strings.Contains(strings.Join(p, " · "), "bars compare one unit") {
		t.Errorf("two units in one chart: %v", p)
	}
	for _, c := range []struct {
		a, b string
		same bool
	}{{"day", "days", true}, {"Tage", "Tag", true}, {"s", "ms", false}, {"Mb", "MB", false}, {"", "k", false}, {"€", "€k", false}, {"EUR", "EURk", false}, {"req", "req/s", false}, {"₽", "₽k", false}, {"Woche", "Wochen", true}, {"s", "s", true}} {
		if sameUnit(c.a, c.b) != c.same {
			t.Errorf("%q and %q", c.a, c.b)
		}
	}
}

func planPNG(t *testing.T, w, h int, noise bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if noise {
		x := uint32(1)
		for i := range img.Pix {
			x = x*1664525 + 1013904223
			img.Pix[i] = byte(x >> 24)
		}
	} else {
		img.Set(0, 0, color.White)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A plan's screen: only an image this chat showed, inert and within the cap; in the page as data,
// the same after its chat's file is asked for again; a gone file says so.
func TestPlanScreen(t *testing.T) {
	a := newAdvisorSetup(t)
	th, _ := a.e.st.Thread(a.lead.ID)
	diagram := regexp.MustCompile(`(?s)diagram:.*?\n\n`).FindString(planExample(t))
	plan := func(sha string) string {
		return strings.Replace(planExample(t), diagram, "screen: The composer\nimage: "+sha+"\ncaption: Three files above the input.\n\n", 1)
	}
	attach := func(name string, data []byte) (sha, said string) {
		b, err := a.e.PutBlob(a.p.ID, name, data)
		if err != nil {
			t.Fatal(err)
		}
		return b.SHA, a.e.showMedia(th, b, "", "", nil, "")
	}
	good, said := attach("shot.png", planPNG(t, 40, 30, false))
	if !strings.Contains(said, good) {
		t.Errorf("attach doesn't give the image id: %q", said)
	}
	content, err := a.e.shapeArtifact(th, "plan", plan(good), "")
	if err != nil {
		t.Fatal(err)
	}
	ar := &store.Artifact{ID: "ar_1", Kind: "plan", Version: 1, Content: content}
	if p := a.e.PlanPage(ar, true); !strings.Contains(p, `<img class="pp-img" src="data:image/png;base64,`) || !strings.Contains(p, "Three files above the input.") {
		t.Error("the picture isn't in the page")
	}
	svg, said := attach("x.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`))
	if strings.Contains(said, svg) {
		t.Error("attach offers an SVG as a plan's picture")
	}
	big, _ := attach("big.png", planPNG(t, 800, 700, true))
	wide, _ := attach("wide.png", planPNG(t, planImageSide+1, 1, false))
	other, err := a.e.PutBlob(a.p.ID, "other.png", planPNG(t, 9, 9, false))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string][2]string{"svg": {svg, "isn't a PNG"}, "over 1.5 MB": {big, "make it smaller"}, "too wide": {wide, "make it smaller"},
		"never shown here": {other.SHA, "isn't one of this chat's files"}, "no such file": {strings.Repeat("a", 64), "isn't one of this chat's files"}} {
		if _, err := a.e.shapeArtifact(th, "plan", plan(c[0]), ""); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a user's own edit isn't checked on save: the page still never shows such a file
	for _, sha := range []string{svg, big, wide, strings.Repeat("a", 64)} {
		ar.Content = plan(sha)
		if p := a.e.PlanPage(ar, true); strings.Contains(p, "<img") || !strings.Contains(p, "no longer available") {
			t.Errorf("a picture a plan can't have is in the page: %s", sha)
		}
	}
	// naming an image in the text of one version doesn't let the next one show it
	named := strings.Replace(planExample(t), "Reuse chat uploads", "Reuse "+other.SHA, 1)
	if _, err := a.e.shapeArtifact(th, "plan", plan(other.SHA), named); err == nil {
		t.Error("a picture the chat never showed was let in by the version before")
	}
	// another chat may keep the picture the plan already has
	if _, err := a.e.shapeArtifact(a.own, "plan", plan(good), content); err != nil {
		t.Errorf("an update that keeps the picture: %v", err)
	}
}

func TestPlanRefusedEveryTime(t *testing.T) {
	e := newTestEngine(t)
	th := &store.Thread{ID: "th_plan"}
	long := "# Plan\n\n## Summary\n" + strings.Repeat("- A long line about the plan and its details.\n", 60) + "\n## Steps\n1. `internal/core/plan.go`\n"
	for range 3 {
		_, err := e.shapeArtifact(th, "plan", long, "")
		if err == nil || !strings.Contains(err.Error(), "words (300)") || !strings.Contains(err.Error(), "not Summary, Steps") || !strings.Contains(err.Error(), "Implementation notes") {
			t.Fatalf("a long plan: %v", err)
		}
	}
	if _, err := e.shapeArtifact(th, "markdown", long, ""); err != nil {
		t.Errorf("a long markdown document: %v", err)
	}
	if _, err := e.shapeArtifact(th, "markdown", "", ""); err == nil {
		t.Error("empty content saved")
	}
	ex := planExample(t)
	answered := strings.Replace(ex, "\n\n## Picture", "\n= Leave out\n\n## Picture", 1)
	if _, err := e.shapeArtifact(th, "plan", answered, ex); err == nil || !strings.Contains(err.Error(), "the user didn't give") {
		t.Errorf("an agent answered for the user: %v", err)
	}
	if _, err := e.shapeArtifact(th, "plan", answered, answered); err != nil {
		t.Errorf("an update that keeps the user's answer: %v", err)
	}
	reworded := strings.Replace(answered, "It would write into", "It never writes into", 1)
	if _, err := e.shapeArtifact(th, "plan", reworded, answered); err == nil || !strings.Contains(err.Error(), "stays as they answered it") {
		t.Errorf("an agent reworded what the user answered: %v", err)
	}
}

func TestAnswerPlan(t *testing.T) {
	a := newAdvisorSetup(t)
	ar := &store.Artifact{ProjectID: a.p.ID, ThreadID: a.lead.ID, Kind: "plan", Title: "Files [v2]", Content: planExample(t), Author: a.lead.ID}
	if err := a.e.st.CreateArtifact(ar); err != nil {
		t.Fatal(err)
	}
	said := func() (out []string) {
		_ = a.e.st.ThreadEvents(a.lead.ID, store.EventsQuery{}, func(evs []store.Event) error {
			for _, ev := range evs {
				var p struct {
					Text  string      `json:"text"`
					Grant store.Grant `json:"grant"`
				}
				if ev.Type == "user_message" && json.Unmarshal(ev.Payload, &p) == nil {
					if p.Grant != (store.Grant{}) {
						t.Errorf("an answer carries a grant: %+v", p.Grant)
					}
					out = append(out, p.Text)
				}
			}
			return nil
		})
		return out
	}
	for name, c := range map[string]struct {
		v, q, o int
		th      string
	}{"no such question": {1, 1, 0, a.lead.ID}, "no such answer": {1, 0, 2, a.lead.ID}, "negative": {1, -1, 0, a.lead.ID}, "no such chat": {1, 0, 0, "t_none"}, "another version": {2, 0, 0, a.lead.ID}} {
		if _, err := a.e.AnswerPlan(ar.ID, c.v, c.q, c.o, c.th); err == nil {
			t.Errorf("%s: answered", name)
		}
	}
	if m := said(); len(m) != 0 {
		t.Fatalf("refused answers were sent: %q", m)
	}
	up, err := a.e.AnswerPlan(ar.ID, 1, 0, 1, a.lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := "Decision on [Files (v2)](artifact:" + ar.ID + ") v1: Should files also travel on the cards that start an agent?\n\nBuild as a follow-up"
	if m := said(); len(m) != 1 || m[0] != want {
		t.Errorf("sent %q, want %q", m, want)
	}
	if up.Version != 2 || up.Author != "user" || !strings.Contains(up.Content, "has shipped.\n= Build as a follow-up\n") {
		t.Errorf("saved v%d by %s: %s", up.Version, up.Author, up.Content)
	}
	p := a.e.PlanPage(up, true)
	if strings.Contains(p, "<button") || !strings.Contains(p, "Your answer") || !strings.Contains(p, "<dd>Nothing</dd>") {
		t.Error("the page doesn't show the answer")
	}
	// a second tap, on the page from before or a fresh one
	for _, v := range []int{1, 2} {
		if _, err := a.e.AnswerPlan(ar.ID, v, 0, 0, a.lead.ID); !errors.Is(err, store.ErrConflict) {
			t.Errorf("a second answer on v%d: %v", v, err)
		}
	}
	if m := said(); len(m) != 1 {
		t.Errorf("%d messages after a second tap", len(m))
	}
}

// The plan changed while the answer was sent: the mark follows the answer's words, not its place.
func TestMarkAnswerAfterUpdate(t *testing.T) {
	a := newAdvisorSetup(t)
	ex := planExample(t)
	seen := &store.Artifact{ProjectID: a.p.ID, ThreadID: a.lead.ID, Kind: "plan", Title: "Files", Content: ex, Author: a.lead.ID}
	if err := a.e.st.CreateArtifact(seen); err != nil {
		t.Fatal(err)
	}
	const question, label = "Should files also travel on the cards that start an agent?", "Build as a follow-up"
	update := func(old, new string) {
		t.Helper()
		cur, err := a.e.st.Artifact(seen.ID, 0)
		if err == nil {
			_, err = a.e.st.UpdateArtifactPage(cur.ID, cur.Version, strings.Replace(cur.Content, old, new, 1), a.lead.ID, "", 0)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	update("- Leave out", "- Ask again later :: Not now.\n- Leave out")
	up := a.e.markAnswer(seen, question, label)
	if d, _, _ := parsePlan(up.Content); up.Version != 3 || d.Asks[0].Answer != 2 {
		t.Errorf("v%d marks answer %d: %s", up.Version, d.Asks[0].Answer, up.Content)
	}
	update("= "+label+"\n", "")
	update(question, "Something else?")
	if up := a.e.markAnswer(seen, question, label); up.Version != 5 || strings.Contains(up.Content, "\n= ") {
		t.Errorf("another question got the mark: v%d", up.Version)
	}
}

// planProbe answers a plan in its page as an app does: what it says, what a failure gives back,
// and what the next version's page changes, with everything else left as it was.
const planProbe = `<script>
var said = [], out = {}, info = console.info, NEXT = %s;
console.info = function (m) { said.push(m); };
function $(s) { return document.querySelector(s); }
var before = $('.pp-ask').outerHTML, pic = $('.pp-pic');
$('button[data-a="1"]').click(); $('button[data-a="0"]').click();
out.said = said.slice();
out.sending = $('.sending .pp-rec').textContent;
out.busy = !!$('main.pp[aria-busy]');
sbPlan.retry();
out.retried = $('.pp-ask').outerHTML === before;
$('button[data-a="1"]').click();
out.took = sbPlan.update(NEXT) && !$('main.pp[aria-busy]');
out.answered = $('.pp-ask.now .picked').textContent;
out.buttons = document.querySelectorAll('button').length;
out.kicker = $('.pp-kicker').textContent;
out.needs = $('.pp-facts').textContent;
out.kept = $('.pp-pic') === pic;
out.other = sbPlan.update('<p>not a plan</p>');
var pre = document.body.appendChild(document.createElement('pre'));
pre.id = 'probe';
pre.textContent = JSON.stringify(out);
</script>`

func planProbePage(t *testing.T) string {
	e := newTestEngine(t)
	ex := planExample(t)
	d, _, _ := parsePlan(ex)
	next, _ := json.Marshal(e.PlanPage(&store.Artifact{Kind: "plan", Version: 2, Content: planAnswered(ex, d, 0, 1)}, true))
	page := e.PlanPage(&store.Artifact{Kind: "plan", Version: 1, Content: ex}, true)
	return strings.Replace(page, "</body>", fmt.Sprintf(planProbe, next)+"</body>", 1)
}

func TestPlanPageAnswersInPlace(t *testing.T) {
	page := planProbePage(t)
	if out := os.Getenv("SB_PLAN_PROBE"); out != "" { // (to open it in a browser that isn't on PATH)
		if err := os.WriteFile(out, []byte(page), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	browser := canvasBrowser(t)
	file := filepath.Join(t.TempDir(), "plan.html")
	if err := os.WriteFile(file, []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	dom, stderr := dumpDOM(t, browser, file)
	m := regexp.MustCompile(`(?s)<pre id="probe">(.*?)</pre>`).FindSubmatch(dom)
	if m == nil {
		t.Fatalf("the probe didn't run: %s", stderr)
	}
	const want = `{"said":["sb-plan {\"t\":\"answer\",\"q\":0,\"a\":1}"],"sending":"Sending…","busy":true,"retried":true,"took":true,` +
		`"answered":"Build as a follow-up Your answerIts own card field and approval text, once this has shipped.","buttons":0,` +
		`"kicker":"Ready to buildPlan · v2","needs":"Effort9–14 daysPull requests3 core firstRiskMediumNeeds youNothing","kept":true,"other":false}`
	if got := html.UnescapeString(string(m[1])); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
