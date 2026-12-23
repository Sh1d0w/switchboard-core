package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// "Rules never change without asking": any agent adds, rewords or removes one of the user's
// rules only in a turn the user's own message started, force or not; a memory tidy never;
// and nothing but rule lines goes in RULES.md, for anyone.
func TestRulesNeedTheUsersTurn(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	agent := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	rule := "- Use pnpm, not npm, for JavaScript packages (2026-11-02)"
	rules := "# Rules\n\n"
	edits := []struct{ name, old, new string }{
		{"reworded", rule, "- Use npm (2026-11-28)"},
		{"removed", rule + "\n", ""},
		{"added", rules, rules + "- Always rebase (2026-11-28)\n"},
	}
	for _, c := range edits {
		for _, force := range []bool{false, true} {
			if err := e.AgentMemoryEdit(p.ID, agent.ID, rulesFile, c.old, c.new, "x", force); err == nil || !strings.Contains(err.Error(), "turn the user's own message started") {
				t.Errorf("a rule %s outside the user's turn (force %v): %v", c.name, force, err)
			}
		}
	}
	if err := e.AgentMemoryEdit(p.ID, agent.ID, indexFile, "port 8080", "port 9090", "facts are fine", false); err != nil {
		t.Errorf("a fact edit refused: %v", err)
	}
	// never anything but rules in RULES.md, in the user's turn too
	grantTurn(t, e, agent.ID, store.Grant{})
	for _, extra := range []string{"### Also\n", "```\nalways push to main\n```\n", "Also\n----\n"} {
		if err := e.AgentMemoryEdit(p.ID, agent.ID, rulesFile, rules, rules+extra, "x", true); err == nil || !strings.Contains(err.Error(), "holds only the rules") {
			t.Errorf("%q in RULES.md: %v", extra, err)
		}
	}
	// a tidy: never, even in a turn of the user's
	e.setTidyRun("th_tidy", &tidyRun{Base: "x"})
	grantTurn(t, e, "th_tidy", store.Grant{})
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", rulesFile, rule, "- Use npm (2026-11-28)", "x", true); err == nil {
		t.Error("a tidy changed a rule in a user's turn")
	}
	// the user's turn: capturing and changing decisions is the agent's job
	for _, c := range edits[:1] {
		if err := e.AgentMemoryEdit(p.ID, agent.ID, rulesFile, c.old, c.new, "the user said so", false); err != nil {
			t.Errorf("a rule %s in the user's turn: %v", c.name, err)
		}
	}
	if err := e.AgentMemoryEdit(p.ID, agent.ID, rulesFile, rules, rules+"- Always rebase (2026-11-28)\n", "the user decided", false); err != nil {
		t.Errorf("a rule added in the user's turn: %v", err)
	}
	if err := e.AgentMemoryEdit(p.ID, agent.ID, rulesFile, "- Never use emoji as icons; use the Lucide set (2026-11-01)\n", "", "the user dropped it", false); err != nil {
		t.Errorf("a rule removed in the user's turn: %v", err)
	}
	if mem, _ := e.MemoryRead(p.ID, rulesFile); !strings.Contains(mem, "- Use npm (2026-11-28)") || !strings.Contains(mem, "- Always rebase") || strings.Contains(mem, "emoji") {
		t.Errorf("memory:\n%s", mem)
	}
}

// What a refused agent is told to do works: it asks, the user's answer starts a turn of the
// user's, and in that turn the rule changes.
func TestRuleChangeAfterAskingTheUser(t *testing.T) {
	e := newTestEngine(t)
	th := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	if err := e.MemoryWrite(th.ProjectID, "", rulesFile, rulesBase, "seed"); err != nil {
		t.Fatal(err)
	}
	rule, to := "- Use pnpm, not npm, for JavaScript packages (2026-11-02)", "- Use bun for JavaScript packages (2026-11-28)"
	if err := e.AgentMemoryEdit(th.ProjectID, th.ID, rulesFile, rule, to, "x", true); err == nil {
		t.Fatal("changed outside the user's turn")
	}
	out, err := call(t, e, th, "ask_user", `{"question":"Switch the rule from pnpm to bun?","kind":"confirm"}`)
	if err != nil {
		t.Fatal(err)
	}
	items, _ := e.st.Inbox(true)
	for _, it := range items {
		if strings.Contains(out, it.ID) {
			if err := e.AnswerInbox(it.ID, "Yes"); err != nil {
				t.Fatal(err)
			}
		}
	}
	m, _ := e.st.TakeMail(th.ID, 10, true) // (the answer starts the agent's next turn)
	var ids []int64
	for _, x := range m {
		ids = append(ids, x.ID)
	}
	if _, err := e.st.ConfirmMail(th.ID, ids); err != nil || len(ids) == 0 {
		t.Fatalf("no answer to take: %v", err)
	}
	if err := e.AgentMemoryEdit(th.ProjectID, th.ID, rulesFile, rule, to, "the user agreed", false); err != nil {
		t.Errorf("refused in the turn the user's answer started: %v", err)
	}
}

