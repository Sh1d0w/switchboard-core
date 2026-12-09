package core

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// flatText: text with its line breaks and runs of spaces made single spaces, so a check doesn't
// depend on where a prompt's lines wrap.
func flatText(s string) string { return strings.Join(strings.Fields(s), " ") }

// A document for the user is one artifact, in Switchboard's templates: agents had written a plan
// as an artifact and as a PLAN.md, then edited only the file, and the page the user reads went
// stale. Every chat's instructions, the artifact tools and the skills say the same thing.
func TestDocumentsOneCopyInTemplates(t *testing.T) {
	a := newAdvisorSetup(t)
	for _, th := range []*store.Thread{a.lead, a.helper, a.own} {
		th, _ := a.e.st.Thread(th.ID)
		pre := flatText(a.e.renderPreamble(a.p, th, &store.Model{}))
		for _, want := range []string{
			"A document for the user is an artifact made with Switchboard's templates, not a `.md` file.",
			"kind `plan` for a plan, spec, proposal, written report or a review with no pull request",
			"Kind `markdown` only when the user asks for markdown or the document is plain prose",
			"chat replies, reports to a parent, pull request text and comments stay markdown",
			"**One copy.** Don't also write it as a file (`PLAN.md`, `REPORT.md`)",
			"Every later change goes to that same artifact with `artifact_update`",
		} {
			if !strings.Contains(pre, want) {
				t.Errorf("a %s chat's instructions miss %q", th.Kind, want)
			}
		}
	}
	tools := map[string]ToolDef{}
	for _, d := range allTools {
		tools[d.Name] = d
	}
	create, update := tools["artifact_create"].Description, tools["artifact_update"].Description
	for _, want := range []string{"a review with no pull request", "markdown only when the user asks for markdown or the document is plain prose", "Keep one copy", "artifact_update on this id"} {
		if !strings.Contains(create, want) {
			t.Errorf("artifact_create's description misses %q", want)
		}
	}
	if !strings.Contains(update, "every later change to a document goes here") {
		t.Error("artifact_update's description doesn't say later changes go there")
	}
	if !strings.Contains(flatText(systemSkills["plan-format"].Body), "It is the only copy: no `PLAN.md` beside it.") {
		t.Error("the plan-format skill doesn't keep the plan to one copy")
	}

	// Nothing an agent reads tells it to make a markdown artifact, unless the user asked or it's
	// plain prose: every prompt, system skill and tool description.
	texts := map[string]string{}
	_ = fs.WalkDir(promptFS, "prompts", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := promptFS.ReadFile(p)
			texts[p] = string(b)
		}
		return nil
	})
	if len(texts) < 5 {
		t.Fatalf("read %d prompts", len(texts))
	}
	for n, s := range systemSkills {
		texts["skill "+n] = s.Description + "\n" + s.Body
	}
	for n, d := range tools {
		texts["tool "+n] = d.Description
	}
	md := regexp.MustCompile("(?i)(kind:? `?markdown`?|`?markdown`? artifact|markdown file)")
	for where, s := range texts {
		s = flatText(s)
		for _, m := range md.FindAllStringIndex(s, -1) {
			if ctx := s[m[0]:min(len(s), m[1]+60)]; !strings.Contains(ctx, "only when the user asks") {
				t.Errorf("%s asks for markdown: %q", where, s[max(0, m[0]-60):min(len(s), m[1]+60)])
			}
		}
	}
}

// codeReviewArtifact is the code-review skill's template for a review saved as an artifact.
func codeReviewArtifact(t *testing.T) string {
	t.Helper()
	_, tpl, _ := strings.Cut(systemSkills["code-review"].Body, "Structure of an artifact")
	_, tpl, _ = strings.Cut(tpl, "```markdown\n")
	tpl, _, ok := strings.Cut(tpl, "\n```")
	if !ok || !strings.Contains(tpl, "## Summary\n> [!DECISION]") || strings.Contains(tpl, "## Verdict") {
		t.Fatalf("the code-review skill has no artifact template with the verdict in the summary only: %q", tpl)
	}
	return tpl
}

