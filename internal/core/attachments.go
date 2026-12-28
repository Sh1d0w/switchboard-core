package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif" // DecodeConfig: the sizes of shown images
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Files the user sends with a message. The app uploads each one to the chat as a blob,
// then sends the message with their refs (only files uploaded to that chat). The chat's
// runner fetches the files it was sent over its control socket and writes them into the
// workspace (the host never writes into agent-writable directories), under AttachmentsDir:
// outside every repository, so they're never committed. Images also go to models that can
// see, as image content. Files removed before sending, or never sent, go.
const (
	MaxAttachmentSize = 20 << 20 // per file sent in one request (larger ones: chunkupload.go)
	MaxAttachments    = 10       // per message (their size together: UploadLimits)
	AttachmentsDir    = "/work/.attachments"

	// Inlined images are resent with every request of the session, and the gateway takes
	// 32 MB a request: a few, of moderate size, are shown; the rest are files to read.
	maxInlineImage  = 3500 << 10
	maxInlineImages = 4
	maxInlineSide   = 8000 // pixels

	maxNameBytes = 200
	unsentUpload = 24 * time.Hour // an upload never sent is forgotten after this
)

// visionMimes are the image kinds every vision API takes, as sniffed from the bytes.
var visionMimes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// CleanAttachmentName makes a file name safe to use as one path element: no directories,
// no control, format or line-separator characters, no leading dots, at most 200 bytes.
func CleanAttachmentName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(strings.TrimRight(name, "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) || r == '/' || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	name = strings.TrimLeft(strings.TrimSpace(name), ".")
	if len(name) > maxNameBytes { // keep the extension
		ext := path.Ext(name)
		if len(ext) > 16 {
			ext = ""
		}
		stem := name[:maxNameBytes-len(ext)]
		for !utf8.ValidString(stem) { // not in the middle of a character
			stem = stem[:len(stem)-1]
		}
		name = stem + ext
	}
	if strings.TrimSpace(name) == "" {
		return "file"
	}
	return name
}

// UploadAttachment stores a file the user is about to send to a chat.
func (e *Engine) UploadAttachment(threadID, name string, data []byte) (*store.Attachment, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return nil, err
	}
	return e.storeUpload(t.ID, t.ProjectID, name, data)
}

// storeUpload stores a file uploaded to holder: a chat, or a conversation of Operator's.
func (e *Engine) storeUpload(holder, projectID, name string, data []byte) (*store.Attachment, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("the file is empty")
	}
	if len(data) > MaxAttachmentSize {
		return nil, fmt.Errorf("file too large (max %d MB)", MaxAttachmentSize>>20)
	}
	name = CleanAttachmentName(name)
	sp, err := spoolTo(e.uploadsDir(), "in-", bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	b := &store.Blob{SHA: sp.sha, Mime: blobMime(name, sp.head), Size: sp.size, Name: name, ProjectID: projectID}
	// The file and both rows settle together: removeBlobs (a delete of the same bytes
	// elsewhere) waits for blobMu, and finds the blob kept by this upload.
	if err := e.keepSpool(sp.path, sp.sha, func() error { return e.st.PutBlobUpload(b, holder, name) }); err != nil {
		os.Remove(sp.path)
		return nil, err
	}
	if have, err := e.st.Blob(b.SHA); err == nil { // (the same bytes stored before: their row's)
		b.Mime, b.Size = have.Mime, have.Size
	}
	w, h := e.imageSize(b.SHA)
	// a document's preview is made from now (previews.go): it's often ready when the message goes
	return &store.Attachment{SHA: b.SHA, Name: name, Mime: b.Mime, Size: b.Size, W: w, H: h, Preview: e.previewOf(b.SHA, name, true)}, nil
}

// DropAttachment forgets a file uploaded to a chat and not sent (removed in the composer):
// it's gone from the server at once, unless something else has the same bytes.
func (e *Engine) DropAttachment(threadID, sha string) error {
	if _, err := e.st.Thread(threadID); err != nil {
		return err
	}
	return e.dropUpload(threadID, sha)
}

// dropUpload forgets an unsent file of holder's (storeUpload's).
func (e *Engine) dropUpload(holder, sha string) error {
	if !store.ValidBlobSHA(sha) {
		return fmt.Errorf("bad attachment %q", sha)
	}
	orphans, err := e.st.DropUpload(holder, sha)
	e.removeBlobs(orphans)
	return err
}

// sweepUploads forgets files uploaded and never sent, chunked uploads left unfinished, and
// the files runners streamed out that no call named (blobstream.go).
func (e *Engine) sweepUploads() {
	orphans, err := e.st.SweepUploads(unsentUpload)
	if err != nil {
		log.Printf("sweeping unsent uploads: %v", err)
	}
	e.removeBlobs(orphans)
	e.sweepPendingUploads()
	e.sweepOperatorDrafts()
	e.sweepHeldBlobs()
	e.sweepStrayBlobs()
}