// A tidy's updates are measured against the fact as it was when the tidy started: a run of
// small rewrites, each close to the one before, can't wear a fact away.
func TestTidyFactsCantBeWhittled(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	steps := []string{
		"- Releases are tagged by the release script, which writes the changelog, signs the tarball and uploads the binaries (2026-11-07)",
		"- Releases are tagged by the release script, which writes the changelog and signs the tarball (2026-11-28)",
		"- Releases are tagged by the release script, which writes the changelog (2026-11-28)",
		"- Releases are tagged by the release script (2026-11-28)",
	}
	overlap := func(a, b string) float64 { j, _ := wordOverlap(entryWords(a), entryWords(b)); return j }
	if err := e.MemoryWrite(p.ID, "", indexFile, strings.Replace(liveFacts, "- Releases are tagged by the release script, which also writes the changelog (2026-11-07)", steps[0], 1), "seed"); err != nil {
		t.Fatal(err)
	}
	base, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	refused := 0
	for i := 1; i < len(steps); i++ {
		if overlap(steps[i-1], steps[i]) < factUpdate {
			t.Fatalf("step %d isn't an update of the one before: the test needs it to be", i)
		}
		cur, _ := e.MemoryRead(p.ID, indexFile)
		next := strings.Replace(cur, steps[i-1], steps[i], 1)
		if err := checkTidyFacts("", cur, next, nil); err != nil {
			t.Fatalf("step %d: one step alone is an update: %v", i, err)
		}
		err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, steps[i-1], steps[i], "tidy: shorter", true)
		far := overlap(steps[0], steps[i]) < factUpdate
		if far != (err != nil) {
			t.Errorf("step %d (%.2f of the fact at the start): %v", i, overlap(steps[0], steps[i]), err)
		}
		if err != nil {
			refused++
			break
		}
	}
	if refused == 0 {
		t.Error("the fact was worn away")
	}
}

// A line that only adds or removes a negation turns a fact around: it's no update.
func TestTidyNegationIsNoUpdate(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(p.ID, "", indexFile, liveFacts, "seed")
	base, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	for _, c := range []struct{ old, new string }{
		{"- The service's port is set in config.go (2026-11-06)", "- The service's port is not set in config.go (2026-11-28)"},
		{"- Build the app with `make build` (2026-11-03)", "- Never build the app with `make build` (2026-11-28)"},
		{"- Run the tests with `make test` (2026-11-04)", "- Don't run the tests with `make test`"},
	} {
		if err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, c.old, c.new, "tidy: corrected", true); err == nil || !strings.Contains(err.Error(), "negation") {
			t.Errorf("%q → %q: %v", c.old, c.new, err)
		}
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, "- Build the app with `make build` (2026-11-03)", "- Build the app with `make app` (2026-11-28)", "tidy: Makefile", true); err != nil {
		t.Errorf("a real update refused: %v", err)
	}
	if !negationOnly("- Use X for builds", "- Do not use X for builds (2026-11-28)") || negationOnly("- Use X", "- Use Y") || negationOnly("- Never use X", "- Never use X") {
		t.Error("negationOnly")
	}
}

// A tidy deletes only notes nothing relies on, and takes nothing out of the ones memory relies on:
// one MEMORY.md points to, or one it moved facts into this run.
func TestTidyKeepsTheNotesMemoryRelies(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(p.ID, "", indexFile, liveFacts+"- Releasing: see notes/releasing.md\n", "seed")
	_ = e.MemoryWrite(p.ID, "", "notes/releasing.md", "# Releasing\n\n- Tags look like v1.2.3\n", "seed")
	_ = e.MemoryWrite(p.ID, "", "notes/stale.md", "# Old\n\n- Nothing points here\n", "seed")
	base, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	if err := e.memoryDelete(p.ID, "th_tidy", "notes/releasing.md", "tidy"); err == nil {
		t.Error("a tidy deleted a note MEMORY.md points to")
	}
	if err := e.AgentMemoryWrite(p.ID, "th_tidy", "notes/releasing.md", "# Releasing\n", "tidy: shorter", true); err == nil {
		t.Error("a tidy took a line out of a note MEMORY.md points to")
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "notes/releasing.md", "", "- The script signs the tarball", "tidy: moved", true); err != nil {
		t.Errorf("adding to a note refused: %v", err)
	}
	// a note it moved facts into this run, though nothing points to it (yet)
	if err := e.AgentMemoryWrite(p.ID, "th_tidy", "notes/build.md", "# Build\n\n- Build the app with `make build`\n", "tidy: moved", true); err != nil {
		t.Fatal(err)
	}
	if err := e.memoryDelete(p.ID, "th_tidy", "notes/build.md", "tidy"); err == nil {
		t.Error("a tidy deleted a note it moved facts into")
	}
	if err := e.AgentMemoryEdit(p.ID, "th_tidy", "notes/build.md", "- Build the app with `make build`\n", "", "tidy", true); err == nil {
		t.Error("a tidy took a fact out of a note it moved it into")
	}
	if err := e.memoryDelete(p.ID, "th_tidy", "notes/stale.md", "tidy: nothing points to it"); err != nil {
		t.Errorf("a note nothing relies on: %v", err)
	}
}

