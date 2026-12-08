package core

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The duplicate check: when an agent adds lines to MEMORY.md or RULES.md (memory_edit or
// memory_write), each new line is compared with the entries already there (and a fact with
// the user's rules). A near-duplicate isn't saved:
// the agent is told which entry it resembles, to update that one instead (or, for one of the
// user's rules, to ask the user), or to pass force when it's genuinely different. A new notes
// file is checked the same way against the other notes' titles. The user's own edits (the
// app) are never checked.
//
// Lines are compared as sets of stemmed words, without dates, list markers and common
// words, by Jaccard similarity (and containment, for a line restating part of another). Two
// lines that differ in a negation, a number or a name-like token (a path, a command, a
// version) are never duplicates: that difference is the point. No model is asked.

const (
	dupJaccard   = 0.7 // shared words / all words: a reworded or reordered line
	dupContained = 0.5 // ... at least this, when one line's words all occur in the other
)

// DuplicateError: what an agent wanted to save is too close to an entry already there.
type DuplicateError struct {
	Path     string // the file holding the similar entry
	Line     int    // its line in that file (1-based; 0 for a note's title; -1: both are new)
	Existing string // the entry, verbatim (usable as memory_edit's old)
	New      string
	Rule     bool // the entry is one of the user's rules
}

func (d *DuplicateError) Error() string {
	switch {
	case d.Line < 0:
		return fmt.Sprintf("Not saved: two of the lines you're adding say nearly the same:\n%s\n%s\n"+
			"Keep one (merge them); if they're genuinely different, call again with force: true.", d.Existing, d.New)
	case d.Line == 0:
		return fmt.Sprintf("Not saved: %s already covers this topic (%q). Add to it with memory_edit instead; "+
			"if this is genuinely a different topic, call again with force: true.", d.Path, d.Existing)
	case d.Rule:
		return fmt.Sprintf("Not saved: %q looks like the user's rule in %s (line %d):\n%s\n"+
			"Rules are the user's decisions: ask the user (switchboard_ask_user) before changing it. "+
			"If yours is genuinely a different point, call again with force: true.", d.New, d.Path, d.Line, d.Existing)
	}
	return fmt.Sprintf("Not saved: %q is very like an entry already in %s (line %d):\n%s\n"+
		"If it updates that entry, change it with memory_edit (old: that line, new: the updated line). "+
		"If it's genuinely different, call again with force: true.", d.New, d.Path, d.Line, d.Existing)
}

var (
	isoDate    = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2})?)?\b`)
	listMarker = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(?:\[[ xX]\]\s+)?`)
)

// common words that say nothing about what an entry is about
var memStopWords = map[string]bool{}

// words that turn a line's meaning around: lines differing in one aren't duplicates
var negations = map[string]bool{"not": true, "no": true, "never": true, "don't": true, "dont": true, "avoid": true,
	"avoids": true, "without": true, "nor": true, "isn't": true, "doesn't": true, "can't": true, "won't": true, "shouldn't": true}

func init() {
	for _, w := range strings.Fields(`a an the and or but if of to in on at by for from with into onto as is are was were be been
		being it its this that these those there here we our us you your they their them i me my he she his her so then than
		which who whom what when where while how all any each every both some such via per about over under also just only
		can could should would will shall may might must do does did done has have had having up out more most very`) {
		memStopWords[w] = true
	}
}

// stem strips common English endings, so "tests", "tested" and "testing" compare equal.
// (Rough on purpose: it only has to map a word's forms to the same key.)
func stem(w string) string {
	if len(w) <= 3 {
		return strings.TrimSuffix(w, "e")
	}
	switch {
	case strings.HasSuffix(w, "ies") && len(w) > 4:
		w = w[:len(w)-3] + "y"
	case strings.HasSuffix(w, "sses"):
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us") && !strings.HasSuffix(w, "is"):
		w = w[:len(w)-1]
	}
	for _, suf := range []string{"ingly", "edly", "ing", "ed", "ly"} {
		if strings.HasSuffix(w, suf) && len(w)-len(suf) >= 2 {
			w = w[:len(w)-len(suf)]
			if n := len(w); n >= 3 && w[n-1] == w[n-2] && !strings.ContainsRune("lsz", rune(w[n-1])) {
				w = w[:n-1] // running → run
			}
			break
		}
	}
	if len(w) >= 3 {
		w = strings.TrimSuffix(w, "e") // use, used, using → us
	}
	return w
}

