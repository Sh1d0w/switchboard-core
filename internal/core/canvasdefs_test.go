package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The artboards' copies of the definitions they share go once: the page sent holds each
// definition once, and a page sent back is the page that was sent, byte for byte.
const canvasDefsSrc = `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>T</title>
<style id="design">.card{color:red}</style>
</head><body>
<svg style="display:none"><symbol id="i-speed" viewBox="0 0 24 24"><path fill="url(#g1)" d="M1 1h2"/></symbol><linearGradient id="g1"><stop offset="0"/></linearGradient><symbol id="i-logo"><circle r="2"/></symbol></svg>
<section class="artboard" data-artboard="A" data-title="A · One"><div data-region="A1" data-label="Nav"><svg><use href="#i-speed"/></svg><svg><use href="#i-logo"/></svg></div></section>
<section class="artboard" data-artboard="B" data-title="B · Two"><div data-region="B1" data-label="Nav"><svg><use href="#i-logo"/></svg></div></section>
<section class="artboard" data-artboard="C" data-title="C · Three"><div data-region="C1" data-label="Nav"><svg><use href="#i-speed"/></svg></div></section>
</body></html>`

func TestCanvasDefsSentOnce(t *testing.T) {
	src := canvasDefsSrc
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
	if back, err := InflateCanvasDefs(sent); err != nil || back != page {
		t.Errorf("put back, it isn't the page (%v):\n%s\n----\n%s", err, back, page)
	}
	// an edit of the page sent saves as the page itself would: the page that is stored, byte
	// for byte, when nothing was changed
	want, c1, r1, e1 := UserCanvasPage(page, "")
	got, c2, r2, e2 := UserCanvasPage(sent, "")
	if c1 != 2 || c2 != 2 || r1 != "" || r2 != "" || e1 != nil || e2 != nil || got != want {
		t.Errorf("an edit of the page sent saves differently (canvas %d/%d, refused %q/%q, %v/%v)", c1, c2, r1, r2, e1, e2)
	}
	if got != page {
		t.Error("the page sent, saved unchanged, isn't the page that was stored")
	}
	// a definition edited where it is sent (once) reaches every artboard that has it
	edited, c3, r3, e3 := UserCanvasPage(strings.Replace(sent, `<circle r="2"/>`, `<circle r="3"/>`, 1), "")
	if c3 != 2 || r3 != "" || e3 != nil || strings.Count(edited, `<circle r="3"/>`) != 2 || strings.Contains(edited, `<circle r="2"/>`) {
		t.Errorf("a definition edited in the page sent: canvas %d, refused %q, %v", c3, r3, e3)
	}
	// sent twice: unchanged the second time (the marks are there already)
	if again := DeflateCanvasDefs(sent); again != sent {
		t.Error("a page sent deflates again")
	}
	// a page without copies, or not a canvas, is sent as it is, and read back as it is
	for _, p := range []string{"<p>hi</p>", expandCanvas(strings.Replace(strings.Replace(src, `<use href="#i-speed"/>`, "", -1), `<use href="#i-logo"/>`, "", -1))} {
		if DeflateCanvasDefs(p) != p {
			t.Errorf("changed a page with nothing to share: %.80q", p)
		}
		if back, err := InflateCanvasDefs(p); err != nil || back != p {
			t.Errorf("a page that wasn't sent so was read as one: %v", err)
		}
	}
}

// A page sent back whose marks don't read as they were written is not saved at all: read as
// a page, its artboards would lose their definitions (the lists look like empty copies).
func TestCanvasDefsBrokenMarksAreAnError(t *testing.T) {
	page := expandCanvas(canvasDefsSrc)
	sent := DeflateCanvasDefs(page)
	if sent == page {
		t.Fatal("nothing deflated")
	}
	for name, broken := range map[string]string{
		"an entry without its end":       strings.Replace(sent, canvasStoreEntryClose, "", 1),
		"a number with no definition":    strings.Replace(sent, canvasRefsOpen+"0", canvasRefsOpen+"99", 1),
		"a number that isn't one":        strings.Replace(sent, canvasRefsOpen+"0", canvasRefsOpen+"x", 1),
		"a list written another way":     strings.Replace(sent, canvasRefsOpen, `<svg data-sb-defs data-sb-refs="`, 1),
		"a list without its end":         strings.Replace(sent, canvasRefsClose, `"></svg>`, 1),
		"the store without its end":      strings.Replace(sent, canvasStoreClose, "", 1),
		"the store ended early":          strings.Replace(sent, canvasStoreEntryOpen, "</TEMPLATE>"+canvasStoreEntryOpen, 1),
		"text between the store entries": strings.Replace(sent, canvasStoreEntryClose, canvasStoreEntryClose+"x", 1),
	} {
		if broken == sent {
			t.Fatalf("%s: the test changed nothing", name)
		}
		if back, err := InflateCanvasDefs(broken); err == nil {
			t.Errorf("%s: read (%d bytes)", name, len(back))
		}
		if _, canvas, _, err := UserCanvasPage(broken, ""); err == nil {
			t.Errorf("%s: saved (canvas %d)", name, canvas)
		}
	}
	// the store taken out whole: no page in that form any more, checked as any page (its
	// artboards draw what nothing defines: saved as a plain page, saying why)
	gone := strings.Replace(sent, sent[strings.Index(sent, canvasStoreOpen):strings.Index(sent, canvasStoreClose)+len(canvasStoreClose)], "", 1)
	if _, canvas, refused, err := UserCanvasPage(gone, ""); err != nil || canvas != 0 || refused == "" {
		t.Errorf("the store removed: canvas %d, refused %q, %v", canvas, refused, err)
	}
}