// A review without a pull request is saved as a plan in the shape the code-review skill gives:
// that shape, as a reviewer fills it in, must pass the plan checks, or its first save is refused.
func TestCodeReviewAsPlanPasses(t *testing.T) {
	tpl := codeReviewArtifact(t)
	_, finding, _ := strings.Cut(tpl, "### Blocker\n")
	finding, _, _ = strings.Cut(finding, "\n")
	if !strings.HasPrefix(finding, "1. `") {
		t.Fatalf("the template's finding: %q", finding)
	}
	long := strings.Replace(finding, "and the fix.", "and the fix: the closed-request query has no LIMIT, so a repository with years of history loads every row on each refresh; add `LIMIT 20` and an index on closed_at.", 1)
	glued := strings.Replace(tpl, finding, strings.Repeat(long+"\n", 3)+"\n### Major\n"+strings.Repeat(long+"\n", 4), 1)
	spaced := strings.Replace(tpl, finding, "\n"+strings.Repeat(long+"\n\n", 3)+"### Major\n\n"+strings.Repeat(long+"\n\n", 4), 1)
	for name, review := range map[string]string{"findings under their headings": glued, "a blank line after each heading and finding": spaced} {
		if len(review) < planShort {
			t.Fatalf("%s: the review is too short to be checked in full", name)
		}
		if p := planProblems(review); len(p) != 0 {
			t.Errorf("%s: a review in the code-review skill's shape fails the plan checks: %v", name, p)
		}
	}
}

// The evidence a plan links to is a plan too, in the shape the plan-format skill gives it (a short
// summary, then tables, lists and quotes): long research notes pass the checks, with or without
// a table.
func TestEvidenceAsPlanPasses(t *testing.T) {
	if !strings.Contains(flatText(systemSkills["plan-format"].Body), "(kind `plan` too, titled `Research notes: …`: a short summary, then tables, lists and `>` quotes)") {
		t.Fatal("the plan-format skill doesn't say how the evidence is written")
	}
	var b strings.Builder
	b.WriteString("# Research notes: the PR list\n\n## Summary\nWhat the plan rests on: the endpoints, the files and what the users said.\n\n## Endpoints\n| Method | Path | Notes |\n|---|---|---|\n")
	for i := 0; i < 40; i++ {
		b.WriteString("| GET | /api/v1/projects/{id}/pulls?state=closed&page=" + strings.Repeat("9", i%3+1) + " | Returns every closed request, unpaged, sorted by number |\n")
	}
	table := b.Len()
	b.WriteString("\n## Files\n")
	for i := 0; i < 30; i++ {
		b.WriteString("- `internal/store/pulls.go`: the query the list runs, and its scan of each row into a request\n")
	}
	b.WriteString("\n## What users said\n")
	for i := 0; i < 6; i++ {
		b.WriteString("> " + strings.Repeat("The list takes ages to open on our main repository, and most of what it shows is years old. ", 7) + "\n\n")
	}
	b.WriteString("## Steps they took\n\n")
	for i := 1; i <= 4; i++ {
		b.WriteString(fmt.Sprintf("%d. ", i) + strings.Repeat("Opened the pull request list from the dock and waited for the closed requests to load. ", 8) + "\n")
	}
	notes := b.String()
	if p := planProblems(notes); len(p) != 0 {
		t.Errorf("research notes in the evidence shape fail the plan checks: %v", p)
	}
	noTable := strings.Replace(notes, notes[strings.Index(notes, "## Endpoints"):table], "", 1)
	if strings.Contains(noTable, "|") || len(noTable) < 5000 {
		t.Fatalf("the notes without a table: %d characters", len(noTable))
	}
	if p := planProblems(noTable); len(p) != 0 {
		t.Errorf("research notes of lists and quotes, no table, fail the plan checks: %v", p)
	}
	// prose stays prose: a long paragraph that only starts with a number is still a wall of text
	wall := strings.Replace(notes, "## Steps they took\n\n", "## Steps they took\n\n2026 was the year "+strings.Repeat("the list got slower and slower for everyone who opened it. ", 12)+"\n\n", 1)
	if p := planProblems(wall); len(p) != 1 || !strings.Contains(p[0], "paragraph(s) over 600 characters") {
		t.Errorf("a long paragraph starting with a year: %v", p)
	}
	// an evidence artifact over 30,000 characters isn't told to move its evidence elsewhere
	huge := notes + strings.Repeat("- `internal/store/pulls.go`: the query the list runs, and its scan of each row into a request\n", 300)
	if p := planProblems(huge); len(p) != 1 || p[0] != fmt.Sprintf("%d characters: keep it under 30,000: split it in two", len([]rune(huge))) {
		t.Errorf("over 30,000 characters: %v", p)
	}
}

