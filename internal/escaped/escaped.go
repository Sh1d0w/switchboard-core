// Package escaped looks into texts that hold other texts in an escaped form: JSON kept as a string
// in other JSON, HTML, a URL. What finds or masks secrets uses it, so a secret is found however a
// tool wrote it.
package escaped

import (
	"fmt"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// maxDepth: how many times a text is unescaped.
const maxDepth = 5

// View is a text unescaped some number of times. at is where each of its bytes, and its end,
// starts in the text itself (nil: it is the text).
type View struct {
	S  string
	at []int
}

// Source is where the view's byte at i, or its end, is in the text itself.
func (v View) Source(i int) int {
	if v.at == nil {
		return i
	}
	return v.at[i]
}

// unescape undoes one level of a string's escapes; false when there's none.
func (v View) unescape() (View, bool) {
	if !strings.ContainsAny(v.S, `\%&`) {
		return v, false
	}
	var b strings.Builder
	at := make([]int, 0, len(v.S)+1)
	changed := false
	for i := 0; i < len(v.S); {
		out, n := At(v.S[i:])
		changed = changed || n > 1
		for range len(out) {
			at = append(at, v.Source(i))
		}
		b.WriteString(out)
		i += n
	}
	return View{b.String(), append(at, v.Source(len(v.S)))}, changed
}

var reEntity = regexp.MustCompile(`^&(?:#[0-9]{1,10};?|#[xX][0-9a-fA-F]{1,8};?|[A-Za-z][A-Za-z0-9]{1,31};)`)

// At is what s begins with, and how many bytes it takes there: a string's escapes, HTML's
// and a URL's.
func At(s string) (string, int) {
	if s[0] == '%' && len(s) > 2 && isHex(s[1:3]) {
		if n, err := strconv.ParseUint(s[1:3], 16, 8); err == nil {
			return string([]byte{byte(n)}), 3
		}
	}
	if s[0] == '&' {
		if e := reEntity.FindString(s[:min(len(s), 34)]); e != "" && (strings.HasSuffix(e, ";") || len(e) < len(s)) { // (a number at the end may be cut)
			if out := html.UnescapeString(e); out != e && (e[1] == '#' || e == "&semi;" || !strings.HasSuffix(out, ";")) { // ("&notit;" is "¬it;")
				return out, len(e)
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
	case 'x':
		if len(s) > 3 && isHex(s[2:4]) {
			if n, err := strconv.ParseUint(s[2:4], 16, 7); err == nil { // (beyond ASCII, languages differ)
				return string([]byte{byte(n)}), 4
			}
		}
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

func isHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// hex4 reads \uXXXX.
func hex4(s string) (rune, bool) {
	if len(s) < 6 || s[0] != '\\' || s[1] != 'u' || !isHex(s[2:6]) {
		return 0, false
	}
	n, err := strconv.ParseUint(s[2:6], 16, 16)
	return rune(n), err == nil
}

// Views calls f with s and what it is unescaped.
func Views(s string, f func(View)) {
	v, more := View{S: s}, true
	for depth := 0; more && depth <= maxDepth; depth++ {
		f(v)
		v, more = v.unescape()
	}
}

// Width is how many bytes of the text the view's byte at i stands for: it tells a string's own
// quotes (1) from those of the JSON in it (2, as \").
func (v View) Width(i int) int { return v.Source(i+1) - v.Source(i) }

// Plain: v reads the same however it's escaped, so looking for it as it is finds it.
func Plain(v string) bool {
	return !strings.ContainsFunc(v, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.~", c))
	})
}

// asInViews adds what a value that looks escaped itself ("a%41b") is in a view: undone too.
func asInViews(vals []string) []string {
	out := slices.Clone(vals)
	for _, x := range vals {
		if v, ok := (View{S: x}).unescape(); ok {
			out = append(out, v.S)
		}
	}
	return out
}

// Find is where the values are in s, as they are or escaped, as [from, to) in s.
func Find(s string, vals []string) [][2]int {
	var out [][2]int
	in := func(v View, x string) {
		for i := 0; x != ""; {
			at := strings.Index(v.S[i:], x)
			if at < 0 {
				return
			}
			out = append(out, [2]int{v.Source(i + at), v.Source(i + at + len(x))})
			i += at + len(x)
		}
	}
	for _, x := range vals {
		in(View{S: s}, x)
	}
	if !strings.ContainsAny(s, `\%&`) {
		return out
	}
	special := asInViews(slices.DeleteFunc(slices.Clone(vals), Plain))
	if len(special) == 0 {
		return out
	}
	Views(s, func(v View) {
		if v.at == nil {
			return
		}
		for _, x := range special {
			in(v, x)
		}
	})
	return out
}

// Mask puts mark where Find finds the values.
func Mask(s string, vals []string, mark string) string { return Replace(s, Find(s, vals), mark) }

// reCutEnd is what an escape leaves before a cut that runs through it, also half an emoji.
var reCutEnd = regexp.MustCompile(`(?:\\+u[dD][89abAB][0-9a-fA-F]{2}(?:\\+(?:u[0-9a-fA-F]{0,3})?)?|\\+(?:u[0-9a-fA-F]{0,3}|x[0-9a-fA-F]?)?|&#?[0-9A-Za-z]{0,31}|%[0-9a-fA-F]?)$`)

const (
	cutEscape = 80 // no escape a cut runs through is longer
	cutSkip   = 5  // the shortest part of a value taken for one after the rest of an escape
)

// Cuts finds the parts of values that stand beside a cut, at least least bytes long.
type Cuts struct {
	vals   []string
	least  int
	window int // how much of a text beside a cut can hold a part of a value
}

func NewCuts(vals []string, least int) Cuts {
	c := Cuts{vals: asInViews(vals), least: least}
	for _, x := range c.vals {
		c.window = max(c.window, len(x))
	}
	c.window = min(64*c.window+256, 16<<10)
	return c
}

// End is where the longest first part of a value starts that s, cut there, ends with, however
// it's escaped; len(s) when none does.
func (c Cuts) End(s string) int {
	off := max(0, len(s)-c.window)
	first := len(s)
	Views(s[off:], func(v View) {
		end := v.S
		for range maxDepth + 1 { // (an escape split on each level)
			for _, x := range c.vals {
				for k := min(len(x)-1, len(end)); k >= c.least; k-- {
					if x[k-1] == end[len(end)-1] && strings.HasSuffix(end, x[:k]) {
						first = min(first, off+v.Source(len(end)-k))
						break
					}
				}
			}
			last := end[max(0, len(end)-cutEscape):]
			if !strings.ContainsAny(last, `\%&`) {
				break
			}
			part := reCutEnd.FindString(last)
			if part == "" {
				break
			}
			end = end[:len(end)-len(part)]
		}
	})
	return first
}

// Start is where the longest last part of a value ends that s, cut there, starts with, also
// after the rest of an escape the cut runs through.
func (c Cuts) Start(s string) int {
	last := 0
	Views(s[:min(len(s), c.window)], func(v View) {
		for skip := 0; skip < min(len(v.S), cutEscape); skip++ {
			for _, x := range c.vals {
				for k := min(len(x)-1, len(v.S)-skip); k >= c.least; k-- {
					if x[len(x)-k] != v.S[skip] || !strings.HasPrefix(v.S[skip:], x[len(x)-k:]) {
						continue
					}
					if skip == 0 || k >= cutSkip && splitEscape(s[:v.Source(skip)], x[:len(x)-k]) {
						last = max(last, v.Source(skip+k))
					}
					break
				}
			}
			if b := v.S[skip]; b < 0x80 && !isAlnum(b) && !strings.ContainsRune(`\%#;`, rune(b)) {
				break
			}
		}
	})
	return last
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

var (
	reEntityEnd = regexp.MustCompile(`^[0-9A-Za-z]*#?[0-9A-Za-z]*;`)
	reSlashes   = regexp.MustCompile(`\\+`)
)

// splitEscape: rest can be the end of an escape of the last character of before, on whatever
// level the cut ran through it.
func splitEscape(rest, before string) bool {
	rest = strings.ToLower(strings.TrimLeft(reSlashes.ReplaceAllString(rest, `\`), `\`))
	if rest == "" {
		return true
	}
	_, size := utf8.DecodeLastRuneInString(before)
	last := before[len(before)-size:]
	if size > 0 && endsEscape(rest, last) {
		return true
	}
	for _, sign := range []string{";", `\`, "%", "&"} { // (cut in the sign that ends or begins it)
		for i := 1; i <= min(len(rest), 5); i++ {
			if endsEscape(rest[:i], sign) && (i == len(rest) || size > 0 && endsEscape(rest[i:], last)) {
				return true
			}
		}
	}
	if e := reEntityEnd.FindString(rest); e != "" { // ("&#39;", and "&percnt;3a")
		return splitEscape(rest[len(e):], before)
	}
	v, more := View{S: rest}.unescape()
	return more && splitEscape(v.S, before)
}

// endsEscape: a \u, \x or URL escape of char, itself escaped again or not, ends with rest.
func endsEscape(rest, char string) bool {
	c, _ := utf8.DecodeRuneInString(char)
	var forms []string
	switch {
	case c == '\n':
		forms = append(forms, `\n`)
	case c == '\r':
		forms = append(forms, `\r`)
	case c == '\t':
		forms = append(forms, `\t`)
	}
	if a, b := utf16.EncodeRune(c); a != utf8.RuneError {
		forms = append(forms, fmt.Sprintf(`\u%04x\u%04x`, a, b))
	} else {
		forms = append(forms, fmt.Sprintf(`\u%04x`, c), fmt.Sprintf(`\x%02x`, c))
	}
	percent := ""
	for _, b := range []byte(char) {
		percent += fmt.Sprintf("%%%02x", b)
	}
	forms = append(forms, percent)
	for range maxDepth {
		for i, f := range forms {
			if strings.HasSuffix(f, rest) {
				return true
			}
			forms[i] = strings.ReplaceAll(strings.ReplaceAll(f, "%", "%25"), `\`, "%5c") // (in a URL)
		}
	}
	return false
}

// Replace puts mark for each [from, to) of s, and one for those that overlap.
func Replace(s string, found [][2]int, mark string) string {
	if len(found) == 0 {
		return s
	}
	slices.SortFunc(found, func(a, b [2]int) int { return a[0] - b[0] })
	var b strings.Builder
	at := 0
	for i := 0; i < len(found); {
		x := found[i]
		for i++; i < len(found) && found[i][0] < x[1]; i++ {
			x[1] = max(x[1], found[i][1])
		}
		b.WriteString(s[at:x[0]])
		b.WriteString(mark)
		at = x[1]
	}
	return b.String() + s[at:]
}

// All is s with every escape undone, a form's + for a space too: for comparing, not for showing.
func All(s string) string {
	for range 2 * maxDepth {
		v := View{S: strings.ReplaceAll(s, "+", " ")}
		for more, n := true, 0; more && n < maxDepth; n++ {
			v, more = v.unescape()
		}
		next := html.UnescapeString(v.S)
		if next == s {
			break
		}
		s = next
	}
	return s
}
