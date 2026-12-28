package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Document previews (TRANS-014). A PDF, Word or PowerPoint file in a chat is shown by the apps
// as its pages: they draw them from a PDF (QtPdf, Android's PdfRenderer), the document's
// preview, kept as a blob of its own (store/previews.go). A PDF is its own preview. An agent's
// attachment brings the PDF its runner made for the look before attach (runner/document.ts);
// for the user's uploads, and an agent's file that came without one, the control plane makes it
// with LibreOffice (sbdoc pdf) in a throwaway container: no network, no capabilities, a
// read-only root, 1 GB, 1 CPU, 2 minutes, the document on stdin and only sbdoc mounted (the
// access-decisions register). One at a time; a restart takes up those under way.
//
// The apps get the preview on the file: user_message attachments[].preview, media.preview, and
// an attachment_preview event {sha, preview} when it's made or fails.

const (
	maxPreviewSize = 50 << 20 // a preview PDF made from an Office file
	// an Office file a preview is made of (held whole in memory for the converter; a chunked
	// upload may be gigabytes: chunkupload.go)
	maxPreviewSource = 50 << 20
	maxPreviewPages  = 500
	previewTimeout   = 120 * time.Second
)

// previewUnits: the documents the apps preview, by extension, and what their pages are called.
var previewUnits = map[string]string{
	".pdf": "page", ".docx": "page", ".doc": "page", ".odt": "page", ".rtf": "page",
	".pptx": "slide", ".ppt": "slide", ".odp": "slide",
}

