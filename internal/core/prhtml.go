package core

import (
	"html"
	"net/url"
	"strings"
)

// sanitizeHostHTML keeps a host's rendered description (GitHub body_html, GitLab
// description_html) to an allowlist of tags and attributes, re-serialised, so nothing the
// apps render can run a script or load from anywhere but the server: links stay links (the
// apps open them in the browser), media go through mediaURL ("" drops them). base resolves
// relative URLs (GitLab's).
func sanitizeHostHTML(in string, base *url.URL, mediaURL func(abs string) string) string {
	var b strings.Builder
	skip, depth := "", 0 // inside a tag whose content is dropped too, until its end tag
	for i := 0; i < len(in); {
		c := in[i]
		if c != '<' {
			j := strings.IndexByte(in[i:], '<')
			if j < 0 {
				j = len(in) - i
			}
			if skip == "" {
				b.WriteString(strings.ReplaceAll(in[i:i+j], ">", "&gt;"))
			}
			i += j
			continue
		}
		rest := in[i:]
		switch {
		case strings.HasPrefix(rest, "<!--"):
			if k := strings.Index(rest[4:], "-->"); k >= 0 {
				i += 4 + k + 3
			} else {
				i = len(in)
			}
			continue
		case strings.HasPrefix(rest, "<!") || strings.HasPrefix(rest, "<?"):
			if k := strings.IndexByte(rest, '>'); k >= 0 {
				i += k + 1
			} else {
				i = len(in)
			}
			continue
		}
		end := strings.HasPrefix(rest, "</")
		p := 1
		if end {
			p = 2
		}
		if p >= len(rest) || !isASCIILetter(rest[p]) {
			if skip == "" {
				b.WriteString("&lt;")
			}
			i++
			continue
		}
		name, attrs, n := parseTag(rest[p:])
		i += p + n
		if skip != "" {
			switch {
			case name != skip:
			case !end:
				depth++
			case depth > 0:
				depth--
			default:
				skip = ""
			}
			continue
		}
		if dropWithContent[name] {
			if !end && !voidDrops[name] && !strings.HasSuffix(strings.TrimSpace(rest[:p+n]), "/>") {
				skip = name
			}
			continue
		}
		allowed, ok := allowedTags[name]
		if !ok {
			continue
		}
		if end {
			if !voidTags[name] {
				b.WriteString("</" + name + ">")
			}
			continue
		}
		b.WriteString(openTag(name, attrs, allowed, base, mediaURL))
	}
	return b.String()
}

type hostAttr struct{ k, v string }

// parseTag reads a tag's name and attributes from just after its "<" (or "</"), returning how
// many bytes it took (to just past its ">").
func parseTag(s string) (string, []hostAttr, int) {
	i := 0
	for i < len(s) && (isASCIILetter(s[i]) || (s[i] >= '0' && s[i] <= '9') || s[i] == '-') {
		i++
	}
	name := strings.ToLower(s[:i])
	var attrs []hostAttr
	for i < len(s) {
		for i < len(s) && (isSpace(s[i]) || s[i] == '/') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '>' {
			return name, attrs, i + 1
		}
		k0 := i
		for i < len(s) && !isSpace(s[i]) && s[i] != '=' && s[i] != '>' && s[i] != '/' {
			i++
		}
		key := strings.ToLower(s[k0:i])
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		val := ""
		if i < len(s) && s[i] == '=' {
			i++
			for i < len(s) && isSpace(s[i]) {
				i++
			}
			if i < len(s) && (s[i] == '"' || s[i] == '\'') {
				q := s[i]
				i++
				v0 := i
				for i < len(s) && s[i] != q {
					i++
				}
				val = s[v0:i]
				if i < len(s) {
					i++
				}
			} else {
				v0 := i
				for i < len(s) && !isSpace(s[i]) && s[i] != '>' {
					i++
				}
				val = s[v0:i]
			}
		}
		if key != "" {
			attrs = append(attrs, hostAttr{key, html.UnescapeString(val)})
		}
	}
	return name, attrs, len(s)
}