// A page sent back may name a definition as often as it likes: what is put back is bounded.
func TestCanvasDefsInflateIsBounded(t *testing.T) {
	page := expandCanvas(canvasDefsSrc)
	sent := DeflateCanvasDefs(page)
	if sent == page {
		t.Fatal("nothing deflated")
	}
	big := strings.Replace(sent, `<circle r="2"/>`, `<circle r="2"/><path d="`+strings.Repeat("M0 0h1", 20<<10)+`"/>`, 1)
	if back, err := InflateCanvasDefs(big); err != nil || len(back) < 200<<10 {
		t.Fatalf("a large definition named twice: %d bytes, %v", len(back), err)
	}
	// the large one (the second definition) named 64 times more: eight megabytes put back
	all := strings.Replace(big, canvasRefsOpen+"0", canvasRefsOpen+strings.Repeat("1 ", 64)+"0", 1)
	if all == big || len(all) > store.MaxArtifactSize {
		t.Fatalf("the test's page is %d bytes: it should differ, and fit a request", len(all))
	}
	if back, err := InflateCanvasDefs(all); err == nil {
		t.Errorf("a definition named 64 times was put back: %d bytes", len(back))
	}
	if _, _, _, err := UserCanvasPage(all, ""); err == nil {
		t.Error("and saved")
	}
}

// What can't be sent once safely is sent as it is: a definition that would end the
// <template>, an artboard that has the marks itself (an agent's own markup, which canvas.js
// then must not take for the server's: it reads the store only where the server puts it).
func TestCanvasDefsNotSentWhenUnsafe(t *testing.T) {
	for name, src := range map[string]string{
		"a definition with </template>": strings.Replace(canvasDefsSrc, `<circle r="2"/>`, `<desc>a </Template > b</desc><circle r="2"/>`, 1),
		"an artboard with a store":      strings.Replace(canvasDefsSrc, `<div data-region="B1" data-label="Nav">`, `<div data-region="B1" data-label="Nav"><template id="sb-defs-store"><svg data-sb-d><defs><symbol id="x"/></defs></svg></template>`, 1),
		"an artboard with a list":       strings.Replace(canvasDefsSrc, `<div data-region="B1" data-label="Nav">`, `<div data-region="B1" data-label="Nav"><svg data-sb-defs data-sb-refs="0 0 0"><defs></defs></svg>`, 1),
		"an entry written another way":  strings.Replace(canvasDefsSrc, `<div data-region="B1" data-label="Nav">`, `<div data-region="B1" data-label="Nav"><svg DATA-SB-D=""></svg>`, 1),
	} {
		page := expandCanvas(src)
		if strings.Count(page, canvasCopiesOpen) < 2 {
			t.Fatalf("%s: the page has no copies to share", name)
		}
		if DeflateCanvasDefs(page) != page {
			t.Errorf("%s: sent with its definitions once", name)
		}
		// and sent back as it is, it is read as the page it is
		if back, err := InflateCanvasDefs(page); err != nil || back != page {
			t.Errorf("%s: sent back, it didn't read as it is: %v", name, err)
		}
	}
}

// The server's own pages (the apps' test pages) come back byte for byte.
func TestCanvasDefsFixturesRoundTrip(t *testing.T) {
	for _, f := range []string{"server-canvas.html", "readme-canvas-v2.html"} {
		b, err := os.ReadFile(filepath.Join("testdata", f))
		if err != nil {
			t.Fatal(err)
		}
		page := string(b)
		sent := DeflateCanvasDefs(page)
		if back, err := InflateCanvasDefs(sent); err != nil || back != page {
			t.Errorf("%s: put back, it isn't the page (%v)", f, err)
		}
		if _, hosted := CanvasServe(sent); !hosted {
			t.Errorf("%s: the page sent isn't hosted", f)
		}
		t.Logf("%s: %d bytes stored, %d sent", f, len(page), len(sent))
	}
}