// documentKind is the file's extension (lower case, with its dot) and unit when it's a document
// the apps preview: the name says so and the bytes agree. ("", "") for anything else.
func documentKind(name string, head []byte) (ext, unit string) {
	ext = strings.ToLower(path.Ext(name))
	unit, ok := previewUnits[ext]
	if !ok {
		return "", ""
	}
	switch ext {
	case ".pdf":
		ok = bytes.HasPrefix(head, []byte("%PDF"))
	case ".docx", ".pptx", ".odt", ".odp":
		ok = bytes.HasPrefix(head, []byte("PK\x03\x04"))
	case ".doc", ".ppt":
		ok = bytes.HasPrefix(head, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"))
	case ".rtf":
		ok = bytes.HasPrefix(head, []byte(`{\rtf`))
	}
	if !ok {
		return "", ""
	}
	return ext, unit
}

// blobHead is the first bytes of a stored file.
func (e *Engine) blobHead(sha string) []byte {
	f, err := os.Open(e.BlobPath(sha))
	if err != nil {
		return nil
	}
	defer f.Close()
	head := make([]byte, 16)
	n, _ := io.ReadFull(f, head)
	return head[:n]
}

// previewOf is the preview of a file the user uploads or sends (nil: not a document), started
// when it has none yet. With retry (an upload: the user trying again), a failed one is made again.
func (e *Engine) previewOf(sha, name string, retry bool) *store.Preview {
	ext, unit := documentKind(name, e.blobHead(sha))
	if ext == "" {
		return nil
	}
	if p, err := e.st.BlobPreview(sha); err == nil && (p.State != store.PreviewFailed || !retry) {
		return p
	}
	if ext == ".pdf" { // nothing to make: the apps draw it and count its pages
		b, err := e.st.Blob(sha)
		if err != nil {
			return nil
		}
		p := store.Preview{State: store.PreviewReady, SHA: sha, Unit: unit, Size: b.Size}
		if err := e.st.SetPreview(sha, p, nil); err != nil {
			return nil
		}
		return &p
	}
	return e.queuePreview(sha, ext, unit)
}

// queuePreview has the control plane make a document's preview, as the kind of file it was sent
// as (ext); the preview as it is now.
func (e *Engine) queuePreview(sha, ext, unit string) *store.Preview {
	if err := e.st.SetPreview(sha, store.Preview{State: store.PreviewPending, Unit: unit, Ext: ext}, nil); err != nil {
		return nil
	}
	e.previews.add(e, sha)
	return &store.Preview{State: store.PreviewPending, Unit: unit}
}

// previewQueue: documents waiting for the control plane to make their previews, made one at a
// time (LibreOffice takes a CPU and up to a GB).
type previewQueue struct {
	mu      sync.Mutex
	queue   []string
	queued  map[string]bool
	running bool
}

func (q *previewQueue) add(e *Engine, sha string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.queued[sha] {
		return
	}
	if q.queued == nil {
		q.queued = map[string]bool{}
	}
	q.queued[sha] = true
	q.queue = append(q.queue, sha)
	if !q.running {
		q.running = e.goBG(func() { q.work(e) }) // (none after Close: a restart takes it up)
	}
}

func (q *previewQueue) work(e *Engine) {
	for {
		q.mu.Lock()
		if len(q.queue) == 0 || e.bgCtx.Err() != nil {
			q.running = false
			q.mu.Unlock()
			return
		}
		sha := q.queue[0]
		q.queue = q.queue[1:]
		delete(q.queued, sha)
		q.mu.Unlock()
		e.makePreview(e.bgCtx, sha)
	}
}

// resumePreviews takes up the previews a restart stopped.
func (e *Engine) resumePreviews() {
	shas, err := e.st.PendingPreviews()
	if err != nil {
		log.Printf("previews: %v", err)
		return
	}
	for _, sha := range shas {
		e.previews.add(e, sha)
	}
}

// previewMade is what the control plane's render gives back.
type previewMade struct {
	PDF   []byte
	Pages int
}

// previewFailure is a reason the user reads ("No preview: …"), one line.
type previewFailure struct{ msg string }

func (f previewFailure) Error() string { return f.msg }

// makePreview makes a document's preview and tells the chats that show it.
func (e *Engine) makePreview(ctx context.Context, sha string) {
	b, err := e.st.Blob(sha)
	if err != nil {
		return // (gone meanwhile: its preview row went with it)
	}
	// (the kind it was queued as: the same bytes stored earlier under another name, "report.bak"
	// then "report.docx", keep the first name on their blob)
	name := b.Name
	if p, err := e.st.BlobPreview(sha); err == nil && p.Ext != "" {
		name = "document" + p.Ext
	}
	ext, unit := documentKind(name, e.blobHead(sha))
	if ext == "" || ext == ".pdf" { // (never queued: a PDF is its own preview)
		e.finishPreview(sha, b.Name, "page", nil, 0, previewFailure{"it isn't a document Switchboard makes previews of"})
		return
	}
	if b.Size > maxPreviewSource {
		e.finishPreview(sha, b.Name, unit, nil, 0, previewFailure{fmt.Sprintf("it is over %d MB", maxPreviewSource>>20)})
		return
	}
	data, err := os.ReadFile(e.BlobPath(sha))
	if err != nil {
		e.finishPreview(sha, b.Name, unit, nil, 0, previewFailure{"the file can't be read on the server"})
		return
	}
	render := e.previewRender
	if render == nil {
		render = e.renderPreview
	}
	start := time.Now()
	m, err := render(ctx, ext, data)
	if ctx.Err() != nil {
		return // (shutting down: still pending, taken up at the next start)
	}
	if err == nil {
		log.Printf("previews: %s (%s) made in %s: %d pages, %.1f MB", sha[:12], ext, time.Since(start).Round(time.Millisecond), m.Pages, float64(len(m.PDF))/(1<<20))
		e.finishPreview(sha, b.Name, unit, m.PDF, m.Pages, nil)
		return
	}
	log.Printf("previews: %s (%s): %v", sha[:12], ext, err)
	e.finishPreview(sha, b.Name, unit, nil, 0, err)
}

// checkPreviewPDF: a preview PDF within the limits.
func checkPreviewPDF(pdf []byte, pages int, unit string) error {
	switch {
	case !bytes.HasPrefix(pdf, []byte("%PDF")):
		return previewFailure{"the PDF made from it isn't one"}
	case len(pdf) > maxPreviewSize:
		return previewFailure{fmt.Sprintf("its PDF is over %d MB", maxPreviewSize>>20)}
	case pages < 1:
		return previewFailure{fmt.Sprintf("it has no %ss", unit)}
	case pages > maxPreviewPages:
		return previewFailure{fmt.Sprintf("it has %d %ss: previews stop at %d", pages, unit, maxPreviewPages)}
	}
	return nil
}

// finishPreview stores a document's preview, made (pdf) or failed (fail), and tells the chats
// that show the document. A document deleted meanwhile keeps nothing.
func (e *Engine) finishPreview(sha, name, unit string, pdf []byte, pages int, fail error) *store.Preview {
	if fail == nil {
		fail = checkPreviewPDF(pdf, pages, unit)
	}
	p := store.Preview{State: store.PreviewFailed, Unit: unit}
	var pb *store.Blob
	if fail != nil {
		var f previewFailure
		if errors.As(fail, &f) {
			p.Error = f.msg
		} else {
			p.Error = "it couldn't be made on the server"
		}
	} else {
		sum := sha256.Sum256(pdf)
		p = store.Preview{State: store.PreviewReady, SHA: hex.EncodeToString(sum[:]), Pages: pages, Unit: unit, Size: int64(len(pdf))}
		stem := strings.TrimSuffix(name, path.Ext(name))
		pb = &store.Blob{SHA: p.SHA, Mime: "application/pdf", Size: p.Size, Name: CleanAttachmentName(stem + ".pdf")}
		if d, err := e.st.Blob(sha); err == nil {
			pb.ProjectID = d.ProjectID
		}
	}
	// the PDF's file, then its row with the preview's (as PutBlob: a crash leaves a spare file at
	// most); a delete of either settles before or after, never between
	e.blobMu.Lock()
	wrote := false
	if pb != nil {
		if _, err := os.Stat(e.BlobPath(pb.SHA)); err != nil {
			if err := osutil.WriteFile(e.BlobPath(pb.SHA), bytes.NewReader(pdf), 0o600); err != nil {
				log.Printf("previews: writing %s: %v", sha[:12], err)
				p, pb = store.Preview{State: store.PreviewFailed, Unit: unit, Error: "it couldn't be stored on the server"}, nil
			} else {
				wrote = true
			}
		}
	}
	err := e.st.SetPreview(sha, p, pb)
	if err != nil && wrote {
		if _, berr := e.st.Blob(pb.SHA); errors.Is(berr, store.ErrNotFound) {
			_ = os.Remove(e.BlobPath(pb.SHA))
		}
	}
	e.blobMu.Unlock()
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("previews: %s: %v", sha[:12], err)
		}
		return nil
	}
	e.announcePreview(sha, &p)
	return &p
}

