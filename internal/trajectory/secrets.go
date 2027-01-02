package trajectory

import (
	"regexp"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/escaped"
)

var (
	// reSecretName: an argument with such a name holds a secret, whatever it looks like.
	reSecretName = regexp.MustCompile(`(?i)^-{0,2}(?:[a-z0-9_.\-]*` + secretWord + `|authorization)$`)

	// reNamed: a secret's name and what stands between it and its value: JSON, YAML, an
	// environment line, code ("const token: string =", ":=", "=>", "=="). Group 2 is that sign.
	reNamed = regexp.MustCompile("(?i)(" + secretWord + "|\\bauthorization)(?:[\"'`]|\\*\\*)?\\]?(?:\\[\\]|\\s+(?:string|\\[\\]byte))?\\s*" +
		"(\\??:\\s*&?[a-z_][\\w.<>\\[\\]?| ]*=|=>|:=|[!=]==?|[:=])\\s*(?:\\*\\*\\s*)?")
	// what may stand before a value's quote in code: b"", f"", $'', []byte(""), (""), and a form's space: +""
	reWrapper = regexp.MustCompile(`^(?:(?i:[bfru]{1,2})|[@$+]|\[\]byte\(|\()["'` + "`" + `]`)
	// a flag, and its value as the next word or the next item of a list
	reNamedFlag = regexp.MustCompile(`(?i)--[a-z0-9_-]*` + secretWord + `(?:["']\s*,\s*|["']?\s*\n\s*-\s+|\s+)`)
	reBlockMark = regexp.MustCompile(`^[|>][-+0-9]*\\+n`)
	// a YAML value on the lines after its name
	reBlock   = regexp.MustCompile(`(?i)` + secretWord + `["']?:[ \t]+[|>][-+0-9]*[ \t]*(?:#[^\n]*)?\r?\n`)
	reNamedIs = regexp.MustCompile(`(?i)\b` + secretWord + `\s+is\s+`)
	// {"name": "API_KEY", "value": …}, as environment variables and headers are given
	reNameAs = regexp.MustCompile(`(?i)\b(?:name|key)["']?\s*[:=]\s*["']?[\w.\-]*(?:` + secretWord + `|authorization)(?:["'\s,}]|$)`)
	reValue  = regexp.MustCompile(`(?i)\bvalue["']?\s*[:=]\s*`)
	reName   = regexp.MustCompile(`(?i)\bname["']?\s*[:=]`)

	reCookies = regexp.MustCompile(`^[^\s=;,"'\\]+=[^\s;"'\\]*(?:;\s*[^\s=;"'\\]+(?:=[^;"'\\\r\n]*)?)*`)
	reScheme  = regexp.MustCompile(`^[A-Za-z][\w\-]*\s+`)
	// '{"token":"' + token + '"}': code between a value's quotes, not a value
	reJoined = regexp.MustCompile("^[\"'`]\\s*[+.]")
)

// nameWindow is how far from {"name": "API_KEY" its value is looked for.
const nameWindow = 300

// namedSecrets calls found with the values that stand after a secret's name in the view.
func namedSecrets(v escaped.View, found func(from, to int)) {
	s := v.S
	quotes := quoteCount{v: v}
	for at := 0; ; {
		m := reNamed.FindStringSubmatchIndex(s[at:])
		if m == nil {
			break
		}
		name, sign, from := strings.ToLower(s[at+m[2]:at+m[3]]), s[at+m[4]:at+m[5]], at+m[1]
		start := at + m[4]
		if w := reWrapper.FindString(s[from:]); w != "" {
			from += len(w) - 1
		}
		at = from
		switch {
		case from == len(s):
		case isQuote(s[from]):
			if !quotes.opens(from) {
				continue
			}
			at = quoted(v, from, func(a, b int) {
				if name == "authorization" { // (its scheme stays)
					a += len(reScheme.FindString(s[a:b]))
				}
				found(a, b)
			})
		case name == "authorization": // (unquoted: reAuth and reBearer, which know the schemes)
		case name == "cookie" && sign[0] == ':' && reCookies.MatchString(strings.TrimLeft(s[start+1:], " ")):
			from = start + 1 + len(s[start+1:]) - len(strings.TrimLeft(s[start+1:], " "))
			at = from + len(reCookies.FindString(s[from:]))
			found(from, at)
		case sign == ":" || sign == "=":
			at = plain(v, from, found)
		case s[from] == '\\': // (an escaped quote: another view has it)
		case sign[0] == ':' && sign != ":=": // ("token: abc=": no type, a value)
			from = start + 1
			from += len(s[from:]) - len(strings.TrimLeft(s[from:], " \t\r\n"))
			at = plain(v, from, found)
		}
	}

	for _, re := range []*regexp.Regexp{reNamedFlag, reNamedIs} {
		quotes := quoteCount{v: v}
		for _, m := range re.FindAllStringIndex(s, -1) {
			switch from := m[1]; {
			case from == len(s):
			case isQuote(s[from]):
				if quotes.opens(from) {
					quoted(v, from, found)
				}
			case re == reNamedFlag && !strings.HasPrefix(s[from:], "--"): // (after "is": reProse)
				word(s, from, found)
			}
		}
	}

	for _, m := range reBlock.FindAllStringIndex(s, -1) {
		if from, to := block(s, m[0], m[1]); from < to {
			found(from, to)
		}
	}

	done := 0 // (what's read already: nested ones aren't read again)
	for _, m := range reNameAs.FindAllStringIndex(s, -1) {
		after := s[m[1]-1 : min(len(s), m[1]+nameWindow)]
		if n := strings.IndexByte(after, '}'); n >= 0 {
			after = after[:n]
		}
		if n := reName.FindStringIndex(after); n != nil {
			after = after[:n[0]]
		}
		from := -1
		if n := reValue.FindStringIndex(after); n != nil {
			from = m[1] - 1 + n[1]
		} else {
			first := max(0, m[0]-nameWindow)
			if open := strings.LastIndexByte(s[first:m[0]], '{'); open >= 0 {
				if n := reValue.FindStringIndex(s[first+open : m[0]]); n != nil {
					from = first + open + n[1]
				}
			}
		}
		if from < done || from >= len(s) {
			continue
		}
		if isQuote(s[from]) {
			done = quoted(v, from, found)
		} else {
			done = plain(v, from, found)
		}
	}
}

