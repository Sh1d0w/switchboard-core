package core

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// What a rewrite of a note loses. A line may go when a copy of it stays, when a line or
// paragraph of the new text still says all of it, word for word and in order with little put
// between (an amended or rewrapped line), or when it's archived. Stricter than similarEntries,
// which lets a line lose some of its words: a note holds the detail. It reads words, not
// meaning: "Not true any more." in a sentence of its own passes, and so does moving a line.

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
	fence, code, open := "", false, -1 // open: where the current block starts in out
	closeBlock := func() {
		if open < 0 {
			return
		}
		var parts []string
		for _, l := range out[open:] {
			parts = append(parts, l.text)
		}
		block := strings.Join(parts, " ")
		for i := open; i < len(out); i++ {
			out[i].block = block
		}
		open = -1
	}
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		fence, code = fenceStep(fence, t)
		level := headingLevel(t)
		if code || t == "" || level > 0 {
			closeBlock()
			if !code && level > 0 {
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
	var words [][]noteWord // of each line and paragraph of next, with its latest date and headings
	var dates, under []string
	stays, staysHere := map[string]bool{}, map[noteLine]bool{}
	for i, l := range now {
		stays[l.text], staysHere[noteLine{text: l.text, under: l.under}] = true, true
		words, dates, under = append(words, noteWords(l.text)), append(dates, lastDate(l.text)), append(under, l.under)
		if l.block != l.text && (i == 0 || now[i-1].block != l.block) {
			words, dates, under = append(words, noteWords(l.block)), append(dates, lastDate(l.block)), append(under, l.under)
		}
	}
	known := map[noteLine]bool{} // (a paragraph is asked for once, not for each of its lines)
	held := func(text, here string) bool {
		k := noteLine{text: text, under: here}
		if h, ok := known[k]; ok {
			return h
		}
		known[k] = false
		want, stamp := noteWords(text), lastDate(dateStamp.FindString(text))
		for i, w := range words {
			if (len(want) >= shortNote || under[i] == here) && dates[i] >= stamp && saysAll(w, want) {
				known[k] = true
				break
			}
		}
		return known[k]
	}
	var lost []string
	for _, l := range noteLines(cur) {
		if archived[l.text] || staysHere[noteLine{text: l.text, under: l.under}] || slicesContains(lost, l.text) {
			continue
		}
		if n := len(noteWords(l.text)); n == 0 || stays[l.text] && n >= shortNote { // (0: a divider)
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
	raw, key string
	turns    bool // it can turn the line around: a negation, "formerly", "instead"
	ends     bool // it ends a sentence, or a part of one that stands alone (.;!?)
}

// words that, like a negation, say the rest of the line doesn't hold (any more)
var reversals = map[string]bool{"cannot": true, "instead": true, "formerly": true, "previously": true, "was": true, "were": true,
	"wrong": true, "obsolete": true, "outdated": true, "hardly": true, "neither": true, "none": true, "nothing": true}

var (
	dateStamp = regexp.MustCompile(`\(\d{4}-\d{2}-\d{2}\)\.?$`) // at a line's end: when it was written
	anyDate   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	issueList = regexp.MustCompile(`^#\d+(/#\d+)*$`)
	plainMark = strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`)
)

// lastDate is the latest date in a text, or "".
func lastDate(s string) string {
	last := ""
	for _, d := range anyDate.FindAllString(s, -1) {
		last = max(last, d)
	}
	return last
}

// noteWords are a line's words but for articles, without its list marker (a checkbox stays),
// emphasis, outer punctuation and the date it's stamped with. A date elsewhere is part of what
// it says.
func noteWords(line string) []noteWord {
	marker := listMarker.FindString(line)
	s := plainMark.Replace(dateStamp.ReplaceAllString(line[len(marker):], ""))
	if strings.HasPrefix(s, "|") {
		s = strings.ReplaceAll(s, "|", " ") // (a table's row)
	}
	var out []noteWord
	if i := strings.IndexByte(marker, '['); i >= 0 {
		out = append(out, noteWord{raw: strings.ToLower(marker[i : i+3])})
	}
	for i, part := range strings.Split(s, "`") {
		for _, f := range strings.Fields(part) {
			if i%2 == 1 {
				out = append(out, noteWord{raw: f})
				continue
			}
			w := strings.TrimLeft(trimEmphasis(f), "\"'([{")
			w = trimEmphasis(strings.TrimRight(w, "\"')]}.,;:!?"))
			ends := strings.ContainsAny(f[strings.LastIndex(f, w)+len(w):], ".;!?")
			if strings.Trim(w, "*_-–—") == "" {
				if n := len(out); n > 0 && ends {
					out[n-1].ends = true
				}
				continue
			}
			low := strings.ToLower(w)
			if low == "a" || low == "an" || low == "the" {
				continue
			}
			nw := noteWord{raw: w, ends: ends, turns: negations[low] || reversals[low] || strings.HasSuffix(low, "n't")}
			if w[1:] == low[min(1, len(low)):] && strings.IndexFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && r != '\'' }) < 0 {
				nw.key = low
			}
			out = append(out, nw)
		}
	}
	return out
}

// trimEmphasis takes **, __, * and _ off a word: as a pair, or a double one next to a letter
// (emphasis over several words).
func trimEmphasis(w string) string {
	for _, m := range []string{"**", "__", "*", "_"} {
		if len(w) > 2*len(m) && strings.HasPrefix(w, m) && strings.HasSuffix(w, m) {
			w = w[len(m) : len(w)-len(m)]
		}
	}
	for _, m := range []string{"**", "__"} {
		if r, _ := utf8.DecodeRuneInString(strings.TrimPrefix(w, m)); unicode.IsLetter(r) || unicode.IsDigit(r) {
			w = strings.TrimPrefix(w, m)
		}
		if r, _ := utf8.DecodeLastRuneInString(strings.TrimSuffix(w, m)); unicode.IsLetter(r) || unicode.IsDigit(r) {
			w = strings.TrimSuffix(w, m)
		}
	}
	return w
}

// keeps: w says what o does: the same word, or a list of issue numbers (#1/#2) with more.
func (w noteWord) keeps(o noteWord) bool {
	if w.raw == o.raw || w.key != "" && w.key == o.key {
		return true
	}
	return issueList.MatchString(o.raw) && issueList.MatchString(w.raw) && strings.HasPrefix(w.raw, o.raw+"/")
}

// saysAll: text holds all of want's words in order, at most maxNoteInsert others between two
// of them and none a number, and the sentences there have no more words that turn them around.
func saysAll(text, want []noteWord) bool {
	if len(want) == 0 {
		return true
	}
	turns := func(ws []noteWord) (n int) {
		for _, w := range ws {
			if w.turns {
				n++
			}
		}
		return n
	}
	need := turns(want)
	for start := range text {
		if start > 0 && len(want) < shortNote {
			return false
		}
		if !text[start].keeps(want[0]) {
			continue
		}
		at, end := 1, start
		for i := start + 1; i < len(text) && at < len(want) && i-end <= maxNoteInsert+1; i++ {
			if text[i].keeps(want[at]) {
				at, end = at+1, i
			} else if strings.ContainsAny(text[i].raw, "0123456789") {
				break
			}
		}
		if at < len(want) {
			continue
		}
		from, to := start, end
		for from > 0 && !text[from-1].ends {
			from--
		}
		for to < len(text)-1 && !text[to].ends {
			to++
		}
		if turns(text[from:to+1]) == need {
			return true
		}
	}
	return false
}
