package trajectory

import (
	"regexp"
	"strings"
)

// wordStart is \b, also after an escaped line break or tab: in JSON kept as a string ("\nghp_…")
// the letter before the secret would hide it.
const wordStart = `(\b|\\[nrtbf])`

// bare is a value's character outside quotes: a backslash only when it isn't a quote's.
const bare = `(?:[^\s"',;\\]|\\[^\s"'\\])`

var (
	rePrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|.*)`)
	reBearer     = regexp.MustCompile(`(?i)` + wordStart + `Bearer\s+[A-Za-z0-9._\-+/=]{8,}`)
	reAuth       = regexp.MustCompile(`(?i)` + wordStart + `(authorization(?:\\*["'])?\s*[:=]\s*(?:\\*["'])?(?:basic|token|bot|digest)\s+)(` + bare + `{4,})`)
	reURLPass    = regexp.MustCompile(`(\b[A-Za-z][A-Za-z0-9+.\-]*://[^\s/:@]*:)([^\s]+)@`)
	reFlag       = regexp.MustCompile(`(?i)(--(?:[a-z0-9_-]*(?:password|passwd|passphrase|secret|token|api[_-]?key)))\s+(` + bare + `{4,})`)
	reProse      = regexp.MustCompile(`(?i)` + wordStart + `(password|passwd|passphrase|secret|token|api[_-]?key)\s+is\s+(` + bare + `{4,})`)
	reAssignment = regexp.MustCompile(`(?i)\b([a-z0-9_.\-]*(?:password|passwd|passphrase|pwd|secret|token|session|cookie|(?:api|access|private|secret|signing|encryption)[_-]?key))((?:\\*["'])?\s*[:=]\s*)("[^"\n]*"?|'[^'\n]*'?|\\*[^\s"'\\][^\s"']*)`)
	// the same three before a quote, escaped or not (quotedSecrets)
	reBeforeQuote = regexp.MustCompile(`(?i)(?:(?:password|passwd|passphrase|pwd|secret|token|session|cookie|(?:api|access|private|secret|signing|encryption)[_-]?key)(?:\\*["'])?\s*[:=]\s*|--[a-z0-9_-]*(?:password|passwd|passphrase|secret|token|api[_-]?key)\s+|(?:password|passwd|passphrase|secret|token|api[_-]?key)\s+is\s+)(\\*)(["'])`)
	reKeyShapes  = regexp.MustCompile(wordStart + `(sk-ant-[A-Za-z0-9_\-]{8,}|sk-[A-Za-z0-9_\-]{8,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_\-]{8,}|(?:AKIA|ASIA)[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{8,}|AIza[A-Za-z0-9_\-]{20,}|hf_[A-Za-z0-9]{30,}|npm_[A-Za-z0-9]{36,}|SBO-[0-9A-HJ-KM-NP-TV-Z]{4}(?:-[0-9A-HJ-KM-NP-TV-Z]{4}){3}|(?:sbd_|sbm_)[0-9a-f]{64}|(?i:sbvk1-)[A-Z2-7]{5}(?:-[A-Z2-7]{5}){10}|eyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,})\b`)
	reHomePath   = regexp.MustCompile(`(?i)(?:/home|/Users|/root)/[^\s"'` + "`" + `<>]+|[A-Za-z]:(?:\\+|/)Users(?:\\+|/)[^\s"'` + "`" + `<>]+|\$HOME(?:/[^\s"'` + "`" + `<>]*)?`)
	reUUID       = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	// store.NewID: a prefix plus 10 lowercase hex digits (threads: bare "t").
	reInternalID = regexp.MustCompile(`\b(?:ap|ar|ba|cn|fi|ib|mc|ms|ng|op|opp|pj|ps|pv|rc|rr|rv|sc|tm)_[0-9a-f]{10}\b|\b(?:t|cf|dev)[0-9a-f]{10}\b`)
	reHexHash    = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
)

// redactText replaces secrets, home paths and internal ids/hashes with
// placeholders. Never log the input: it may hold the values being removed.
func redactText(s string) string {
	s = rePrivateKey.ReplaceAllString(s, "<SECRET>")
	s = reBearer.ReplaceAllString(s, `${1}Bearer <SECRET>`)
	s = reAuth.ReplaceAllString(s, `${1}${2}<SECRET>`)
	s = reURLPass.ReplaceAllString(s, `${1}<SECRET>@`)
	s, _ = quotedSecrets(s)
	s = reFlag.ReplaceAllString(s, `${1} <SECRET>`)
	s = reProse.ReplaceAllString(s, `${1}${2} is <SECRET>`)
	s = reAssignment.ReplaceAllString(s, `${1}${2}"<SECRET>"`)
	s = reKeyShapes.ReplaceAllString(s, `${1}<SECRET>`)
	s = reHomePath.ReplaceAllStringFunc(s, func(p string) string {
		return "<PATH>" + p[len(strings.TrimRight(p, `\`)):] // (an escaped quote after it keeps its backslash)
	})
	s = reUUID.ReplaceAllString(s, "<ID>")
	s = reInternalID.ReplaceAllString(s, "<ID>")
	s = reHexHash.ReplaceAllString(s, "<ID>")
	return s
}

// quotedSecrets replaces the quoted values after a secret's name, however deep the quotes are
// escaped (JSON inside a string inside JSON), and says whether there was one.
func quotedSecrets(s string) (string, bool) {
	var b strings.Builder
	found := false
	for {
		m := reBeforeQuote.FindStringSubmatchIndex(s)
		if m == nil {
			b.WriteString(s)
			return b.String(), found
		}
		from, depth, quote := m[1], m[3]-m[2], s[m[4]]
		to := from
		for slashes := 0; to < len(s) && s[to] != '\n'; to++ {
			if s[to] == quote && slashes <= depth { // (fewer: the string around it ended)
				to -= slashes
				break
			}
			if s[to] == '\\' {
				slashes++
			} else {
				slashes = 0
			}
		}
		b.WriteString(s[:from])
		if v := s[from:to]; v != "" && !isPlaceholder(v) {
			b.WriteString("<SECRET>")
			found = true
		} else {
			b.WriteString(v)
		}
		s = s[to:]
	}
}

func isPlaceholder(v string) bool {
	return v == "<SECRET>" || v == "<PATH>" || v == "<ID>"
}

// secretSurvives reports whether a value-bearing secret pattern is still
// present after redaction (a missed shape, not a placeholder).
func secretSurvives(s string) bool {
	if _, quoted := quotedSecrets(s); quoted || rePrivateKey.MatchString(s) || reKeyShapes.MatchString(s) {
		return true
	}
	for _, m := range reBearer.FindAllStringSubmatch(s, -1) {
		fields := strings.Fields(m[0])
		if len(fields) > 1 && !isPlaceholder(fields[len(fields)-1]) {
			return true
		}
	}
	for _, m := range reAuth.FindAllStringSubmatch(s, -1) {
		if !isPlaceholder(m[3]) {
			return true
		}
	}
	for _, m := range reURLPass.FindAllStringSubmatch(s, -1) {
		if len(m) > 2 && !isPlaceholder(m[2]) {
			return true
		}
	}
	for _, re := range []*regexp.Regexp{reFlag, reProse} {
		for _, m := range re.FindAllStringSubmatch(s, -1) {
			if !isPlaceholder(m[len(m)-1]) {
				return true
			}
		}
	}
	for _, m := range reAssignment.FindAllStringSubmatch(s, -1) {
		if len(m) > 3 {
			v := strings.Trim(m[3], `"'`)
			if !isPlaceholder(v) {
				return true
			}
		}
	}
	return false
}

// reNoteKey: the key that marks Switchboard's notes in a tool's result as its own.
var reNoteKey = regexp.MustCompile(`(switchboard-note key=\\*")[^"<>\\]+`)

// reSecretName: an argument with such a name holds a secret, whatever it looks like (reAssignment's names).
var reSecretName = regexp.MustCompile(`(?i)^-{0,2}(?:[a-z0-9_.\-]*(?:password|passwd|passphrase|pwd|secret|token|session|cookie|(?:api|access|private|secret|signing|encryption)[_-]?key)|authorization)$`)

// reGateOnly: more secret shapes, which aren't redacted: a row that has one is dropped.
var reGateOnly = regexp.MustCompile(wordStart + `(?:SG\.[A-Za-z0-9_\-]{16,}\.[A-Za-z0-9_\-]{16,}|ya29\.[A-Za-z0-9_\-]{20,}|dop_v1_[0-9a-f]{32,}|pypi-[A-Za-z0-9_\-]{32,}|AGE-SECRET-KEY-1[A-Z0-9]{20,})|hooks\.slack\.com/services/[A-Za-z0-9/]{16,}|(?i:AccountKey)=[A-Za-z0-9+/]{32,}`)

// recordMark is what stands for a project's secret in a stored event.
const recordMark = "•••"

// Redactor removes secrets, home paths and internal ids from a row.
type Redactor struct {
	Scrub func(string) string // finds more secrets by their shape, and puts recordMark there (nil: none)
	Known func(string) string // masks the secrets the server knows (nil: none)
}

// Text redacts one text.
func (r Redactor) Text(s string) string {
	if s == "" {
		return s
	}
	if r.Known != nil {
		s = r.Known(s)
	}
	if r.Scrub != nil {
		s = r.Scrub(s)
	}
	s = strings.ReplaceAll(s, recordMark, "<SECRET>")
	s = reNoteKey.ReplaceAllString(s, `${1}<ID>`)
	s = redactText(s)
	if secretSurvives(s) { // (a replacement can bring two pieces together)
		s = redactText(s)
	}
	return s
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
		return Value{Kind: String, Text: "<SECRET>"}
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
		found = found || secretSurvives(s) || reGateOnly.MatchString(s) || reNoteKey.MatchString(s) ||
			r.Known != nil && r.Known(s) != s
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
