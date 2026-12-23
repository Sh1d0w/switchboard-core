package core

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// How the rule guard reads memory files. Agents read them as text, so whatever looks like
// a "Rules" heading counts as one, however it is spelled: ATX headings with closing #s, a tab
// after the #s or any indent; setext headings (a line of = or - under the text); any case,
// and emphasis or punctuation around the word. Every h1 or h2 whose text starts with "rules"
// is a Rules section, all of them guarded (chunking for search keeps its own, plainer
// reading: headingLevel).

// guardLine is one line of a memory file as the guard reads it.
type guardLine struct {
	text  string // trimmed
	level int    // a heading's level (1-6); -1: part of a heading (a setext underline, or text above its last line)
	title string // a heading's text, normalised (normTitle)
	fence bool   // a code fence line, or inside a fenced block
}

var setextRe = lazyRegexp(`^(=+|-+)[ \t]*$`)

// listStart: a line that starts a list item (a setext underline under it is no heading).
var listStart = lazyRegexp(`^([-*+]|[0-9]{1,9}[.)])([ \t]|$)`)

// fenceStep follows code fences line by line: open is the fence a trimmed line t is in ("":
// none); it returns the fence after t, and whether t is code or a fence itself. A line that
// starts with inline code (```x``` ...) is text, and only the same marks close a fence.
func fenceStep(open, t string) (string, bool) {
	for _, m := range []string{"`", "~"} {
		rest := strings.TrimLeft(t, m)
		run := t[:len(t)-len(rest)]
		switch {
		case len(run) < 3:
		case open == "" && (m == "~" || !strings.Contains(rest, m)):
			return run, true
		case open != "" && strings.HasPrefix(run, open) && strings.TrimSpace(rest) == "":
			return "", true
		}
	}
	return open, open != ""
}

func guardLines(text string) []guardLine {
	raw := strings.Split(text, "\n")
	out := make([]guardLine, len(raw))
	fence := ""
	for i, l := range raw {
		t := strings.TrimSpace(l)
		out[i].text = t
		if fence, out[i].fence = fenceStep(fence, t); out[i].fence {
			continue
		}
		if lvl, title, ok := atxHeading(t); ok {
			out[i].level, out[i].title = lvl, normTitle(title)
		}
	}
	// setext: a paragraph (lines that are no heading, list item, fence or blank) and a line
	// of = (h1) or - (h2) right under it
	para := func(i int) bool {
		g := out[i]
		return g.text != "" && !g.fence && g.level == 0 && !listStart.MatchString(g.text)
	}
	for i := 1; i < len(out); i++ {
		if out[i].fence || out[i].level != 0 || !setextRe.MatchString(out[i].text) || !para(i-1) {
			continue
		}
		start := i - 1
		for start > 0 && para(start-1) && !setextRe.MatchString(out[start-1].text) {
			start--
		}
		var words []string
		for j := start; j < i; j++ {
			words = append(words, out[j].text)
			out[j].level = -1
		}
		lvl := 2
		if out[i].text[0] == '=' {
			lvl = 1
		}
		out[i-1].level, out[i-1].title = lvl, normTitle(strings.Join(words, " "))
		out[i].level = -1
	}
	return out
}

