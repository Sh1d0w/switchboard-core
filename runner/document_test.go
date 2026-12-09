package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The document tools (bin/sbdoc, the documents skill's commands) and the look at a document before
// attach (document.ts), run where the chat image's tools are (LibreOffice, poppler, qpdf,
// python-docx, pypdf, ImageMagick, ffmpeg, Chromium; elsewhere it skips): a Word file and a deck
// made from Markdown, read back, laid out by LibreOffice and drawn; text replaced across runs;
// slides duplicated, deleted and reordered, the results still opened by LibreOffice; a PDF form
// filled; PDFs merged with qpdf; a web page printed; the user's attachment left as it was; a
// damaged file refused; and attach: an unseen document comes back as a sheet of its pages, then
// goes; a blank page is refused once; a model without vision gets no look.
func TestDocuments(t *testing.T) {
	if _, err := os.Stat("/.dockerenv"); err != nil && os.Getenv("SB_TEST_DOCUMENTS") == "" {
		t.Skip("runs in a container (the chat image) or with SB_TEST_DOCUMENTS=1")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, tool := range []string{"soffice", "pdftoppm", "pdftotext", "pdfinfo", "qpdf", "python3", "ffmpeg", "chromium", "fc-match"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed (it is in the chat image)", tool)
		}
	}
	if err := exec.Command("python3", "-c", "import docx, lxml, pypdf").Run(); err != nil {
		t.Skip("python3-docx, python3-lxml or python3-pypdf is not installed (they are in the chat image)")
	}
	work := t.TempDir()
	sbdoc := mustAbs(t, "bin/sbdoc")
	sb := func(args ...string) (string, error) {
		cmd := exec.Command("python3", append([]string{"-I", sbdoc}, args...)...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "HOME="+work)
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

	// damaged
	write("bad.docx", "not a zip at all")
	out, _ := sb("look", "bad.docx", "--json")
	if !strings.Contains(out, `"broken": true`) {
		t.Errorf("a damaged .docx: %s", out)
	}

	// attach: the look before it goes
	write("blank.md", "# Notes\n\nFirst page.\n\n---\n\n---\n\nLast page.\n")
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
fs.writeFileSync(w + "/notes.txt", "hello");
out.text = await beforeAttachDocument(w + "/notes.txt", true);
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "HOME="+work)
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
		First, Broken, Blank1      *res
		Again, Blind, Blank2, Text *json.RawMessage
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &got); err != nil {
		t.Fatalf("output: %v\n%s", err, b)
	}
	if got.First == nil || got.First.IsError || !got.First.Image || !strings.Contains(got.First.Text, "Not sent yet: look first") || !strings.Contains(got.First.Text, "2 pages") {
		t.Errorf("an unseen document: %+v", got.First)
	}
	for what, r := range map[string]*json.RawMessage{"looked at": got.Again, "without vision": got.Blind, "refused once, attached again": got.Blank2, "a text file": got.Text} {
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
