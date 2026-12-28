package core

import (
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
			"kind `plan` for a plan the user decides from, at most 300 words (`plan-format`)",
			"Kind `markdown` for a document to read: a report, spec, review with no pull request",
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
	for _, want := range []string{"a plan the user decides from: at most 300 words", "markdown for a document to read (a report, spec, review with no pull request", "Keep one copy", "artifact_update on this id"} {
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

	// Nothing an agent reads sends a long document to the plan format: it is refused there.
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
	long := regexp.MustCompile("(?i)kind `?plan`?[^.]{0,80}\\b(spec|report|review|research|notes)\\b")
	for where, s := range texts {
		if m := long.FindString(flatText(s)); m != "" && !strings.Contains(m, "implementation notes") {
			t.Errorf("%s makes a long document a plan: %q", where, m)
		}
	}
}
