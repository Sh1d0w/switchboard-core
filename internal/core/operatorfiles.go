package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- files the user attaches in Operator ----------

// A conversation holds the files uploaded to it as a chat holds its own (store/uploads.go, the
// conversation's id as the chat's), with the same limits; sent ones stay until it is deleted.
// Operator reads them from the blob store through read_file, and sees images when its model
// can: nothing is run, and nothing is written to a workspace, unless the user approves a card
// that passes a file on to a chat (operatorwork.go).

const (
	opFileMax     = 2 << 20  // the most of a file's text Operator reads
	opFileOverlap = 64 << 10 // read past it for the mask, never shown: a secret cut at the end would pass it
	opFilesListed = 40       // files a list names (the newest)
	opImageTokens = 1600     // about what a shown image takes of the context
	opDocsKept    = 4        // documents whose text stays in memory, for the next page
)

// opNoDocText is what sbdoc prints of a document whose pages all hold no text.
var opNoDocText = regexp.MustCompile(`^(?:\s*--- Page \d+ ---)*\s*\(no text on [^\n]*\s*$`)

// opDocSlot: one document is read at a time.
var opDocSlot = make(chan struct{}, 1)

// opHeld checks that a conversation takes files.
func (e *Engine) opHeld(id string) error {
	c, err := e.st.OpConversation(id)
	if err == nil && c.ReadOnly {
		return errOpReadOnly()
	}
	return err
}

// UploadOperatorAttachment is UploadAttachment for a conversation.
func (e *Engine) UploadOperatorAttachment(id, name string, data []byte) (*store.Attachment, error) {
	if err := e.opHeld(id); err != nil {
		return nil, err
	}
	a, err := e.storeUpload(id, "", name, data)
	if err == nil {
		a.Note = e.opFileNote(*a)
	}
	return a, err
}

// StartOperatorUpload is StartUpload for a conversation.
func (e *Engine) StartOperatorUpload(id, name string, size int64) (*store.PendingUpload, error) {
	if err := e.opHeld(id); err != nil {
		return nil, err
	}
	return e.startUpload(id, name, size)
}

// DropOperatorAttachment is DropAttachment for a conversation.
func (e *Engine) DropOperatorAttachment(id, sha string) error {
	if _, err := e.st.OpConversation(id); err != nil {
		return err
	}
	return e.dropUpload(id, sha)
}

// sweepOperatorDrafts deletes the conversations an app made for files, never sent to, and didn't
// come back to delete.
func (e *Engine) sweepOperatorDrafts() {
	ids, err := e.st.OpDrafts(unsentUpload)
	if err != nil {
		log.Printf("sweeping Operator's empty conversations: %v", err)
	}
	for _, id := range ids {
		if err := e.DeleteOperatorConversation(id); err != nil {
			log.Printf("sweeping Operator's empty conversation %s: %v", id, err)
		}
	}
}

// What Operator can do with a file.
type opFileKind int

const (
	opFileOther opFileKind = iota // nothing
	opFileText
	opFileDocument // its text, read by sbdoc in a container
	opFileImage
)

// opKindOf tells a file's kind from its bytes (a document's by its name too), and why it's
// opFileOther.
func (e *Engine) opKindOf(a store.Attachment) (kind opFileKind, why string) {
	f, err := os.Open(e.BlobPath(a.SHA))
	if err != nil {
		return opFileOther, "it is gone from the server"
	}
	defer f.Close()
	head := make([]byte, 8<<10)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if ext, _ := documentKind(a.Name, head); ext != "" {
		if a.Size > maxPreviewSource {
			return opFileOther, fmt.Sprintf("a document over %d MB is too large to open", maxPreviewSource>>20)
		}
		return opFileDocument, ""
	}
	mime := http.DetectContentType(head)
	switch {
	case visionMimes[mime]:
		if a.Size > maxInlineImage || e.inlineImage(a.SHA) == "" {
			return opFileOther, "the image is too large to be shown to a model"
		}
		return opFileImage, ""
	case strings.HasPrefix(mime, "text/") && !slices.Contains(head, 0):
		return opFileText, ""
	}
	return opFileOther, "it isn't text, a PDF, a Word or PowerPoint document, or a PNG, JPEG, GIF or WebP image"
}

