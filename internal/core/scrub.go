package core

import (
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/escaped"
)

// ---------- the pattern scrubber: secrets nobody registered ----------

// The mask (engine.go) replaces the values Switchboard knows: projects' secrets, provider keys,
// connection and MCP tokens. ScrubSecrets is the net under it for the ones it can't know: a key
// an agent pasted, a token a tool printed. It goes by shape: vendors' token prefixes, private key
// blocks, JWTs, Authorization values, password= style assignments and URL passwords, and long
// random-looking strings. What it leaves alone matters as much: lowercase hex (commits, image
// digests), UUIDs, ids, paths, model names and ordinary words, so text it ran over can still be
// debugged. Like the mask, it's a safety net, not a guarantee.

// secretMark replaces a secret wherever one is masked or scrubbed.
const secretMark = "•••"

// scrubRule finds a secret by its shape: group 1 is what stays in front of it (a vendor's prefix,
// a header's name: they tell the reader what was there), group 2 the secret, replaced by
// secretMark when ok says so (nil: always). A rule runs only on text holding one of its hints
// and passing pre (none: every text), which keeps the scrubber cheap on the many lines that
// hold no secret.
type scrubRule struct {
	re    *lazyRE
	hints []string
	ok    func(secret string) bool
	pre   func(s string) bool // a cheap test the text must pass first (nil: none)
}

