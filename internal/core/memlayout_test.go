package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Memory from before RULES.md: the rules under "## Rules" move to RULES.md, once, in a
// commit of Switchboard's; the facts stay in MEMORY.md.
func TestMigrateMemoryLayout(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	old := "# Project memory\n\n## Rules\n\n- Never use emoji as icons (2026-11-01)\n- Use pnpm (2026-11-02)\n\n## Facts\n\n- The API listens on port 8080 (2026-11-05)\n"
	if err := e.MemoryWrite(p.ID, "", indexFile, old, "seed"); err != nil {
		t.Fatal(err)
	}
	d := e.memoryDir(p.ID)
	_ = os.Remove(filepath.Join(d, rulesFile)) // (as memory from before RULES.md was)
	_, _ = git(d, "add", "-A")
	_, _ = git(d, "commit", "-q", "-m", "old layout")
	if err := e.migrateMemoryLayout(p.ID); err != nil {
		t.Fatal(err)
	}
	rules, _ := e.MemoryRead(p.ID, rulesFile)
	if rules != "# Rules\n\n- Never use emoji as icons (2026-11-01)\n- Use pnpm (2026-11-02)\n" {
		t.Errorf("RULES.md:\n%q", rules)
	}
	mem, _ := e.MemoryRead(p.ID, indexFile)
	if strings.Contains(mem, "pnpm") || strings.Contains(mem, "## Rules") || !strings.Contains(mem, "port 8080") {
		t.Errorf("MEMORY.md:\n%s", mem)
	}
	if who, _ := git(d, "log", "-1", "--format=%an"); who != "Switchboard" {
		t.Errorf("committed by %q", who)
	}
	// once: the user's later edits stay
	_ = e.MemoryWrite(p.ID, "", indexFile, mem+"## Rules\n\n- x\n", "the user's own")
	if err := e.migrateMemoryLayout(p.ID); err != nil {
		t.Fatal(err)
	}
	if again, _ := e.MemoryRead(p.ID, indexFile); !strings.Contains(again, "- x") {
		t.Error("moved again")
	}
	// a memory with no rules: an empty RULES.md, MEMORY.md as it was
	r, f := splitRulesSection("# Project memory\n\n## Rules\n\n## Facts\n\n")
	if r != rulesTemplate || f != memoryTemplate {
		t.Errorf("empty: %q %q", r, f)
	}
}

// Every agent has the user's rules, whole, and none of the facts; rules past the budget are
// said to be missing, never cut silently.
func TestInstructionsHoldTheRules(t *testing.T) {
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", KindCompatible, "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"big"}, nil)
	p := &store.Project{Name: "m", DefaultModel: pv.ID + "/big"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/big"}
	_ = e.st.CreateThread(th)
	agents := func() string {
		files, err := e.agentFiles(p, th)
		if err != nil {
			t.Fatal(err)
		}
		return files["AGENTS.md"]
	}
	if a := agents(); !strings.Contains(a, "(No rules yet.)") {
		t.Error("no rules: not said")
	}
	_ = e.MemoryWrite(p.ID, "", indexFile, memBase, "seed")
	_ = e.MemoryWrite(p.ID, "", rulesFile, rulesBase, "seed")
	a := agents()
	if !strings.Contains(a, "- Use pnpm, not npm, for JavaScript packages (2026-11-02)") || strings.Contains(a, "port 8080") {
		t.Errorf("rules missing or facts in:\n%s", a)
	}
	var many strings.Builder
	many.WriteString(rulesTemplate)
	for i := 0; many.Len() < maxRulesPreamble+500; i++ {
		fmt.Fprintf(&many, "- Rule number %d says something the user decided long ago (2026-11-01)\n", i)
	}
	pre := rulesPreamble(many.String())
	if len(pre) > maxRulesPreamble+200 || !strings.Contains(pre, "more rules didn't fit here: read RULES.md") {
		t.Errorf("over budget: %d bytes, %q", len(pre), pre[len(pre)-200:])
	}
	if n := len(fileRules(many.String())) - (len(fileRules(pre)) - 1); !strings.Contains(pre, fmt.Sprintf("(%d more rules", n)) { // (- the note's line)
		t.Errorf("the count isn't %d", n)
	}
}

// MEMORY.md, RULES.md and the archive are an entry a line: each line is a passage of its own.
func TestChunkPerEntry(t *testing.T) {
	cs := chunkMarkdown(indexFile, memBase)
	if len(cs) != 3 || cs[0].Line != 3 || cs[2].Line != 5 || !strings.Contains(cs[2].Body, "port 8080") {
		t.Errorf("MEMORY.md: %+v", cs)
	}
	if cs := chunkMarkdown("notes/x.md", "# X\n\n- a b\n- c d\n\n## Y\n\n- e f\n"); len(cs) != 2 {
		t.Errorf("a note is chunked by its sections: %+v", cs)
	}
}