// entryText is a line without its list marker, emphasis and dates: what it says.
func entryText(line string) string {
	s := listMarker.ReplaceAllString(line, "")
	s = isoDate.ReplaceAllString(s, "")
	s = strings.NewReplacer("**", "", "__", "", "`", "").Replace(s)
	s = strings.TrimSpace(s)
	for _, empty := range []string{"()", "[]", "( )", "—", "-", ":"} { // a date's leftovers
		s = strings.TrimSpace(strings.TrimSuffix(s, empty))
	}
	return s
}

func entryWords(line string) map[string]bool {
	out := map[string]bool{}
	for _, w := range splitWords(entryText(line)) {
		if len(w) < 2 || memStopWords[w] || len(w) > 64 {
			continue
		}
		out[stem(w)] = true
	}
	return out
}

// pointTokens are a line's words as written (lower case, outer punctuation trimmed, dates
// and list marker gone) that carry its point exactly: negations, numbers and name-like
// tokens (with digits, -, _, ., /: paths, versions, ports). Code in backticks is compared
// separately (codeSpans).
func pointTokens(line string) map[string]bool {
	out := map[string]bool{}
	s := isoDate.ReplaceAllString(listMarker.ReplaceAllString(line, ""), "")
	for _, f := range strings.Fields(strings.ToLower(s)) {
		f = strings.Trim(f, "`*_\"'()[]{},;:!?")
		f = strings.TrimSuffix(f, ".")
		if f == "" {
			continue
		}
		if negations[f] || strings.ContainsAny(f, "0123456789-_./") {
			out[f] = true
		}
	}
	return out
}

func wordOverlap(a, b map[string]bool) (jaccard, contained float64) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0
	}
	shared := 0
	for w := range a {
		if b[w] {
			shared++
		}
	}
	return float64(shared) / float64(len(a)+len(b)-shared), float64(shared) / float64(min(len(a), len(b)))
}

// similarEntries: two entries say the same thing in (nearly) the same words, and don't
// differ in a negation, a number or a name.
func similarEntries(a, b string) bool {
	aw, bw := entryWords(a), entryWords(b)
	if len(aw) < 2 || len(bw) < 2 {
		return false // too short to judge ("- See notes/x.md")
	}
	j, c := wordOverlap(aw, bw)
	if j < dupJaccard && !(c == 1 && j >= dupContained) {
		return false
	}
	ap, bp := pointTokens(a), pointTokens(b)
	for t := range ap {
		if !bp[t] {
			return false
		}
	}
	for t := range bp {
		if !ap[t] {
			return false
		}
	}
	// a command or name in backticks must be in the other line too (with or without them)
	at, bt := plainText(a), plainText(b)
	for _, s := range codeSpans(a) {
		if !strings.Contains(bt, s) {
			return false
		}
	}
	for _, s := range codeSpans(b) {
		if !strings.Contains(at, s) {
			return false
		}
	}
	return true
}

var codeSpan = regexp.MustCompile("`([^`]+)`")

// codeSpans are a line's `code` spans, lower case, spaces collapsed.
func codeSpans(line string) []string {
	var out []string
	for _, m := range codeSpan.FindAllStringSubmatch(line, -1) {
		if s := strings.Join(strings.Fields(strings.ToLower(m[1])), " "); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// plainText is a line in lower case without backticks, spaces collapsed.
func plainText(line string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(line, "`", ""))), " ")
}

// entryLines are the lines of a memory file that hold entries (not headings, blank lines
// or code), trimmed.
func entryLines(text string) []string {
	var out []string
	fenced := false
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || t == "" || headingLevel(t) > 0 {
			continue
		}
		out = append(out, t)
	}
	return out
}

// ruleLines are the entries under a "## Rules" heading in a memory file (MEMORY.md held the
// user's rules there before RULES.md: memlayout.go moves them); ok is false when there's no
// such heading.
func ruleLines(text string) (rules []string, ok bool) {
	rules, _, ok = indexEntries(text)
	return rules, ok
}

