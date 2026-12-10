package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// attach sends a document with the PDF its look drew the pages from (document.ts previewFor):
// the server keeps it as the document's preview and makes none (core/previews.go). A PDF is its
// own (only its page count goes); a document no look drew, one changed since, or one whose PDF is
// gone or too big to come along gets none (the server makes it). The look is faked here: the real
// one runs in the chat image (TestDocuments).
func TestAttachSendsTheLooksPDF(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	work := t.TempDir()
	write := func(name string, size int) string {
		p := filepath.Join(work, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		data := []byte("PK\x03\x04" + name)
		if strings.HasSuffix(name, ".pdf") {
			data = []byte("%PDF-1.4 " + name)
		}
		if size > len(data) {
			data = append(data, make([]byte, size-len(data))...)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("report.docx", 0)
	write(".scratch/documents/pdf/report.pdf", 0)
	write("deck.pdf", 0)
	write("big.pptx", 0)
	write(".scratch/documents/pdf/big.pdf", 51<<20) // (over what rides in the call)
	write("heavy.pptx", 30<<20)                     // (the document is streamed: its own size doesn't count)
	write(".scratch/documents/pdf/heavy.pdf", 30<<20)
	write("gone.docx", 0)
	write("changed.docx", 0)
	write("unseen.docx", 0)
	script := `
import fs from "node:fs";
import { beforeAttachDocument, previewFor } from "./document.ts";
const w = ` + "`" + work + "`" + `;
const pdfOf = { "report.docx": w + "/.scratch/documents/pdf/report.pdf", "deck.pdf": w + "/deck.pdf",
  "big.pptx": w + "/.scratch/documents/pdf/big.pdf", "heavy.pptx": w + "/.scratch/documents/pdf/heavy.pdf", "gone.docx": w + "/.scratch/documents/pdf/gone.pdf", "changed.docx": w + "/.scratch/documents/pdf/report.pdf" };
const look = (f) => ({ ok: true, pages: 4, unit: "page", facts: "4 pages", shown: "1–4", image: w + "/sheet.png", pdf: pdfOf[f.split("/").pop()] });
for (const f of Object.keys(pdfOf)) await beforeAttachDocument(w + "/" + f, true, look);
fs.appendFileSync(w + "/changed.docx", "more");
const out = {};
for (const f of [...Object.keys(pdfOf), "unseen.docx", "notes.txt"]) out[f] = previewFor(w + "/" + f);
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "SB_WORK_DIR="+work, "HOME="+work)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var got map[string]*struct {
		PDF   *string `json:"pdf"`
		Pages int     `json:"pages"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &got); err != nil {
		t.Fatalf("output: %v\n%s", err, b)
	}
	if r := got["report.docx"]; r == nil || r.PDF == nil || *r.PDF != filepath.Join(work, ".scratch/documents/pdf/report.pdf") || r.Pages != 4 {
		t.Errorf("a document looked at: %+v", r)
	}
	if r := got["deck.pdf"]; r == nil || r.PDF != nil || r.Pages != 4 {
		t.Errorf("a PDF: its page count only: %+v", r)
	}
	if r := got["heavy.pptx"]; r == nil || r.PDF == nil || *r.PDF != filepath.Join(work, ".scratch/documents/pdf/heavy.pdf") {
		t.Errorf("a large document with a PDF that fits: %+v", r)
	}
	for _, f := range []string{"big.pptx", "gone.docx", "changed.docx", "unseen.docx", "notes.txt"} {
		if got[f] != nil {
			t.Errorf("%s: no preview to send (the server makes it): %+v", f, got[f])
		}
	}
}
