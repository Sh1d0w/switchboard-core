package core

import (
	"strconv"
	"strings"
)

// A built canvas gives each artboard a hidden copy of the SVG definitions it uses
// (canvasWithDefs): an artboard's <use href="#logo"> can't reach outside its shadow root. On a
// real canvas those copies were half the page (24 artboards, 647 KB of 1.24 MB, the same logo
// and icons again and again), and too far apart for gzip to see the repeats: the page took a
// second to download over a 4 Mbit/s link. So the page is sent with each definition once, in an
// inert <template> at the start of the artboards, and each copy as the list of the definitions
// it holds; canvas.js puts the copies back before anything reads them. What is stored is left
// as it is: this is only how a page is sent (DeflateCanvasDefs), and a page sent back, an edit,
// is put back first (InflateCanvasDefs), byte for byte the page that was sent.
const (
	canvasStoreOpen       = `<template id="sb-defs-store">`
	canvasStoreClose      = `</template>`
	canvasStoreEntryOpen  = `<svg data-sb-d><defs>`
	canvasStoreEntryClose = `</defs></svg><!--sb-d-->`
	canvasRefsOpen        = `<svg aria-hidden="true" data-sb-defs data-sb-refs="`
	canvasRefsClose       = `" style="position:absolute;width:0;height:0;overflow:hidden"><defs></defs><!--/sb-defs--></svg>`
)

// canvasTopDefs splits a copy's definitions into its top-level elements (canvasWithDefs wrote
// them one after another); ok is false when they don't make up the whole copy exactly.
func canvasTopDefs(inner string) (parts []string, ok bool) {
	defs, order := canvasDefs(inner)
	pos := 0
	for _, id := range order { // (in the order they come: one inside another starts after it)
		if d := defs[id]; d != "" && strings.HasPrefix(inner[pos:], d) {
			parts = append(parts, d)
			pos += len(d)
		}
	}
	return parts, len(parts) > 0 && pos == len(inner)
}

// DeflateCanvasDefs is a built canvas page as it is sent: each SVG definition the artboards'
// hidden copies hold once, in a <template> right after the artboards' start mark, and each
// copy as the numbers of the definitions it holds. A page with no copies, with a copy from
// before the end marker, or that already has any of the marks used here, is sent as it is.
func DeflateCanvasDefs(page string) string {
	i, j := strings.Index(page, canvasBoardsOpen), strings.Index(page, canvasBoardsEnd)
	if i < 0 || j < i {
		return page
	}
	// (in the artboards: canvas.js, after them, names these marks itself)
	// ("<svg data-sb-d>": every copy's data-sb-defs starts as data-sb-d)
	for _, mark := range []string{"sb-defs-store", "data-sb-refs", "<svg data-sb-d>", "<!--sb-d-->"} {
		if strings.Contains(page[i:j], mark) {
			return page
		}
	}
	start := i + len(canvasBoardsOpen)
	rest := page[start:j]
	var b strings.Builder
	b.Grow(len(rest) / 2)
	var store []string
	index := map[string]int{}
	n := 0
	for {
		k := strings.Index(rest, canvasCopiesOpen)
		if k < 0 {
			b.WriteString(rest)
			break
		}
		end := strings.Index(rest[k:], canvasCopiesClose)
		if end < 0 {
			return page
		}
		inner := rest[k+len(canvasCopiesOpen) : k+end]
		if strings.Contains(inner, canvasCopiesOpen) { // (a copy from before the end marker)
			return page
		}
		b.WriteString(rest[:k])
		if parts, ok := canvasTopDefs(inner); ok {
			refs := make([]string, len(parts))
			for x, p := range parts {
				at, seen := index[p]
				if !seen {
					at = len(store)
					index[p] = at
					store = append(store, p)
				}
				refs[x] = strconv.Itoa(at)
			}
			b.WriteString(canvasRefsOpen + strings.Join(refs, " ") + canvasRefsClose)
			n++
		} else {
			b.WriteString(rest[k : k+end+len(canvasCopiesClose)])
		}
		rest = rest[k+end+len(canvasCopiesClose):]
	}
	if n == 0 {
		return page
	}
	var out strings.Builder
	out.Grow(start + b.Len() + len(page) - j + 64*len(store))
	out.WriteString(page[:start])
	out.WriteString(canvasStoreOpen)
	for _, p := range store {
		// (each in an <svg> of its own, as each copy was: markup that would end one ends only that one)
		out.WriteString(canvasStoreEntryOpen + p + canvasStoreEntryClose)
	}
	out.WriteString(canvasStoreClose)
	out.WriteString(b.String())
	out.WriteString(page[j:])
	return out.String()
}

// InflateCanvasDefs undoes DeflateCanvasDefs: the page that was sent, for a page sent back (an
// edit). Anything else, or a page whose marks don't read as DeflateCanvasDefs wrote them, is
// returned as it is (and goes through the checks like any page).
func InflateCanvasDefs(page string) string {
	i := strings.Index(page, canvasBoardsOpen)
	if i < 0 || !strings.HasPrefix(page[i+len(canvasBoardsOpen):], canvasStoreOpen) {
		return page
	}
	start := i + len(canvasBoardsOpen)
	c := strings.Index(page[start:], canvasStoreClose)
	if c < 0 {
		return page
	}
	body := page[start+len(canvasStoreOpen) : start+c]
	var store []string
	for body != "" {
		e := strings.Index(body, canvasStoreEntryClose)
		// (an entry holding another's start lost its end: DeflateCanvasDefs never writes one)
		if e < 0 || !strings.HasPrefix(body, canvasStoreEntryOpen) || strings.Contains(body[len(canvasStoreEntryOpen):e], canvasStoreEntryOpen) {
			return page
		}
		store = append(store, body[len(canvasStoreEntryOpen):e])
		body = body[e+len(canvasStoreEntryClose):]
	}
	rest := page[start+c+len(canvasStoreClose):]
	var b strings.Builder
	b.Grow(len(page) * 2)
	b.WriteString(page[:start])
	for {
		k := strings.Index(rest, canvasRefsOpen)
		if k < 0 {
			b.WriteString(rest)
			break
		}
		q := strings.Index(rest[k+len(canvasRefsOpen):], `"`)
		if q < 0 || !strings.HasPrefix(rest[k+len(canvasRefsOpen)+q:], canvasRefsClose) {
			return page
		}
		refs := rest[k+len(canvasRefsOpen) : k+len(canvasRefsOpen)+q]
		b.WriteString(rest[:k])
		b.WriteString(canvasCopiesOpen)
		for _, f := range strings.Fields(refs) {
			n, err := strconv.Atoi(f)
			if err != nil || n < 0 || n >= len(store) {
				return page
			}
			b.WriteString(store[n])
		}
		b.WriteString(canvasCopiesClose)
		rest = rest[k+len(canvasRefsOpen)+q+len(canvasRefsClose):]
	}
	return b.String()
}
