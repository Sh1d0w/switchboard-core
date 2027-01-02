package trajectory

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/escaped"
)

// What is redacted is found in each text as it is and as what it holds once unescaped (package
// escaped). secrets.go has the names and the values after them.

const secretWord = `(?:password|passwd|passphrase|pwd|secret|token|session|cookie|(?:api|access|private|secret|signing|encryption)[_-]?key)`

const keyText = `[A-Za-z0-9+/=\s\\:,.\-"'|<>()…]`

var (
	// up to its END line or, without one, as far as it reads like a key (also one cut for the record)
	rePrivateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:` + keyText + `*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|` + keyText + `*)`)
	reBearer     = regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._\-+/=]{8,})`)
	reAuth       = regexp.MustCompile(`(?i)\bauthorization["']?\s*[:=]\s*["']?(?:basic|token|bot|digest)\s+([^\s"'\\,;<]{4,})`)
	reURLPass    = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9+.\-]*://[^\s/?#:@"'<>]*:([^\s/?#"'<>]+)@`)
	reProse      = regexp.MustCompile(`(?i)\b(?:password|passwd|passphrase|secret|token|api[_-]?key)\s+is\s+([^\s"'\\,;<]{4,})`)
	reTag        = regexp.MustCompile(`(?i)<[a-z0-9_.:\-]*` + secretWord + `(?:\s[^<>]*)?>([^<>]+)</`)
	reTagName    = regexp.MustCompile(`(?i)<[a-z][^<>]*\sname=["'][\w.\-]*` + secretWord + `["'][^<>]*>([^<>]+)</`)
	// Setenv("API_TOKEN", "…"), define('DB_PASSWORD', '…'), and ENV, #define and fish's set lines
	reCall      = regexp.MustCompile(`(?i)(?:set\w*|getenv|putenv|define|add)\(\s*["'][\w.\-]*` + secretWord + `["']\s*,\s*["']([^"'\n]+)["']`)
	reDirective = regexp.MustCompile(`(?im)^[ \t]*(?:env|#[ \t]*define|set -[a-z]+)[ \t]+\w*` + secretWord + `[ \t]+["']?([^\s"']+)`)
	reKeyShapes = regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_\-]{8,}|sk-[A-Za-z0-9_\-]{8,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_\-]{8,}|(?:AKIA|ASIA)[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{8,}|AIza[A-Za-z0-9_\-]{20,}|hf_[A-Za-z0-9]{30,}|npm_[A-Za-z0-9]{36,}|SBO-[0-9A-HJ-KM-NP-TV-Z]{4}(?:-[0-9A-HJ-KM-NP-TV-Z]{4}){3}|(?:sbd_|sbm_)[0-9a-f]{64}|(?i:sbvk1-)[A-Z2-7]{5}(?:-[A-Z2-7]{5}){10}|eyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,})\b`)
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

// nameHints: no text without one of them has a secret's name (secretWord, authorization).
var nameHints = []string{"passw", "passphrase", "pwd", "secret", "token", "session", "cookie", "key", "authorization"}

// secretShapes are looked for where one of the hints is, in lower case: most text has none.
var secretShapes = []struct {
	re    *regexp.Regexp
	hints []string
}{
	{rePrivateKey, []string{"private key"}},
	{reBearer, []string{"bearer"}},
	{reAuth, []string{"authorization"}},
	{reURLPass, []string{"://"}},
	{reProse, nameHints},
	{reTag, []string{"</"}},
	{reTagName, []string{"</"}},
	{reCall, nameHints},
	{reDirective, nameHints},
	{reKeyShapes, []string{"sk-", "sk_", "rk_", "gh", "glpat-", "akia", "asia", "xox", "aiza", "hf_", "npm_", "sbo-", "sbd_", "sbm_", "sbvk1-", "eyj"}},
}

// secretSpans finds the secrets in s, in all its views.
func (r Redactor) secretSpans(s string) []span {
	var out []span
	for _, x := range escaped.Find(s, r.Secrets) {
		out = append(out, span{x[0], x[1], secretHere})
	}
	escaped.Views(s, func(v escaped.View) {
		add := func(from, to int) {
			if from < to && !isPlaceholder(v.S[from:to]) {
				out = append(out, span{v.Source(from), v.Source(to), secretHere})
			}
		}
		lower := strings.ToLower(v.S)
		has := func(words []string) bool {
			return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(lower, w) })
		}
		for _, x := range secretShapes {
			if !has(x.hints) {
				continue
			}
			for _, m := range x.re.FindAllStringSubmatchIndex(v.S, -1) {
				if !strings.HasPrefix(v.S[m[0]:], secretHere) { // (our own placeholder is no XML tag)
					add(m[len(m)-2], m[len(m)-1]) // (its last group, or the whole)
				}
			}
		}
		if has(nameHints) {
			namedSecrets(v, add)
		}
	})
	return out
}

// otherSpans finds the home paths and internal ids.
func otherSpans(s string) []span {
	var out []span
	escaped.Views(s, func(v escaped.View) {
		for _, x := range []struct {
			re *regexp.Regexp
			by string
		}{{reHomePath, pathHere}, {reUUID, idHere}, {reInternalID, idHere}, {reHexHash, idHere}, {reNoteKey, idHere}} {
			for _, m := range x.re.FindAllStringSubmatchIndex(v.S, -1) {
				from, to := m[len(m)-2], m[len(m)-1]
				if x.by == pathHere { // (an escaped quote after it keeps its backslash)
					to = from + len(strings.TrimRight(v.S[from:to], `\`))
				}
				out = append(out, span{v.Source(from), v.Source(to), x.by})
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
		s = r.secrets(strings.ReplaceAll(r.Scrub(s), recordMark, secretHere))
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
		found = found || len(r.secretSpans(s)) > 0 || r.knows(s)
		escaped.Views(s, func(v escaped.View) { found = found || reGateOnly.MatchString(v.S) || reNoteKey.MatchString(v.S) })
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

// knows looks for the server's secrets in s on its own, without the redaction's way of finding
// them: both are unescaped until nothing is left to, so whatever wrote the secret doesn't matter.
func (r Redactor) knows(s string) bool {
	if len(r.Secrets) == 0 {
		return false
	}
	bare := escaped.All(s)
	return slices.ContainsFunc(r.Secrets, func(x string) bool {
		y := escaped.All(x)
		return x != "" && strings.Contains(s, x) || len(y) >= 6 && strings.Contains(bare, y)
	})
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