// indexEntries splits a file's entries into those under "## Rules" (and any other h1 or h2
// that reads as one: memrules.go) and the facts (every other entry); ok: there's a Rules
// heading. MEMORY.md, which has none, is facts only.
func indexEntries(text string) (rules, facts []string, ok bool) {
	in := false
	for _, g := range guardLines(text) {
		if g.level > 0 {
			if g.level <= 2 {
				in = rulesTitle(g.title)
				ok = ok || in
			}
			continue
		}
		switch {
		case g.text == "" || g.fence || g.level < 0:
		case in:
			rules = append(rules, g.text)
		default:
			facts = append(facts, g.text)
		}
	}
	return rules, facts, ok
}

// addedEntries splits next's entries into those already in cur (kept) and new ones.
func addedEntries(cur, next string) (kept, added []string) {
	have := map[string]int{}
	for _, l := range entryLines(cur) {
		have[l]++
	}
	for _, l := range entryLines(next) {
		if have[l] > 0 {
			have[l]--
			kept = append(kept, l)
		} else {
			added = append(added, l)
		}
	}
	return kept, added
}

// findDuplicate: the first entry next adds to MEMORY.md or RULES.md that is a near-duplicate
// of one it keeps (or of another it adds). cur is the file as it is; in RULES.md every
// entry is one of the user's rules.
func findDuplicate(rel, cur, next string) *DuplicateError {
	kept, added := addedEntries(cur, next)
	if len(added) == 0 {
		return nil
	}
	curLines := strings.Split(cur, "\n")
	lineOf := func(entry string) int {
		for i, l := range curLines {
			if strings.TrimSpace(l) == entry {
				return i + 1
			}
		}
		return 0
	}
	isRule := map[string]bool{}
	if memRel(rel) == rulesFile {
		for _, r := range fileRules(cur) {
			isRule[r] = true
		}
	}
	type cand struct {
		text  string
		added bool
	}
	var seen []cand
	for _, k := range kept {
		seen = append(seen, cand{k, false})
	}
	for _, a := range added {
		for _, c := range seen {
			if !similarEntries(a, c.text) {
				continue
			}
			d := &DuplicateError{Path: rel, Line: -1, Existing: c.text, New: a}
			if !c.added {
				d.Line, d.Rule = max(lineOf(c.text), 1), isRule[c.text]
			}
			return d
		}
		seen = append(seen, cand{a, true})
	}
	return nil
}

// findRuleDuplicate: the first line next adds to MEMORY.md that says what one of the user's
// rules (RULES.md) says: a rule isn't kept twice, as a fact too.
func findRuleDuplicate(rules, cur, next string) *DuplicateError {
	_, added := addedEntries(cur, next)
	for _, a := range added {
		for i, l := range strings.Split(rules, "\n") {
			r := strings.TrimSpace(l)
			if r != "" && slicesContains(fileRules(rules), r) && similarEntries(a, r) {
				return &DuplicateError{Path: rulesFile, Line: i + 1, Existing: r, New: a, Rule: true}
			}
		}
	}
	return nil
}

// noteTitle is what a notes file is about: its first heading or line, and its name.
func noteTitle(rel, text string) (string, map[string]bool) {
	title := ""
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(l, "# ")); l != "" {
			title = l
			break
		}
	}
	words := entryWords(title)
	base := strings.TrimSuffix(filepath.Base(rel), ".md")
	for w := range entryWords(strings.NewReplacer("-", " ", "_", " ").Replace(base)) {
		words[w] = true
	}
	return title, words
}

// findDuplicateNote: a new notes file whose title matches another note's (titles of at
// least two meaningful words: "Testing" alone says too little to judge).
func (e *Engine) findDuplicateNote(projectID, rel, content string) *DuplicateError {
	_, words := noteTitle(rel, content)
	if len(words) < 2 {
		return nil
	}
	files, err := e.MemoryList(projectID)
	if err != nil {
		return nil
	}
	for _, f := range files {
		if f == indexFile || f == memRel(rel) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(e.memoryDir(projectID), f))
		if err != nil {
			continue
		}
		title, other := noteTitle(f, string(b))
		if j, _ := wordOverlap(words, other); len(other) >= 2 && j >= dupJaccard {
			return &DuplicateError{Path: f, Existing: title, New: rel}
		}
	}
	return nil
}

