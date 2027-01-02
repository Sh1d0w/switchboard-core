package trajectory

import (
	"regexp"
	"strings"
)

var (
	// reSecretName: an argument with such a name holds a secret, whatever it looks like.
	reSecretName = regexp.MustCompile(`(?i)^-{0,2}(?:[a-z0-9_.\-]*` + secretWord + `|authorization)$`)

	// reNamed: a secret's name and what stands between it and its value: JSON, YAML, an
	// environment line, code ("const token: string =", ":=", "=>", "=="). Group 2 is that sign.
	reNamed = regexp.MustCompile("(?i)(" + secretWord + "|\\bauthorization)[\"'`]?\\]?\\s*(:\\s*[a-z_][\\w.<>\\[\\]?| ]*=|=>|:=|[!=]==?|[:=])\\s*")
	// a flag, and its value as the next word or the next item of a list
	reNamedFlag = regexp.MustCompile(`(?i)--[a-z0-9_-]*` + secretWord + `(?:["']\s*,\s*|\s+)`)
	reNamedIs   = regexp.MustCompile(`(?i)\b` + secretWord + `\s+is\s+`)
	// {"name": "API_KEY", "value": …}, as environment variables and headers are given, either way round
	reNameValue   = regexp.MustCompile(`(?i)\b(?:name|key)["']?\s*[:=]\s*["']?[\w.\-]*(?:` + secretWord + `|authorization)["']?[\s,]+["']?value["']?\s*[:=]\s*`)
	reValue       = regexp.MustCompile(`(?i)\bvalue["']?\s*[:=]\s*`)
	reNameFollows = regexp.MustCompile(`(?i)^["']?[\s,]+["']?(?:name|key)["']?\s*[:=]\s*["']?[\w.\-]*(?:` + secretWord + `|authorization)(?:["'\s,}]|$)`)

	reScheme = regexp.MustCompile(`^[A-Za-z][\w\-]*\s+`)
)

// namedSecrets calls found with the values that stand after a secret's name in s.
func namedSecrets(s string, found func(from, to int)) {
	for at := 0; ; {
		m := reNamed.FindStringSubmatchIndex(s[at:])
		if m == nil {
			break
		}
		name, sign, from := strings.ToLower(s[at+m[2]:at+m[3]]), s[at+m[4]:at+m[5]], at+m[1]
		start := at + m[4]
		at = from
		switch {
		case from == len(s):
		case isQuote(s[from]):
			if name == "authorization" { // (its scheme stays)
				at = quoted(s, from, func(a, b int) { found(a+len(reScheme.FindString(s[a:b])), b) })
			} else {
				at = quoted(s, from, found)
			}
		case name == "authorization": // (unquoted: reAuth and reBearer, which know the schemes)
		case sign == ":" || sign == "=":
			at = plain(s, from, found)
		case s[from] == '\\': // (an escaped quote: another view has it)
		case sign[0] == ':' && sign != ":=": // ("token: abc=": no type, a value)
			from = start + 1
			from += len(s[from:]) - len(strings.TrimLeft(s[from:], " \t\r\n"))
			at = plain(s, from, found)
		}
	}
	for _, re := range []*regexp.Regexp{reNamedFlag, reNamedIs, reNameValue} {
		for _, m := range re.FindAllStringIndex(s, -1) {
			switch from := m[1]; {
			case from == len(s):
			case isQuote(s[from]):
				quoted(s, from, found)
			case re != reNamedIs: // (reProse)
				plain(s, from, found)
			}
		}
	}
	for _, m := range reValue.FindAllStringIndex(s, -1) {
		from, to := 0, 0
		read := plain
		if m[1] < len(s) && isQuote(s[m[1]]) {
			read = quoted
		}
		read(s, m[1], func(a, b int) { from, to = a, b })
		if to > 0 && reNameFollows.MatchString(s[to:]) {
			found(from, to)
		}
	}
}

func isQuote(c byte) bool { return c == '"' || c == '\'' || c == '`' }

// quoted finds the value in the quotes that open at i, up to the line's end when they don't
// close, and answers where it ends.
func quoted(s string, i int, found func(from, to int)) int {
	to := closing(s, i)
	if v := s[i+1 : to]; (v == `"` || v == `'`) && to+1 < len(s) { // ("'"$TOKEN"'": a shell's quotes in others)
		if n := strings.IndexAny(s[to+1:], "\"'\n"); n > 0 {
			to += 1 + n
		}
	}
	found(i+1, to)
	return to
}

func closing(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch {
		case s[j] == '\\' && j+1 < len(s) && s[j+1] != '\n':
			j++
		case s[j] == s[i] || s[j] == '\n' && s[i] != '`':
			return j
		}
	}
	return len(s)
}

// plain finds the value without quotes that starts at i, or the values of the list or object
// that does, and answers where it ends.
func plain(s string, i int, found func(from, to int)) int {
	if i < len(s) && (s[i] == '[' || s[i] == '{') {
		return group(s, i, found)
	}
	if i < len(s) {
		if _, n := unescapeAt(s[i:]); n > 1 { // (an escaped space or quote: another view has the value)
			return i
		}
	}
	to := len(s)
	if n := strings.IndexAny(s[i:], " \t\r\n\"'`"); n >= 0 {
		to = i + n
	}
	to = i + len(strings.TrimRight(s[i:to], `\,;)}]`))
	switch strings.ToLower(s[i:to]) {
	case "", "null", "nil", "none", "undefined", "true", "false":
	default:
		found(i, to)
	}
	return to
}

// group finds every string and number in the list or object that opens at i, its keys left out.
func group(s string, i int, found func(from, to int)) int {
	depth := 0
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
			to := closing(s, i)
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
