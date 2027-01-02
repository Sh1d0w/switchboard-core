// Package escaped looks into texts that hold other texts in an escaped form: JSON kept as a string
// in other JSON, HTML, a URL. What finds or masks secrets uses it, so a secret is found however a
// tool wrote it.
package escaped

import (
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

var reEntity = regexp.MustCompile(`^&(?:#[0-9]{1,7}|#[xX][0-9a-fA-F]{1,6}|quot|apos|lt|gt|amp);`)

// At is what s begins with, and how many bytes it takes there: a string's escapes, HTML's
// and a URL's.
func At(s string) (string, int) {
	if s[0] == '%' && len(s) > 2 {
		if n, err := strconv.ParseUint(s[1:3], 16, 8); err == nil {
			return string([]byte{byte(n)}), 3
		}
	}
	if s[0] == '&' {
		if e := reEntity.FindString(s[:min(len(s), 12)]); e != "" {
			return html.UnescapeString(e), len(e)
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
		if len(s) > 3 {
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

// hex4 reads \uXXXX.
func hex4(s string) (rune, bool) {
	if len(s) < 6 || s[0] != '\\' || s[1] != 'u' {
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
	var special []string
	for _, x := range vals {
		if Plain(x) {
			continue
		}
		special = append(special, x)
		if v, ok := (View{S: x}).unescape(); ok { // (one that looks escaped itself: a view of an HTML page has it undone)
			special = append(special, v.S)
		}
	}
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