// opSees: Operator's model takes images.
func (e *Engine) opSees() bool {
	m, _, err := e.opModel()
	return err == nil && m.Caps.Vision != nil && *m.Caps.Vision
}

// opFileNote is the line an app shows on a file Operator can't open, or only in part.
func (e *Engine) opFileNote(a store.Attachment) string {
	const pass = " It can pass it on to an agent."
	switch kind, _ := e.opKindOf(a); {
	case kind == opFileImage && !e.opSees():
		return "Operator's model can't see images." + pass
	case kind == opFileText && a.Size > opFileMax+opFileOverlap:
		return fmt.Sprintf("Operator reads the first %d MB.", opFileMax>>20)
	case kind == opFileOther:
		return "Operator can't open this file." + pass
	}
	return ""
}

func opFileID(sha string) string { return "f_" + sha[:12] }

// opFilesLine names files for the model, a line each under head ("" for none).
func (e *Engine) opFilesLine(head string, atts []store.Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	lines := []string{head}
	for _, a := range atts {
		how := "read it with read_file"
		switch kind, why := e.opKindOf(a); kind {
		case opFileImage:
			how = "an image"
		case opFileOther:
			how = "you can't open it: " + why
		}
		lines = append(lines, fmt.Sprintf("- %s %q (%s, %s): %s", opFileID(a.SHA), a.Name, strings.TrimSpace(strings.Split(fileMime(a), ";")[0]), humanSize(a.Size), how))
	}
	return strings.Join(lines, "\n")
}

// opFile finds a file sent in a conversation by its id or its name (the newest of that name).
func (e *Engine) opFile(conv, ref string) (store.Attachment, error) {
	files, err := e.st.OpFiles(conv)
	if err != nil {
		return store.Attachment{}, err
	}
	for i := len(files) - 1; i >= 0; i-- {
		if ref == opFileID(files[i].SHA) {
			return files[i], nil
		}
	}
	for i := len(files) - 1; i >= 0; i-- {
		if strings.EqualFold(ref, files[i].Name) {
			return files[i], nil
		}
	}
	return store.Attachment{}, fmt.Errorf("no file %q is attached to this conversation (read_file with no file lists them)", ref)
}

func opReadFile(c *opCallCtx, a opArgs) opResult {
	ref := a.str("file")
	if ref == "" {
		files, err := c.e.st.OpFiles(c.c.ID)
		if err != nil {
			return opResult{err: err}
		}
		return opResult{view: cmp.Or(c.e.opFilesLine("Attached to this conversation:", files[max(0, len(files)-opFilesListed):]), "No files are attached to this conversation."), title: "Attached files"}
	}
	f, err := c.e.opFile(c.c.ID, ref)
	if err != nil {
		return opResult{err: err}
	}
	res := opResult{title: "Read file · " + clip(oneLine(f.Name, 200), 60)}
	kind, why := c.e.opKindOf(f)
	switch {
	case kind == opFileOther:
		res.err = fmt.Errorf("you can't open %q: %s. Say so; if the user wants it looked at, propose send_message or start_chat with it in \"files\": an agent can open it with its shell", f.Name, why)
	case kind == opFileImage && !c.e.opSees():
		res.err = fmt.Errorf("%q is an image, and your model can't see images. Say so; the user can choose one that can in Settings → Operator, or an agent can look at it (send_message or start_chat with it in \"files\")", f.Name)
	case kind == opFileImage:
		res.view, res.images = fmt.Sprintf("The image %q is shown to you after this result.", f.Name), []llm.Image{{ID: f.SHA}}
	}
	if res.err != nil || res.view != nil {
		return res
	}
	text, cut, err := c.e.opFileTextOf(c.ctx, f, kind)
	if err != nil {
		res.err = fmt.Errorf("%q couldn't be read: %w", f.Name, err)
		return res
	}
	// (masked whole, before a page is cut out of it: a page's edge can't leave part of a secret;
	// and for each page again: a secret saved since the last one counts too)
	text = c.t.clean(stripHidden(text))
	if cut {
		text = strings.ToValidUTF8(text[:max(0, len(text)-opFileOverlap)], "")
	}
	head := fmt.Sprintf("%q", f.Name)
	if cut {
		head += fmt.Sprintf(" (only its first %d MB can be read)", opFileMax>>20)
	}
	if strings.TrimSpace(text) == "" {
		text = "(it holds no text)"
	}
	res.view = head + "\n" + opPageOf(text, a.num("page", 1, 1, 1000))
	return res
}