// recallMemory seeds a project with enough facts for words to tell passages apart.
func recallMemory(t *testing.T, e *Engine) (*store.Project, *store.Thread) {
	t.Helper()
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	var mem strings.Builder
	mem.WriteString(memoryTemplate)
	mem.WriteString("- Compaction is OpenCode's: the daemon only writes the compaction limit to its config (2026-12-05)\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&mem, "- Filler fact %d: the %s widget keeps its settings in the panel store\n", i, strings.Repeat(string(rune('a'+i%26)), 3+i/26))
	}
	if err := e.MemoryWrite(p.ID, "", indexFile, mem.String(), "seed"); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(p.ID, "", rulesFile, rulesBase+"- The compaction limit opencode daemon is the user's rule\n", "seed")
	th := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return p, th
}

// The memory a message is about comes with it, once per session; nothing comes when nothing
// matches, the rules (already in the instructions) and the archive never do.
func TestRecallComesWithTheMessage(t *testing.T) {
	e := newTestEngine(t)
	p, th := recallMemory(t, e)
	msg := func(kind, body string) string {
		return e.formatMail([]store.Mail{{ThreadID: th.ID, Kind: kind, Body: body}}, nil)
	}
	ask := "Why does the compaction limit the opencode daemon writes to its config look wrong?"
	got := msg("user", ask)
	if !strings.Contains(got, "From project memory") || !strings.Contains(got, "[MEMORY.md:3]") || !strings.Contains(got, "Compaction is OpenCode's") {
		t.Fatalf("not recalled:\n%s", got)
	}
	if strings.Contains(got, "user's rule") {
		t.Error("a rule recalled")
	}
	if again := msg("user", ask); strings.Contains(again, "From project memory") {
		t.Error("recalled twice in a session")
	}
	if got := msg("user", "Please make the buttons a bit bigger"); strings.Contains(got, "From project memory") {
		t.Errorf("recalled for an unrelated message:\n%s", got)
	}
	if got := msg("report", ask); strings.Contains(got, "From project memory") {
		t.Error("recalled for an agent's report")
	}
	// the session the first message started is the same session; a new one (after a clear,
	// a refresh) has had nothing
	_ = e.st.SetThreadField(th.ID, "session_id", "ses_1")
	if got := msg("user", ask); strings.Contains(got, "From project memory") {
		t.Error("recalled again once the session had its id")
	}
	_ = e.st.SetThreadField(th.ID, "session_id", "")
	if got := msg("user", ask); !strings.Contains(got, "Compaction is OpenCode's") {
		t.Error("not recalled again in a new session")
	}
	// nor after a compaction (it may have summarised the passage away)
	e.compacted(th, "summary")
	if got := msg("user", ask); !strings.Contains(got, "Compaction is OpenCode's") {
		t.Error("not recalled again after a compaction")
	}
	// an agent's task gets none (the coordinator passes on what applies)
	e.recallForgetChat(th.ID)
	if got := msg("task", ask); strings.Contains(got, "From project memory") {
		t.Error("recalled for a task")
	}
	// the same stored messages delivered again (a turn that didn't start) bring the same passages
	e.recallForgetChat(th.ID)
	stored := []store.Mail{{ID: 7, ThreadID: th.ID, Kind: "user", Body: ask}}
	first := e.formatMail(stored, nil)
	if again := e.formatMail(stored, nil); !strings.Contains(first, "Compaction is OpenCode's") || again != first {
		t.Errorf("a retry lost its recall:\n%s", again)
	}
	stored[0].ID = 8
	if next := e.formatMail(stored, nil); strings.Contains(next, "From project memory") {
		t.Error("a new message got the same passages again")
	}
	// the archive isn't recalled
	_ = e.MemoryWrite(p.ID, "", "archive/2026.md", "- Kubernetes ingress certificates rotate through certbot renewals\n", "x")
	if got := msg("user", "the kubernetes ingress certificates and certbot renewals"); strings.Contains(got, "certbot") && strings.Contains(got, "From project memory") {
		t.Errorf("the archive recalled:\n%s", got)
	}
	// it's searched all the same
	if hits, _ := e.MemorySearch(e.bgCtx, p.ID, "certbot renewals", 5); len(hits) == 0 || hits[0].Path != "archive/2026.md" {
		t.Errorf("the archive isn't searched: %+v", hits)
	}
}