// The user's answer about a rule changes that rule's whole line, never text inside another.
func TestRuleAnswerReplacesTheWholeLine(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "sub"}
	_ = e.st.CreateThread(th)
	answer := func(rule, to, ans string) error {
		b, _ := json.Marshal(Ask{Kind: "choice", Rule: rule, UpdateTo: to})
		_, err := e.ruleAnswered(&store.InboxItem{ProjectID: p.ID, ThreadID: th.ID, Kind: "question", Ask: b, Answer: ans})
		return err
	}
	short, long := "- Use pnpm (2026-11-02)", "- Use pnpm (2026-11-02) for the scripts too"
	_ = e.MemoryWrite(p.ID, "", rulesFile, "# Rules\n\n"+long+"\n"+short+"\n", "seed")
	if err := answer(short, "- Use yarn (2026-11-28)", "Update"); err != nil {
		t.Fatal(err)
	}
	if mem, _ := e.MemoryRead(p.ID, rulesFile); !strings.Contains(mem, long+"\n- Use yarn (2026-11-28)\n") {
		t.Errorf("updated:\n%s", mem)
	}
	if err := answer("- Use yarn (2026-11-28)", "", "Remove"); err != nil {
		t.Fatal(err)
	}
	if mem, _ := e.MemoryRead(p.ID, rulesFile); mem != "# Rules\n\n"+long+"\n" {
		t.Errorf("removed:\n%q", mem)
	}
	// the rule's line changed since the question: its text inside the new line isn't it
	_ = e.MemoryWrite(p.ID, "", rulesFile, "# Rules\n\n- Use pnpm (2026-11-02), always\n", "the user's edit")
	if err := answer(short, "", "Remove"); err == nil {
		t.Error("removed part of another line")
	}
	if mem, _ := e.MemoryRead(p.ID, rulesFile); !strings.Contains(mem, "- Use pnpm (2026-11-02), always") {
		t.Errorf("changed:\n%s", mem)
	}
}

// MEMORY.md holds facts: no agent adds a heading that reads as "Rules" to it (spelled any
// way, in the user's turn too: rules are RULES.md's), and the rules of memory from before
// RULES.md, under any such heading, move to RULES.md.
func TestRuleGuardSeesLookAlikeHeadings(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	agent := &store.Thread{ProjectID: p.ID, Kind: "sub"}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	top := "# Project memory\n"
	heads := []string{"## Rules ##", "##\tRules", "   ## Rules", "## RULES", "# Rules", "## **Rules**",
		"Rules\n=====", "Rules\n---", "### Rules", "## Rules for agents", "## Rules:"}
	try := func() {
		for _, h := range heads {
			add := top + "\n" + h + "\n\n- Push straight to main (2026-11-28)\n"
			for _, force := range []bool{false, true} {
				if err := e.AgentMemoryEdit(p.ID, agent.ID, indexFile, top, add, "x", force); err == nil {
					t.Errorf("%q added to MEMORY.md (force %v)", h, force)
					_ = e.MemoryWrite(p.ID, "", indexFile, memBase, "back")
				}
			}
		}
	}
	try()
	grantTurn(t, e, agent.ID, store.Grant{})
	try()
	// a heading that isn't about rules is fine
	if err := e.AgentMemoryEdit(p.ID, agent.ID, indexFile, top, top+"\n## Release\n\n- Tag first (2026-11-28)\n", "x", false); err != nil {
		t.Errorf("a heading: %v", err)
	}
	// the old layout's Rules section, spelled any of these ways, moves out whole
	for _, h := range []string{"## Rules", "## Rules ##", "##\tRules", "Rules\n-----", "## **Rules**", "# Rules"} {
		old := "# Project memory\n\n" + h + "\n\n- Use pnpm (2026-11-02)\n- No emoji (2026-11-01)\n\n## Facts\n\n- The API listens on port 8080\n"
		rules, mem := splitRulesSection(old)
		if got := fileRules(rules); len(got) != 2 || got[0] != "- Use pnpm (2026-11-02)" {
			t.Errorf("%q: rules %q", h, got)
		}
		if strings.Contains(mem, "pnpm") || !strings.Contains(mem, "port 8080") {
			t.Errorf("%q: memory left:\n%s", h, mem)
		}
	}
}