// block is where the lines at i are that are indented deeper than the one key is in.
func block(s string, key, i int) (from, to int) {
	indent := func(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }
	outer := indent(s[strings.LastIndexByte(s[:key], '\n')+1:])
	from, to = -1, -1
	for i < len(s) {
		line, _, _ := strings.Cut(s[i:], "\n")
		if n := indent(line); strings.TrimSpace(line) != "" {
			if n <= outer {
				break
			}
			if from < 0 {
				from = i + n
			}
			to = i + len(strings.TrimRight(line, "\r"))
		}
		i += len(line) + 1
	}
	return from, to
}

func isQuote(c byte) bool { return c == '"' || c == '\'' || c == '`' }

// quoteCount counts the quotes before a place in its line, to tell one that opens from one that
// closes: "the `token:` field", "{\"token\":" + quote(t).
type quoteCount struct {
	v     escaped.View
	at    int
	count map[[2]int]int // the quote and its width
}

// opens answers for the quote at i; ask in order.
func (q *quoteCount) opens(i int) bool {
	if q.count == nil {
		q.count = map[[2]int]int{}
	}
	s := q.v.S
	for ; q.at < i; q.at++ {
		switch c := s[q.at]; {
		case c == '\\' && q.at+1 < i && s[q.at+1] != '\n':
			q.at++
		case c == '\n':
			w := q.v.Width(q.at)
			for k := range q.count {
				if k[1] >= w {
					delete(q.count, k)
				}
			}
		case c == '\'' && q.at > 0 && isLetter(s[q.at-1]) && isLetter(s[q.at+1]): // (don't)
		case isQuote(c):
			q.count[[2]int{int(c), q.v.Width(q.at)}]++
		}
	}
	return q.count[[2]int{int(s[i]), q.v.Width(i)}]%2 == 0
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// quoted finds the value in the quotes that open at i, up to the line's end when they don't
// close, and answers where it ends.
func quoted(v escaped.View, i int, found func(from, to int)) int {
	s, to := v.S, closing(v, i)
	if x := s[i+1 : to]; (x == `"` || x == `'`) && to+1 < len(s) { // ("'"$TOKEN"'": a shell's quotes in others)
		if n := strings.IndexAny(s[to+1:], "\"'\n"); n > 0 {
			to += 1 + n
		}
	} else if reJoined.MatchString(x) {
		return to
	}
	found(i+1, to)
	return to
}

// closing is where the quote at i closes, or its line ends.
func closing(v escaped.View, i int) int {
	s, w := v.S, v.Width(i)
	for j := i + 1; j < len(s); j++ {
		switch {
		case s[j] == '\\' && j+1 < len(s) && s[j+1] != '\n':
			j++
		case s[j] == s[i] && v.Width(j) == w || s[j] == '\n' && v.Width(j) <= w:
			return j
		}
	}
	return len(s)
}

// plain finds the value without quotes that starts at i, or the values of the list or object
// that does, and answers where it ends.
func plain(v escaped.View, i int, found func(from, to int)) int {
	if i < len(v.S) && (v.S[i] == '[' || v.S[i] == '{') {
		return group(v, i, found)
	}
	return word(v.S, i, found)
}

func word(s string, i int, found func(from, to int)) int {
	if i < len(s) {
		if _, n := escaped.At(s[i:]); n > 1 || reBlockMark.MatchString(s[i:]) { // (an escaped space, quote or line: another view has the value)
			return i
		}
	}
	to := len(s)
	if n := strings.IndexAny(s[i:], " \t\r\n\"'`"); n >= 0 {
		to = i + n
	}
	to = i + len(strings.TrimRight(s[i:to], `\,;)}]`))
	switch strings.ToLower(s[i:to]) {
	case "", "|", "|-", "|+", ">", ">-", ">+", "null", "nil", "none", "undefined", "true", "false":
	default:
		found(i, to)
	}
	return to
}

// group finds every string and number in the list or object that opens at i, its keys left out.
func group(v escaped.View, i int, found func(from, to int)) int {
	s, depth := v.S, 0
	isKey := func(after int) bool {
		return after < len(s) && strings.HasPrefix(strings.TrimLeft(s[after:min(len(s), after+20)], " \t\r\n"), ":")
	}
	for i < len(s) {
		switch c := s[i]; {
		case c == '[' || c == '{':
			depth++
			i++
		case c == ']' || c == '}':
			if depth--; depth == 0 {
				return i + 1
			}
			i++
		case isQuote(c):
			to := closing(v, i)
			if !isKey(to + 1) {
				found(i+1, to)
			}
			i = min(to+1, len(s))
		case c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			to := i
			for to < len(s) && !strings.ContainsRune(" \t\r\n\"'`,:[]{}", rune(s[to])) {
				to++
			}
			if word := s[i:to]; !isKey(to) && strings.ContainsAny(word, "0123456789") {
				found(i, to)
			}
			i = max(to, i+1)
		default:
			i++
		}
	}
	return i
}