// opFileTextOf is a text file's or a document's text, not masked yet; cut: there is more, and
// the last opFileOverlap bytes are only for the mask to read.
func (e *Engine) opFileTextOf(ctx context.Context, f store.Attachment, kind opFileKind) (text string, cut bool, err error) {
	const limit = opFileMax + opFileOverlap
	if kind == opFileText {
		r, err := os.Open(e.BlobPath(f.SHA))
		if err != nil {
			return "", false, errors.New("it is gone from the server")
		}
		defer r.Close()
		b, err := io.ReadAll(io.LimitReader(r, limit+1))
		if err != nil {
			return "", false, err
		}
		cut = len(b) > limit
		return strings.ToValidUTF8(string(b[:min(len(b), limit)]), "\uFFFD"), cut, nil
	}
	text, ok := e.op.docs.get(f.SHA)
	if !ok {
		data, err := os.ReadFile(e.BlobPath(f.SHA))
		if err != nil {
			return "", false, errors.New("it is gone from the server")
		}
		ext, _ := documentKind(f.Name, data)
		read := e.docText
		if read == nil {
			read = e.documentText
		}
		select { // (LibreOffice takes a CPU and up to a GB)
		case opDocSlot <- struct{}{}:
			defer func() { <-opDocSlot }()
		case <-ctx.Done():
			return "", false, context.Cause(ctx)
		}
		if text, err = read(ctx, ext, data, limit); err != nil {
			return "", false, err
		}
		if opNoDocText.MatchString(text) { // (its page marks and sbdoc's hint for an agent's shell)
			text = "(no text in it: scanned pages, or pictures of text. An agent can look at them)"
		}
		e.op.docs.put(f.SHA, text)
	}
	return strings.ToValidUTF8(text, ""), len(text) >= limit, nil
}

// opDocCache keeps the text of the documents read last, by file.
type opDocCache struct {
	mu    sync.Mutex
	texts map[string]string
	order []string
}

func (c *opDocCache) get(sha string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.texts[sha]
	return t, ok
}

func (c *opDocCache) put(sha, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.texts == nil {
		c.texts = map[string]string{}
	}
	if _, ok := c.texts[sha]; !ok {
		c.order = append(c.order, sha)
	}
	c.texts[sha] = text
	if len(c.order) > opDocsKept {
		delete(c.texts, c.order[0])
		c.order = c.order[1:]
	}
}

func (c *opDocCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.texts, c.order = nil, nil
}

