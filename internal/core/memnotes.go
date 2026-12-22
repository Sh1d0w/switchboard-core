package core

import (
	"regexp"
	"strings"
	"unicode"
)

// What a rewrite of a note loses. A line may go when a copy of it stays, when a line or
// paragraph of the new text still says all of it, word for word and in order with little put
// between (an amended or rewrapped line), or when it's archived. Stricter than similarEntries,
// which lets a line lose some of its words: a note holds the detail.

const (
	maxLostShown  = 10 // lines a refusal names
	maxNoteInsert = 3  // words an amended line may gain between two of the old ones
	shortNote     = 3  // a line of fewer words means something only at its place
)

// noteLine is a line of a note: the paragraph or list item it's part of (wrapped lines
// joined), and the headings it's under.
type noteLine struct{ text, block, under string }

func noteLines(text string) []noteLine {
	var out []noteLine
	var heads [7]string
	fenced, open := false, -1 // open: where the current block starts in out
	closeBlock := func() {
		if open < 0 {
			return
		}
		var parts []string
		for _, l := range out[open:] {
			parts = append(parts, l.text)
		}
		for i := open; i < len(out); i++ {
			out[i].block = strings.Join(parts, " ")
		}
		open = -1
	}
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		fence := strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")
		level := headingLevel(t)
		if fence || fenced || t == "" || level > 0 {
			closeBlock()
			if fence {
				fenced = !fenced
			} else if !fenced && level > 0 {
				heads[level] = t
				clear(heads[level+1:])
			}
			continue
		}
		if listMarker.MatchString(t) || strings.HasPrefix(t, "|") {
			closeBlock()
		}
		if open < 0 {
			open = len(out)
		}
		out = append(out, noteLine{text: t, under: strings.Join(heads[:], "\n")})
	}
	closeBlock()
	return out
}

// lostNoteLines are cur's lines that neither next nor the archive holds.
func lostNoteLines(cur, next string, archived map[string]bool) []string {
	now := noteLines(next)
	words := make([][]noteWord, 0, 2*len(now))
	under := make([]string, 0, 2*len(now))
	stays, staysHere := map[string]bool{}, map[noteLine]bool{}
	for i, l := range now {
		stays[l.text], staysHere[noteLine{text: l.text, under: l.under}] = true, true
		words, under = append(words, noteWords(l.text)), append(under, l.under)
		if l.block != l.text && (i == 0 || now[i-1].block != l.block) {
			words, under = append(words, noteWords(l.block)), append(under, l.under)
		}
	}
	held := func(text, here string) bool {
		want := noteWords(text)
		for i, w := range words {
			if (len(want) >= shortNote || under[i] == here) && saysAll(w, want) {
				return true
			}
		}
		return false
	}
	var lost []string
	for _, l := range noteLines(cur) {
		if archived[l.text] || staysHere[noteLine{text: l.text, under: l.under}] || slicesContains(lost, l.text) {
			continue
		}
		if stays[l.text] && len(noteWords(l.text)) >= shortNote {
			continue
		}
		if held(l.text, l.under) || (l.block != l.text && held(l.block, l.under)) {
			continue
		}
		lost = append(lost, l.text)
	}
	return lost
}

// noteWord is a word of a note's line: as written, and as it's compared (key; "" for code,
// names and numbers, compared as written).
type noteWord struct {
	raw, key   string
	neg        bool
	ends, stop bool // it ends a clause (.;:!? or a dash), or a part of one (a comma)
}

var dateStamp = regexp.MustCompile(`\(\d{4}-\d{2}-\d{2}\)`)

// noteWords are a line's words but for articles, without its list marker, emphasis, outer
// punctuation and "(date)" stamps. A date in the text is part of what it says.
func noteWords(line string) []noteWord {
	s := dateStamp.ReplaceAllString(listMarker.ReplaceAllString(line, ""), "")
	s = strings.NewReplacer("**", "", "__", "", "’", "'").Replace(s)
	var out []noteWord
	for i, part := range strings.Split(s, "`") {
		for _, f := range strings.Fields(part) {
			if i%2 == 1 {
				out = append(out, noteWord{raw: f})
				continue
			}
			w := strings.TrimLeft(f, "*\"'([{")
			w = strings.TrimRight(w, "*\"')]}.,;:!?")
			tail := f[strings.LastIndex(f, w)+len(w):]
			ends := strings.ContainsAny(tail, ".;:!?")
			switch w {
			case "", "-", "–", "—":
				if n := len(out); n > 0 {
					out[n-1].ends = out[n-1].ends || ends || w != ""
					out[n-1].stop = out[n-1].stop || strings.Contains(tail, ",")
				}
				continue
			}
			low := strings.ToLower(w)
			if low == "a" || low == "an" || low == "the" {
				continue
			}
			nw := noteWord{raw: w, ends: ends, stop: strings.Contains(tail, ","),
				neg: negations[low] || low == "cannot" || strings.HasSuffix(low, "n't")}
			if strings.IndexFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && r != '\'' }) < 0 {
				nw.key = stem(low)
			}
			out = append(out, nw)
		}
	}
	return out
}

func (w noteWord) same(o noteWord) bool { return w.raw == o.raw || w.key != "" && w.key == o.key }

// saysAll: text holds all of want's words in order, at most maxNoteInsert others between two
// of them, and its clauses there are negated as want is.
func saysAll(text, want []noteWord) bool {
	if len(want) == 0 {
		return true
	}
	negs := 0
	for _, w := range want {
		if w.neg {
			negs++
		}
	}
	for start := range text {
		if start > 0 && len(want) < shortNote {
			return false
		}
		if !text[start].same(want[0]) {
			continue
		}
		at, end, gap := 1, start, 0
		for i := start + 1; i < len(text) && at < len(want) && gap <= maxNoteInsert; i++ {
			if text[i].same(want[at]) {
				at, end, gap = at+1, i, 0
			} else {
				gap++
			}
		}
		if at < len(want) {
			continue
		}
		from, to := start, end
		for from > 0 && !text[from-1].ends {
			from--
		}
		for to < len(text)-1 && !text[to].ends && !text[to].stop {
			to++
		}
		n := 0
		for _, w := range text[from : to+1] {
			if w.neg {
				n++
			}
		}
		if n == negs {
			return true
		}
	}
	return false
}