// atxHeading reads "#… text #…" (the line trimmed): its level and text.
func atxHeading(t string) (int, string, bool) {
	n := 0
	for n < len(t) && t[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || (n < len(t) && t[n] != ' ' && t[n] != '\t') {
		return 0, "", false
	}
	title := strings.TrimRight(t[n:], " \t")
	if s := strings.TrimRight(title, "#"); s == "" || strings.HasSuffix(s, " ") || strings.HasSuffix(s, "\t") {
		title = s // (closing #s)
	}
	return n, strings.TrimSpace(title), true
}

// normTitle is heading text as the guard compares it: lower case, without emphasis, code
// marks or links' brackets, from its first letter or digit, spaces collapsed.
func normTitle(s string) string {
	s = strings.ToLower(s)
	s = strings.Map(func(r rune) rune {
		switch r {
		case '*', '_', '`', '~', '[', ']':
			return -1
		}
		return r
	}, s)
	s = strings.TrimLeftFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	return strings.Join(strings.Fields(s), " ")
}

// rulesTitle: a heading that reads as the user's rules.
func rulesTitle(title string) bool { return strings.HasPrefix(title, "rules") }

// newRulesHeadings is the first heading (any level) in next whose text starts with "rules"
// and that cur doesn't have: outside the user's turn nobody adds one ("" if none).
func newRulesHeadings(cur, next string) string {
	have := map[string]int{}
	for _, g := range guardLines(cur) {
		if g.level > 0 && rulesTitle(g.title) {
			have[fmt.Sprint(g.level, g.title)]++
		}
	}
	for _, g := range guardLines(next) {
		if g.level > 0 && rulesTitle(g.title) {
			k := fmt.Sprint(g.level, g.title)
			if have[k] == 0 {
				return g.text
			}
			have[k]--
		}
	}
	return ""
}

// oddRune: a character no agent writes into memory: control characters (but a tab, and the
// carriage return of a CRLF line end), Unicode line and paragraph separators, and invisible
// format characters (zero-width spaces, direction overrides). Each can make a line read as
// two, or a word as another.
// Text that isn't valid UTF-8 is odd too.
func oddRune(line string) (rune, bool) {
	if !utf8.ValidString(line) {
		return utf8.RuneError, true
	}
	for i, r := range line {
		switch {
		case r == '\t':
		case r == '\r' && i == len(line)-1: // (CRLF: the file is split at \n)
		case unicode.IsControl(r), r == ' ', r == ' ', unicode.Is(unicode.Cf, r):
			return r, true
		}
	}
	return 0, false
}

// checkOddCharacters refuses a write that adds a line with an odd character (oddRune).
func checkOddCharacters(rel, cur, next string) error {
	have := map[string]int{}
	for _, l := range strings.Split(cur, "\n") {
		have[l]++
	}
	for _, l := range strings.Split(next, "\n") {
		if have[l] > 0 {
			have[l]--
			continue
		}
		if r, bad := oddRune(l); bad {
			return fmt.Errorf("Not saved: a line for %s has the character %U, which memory doesn't hold (control characters, "+
				"line or paragraph separators, invisible formatting). Write it as plain text", memRel(rel), r)
		}
	}
	return nil
}

var noteRef = lazyRegexp("notes/[^\\s()\\[\\]<>\"'`,;|]+")

// ruleNotes are the notes RULES.md's rules point to (paths cleaned, ".md" added where a rule
// leaves it out).
func ruleNotes(rulesText string) []string {
	var out []string
	for _, r := range fileRules(rulesText) {
		for _, m := range noteRef.FindAllString(r, -1) {
			m, _, _ = strings.Cut(m, "#") // (a link to a heading in it)
			m, _, _ = strings.Cut(m, "?")
			if u, err := url.PathUnescape(m); err == nil {
				m = u
			}
			m = strings.TrimRight(m, ".:!?*_~")
			if !strings.HasSuffix(m, ".md") {
				m += ".md"
			}
			if p := memRel(m); !slicesContains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// checkRuleNote: a note one of the user's rules points to is part of that rule, so outside
// the user's turn (and always for a tidy) it only grows: what it holds stays, byte for byte,
// at its start.
func checkRuleNote(rulesText, rel, cur, next string) error {
	if !slicesContains(ruleNotes(rulesText), memRel(rel)) || strings.HasPrefix(next, cur) {
		return nil
	}
	return fmt.Errorf("Not saved: %s is a note one of the user's rules points to, so it's part of that rule: you may only add "+
		"to its end (memory_edit with `old` left out and `new` the line to add). %s", memRel(rel), agentRuleHint)
}
