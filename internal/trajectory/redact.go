package trajectory

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// What is redacted is found in each text as it is and as what it holds once unescaped, up to
// maxDepth times: a secret in JSON that is a string in other JSON is found like one in plain
// JSON, whoever wrote it. secrets.go has the names and the values after them.
const maxDepth = 5

const secretWord = `(?:password|passwd|passphrase|pwd|secret|token|session|cookie|(?:api|access|private|secret|signing|encryption)[_-]?key)`

var (
	rePrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|.*)`)
	reBearer     = regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._\-+/=]{8,})`)
	reAuth       = regexp.MustCompile(`(?i)\bauthorization["']?\s*[:=]\s*["']?(?:basic|token|bot|digest)\s+([^\s"'\\,;<]{4,})`)
	reURLPass    = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9+.\-]*://[^\s/:@]*:([^\s]+)@`)
	reProse      = regexp.MustCompile(`(?i)\b(?:password|passwd|passphrase|secret|token|api[_-]?key)\s+is\s+([^\s"'\\,;<]{4,})`)
	reTag        = regexp.MustCompile(`(?i)<[a-z0-9_.:\-]*` + secretWord + `(?:\s[^<>]*)?>([^<>]+)</`)
	reKeyShapes  = regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_\-]{8,}|sk-[A-Za-z0-9_\-]{8,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_\-]{8,}|(?:AKIA|ASIA)[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{8,}|AIza[A-Za-z0-9_\-]{20,}|hf_[A-Za-z0-9]{30,}|npm_[A-Za-z0-9]{36,}|SBO-[0-9A-HJ-KM-NP-TV-Z]{4}(?:-[0-9A-HJ-KM-NP-TV-Z]{4}){3}|(?:sbd_|sbm_)[0-9a-f]{64}|(?i:sbvk1-)[A-Z2-7]{5}(?:-[A-Z2-7]{5}){10}|eyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,})\b`)
	// more shapes, which aren't redacted: a row that has one is dropped
	reGateOnly = regexp.MustCompile(`\b(?:SG\.[A-Za-z0-9_\-]{16,}\.[A-Za-z0-9_\-]{16,}|ya29\.[A-Za-z0-9_\-]{20,}|dop_v1_[0-9a-f]{32,}|pypi-[A-Za-z0-9_\-]{32,}|AGE-SECRET-KEY-1[A-Z0-9]{20,})|hooks\.slack\.com/services/[A-Za-z0-9/]{16,}|(?i:AccountKey)=[A-Za-z0-9+/]{32,}`)

	reHomePath = regexp.MustCompile(`(?i)(?:/home|/Users|/root)/[^\s"'` + "`" + `<>\\]+|[A-Za-z]:(?:\\+|/)Users(?:\\+|/)[^\s"'` + "`" + `<>]+|\$HOME(?:/[^\s"'` + "`" + `<>\\]*)?`)
	reUUID     = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	// store.NewID: a prefix plus 10 lowercase hex digits (threads: bare "t").
	reInternalID = regexp.MustCompile(`\b(?:ap|ar|ba|cn|fi|ib|mc|ms|ng|op|opp|pj|ps|pv|rc|rr|rv|sc|tm)_[0-9a-f]{10}\b|\b(?:t|cf|dev)[0-9a-f]{10}\b`)
	reHexHash    = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
	// the key that marks Switchboard's notes in a tool's result as its own
	reNoteKey = regexp.MustCompile(`switchboard-note key="([^"<>]+)`)
)

const (
	secretHere = "<SECRET>"
	pathHere   = "<PATH>"
	idHere     = "<ID>"
)

func isPlaceholder(v string) bool { return v == secretHere || v == pathHere || v == idHere }

// span is a part of a text, and the placeholder for it.
type span struct {
	from, to int
	by       string
}

// view is a text unescaped some number of times. at is where each of its bytes, and its end,
// starts in the text itself (nil: it is the text).
type view struct {
	s  string
	at []int
}

func (v view) source(i int) int {
	if v.at == nil {
		return i
	}
	return v.at[i]
}

// unescape undoes one level of a string's escapes; false when there's none.
func (v view) unescape() (view, bool) {
	if !strings.ContainsAny(v.s, `\%&`) {
		return v, false
	}
	var b strings.Builder
	at := make([]int, 0, len(v.s)+1)
	changed := false
	for i := 0; i < len(v.s); {
		out, n := unescapeAt(v.s[i:])
		changed = changed || n > 1
		for range len(out) {
			at = append(at, v.source(i))
		}
		b.WriteString(out)
		i += n
	}
	return view{b.String(), append(at, v.source(len(v.s)))}, changed
}

var entities = []struct{ entity, char string }{{"&quot;", `"`}, {"&#34;", `"`}, {"&#39;", "'"}, {"&apos;", "'"}, {"&lt;", "<"}, {"&gt;", ">"}, {"&amp;", "&"}}