// the memory tools' force argument: save even what looks like a duplicate
var forceArg = map[string]any{"type": "boolean", "description": "Save even though it looks like an existing entry (only when it's genuinely different)"}

func forced(args map[string]any) bool {
	switch v := args["force"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

// memoryDeleteTool removes a notes file; only a memory tidy has it (toolsFor).
var memoryDeleteTool = ToolDef{"memory_delete", "Delete a notes file from project memory (not MEMORY.md). Git keeps its history.",
	obj(map[string]any{"path": str("Path of the notes file, e.g. notes/old-topic.md"), "reason": str("Why: e.g. nothing points to it and what it says is no longer true")}, "path", "reason")}

// checkMemoryWrite checks an agent's write: cur is the file now (existed: it's there), next
// what it would be. Nobody empties MEMORY.md, and work/ is Switchboard's own (worklog.go).
// The user's rules (RULES.md) change (are added, reworded or removed) only in a turn the
// user's own message started, never by a memory tidy, and nothing but rules goes there
// (checkRules); MEMORY.md gets no rules heading (rules are RULES.md's). A memory tidy keeps
// every fact as it was when it started, but for those it moved to a note or the archive
// (checkTidyFacts), and takes nothing out of the notes memory relies on (checkTidyNote). No
// agent writes a control or invisible character (checkOddCharacters), and a note one of the
// rules points to only grows outside the user's turn (checkRuleNote). All of that even with
// force; and unless force, no near-duplicates.
func (e *Engine) checkMemoryWrite(t *tidyRun, projectID, threadID, rel, cur, next string, existed, force bool) error {
	rel = memRel(rel)
	index, rules := rel == indexFile, rel == rulesFile
	if index && strings.TrimSpace(next) == "" {
		return fmt.Errorf("MEMORY.md can't be emptied: it's every agent's memory of this project's facts. Change its entries with memory_edit")
	}
	if strings.HasPrefix(rel, workDir) {
		return fmt.Errorf("Not saved: work/ is Switchboard's log of finished work, written from agents' reports. " +
			"Put facts in MEMORY.md or notes/, and the user's rules in RULES.md")
	}
	if err := checkOddCharacters(rel, cur, next); err != nil {
		return err
	}
	if strings.HasPrefix(rel, archiveDir) {
		if l := firstDropped(cur, next); l != "" {
			return fmt.Errorf("Not saved: it would take %q out of the archive. The archive only grows: add retired facts to it, "+
				"one line each (only the user removes them)", cut(l, 200))
		}
	}
	if strings.HasPrefix(rel, "notes/") && (t != nil || !e.st.Grant(threadID).User) {
		if err := checkRuleNote(e.readRules(projectID), rel, cur, next); err != nil {
			return err
		}
	}
	if rules {
		mayChange, hint := e.st.Grant(threadID).User, agentRuleHint
		if t != nil {
			mayChange, hint = false, tidyRuleHint
		}
		if err := checkRules(cur, next, mayChange, hint); err != nil {
			return err
		}
	}
	if index {
		if h := newRulesHeadings(cur, next); h != "" {
			return fmt.Errorf("Not saved: %q would be a rules heading in MEMORY.md, which holds facts. The user's rules are in RULES.md, "+
				"one line each (changed only in a turn the user's own message started)", cut(h, 200))
		}
	}
	if index && t != nil {
		if limit := len(cur) + max(len(cur)/10, tidyGrowth); len(next) > limit {
			return fmt.Errorf("Not saved: a tidy makes MEMORY.md shorter, and this would make it %d bytes (from %d). Move detail into notes/ instead", len(next), len(cur))
		}
		base, _ := e.memoryAt(projectID, t.Base, indexFile)
		if err := checkTidyFacts(base, cur, next, e.movedOut(projectID, threadID, t.Base)); err != nil {
			return err
		}
	}
	if !index && t != nil && existed {
		if err := e.checkTidyNote(projectID, threadID, t.Base, rel, cur, next); err != nil {
			return err
		}
	}
	if force {
		return nil
	}
	if index || rules {
		if d := findDuplicate(rel, cur, next); d != nil {
			return d
		}
		if index {
			if d := findRuleDuplicate(e.readRules(projectID), cur, next); d != nil {
				return d
			}
		}
		return nil
	}
	if !existed && strings.HasPrefix(rel, "notes/") {
		if d := e.findDuplicateNote(projectID, rel, next); d != nil {
			return d
		}
	}
	return nil
}

// what an agent refused a rule change is told to do instead
const (
	tidyRuleHint  = "To change or remove one, ask the user with switchboard_ask_user (rule, update_to)"
	agentRuleHint = "An agent adds, changes or removes a rule only in a turn the user's own message started (force doesn't change that). " +
		"Ask the user (switchboard_ask_user), or tell them in your reply, and leave the rule as it is"
)

// checkRules guards RULES.md (the user's decisions, which every agent follows), whatever the
// write asks for: only rule lines go there (no heading, code block or other line that isn't
// an entry: those would be read as rules unguarded). Unless mayChange (a turn the user's own
// message started), every distinct rule stays word for word (only exact repeats may go) and
// none is added. hint says what to do instead.
func checkRules(cur, next string, mayChange bool, hint string) error {
	extra := map[string]int{}
	for _, l := range rulesNonEntries(cur) {
		extra[l]++
	}
	for _, l := range rulesNonEntries(next) {
		if extra[l] == 0 {
			return fmt.Errorf("Not saved: %q would be in RULES.md, which holds only the rules themselves, one line each "+
				"(no headings or code blocks). Put facts in MEMORY.md or notes/", cut(l, 200))
		}
		extra[l]--
	}
	if mayChange {
		return nil
	}
	was, now := fileRules(cur), fileRules(next)
	keep := map[string]bool{}
	for _, r := range was {
		keep[r] = true
	}
	have := map[string]bool{}
	for _, r := range now {
		if !keep[r] {
			return fmt.Errorf("Not saved: %q would be a new or changed rule in RULES.md. Rules are the user's decisions: "+
				"you may only remove exact repeats of a rule. %s", cut(r, 200), hint)
		}
		have[r] = true
	}
	for _, r := range was {
		if !have[r] {
			return fmt.Errorf("Not saved: it would drop the user's rule %q. Rules stay word for word. %s", cut(r, 200), hint)
		}
	}
	return nil
}

// a new fact line replaces an old one when they share at least this much (stemmed words)
const factUpdate = 0.5

// checkTidyFacts is what a memory tidy may do to MEMORY.md's facts, whatever it asks for. A
// fact that was there may go only when:
//   - the same line, or one saying the same (a near-duplicate), stays; or
//   - a new line in the same write is an updated version of it (factUpdate of its words), and
//     a new line takes the place of several old ones only when those were near-duplicates of
//     each other; or
//   - moved(line, next): the tidy wrote it, in full, to a note this run, and next points to
//     that note.
//
// Anything else (dropping a fact, folding different facts into one) is refused. A line that
// only adds or takes away a negation ("not", "never", "no", "don't"...) turns a fact around:
// it's no update. And an update is measured against the fact as it was when the tidy started
// (base, MEMORY.md then; "" when unknown), so small steps can't wear a fact away.
func checkTidyFacts(base, cur, next string, moved func(line, next string) bool) error {
	_, was, _ := indexEntries(cur)
	_, now, _ := indexEntries(next)
	_, before, _ := indexEntries(base)
	// origin is the fact at the start that g is a version of (g itself, or the start's fact
	// it best updates, among those no longer there as they were); "" for one added since
	origin := func(g string) string {
		if base == "" || slicesContains(before, g) {
			return g
		}
		best, score := "", 0.0
		for _, b := range before {
			if slicesContains(was, b) {
				continue
			}
			if j, _ := wordOverlap(entryWords(b), entryWords(g)); j >= factUpdate && j > score {
				best, score = b, j
			}
		}
		return best
	}
	have := map[string]int{}
	for _, f := range was {
		have[f]++
	}
	var added []string
	for _, f := range now {
		if have[f] > 0 {
			have[f]--
		} else {
			added = append(added, f)
		}
	}
	gone := []string{}
	for _, f := range was {
		if have[f] > 0 {
			have[f]--
			gone = append(gone, f)
		}
	}
	for _, g := range gone { // (whatever else keeps it: a fact turned around is a new one)
		for _, a := range added {
			if negationOnly(g, a) {
				return fmt.Errorf("Not saved: %q only adds or removes a negation in %q: that turns the fact around, it doesn't update it. "+
					"Leave it as it is, and mention it in your report", cut(a, 160), cut(g, 160))
			}
		}
	}
	// kept checks the line that keeps g against the fact g is a version of at the start
	kept := func(g, by string) error {
		if o := origin(g); o != "" && o != g && !similarEntries(o, by) {
			if j, _ := wordOverlap(entryWords(o), entryWords(by)); j < factUpdate {
				return fmt.Errorf("Not saved: %q is too far from the fact as it was when this tidy started, %q: "+
					"an update keeps what the fact says. Leave it, or correct that fact in one step", cut(by, 160), cut(o, 160))
			}
		}
		return nil
	}
	replaces := map[string][]string{} // a new line -> the old ones it updates
	for _, g := range gone {
		if slicesContains(now, g) {
			continue // (a) it stays...
		}
		if s := similarIn(g, now); s != "" {
			if err := kept(g, s); err != nil {
				return err
			}
			continue // ...or a line saying the same does
		}
		best, score := "", 0.0
		for _, a := range added {
			if j, _ := wordOverlap(entryWords(g), entryWords(a)); j >= factUpdate && j > score {
				best, score = a, j
			}
		}
		if best != "" {
			if err := kept(g, best); err != nil {
				return err
			}
			replaces[best] = append(replaces[best], g) // (b) updated
			continue
		}
		if moved != nil && moved(g, next) {
			continue // (c) moved to a note
		}
		return fmt.Errorf("Not saved: facts can only be updated, not dropped: this edit removes %q. "+
			"Leave it, or replace it with a corrected version of the same fact", cut(g, 200))
	}
	for a, olds := range replaces {
		for i := range olds {
			for _, o := range olds[i+1:] {
				if !similarEntries(olds[i], o) {
					return fmt.Errorf("Not saved: facts can only be updated, not merged with different ones: %q would replace both %q and %q. "+
						"Keep them apart, or correct each one", cut(a, 160), cut(olds[i], 160), cut(o, 160))
				}
			}
		}
	}
	return nil
}

// negationOnly: a and b say the same but for negations ("not", "never", "no", "don't", ...),
// which one has and the other hasn't (dates, list markers and emphasis aside).
func negationOnly(a, b string) bool {
	words := func(s string) (map[string]bool, int) {
		out, negs := map[string]bool{}, 0
		for _, f := range strings.Fields(strings.ToLower(entryText(s))) {
			f = strings.Trim(strings.ReplaceAll(f, "’", "'"), "`*_\"()[]{},;:!?.")
			switch {
			case f == "":
			case negations[f] || f == "cannot" || strings.HasSuffix(f, "n't"):
				negs++
			default:
				for _, w := range splitWords(f) {
					if len(w) >= 2 && !memStopWords[w] {
						out[stem(w)] = true
					}
				}
			}
		}
		return out, negs
	}
	aw, an := words(a)
	bw, bn := words(b)
	if an == bn || len(aw) != len(bw) {
		return false
	}
	for w := range aw {
		if !bw[w] {
			return false
		}
	}
	return true
}

// memoryAt is a memory file as it was at a commit ("" and an error when unknown).
func (e *Engine) memoryAt(projectID, commit, rel string) (string, error) {
	if !ValidSHA(commit) {
		return "", fmt.Errorf("no such commit")
	}
	return git(e.memoryDir(projectID), "show", commit+":"+memRel(rel))
}

// tidyNotes are the notes a memory tidy wrote this run (since base).
func (e *Engine) tidyNotes(projectID, threadID, base string) []string {
	if !ValidSHA(base) || !validChatID(threadID) {
		return nil
	}
	out, err := git(e.memoryDir(projectID), "log", "--format=", "--name-only", "--fixed-strings",
		"--author=<agent-"+threadID+"@switchboard.local>", base+"..HEAD", "--", "notes")
	if err != nil {
		return nil
	}
	var notes []string
	for _, f := range strings.Fields(out) {
		if strings.HasPrefix(f, "notes/") && !slicesContains(notes, f) {
			notes = append(notes, f)
		}
	}
	return notes
}

// keptNote: a note memory relies on, which a tidy may add to but not take from, nor delete:
// one MEMORY.md points to, or one the tidy moved facts into this run.
func (e *Engine) keptNote(projectID, threadID, base, rel string) bool {
	rel = memRel(rel)
	mem, _ := e.MemoryRead(projectID, indexFile)
	return strings.Contains(mem, rel) || strings.Contains(e.readRules(projectID), rel) || slicesContains(e.tidyNotes(projectID, threadID, base), rel)
}

// checkTidyNote is what a memory tidy may do to a notes file that memory relies on
// (keptNote): add to it; every line it holds stays.
func (e *Engine) checkTidyNote(projectID, threadID, base, rel, cur, next string) error {
	if !strings.HasPrefix(memRel(rel), "notes/") || !e.keptNote(projectID, threadID, base, rel) {
		return nil
	}
	_, added := addedEntries(next, cur) // (cur's lines that next doesn't keep)
	if len(added) > 0 {
		return fmt.Errorf("Not saved: %s is a note memory relies on (MEMORY.md points to it, or you moved facts into it), "+
			"so a tidy only adds to it: this would take out %q", memRel(rel), cut(added[0], 200))
	}
	return nil
}

func slicesContains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// similarIn is the first of others (not line itself) that says the same as line, or "".
func similarIn(line string, others []string) string {
	for _, o := range others {
		if o != line && similarEntries(line, o) {
			return o
		}
	}
	return ""
}

// normNote is text as a note's content is compared with a fact moved into it: without
// formatting, dates and list markers, spaces collapsed, lower case.
func normNote(s string) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if t := entryText(l); t != "" {
			lines = append(lines, t)
		}
	}
	return strings.ToLower(strings.Join(strings.Fields(strings.Join(lines, " ")), " "))
}