// resolveAttachments checks the refs a message carries: only files uploaded to this chat,
// their type and size the server's, only the name the client's (cleaned); together no more
// than the server's limit for a message (UploadLimits).
func (e *Engine) resolveAttachments(threadID string, refs []store.Attachment) ([]store.Attachment, error) {
	lim := e.UploadLimits()
	if len(refs) > MaxAttachments {
		return nil, fmt.Errorf("too many attachments (max %d)", MaxAttachments)
	}
	var out []store.Attachment
	var total int64
	for _, r := range refs {
		if !store.ValidBlobSHA(r.SHA) {
			return nil, fmt.Errorf("bad attachment %q", r.SHA)
		}
		b, err := e.st.Blob(r.SHA)
		if err != nil || !e.st.Uploaded(threadID, r.SHA) {
			return nil, fmt.Errorf("attachment %s was not uploaded to this chat", CleanAttachmentName(r.Name))
		}
		name := r.Name
		if name == "" {
			name = b.Name
		}
		total += b.Size
		w, h := e.imageSize(b.SHA)
		out = append(out, store.Attachment{SHA: b.SHA, Name: CleanAttachmentName(name), Mime: b.Mime, Size: b.Size, W: w, H: h,
			Preview: e.previewOf(b.SHA, CleanAttachmentName(name), false)})
	}
	if total > lim.MaxMessage {
		return nil, fmt.Errorf("attachments too large together (max %s)", sizeLimit(lim.MaxMessage))
	}
	return out, nil
}

// AttachmentPath is where a file lands in the chat's workspace: one folder per file, so
// two files of the same name (two pasted screenshots) never overwrite each other.
func AttachmentPath(a store.Attachment) string {
	return AttachmentsDir + "/" + a.SHA[:12] + "/" + CleanAttachmentName(a.Name)
}

// PromptFile is a file the runner writes into the workspace before handing the agent the
// text that mentions it; with Image, it also shows it to the model.
type PromptFile struct {
	SHA   string `json:"sha"`
	Path  string `json:"path"`
	Mime  string `json:"mime,omitempty"`
	Image bool   `json:"image,omitempty"`
}

// promptFiles lists files for the runner to write (none shown as images).
func promptFiles(atts []store.Attachment) []PromptFile {
	out := make([]PromptFile, 0, len(atts))
	for _, a := range atts {
		out = append(out, PromptFile{SHA: a.SHA, Path: AttachmentPath(a)})
	}
	return out
}