// A finished agent's report goes to the work log, written by Switchboard; agents can't write
// the log, and recall finds it.
func TestWorkLog(t *testing.T) {
	e := newTestEngine(t)
	p, lead := recallMemory(t, e)
	agent := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Title: "Fix the Latest pill"}
	_ = e.st.CreateThread(agent)
	e.logWork(agent, "## Summary\n\nThe Latest pill hid behind the scrollbar; it now stays above it.\n\n# Testing\n\n- xvfb run passed")
	e.logWork(agent, strings.Repeat("word ", 1000))
	rel := workDir + e.now().Format("2006-01") + ".md"
	log, err := e.MemoryRead(p.ID, rel)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(log, "# Work log ") || !strings.Contains(log, "## "+e.now().Format("2006-01-02")+" · Fix the Latest pill") ||
		!strings.Contains(log, "### Summary") || !strings.Contains(log, "### Testing") || strings.Count(log, "\n## ") != 2 {
		t.Errorf("log:\n%s", log)
	}
	if !strings.Contains(log, "(the whole report is in chat "+agent.ID+")") || len(log) > 2*workEntryMax+600 {
		t.Errorf("a long report isn't cut: %d bytes", len(log))
	}
	if who, _ := git(e.memoryDir(p.ID), "log", "-1", "--format=%an"); who != "Switchboard" {
		t.Errorf("written by %q", who)
	}
	for _, force := range []bool{false, true} {
		if err := e.AgentMemoryEdit(p.ID, lead.ID, rel, "", "- I did it", "x", force); err == nil || !strings.Contains(err.Error(), "work/") {
			t.Errorf("an agent wrote the work log (force %v): %v", force, err)
		}
	}
	if got := e.formatMail([]store.Mail{{ThreadID: lead.ID, Kind: "user", Body: "the Latest pill hid behind the scrollbar again"}}, nil); !strings.Contains(got, "["+rel+":") {
		t.Errorf("the work log isn't recalled:\n%s", got)
	}
}

// A memory tidy retires a fact by moving it, in full, to archive/<year>.md first: then the
// line may go; a fact not archived may not.
func TestTidyArchivesFacts(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(p.ID, "", indexFile, liveFacts, "seed")
	_ = e.MemoryWrite(p.ID, "", "archive/2026.md", "# Archive 2026\n\n- The service's port is set in config.go (2026-11-06)\n", "an earlier archive, not this tidy's")
	base, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	release := "- Releases are tagged by the release script, which also writes the changelog (2026-11-07)"
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, release+"\n", "", "tidy: history", true); err == nil {
		t.Error("a fact dropped without archiving it")
	}
	// a fact that stands word for word in the archive may go, whoever archived it: retiring
	// it loses nothing (the 2026-12-16 incident: the guard blocked an archive-then-retire tidy)
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, "- The service's port is set in config.go (2026-11-06)\n", "", "tidy: archived", true); err != nil {
		t.Errorf("an archived fact's removal refused: %v", err)
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "archive/2026.md", "", release, "tidy: retired", false); err != nil {
		t.Fatal(err)
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, release+"\n", "", "tidy: archived", false); err != nil {
		t.Errorf("an archived fact's removal refused: %v", err)
	}
	// the archive only grows, and only the user deletes it or the work log
	for _, force := range []bool{false, true} {
		if err := e.AgentMemoryEdit(p.ID, "th_tidy", "archive/2026.md", release, "", "tidy", force); err == nil {
			t.Errorf("a line taken out of the archive (force %v)", force)
		}
	}
	for _, f := range []string{"archive/2026.md", "work/2026-12.md"} {
		_ = e.MemoryWrite(p.ID, "", f, "# x\n\n- y\n", "seed")
		if err := e.memoryDelete(p.ID, "th_tidy", f, "tidy"); err == nil {
			t.Errorf("an agent deleted %s", f)
		}
		if err := e.MemoryDelete(p.ID, f); err != nil {
			t.Errorf("the user can't delete %s: %v", f, err)
		}
	}
	// a fact that only repeats one of the user's rules may go: the rule says it
	_ = e.MemoryWrite(p.ID, "", rulesFile, "# Rules\n\n- Always write table-driven tests (2026-11-02)\n", "seed")
	_ = e.MemoryEdit(p.ID, "", indexFile, "", "- Tests are table-driven, always (2026-11-20)", "the user's")
	base, _ = git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, "- Tests are table-driven, always (2026-11-20)\n", "", "tidy: a rule says it", false); err != nil {
		t.Errorf("a fact repeating a rule kept: %v", err)
	}
}

// The reminder of the user's open questions comes last, after the memory recalled for their
// message (askclose.go): at a turn's start and in what wait_for_messages returns.
func TestOpenQuestionReminderComesAfterRecall(t *testing.T) {
	e := newTestEngine(t)
	p, th := recallMemory(t, e)
	q := &store.InboxItem{ProjectID: p.ID, ThreadID: th.ID, Kind: "question", Body: "Postgres?"}
	if err := e.st.PutInbox(q); err != nil {
		t.Fatal(err)
	}
	mails := []store.Mail{{ThreadID: th.ID, Kind: "user", Body: "Why does the compaction limit the opencode daemon writes to its config look wrong?"}}
	check := func(what, got string) {
		t.Helper()
		mem, note := strings.Index(got, "From project memory"), strings.Index(got, "You still have an open question to the user ("+q.ID)
		if mem < 0 || note < mem {
			t.Errorf("%s: memory at %d, the reminder at %d:\n%s", what, mem, note, got)
		}
	}
	check("a turn's messages", e.formatMail(mails, nil))
	e.recallForgetChat(th.ID) // (recalled once per session: as in a new one)
	check("wait_for_messages", e.waitResult(th, mails))
}