// announcePreview tells every chat that shows the file (a user's message with it, an agent's
// media row) its preview now: the apps update its cards.
func (e *Engine) announcePreview(sha string, p *store.Preview) {
	chats, err := e.st.FileChats(sha)
	if err != nil {
		log.Printf("previews: %s: %v", sha[:12], err)
		return
	}
	for _, c := range chats {
		e.Emit(c.ProjectID, c.ThreadID, "attachment_preview", map[string]any{"sha": sha, "preview": p}, false)
	}
	convs, err := e.st.OpFileConversations(sha)
	if err != nil {
		log.Printf("previews: %s: %v", sha[:12], err)
	}
	for _, id := range convs {
		e.opEmit(id, "", "attachment_preview", map[string]any{"sha": sha, "preview": p}, false)
	}
}

// recheckPreviews: a preview that settled while the event carrying its earlier state was being
// written (made just before the event was stored, it looked for chats showing the file too
// early): said again. An app may get it twice; it applies both.
func (e *Engine) recheckPreviews(sent map[string]*store.Preview) {
	for sha, was := range sent {
		if was == nil || was.State != store.PreviewPending {
			continue
		}
		if p, err := e.st.BlobPreview(sha); err == nil && p.State != store.PreviewPending {
			e.announcePreview(sha, p)
		}
	}
}

