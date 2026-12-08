package core

import (
	"html"
	"strings"
)

// An in-house reading of HTML as a browser's tokenizer reads it (WHATWG "Tokenization"), for
// the design canvas's check: what the check sees as a tag and its attributes is what the page
// will have. Regular expressions read `<img/src="…"/onerror=…>`, `src="…"onerror=…` and
// `<!--><img …>-->` differently from a browser; this doesn't.
//
// Every element's content is read as markup, never as raw text: a <style> or <textarea> holds
// text in HTML, but in SVG a <style>'s content is markup, and a tag inside it can break out of
// the SVG. Reading more as tags than a browser would only makes the check stricter.

type htmlAttr struct{ name, value string } // name lowercased, value with its character references read

type htmlTag struct {
	name       string // lowercased
	attrs      []htmlAttr
	start, end int // where the tag is in the text, end after its '>'
}

func htmlSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r' }

func htmlAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// htmlScan: the start tags in s, the comments (and what a browser reads as one: <!doctype>,
// <![CDATA[…]>, <?…>, </ …>) as [start, end) spans, and open: s ends inside a tag or a
// comment (whatever follows it on the page would be read as part of it).
func htmlScan(s string) (tags []htmlTag, comments [][2]int, open bool) {
	n := len(s)
	for i := 0; i < n; {
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			break
		}
		i += lt
		if i+1 >= n {
			break // ("<" at the end is text)
		}
		start := i
		switch c := s[i+1]; {
		case c == '!' && strings.HasPrefix(s[i:], "<!--"):
			end, ok := htmlCommentEnd(s, i+4)
			comments = append(comments, [2]int{start, end})
			open = open || !ok
			i = end
		case c == '!' || c == '?':
			end, ok := htmlBogusEnd(s, i+2)
			comments = append(comments, [2]int{start, end})
			open = open || !ok
			i = end
		case c == '/' && i+2 < n && htmlAlpha(s[i+2]):
			_, end, ok := htmlReadTag(s, i+2) // (an end tag: its attributes are read, and dropped)
			open = open || !ok
			i = end
		case c == '/' && i+2 < n && s[i+2] == '>':
			i += 3
		case c == '/':
			end, ok := htmlBogusEnd(s, i+2)
			comments = append(comments, [2]int{start, end})
			open = open || !ok
			i = end
		case htmlAlpha(c):
			t, end, ok := htmlReadTag(s, i+1)
			t.start, t.end = start, end
			tags = append(tags, t)
			open = open || !ok
			i = end
		default:
			i++ // ("<" and anything else is text)
		}
	}
	return tags, comments, open
}

// htmlCommentEnd: where a comment whose text starts at p ends: "<!-->" and "<!--->" end at
// once; otherwise the first "-->" or "--!>". ok false: it runs to the end.
func htmlCommentEnd(s string, p int) (int, bool) {
	switch {
	case strings.HasPrefix(s[p:], ">"):
		return p + 1, true
	case strings.HasPrefix(s[p:], "->"):
		return p + 2, true
	}
	end := -1
	if j := strings.Index(s[p:], "-->"); j >= 0 {
		end = p + j + 3
	}
	if j := strings.Index(s[p:], "--!>"); j >= 0 && (end < 0 || p+j+4 < end) {
		end = p + j + 4
	}
	if end < 0 {
		return len(s), false
	}
	return end, true
}

// htmlBogusEnd: a bogus comment ends at the first '>'.
func htmlBogusEnd(s string, p int) (int, bool) {
	if j := strings.IndexByte(s[p:], '>'); j >= 0 {
		return p + j + 1, true
	}
	return len(s), false
}

// htmlReadTag reads a tag whose name starts at p: the name runs to white space, '/' or '>';
// attributes are separated by white space or '/', a new one may start right after a closing
// quote, and a name may hold quotes, '<' and a leading '='. ok false: the tag isn't closed.
func htmlReadTag(s string, p int) (htmlTag, int, bool) {
	n := len(s)
	i := p
	for i < n && !htmlSpace(s[i]) && s[i] != '/' && s[i] != '>' {
		i++
	}
	t := htmlTag{name: strings.ToLower(s[p:i])}
	for {
		for i < n && (htmlSpace(s[i]) || s[i] == '/') {
			i++
		}
		if i >= n {
			return t, n, false
		}
		if s[i] == '>' {
			return t, i + 1, true
		}
		ns := i
		i++ // (the first character is the name's, '=' too)
		for i < n && !htmlSpace(s[i]) && s[i] != '/' && s[i] != '>' && s[i] != '=' {
			i++
		}
		name := strings.ToLower(s[ns:i])
		for i < n && htmlSpace(s[i]) {
			i++
		}
		if i >= n || s[i] != '=' {
			t.attrs = append(t.attrs, htmlAttr{name, ""})
			continue
		}
		i++
		for i < n && htmlSpace(s[i]) {
			i++
		}
		var v string
		if i < n && (s[i] == '"' || s[i] == '\'') {
			q := s[i]
			j := strings.IndexByte(s[i+1:], q)
			if j < 0 {
				t.attrs = append(t.attrs, htmlAttr{name, html.UnescapeString(s[i+1:])})
				return t, n, false
			}
			v = s[i+1 : i+1+j]
			i += j + 2
		} else {
			vs := i
			for i < n && !htmlSpace(s[i]) && s[i] != '>' {
				i++
			}
			v = s[vs:i]
		}
		t.attrs = append(t.attrs, htmlAttr{name, html.UnescapeString(v)})
	}
}