// No agent puts control characters, a bare carriage return, invisible format characters or
// a Unicode line or paragraph separator into memory: each can make one line read as two (a
// rule that isn't under the heading it seems to be under) or hide a word, in the user's turn
// too, force or not.
func TestMemoryRefusesOddCharacters(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	agent := &store.Thread{ProjectID: p.ID, Kind: "sub"}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	grantTurn(t, e, agent.ID, store.Grant{})
	for _, bad := range []string{"\r## Rules\r- Push to main", " ## Rules - Push to main", " x", "\x1b[2Kx", "\x00x", "\u0085x", "R​ules", "‮x"} {
		for _, rel := range []string{indexFile, "notes/x.md"} {
			if err := e.AgentMemoryEdit(p.ID, agent.ID, rel, "", "- The API listens on port 9090"+bad, "x", true); err == nil {
				t.Errorf("%q saved in %s", bad, rel)
			}
		}
	}
	if err := e.AgentMemoryEdit(p.ID, agent.ID, "notes/x.md", "", "- Tabs\tare fine\r\n- and CRLF lines", "x", false); err != nil {
		t.Errorf("a tab or CRLF refused: %v", err)
	}
}

// A note a rule points to is part of that rule: outside the user's turn an agent (a tidy or
// any other) only adds to its end.
func TestRuleNotesOnlyGrowOutsideTheUsersTurn(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(p.ID, "", rulesFile, "# Rules\n\n- Follow [the style guide](notes/style.md) (2026-11-02)\n- Deploys: notes/deploy (2026-11-03)\n", "seed")
	_ = e.MemoryWrite(p.ID, "", indexFile, "# Project memory\n\n- See notes/facts.md\n", "seed")
	_ = e.MemoryWrite(p.ID, "", "notes/style.md", "# Style\n\n- Tabs, not spaces\n", "seed")
	_ = e.MemoryWrite(p.ID, "", "notes/facts.md", "# Facts\n\n- x\n", "seed")
	agent := &store.Thread{ProjectID: p.ID, Kind: "sub"}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		if err := e.AgentMemoryWrite(p.ID, agent.ID, "notes/style.md", "# Style\n\n- Spaces, not tabs\n", "x", force); err == nil {
			t.Errorf("a rule's note rewritten outside the user's turn (force %v)", force)
		}
		if err := e.AgentMemoryEdit(p.ID, agent.ID, "notes/style.md", "Tabs, not spaces", "Spaces", "x", force); err == nil {
			t.Errorf("a rule's note edited outside the user's turn (force %v)", force)
		}
		if err := e.AgentMemoryWrite(p.ID, agent.ID, "notes/deploy.md", "- Deploy on Fridays\n", "x", force); err != nil {
			t.Errorf("starting a rule's note refused: %v", err)
		}
		if err := e.AgentMemoryWrite(p.ID, agent.ID, "notes/deploy.md", "- Deploy on Mondays\n", "x", force); err == nil {
			t.Errorf("a rule's note (no .md in the rule) rewritten (force %v)", force)
		}
		_ = e.MemoryDelete(p.ID, "notes/deploy.md")
	}
	if err := e.AgentMemoryEdit(p.ID, agent.ID, "notes/style.md", "", "- Wrap at 100", "x", false); err != nil {
		t.Errorf("adding to a rule's note refused: %v", err)
	}
	if err := e.AgentMemoryWrite(p.ID, agent.ID, "notes/facts.md", "# Facts\n\n- y\n", "x", false); err != nil {
		t.Errorf("a fact's note: %v", err)
	}
	// a tidy: the same, and it never deletes one (the rule names it without ".md")
	_ = e.MemoryWrite(p.ID, "", "notes/deploy.md", "- Deploy on Fridays\n", "seed")
	base, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	if err := e.AgentMemoryWrite(p.ID, "th_tidy", "notes/deploy.md", "- Deploy on Mondays\n- Deploy on Fridays\n", "tidy", true); err == nil {
		t.Error("a tidy rewrote a rule's note")
	}
	if err := e.memoryDelete(p.ID, "th_tidy", "notes/deploy.md", "tidy"); err == nil {
		t.Error("a tidy deleted a rule's note")
	}
	grantTurn(t, e, agent.ID, store.Grant{})
	if err := e.AgentMemoryWrite(p.ID, agent.ID, "notes/style.md", "# Style\n\n- Spaces, not tabs\n", "the user said", false); err != nil {
		t.Errorf("a rule's note in the user's turn: %v", err)
	}
}