// blobImage reads the blob's own bytes for its image type and size in pixels: the stored mime
// may come from an earlier upload of the same bytes under another name (blobs are
// content-addressed). ("", 0, 0) for anything else.
func (e *Engine) blobImage(sha string) (mime string, w, h int) {
	f, err := os.Open(e.BlobPath(sha))
	if err != nil {
		return "", 0, 0
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	mime = http.DetectContentType(head[:n])
	if !visionMimes[mime] {
		return "", 0, 0
	}
	if mime == "image/webp" {
		w, h = webpSize(head[:n])
	} else if _, err := f.Seek(0, io.SeekStart); err == nil {
		if c, _, err := image.DecodeConfig(f); err == nil {
			w, h = c.Width, c.Height
		}
	}
	if w <= 0 || h <= 0 {
		return "", 0, 0
	}
	return mime, w, h
}

// inlineImage is the blob's image type when it's a kind every vision API takes, of a sane
// size ("" otherwise).
func (e *Engine) inlineImage(sha string) string {
	mime, w, h := e.blobImage(sha)
	if mime == "" || w > maxInlineSide || h > maxInlineSide {
		return ""
	}
	return mime
}

// imageSize is an image blob's size in pixels (0, 0 for anything else): the apps reserve the
// room an image takes before it loads, so the transcript doesn't jump when it does.
func (e *Engine) imageSize(sha string) (int, int) {
	_, w, h := e.blobImage(sha)
	return w, h
}

// webpSize reads a WebP's canvas size from its first chunk.
func webpSize(b []byte) (int, int) {
	if len(b) < 30 || !bytes.Equal(b[0:4], []byte("RIFF")) || !bytes.Equal(b[8:12], []byte("WEBP")) {
		return 0, 0
	}
	switch string(b[12:16]) {
	case "VP8 ":
		if b[23] != 0x9d || b[24] != 0x01 || b[25] != 0x2a {
			return 0, 0
		}
		return int(binary.LittleEndian.Uint16(b[26:]) & 0x3fff), int(binary.LittleEndian.Uint16(b[28:]) & 0x3fff)
	case "VP8L":
		if b[20] != 0x2f {
			return 0, 0
		}
		v := binary.LittleEndian.Uint32(b[21:])
		return int(v&0x3fff) + 1, int(v>>14&0x3fff) + 1
	case "VP8X":
		w := int(b[24]) | int(b[25])<<8 | int(b[26])<<16
		h := int(b[27]) | int(b[28])<<8 | int(b[29])<<16
		return w + 1, h + 1
	}
	return 0, 0
}

// mailFiles lists the files in these messages for the runner, and which of them are shown
// to the model as images (only with inline, at the start of a turn, and for a model that
// can see).
func (e *Engine) mailFiles(t *store.Thread, mails []store.Mail, inline bool) ([]PromptFile, map[string]bool) {
	vision := false
	if inline {
		if m, err := e.st.Model(t.ModelID); err == nil && m.Caps.Vision != nil && *m.Caps.Vision {
			vision = true
		}
	}
	var files []PromptFile
	shown := map[string]bool{}
	for _, m := range mails {
		for _, a := range m.Attachments {
			f := PromptFile{SHA: a.SHA, Path: AttachmentPath(a)}
			if vision && len(shown) < maxInlineImages && a.Size <= maxInlineImage {
				if mime := e.inlineImage(a.SHA); mime != "" {
					f.Mime, f.Image = mime, true
					shown[f.Path] = true
				}
			}
			files = append(files, f)
		}
	}
	return files, shown
}

// attachmentNote is what the agent reads about a message's files.
func attachmentNote(atts []store.Attachment, shown map[string]bool) string {
	if len(atts) == 0 {
		return ""
	}
	lines := []string{"[The user attached these files. They are saved in your workspace, outside the repositories:"}
	for _, a := range atts {
		p := AttachmentPath(a)
		l := fmt.Sprintf("- %q (%s, %s)", p, strings.TrimSpace(strings.Split(fileMime(a), ";")[0]), humanSize(a.Size))
		if shown[p] {
			l += ", also shown to you as an image"
		}
		lines = append(lines, l)
	}
	return strings.Join(lines, "\n") + "]"
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// A tool call that hands over messages (wait_for_messages) reports their files to the
// runner's MCP bridge through its request context.
type filesKey struct{}

func withFiles(ctx context.Context, files *[]PromptFile) context.Context {
	return context.WithValue(ctx, filesKey{}, files)
}

func addFiles(ctx context.Context, files []PromptFile) {
	if p, ok := ctx.Value(filesKey{}).(*[]PromptFile); ok {
		*p = append(*p, files...)
	}
}

// handFiles: the files an agent passes on with a task or message (any kind of file: the
// runner copies bytes). Those it holds (the user sent them to its chat, or another agent
// handed them on) that the text names: by their folder (.attachments/<first 12 of the id>/),
// or by their name as a word of its own (not part of another path or a longer name), newest
// first. With userFiles (a spawn_agent call) a task naming none gets the files of the user's
// latest message with files that the sender read in the last two hours (a coordinator
// paraphrasing "the attached doc"). Files the recipient already holds aren't handed again.
// Each is granted to the recipient, whose runner fetches it to the same path, and goes on
// the mail. On 2026-12-07 a coordinator passed a planner the path of a .docx the user sent
// it, which the planner's workspace never had.
func (e *Engine) handFiles(from, to *store.Thread, text string, userFiles bool) []store.Attachment {
	held, _ := e.st.SentFiles(from.ID)
	if len(held) == 0 {
		return nil
	}
	var out []store.Attachment
	seen := map[string]bool{}
	add := func(a store.Attachment) {
		if k := a.SHA + "/" + a.Name; !seen[k] && len(out) < MaxAttachments && e.st.SentAttachment(from.ID, a.SHA) && !e.st.SentAttachment(to.ID, a.SHA) {
			seen[k] = true
			out = append(out, a)
		}
	}
	for i := len(held) - 1; i >= 0; i-- { // named by path first
		if strings.Contains(text, held[i].SHA[:12]) {
			add(held[i])
		}
	}
	lower := strings.ToLower(text)
	for i := len(held) - 1; i >= 0; i-- { // then by name, newest first
		if namesFile(lower, strings.ToLower(CleanAttachmentName(held[i].Name))) {
			add(held[i])
		}
	}
	if userFiles && len(out) == 0 {
		for _, a := range e.st.RecentUserFiles(from.ID, time.Now().Add(-2*time.Hour).UnixMilli()) {
			add(a)
		}
	}
	var granted []store.Attachment
	for _, a := range out {
		if err := e.st.GrantUpload(to.ID, store.Attachment{SHA: a.SHA, Name: CleanAttachmentName(a.Name)}); err != nil {
			log.Printf("handing %s to %s: %v", a.SHA[:12], to.ID, err)
			continue
		}
		granted = append(granted, a)
	}
	return granted
}

// namesFile: text (lower case) mentions the file name as a word of its own: not inside a
// path (another file's, a repository's: "src/README.md", ".attachments/<id>/x.png") nor a
// longer name ("release-notes.txt" for "notes.txt").
func namesFile(text, name string) bool {
	if len(name) < 4 {
		return false
	}
	for i := 0; ; {
		j := strings.Index(text[i:], name)
		if j < 0 {
			return false
		}
		j += i
		before, after := byte(' '), byte(' ')
		if j > 0 {
			before = text[j-1]
		}
		if k := j + len(name); k < len(text) {
			after = text[k]
			if after == '.' && k+1 < len(text) && nameChar(text[k+1]) {
				after = 'a' // ("notes.txt.bak": a longer name; a sentence's full stop isn't)
			}
		}
		if !nameChar(before) && before != '/' && before != '\\' && before != '.' && !nameChar(after) {
			return true
		}
		i = j + 1
	}
}

func nameChar(c byte) bool {
	return c == '-' || c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// handedNote is what the recipient reads about the files that came with an agent's task or
// message.
func handedNote(atts []store.Attachment, shown map[string]bool) string {
	note := attachmentNote(atts, shown)
	return strings.Replace(note, "[The user attached these files.", "[Files the user sent, passed on to you with this message.", 1)
}

// handedLine is what the sender reads about the files it passed on; when none went with a
// text that speaks of an attachment, how to send one.
func (e *Engine) handedLine(from *store.Thread, atts []store.Attachment, text string) string {
	if len(atts) == 0 {
		if held, _ := e.st.SentFiles(from.ID); len(held) > 0 && strings.Contains(strings.ToLower(text), "attach") {
			return " No files went with it: name a file by its path (or its name) in the text for the recipient to have it."
		}
		return ""
	}
	names := make([]string, len(atts))
	for i, a := range atts {
		names[i] = fmt.Sprintf("%q", AttachmentPath(a))
	}
	return " These files went with it, at the same paths in the recipient's workspace: " + strings.Join(names, ", ") + "."
}

// fileNames: the names of files passed on, for the apps (agent_message "files").
func fileNames(atts []store.Attachment) []string {
	out := make([]string, len(atts))
	for i, a := range atts {
		if out[i] = a.Name; out[i] == "" {
			out[i] = path.Base(AttachmentPath(a))
		}
	}
	return out
}

// withHanded is an agent's framed message followed by Switchboard's note on the files that
// came with it (outside the frame: the agent's words can't imitate it).
func withHanded(msg string, atts []store.Attachment, shown map[string]bool) string {
	if len(atts) == 0 {
		return msg
	}
	return msg + "\n\n" + handedNote(atts, shown)
}

// officeMimes: documents that are zip archives inside (DetectContentType says application/zip).
var officeMimes = map[string]string{
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".odt":  "application/vnd.oasis.opendocument.text",
	".ods":  "application/vnd.oasis.opendocument.spreadsheet",
	".odp":  "application/vnd.oasis.opendocument.presentation",
	".epub": "application/epub+zip",
}

// leanFilesNote: a main chat has no shell, and its read tool opens text and images only
// (said when the user sent it anything else).
const leanFilesNote = "[You can't open the files above that aren't text or images: an agent can, with its shell. " +
	"An agent you start gets the files its task names (by path or name; with none named, those of the user's latest message with files), at the same paths, and so does one you message naming them. " +
	"Never tell the user a file didn't arrive because you can't open it here.]"

// opaqueFile: a file a main chat's read tool can't open (not text, not an image).
func opaqueFile(a store.Attachment) bool {
	m := strings.TrimSpace(strings.Split(fileMime(a), ";")[0])
	return !strings.HasPrefix(m, "text/") && !strings.HasPrefix(m, "image/") && m != "application/json" && m != "application/xml"
}

// fileMime: the type to show for a file. A .docx stored before Office types were named (or
// first uploaded under another name) sniffed as a zip archive.
func fileMime(a store.Attachment) string {
	if t, ok := officeMimes[strings.ToLower(path.Ext(a.Name))]; ok && strings.HasPrefix(a.Mime, "application/zip") {
		return t
	}
	return a.Mime
}

// isLean: the chat runs without a shell now (a project's main chat; leanNow).
func (e *Engine) isLean(threadID string) bool {
	t, err := e.st.Thread(threadID)
	return err == nil && e.leanNow(t)
}