// movedOut: line is in full in a note the tidy wrote this run (since base) that next points
// to, or in an archive file it wrote this run (archived facts need no pointer: they're
// retired, found by search).
// A fact may also go when it only repeats one of the user's rules: the rule says it.
func (e *Engine) movedOut(projectID, threadID, base string) func(line, next string) bool {
	notes := e.movedToNotes(projectID, threadID, base)
	rules := fileRules(e.readRules(projectID))
	return func(line, next string) bool {
		for _, r := range rules {
			if similarEntries(line, r) {
				return true
			}
		}
		return notes(line, next) || e.archivedThisRun(projectID, threadID, base, line)
	}
}

// firstDropped: the first non-blank line of cur that next doesn't keep (as many times).
func firstDropped(cur, next string) string {
	have := map[string]int{}
	for _, l := range strings.Split(next, "\n") {
		have[strings.TrimSpace(l)]++
	}
	for _, l := range strings.Split(cur, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if have[l] == 0 {
			return l
		}
		have[l]--
	}
	return ""
}

// archivedThisRun: line is in full in an archive/ file the tidy wrote since base.
func (e *Engine) archivedThisRun(projectID, threadID, base, line string) bool {
	if !ValidSHA(base) || !validChatID(threadID) {
		return false
	}
	out, err := git(e.memoryDir(projectID), "log", "--format=", "--name-only", "--fixed-strings",
		"--author=<agent-"+threadID+"@switchboard.local>", base+"..HEAD", "--", "archive")
	want := normNote(line)
	if err != nil || want == "" {
		return false
	}
	for _, f := range strings.Fields(out) {
		if b, err := os.ReadFile(filepath.Join(e.memoryDir(projectID), f)); strings.HasPrefix(f, archiveDir) && err == nil && strings.Contains(normNote(string(b)), want) {
			return true
		}
	}
	return false
}

// movedToNotes: line is in full in a note the tidy wrote this run (since base), and next
// points to that note.
func (e *Engine) movedToNotes(projectID, threadID, base string) func(line, next string) bool {
	return func(line, next string) bool {
		if !ValidSHA(base) || !validChatID(threadID) {
			return false
		}
		out, err := git(e.memoryDir(projectID), "log", "--format=", "--name-only", "--fixed-strings",
			"--author=<agent-"+threadID+"@switchboard.local>", base+"..HEAD", "--", "notes")
		if err != nil {
			return false
		}
		want := normNote(line)
		if want == "" {
			return false
		}
		for _, f := range strings.Fields(out) {
			if !strings.HasPrefix(f, "notes/") || !strings.Contains(next, f) {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(e.memoryDir(projectID), f)); err == nil && strings.Contains(normNote(string(b)), want) {
				return true
			}
		}
		return false
	}
}