// showImages loads the newest maxInlineImages images of the conversation for a model that can
// see (every step sends them again), and says in each message which of its own are shown. Those
// read_file opened go in a message of the user's after the results: not every vendor takes an
// image in a tool's result.
func (t *opTurnState) showImages(msgs []llm.Message, ids []int64) ([]llm.Message, []int64) {
	sees := t.m.Caps.Vision != nil && *t.m.Caps.Vision
	shown := map[string]bool{}
	for i := len(msgs) - 1; i >= 0; i-- {
		for j := len(msgs[i].Images) - 1; j >= 0; j-- {
			im := &msgs[i].Images[j]
			if !sees || shown[im.ID] || len(shown) >= maxInlineImages || !store.ValidBlobSHA(im.ID) {
				continue
			}
			if im.Mime = t.e.inlineImage(im.ID); im.Mime == "" {
				continue
			}
			var err error
			if im.Data, err = os.ReadFile(t.e.BlobPath(im.ID)); err == nil {
				shown[im.ID] = true
			}
		}
	}
	out, outIDs := make([]llm.Message, 0, len(msgs)), make([]int64, 0, len(ids))
	var opened []llm.Image // by the results just before
	flush := func() {
		if len(opened) > 0 {
			out = append(out, llm.Message{Role: llm.RoleUser, Text: "[Switchboard] Shown to you, as read_file opened them: " + opImageIDs(opened) + ".", Images: opened})
			outIDs = append(outIDs, outIDs[len(outIDs)-1])
			opened = nil
		}
	}
	for i, m := range msgs {
		var here, not []llm.Image
		for _, im := range m.Images {
			if len(im.Data) > 0 {
				here = append(here, im)
			} else {
				not = append(not, im)
			}
		}
		m.Images = nil
		if m.Role == llm.RoleTool {
			opened = append(opened, here...)
		} else {
			flush()
			m.Images = here
			if len(here) > 0 {
				m.Text += "\n[Switchboard] Shown to you with this message: " + opImageIDs(here) + "."
			}
			if len(not) > 0 && sees {
				m.Text += "\n[Switchboard] Not shown here: " + opImageIDs(not) + " (read_file shows one again)."
			} else if len(not) > 0 {
				m.Text += "\n[Switchboard] Not shown: " + opImageIDs(not) + ". Your model can't see images: tell the user so if they ask about one."
			}
		}
		out, outIDs = append(out, m), append(outIDs, ids[i])
	}
	flush()
	return out, outIDs
}

func opImageIDs(images []llm.Image) string {
	ids := make([]string, len(images))
	for i, im := range images {
		ids[i] = opFileID(im.ID)
	}
	return strings.Join(ids, ", ")
}

// ---------- files on a card ----------

// opCardFile is a file a card passes on, as its plan keeps it.
type opCardFile struct {
	SHA  string `json:"sha"`
	Name string `json:"name"`
}

var opFilesField = opField{name: "files", label: "Files", show: func(_ *Engine, v string) string {
	var names []string
	for _, f := range opCardFiles(v) {
		names = append(names, f.Name)
	}
	return strings.Join(names, ", ")
}}

func opCardFiles(v string) (out []opCardFile) {
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

// opTakeFiles takes "files" (ids or names of the conversation's files) out of a value, as the
// field a card keeps ("" none).
func (e *Engine) opTakeFiles(conv string, m map[string]any) (string, error) {
	raw, ok := m["files"]
	delete(m, "files")
	if !ok {
		return "", nil
	}
	refs, err := opList(raw)
	if err != nil {
		return "", err
	}
	if len(refs) > MaxAttachments {
		return "", fmt.Errorf("a message takes at most %d files", MaxAttachments)
	}
	var out []opCardFile
	for _, ref := range refs {
		f, err := e.opFile(conv, ref)
		if err != nil {
			return "", err
		}
		if !slices.ContainsFunc(out, func(x opCardFile) bool { return x.SHA == f.SHA }) {
			out = append(out, opCardFile{f.SHA, f.Name})
		}
	}
	if len(out) == 0 {
		return "", nil
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

// opGrantFiles gives a chat the files of an approved card, for its runner to fetch.
func (e *Engine) opGrantFiles(threadID string, files []opCardFile) ([]store.Attachment, error) {
	var out []store.Attachment
	for _, f := range files {
		b, err := e.st.Blob(f.SHA)
		if err != nil {
			return nil, fmt.Errorf("the file %s is gone", f.Name)
		}
		w, h := e.imageSize(f.SHA)
		out = append(out, store.Attachment{SHA: f.SHA, Name: f.Name, Mime: b.Mime, Size: b.Size, W: w, H: h, Preview: e.previewOf(f.SHA, f.Name, false)})
	}
	if err := e.st.GrantUpload(threadID, out...); err != nil {
		return nil, err
	}
	return out, nil
}