// sentPreviews: the previews a message's files went with, by file.
func sentPreviews(atts []store.Attachment) map[string]*store.Preview {
	out := map[string]*store.Preview{}
	for _, a := range atts {
		if a.Preview != nil {
			out[a.SHA] = a.Preview
		}
	}
	return out
}

// agentPreview is the preview of a document an agent attaches: the PDF its runner made for the
// look (pdfB64, its page count pages; a PDF's own count), else one the control plane makes.
func (e *Engine) agentPreview(doc *store.Blob, head []byte, pdfB64 string, pages int) *store.Preview {
	ext, unit := documentKind(doc.Name, head)
	if ext == "" {
		return nil
	}
	if pages < 0 || pages > 100000 {
		pages = 0
	}
	if ext == ".pdf" {
		p := store.Preview{State: store.PreviewReady, SHA: doc.SHA, Pages: pages, Unit: unit, Size: doc.Size}
		if err := e.st.SetPreview(doc.SHA, p, nil); err != nil {
			return nil
		}
		return &p
	}
	if p, err := e.st.BlobPreview(doc.SHA); err == nil && p.State == store.PreviewReady {
		return p // (the same document again)
	}
	if pdfB64 != "" {
		if pdf, err := base64.StdEncoding.DecodeString(pdfB64); err == nil && len(pdf) > 0 && checkPreviewPDF(pdf, pages, unit) == nil {
			return e.finishPreview(doc.SHA, doc.Name, unit, pdf, pages, nil)
		}
	}
	return e.queuePreview(doc.SHA, ext, unit)
}

// mediaPath is the path an agent attached, for the apps' comments (the agent reads that part
// with sbdoc): under /work, one line, at most 1024 bytes; "" otherwise.
func mediaPath(p string) string {
	if !strings.HasPrefix(p, "/work/") || len(p) > 1024 || !utf8.ValidString(p) || strings.Contains(p, "/../") {
		return ""
	}
	for _, r := range p {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ""
		}
	}
	return p
}

// ---- the control plane's render ----

// previewScript runs in the container: the document (stdin) as /tmp/in/document.EXT (a name of
// ours, never the user's), sbdoc's PDF of it, then "SBPREVIEW <pages>" and the PDF on stdout.
const previewScript = `set -eu
mkdir -p /tmp/in /tmp/work
f="/tmp/in/document.$1"
cat > "$f"
python3 -I /opt/sbdoc pdf "$f" -o /tmp/out.pdf >/dev/null
n=$(pdfinfo /tmp/out.pdf 2>/dev/null | sed -n 's/^Pages:[[:space:]]*//p')
printf 'SBPREVIEW %s\n' "${n:-0}"
cat /tmp/out.pdf
`

// (checkContainer puts the exit status before stderr's first line: "exit status 1: sbdoc: …")
var sbdocSaid = regexp.MustCompile(`(?m)(?:^|^exit status \d+: )sbdoc: (.+)$`)

// textScript is previewScript for a document's text (operatorfiles.go).
const textScript = `set -eu
mkdir -p /tmp/in /tmp/work
f="/tmp/in/document.$1"
cat > "$f"
python3 -I /opt/sbdoc text "$f" > /tmp/out.txt
head -c "$2" /tmp/out.txt
`

// documentText is a document's text (at most limit bytes), read in the previews' container.
func (e *Engine) documentText(ctx context.Context, ext string, data []byte, limit int) (string, error) {
	return e.runSbdoc(ctx, ext, data, limit, textScript, strconv.Itoa(limit))
}

