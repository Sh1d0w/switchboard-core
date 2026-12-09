package core

import (
	"strings"
	"testing"
)

// The artboards' copies of the definitions they share go once: the page sent holds each
// definition once, and a page sent back is the page that was sent, byte for byte.
func TestCanvasDefsSentOnce(t *testing.T) {
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title>
<style id="design">.card{color:red}</style>
</head><body>
<svg style="display:none"><symbol id="i-speed" viewBox="0 0 24 24"><path fill="url(#g1)" d="M1 1h2"/></symbol><linearGradient id="g1"><stop offset="0"/></linearGradient><symbol id="i-logo"><circle r="2"/></symbol></svg>
<section class="artboard" data-artboard="A" data-title="A · One"><div data-region="A1" data-label="Nav"><svg><use href="#i-speed"/></svg><svg><use href="#i-logo"/></svg></div></section>
<section class="artboard" data-artboard="B" data-title="B · Two"><div data-region="B1" data-label="Nav"><svg><use href="#i-logo"/></svg></div></section>
<section class="artboard" data-artboard="C" data-title="C · Three"><div data-region="C1" data-label="Nav"><svg><use href="#i-speed"/></svg></div></section>
</body></html>`
	if p := checkCanvas(src); p != "" {
		t.Fatalf("check: %s", p)
	}
	page := expandCanvas(src)
	if n := strings.Count(page, `<symbol id="i-logo"`); n != 2 {
		t.Fatalf("built: %d logos, want a copy in A and B", n)
	}
	sent := DeflateCanvasDefs(page)
	if sent == page {
		t.Fatal("nothing deflated")
	}
	for _, def := range []string{`<symbol id="i-logo"`, `<symbol id="i-speed"`, `<linearGradient id="g1"`} {
		if n := strings.Count(sent, def); n != 1 {
			t.Errorf("%s sent %d times, want once", def, n)
		}
	}
	if !strings.Contains(sent, canvasBoardsOpen+canvasStoreOpen+canvasStoreEntryOpen) || strings.Count(sent, canvasRefsOpen) != 3 {
		t.Errorf("not the shape canvas.js reads:\n%s", sent)
	}
	// still a page the server serves as hosted (its start and its script are untouched)
	if _, hosted := CanvasServe(sent); !hosted {
		t.Error("the page sent isn't hosted any more")
	}
	if back := InflateCanvasDefs(sent); back != page {
		t.Errorf("put back, it isn't the page:\n%s\n----\n%s", back, page)
	}
	// an edit of the page sent saves as the page itself would
	want, c1, r1 := UserCanvasPage(page, "")
	got, c2, r2 := UserCanvasPage(sent, "")
	if c1 != 2 || c2 != 2 || r1 != "" || r2 != "" || got != want {
		t.Errorf("an edit of the page sent saves differently (canvas %d/%d, refused %q/%q)", c1, c2, r1, r2)
	}
	// sent twice: unchanged the second time (the marks are there already)
	if again := DeflateCanvasDefs(sent); again != sent {
		t.Error("a page sent deflates again")
	}
	// a page without copies, or not a canvas, is sent as it is
	for _, p := range []string{"<p>hi</p>", expandCanvas(strings.Replace(strings.Replace(src, `<use href="#i-speed"/>`, "", -1), `<use href="#i-logo"/>`, "", -1))} {
		if DeflateCanvasDefs(p) != p {
			t.Errorf("changed a page with nothing to share: %.80q", p)
		}
	}
	// marks that don't read as the server wrote them are left alone (and checked as any page)
	broken := strings.Replace(sent, canvasStoreEntryClose, "", 1)
	if InflateCanvasDefs(broken) != broken {
		t.Error("a broken store was read")
	}
	outOfRange := strings.Replace(sent, canvasRefsOpen+"0", canvasRefsOpen+"99", 1)
	if InflateCanvasDefs(outOfRange) != outOfRange {
		t.Error("a reference to no definition was read")
	}
}