// unescapeAt is what s begins with, and how many bytes it takes there: a string's escapes, HTML's
// and a URL's.
func unescapeAt(s string) (string, int) {
	if s[0] == '%' && len(s) > 2 {
		if n, err := strconv.ParseUint(s[1:3], 16, 8); err == nil {
			return string([]byte{byte(n)}), 3
		}
	}
	if s[0] == '&' {
		for _, e := range entities {
			if strings.HasPrefix(s, e.entity) {
				return e.char, len(e.entity)
			}
		}
	}
	if len(s) < 2 || s[0] != '\\' {
		return s[:1], 1
	}
	switch s[1] {
	case 'n':
		return "\n", 2
	case 'r':
		return "\r", 2
	case 't':
		return "\t", 2
	case '"', '\'', '`', '/', '\\':
		return s[1:2], 2
	case 'u':
		r, ok := hex4(s)
		if !ok {
			break
		}
		if utf16.IsSurrogate(r) {
			if low, ok := hex4(s[6:]); ok {
				if r = utf16.DecodeRune(r, low); r != utf8.RuneError {
					return string(r), 12
				}
			}
			break
		}
		return string(r), 6
	}
	return s[:1], 1
}

// hex4 reads \uXXXX.
func hex4(s string) (rune, bool) {
	if len(s) < 6 || s[0] != '\\' || s[1] != 'u' {
		return 0, false
	}
	n, err := strconv.ParseUint(s[2:6], 16, 16)
	return rune(n), err == nil
}

// views calls f with s and what it is unescaped.
func views(s string, f func(view)) {
	v, more := view{s: s}, true
	for depth := 0; more && depth <= maxDepth; depth++ {
		f(v)
		v, more = v.unescape()
	}
}

// secretSpans finds the secrets in s, in all its views.
func (r Redactor) secretSpans(s string) []span {
	var out []span
	known := slices.Clone(r.Secrets)
	for _, x := range r.Secrets { // (one that looks escaped itself: a view of an HTML page has it undone)
		if v, ok := (view{s: x}).unescape(); ok {
			known = append(known, v.s)
		}
	}
	views(s, func(v view) {
		add := func(from, to int) {
			if from < to && !isPlaceholder(v.s[from:to]) {
				out = append(out, span{v.source(from), v.source(to), secretHere})
			}
		}
		for _, re := range []*regexp.Regexp{rePrivateKey, reBearer, reAuth, reURLPass, reProse, reTag, reKeyShapes} {
			for _, m := range re.FindAllStringSubmatchIndex(v.s, -1) {
				add(m[len(m)-2], m[len(m)-1]) // (its last group, or the whole)
			}
		}
		for _, x := range known {
			for i := 0; x != ""; {
				at := strings.Index(v.s[i:], x)
				if at < 0 {
					break
				}
				add(i+at, i+at+len(x))
				i += at + len(x)
			}
		}
		namedSecrets(v.s, add)
	})
	return out
}

