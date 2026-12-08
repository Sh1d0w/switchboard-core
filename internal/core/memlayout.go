package core

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// A project's memory keeps three kinds of things apart, each in its own place:
//
//   - RULES.md: the user's rules, one line each: how to work and what never to do. Every agent
//     has them in its instructions, whole. Only the user changes them (in the app, or an agent
//     in a turn the user's own message started), so a rule changes as soon as the user changes
//     their mind, and never by itself.
//   - MEMORY.md and notes/: facts about the project (how to build and test, gotchas, decisions
//     and their reasons). Not in the instructions: the passages a message is about are recalled
//     with it (memrecall.go), and agents search the rest.
//   - work/: what was done, a dated entry per finished agent (its report), written by
//     Switchboard (worklog.go). Recalled and searched like facts; never rules.
//
// archive/ holds facts a memory tidy retired (no longer true, or history): searchable, never
// recalled on their own.
const (
	rulesFile  = "RULES.md"
	indexFile  = "MEMORY.md"
	workDir    = "work/"
	archiveDir = "archive/"
)

// The files a new project's memory starts with. The prompt explains them; no prose here, so
// nothing generic turns up in memory search.
const (
	rulesTemplate  = "# Rules\n\n"
	memoryTemplate = "# Project memory\n\n"
)

// lineEntries: a file whose entries are its lines (each is a passage of its own in search).
func lineEntries(rel string) bool {
	rel = memRel(rel)
	return rel == rulesFile || rel == indexFile || strings.HasPrefix(rel, archiveDir)
}

// fileRules are RULES.md's rules: every line of it that's text (headings, blank lines and
// code blocks aside), read as the guard reads headings (memrules.go).
func fileRules(text string) []string {
	var out []string
	for _, g := range guardLines(text) {
		if g.text != "" && !g.fence && g.level == 0 {
			out = append(out, g.text)
		}
	}
	return out
}

// rulesNonEntries are RULES.md's lines that aren't rules: headings, code fences and what's
// between them (trimmed). Agents add none: whatever they hold would read as a rule unguarded.
func rulesNonEntries(text string) []string {
	var out []string
	for _, g := range guardLines(text) {
		if g.text != "" && (g.fence || g.level != 0) {
			out = append(out, g.text)
		}
	}
	return out
}

// readRules is the project's RULES.md ("" when it has none yet).
func (e *Engine) readRules(projectID string) string {
	b, _ := os.ReadFile(filepath.Join(e.memoryDir(projectID), rulesFile))
	return string(b)
}

// migrateMemoryLayouts moves every project's rules out of MEMORY.md into RULES.md, once
// (memory from before RULES.md: its "## Rules" section). It runs before anything else uses
// memory.
func (e *Engine) migrateMemoryLayouts() {
	ps, err := e.st.Projects()
	if err != nil {
		log.Printf("memory layout: %v", err)
		return
	}
	for _, p := range ps {
		if err := e.migrateMemoryLayout(p.ID); err != nil {
			log.Printf("memory layout %s: %v", p.ID, err)
		}
	}
}

func (e *Engine) migrateMemoryLayout(projectID string) error {
	d := e.memoryDir(projectID)
	if _, err := os.Stat(filepath.Join(d, ".git")); err != nil {
		return nil // (made with the new layout when first used)
	}
	if _, err := os.Stat(filepath.Join(d, rulesFile)); err == nil {
		return nil
	}
	l := e.lock("memory:" + projectID)
	l.Lock()
	defer l.Unlock()
	mem, _ := os.ReadFile(filepath.Join(d, indexFile))
	rules, facts := splitRulesSection(string(mem))
	if err := os.WriteFile(filepath.Join(d, rulesFile), []byte(rules), 0o644); err != nil {
		return err
	}
	if facts != string(mem) {
		if err := os.WriteFile(filepath.Join(d, indexFile), []byte(facts), 0o644); err != nil {
			return err
		}
	}
	if _, err := git(d, "add", "-A"); err != nil {
		return err
	}
	if out, err := git(d, "commit", "-q", "-m", "Move the user's rules from MEMORY.md to RULES.md", "--author", switchboardAuthor); err != nil && !strings.Contains(out, "nothing to commit") {
		return err
	}
	e.memIndexed.Delete(projectID) // (indexed again as it's first searched)
	return nil
}

// splitRulesSection takes MEMORY.md's rules sections (under "## Rules", or any h1 or h2 that
// reads as one: memrules.go) out of it: RULES.md's text, and MEMORY.md's without them (and
// without an empty "## Facts" heading, the old template's).
func splitRulesSection(mem string) (rules, facts string) {
	lines := strings.Split(mem, "\n")
	g := guardLines(mem)
	var r, f []string
	in := false
	for i, line := range lines {
		if g[i].level > 0 && g[i].level <= 2 {
			in = rulesTitle(g[i].title)
			if in {
				continue
			}
		}
		if g[i].level < 0 { // a setext heading's text or underline: with the heading it belongs to
			if in || (i+1 < len(g) && g[i+1].level > 0 && rulesTitle(g[i+1].title)) {
				continue
			}
		}
		switch {
		case in && g[i].text != "" && !g[i].fence && g[i].level == 0:
			r = append(r, g[i].text)
		case in:
		default:
			f = append(f, line)
		}
	}
	rules = rulesTemplate
	if len(r) > 0 {
		rules += strings.Join(r, "\n") + "\n"
	}
	facts = strings.Join(f, "\n")
	if len(entryLines(facts)) == 0 { // (headings only: the old template's)
		return rules, memoryTemplate
	}
	return rules, facts
}

// switchboardAuthor is the author of the commits Switchboard makes itself (the layout's move,
// the work log).
const switchboardAuthor = "Switchboard <switchboard@switchboard.local>"

// over-budget rules aren't cut silently: the agent reads that some are missing, and where
const maxRulesPreamble = 16000

// rulesPreamble is RULES.md as every agent's instructions hold it: whole, up to
// maxRulesPreamble, then cut at a line with a note of how many rules are left out.
func rulesPreamble(rules string) string {
	rules = strings.TrimSpace(rules)
	if len(rules) <= maxRulesPreamble {
		return rules
	}
	cutAt := strings.LastIndex(rules[:maxRulesPreamble], "\n")
	if cutAt < 0 {
		cutAt = maxRulesPreamble
	}
	left := len(fileRules(rules[cutAt:]))
	return rules[:cutAt] + fmt.Sprintf("\n\n(%d more rules didn't fit here: read RULES.md with memory_read. Follow them as well.)", left)
}
