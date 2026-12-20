package runner

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The document tools (bin/sbdoc, the documents skill's commands) and the look at a document before
// attach (document.ts), run where the chat image's tools are (LibreOffice, poppler, qpdf,
// python-docx, pypdf, ImageMagick, ffmpeg, the renderer; there a missing one fails, elsewhere it skips): a Word file and a deck
// made from Markdown, read back, laid out by LibreOffice and drawn; text replaced across runs;
// slides duplicated, deleted and reordered, the results still opened by LibreOffice; a PDF form
// filled; PDFs merged with qpdf; a web page printed; the user's attachment left as it was; a
// damaged file refused; and attach: an unseen document comes back as a sheet of its pages, then
// goes; a blank page is refused once; a model without vision gets no look. And what a document from
// anywhere must not be able to do: make LibreOffice fetch an address, unpack without end, pass a
// file name as an option, leave LibreOffice running or its files behind when the look is stopped,
// or keep attach from ever sending (a file the tools can't open goes on the second attach, one
// with a password at once). A deck is changed with python-pptx as the skill shows (a picture, a
// table, a chart and its data, a text box, notes), and sbdoc's decks open in it.
func TestDocuments(t *testing.T) {
	needImage(t, "SB_TEST_DOCUMENTS", "node", "soffice", "pdftoppm", "pdftotext", "pdfinfo", "qpdf", "python3", "ffmpeg", "fc-match", renderer)
	node := "node"
	if err := exec.Command("python3", "-I", "-c", "import docx, lxml, pypdf, pptx").Run(); err != nil {
		if chatImage() {
			t.Fatal("python3-docx, python3-lxml, python3-pypdf or python-pptx is missing from the chat image")
		}
		t.Skip("python3-docx, python3-lxml, python3-pypdf or python-pptx is not installed (they are in the chat image)")
	}
	work := t.TempDir()
	sbdoc := mustAbs(t, "bin/sbdoc")
	sb := func(args ...string) (string, error) {
		cmd := exec.Command("python3", append([]string{"-I", sbdoc}, args...)...)
		cmd.Dir = work
		cmd.Env = append(noBrowserEnv(t), "SB_WORK_DIR="+work, "HOME="+work)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := sb(args...)
		if err != nil {
			t.Fatalf("sbdoc %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	has := func(what, out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: no %q in:\n%s", what, w, out)
			}
		}
	}
	pages := func(pdf string) int {
		t.Helper()
		out := must("info", pdf)
		m := regexp.MustCompile(`(\d+) pages?`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no page count: %s", out)
		}
		var n int
		fmt.Sscan(m[1], &n)
		return n
	}
	write := func(name, s string) string {
		p := filepath.Join(work, name)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if b, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=0x3366cc:s=640x360", "-frames:v", "1",
		filepath.Join(work, "chart.png")).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, b)
	}

	// Word from Markdown, and back
	write("report.md", "# Quarterly report\n\n## Summary\n\nRevenue grew **12%** to *4.2M*, see [the dashboard](https://example.com).\n\n"+
		"- North: up 8%\n  - Retail\n- South: up 15%\n\n1. First\n2. Second\n\n"+
		"| Region | Revenue | Change |\n|---|---:|:---:|\n| North | 1.9M | +8% |\n| South | 2.3M | +15% |\n\n![Chart](chart.png)\n\n---\n\n"+
		"## Appendix\n\n> Numbers are unaudited.\n\n```\nprint(\"hi\")\n```\n")
	has("docx", must("docx", "report.md"), "Wrote "+filepath.Join(work, "report.docx"))
	text := must("text", "report.docx")
	has("docx text", text, "# Quarterly report", "Summary", "Revenue grew 12% to 4.2M, see the dashboard", "- North: up 8%", "  - Retail",
		"1. First", "| North | 1.9M | +8% |", "Numbers are unaudited", `print("hi")`)
	has("docx info", must("info", "report.docx"), "Word document, 2 pages", "1 table", "1 picture", "Outline:")

	// a deck from Markdown, and back
	write("deck.md", "# Launch plan\nQ3 2026, product team\n\n## Why now\n- Customers asked for it\n- Competitors are close\n  - Two shipped last month\n"+
		"Notes: Mention the survey.\n\n## The numbers\n| Metric | Q2 | Q3 |\n|---|---:|---:|\n| Users | 1,200 | 2,000 |\n\n"+
		"## Look\n- Clean\n- Calm\n\n![Mock](chart.png)\n")
	has("pptx", must("pptx", "deck.md"), "deck.pptx: 4 slides")
	text = must("text", "deck.pptx")
	has("pptx text", text, "--- Slide 1 (Title Slide) ---", "# Launch plan", "Q3 2026, product team", "# Why now", "- Customers asked for it",
		"  - Two shipped last month", "Notes: Mention the survey.", "| Users | 1,200 | 2,000 |", "[picture: Mock]")
	has("pptx info", must("info", "deck.pptx"), "4 slides", "16:9", "2. Why now [notes]")
	has("pptx as pdf", must("pdf", "deck.pptx"), "deck.pdf: 4 pages")
	if n := pages(filepath.Join(work, "deck.pdf")); n != 4 {
		t.Errorf("deck.pdf has %d pages", n)
	}
	var look struct {
		OK       bool
		Pages    int
		Unit     string
		Image    string
		Problems []string
		Notes    []string
	}
	lookOut := strings.Split(strings.TrimSpace(must("look", "deck.pptx", "--json")), "\n")
	if err := json.Unmarshal([]byte(lookOut[len(lookOut)-1]), &look); err != nil {
		t.Fatal(err)
	}
	if !look.OK || look.Pages != 4 || look.Unit != "slide" || len(look.Problems) > 0 {
		t.Errorf("look at the deck: %+v", look)
	}
	if st, err := os.Stat(look.Image); err != nil || st.Size() < 5000 {
		t.Errorf("no sheet of the slides: %v", err)
	}
	has("one slide", must("look", "deck.pptx", "--pages", "2"), "Slide 2 at full size")
	// a part of a page (what a comment on a part names): the table's rows on slide 3, not its title
	box := must("text", "deck.pptx", "--pages", "3", "--box", "0,0.3,1,0.6")
	has("a part of a slide", box, "--- Slide 3, the part 0% from the left, 30% from the top", "Users")
	if strings.Contains(box, "The numbers") {
		t.Errorf("the box took the slide's title too: %s", box)
	}
	if out, err := sb("text", "deck.pptx", "--box", "0,0,1,1"); err == nil || !strings.Contains(out, "give that slide with --pages") {
		t.Errorf("a box without its page: %v %s", err, out)
	}
	has("a font missing here", must("pptx", "deck.md", "-o", "aptos.pptx", "--font", "Aptos", "--theme", "dark"), "4 slides")
	has("a font missing here", must("look", "aptos.pptx"), "Aptos")

	// text replaced, its formatting kept; across runs too
	has("replace in a deck", must("replace", "deck.pptx", "--find", "Customers asked for it", "--with", "Customers keep asking"), "Replaced")
	has("replaced", must("text", "deck.pptx"), "- Customers keep asking")
	has("replace in Word", must("replace", "report.docx", "--find", "grew 12% to", "--with", "rose 12% to", "--find", "North", "--with", "Nord"), "(1×)", "(2×)")
	has("replaced", must("text", "report.docx"), "Revenue rose 12% to 4.2M", "- Nord: up 8%", "| Nord | 1.9M")
	if out, err := sb("replace", "report.docx", "--find", "nowhere to be found", "--with", "x"); err == nil || !strings.Contains(out, "none of the text was found") {
		t.Errorf("a find that isn't there: %v %s", err, out)
	}
	has("Word after replace", must("pdf", "report.docx", "-o", "report2.pdf"), "2 pages")

	// slides
	has("duplicate", must("slides", "deck.pptx", "--duplicate", "2", "-o", "dup.pptx"), "5 slides")
	text = must("text", "dup.pptx")
	if strings.Count(text, "# Why now") != 2 || !strings.Contains(text, "--- Slide 3 (Title and Content) ---\n# Why now") {
		t.Errorf("duplicated slide 2: %s", text)
	}
	// the copy's text changes, not the slide it was copied from
	must("replace", "dup.pptx", "--pages", "3", "--find", "Why now", "--with", "Why this year")
	text = must("text", "dup.pptx")
	has("replace in one slide", text, "--- Slide 2 (Title and Content) ---\n# Why now", "--- Slide 3 (Title and Content) ---\n# Why this year")
	has("delete", must("slides", "dup.pptx", "--delete", "1,5", "-o", "del.pptx"), "3 slides")
	has("deleted", must("text", "del.pptx"), "--- Slide 1 (Title and Content) ---\n# Why now")
	has("order", must("slides", "deck.pptx", "--order", "4,3,2,1", "-o", "rev.pptx"), "4 slides")
	has("reordered", must("text", "rev.pptx", "--pages", "1"), "# Look")
	for _, f := range []string{"dup.pptx", "del.pptx", "rev.pptx"} {
		want := map[string]int{"dup.pptx": 5, "del.pptx": 3, "rev.pptx": 4}[f]
		pdf := strings.TrimSuffix(f, ".pptx") + ".pdf"
		must("pdf", f)
		if n := pages(filepath.Join(work, pdf)); n != want {
			t.Errorf("%s through LibreOffice: %d pages, want %d", f, n, want)
		}
	}
	if out, err := sb("slides", "deck.pptx", "--order", "1,2"); err == nil || !strings.Contains(out, "every slide once") {
		t.Errorf("an order that drops slides: %v %s", err, out)
	}
	has("convert", must("convert", "deck.pptx", "--to", "odp"), "deck.odp")
	has("odp text", must("text", "deck.odp"), "# Why now")

	// "Note:" is a slide's own text; "Notes:" its speaker notes. A picture named for another format
	// than it is goes in as what it is.
	os.WriteFile(filepath.Join(work, "pic.jpe"), []byte(mustRead(t, filepath.Join(work, "chart.png"))), 0o644)
	write("note.md", "## Prices\n- From 9 EUR\n\nNote: prices exclude VAT.\n\n![Chart](pic.jpe)\n\nNotes: Say the VAT rate.\n")
	has("a deck with a note", must("pptx", "note.md", "-o", "my deck (v2).pptx"), "1 slide", "sbdoc look 'my deck (v2).pptx'")
	text = must("text", "my deck (v2).pptx")
	has("a note on the slide", text, "Note: prices exclude VAT.", "Notes: Say the VAT rate.", "[picture: Chart]")
	if i, j := strings.Index(text, "Note: prices"), strings.Index(text, "Notes: Say"); i < 0 || j < i {
		t.Errorf("the slide's note went into the speaker notes: %s", text)
	}
	if out, err := exec.Command("unzip", "-l", filepath.Join(work, "my deck (v2).pptx")).CombinedOutput(); err != nil || !strings.Contains(string(out), "ppt/media/image1.png") {
		t.Errorf("a PNG named .jpe isn't stored as a PNG: %v %s", err, out)
	}
	has("a name with spaces", must("look", "my deck (v2).pptx"), "1 slide", "Slide 1 at full size")
	// a file named like an option is a file
	os.WriteFile(filepath.Join(work, "-o.pdf"), []byte(mustRead(t, filepath.Join(work, "deck.pdf"))), 0o644)
	has("a file named like an option", must("text", "--pages", "2", "--", "-o.pdf"), "Why now")
	has("a file named like an option", must("look", "--", "-o.pdf"), "4 pages")

	// python-pptx, as the skill shows it: a picture, a table, a text box, notes and a chart on a
	// slide of sbdoc's deck, then new numbers into the chart; sbdoc reads the result and
	// LibreOffice draws it
	write("edit.py", `
from pptx import Presentation
from pptx.chart.data import CategoryChartData
from pptx.enum.chart import XL_CHART_TYPE
from pptx.util import Inches, Pt

p = Presentation("deck.pptx")
assert len(p.slides) == 4, len(p.slides)
assert p.slides[1].notes_slide.notes_text_frame.text == "Mention the survey.", p.slides[1].notes_slide.notes_text_frame.text
s = p.slides[3]
s.shapes.add_picture("chart.png", Inches(7), Inches(4.6), width=Inches(2))
t = s.shapes.add_table(2, 2, Inches(0.6), Inches(4.6), Inches(5), Inches(1)).table
t.cell(0, 0).text, t.cell(0, 1).text = "Region", "Q3"
t.cell(1, 0).text, t.cell(1, 1).text = "North", "2.4M"
box = s.shapes.add_textbox(Inches(0.6), Inches(6.0), Inches(8), Inches(0.4))
box.text_frame.text = "Source: finance, October"
box.text_frame.paragraphs[0].runs[0].font.size = Pt(12)
s.notes_slide.notes_text_frame.text = "Say where the numbers come from."
data = CategoryChartData()
data.categories = ["Q1", "Q2"]
data.add_series("Revenue", (1.9, 2.1))
s2 = p.slides[2]
s2.shapes.add_chart(XL_CHART_TYPE.COLUMN_CLUSTERED, Inches(7), Inches(3.5), Inches(5), Inches(3), data)
p.save("edited.pptx")

p = Presentation("edited.pptx")
data = CategoryChartData()
data.categories = ["Q1", "Q2", "Q3"]
data.add_series("Revenue", (1.9, 2.1, 2.4))
charts = [sh for sh in p.slides[2].shapes if sh.has_chart]
assert len(charts) == 1, charts
charts[0].chart.replace_data(data)
assert list(charts[0].chart.plots[0].categories) == ["Q1", "Q2", "Q3"]
assert tuple(charts[0].chart.plots[0].series[0].values) == (1.9, 2.1, 2.4)
p.save("edited.pptx")
`)
	py := exec.Command("python3", "-I", "edit.py")
	py.Dir = work
	if b, err := py.CombinedOutput(); err != nil {
		t.Fatalf("python-pptx: %v\n%s", err, b)
	}
	text = must("text", "edited.pptx")
	has("python-pptx's edit", text, "| North | 2.4M |", "Source: finance, October", "Notes: Say where the numbers come from.", "[chart or other object]",
		"Notes: Mention the survey.", "# Look")
	if strings.Count(text, "[picture") != 2 {
		t.Errorf("the picture python-pptx added: %s", text)
	}
	has("python-pptx's deck through LibreOffice", must("pdf", "edited.pptx"), "edited.pdf: 4 pages")
	has("python-pptx's deck looked at", must("look", "edited.pptx"), "4 slides")
	// sbdoc still changes it
	has("slides of python-pptx's deck", must("slides", "edited.pptx", "--duplicate", "4", "-o", "edited2.pptx"), "5 slides")

	// PowerPoint's sections list slides too: a deleted slide leaves its section, a copy joins its slide's
	write("sections.py", `
import sys, zipfile, re
src, dst = sys.argv[1], sys.argv[2]
zin = zipfile.ZipFile(src)
with zipfile.ZipFile(dst, "w", zipfile.ZIP_DEFLATED) as z:
    for i in zin.infolist():
        d = zin.read(i.filename)
        if i.filename == "ppt/presentation.xml":
            x = d.decode()
            ids = re.findall(r'<p:sldId id="(\d+)"', x)
            sec = ('<p:extLst><p:ext uri="{521415D9-36F7-43E2-AB2F-B90AF26B5E84}"><p14:sectionLst xmlns:p14="http://schemas.microsoft.com/office/powerpoint/2010/main">'
                   '<p14:section name="All" id="{6A7E8F6B-1C1D-4E7A-9B1A-0C5F7D3E2A11}"><p14:sldIdLst>' + "".join('<p14:sldId id="%s"/>' % i for i in ids) +
                   '</p14:sldIdLst></p14:section></p14:sectionLst></p:ext></p:extLst>')
            d = x.replace("</p:presentation>", sec + "</p:presentation>").encode()
        z.writestr(i, d)
`)
	write("sectionids.py", `
import sys, zipfile, re
x = zipfile.ZipFile(sys.argv[1]).read("ppt/presentation.xml").decode()
print("slides", ",".join(re.findall(r'<p:sldId id="(\d+)"', x)), "section", ",".join(re.findall(r'<p14:sldId id="(\d+)"', x)))
`)
	pyrun := func(args ...string) string {
		t.Helper()
		c := exec.Command("python3", append([]string{"-I"}, args...)...)
		c.Dir = work
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("python3 %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	pyrun("sections.py", "deck.pptx", "sections.pptx")
	has("a deck with sections", pyrun("sectionids.py", "sections.pptx"), "slides 256,257,258,259 section 256,257,258,259")
	must("slides", "sections.pptx", "--delete", "2", "-o", "sections-del.pptx")
	has("a deleted slide leaves its section", pyrun("sectionids.py", "sections-del.pptx"), "slides 256,258,259 section 256,258,259")
	must("slides", "sections.pptx", "--duplicate", "1", "-o", "sections-dup.pptx")
	has("a copy joins its slide's section", pyrun("sectionids.py", "sections-dup.pptx"), "slides 256,260,257,258,259 section 256,260,257,258,259")
	has("the deck with sections through LibreOffice", must("pdf", "sections-dup.pptx"), "5 pages")

	// what a document from anywhere can't do
	// (1) make LibreOffice fetch an address: a picture linked from a web address in an .odt, and in
	// a web page converted by LibreOffice
	var fetched atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// (connections, not requests: an https link fails its handshake here and still counts)
	srv := &http.Server{Handler: http.NotFoundHandler(), ConnState: func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			fetched.Add(1)
		}
	}}
	go srv.Serve(ln)
	defer srv.Close()
	addr := "http://" + ln.Addr().String()
	saddr := "https://" + ln.Addr().String()
	// (a chat's no_proxy names loopback: LibreOffice's dead proxy alone isn't what holds)
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	write("link.odt", `<?xml version="1.0" encoding="UTF-8"?>
<office:document xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0" xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0" xmlns:xlink="http://www.w3.org/1999/xlink" xmlns:svg="urn:oasis:names:tc:opendocument:xmlns:svg-compatible:1.0" office:version="1.3" office:mimetype="application/vnd.oasis.opendocument.text">
<office:body><office:text><text:p>Linked picture <draw:frame draw:name="i" text:anchor-type="as-char" svg:width="2cm" svg:height="2cm"><draw:image xlink:href="`+addr+`/odt.png" xlink:type="simple" xlink:show="embed" xlink:actuate="onLoad"/></draw:frame></text:p></office:text></office:body></office:document>`)
	has("an .odt with a linked picture", must("text", "link.odt"), "Linked picture")
	write("link.html", `<html><body><p>Linked page</p><img src="`+addr+`/html.png"><link rel="stylesheet" href="`+addr+`/x.css"><img src="`+saddr+`/s.png"><link rel="stylesheet" href="`+saddr+`/s.css">`+
		`<link rel="stylesheet" href="webdav://`+ln.Addr().String()+`/w.css"><link rel="stylesheet" href="vnd.sun.star.webdav://`+ln.Addr().String()+`/v.css">`+
		`<link rel="stylesheet" href="webdavs://`+ln.Addr().String()+`/ws.css"></body></html>`)
	has("a web page through LibreOffice", must("convert", "link.html", "--to", "docx"), "link.docx")
	if n := fetched.Load(); n != 0 {
		t.Errorf("LibreOffice fetched %d addresses a document named", n)
	}
	// LibreOffice reads the settings sbdoc gives its profile, and takes every one (it writes the
	// file again as it leaves, without what it doesn't know: the made-up one is the check's check)
	write("profile.py", `
import importlib.machinery, importlib.util, os, pathlib, shutil, subprocess, sys
sys.dont_write_bytecode = True  # (no __pycache__ beside sbdoc: runner/bin is embedded whole)
loader = importlib.machinery.SourceFileLoader("sbdoc", sys.argv[1])
sb = importlib.util.module_from_spec(importlib.util.spec_from_loader("sbdoc", loader))
loader.exec_module(sb)
sb.LO_SETTINGS.append(("/org.openoffice.Office.Common/Security/Scripting", "NoSuchSetting", "1"))
prof = sb.lo_profile()
f = os.path.join(prof, "user", "registrymodifications.xcu")
before = open(f).read()
subprocess.run(["soffice", "-env:UserInstallation=" + pathlib.Path(prof).as_uri(), "--headless", "--norestore", "--convert-to", "pdf",
                "--outdir", os.path.join(prof, "out"), "link.html"], capture_output=True, timeout=120)
after = open(f).read()
shutil.rmtree(prof)
print("rewritten" if after != before and after.count("<item") > before.count("<item") else "NOT REWRITTEN")
for _, name, _ in sb.LO_SETTINGS:
    print(("kept " if 'oor:name="%s"' % name in after else "DROPPED ") + name)
for name in sb.LO_REMOVED_PROVIDERS:
    print(("removed " if '<node oor:name="%s" oor:op="remove"/>' % name in after else "NOT REMOVED ") + name)
import glob, re
# (every other content provider LibreOffice has reads only local files, or a new one is named here)
local = {"com.sun.star.help.XMLHelp"} | {"com.sun.star.ucb.%sContentProvider" % k for k in
         ("Hierarchy", "File", "Package", "Expand", "TransientDocuments", "Extension", "Image")}
reg = os.path.join(os.path.dirname(os.path.realpath(shutil.which("soffice"))), "..", "share", "registry", "*.xcd")
seen = set()
for f in glob.glob(reg):
    for n, svc in re.findall(r'<node oor:name="([^"]+)" oor:op="replace">\s*<prop oor:name="ServiceName">\s*<value>([^<]*)</value>', open(f).read()):
        seen.add(n)
        if n not in sb.LO_REMOVED_PROVIDERS and svc not in local:
            print("LEFT " + n + " " + svc)
print("providers found" if seen >= set(sb.LO_REMOVED_PROVIDERS) | {"Provider2"} else "PROVIDERS NOT FOUND " + " ".join(sorted(seen)))
`)
	settings := pyrun("profile.py", sbdoc)
	has("LibreOffice's settings", settings, "rewritten", "kept MacroSecurityLevel", "kept DisableMacrosExecution", "kept BlockUntrustedRefererLinks",
		"kept Link", "kept ooInetProxyType", "kept ooInetHTTPProxyName", "kept ooInetHTTPProxyPort", "kept ooInetHTTPSProxyName", "kept ooInetHTTPSProxyPort",
		"DROPPED NoSuchSetting", "removed Provider3", "removed Provider12", "providers found")
	if strings.Count(settings, "DROPPED") != 1 || strings.Contains(settings, "NOT REWRITTEN") || strings.Contains(settings, "NOT REMOVED") || strings.Contains(settings, "LEFT ") {
		t.Errorf("LibreOffice didn't take sbdoc's settings: %s", settings)
	}
	// the same Markdown builds the same deck, byte for byte (attach knows a deck it has shown)
	must("pptx", "deck.md", "-o", "same1.pptx")
	time.Sleep(2100 * time.Millisecond) // (a zip's times count in 2 s)
	must("pptx", "deck.md", "-o", "same2.pptx")
	if mustRead(t, filepath.Join(work, "same1.pptx")) != mustRead(t, filepath.Join(work, "same2.pptx")) {
		t.Error("the same Markdown built two different decks")
	}
	// (2) unpack without end
	bomb := filepath.Join(work, "bomb.docx")
	func() {
		f, err := os.Create(bomb)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		z := zip.NewWriter(f)
		w, _ := z.Create("word/document.xml")
		zeros := make([]byte, 1<<20)
		for i := 0; i < 300; i++ {
			w.Write(zeros)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	for _, cmd := range [][]string{{"text", "bomb.docx"}, {"info", "bomb.docx"}, {"look", "bomb.docx"}, {"replace", "bomb.docx", "--find", "a", "--with", "b"}} {
		if out, err := sb(cmd...); err == nil || !strings.Contains(out, "too large to open here") {
			t.Errorf("a zip bomb, sbdoc %v: %v %s", cmd, err, out)
		}
	}
	// (3) an entity that names a file isn't read into the document
	write("secret.txt", "TOP-SECRET-CONTENT")
	write("xxe.py", `
import sys, zipfile
zin = zipfile.ZipFile("report.docx")
with zipfile.ZipFile("xxe.docx", "w", zipfile.ZIP_DEFLATED) as z:
    for i in zin.infolist():
        d = zin.read(i.filename)
        if i.filename == "word/document.xml":
            x = d.decode()
            head, rest = x.split("?>", 1)
            x = head + '?><!DOCTYPE d [<!ENTITY x SYSTEM "file://' + sys.argv[1] + '">]>' + rest.replace("Summary", "Summary &x;", 1)
            d = x.encode()
        z.writestr(i, d)
`)
	pyrun("xxe.py", filepath.Join(work, "secret.txt"))
	out, _ := sb("replace", "xxe.docx", "--find", "Summary", "--with", "Overview", "-o", "xxe-out.docx")
	if un, _ := exec.Command("unzip", "-p", filepath.Join(work, "xxe-out.docx"), "word/document.xml").Output(); strings.Contains(string(un), "TOP-SECRET-CONTENT") || strings.Contains(out, "TOP-SECRET-CONTENT") {
		t.Errorf("an entity's file was read into the document: %s", out)
	}
	if out, err := sb("text", "xxe.docx"); err == nil || strings.Contains(out, "TOP-SECRET-CONTENT") || !strings.Contains(out, "declares its own entities") {
		t.Errorf("a .docx with a DOCTYPE: %v %s", err, out)
	}
	// (4) stopped (the runner's time limit), sbdoc leaves no LibreOffice running, no profile and no
	// half-made files; a LibreOffice that hangs is one that sleeps
	fake := t.TempDir()
	tmp := t.TempDir()
	os.WriteFile(filepath.Join(fake, "soffice"), []byte("#!/bin/sh\nsleep 571 &\nexec sleep 572\n"), 0o755)
	hang := exec.Command("python3", "-I", sbdoc, "pdf", "blank.md", "-o", "never.pdf")
	write("blank.md", "# Notes\n\nFirst page.\n\n---\n\n---\n\nLast page.\n")
	hang.Dir = work
	hang.Env = append(os.Environ(), "SB_WORK_DIR="+work, "HOME="+work, "TMPDIR="+tmp, "PATH="+fake+":"+os.Getenv("PATH"))
	var hangOut bytes.Buffer
	hang.Stdout, hang.Stderr = &hangOut, &hangOut
	if err := hang.Start(); err != nil {
		t.Fatal(err)
	}
	sleeping := func() bool { return exec.Command("pgrep", "-f", "sleep 57[12]").Run() == nil }
	for i := 0; i < 100 && !sleeping(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !sleeping() {
		t.Fatalf("the hanging LibreOffice never started: %s", hangOut.String())
	}
	if left, _ := os.ReadDir(tmp); len(left) != 1 || !strings.HasPrefix(left[0].Name(), "sbdoc-lo-") {
		t.Errorf("LibreOffice's profile isn't a folder of its own under TMPDIR: %v", left)
	}
	hang.Process.Signal(syscall.SIGTERM)
	hang.Wait()
	for i := 0; i < 50 && sleeping(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if sleeping() {
		t.Error("LibreOffice outlived a stopped sbdoc")
		exec.Command("pkill", "-f", "sleep 57[12]").Run()
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("a stopped sbdoc left LibreOffice's profile: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(work, ".scratch", "documents", "convert-*")); len(left) != 0 {
		t.Errorf("a stopped sbdoc left its half-made files: %v", left)
	}
	if _, err := os.Stat(filepath.Join(work, "never.pdf")); err == nil {
		t.Error("a stopped sbdoc wrote its output")
	}
	// (5) two at once: conversions of two files, and two looks at one
	var wg sync.WaitGroup
	errs := make(chan string, 4)
	for i, accent := range []string{"#111111", "#222222", "#333333"} { // (three decks nothing has converted yet)
		must("pptx", "deck.md", "-o", fmt.Sprintf("c%d.pptx", i+1), "--accent", accent)
	}
	for _, args := range [][]string{{"pdf", "c1.pptx"}, {"pdf", "c2.pptx"}, {"look", "c3.pptx"}, {"look", "c3.pptx"}} {
		wg.Add(1)
		go func(args []string) {
			defer wg.Done()
			if out, err := sb(args...); err != nil {
				errs <- fmt.Sprintf("sbdoc %v: %v %s", args, err, out)
			}
		}(args)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error("two at once: " + e)
	}
	for f, want := range map[string]int{"c1.pdf": 4, "c2.pdf": 4} {
		if n := pages(filepath.Join(work, f)); n != want {
			t.Errorf("%s, converted beside another: %d pages", f, n)
		}
	}
	// (6) the scratch folder doesn't grow without end: the newest looks and PDFs are kept
	keepOut := &bytes.Buffer{}
	for i := 0; i < 30; i++ {
		os.MkdirAll(filepath.Join(work, ".scratch", "documents", "look", fmt.Sprintf("old-%d", i)), 0o755)
		os.WriteFile(filepath.Join(work, ".scratch", "documents", "pdf", fmt.Sprintf("old-%d.pdf", i)), []byte("%PDF"), 0o644)
	}
	fmt.Fprint(keepOut, must("pdf", "blank.md", "-o", "blank.pdf"), must("look", "report.docx"))
	for _, d := range []string{"look", "pdf"} {
		left, _ := os.ReadDir(filepath.Join(work, ".scratch", "documents", d))
		n := 0
		for _, e := range left {
			if !strings.HasSuffix(e.Name(), ".lock") {
				n++
			}
		}
		if n > 24 {
			t.Errorf(".scratch/documents/%s holds %d entries: %s", d, n, keepOut)
		}
	}

	// the user's attachment is left as it was
	att := filepath.Join(work, ".attachments", "a1")
	os.MkdirAll(att, 0o755)
	orig, _ := os.ReadFile(filepath.Join(work, "deck.pptx"))
	os.WriteFile(filepath.Join(att, "theirs.pptx"), orig, 0o644)
	has("replace in an attachment", must("replace", filepath.Join(att, "theirs.pptx"), "--find", "Launch plan", "--with", "Our plan"), "Wrote "+filepath.Join(work, "theirs.pptx"))
	if now, _ := os.ReadFile(filepath.Join(att, "theirs.pptx")); !bytes.Equal(now, orig) {
		t.Error("the user's attachment was changed")
	}

	// a PDF form
	write("form.pdf", formPDF())
	has("fields", must("fields", "form.pdf"), "name — text")
	write("values.json", `{"name": "Ada Lovelace"}`)
	has("fill", must("fill", "form.pdf", "values.json"), "Filled 1 field", "form-filled.pdf")
	has("filled", must("fields", "form-filled.pdf"), "now 'Ada Lovelace'")
	if out, err := sb("fill", "form.pdf", write("bad.json", `{"nme": "x"}`)); err == nil || !strings.Contains(out, "no field named 'nme'") {
		t.Errorf("an unknown field: %v %s", err, out)
	}

	// PDFs merged and split with qpdf (the skill's recipe), a web page printed
	if b, err := exec.Command("qpdf", "--empty", "--pages", filepath.Join(work, "deck.pdf"), filepath.Join(work, "report2.pdf"), "--", filepath.Join(work, "merged.pdf")).CombinedOutput(); err != nil {
		t.Fatalf("qpdf: %v %s", err, b)
	}
	if n := pages(filepath.Join(work, "merged.pdf")); n != 6 {
		t.Errorf("merged: %d pages", n)
	}
	write("page.html", "<!doctype html><title>Invoice</title><h1>Invoice 42</h1><p>Total: 100 EUR</p>")
	has("html", must("pdf", "page.html"), "page.pdf: 1 page")
	has("html text", must("text", "page.pdf"), "Invoice 42", "Total: 100 EUR")

	// damaged (certainly: not a zip), unreadable to the tools (maybe), and protected by a password
	write("bad.docx", "not a zip at all")
	out, _ = sb("look", "bad.docx", "--json")
	if !strings.Contains(out, `"broken": true`) || !strings.Contains(out, `"unsure": false`) {
		t.Errorf("a damaged .docx: %s", out)
	}
	write("odd.pdf", "%PDF-1.4\nnothing a PDF reader here can open\n")
	out, _ = sb("look", "odd.pdf", "--json")
	if !strings.Contains(out, `"broken": true`) || !strings.Contains(out, `"unsure": true`) {
		t.Errorf("a PDF poppler can't open: %s", out)
	}
	if b, err := exec.Command("qpdf", "--encrypt", "--user-password=u", "--owner-password=o", "--bits=256", "--", filepath.Join(work, "deck.pdf"), filepath.Join(work, "locked.pdf")).CombinedOutput(); err != nil {
		t.Fatalf("qpdf --encrypt: %v %s", err, b)
	}
	out, _ = sb("look", "locked.pdf", "--json")
	if !strings.Contains(out, `"locked": true`) {
		t.Errorf("a PDF with a password: %s", out)
	}
	if out, err := sb("info", "locked.pdf"); err == nil || !strings.Contains(out, "protected by a password") {
		t.Errorf("a PDF with a password: %v %s", err, out)
	}

	// attach: the look before it goes
	must("docx", "blank.md")
	script := `
import fs from "node:fs";
import { beforeAttachDocument } from "./document.ts";
const w = ` + "`" + work + "`" + `;
const pick = (r) => r && { text: r.text, isError: r.isError, image: !!r.image };
const out = {};
out.first = pick(await beforeAttachDocument(w + "/report.docx", true));
out.again = await beforeAttachDocument(w + "/report.docx", true);
out.blind = await beforeAttachDocument(w + "/deck.pdf", false);
out.broken = pick(await beforeAttachDocument(w + "/bad.docx", true));
out.blank1 = pick(await beforeAttachDocument(w + "/blank.docx", true));
out.blank2 = await beforeAttachDocument(w + "/blank.docx", true);
out.odd1 = pick(await beforeAttachDocument(w + "/odd.pdf", true));
out.odd2 = await beforeAttachDocument(w + "/odd.pdf", true);
out.locked = await beforeAttachDocument(w + "/locked.pdf", true);
out.brokenAgain = pick(await beforeAttachDocument(w + "/bad.docx", true));
out.spaces = pick(await beforeAttachDocument(w + "/my deck (v2).pptx", true));
out.dash = pick(await beforeAttachDocument(w + "/-o.pdf", true));
fs.writeFileSync(w + "/notes.txt", "hello");
out.text = await beforeAttachDocument(w + "/notes.txt", true);
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(noBrowserEnv(t), "SB_WORK_DIR="+work, "HOME="+work)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	type res struct {
		Text    string
		IsError bool
		Image   bool
	}
	var got struct {
		First, Broken, Blank1, Odd1, BrokenAgain, Spaces, Dash *res
		Again, Blind, Blank2, Text, Odd2, Locked               *json.RawMessage
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &got); err != nil {
		t.Fatalf("output: %v\n%s", err, b)
	}
	if got.First == nil || got.First.IsError || !got.First.Image || !strings.Contains(got.First.Text, "Not sent yet: look first") || !strings.Contains(got.First.Text, "2 pages") {
		t.Errorf("an unseen document: %+v", got.First)
	}
	for what, r := range map[string]*json.RawMessage{"looked at": got.Again, "without vision": got.Blind, "refused once, attached again": got.Blank2, "a text file": got.Text,
		"one the tools can't open, attached again": got.Odd2, "one with a password": got.Locked} {
		if r != nil && string(*r) != "null" {
			t.Errorf("%s: should go: %s", what, *r)
		}
	}
	if got.Broken == nil || !got.Broken.IsError || !strings.Contains(got.Broken.Text, "Not sent: bad.docx can't be opened") {
		t.Errorf("a damaged document: %+v", got.Broken)
	}
	if got.Blank1 == nil || !got.Blank1.IsError || !strings.Contains(got.Blank1.Text, "Page 2 is blank") {
		t.Errorf("a blank page: %+v", got.Blank1)
	}
	// never a loop: a file the tools can't open is refused once and says how to send it anyway
	if got.Odd1 == nil || !got.Odd1.IsError || !strings.Contains(got.Odd1.Text, "odd.pdf couldn't be opened here") || !strings.Contains(got.Odd1.Text, "attach it again: then it's sent") {
		t.Errorf("a PDF poppler can't open: %+v", got.Odd1)
	}
	// a file that is no document at all stays refused
	if got.BrokenAgain == nil || !got.BrokenAgain.IsError {
		t.Errorf("a damaged document, attached again: %+v", got.BrokenAgain)
	}
	for what, r := range map[string]*res{"a name with spaces": got.Spaces, "a name like an option": got.Dash} {
		if r == nil || r.IsError || !r.Image || !strings.Contains(r.Text, "Not sent yet: look first") {
			t.Errorf("%s: %+v", what, r)
		}
	}
}

// formPDF: a one-page PDF with one text field, "name".
func formPDF() string {
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R /AcroForm << /Fields [4 0 R] /DR << /Font << /Helv 5 0 R >> >> /DA (/Helv 12 Tf 0 g) >> >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Annots [4 0 R] /Resources << /Font << /Helv 5 0 R >> >> >>",
		"<< /Type /Annot /Subtype /Widget /FT /Tx /T (name) /Rect [100 700 300 720] /P 3 0 R /F 4 /DA (/Helv 12 Tf 0 g) >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
	}
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	offs := []int{}
	for i, o := range objs {
		offs = append(offs, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x)
	return b.String()
}
