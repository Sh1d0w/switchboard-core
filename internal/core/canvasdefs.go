package core

import (
	"errors"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A built canvas gives each artboard a hidden copy of the SVG definitions it uses
// (canvasWithDefs): an artboard's <use href="#logo"> can't reach outside its shadow root. On a
// real canvas those copies were half the page (24 artboards, 647 KB of 1.24 MB, the same logo
// and icons again and again), and too far apart for gzip to see the repeats: the page took a
// second to download over a 4 Mbit/s link. So the page is sent with each definition once, in an
// inert <template> at the start of the artboards, and each copy as the list of the definitions
// it holds; canvas.js puts the copies back before anything reads them. What is stored is left
// as it is: this is only how a page is sent (DeflateCanvasDefs), and a page sent back, an edit,
// is put back first (InflateCanvasDefs), byte for byte the page that was sent. A page is sent
// so only when putting it back gives the page itself; one sent back whose marks don't read as
// they were written is not saved at all (read as a page, it would lose its definitions).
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

// canvasEndTag: where the first end tag of name ("</name", in any case) starts in s, -1 for none.
func canvasEndTag(s, name string) int {
	for i := 0; i+2+len(name) <= len(s); i++ {
		if s[i] == '<' && s[i+1] == '/' && strings.EqualFold(s[i+2:i+2+len(name)], name) {
			return i
		}
	}
	return -1
}

// canvasBoardsPart: where the artboards of a built page start (after their start mark) and end
// (at their end mark, or the page's end without one); ok is false for a page without the start.
func canvasBoardsPart(page string) (start, end int, ok bool) {
	i := strings.Index(page, canvasBoardsOpen)
	if i < 0 {
		return 0, 0, false
	}
	start = i + len(canvasBoardsOpen)
	end = len(page)
	if j := strings.Index(page[start:], canvasBoardsEnd); j >= 0 {
		end = start + j
	}
	return start, end, true
}

// DeflateCanvasDefs is a built canvas page as it is sent: each SVG definition the artboards'
// hidden copies hold once, in a <template> right after the artboards' start mark, and each
// copy as the numbers of the definitions it holds. A page with no copies, with a copy from
// before the end marker, that already has any of the marks used here (or a definition that
// would end the <template>), or that InflateCanvasDefs wouldn't give back byte for byte, is
// sent as it is.
func DeflateCanvasDefs(page string) string {
	i, j := strings.Index(page, canvasBoardsOpen), strings.Index(page, canvasBoardsEnd)
	if i < 0 || j < i {
		return page
	}
	// (in the artboards: canvas.js, after them, names these marks itself)
	for _, mark := range []string{"sb-defs-store", "data-sb-refs", "<!--sb-d-->"} {
		if strings.Contains(page[i:j], mark) {
			return page
		}
	}
	// (an entry is an <svg data-sb-d>: the only "data-sb-d…" the artboards may have, in any
	// case and however it is written, is the copies' own data-sb-defs)
	if low := strings.ToLower(page[i:j]); strings.Count(low, "data-sb-d") != strings.Count(low, "data-sb-defs") {
		return page
	}
	start := i + len(canvasBoardsOpen)
	rest := page[start:j]
	var b strings.Builder
	b.Grow(len(rest) / 2)
	var defs []string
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
					// (the browser ends the <template> at the first "</template" it meets
					// outside an SVG <template> of the definition's own: never risked)
					if canvasEndTag(p, "template") >= 0 {
						return page
					}
					at = len(defs)
					index[p] = at
					defs = append(defs, p)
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
	out.Grow(start + b.Len() + len(page) - j + 64*len(defs))
	out.WriteString(page[:start])
	out.WriteString(canvasStoreOpen)
	for _, p := range defs {
		// (each in an <svg> of its own, as each copy was: markup that would end one ends only that one)
		out.WriteString(canvasStoreEntryOpen + p + canvasStoreEntryClose)
	}
	out.WriteString(canvasStoreClose)
	out.WriteString(b.String())
	out.WriteString(page[j:])
	sent := out.String()
	// (only a page that comes back as it was: what is sent must never be the only good copy)
	if back, err := InflateCanvasDefs(sent); err != nil || back != page {
		return page
	}
	return sent
}

// errCanvasDefs: a page sent back in the form DeflateCanvasDefs sends, whose marks don't read
// as it wrote them. It isn't saved: read as a page, its artboards would lose their definitions.
var errCanvasDefs = errors.New(`the canvas's shared SVG definitions don't read as they were sent: leave the <template id="sb-defs-store"> at the start of the artboards and each data-sb-refs="…" as they came (a definition may be edited inside its own <defs>), or open the canvas again and edit that`)

// canvasInflateMax bounds what InflateCanvasDefs writes: a stored page is at most
// store.MaxArtifactSize, and one sent with this build's bar and script a little more. (A page
// sent back names its definitions as often as it likes: a megabyte named a million times.)
const canvasInflateMax = 2 * store.MaxArtifactSize

// InflateCanvasDefs undoes DeflateCanvasDefs: the page that was sent, for a page sent back (an
// edit). A page that isn't in that form (its artboards don't start with the definitions'
// <template>) is returned as it is. One in that form whose marks don't read as
// DeflateCanvasDefs wrote them (an entry or a list changed, a number with no definition), or
// that would come to more than canvasInflateMax, is an error.
func InflateCanvasDefs(page string) (string, error) {
	start, end, ok := canvasBoardsPart(page)
	if !ok || !strings.HasPrefix(page[start:end], canvasStoreOpen) {
		return page, nil
	}
	boards := page[start:end]
	// (the <template> ends where the browser ends it)
	c := canvasEndTag(boards, "template")
	if c < 0 || !strings.HasPrefix(boards[c:], canvasStoreClose) {
		return "", errCanvasDefs
	}
	body := boards[len(canvasStoreOpen):c]
	var defs []string
	for body != "" {
		e := strings.Index(body, canvasStoreEntryClose)
		// (an entry holding another's start lost its end: DeflateCanvasDefs never writes one)
		if e < 0 || !strings.HasPrefix(body, canvasStoreEntryOpen) || strings.Contains(body[len(canvasStoreEntryOpen):e], canvasStoreEntryOpen) {
			return "", errCanvasDefs
		}
		defs = append(defs, body[len(canvasStoreEntryOpen):e])
		body = body[e+len(canvasStoreEntryClose):]
	}
	rest := boards[c+len(canvasStoreClose):]
	tail := page[end:]
	var b strings.Builder
	b.Grow(len(page))
	b.WriteString(page[:start])
	for {
		k := strings.Index(rest, canvasRefsOpen)
		if k < 0 {
			break
		}
		q := strings.Index(rest[k+len(canvasRefsOpen):], `"`)
		if q < 0 || !strings.HasPrefix(rest[k+len(canvasRefsOpen)+q:], canvasRefsClose) {
			return "", errCanvasDefs
		}
		refs := rest[k+len(canvasRefsOpen) : k+len(canvasRefsOpen)+q]
		b.WriteString(rest[:k])
		b.WriteString(canvasCopiesOpen)
		for _, f := range strings.Fields(refs) {
			n, err := strconv.Atoi(f)
			if err != nil || n < 0 || n >= len(defs) {
				return "", errCanvasDefs
			}
			if b.Len()+len(defs[n])+len(rest)+len(tail) > canvasInflateMax {
				return "", errors.New("the canvas is too large with its shared SVG definitions put back")
			}
			b.WriteString(defs[n])
		}
		b.WriteString(canvasCopiesClose)
		rest = rest[k+len(canvasRefsOpen)+q+len(canvasRefsClose):]
	}
	// (a list left over, written another way than it was sent: it would be read as an empty copy)
	if strings.Contains(rest, "data-sb-refs") || strings.Contains(b.String()[start:], "data-sb-refs") {
		return "", errCanvasDefs
	}
	b.WriteString(rest)
	b.WriteString(tail)
	return b.String(), nil
}