// The wall-of-text check reads a plan line by line, as pages/plan.js lays it out: what the page
// shows as one long paragraph is a wall, whatever starts its first line; a list is no paragraph,
// and one list item has a cap of its own.
func TestPlanWallsFollowThePage(t *testing.T) {
	prose := strings.Repeat("The list loads every closed request on each refresh, which is slow. ", 12) // (816 characters)
	for _, c := range []struct {
		name         string
		md           string
		paras, items int
	}{
		{"a numbered heading then prose", "1. Background\n" + prose, 1, 0},
		{"a bullet then prose", "- Background\n" + prose, 1, 0},
		{"a star bullet then prose", "* Background\n" + prose, 1, 0},
		{"a bold lead-in", "**Background** " + prose, 1, 0},
		{"a figure first", "+20% throughput: " + prose, 1, 0},
		{"a negative figure first", "-5 ms: " + prose, 1, 0},
		{"a year on its own line, then prose", "2024.\n" + prose, 1, 0},
		{"a lead-in line, then a numbered list", "Findings in this pass:\n1. " + prose[:300] + "\n2. " + prose[:300] + "\n3. " + prose[:300], 0, 0},
		{"one list item of 3,000 characters", "- " + strings.Repeat(prose, 4), 0, 1},
		{"a numbered item of 3,000 characters", "1. " + strings.Repeat(prose, 4), 0, 1},
		{"an item with indented lines under it", "- Background\n  " + prose[:500] + "\n  " + prose[:400] + "\n- Next", 0, 0},
		{"an item and its indented lines over the cap", "- Background\n  " + prose + "\n\n  " + prose, 0, 1},
		{"a quote", "> " + strings.Repeat(prose, 3), 0, 0},
		{"code", "```\n" + strings.Repeat(prose, 3) + "\n```", 0, 0},
		{"a table row", "| a | " + prose[:200] + " |", 0, 0},
		{"short paragraphs", prose[:500] + "\n\n" + prose[:500], 0, 0},
		{"lines that make one paragraph", prose[:400] + "\n" + prose[:400], 1, 0},
	} {
		paras, items, _ := planWalls("## Summary\n\n" + c.md + "\n")
		if paras != c.paras || items != c.items {
			t.Errorf("%s: %d long paragraphs and %d long items, want %d and %d", c.name, paras, items, c.paras, c.items)
		}
		// what plan.js draws: a paragraph over 600 characters on the page exactly where the check
		// finds one (a quote's own paragraphs are a quote: no wall)
		if c.items == 0 && !strings.Contains(c.md, "\n  ") {
			page := renderPlanJS(t, "# P\n\n## Summary\n\n"+c.md+"\n")
			long := 0
			page = regexp.MustCompile(`(?s)<blockquote>.*?</blockquote>`).ReplaceAllString(page, "")
			for _, m := range regexp.MustCompile(`(?s)<p>(.*?)</p>`).FindAllStringSubmatch(page, -1) {
				if len([]rune(regexp.MustCompile(`<[^>]+>|&\w+;`).ReplaceAllString(m[1], "x"))) > planParaMax {
					long++
				}
			}
			if long != c.paras {
				t.Errorf("%s: plan.js draws %d paragraphs over %d characters, the check counts %d", c.name, long, planParaMax, c.paras)
			}
		}
	}
	// structure: a list or a plain quote is no wall of prose; prose alone is
	for md, want := range map[string]bool{"- a\n- b": true, "> said so": true, "1. a": true, "| a | b |": true, "```stats\n1 | x\n```": true,
		"just prose\n\nmore prose": false, "```\n- in code\n```": false, "**Bold** lead-in": false} {
		if _, _, got := planWalls(md); got != want {
			t.Errorf("%q: structured %v, want %v", md, got, want)
		}
	}
}

// plan.js keeps a numbered list one list across blank lines, and its first number.
func TestPlanJSNumberedLists(t *testing.T) {
	page := renderPlanJS(t, "# P\n\n## Summary\n\n1. a\n\n2. b\n\n3. c\n\n## Next\n\n3. c\n4. d\n\n## Years\n\n2024. Launch\n2025. Grow\n\n## Kinds\n\n- x\n\n1. y\n\n## Again\n\n1. z\n")
	sec := func(id string) string {
		_, s, _ := strings.Cut(page, `id="`+id+`"><header>`)
		s, _, _ = strings.Cut(s, "</section>")
		return s
	}
	if s := sec("summary"); strings.Count(s, "<ol") != 1 || strings.Count(s, "<li>") != 3 || strings.Contains(s, "start=") {
		t.Errorf("1, 2, 3 with blank lines between: %s", s)
	}
	if s := sec("next"); !strings.Contains(s, `<ol start="3">`) {
		t.Errorf("a list from 3: %s", s)
	}
	if s := sec("years"); !strings.Contains(s, `<ol start="2024">`) {
		t.Errorf("a list of years: %s", s)
	}
	if s := sec("kinds"); strings.Count(s, "<ul>") != 1 || strings.Count(s, "<ol") != 1 {
		t.Errorf("a bullet and a number after a blank line are two lists: %s", s)
	}
	if s := sec("again"); !strings.Contains(s, "<ol><li>") {
		t.Errorf("a list under another heading starts at 1: %s", s)
	}
}
