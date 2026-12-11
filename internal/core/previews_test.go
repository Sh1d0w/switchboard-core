package core

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Document previews (previews.go, TRANS-014): the PDF the apps draw a document's pages from.

func fakePDF(s string) []byte { return []byte("%PDF-1.7\n% " + s + "\n%%EOF\n") }

// officeZip: an Office file's bytes (a zip; only its start says what it is), one per text.
func officeZip(t *testing.T, text string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, _ := z.Create("word/document.xml")
	_, _ = w.Write([]byte("<w:document>" + text + "</w:document>"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeRender stands in for the control plane's container: it answers with out, after gate
// opens when there is one.
type fakeRender struct {
	mu    sync.Mutex
	calls []string
	gate  chan struct{}
	out   func(ext string) (previewMade, error)
}

func (f *fakeRender) install(e *Engine) *fakeRender {
	e.previewRender = func(ctx context.Context, ext string, data []byte) (previewMade, error) {
		f.mu.Lock()
		f.calls = append(f.calls, ext)
		gate := f.gate
		f.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return previewMade{}, ctx.Err()
			}
		}
		return f.out(ext)
	}
	return f
}

func (f *fakeRender) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func pdfOut(pdf []byte, pages int) func(string) (previewMade, error) {
	return func(string) (previewMade, error) { return previewMade{PDF: pdf, Pages: pages}, nil }
}

func waitPreview(t *testing.T, e *Engine, sha, state string) *store.Preview {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; {
		p, err := e.st.BlobPreview(sha)
		if err == nil && p.State == state {
			return p
		}
		if time.Now().After(end) {
			t.Fatalf("preview of %s: %+v %v, want %s", sha[:12], p, err, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitIdle: the control plane's queue has nothing left to make.
func waitIdle(t *testing.T, e *Engine) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; {
		e.previews.mu.Lock()
		idle := !e.previews.running && len(e.previews.queue) == 0
		e.previews.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the preview queue is still busy")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type previewEvent struct {
	SHA     string        `json:"sha"`
	Preview store.Preview `json:"preview"`
}

func previewEvents(t *testing.T, e *Engine, threadID string) []previewEvent {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"attachment_preview"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []previewEvent
	for i := len(evs) - 1; i >= 0; i-- {
		var p previewEvent
		if err := json.Unmarshal(evs[i].Payload, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// waitPreviewEvent: the chat heard the file's preview settle.
func waitPreviewEvent(t *testing.T, e *Engine, threadID, sha, state string) store.Preview {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; {
		for _, ev := range previewEvents(t, e, threadID) {
			if ev.SHA == sha && ev.Preview.State == state {
				return ev.Preview
			}
		}
		if time.Now().After(end) {
			t.Fatalf("no attachment_preview %s for %s in %s: %+v", state, sha[:12], threadID, previewEvents(t, e, threadID))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sentAttachments: the files of the chat's latest message, as the apps got them.
func sentAttachments(t *testing.T, e *Engine, threadID string) []store.Attachment {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"user_message"}, 1)
	if err != nil || len(evs) == 0 {
		t.Fatalf("no user_message: %v", err)
	}
	var p struct {
		Attachments []store.Attachment `json:"attachments"`
	}
	if err := json.Unmarshal(evs[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p.Attachments
}

func TestDocumentKind(t *testing.T) {
	zipped, ole := []byte("PK\x03\x04rest"), []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1rest")
	for _, c := range []struct {
		name      string
		head      []byte
		ext, unit string
	}{
		{"report.PDF", []byte("%PDF-1.7"), ".pdf", "page"},
		{"report.docx", zipped, ".docx", "page"},
		{"deck.pptx", zipped, ".pptx", "slide"},
		{"talk.odp", zipped, ".odp", "slide"},
		{"old.ppt", ole, ".ppt", "slide"},
		{"old.doc", ole, ".doc", "page"},
		{"letter.rtf", []byte(`{\rtf1\ansi`), ".rtf", "page"},
		{"page.pdf", []byte("<html>"), "", ""},   // (a web page saved under that name)
		{"report.docx", []byte("hello"), "", ""}, // (not a zip)
		{"sheet.xlsx", zipped, "", ""},           // (spreadsheets aren't previewed)
		{"notes.txt", []byte("%PDF"), "", ""},    // (the name says what it is)
		{"archive.zip", zipped, "", ""},
	} {
		if ext, unit := documentKind(c.name, c.head); ext != c.ext || unit != c.unit {
			t.Errorf("%s: %q %q, want %q %q", c.name, ext, unit, c.ext, c.unit)
		}
	}
}

// The user's document gets its preview from the control plane: pending when the message goes,
// then an attachment_preview in the chat with the PDF, a blob of its own the apps fetch. The
// same document again is not made again.
func TestUserDocumentGetsAPreview(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	pdf := fakePDF("report")
	f := (&fakeRender{gate: make(chan struct{}), out: pdfOut(pdf, 3)}).install(e)

	doc, err := e.UploadAttachment(lead.ID, "report.docx", officeZip(t, "report"))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Preview == nil || doc.Preview.State != store.PreviewPending || doc.Preview.Unit != "page" {
		t.Fatalf("the upload's preview: %+v", doc.Preview)
	}
	if err := e.PostUserMessage(lead.ID, "have a look", store.Grant{}, []store.Attachment{{SHA: doc.SHA, Name: doc.Name}}); err != nil {
		t.Fatal(err)
	}
	if atts := sentAttachments(t, e, lead.ID); len(atts) != 1 || atts[0].Preview == nil || atts[0].Preview.State != store.PreviewPending {
		t.Fatalf("the message's file: %+v", atts)
	}
	close(f.gate)
	p := waitPreview(t, e, doc.SHA, store.PreviewReady)
	if p.SHA != shaOf(pdf) || p.Pages != 3 || p.Unit != "page" || p.Size != int64(len(pdf)) || p.Error != "" {
		t.Fatalf("ready: %+v", p)
	}
	b, err := e.st.Blob(p.SHA)
	if err != nil || b.Mime != "application/pdf" || b.Name != "report.pdf" || b.ProjectID != lead.ProjectID {
		t.Fatalf("the PDF's blob: %+v %v", b, err)
	}
	if got, err := os.ReadFile(e.BlobPath(p.SHA)); err != nil || !bytes.Equal(got, pdf) {
		t.Fatalf("the PDF's file: %q %v", got, err)
	}
	if ev := waitPreviewEvent(t, e, lead.ID, doc.SHA, store.PreviewReady); ev.SHA != p.SHA || ev.Pages != 3 {
		t.Fatalf("attachment_preview: %+v", ev)
	}
	// a deck's pages are slides
	deck, _ := e.UploadAttachment(lead.ID, "deck.pptx", officeZip(t, "deck"))
	if deck.Preview == nil || deck.Preview.Unit != "slide" {
		t.Fatalf("a deck: %+v", deck.Preview)
	}
	waitIdle(t, e)
	// the same bytes again, in another chat: the preview it has
	other := &store.Thread{ProjectID: lead.ProjectID, Kind: "chat", ModelID: lead.ModelID}
	if err := e.st.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	again, _ := e.UploadAttachment(other.ID, "copy.docx", officeZip(t, "report"))
	if again.Preview == nil || again.Preview.State != store.PreviewReady || again.Preview.SHA != p.SHA || f.n() != 2 {
		t.Fatalf("the same document again: %+v, %d renders", again.Preview, f.n())
	}
	// files that aren't documents have none
	if txt, _ := e.UploadAttachment(lead.ID, "notes.txt", []byte("hello")); txt.Preview != nil {
		t.Fatalf("a text file: %+v", txt.Preview)
	}
	if b, _ := json.Marshal(store.Attachment{SHA: doc.SHA, Name: "x"}); strings.Contains(string(b), "preview") {
		t.Fatalf("no preview, no field: %s", b)
	}
}

// A preview made before the message goes rides on it: no event needed. A PDF is its own preview,
// ready at once without the control plane (the apps count its pages).
func TestPreviewReadyBeforeTheMessage(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	pdf := fakePDF("made")
	f := (&fakeRender{out: pdfOut(pdf, 2)}).install(e)
	doc, _ := e.UploadAttachment(lead.ID, "brief.docx", officeZip(t, "brief"))
	waitPreview(t, e, doc.SHA, store.PreviewReady)
	waitIdle(t, e)
	own := fakePDF("the user's own")
	pd, _ := e.UploadAttachment(lead.ID, "paper.pdf", own)
	if pd.Preview == nil || pd.Preview.State != store.PreviewReady || pd.Preview.SHA != pd.SHA || pd.Preview.Pages != 0 || pd.Preview.Size != int64(len(own)) {
		t.Fatalf("a PDF: %+v", pd.Preview)
	}
	if err := e.PostUserMessage(lead.ID, "both", store.Grant{}, []store.Attachment{{SHA: doc.SHA, Name: "brief.docx"}, {SHA: pd.SHA, Name: "paper.pdf"}}); err != nil {
		t.Fatal(err)
	}
	atts := sentAttachments(t, e, lead.ID)
	if len(atts) != 2 || atts[0].Preview == nil || atts[0].Preview.SHA != shaOf(pdf) || atts[0].Preview.Pages != 2 || atts[1].Preview == nil || atts[1].Preview.SHA != pd.SHA {
		t.Fatalf("the message's files: %+v", atts)
	}
	if evs := previewEvents(t, e, lead.ID); len(evs) != 0 || f.n() != 1 {
		t.Fatalf("events %+v, %d renders", evs, f.n())
	}
}

// A preview that can't be made says why, once; the file stays a file the user can open. The
// limits: a PDF at most 50 MB and 500 pages.
func TestPreviewFailures(t *testing.T) {
	for i, c := range []struct {
		name string
		out  func(string) (previewMade, error)
		want string
	}{
		{"report.docx", func(string) (previewMade, error) {
			return previewMade{}, previewFailure{"LibreOffice couldn't open the file: damaged, or protected by a password?"}
		}, "LibreOffice couldn't open the file: damaged, or protected by a password?"},
		{"report.docx", func(string) (previewMade, error) { return previewMade{}, errors.New("docker: some internal detail") }, "it couldn't be made on the server"},
		{"report.docx", pdfOut(fakePDF("long"), 600), "it has 600 pages: previews stop at 500"},
		{"deck.pptx", pdfOut(fakePDF("long"), 501), "it has 501 slides: previews stop at 500"},
		{"report.docx", pdfOut([]byte("<html>not a pdf"), 2), "the PDF made from it isn't one"},
		{"report.docx", pdfOut(fakePDF("empty"), 0), "it has no pages"},
	} {
		e := newTestEngine(t)
		lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
		f := (&fakeRender{out: c.out}).install(e)
		doc, _ := e.UploadAttachment(lead.ID, c.name, officeZip(t, c.name))
		p := waitPreview(t, e, doc.SHA, store.PreviewFailed)
		if p.Error != c.want || p.SHA != "" {
			t.Errorf("%d: %+v, want %q", i, p, c.want)
		}
		waitIdle(t, e)
		if err := e.PostUserMessage(lead.ID, "x", store.Grant{}, []store.Attachment{{SHA: doc.SHA, Name: c.name}}); err != nil {
			t.Fatal(err)
		}
		if atts := sentAttachments(t, e, lead.ID); len(atts) != 1 || atts[0].Preview == nil || atts[0].Preview.Error != c.want || atts[0].Size == 0 {
			t.Errorf("%d: the message's file: %+v", i, atts)
		}
		waitIdle(t, e)
		if f.n() != 1 { // (sending isn't trying again)
			t.Errorf("%d: %d renders", i, f.n())
		}
		// uploading it again is
		_, _ = e.UploadAttachment(lead.ID, c.name, officeZip(t, c.name))
		waitPreview(t, e, doc.SHA, store.PreviewFailed)
		waitIdle(t, e)
		if f.n() != 2 {
			t.Errorf("%d: an upload again: %d renders", i, f.n())
		}
	}
	big := append(fakePDF("big"), make([]byte, maxPreviewSize)...)
	if err := checkPreviewPDF(big, 3, "page"); err == nil || err.Error() != "its PDF is over 50 MB" {
		t.Errorf("a PDF over 50 MB: %v", err)
	}
}

// A preview lives as long as its document: it goes with it (an upload dropped, a chat deleted),
// unless something else holds the same PDF; a PDF's own preview doesn't keep it.
func TestPreviewGoesWithItsDocument(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	pdf := fakePDF("one")
	(&fakeRender{out: pdfOut(pdf, 1)}).install(e)
	gone := func(what, sha string) {
		t.Helper()
		if _, err := e.st.Blob(sha); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: its blob is still there (%v)", what, err)
		}
		if _, err := os.Stat(e.BlobPath(sha)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: its file is still there", what)
		}
		if _, err := e.st.BlobPreview(sha); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: its preview row is still there", what)
		}
	}
	kept := func(what, sha string) {
		t.Helper()
		if _, err := e.st.Blob(sha); err != nil {
			t.Errorf("%s: gone (%v)", what, err)
		}
	}

	// an upload dropped from the composer
	doc, _ := e.UploadAttachment(lead.ID, "a.docx", officeZip(t, "a"))
	waitPreview(t, e, doc.SHA, store.PreviewReady)
	waitIdle(t, e)
	if err := e.DropAttachment(lead.ID, doc.SHA); err != nil {
		t.Fatal(err)
	}
	gone("a dropped document", doc.SHA)
	gone("its preview", shaOf(pdf))

	// a PDF the user dropped: its preview is itself
	pd, _ := e.UploadAttachment(lead.ID, "p.pdf", fakePDF("own"))
	_ = e.DropAttachment(lead.ID, pd.SHA)
	gone("a dropped PDF", pd.SHA)

	// the preview's bytes, sent as a file of their own, stay when the document goes
	doc, _ = e.UploadAttachment(lead.ID, "b.docx", officeZip(t, "b"))
	waitPreview(t, e, doc.SHA, store.PreviewReady)
	waitIdle(t, e)
	same, _ := e.UploadAttachment(lead.ID, "same.pdf", pdf)
	if err := e.PostUserMessage(lead.ID, "the PDF", store.Grant{}, []store.Attachment{{SHA: same.SHA, Name: "same.pdf"}}); err != nil {
		t.Fatal(err)
	}
	_ = e.DropAttachment(lead.ID, doc.SHA)
	if _, err := e.st.Blob(doc.SHA); !errors.Is(err, store.ErrNotFound) {
		t.Error("the document stayed")
	}
	kept("a PDF a message holds", shaOf(pdf))

	// a chat deleted: its documents and their previews go
	other := &store.Thread{ProjectID: lead.ProjectID, Kind: "chat", ModelID: lead.ModelID}
	if err := e.st.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	pdf2 := fakePDF("two")
	(&fakeRender{out: pdfOut(pdf2, 4)}).install(e)
	doc, _ = e.UploadAttachment(other.ID, "c.docx", officeZip(t, "c"))
	if err := e.PostUserMessage(other.ID, "c", store.Grant{}, []store.Attachment{{SHA: doc.SHA, Name: "c.docx"}}); err != nil {
		t.Fatal(err)
	}
	// (made: not its event, which the message makes needless when the preview was ready before
	// it was sent, and a fast render on a loaded machine can be: the CI flake of 2026-12-11)
	waitPreview(t, e, doc.SHA, store.PreviewReady)
	waitIdle(t, e)
	if err := e.DeleteChat(other.ID); err != nil {
		t.Fatal(err)
	}
	gone("a deleted chat's document", doc.SHA)
	gone("its preview", shaOf(pdf2))
}

// A document deleted while its preview is being made keeps nothing: no row, no PDF.
func TestPreviewOfADocumentDeletedMeanwhile(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	pdf := fakePDF("late")
	f := (&fakeRender{gate: make(chan struct{}), out: pdfOut(pdf, 1)}).install(e)
	doc, _ := e.UploadAttachment(lead.ID, "late.docx", officeZip(t, "late"))
	for f.n() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if err := e.DropAttachment(lead.ID, doc.SHA); err != nil {
		t.Fatal(err)
	}
	close(f.gate)
	waitIdle(t, e)
	if _, err := e.st.BlobPreview(doc.SHA); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a preview row for a deleted document (%v)", err)
	}
	if _, err := e.st.Blob(shaOf(pdf)); !errors.Is(err, store.ErrNotFound) {
		t.Error("a PDF blob for a deleted document")
	}
	if _, err := os.Stat(e.BlobPath(shaOf(pdf))); !errors.Is(err, os.ErrNotExist) {
		t.Error("a PDF file for a deleted document")
	}
}

// Previews a restart stopped are made when the server is back.
func TestPreviewsResumeAfterARestart(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	data := officeZip(t, "stopped")
	b, err := e.PutBlob(lead.ProjectID, "stopped.docx", data)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetPreview(b.SHA, store.Preview{State: store.PreviewPending, Unit: "page"}, nil); err != nil {
		t.Fatal(err)
	}
	f := (&fakeRender{out: pdfOut(fakePDF("resumed"), 2)}).install(e)
	e.resumePreviews()
	waitPreview(t, e, b.SHA, store.PreviewReady)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 || f.calls[0] != ".docx" {
		t.Fatalf("renders: %v", f.calls)
	}
}

// An agent's document comes with the PDF its runner drew for the look: kept as the preview, not
// made again, on the media row with the path it was attached from (the user's comments name it).
// Without one (an old runner or image), or with something that isn't a PDF, the control plane
// makes it and the chats showing the file hear when it's ready (a helper's: its chat and the
// main chat).
func TestAgentDocumentPreview(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	helper := &store.Thread{ProjectID: lead.ProjectID, ParentID: lead.ID, Kind: "sub", ModelID: lead.ModelID, Role: "writer", Title: "Report"}
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	made := fakePDF("by the control plane")
	f := (&fakeRender{out: pdfOut(made, 5)}).install(e)
	attach := func(th *store.Thread, args map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		if _, err := e.callTool(context.Background(), nil, th, "attach", raw); err != nil {
			t.Fatal(err)
		}
		evs, _ := e.st.RecentEvents(th.ID, []string{"media"}, 1)
		var m map[string]any
		_ = json.Unmarshal(evs[0].Payload, &m)
		return m
	}
	preview := func(m map[string]any) store.Preview {
		var p store.Preview
		b, _ := json.Marshal(m["preview"])
		_ = json.Unmarshal(b, &p)
		return p
	}
	b64 := base64.StdEncoding.EncodeToString

	drawn := fakePDF("drawn by the runner")
	m := attach(lead, map[string]any{"path": "/work/out/report.docx", "data_b64": b64(officeZip(t, "r")), "preview_b64": b64(drawn), "preview_pages": 2})
	if p := preview(m); p.State != store.PreviewReady || p.SHA != shaOf(drawn) || p.Pages != 2 || p.Unit != "page" || m["path"] != "/work/out/report.docx" || f.n() != 0 {
		t.Fatalf("with the runner's PDF: %+v %v, %d renders", p, m["path"], f.n())
	}
	if b, err := e.st.Blob(shaOf(drawn)); err != nil || b.Mime != "application/pdf" {
		t.Fatalf("the runner's PDF: %+v %v", b, err)
	}

	// a PDF: its own preview, with the count the runner read
	own := fakePDF("an agent's pdf")
	m = attach(lead, map[string]any{"path": "/work/paper.pdf", "data_b64": b64(own), "preview_pages": 7})
	if p := preview(m); p.State != store.PreviewReady || p.SHA != shaOf(own) || p.Pages != 7 || f.n() != 0 {
		t.Fatalf("a PDF: %+v", p)
	}

	// a helper's deck without one: made here; both chats hear it
	deck := officeZip(t, "deck")
	m = attach(helper, map[string]any{"path": "/work/deck.pptx", "data_b64": b64(deck)})
	if p := preview(m); p.State != store.PreviewPending || p.Unit != "slide" {
		t.Fatalf("without the runner's PDF: %+v", p)
	}
	for _, th := range []*store.Thread{helper, lead} {
		if ev := waitPreviewEvent(t, e, th.ID, shaOf(deck), store.PreviewReady); ev.SHA != shaOf(made) || ev.Pages != 5 || ev.Unit != "slide" {
			t.Fatalf("%s: %+v", th.ID, ev)
		}
	}
	waitIdle(t, e)

	// something that isn't a PDF: made here; a path outside the workspace isn't passed on
	m = attach(lead, map[string]any{"path": "notes/../../etc/x.docx", "data_b64": b64(officeZip(t, "x")), "preview_b64": b64([]byte("<html>")), "preview_pages": 1})
	if p := preview(m); p.State != store.PreviewPending || m["path"] != nil {
		t.Fatalf("a bad PDF from the runner: %+v %v", p, m["path"])
	}
	waitIdle(t, e)
	if f.n() != 2 {
		t.Fatalf("%d renders", f.n())
	}
	// not a document: no preview, no path
	m = attach(lead, map[string]any{"path": "/work/shot.png", "data_b64": b64(pngOf(4, 4))})
	if m["preview"] != nil || m["path"] != nil {
		t.Fatalf("a picture: %v", m)
	}
}

func TestMediaPath(t *testing.T) {
	for p, want := range map[string]string{
		"/work/out/report.docx":              "/work/out/report.docx",
		"/work/a b/it's.pptx":                "/work/a b/it's.pptx",
		"out/report.docx":                    "",
		"/etc/passwd":                        "",
		"/work/../etc/x.pdf":                 "",
		"/work/a\nb.pdf":                     "",
		"/work/" + strings.Repeat("a", 1100): "",
	} {
		if got := mediaPath(p); got != want {
			t.Errorf("%q: %q, want %q", p, got, want)
		}
	}
}

// The control plane's render: a throwaway container from the chat image with no network, no
// capabilities, a read-only root, 1 GB, 1 CPU, only sbdoc mounted and the document on stdin; its
// answer read back, its failures worded for the user, and the container removed after.
func TestRenderPreviewInAContainer(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	script := `#!/bin/sh
for a in "$@"; do printf '%s\037' "$a" >> "$FAKE_LOG"; done
printf '\036' >> "$FAKE_LOG"
case "$1" in
image) echo sha256:feedface ;;
start)
  cat > "$FAKE_STDIN"
  if [ -n "${FAKE_FAIL:-}" ]; then printf '%s\n' "$FAKE_FAIL" >&2; exit 1; fi
  printf 'SBPREVIEW 2\n%%PDF-1.7 fake\n' ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	logf, stdin := filepath.Join(dir, "log"), filepath.Join(dir, "stdin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_LOG", logf)
	t.Setenv("FAKE_STDIN", stdin)
	runner := filepath.Join(dir, "runner")
	_ = os.MkdirAll(filepath.Join(runner, "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(runner, "bin", "sbdoc"), []byte("#!/usr/bin/python3\n"), 0o755)

	// no sbdoc on the server
	if _, err := e.renderPreview(context.Background(), ".docx", []byte("x")); err == nil || err.Error() != "the server has no document tools (sbdoc)" {
		t.Fatalf("no sbdoc: %v", err)
	}
	e.cfg.RunnerDir = runner
	doc := officeZip(t, "contained")
	m, err := e.renderPreview(context.Background(), ".docx", doc)
	if err != nil || m.Pages != 2 || string(m.PDF) != "%PDF-1.7 fake\n" {
		t.Fatalf("render: %+v %v", m, err)
	}
	if got, _ := os.ReadFile(stdin); !bytes.Equal(got, doc) {
		t.Fatal("the document didn't arrive on stdin")
	}
	raw, _ := os.ReadFile(logf)
	var create, rm []string
	for _, call := range strings.Split(strings.TrimSuffix(string(raw), "\036"), "\036") {
		args := strings.Split(strings.TrimSuffix(call, "\037"), "\037")
		switch args[0] {
		case "create":
			create = args
		case "rm":
			rm = args
		}
	}
	joined := strings.Join(create, " ")
	for _, want := range []string{"--network none", "--cap-drop ALL", "--security-opt no-new-privileges", "--read-only", "--memory 1g",
		"--memory-swap 1g", "--cpus 1", "--pids-limit 256", "--pull=never", "--tmpfs /tmp:rw,size=768m,mode=1777",
		"-v " + filepath.Join(runner, "bin", "sbdoc") + ":/opt/sbdoc:ro", e.images.BaseTag() + " sh -c"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the container lacks %q: %s", want, joined)
		}
	}
	if strings.Count(joined, " -v ") != 1 || strings.Contains(joined, "--privileged") || strings.Contains(joined, "docker.sock") {
		t.Errorf("more than sbdoc is mounted: %s", joined)
	}
	if create[len(create)-1] != "docx" || create[len(create)-3] != previewScript {
		t.Errorf("the script and its argument: %q", create[len(create)-3:])
	}
	name := ""
	for i, a := range create {
		if a == "--name" && i+1 < len(create) {
			name = create[i+1]
		}
	}
	if !strings.HasPrefix(name, "sb-preview-") || len(rm) < 3 || rm[len(rm)-1] != name {
		t.Errorf("the container %q isn't removed after: %v", name, rm)
	}

	// sbdoc's refusal, worded for the user (the file named as the user knows it isn't ours)
	t.Setenv("FAKE_FAIL", "sbdoc: LibreOffice couldn't open document.docx (Error: source file could not be loaded): damaged, or protected by a password?")
	_, err = e.renderPreview(context.Background(), ".docx", doc)
	var pf previewFailure
	if !errors.As(err, &pf) || pf.msg != "LibreOffice couldn't open the file (Error: source file could not be loaded): damaged, or protected by a password?" {
		t.Errorf("a refusal: %v", err)
	}
	t.Setenv("FAKE_FAIL", "Killed")
	if _, err = e.renderPreview(context.Background(), ".docx", doc); err == nil || err.Error() != "LibreOffice couldn't convert it" {
		t.Errorf("an unknown failure: %v", err)
	}
	if got := renderFailure(errors.New("exit status 137: "), time.Second, ".docx"); got.Error() != "LibreOffice ran out of memory (1 GB) on it" {
		t.Errorf("out of memory: %v", got)
	}
	if got := renderFailure(errors.New("signal: killed"), previewTimeout, ".pptx"); got.Error() != "it took LibreOffice longer than 2 minutes" {
		t.Errorf("too long: %v", got)
	}
	// what the container wrote is shown as one plain line: no escape sequences, no marks that
	// turn the text around
	if got := renderFailure(errors.New("exit status 1: sbdoc: bad\x1b[31m part\u202e in\tdocument.docx"), time.Second, ".docx"); got.Error() != "bad[31m part in the file" {
		t.Errorf("a refusal with control characters: %q", got)
	}
}

// The same bytes stored first under a name that is no document's keep that name on their blob:
// the preview is made as the kind of file it was sent as.
func TestPreviewOfBytesStoredUnderAnotherName(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	f := (&fakeRender{out: pdfOut(fakePDF("renamed"), 1)}).install(e)
	data := officeZip(t, "renamed")
	if a, err := e.UploadAttachment(lead.ID, "report.bak", data); err != nil || a.Preview != nil {
		t.Fatalf("a .bak: %+v %v", a, err)
	}
	a, err := e.UploadAttachment(lead.ID, "report.docx", data)
	if err != nil || a.Preview == nil {
		t.Fatalf("the .docx: %+v %v", a, err)
	}
	waitPreview(t, e, a.SHA, store.PreviewReady)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 || f.calls[0] != ".docx" {
		t.Fatalf("renders: %v", f.calls)
	}
}

// A comment on a page of the user's document goes to the coordinator, which can't read it: it
// passes the comment on to an agent, and the file named in it (its .attachments path, in the
// comment's sbdoc command) goes along, not the user's latest file.
func TestDocumentCommentHandsTheFileOn(t *testing.T) {
	e := newTestEngine(t)
	lead := chatOn(t, e, KindOpenAI, "https://api.openai.com/v1", "k")
	ctx := context.Background()
	(&fakeRender{out: pdfOut(fakePDF("x"), 3)}).install(e)
	var docs []*store.Attachment
	for _, n := range []string{"report.docx", "budget.docx"} {
		a, err := e.UploadAttachment(lead.ID, n, officeZip(t, n))
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: "user", Kind: "user", Body: "here", Attachments: []store.Attachment{*a}}); err != nil {
			t.Fatal(err)
		}
		_ = e.st.MarkSent(lead.ID, []string{a.SHA})
		docs = append(docs, a)
	}
	// the coordinator reads them (its turn starts with them)
	rec := httptest.NewRecorder()
	e.ctlHandler(&threadRT{id: lead.ID, ch: make(chan struct{})}).ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
	var cmd Command
	if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil || cmd.Type != "prompt" {
		t.Fatalf("/next %d %s", rec.Code, rec.Body)
	}
	_, _ = e.st.ConfirmMail(lead.ID, cmd.MailIDs)
	waitIdle(t, e)
	comment := "Feedback on report.docx, page 3, the part 10% from the left, 30% from the top, 50% wide, 12% high (`sbdoc text '" +
		AttachmentPath(*docs[0]) + "' --pages 3 --box 0.10,0.30,0.50,0.12`):\n\nShorten this paragraph."
	args, _ := json.Marshal(map[string]string{"role": "writer", "task": comment})
	if _, err := e.callTool(ctx, nil, lead, "spawn_agent", args); err != nil {
		t.Fatal(err)
	}
	kids, err := e.st.Children(lead.ID)
	if err != nil || len(kids) != 1 {
		t.Fatalf("agents: %v %v", kids, err)
	}
	if !e.st.SentAttachment(kids[0].ID, docs[0].SHA) || e.st.SentAttachment(kids[0].ID, docs[1].SHA) {
		t.Fatalf("the agent got report.docx %v, budget.docx %v", e.st.SentAttachment(kids[0].ID, docs[0].SHA), e.st.SentAttachment(kids[0].ID, docs[1].SHA))
	}
}