func openTag(name string, attrs []hostAttr, allowed []string, base *url.URL, mediaURL func(string) string) string {
	get := func(k string) string {
		for _, a := range attrs {
			if a.k == k {
				return a.v
			}
		}
		return ""
	}
	var b strings.Builder
	b.WriteString("<" + name)
	put := func(k, v string) { b.WriteString(" " + k + `="` + html.EscapeString(v) + `"`) }
	switch name {
	case "img", "video":
		src := get("data-src") // (GitLab loads its images lazily: src is a placeholder)
		if src == "" {
			src = get("src")
		}
		m := ""
		if abs := resolveURL(base, src); abs != "" {
			m = mediaURL(abs)
		}
		if m == "" {
			if alt := get("alt"); alt != "" && name == "img" {
				return html.EscapeString("[" + alt + "]")
			}
			return ""
		}
		put("src", m)
		if name == "video" {
			put("controls", "")
			put("preload", "metadata")
		}
	case "a":
		if h := get("href"); strings.HasPrefix(h, "#") {
			put("href", "#"+userContentID(h[1:]))
		} else if abs := resolveURL(base, h); abs != "" && !signedMediaLink(abs) {
			put("href", abs)
		}
	case "input": // (a task list's box, read-only)
		if get("type") != "checkbox" {
			return ""
		}
		put("type", "checkbox")
		put("disabled", "")
		if hasAttr(attrs, "checked") {
			put("checked", "")
		}
	}
	for _, k := range allowed {
		if v := get(k); v != "" || (k == "open" && hasAttr(attrs, k)) {
			if k == "id" { // (the page's own ids can't be shadowed)
				v = userContentID(v)
			}
			put(k, v)
		}
	}
	if voidTags[name] {
		b.WriteString(" />")
	} else {
		b.WriteString(">")
	}
	return b.String()
}

// resolveURL is an http(s) or mailto URL made absolute against base, "" for anything else.
func resolveURL(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return ""
		}
		return u.String()
	case "mailto":
		return u.String()
	}
	return ""
}

func userContentID(id string) string {
	if strings.HasPrefix(id, "user-content-") {
		return id
	}
	return "user-content-" + id
}

func hasAttr(attrs []hostAttr, k string) bool {
	for _, a := range attrs {
		if a.k == k {
			return true
		}
	}
	return false
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isSpace(c byte) bool       { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// allowedTags: the tags kept, with the plain attributes each keeps (src, href and a task
// box's are handled in openTag).
var allowedTags = map[string][]string{
	"p": {"align"}, "div": {"align"}, "span": nil, "br": nil, "hr": nil,
	"h1": {"id"}, "h2": {"id"}, "h3": {"id"}, "h4": {"id"}, "h5": {"id"}, "h6": {"id"},
	"strong": nil, "b": nil, "em": nil, "i": nil, "del": nil, "s": nil, "ins": nil, "mark": nil,
	"sup": nil, "sub": nil, "kbd": nil, "code": nil, "pre": nil, "blockquote": nil, "q": nil,
	"ul": nil, "ol": {"start"}, "li": nil, "dl": nil, "dt": nil, "dd": nil,
	"table": nil, "thead": nil, "tbody": nil, "tfoot": nil, "tr": nil, "th": {"align", "colspan", "rowspan"}, "td": {"align", "colspan", "rowspan"},
	"a": {"title"}, "img": {"alt", "title", "width", "height"}, "video": {"width", "height"},
	"details": {"open"}, "summary": nil, "input": nil, "picture": nil, "figure": nil, "figcaption": nil,
}

var voidTags = map[string]bool{"br": true, "hr": true, "img": true, "input": true}

// dropWithContent: tags dropped with everything inside them.
var dropWithContent = map[string]bool{
	"script": true, "style": true, "iframe": true, "object": true, "embed": true, "noscript": true,
	"template": true, "svg": true, "math": true, "form": true, "textarea": true, "select": true,
	"title": true, "head": true, "frameset": true, "frame": true, "applet": true, "button": true,
	"audio": true, "source": true, "track": true, "link": true, "meta": true, "base": true,
}

// voidDrops: dropped tags that have no end tag (nothing after them is skipped).
var voidDrops = map[string]bool{"source": true, "track": true, "link": true, "meta": true, "base": true, "embed": true, "frame": true}