var scrubRules = []scrubRule{
	// a private key's block, up to its END line (or to where a clip cut it)
	{lazyRegexp(`(-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----)([A-Za-z0-9+/=\s\\:,.\-]*?-----END [A-Z0-9 ]*PRIVATE KEY-----|[A-Za-z0-9+/=\s\\:,.\-]*)`),
		[]string{"PRIVATE KEY-----"}, func(s string) bool { return strings.TrimSpace(s) != "" }, nil},
	// a JSON Web Token: header.payload.signature, the first two base64url JSON objects
	{lazyRegexp(`\b()(eyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]*)`), []string{"eyJ"}, nil, nil},
	// vendors' API keys and tokens
	{lazyRegexp(`\b(sk-(?:ant-|or-|proj-|svcacct-)?)([A-Za-z0-9_\-]{20,})`), []string{"sk-"}, hasDigit, nil},
	{lazyRegexp(`\b(gh[pousr]_)([A-Za-z0-9]{30,})`), []string{"gh"}, nil, nil},
	{lazyRegexp(`\b(github_pat_)([A-Za-z0-9_]{30,})`), []string{"github_pat_"}, nil, nil},
	{lazyRegexp(`\b(glpat-)([A-Za-z0-9_\-]{20,})`), []string{"glpat-"}, nil, nil},
	{lazyRegexp(`\b(xox[baprs]-)([A-Za-z0-9\-]{10,})`), []string{"xox"}, nil, nil},
	{lazyRegexp(`\b(AKIA|ASIA)([A-Z0-9]{16})\b`), []string{"AKIA", "ASIA"}, nil, nil},
	{lazyRegexp(`\b(AIza)([0-9A-Za-z_\-]{35})`), []string{"AIza"}, nil, nil},
	// Switchboard's own: the bootstrap secret, a device token, a machine token, a vault key
	// (prefixes are unambiguous, so the shapes can be strict)
	{lazyRegexp(`\b(SBO-)([0-9A-HJ-KM-NP-TV-Z]{4}(?:-[0-9A-HJ-KM-NP-TV-Z]{4}){3})`), []string{"SBO-"}, nil, nil},
	{lazyRegexp(`\b(sbd_)([0-9a-f]{64})`), []string{"sbd_"}, nil, nil},
	{lazyRegexp(`\b(sbm_)([0-9a-f]{64})`), []string{"sbm_"}, nil, nil},
	{lazyRegexp(`(?i)\b(sbvk1-)([A-Z2-7]{5}(?:-[A-Z2-7]{5}){10})`), []string{"sbvk1", "SBVK1"}, nil, nil},
	// a pairing code after its word ("pairing code: 3F7K-9M2Q", {"code": "…"}): the shape alone
	// would mask ordinary hyphenated words, so the word is what makes it one
	{re: lazyRegexp(`(?i)(\b(?:pairing[_ ]|pair[_ ]|claim[_ ]|device[_ ])?code["']?\s*[=:]\s*["']?)([0-9A-HJ-KM-NP-TV-Z]{4}-[0-9A-HJ-KM-NP-TV-Z]{4})`),
		pre: func(s string) bool { return containsFoldASCII(s, "code") }},
	// a pairing code standing on its own (the pairing screen's log line, a pasted code), as
	// codes are shown: uppercase. Each half a letter and the whole a digit, so TEST-CASE,
	// DATA-SETS and "2026-1216" are left alone, and lowercase names that fit the shape
	// (fp16-bf16, py39-test) aren't codes (~5% of real codes hold no digit and slip past this
	// rule — the one above by its word, and the server's mask, still cover the common cases).
	// It runs only on text with a '-' between an uppercase letter or digit on each side.
	{re: lazyRegexp(`(^|[^A-Za-z0-9_\-])([0-9A-HJ-KM-NP-TV-Z]{4}-[0-9A-HJ-KM-NP-TV-Z]{4})([^A-Za-z0-9_\-]|$)`),
		ok: pairingCodeLike, pre: hasCodeDash},
	// a password in a URL (https://user:password@host)
	{lazyRegexp(`(\b[A-Za-z][A-Za-z0-9+.\-]*://[^\s/:@]*:)([^\s/@]+)@`), []string{"://"}, notMark, nil},
	// an Authorization header's value after its scheme
	{lazyRegexp(`(?i)(\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic|token|bot|digest)\s+)([^\s"',;]{4,})`), nil, notMark, nil},
	// after any other scheme's word, when it reads as a token ("authorization: invalid grant" is an error)
	{lazyRegexp(`(?i)(\bauthorization["']?\s*[:=]\s*["']?[a-z][a-z0-9_\-]*\s+)([^\s"',;]{4,})`), nil, tokenLike, nil},
	// and with no scheme, unless it reads as a word ("authorization: invalid_grant")
	{lazyRegexp(`(?i)(\bauthorization["']?\s*[:=]\s*["']?)([^\s"',;]{4,})`), nil, tokenLike, nil},
	// a bearer token anywhere else (one with a digit: "Bearer authentication" is prose)
	{lazyRegexp(`\b((?i:bearer)\s+)([A-Za-z0-9\-._~+/]{16,}=*)`), nil, hasDigit, nil},
	// name=value and name: value, where the name ends in password, secret, token or a key's word
	// (an environment line, a query string, a config file, JSON); a number is left alone
	// ("token: 5000" in a usage line), so are a word that says how the value is ("token:
	// expired") and a variable's name ("secret: GITHUB_TOKEN"), and "max_tokens=" or
	// "token_type:" don't end so
	{lazyRegexp(`(?i)(\b[a-z0-9_.\-]*(?:password|passwd|passphrase|secret|token|(?:api|access|private|secret|signing|encryption)[_\-]?key)["']?\s*[=:]\s*["']?)([^\s"'&;,<>]{4,})`),
		nil, func(s string) bool {
			return notMark(s) && strings.Trim(strings.TrimRight(s, ".)]}"), "0123456789.") != "" && !scrubStateWords[strings.ToLower(strings.TrimRight(s, ".:)]}"))] &&
				!(s[0] == '|' && strings.Trim(s, `|-+\n`) == "") && // (YAML's sign for a value on the next lines, escaped)
				!(strings.Contains(s, "_") && strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_") == "")
		}, nil},
}

// scrubStateWords: what stands after "token:" or "secret=" to say how the value is, not what.
var scrubStateWords = map[string]bool{
	"true": true, "false": true, "null": true, "none": true, "nil": true, "empty": true, "unset": true, "undefined": true,
	"missing": true, "required": true, "optional": true, "expired": true, "invalid": true, "revoked": true, "rejected": true,
	"refused": true, "denied": true, "failed": true, "unknown": true, "redacted": true, "hidden": true, "masked": true,
	"changed": true, "unchanged": true, "removed": true, "saved": true, "rotated": true, "refreshed": true, "mismatch": true,
}

// ScrubSecrets replaces what looks like a secret in s with secretMark. Pure, and idempotent: the
// mark matches no rule.
func ScrubSecrets(s string) string {
	later := false
	for _, r := range scrubRules {
		if !r.mayMatch(s) {
			continue
		}
		var found [][2]int
		r.find(s, func(from, to int) { found = append(found, [2]int{from, to}) }, func(_, _ int) { later = true })
		s = escaped.Replace(s, found, secretMark)
	}
	return scrubRandom(scrubEscaped(s, later))
}

// scrubEscaped finds what the rules do in the JSON, HTML or URLs s holds escaped; later: a rule
// left a value that begins with an escape to it.
func scrubEscaped(s string, later bool) string {
	var found [][2]int
	escaped.Views(s, func(v escaped.View) {
		if v.S == s { // (ScrubSecrets did)
			return
		}
		for _, r := range scrubRules {
			if r.mayMatch(v.S) {
				r.find(v.S, func(from, to int) { found = append(found, [2]int{v.Source(from), v.Source(to)}) }, func(_, _ int) {})
			}
		}
	})
	if later {
		for _, r := range scrubRules {
			if !r.mayMatch(s) {
				continue
			}
			r.find(s, func(_, _ int) {}, func(from, to int) {
				if r.afterEscapes(s[from:to]) {
					found = append(found, [2]int{from, to})
				}
			})
		}
	}
	return escaped.Replace(s, found, secretMark)
}

func (r scrubRule) mayMatch(s string) bool {
	return (len(r.hints) == 0 || containsAny(s, r.hints)) && (r.pre == nil || r.pre(s))
}

// afterEscapes: a secret follows the escapes secret begins with ("\nhunter22"), not only the
// escaped quote or sign before one ("=\u003e").
func (r scrubRule) afterEscapes(secret string) bool {
	escaped.Views(secret, func(v escaped.View) { secret = v.S })
	secret = strings.TrimLeft(secret, " \t\r\n\"'`=<>&,;\\")
	if i := strings.IndexAny(secret, "\"'"); i >= 0 {
		secret = secret[:i]
	}
	return len(secret) >= 4 && (r.ok == nil || r.ok(secret))
}

// find calls found with the secrets the rule finds in s, in order, and later with the values that
// begin with an escape: it may be the quote or the space before the secret.
func (r scrubRule) find(s string, found, later func(from, to int)) {
	for off := 0; off <= len(s); {
		l := r.re.FindStringSubmatchIndex(s[off:])
		if l == nil {
			break
		}
		if l[1] == 0 { // a rule that matches nothing can't loop
			off++
			continue
		}
		from, to := off+l[4], off+l[5]
		if from < to && s[from] == '\\' {
			if _, n := escaped.At(s[from:]); n > 1 {
				later(from, to)
				off += l[1]
				continue
			}
		}
		to = from + len(strings.TrimRight(s[from:to], `\`)) // (an escaped quote after it)
		if from == to || (r.ok != nil && !r.ok(s[from:to])) {
			off += l[1]
			continue
		}
		found(from, to)
		// A rule with a third group ends in a boundary that mustn't be eaten ("AAAA-BBBB
		// CCCC-DDDD": the space is the first code's boundary and the second's start). The
		// text after the secret is written back with the rest, and the scan resumes there
		// instead of past the boundary, so the next secret isn't hidden behind it.
		if len(l) > 6 && l[6] >= 0 {
			off = to
		} else {
			off += l[1]
		}
	}
}

func containsAny(s string, subs []string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// containsFoldASCII: s holds sub (lowercase ASCII) in any case, without lowering a copy of s.
func containsFoldASCII(s, sub string) bool {
	n := len(sub)
	for i := 0; i+n <= len(s); i++ {
		j := 0
		for ; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != sub[j] {
				break
			}
		}
		if j == n {
			return true
		}
	}
	return false
}

// hasCodeDash: s has a '-' with an uppercase letter or a digit on each side, as a pairing
// code's middle has (most text has none, and the standalone code rule's regexp skips it).
func hasCodeDash(s string) bool {
	for i := strings.IndexByte(s, '-'); i >= 0; {
		if i > 0 && i+1 < len(s) && upperOrDigit(s[i-1]) && upperOrDigit(s[i+1]) {
			return true
		}
		j := strings.IndexByte(s[i+1:], '-')
		if j < 0 {
			break
		}
		i += 1 + j
	}
	return false
}

func upperOrDigit(c byte) bool { return c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' }

func hasDigit(s string) bool { return strings.ContainsAny(s, "0123456789") }

// tokenLike: s has a digit or is long, as a token is and a word of an error isn't.
func tokenLike(s string) bool { return notMark(s) && (hasDigit(s) || len(s) >= 20) }

func notMark(s string) bool { return !strings.Contains(s, secretMark) }

// pairingCodeLike: a pairing code's two halves each hold a letter and the whole holds a digit,
// so a date or a number ("2026-1216") and ordinary hyphenated words ("TEST-CASE", "DATA-SETS",
// "FAST-PATH") that happen to fit the shape are left alone.
func pairingCodeLike(s string) bool {
	if !notMark(s) {
		return false
	}
	a, b, ok := strings.Cut(s, "-")
	return ok && hasLetter(a) && hasLetter(b) && hasDigit(s)
}

func hasLetter(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z'
	})
}

// randomMin is the shortest run of token characters scrubRandom looks at, and randomPart the
// shortest stretch of it between '-' and '_' that must look random: names made of short words
// joined by dashes (model names: DeepSeek-R1-Distill-Qwen-32B-GGUF) have none that long.
const (
	randomMin  = 32
	randomPart = 16
)

// scrubRandom replaces long random-looking tokens (a key with no known prefix): a run of at
// least randomMin letters, digits, '+', '-' and '_' with a stretch that mixes upper and lower
// case and digits the way random text does. '/', '.' and '=' end a run, so paths, URLs, dotted
// names and name=value pairs are read piece by piece (base64's padding stays after the mark).
func scrubRandom(s string) string {
	var sums [][]int // (Go modules' hashes, left as they are)
	if strings.Contains(s, "h1:") {
		sums = goSumRe.get().FindAllStringIndex(s, -1)
	}
	var b strings.Builder
	last, start := 0, -1
	for i := 0; i <= len(s); i++ {
		if i < len(s) && tokenByte(s[i]) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 && i-start >= randomMin && randomRun(s[start:i]) && !inSpans(sums, start, i) {
			b.WriteString(s[last:start])
			b.WriteString(secretMark)
			last = i
		}
		start = -1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// goSumRe: a Go module's hash as go.sum and a checksum mismatch print it: a checksum anyone can
// compute, and what a failed download is debugged with.
var goSumRe = lazyRegexp(`\bh1:[A-Za-z0-9+/]{43}=`)

// inSpans: from..to lies inside one of the spans.
func inSpans(spans [][]int, from, to int) bool {
	for _, sp := range spans {
		if from >= sp[0] && to <= sp[1] {
			return true
		}
	}
	return false
}

func tokenByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '_'
}

// randomRun: a stretch of the run between '-' and '_' is long and looks random.
func randomRun(run string) bool {
	for _, part := range strings.FieldsFunc(run, func(r rune) bool { return r == '-' || r == '_' }) {
		if len(part) >= randomPart && looksRandom(part) {
			return true
		}
	}
	return false
}

// looksRandom: upper case, lower case and digits, in short pieces. Words have pieces of about
// five characters (TestFeedPostRefusesLinks2: Test Feed Post Refuses Links 2), random text
// changes between upper case, lower case and digits every two or so. Lowercase hex (commit ids,
// digests) has no upper case, so it never counts.
func looksRandom(p string) bool {
	const (
		none = iota
		upper
		lower
		digit
		other
	)
	class := func(c byte) int {
		switch {
		case c >= 'A' && c <= 'Z':
			return upper
		case c >= 'a' && c <= 'z':
			return lower
		case c >= '0' && c <= '9':
			return digit
		}
		return other
	}
	var seen [5]bool
	pieces, chars, prev := 0, 0, none
	for i := 0; i < len(p); i++ {
		c := class(p[i])
		seen[c] = true
		if c == other {
			prev = none
			continue
		}
		chars++
		if c != prev && !(prev == upper && c == lower) { // (Upper then lower starts a word, not a new piece)
			pieces++
		}
		prev = c
	}
	return seen[upper] && seen[lower] && seen[digit] && chars < 3*pieces
}
