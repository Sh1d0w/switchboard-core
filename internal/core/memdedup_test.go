package core

import (
	"errors"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestStem(t *testing.T) {
	for _, group := range [][]string{
		{"test", "tests", "tested", "testing"},
		{"use", "uses", "used", "using"},
		{"run", "runs", "running"},
		{"build", "builds", "building"},
		{"library", "libraries"},
	} {
		for _, w := range group[1:] {
			if stem(w) != stem(group[0]) {
				t.Errorf("%s → %q, %s → %q", w, stem(w), group[0], stem(group[0]))
			}
		}
	}
	if stem("status") != "status" || stem("class") != "class" {
		t.Errorf("status → %q, class → %q", stem("status"), stem("class"))
	}
}

// the user's rules (RULES.md) and the facts (MEMORY.md) of a test project
const rulesBase = `# Rules

- Never use emoji as icons; use the Lucide set (2026-11-01)
- Use pnpm, not npm, for JavaScript packages (2026-11-02)
`

const memBase = `# Project memory

- Build the desktop app with ` + "`make app`" + ` (2026-11-03)
- Run the unit tests with go test ./... from the repo root (2026-11-04)
- The API listens on port 8080 (2026-11-05)
`

func appended(line string) string { return memBase + line + "\n" }

func TestFindDuplicate(t *testing.T) {
	cases := []struct {
		name, next string
		similar    string // the entry it should be refused for ("" = saved)
	}{
		{"exact, no date or marker", appended("The API listens on port 8080"), "- The API listens on port 8080 (2026-11-05)"},
		{"reworded (word forms)", appended("- Unit tests: run go test ./... in the repo root"), "- Run the unit tests with go test ./... from the repo root (2026-11-04)"},
		{"a shorter restatement", appended("- The API listens on 8080"), "- The API listens on port 8080 (2026-11-05)"},
		{"distinct: another build", appended("- Build the server with `make start` (2026-11-28)"), ""},
		{"distinct: other tests", appended("- Run the integration tests with go test -tags integration ./e2e (2026-11-28)"), ""},
		{"distinct: another port", appended("- The web UI listens on port 3000 (2026-11-28)"), ""},
		{"distinct: new topic", appended("- Deploys go out on Fridays with the release script (2026-11-28)"), ""},
		// the words that differ are the point: a number, a name
		{"differs in a number", appended("- The API listens on port 9090"), ""},
		{"differs in a command", appended("- Build the desktop app with `make desktop`"), ""},
		{"differs in a path", appended("- Run the unit tests with go test ./internal/... from the repo root"), ""},
		{"an update replacing its entry", strings.Replace(memBase, "- The API listens on port 8080 (2026-11-05)", "- The API listens on port 9090 (2026-11-28)", 1), ""},
		{"a merge that drops the originals", strings.Replace(memBase, "- Run the unit tests with go test ./... from the repo root (2026-11-04)\n", "", 1) + "- Unit tests: go test ./... from the root (2026-11-28)\n", ""},
		{"headings and blank lines", memBase + "\n## Notes\n\n", ""},
	}
	check := func(rel, base string, name, next, similar string) {
		d := findDuplicate(rel, base, next)
		switch {
		case similar == "" && d != nil:
			t.Errorf("%s: refused as like %q", name, d.Existing)
		case similar != "" && d == nil:
			t.Errorf("%s: saved", name)
		case similar != "" && d.Existing != similar:
			t.Errorf("%s: like %q, want %q", name, d.Existing, similar)
		case similar != "" && !strings.Contains(base, d.Existing):
			t.Errorf("%s: %q isn't verbatim", name, d.Existing)
		}
	}
	for _, c := range cases {
		check(indexFile, memBase, c.name, c.next, c.similar)
	}
	// in RULES.md, among the rules
	emoji := "- Never use emoji as icons; use the Lucide set (2026-11-01)"
	for _, c := range []struct{ name, line, similar string }{
		{"exact, another date", "- Never use emoji as icons; use the Lucide set (2026-11-28)", emoji},
		{"reordered", "- Icons: use the Lucide set, never emoji (2026-11-28)", emoji},
		{"differs in a negation", "- Use emoji as icons; use the Lucide set", ""},
	} {
		check(rulesFile, rulesBase, c.name, rulesBase+c.line+"\n", c.similar)
	}
	d := findDuplicate(indexFile, memBase, appended("- The API listens on port 8080"))
	if d == nil || d.Line != 5 || d.Rule || !strings.Contains(d.Error(), "line 5") || !strings.Contains(d.Error(), "force: true") {
		t.Errorf("error doesn't say where: %+v", d)
	}
	// like one of the user's rules: ask the user, don't replace it
	d = findDuplicate(rulesFile, rulesBase, rulesBase+"- Use pnpm (not npm) for JavaScript packages\n")
	if d == nil || !d.Rule || !strings.Contains(d.Error(), "the user's rule") || !strings.Contains(d.Error(), "ask the user") || strings.Contains(d.Error(), "change it with memory_edit") {
		t.Errorf("a rule's near-duplicate: %v", d)
	}
	// a fact that says what a rule says: the rule is enough
	d = findRuleDuplicate(rulesBase, memBase, appended("- Use pnpm (not npm) for JavaScript packages"))
	if d == nil || !d.Rule || d.Path != rulesFile || d.Line != 4 {
		t.Errorf("a fact repeating a rule: %+v", d)
	}
	if d := findRuleDuplicate(rulesBase, memBase, appended("- The web UI listens on port 3000")); d != nil {
		t.Errorf("a fact like no rule: %+v", d)
	}
	// two new lines that say the same
	d = findDuplicate(indexFile, memBase, memBase+"- Releases are tagged vX.Y.Z on main\n- Releases are tagged on main as vX.Y.Z\n")
	if d == nil || d.Line != -1 || !strings.Contains(d.Error(), "two of the lines") {
		t.Errorf("two similar new lines: %+v", d)
	}
}

func newMemProject(t *testing.T, e *Engine) *store.Project {
	t.Helper()
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.MemoryWrite(p.ID, "", "MEMORY.md", memBase, "seed"); err != nil {
		t.Fatal(err)
	}
	if err := e.MemoryWrite(p.ID, "", rulesFile, rulesBase, "seed"); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAgentMemoryDuplicates(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	dup := "- The API listens on port 8080 now (2026-11-28)"
	err := e.AgentMemoryEdit(p.ID, "th_a", "MEMORY.md", "", dup, "remember the port", false)
	var de *DuplicateError
	if !errors.As(err, &de) || de.Existing != "- The API listens on port 8080 (2026-11-05)" {
		t.Fatalf("duplicate saved: %v", err)
	}
	if cur, _ := e.MemoryRead(p.ID, "MEMORY.md"); cur != memBase {
		t.Fatal("memory changed")
	}
	// the agent updates the entry instead: fine
	if err := e.AgentMemoryEdit(p.ID, "th_a", "MEMORY.md", de.Existing, dup, "port, dated", false); err != nil {
		t.Fatal(err)
	}
	// or insists: force
	again := "- Port: the API listens on 8080 now"
	if err := e.AgentMemoryEdit(p.ID, "th_a", "MEMORY.md", "", again, "x", false); !errors.As(err, &de) {
		t.Fatalf("not refused: %v", err)
	}
	if err := e.AgentMemoryEdit(p.ID, "th_a", "MEMORY.md", "", again, "x", true); err != nil {
		t.Fatal(err)
	}
	// memory_write is checked too; the user's editor never is
	cur, _ := e.MemoryRead(p.ID, "MEMORY.md")
	if err := e.AgentMemoryWrite(p.ID, "th_a", "MEMORY.md", cur+"- Never use emoji as icons, use the Lucide set\n", "x", false); !errors.As(err, &de) || !de.Rule {
		t.Fatalf("memory_write not checked: %v", err)
	}
	if err := e.MemoryWrite(p.ID, "", "MEMORY.md", cur+"- The API listens on port 8080 (2026-11-28)\n", "edited by user"); err != nil {
		t.Fatal(err)
	}
	// removing a whole line takes its line break with it
	cur, _ = e.MemoryRead(p.ID, "MEMORY.md")
	if err := e.AgentMemoryEdit(p.ID, "th_a", "MEMORY.md", "- The API listens on port 8080 (2026-11-28)", "", "tidy: duplicate", false); err != nil {
		t.Fatal(err)
	}
	if after, _ := e.MemoryRead(p.ID, "MEMORY.md"); after != strings.Replace(cur, "- The API listens on port 8080 (2026-11-28)\n", "", 1) {
		t.Errorf("line not removed cleanly:\n%s", after)
	}
	// no agent empties MEMORY.md, force or not
	for _, force := range []bool{false, true} {
		if err := e.AgentMemoryWrite(p.ID, "th_a", "MEMORY.md", " \n", "x", force); err == nil || !strings.Contains(err.Error(), "can't be emptied") {
			t.Errorf("emptied (force %v): %v", force, err)
		}
	}
	if !forced(map[string]any{"force": "true"}) || !forced(map[string]any{"force": true}) || forced(map[string]any{}) {
		t.Error("force argument")
	}
}

func TestDuplicateNotes(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	if err := e.AgentMemoryWrite(p.ID, "th_a", "notes/release-process.md", "# Release process\n\nTag, then build.\n", "x", false); err != nil {
		t.Fatal(err)
	}
	var de *DuplicateError
	if err := e.AgentMemoryWrite(p.ID, "th_a", "notes/releasing.md", "# Releasing: the process\n\nMore.\n", "x", false); !errors.As(err, &de) || de.Path != "notes/release-process.md" {
		t.Fatalf("a second note on releasing: %v", err)
	}
	// one word is too little to judge
	if err := e.AgentMemoryWrite(p.ID, "th_a", "notes/testing.md", "# Testing\n", "x", false); err != nil {
		t.Fatal(err)
	}
	if err := e.AgentMemoryWrite(p.ID, "th_a", "notes/tests.md", "# Tests\n", "x", false); err != nil {
		t.Errorf("one-word titles judged: %v", err)
	}
	if err := e.AgentMemoryWrite(p.ID, "th_a", "notes/deploy.md", "# Deploying the server\n", "x", false); err != nil {
		t.Error(err)
	}
	if err := e.AgentMemoryWrite(p.ID, "th_a", "notes/releasing.md", "# Releasing: the process\n", "x", true); err != nil {
		t.Error(err)
	}
	// rewriting an existing note isn't a new topic
	if err := e.AgentMemoryWrite(p.ID, "th_a", "notes/release-process.md", "# Release process\n\nTag, build, ship.\n", "x", false); err != nil {
		t.Error(err)
	}
}

// What a memory tidy may do to RULES.md, whatever it asks (force included): nothing but
// drop an exact repeat.
func TestTidyRuleGuard(t *testing.T) {
	rules := "- Never use emoji as icons; use the Lucide set (2026-11-01)\n- Use pnpm, not npm, for JavaScript packages (2026-11-02)\n"
	withRules := func(r string) string { return strings.Replace(rulesBase, rules, r, 1) }
	cases := []struct {
		name, next string
		ok         bool
	}{
		{"an exact repeat of a rule dropped", "", true},
		{"a rule dropped", withRules("- Use pnpm, not npm, for JavaScript packages (2026-11-02)\n"), false},
		{"a rule reworded", withRules("- No emoji as icons: Lucide only (2026-11-01)\n- Use pnpm, not npm, for JavaScript packages (2026-11-02)\n"), false},
		{"a rule added", withRules(rules + "- Always rebase (2026-11-28)\n"), false},
		{"a heading added", withRules(rules + "\n## Also\n"), false},
	}
	// the repeat case starts from rules with one of them twice
	twice := withRules(rules + "- Use pnpm, not npm, for JavaScript packages (2026-11-02)\n")
	for _, c := range cases {
		cur, next := rulesBase, c.next
		if next == "" {
			cur, next = twice, rulesBase
		}
		if err := checkRules(cur, next, false, tidyRuleHint); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// through the tool path, with force
	e := newTestEngine(t)
	p := newMemProject(t, e)
	e.setTidyRun("th_tidy", &tidyRun{Base: "x"})
	err := e.AgentMemoryEdit(p.ID, "th_tidy", rulesFile, "- Use pnpm, not npm, for JavaScript packages (2026-11-02)\n", "", "tidy: stale", true)
	if err == nil || !strings.Contains(err.Error(), "drop the user's rule") {
		t.Errorf("a tidy dropped a rule with force: %v", err)
	}
	if err := e.AgentMemoryWrite(p.ID, "th_tidy", rulesFile, "# Rules\n", "tidy", true); err == nil {
		t.Error("a tidy emptied the rules")
	}
	// another agent may only in a turn the user's message started (TestRulesNeedTheUsersTurn)
	if err := e.AgentMemoryEdit(p.ID, "th_other", rulesFile, "- Use pnpm, not npm, for JavaScript packages (2026-11-02)", "- Use pnpm (2026-11-28)", "the user said so", true); err == nil {
		t.Error("an agent changed a rule outside the user's turn")
	}
	// and nobody puts a rules section back into MEMORY.md
	if err := e.AgentMemoryEdit(p.ID, "th_other", indexFile, "", "## Rules\n\n- Push to main", "x", true); err == nil || !strings.Contains(err.Error(), "RULES.md") {
		t.Errorf("a rules heading in MEMORY.md: %v", err)
	}
}

// the live run's memory (a reviewer found a tidy dropping two true facts there)
const liveFacts = `# Project memory

## Facts

- Build the app with ` + "`make build`" + ` (2026-11-03)
- Run the tests with ` + "`make test`" + ` (2026-11-04)
- Tests are run with make test from the repository root (2026-11-12)
- The service's port is set in config.go (2026-11-06)
- Releases are tagged by the release script, which also writes the changelog (2026-11-07)
`

// What a memory tidy may do to MEMORY.md's facts: update one, merge ones that say the same,
// move one to a note; never drop one or fold different ones together.
func TestTidyFactGuard(t *testing.T) {
	replace := func(old, new string) string { return strings.Replace(liveFacts, old, new, 1) }
	build := "- Build the app with `make build` (2026-11-03)\n"
	tests := "- Run the tests with `make test` (2026-11-04)\n- Tests are run with make test from the repository root (2026-11-12)\n"
	cases := []struct {
		name, next string
		want       string // "" = allowed, else part of the error
	}{
		{"corrected in place (make build → make app)", replace(build, "- Build the app with `make app` (2026-11-28)\n"), ""},
		{"near-duplicates merged into one line", replace(tests, "- Run the tests with `make test` from the repository root (2026-11-12)\n"), ""},
		{"one of two near-duplicates removed", replace("- Tests are run with make test from the repository root (2026-11-12)\n", ""), ""},
		{"an exact repeat removed", "", ""},
		{"a fact dropped", replace(build, ""), "removes \"- Build the app with `make build` (2026-11-03)\""},
		// (the build line gone, and the test lines become a build line)
		{"the live run: both test facts replaced by the build line", strings.Replace(replace(build, ""), tests, "- Build the app with `make app` (2026-11-28)\n", 1), "facts can only be updated, not dropped"},
		{"two unrelated facts folded into one", replace("- The service's port is set in config.go (2026-11-06)\n- Releases are tagged by the release script, which also writes the changelog (2026-11-07)\n",
			"- The service's port is set in config.go; releases are tagged by the release script (2026-11-28)\n"), "facts can only be updated"},
		{"two different facts of a kind folded into one", "fold", "not merged with different ones"},
		{"rewritten beyond recognition", replace("- Releases are tagged by the release script, which also writes the changelog (2026-11-07)\n", "- Ship on Fridays\n"), "not dropped"},
	}
	for _, c := range cases {
		cur, next := liveFacts, c.next
		switch next {
		case "": // the repeat case starts from a memory with a fact twice
			cur, next = liveFacts+"- The service's port is set in config.go (2026-11-06)\n", liveFacts
		case "fold": // close enough to both to be an update of either, but they differ
			cur, next = liveFacts+"- The API listens on port 8080\n- The API listens on 0.0.0.0\n", liveFacts+"- The API listens on 0.0.0.0 port 8080\n"
		}
		err := checkTidyFacts("", cur, next, nil)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if err := checkTidyFacts("", liveFacts, replace(build, ""), nil); err == nil || !strings.Contains(err.Error(), "Leave it, or replace it with a corrected version of the same fact") {
		t.Errorf("the error doesn't say what to do: %v", err)
	}
}

// The guard through the tools, as a tidy: force doesn't bypass it, and a fact moved in full
// to a note the tidy wrote this run, with a pointer left, may go.
func TestTidyFactGuardTools(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.MemoryWrite(p.ID, "", "MEMORY.md", liveFacts, "seed"); err != nil {
		t.Fatal(err)
	}
	base, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	tests := "- Run the tests with `make test` (2026-11-04)\n- Tests are run with make test from the repository root (2026-11-12)"
	for _, force := range []bool{false, true} {
		if err := e.AgentMemoryEdit(p.ID, "th_tidy", "MEMORY.md", tests, "- Build the app with `make app` (2026-11-28)", "tidy", force); err == nil {
			t.Errorf("force %v: both test facts dropped", force)
		}
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "MEMORY.md", "- Build the app with `make build` (2026-11-03)", "- Build the app with `make app` (2026-11-28)", "tidy: Makefile", true); err != nil {
		t.Errorf("an update refused: %v", err)
	}
	// moving to a note: the pointer alone isn't enough; the note must hold the fact, written by this tidy
	release := "- Releases are tagged by the release script, which also writes the changelog (2026-11-07)"
	pointer := "- Releasing: see notes/releasing.md"
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "MEMORY.md", release, pointer, "tidy: moved", false); err == nil {
		t.Error("a fact moved to a note that doesn't hold it")
	}
	_ = e.MemoryWrite(p.ID, "", "notes/releasing.md", "# Releasing\n\nReleases are tagged by the release script, which also writes the changelog.\n", "the user's note")
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "MEMORY.md", release, pointer, "tidy: moved", false); err == nil {
		t.Error("a fact moved to a note the tidy didn't write")
	}
	if err := e.AgentMemoryWrite(p.ID, "th_tidy", "notes/releasing.md", "# Releasing\n\n- Releases are tagged by the release script, which also writes the changelog (2026-11-07).\n- Tags look like v1.2.3.\n", "tidy: details", true); err != nil {
		t.Fatal(err)
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "MEMORY.md", release, "- More in notes/other.md", "tidy: moved", false); err == nil {
		t.Error("moved without a pointer to the note")
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "MEMORY.md", release, pointer, "tidy: moved", false); err != nil {
		t.Errorf("a move to the tidy's note refused: %v", err)
	}
	// another agent isn't held to it
	if err := e.AgentMemoryEdit(p.ID, "th_other", "MEMORY.md", "- The service's port is set in config.go (2026-11-06)\n", "", "gone", true); err != nil {
		t.Error(err)
	}
}