// renderPreview makes an Office file's PDF in a throwaway container from the chat image.
func (e *Engine) renderPreview(ctx context.Context, ext string, data []byte) (previewMade, error) {
	out, err := e.runSbdoc(ctx, ext, data, maxPreviewSize+64, previewScript)
	if err != nil {
		return previewMade{}, err
	}
	head, pdf, ok := strings.Cut(out, "\n")
	pages, perr := strconv.Atoi(strings.TrimPrefix(head, "SBPREVIEW "))
	if !ok || !strings.HasPrefix(head, "SBPREVIEW ") || perr != nil {
		return previewMade{}, previewFailure{"LibreOffice gave no PDF"}
	}
	return previewMade{PDF: []byte(pdf), Pages: pages}, nil
}

// runSbdoc runs a script of ours on a document in the throwaway container: its output, at most
// limit bytes.
func (e *Engine) runSbdoc(ctx context.Context, ext string, data []byte, limit int, script string, args ...string) (string, error) {
	sbdoc := filepath.Join(e.cfg.RunnerDir, "bin", "sbdoc")
	if fi, err := os.Stat(sbdoc); e.cfg.RunnerDir == "" || err != nil || !fi.Mode().IsRegular() {
		return "", previewFailure{"the server has no document tools (sbdoc)"}
	}
	bctx, cancel := context.WithTimeout(ctx, 30*time.Minute) // (a first build of the chat image)
	tag, _, err := e.images.Base(bctx, func(string) {})
	cancel()
	if err != nil {
		return "", previewFailure{"the chat image isn't available on the server"}
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	start := time.Now()
	out, err := checkContainer(ctx, previewTimeout, "sb-preview-"+hex.EncodeToString(b), string(data), limit,
		append(append(e.previewFlags(sbdoc), tag, "sh", "-c", script, "sh", strings.TrimPrefix(ext, ".")), args...)...)
	if err != nil {
		return "", renderFailure(err, time.Since(start), ext)
	}
	return out, nil
}

// previewFlags: the render container's limits, on top of checkContainer's (no network, no
// capabilities, no new privileges; its 512 MB and 128 processes raised, the later flag wins).
func (e *Engine) previewFlags(sbdoc string) []string {
	return []string{"--user", Owner{e.cfg.UID, e.cfg.GID}.RunAs(), "--cpus", "1", "--memory", "1g", "--memory-swap", "1g",
		"--pids-limit", "256", "--read-only", "--tmpfs", "/tmp:rw,size=768m,mode=1777", "-e", "SB_WORK_DIR=/tmp/work",
		"-v", sbdoc + ":/opt/sbdoc:ro"}
}

// plainLine: text that came out of the render container (what parsed the user's file wrote it), safe
// to show as one line: no control or format characters (escape sequences, marks that turn the
// text around), white space as spaces.
func plainLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == utf8.RuneError || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Co, unicode.Zl, unicode.Zp):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))), " ")
}

// renderFailure words why a render failed, for the user.
func renderFailure(err error, took time.Duration, ext string) error {
	msg := err.Error()
	switch {
	case took >= previewTimeout-time.Second || errors.Is(err, context.DeadlineExceeded):
		return previewFailure{fmt.Sprintf("it took LibreOffice longer than %d minutes", int(previewTimeout/time.Minute))}
	case strings.Contains(msg, "too much output"):
		return previewFailure{fmt.Sprintf("its PDF is over %d MB", maxPreviewSize>>20)}
	case strings.Contains(msg, "exit status 137"):
		return previewFailure{"LibreOffice ran out of memory (1 GB) on it"}
	}
	if m := sbdocSaid.FindStringSubmatch(msg); m != nil {
		said := strings.ReplaceAll(m[1], "document"+ext, "the file")
		return previewFailure{clip(strings.TrimSpace(plainLine(said)), 200)}
	}
	if strings.Contains(msg, "executable file not found") || strings.Contains(msg, "Cannot connect to the Docker daemon") {
		return previewFailure{"the server can't run Docker"}
	}
	return previewFailure{"LibreOffice couldn't convert it"}
}