// otherSpans finds the home paths and internal ids.
func otherSpans(s string) []span {
	var out []span
	views(s, func(v view) {
		for _, x := range []struct {
			re *regexp.Regexp
			by string
		}{{reHomePath, pathHere}, {reUUID, idHere}, {reInternalID, idHere}, {reHexHash, idHere}, {reNoteKey, idHere}} {
			for _, m := range x.re.FindAllStringSubmatchIndex(v.s, -1) {
				from, to := m[len(m)-2], m[len(m)-1]
				if x.by == pathHere { // (an escaped quote after it keeps its backslash)
					to = from + len(strings.TrimRight(v.s[from:to], `\`))
				}
				out = append(out, span{v.source(from), v.source(to), x.by})
			}
		}
	})
	return out
}

// replace puts the placeholders in; where spans overlap, one for all: a secret's before the others'.
func replace(s string, spans []span) string {
	slices.SortStableFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	var b strings.Builder
	at := 0
	for i := 0; i < len(spans); {
		x := spans[i]
		for i++; i < len(spans) && spans[i].from < x.to; i++ {
			x.to = max(x.to, spans[i].to)
			if spans[i].by == secretHere {
				x.by = secretHere
			}
		}
		b.WriteString(s[at:x.from])
		b.WriteString(x.by)
		at = x.to
	}
	return b.String() + s[at:]
}

// recordMark is what stands for a project's secret in a stored event.
const recordMark = "•••"

// Redactor removes secrets, home paths and internal ids from a row.
type Redactor struct {
	Scrub   func(string) string // finds more secrets by their shape, and puts recordMark there (nil: none)
	Secrets []string            // the ones the server knows
}

// Text redacts one text. Never log what it's given: it may hold the values being removed.
func (r Redactor) Text(s string) string {
	s = r.secrets(strings.ReplaceAll(s, recordMark, secretHere))
	if r.Scrub != nil {
		s = r.secrets(strings.ReplaceAll(scrubEscaped(r.Scrub, s), recordMark, secretHere))
	}
	return replace(s, otherSpans(s))
}

func (r Redactor) secrets(s string) string {
	for range 4 { // (a replacement can bring two pieces together; what's left after this, the gate finds)
		spans := r.secretSpans(s)
		if len(spans) == 0 {
			break
		}
		s = replace(s, spans)
	}
	return s
}

var reSlashes = regexp.MustCompile(`\\{2,}`)

// scrubEscaped runs f with each run of backslashes as one character: f takes a long one for a value.
func scrubEscaped(f func(string) string, s string) string {
	const first, last = 0xE000, 0xF8FF // (a private use area: no text has them)
	private := func(c rune) bool { return c >= first && c <= last }
	if !strings.Contains(s, `\\`) || strings.ContainsFunc(s, private) {
		return f(s)
	}
	s = f(reSlashes.ReplaceAllStringFunc(s, func(m string) string { return string(rune(min(first+len(m), last))) }))
	var b strings.Builder
	for _, c := range s {
		if private(c) {
			b.WriteString(strings.Repeat(`\`, int(c)-first))
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func (r Redactor) value(v Value) Value {
	switch v.Kind {
	case String:
		v.Text = r.Text(v.Text)
	case Array:
		out := make([]Value, len(v.Values))
		for i, x := range v.Values {
			if i > 0 && secretFlag(v.Values[i-1]) {
				out[i] = hide(x)
			} else {
				out[i] = r.value(x)
			}
		}
		v.Values = out
	case Object:
		named := secretNamed(v)
		keys, out := make([]string, len(v.Keys)), make([]Value, len(v.Values))
		for i, x := range v.Values {
			keys[i] = r.Text(v.Keys[i])
			if reSecretName.MatchString(v.Keys[i]) || named && strings.EqualFold(v.Keys[i], "value") {
				out[i] = hide(x)
			} else {
				out[i] = r.value(x)
			}
		}
		v.Keys, v.Values = keys, out
	}
	return v
}

// secretNamed: {"name": "API_KEY", "value": …}, as environment variables and headers are given.
func secretNamed(v Value) bool {
	for i, k := range v.Keys {
		if x := v.Values[i]; x.Kind == String && (strings.EqualFold(k, "name") || strings.EqualFold(k, "key")) && reSecretName.MatchString(x.Text) {
			return true
		}
	}
	return false
}

// hide replaces every string and number in v.
func hide(v Value) Value {
	switch {
	case v.Kind == Number, v.Kind == String && v.Text != "":
		return Value{Kind: String, Text: secretHere}
	case v.Kind == Array || v.Kind == Object:
		out := make([]Value, len(v.Values))
		for i, x := range v.Values {
			out[i] = hide(x)
		}
		v.Values = out
	}
	return v
}

// Redact redacts the row's messages. A turn whose model-written text it changed gets the gap
// TargetRedacted. Call SetFidelity after it.
func (r Redactor) Redact(t *Trajectory) {
	for i := range t.Turns {
		turn, changed := &t.Turns[i], false
		for j := turn.First; j < turn.End; j++ {
			m := &t.Messages[j]
			content, reasoning := r.Text(m.Content), r.Text(m.Reasoning)
			changed = changed || m.Role == "assistant" && (content != m.Content || reasoning != m.Reasoning)
			m.Content, m.Reasoning = content, reasoning
			for k := range m.ToolCalls {
				c := &m.ToolCalls[k]
				v, err := ParseObject(c.Arguments)
				if err != nil {
					continue
				}
				before, _ := v.MarshalJSON()
				after, _ := r.value(v).MarshalJSON()
				c.Arguments = after
				changed = changed || string(before) != string(after)
				if _, err := ParseObject(after); err != nil { // (two keys became the same placeholder)
					c.Arguments = nil
					turn.Gaps = SortGaps(append(turn.Gaps, ArgumentsUnavailable))
				}
			}
		}
		if changed {
			turn.Gaps = SortGaps(append(turn.Gaps, TargetRedacted))
		}
	}
}

// SecretSurvives is the gate a row must pass after Redact: no string of it, a key or a name
// included, still has a secret's shape or a secret the server knows.
func (r Redactor) SecretSurvives(t *Trajectory) bool {
	found := false
	check := func(s string) {
		found = found || len(r.secretSpans(s)) > 0
		views(s, func(v view) { found = found || reGateOnly.MatchString(v.s) || reNoteKey.MatchString(v.s) })
	}
	check(t.Model)
	check(t.Effort)
	for _, tool := range t.Tools {
		check(tool.Name)
		check(tool.Description)
		if v, err := ParseObject(tool.Parameters); err == nil {
			v.Strings(check)
		}
	}
	for _, m := range t.Messages {
		check(m.Content)
		check(m.Reasoning)
		for _, c := range m.ToolCalls {
			check(c.Name)
			check(c.Kind)
			if v, err := ParseObject(c.Arguments); err == nil {
				v.Strings(check)
				found = found || secretUnderName(v)
			}
		}
	}
	return found
}

// secretUnderName: an argument named like a secret still has a value.
func secretUnderName(v Value) bool {
	named := secretNamed(v)
	for i, x := range v.Values {
		secret := false
		if v.Kind == Object {
			secret = reSecretName.MatchString(v.Keys[i]) || named && strings.EqualFold(v.Keys[i], "value")
		} else if i > 0 {
			secret = secretFlag(v.Values[i-1])
		}
		if secret {
			hidden, _ := hide(x).MarshalJSON()
			if now, _ := x.MarshalJSON(); string(now) != string(hidden) {
				return true
			}
		}
		if secretUnderName(x) {
			return true
		}
	}
	return false
}

// secretFlag: "--token", with the secret as the next item of a list.
func secretFlag(v Value) bool {
	return v.Kind == String && strings.HasPrefix(v.Text, "-") && reSecretName.MatchString(v.Text)
}
