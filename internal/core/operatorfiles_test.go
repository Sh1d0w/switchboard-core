package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func opTestPNG(t *testing.T, shade uint8) []byte {
	t.Helper()
	im := image.NewGray(image.Rect(0, 0, 8, 6))
	im.Set(1, 1, color.Gray{Y: shade})
	var b bytes.Buffer
	if err := png.Encode(&b, im); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func (s *opSetup) attach(t *testing.T, conv, name string, data []byte) store.Attachment {
	t.Helper()
	a, err := s.e.UploadOperatorAttachment(conv, name, data)
	if err != nil {
		t.Fatal(err)
	}
	return *a
}

func (s *opSetup) sendFiles(t *testing.T, conv, text string, files ...store.Attachment) {
	t.Helper()
	if err := s.e.PostOperatorMessage(conv, text, files); err != nil {
		t.Fatal(err)
	}
	s.idle(t, conv)
}

func (s *opSetup) vision(t *testing.T, sees bool) {
	t.Helper()
	if err := s.e.st.UpdateModelTest(s.model, func(c *store.Caps) { c.Vision = &sees }); err != nil {
		t.Fatal(err)
	}
}

// stored: the file is on disk and has its row.
func (s *opSetup) stored(sha string) bool {
	_, err := os.Stat(s.e.BlobPath(sha))
	_, rerr := s.e.st.Blob(sha)
	return err == nil && rerr == nil
}

func (s *opSetup) lastRequest(t *testing.T) string {
	t.Helper()
	reqs := s.fake.requests()
	if len(reqs) == 0 {
		t.Fatal("the model was asked nothing")
	}
	return reqs[len(reqs)-1]
}

// A text file goes with a message and is read, masked, through read_file; the transcript keeps
// the file, and a message may be a file alone.
func TestOperatorReadsAttachedText(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	if err := s.e.st.PutSecret(s.p.ID, "DEPLOY_KEY", "correct-horse-battery-staple", "chat"); err != nil {
		t.Fatal(err)
	}
	c := s.conv(t, "")
	// (the secret lies across the first page's end)
	pad := strings.Repeat("line of the log\n", opPage/16)
	a := s.attach(t, c.ID, "../deploy.log", []byte(pad[:len(pad)-10]+"key=correct-horse-battery-staple\nBUILD FAILED at step 7\n"))
	if a.Name != "deploy.log" || a.Note != "" {
		t.Fatalf("uploaded: %+v", a)
	}
	id := opFileID(a.SHA)
	s.fake.script(opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{"file": id})}},
		opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{"file": "Deploy.log", "page": 2})}},
		opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{})}}, opStep{text: "Step 7 failed."})
	s.sendFiles(t, c.ID, "", a)
	last := s.lastRequest(t)
	for _, want := range []string{id, `deploy.log`, "(part 1 of 2)", "(part 2 of 2)", "BUILD FAILED at step 7", "Attached to this conversation:"} {
		if !strings.Contains(last, want) {
			t.Errorf("the model never saw %q", want)
		}
	}
	for _, r := range s.fake.requests() {
		if strings.Contains(r, "correct-horse") || strings.Contains(r, "battery-staple") {
			t.Fatal("a secret in the file reached the model")
		}
	}
	msg := opOf(s.events(t, c.ID), "user_message")[0]
	atts, _ := msg.p["attachments"].([]any)
	if len(atts) != 1 || atts[0].(map[string]any)["sha"] != a.SHA || atts[0].(map[string]any)["name"] != "deploy.log" {
		t.Errorf("the transcript: %s", msg.raw)
	}
	if got, _ := s.e.st.OpConversation(c.ID); got.Title != "deploy.log" {
		t.Errorf("title %q", got.Title)
	}
}

// A secret cut where the readable part ends isn't shown in part.
func TestOperatorFileCut(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	secret := "correct-horse-battery-staple"
	if err := s.e.st.PutSecret(s.p.ID, "DEPLOY_KEY", secret, "chat"); err != nil {
		t.Fatal(err)
	}
	c := s.conv(t, "")
	limit := opFileMax + opFileOverlap
	a := s.attach(t, c.ID, "big.txt", []byte(strings.Repeat("0123456789abcde\n", limit/16)[:limit-14]+secret+strings.Repeat("\nmore", 4000)))
	if !strings.Contains(a.Note, "first 2 MB") {
		t.Errorf("note %q", a.Note)
	}
	s.sendFiles(t, c.ID, "read it", a)
	turn := &opTurnState{e: s.e, c: c}
	res := opReadFile(&opCallCtx{ctx: context.Background(), e: s.e, t: turn, c: c}, opArgs{"file": "big.txt", "page": 175.0})
	view, _ := res.view.(string)
	if res.err != nil || !strings.Contains(view, "only its first 2 MB") || !strings.Contains(view, "0123456789") || strings.Contains(view, "correct-") {
		t.Errorf("the last page: %v %.200s", res.err, view)
	}
}

// Images go to a model that can see, the newest few; read_file shows an older one again, and a
// model that can't see is told so.
func TestOperatorSeesImages(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, "")
	first := s.attach(t, c.ID, "one.png", opTestPNG(t, 1))
	if !strings.Contains(first.Note, "can't see images") {
		t.Errorf("note %q", first.Note)
	}
	s.sendFiles(t, c.ID, "what is this?", first)
	if r := s.lastRequest(t); strings.Contains(r, "image_url") || !strings.Contains(r, "Your model can't see images") {
		t.Error("an image went to a model that can't see, or it wasn't told")
	}
	s.vision(t, true)
	files := []store.Attachment{}
	for i := uint8(2); i < 6; i++ {
		files = append(files, s.attach(t, c.ID, "more.png", opTestPNG(t, i)))
	}
	s.sendFiles(t, c.ID, "and these?", files...)
	r := s.lastRequest(t)
	if n := strings.Count(r, "data:image/png;base64,"); n != maxInlineImages {
		t.Errorf("%d images sent", n)
	}
	if !strings.Contains(r, "Not shown here: "+opFileID(first.SHA)) {
		t.Error("the older image isn't named as left out")
	}
	s.fake.script(opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{"file": "one.png"})}}, opStep{text: "A dot."})
	s.sendFiles(t, c.ID, "look at the first again")
	if r = s.lastRequest(t); strings.Count(r, "data:image/png;base64,") != maxInlineImages || !strings.Contains(r, "as read_file opened them: "+opFileID(first.SHA)) {
		t.Error("read_file didn't show the older image again")
	}
}

// A PDF's text is read by the container's reader, masked, once for all its pages.
func TestOperatorReadsDocument(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	reads := 0
	s.e.docText = func(_ context.Context, ext string, _ []byte, _ int) (string, error) {
		if reads++; ext != ".pdf" {
			t.Errorf("ext %q", ext)
		}
		return "--- Page 1 ---\nInvoice total 42\n" + s.fakeKey(), nil
	}
	c := s.conv(t, "")
	a := s.attach(t, c.ID, "invoice.pdf", fakePDF("x"))
	read := opCallOf("read_file", map[string]any{"file": "invoice.pdf"})
	s.fake.script(opStep{calls: []opFakeCall{read}}, opStep{calls: []opFakeCall{read}}, opStep{text: "42."})
	s.sendFiles(t, c.ID, "the total?", a)
	if r := s.lastRequest(t); !strings.Contains(r, "Invoice total 42") || strings.Contains(r, s.fakeKey()) || reads != 1 {
		t.Errorf("read %d times; masked %v", reads, !strings.Contains(r, s.fakeKey()))
	}
	s.e.docText = func(context.Context, string, []byte, int) (string, error) {
		return "", previewFailure{"the server can't run Docker"}
	}
	b := s.attach(t, c.ID, "other.pdf", fakePDF("y"))
	s.fake.script(opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{"file": "other.pdf"})}}, opStep{text: "I can't."})
	s.sendFiles(t, c.ID, "and this?", b)
	if r := s.lastRequest(t); !strings.Contains(r, "couldn't be read: the server can't run Docker") {
		t.Error("the model isn't told why")
	}
}

// Every file read in one step reaches the model, however many; once answered, only the newest.
func TestOperatorReadsManyFilesAtOnce(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, "")
	var files []store.Attachment
	var reads []opFakeCall
	for i := range MaxAttachments {
		name := fmt.Sprintf("berth%d.txt", i)
		files = append(files, s.attach(t, c.ID, name, fmt.Appendf(nil, "pier code N%d.", i)))
		reads = append(reads, opCallOf("read_file", map[string]any{"file": name}))
	}
	s.fake.script(opStep{calls: reads}, opStep{text: "Read."}, opStep{text: "Again."})
	s.sendFiles(t, c.ID, "the codes?", files...)
	if n := strings.Count(s.lastRequest(t), "pier code N"); n != MaxAttachments {
		t.Errorf("%d of %d files reached the model", n, MaxAttachments)
	}
	s.sendFiles(t, c.ID, "and now?")
	if n := strings.Count(s.lastRequest(t), "pier code N"); n != opKeepResults {
		t.Errorf("%d results whole once answered, want %d", n, opKeepResults)
	}
}

// A request the provider refuses as too long goes again with less, and the turn still answers.
func TestOperatorRetriesTooLongRequest(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, "")
	var files []store.Attachment
	var reads []opFakeCall
	for i := range MaxAttachments {
		name := fmt.Sprintf("log%d.txt", i)
		files = append(files, s.attach(t, c.ID, name, []byte(fmt.Sprintf("log N%d.", i)+strings.Repeat(" ten calm words about the berths and the tide", 300))))
		reads = append(reads, opCallOf("read_file", map[string]any{"file": name}))
	}
	s.fake.script(opStep{calls: reads}, opStep{text: "Read."}, opStep{text: "Again."})
	s.sendFiles(t, c.ID, "the logs?")
	first := len(s.lastRequest(t))
	s.fake.mu.Lock()
	s.fake.steps, s.fake.limit = []opStep{{calls: reads}, {text: "Read."}, {text: "Again."}}, first+70_000
	s.fake.mu.Unlock()
	for _, text := range []string{"read them", "and now?"} {
		s.sendFiles(t, c.ID, text, files...)
		files = nil
		if f := opFinished(t, s.events(t, c.ID)); f.p["reason"] != "done" {
			t.Fatalf("%q ended %v", text, f.p)
		}
		if r := s.lastRequest(t); !strings.Contains(r, "log N9.") || strings.Contains(r, "log N0.") {
			t.Errorf("%q: the newest files whole, the oldest left out", text)
		}
	}
}

// A model that takes less than its context says: the provider's reason ends the turn.
func TestOperatorTellsWhyTooLong(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	s.fake.limit = 100
	c := s.conv(t, "")
	s.sendFiles(t, c.ID, "hello")
	if evs := s.events(t, c.ID); !strings.Contains(fmt.Sprint(evs), "maximum context length is 32000") || opFinished(t, evs).p["reason"] != "error" {
		t.Errorf("the provider's reason isn't shown: %v", evs)
	}
	if n := len(s.fake.requests()); n > opMaxCuts+1 {
		t.Errorf("%d requests", n)
	}
	s.fake.mu.Lock()
	s.fake.limit = 0
	s.fake.mu.Unlock()
	s.sendFiles(t, c.ID, "again")
	if f := opFinished(t, s.events(t, c.ID)); f.p["reason"] != "done" {
		t.Errorf("still stuck: %v", f.p)
	}
}

// The same with files read, on a follow-up too: "ask again" comes with the provider's reason.
func TestOperatorTellsWhyTurnFull(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, "")
	a := s.attach(t, c.ID, "log.txt", []byte(strings.Repeat("calm words about the berths ", 500)))
	s.sendFiles(t, c.ID, "hello")
	s.fake.mu.Lock()
	s.fake.limit = len(s.fake.bodies[0]) + 6000
	s.fake.loop = &opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{"file": "log.txt"})}}
	s.fake.mu.Unlock()
	files := []store.Attachment{a}
	for _, text := range []string{"read it", "go on", "go on"} {
		s.sendFiles(t, c.ID, text, files...)
		files = nil
		if f := opFinished(t, s.events(t, c.ID)); f.p["reason"] != "cap" || !strings.Contains(fmt.Sprint(f.p["note"]), "maximum context length is 32000") {
			t.Errorf("%q ended %v", text, f.p)
		}
	}
}

func TestOperatorContextTooSmall(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	if err := s.e.st.SetModelContext(s.model, 8192); err != nil {
		t.Fatal(err)
	}
	c := s.conv(t, "")
	s.sendFiles(t, c.ID, "hello")
	if f := opFinished(t, s.events(t, c.ID)); !strings.Contains(fmt.Sprint(f.p["note"]), "too small for Operator") || len(s.fake.requests()) != 0 {
		t.Errorf("ended %v after %d requests", f.p, len(s.fake.requests()))
	}
	// just enough for a short message, not for a long one
	least := estimateTokensText(s.e.opSystem()) + opToolsTokens() + 200
	if err := s.e.st.SetModelContext(s.model, int(least)*4/3+1); err != nil {
		t.Fatal(err)
	}
	c = s.conv(t, "")
	s.sendFiles(t, c.ID, "hello")
	if f := opFinished(t, s.events(t, c.ID)); f.p["reason"] != "done" {
		t.Errorf("a short message ended %v", f.p)
	}
	c = s.conv(t, "")
	s.sendFiles(t, c.ID, strings.Repeat("a long message ", 200))
	if f := opFinished(t, s.events(t, c.ID)); !strings.Contains(fmt.Sprint(f.p["note"]), "too small for Operator") {
		t.Errorf("a long message ended %v", f.p)
	}
}

// A full page of prose still fits a 16k context.
func TestOperatorPageFitsSmallContext(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	if err := s.e.st.SetModelContext(s.model, 16384); err != nil {
		t.Fatal(err)
	}
	c := s.conv(t, "")
	a := s.attach(t, c.ID, "report.txt", []byte(strings.Repeat("The harbour master of the north berth reviews the plan each morning, and tells the crane crew where to start. ", 400)))
	s.fake.script(opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{"file": "report.txt"})}}, opStep{text: "Read."})
	s.sendFiles(t, c.ID, "sum it up", a)
	if f := opFinished(t, s.events(t, c.ID)); f.p["reason"] != "done" || !strings.Contains(s.lastRequest(t), "The harbour master") {
		t.Errorf("ended %v", f.p)
	}
}

// An empty conversation an app left behind goes; one with a file waiting, or sent to, stays.
func TestOperatorEmptyConversationsSwept(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	empty, waiting, sent := s.conv(t, ""), s.conv(t, ""), s.conv(t, "")
	s.attach(t, waiting.ID, "a.txt", []byte("a"))
	s.sendFiles(t, sent.ID, "hello")
	if ids, err := s.e.st.OpDrafts(time.Hour); err != nil || len(ids) != 0 {
		t.Fatalf("made just now: %v %v", ids, err)
	}
	if ids, err := s.e.st.OpDrafts(-time.Second); err != nil || !slices.Equal(ids, []string{empty.ID}) { // (as if a day passed)
		t.Errorf("%v %v, want %s", ids, err, empty.ID)
	}
}

// A file sent again under another name keeps its first: what the user sees and the model finds.
func TestOperatorSameFileKeepsItsName(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, "")
	s.sendFiles(t, c.ID, "one", s.attach(t, c.ID, "a.txt", []byte("same")))
	s.sendFiles(t, c.ID, "two", s.attach(t, c.ID, "b.txt", []byte("same")))
	if f, err := s.e.opFile(c.ID, "a.txt"); err != nil || f.Name != "a.txt" {
		t.Errorf("%+v %v", f, err)
	}
	for _, ev := range opOf(s.events(t, c.ID), "user_message") {
		if !strings.Contains(ev.raw, `"a.txt"`) {
			t.Errorf("the transcript: %s", ev.raw)
		}
	}
}

// A card's files are given all together or not at all.
func TestOperatorGrantsAllFilesOrNone(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	a := s.attach(t, s.conv(t, "").ID, "a.txt", []byte("a"))
	chat := &store.Thread{ProjectID: s.p.ID, Kind: "chat"}
	if err := s.e.st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.GrantUpload(chat.ID, a, store.Attachment{SHA: strings.Repeat("f", 64), Name: "gone.txt"}); err == nil || s.e.st.SentAttachment(chat.ID, a.SHA) {
		t.Errorf("granted with a missing file: %v", err)
	}
	if err := s.e.st.GrantUpload(chat.ID, a); err != nil || !s.e.st.SentAttachment(chat.ID, a.SHA) {
		t.Errorf("not granted: %v", err)
	}
}

func TestOperatorOverContext(t *testing.T) {
	for msg, over := range map[string]bool{
		"This model's maximum context length is 32000 tokens":                                  true,
		"prompt is too long: 210000 tokens > 200000 maximum":                                   true,
		"input length and `max_tokens` exceed context limit: 190000 + 21333":                   true,
		"The input token count (1200000) exceeds the maximum number of tokens":                 true,
		"Your input exceeds the context window of this model":                                  true,
		"the request exceeds the available context size (8192 tokens)":                         true,
		"tools.0.input_schema: input should be an object":                                      false,
		"Invalid input: image exceeds the 20 MB limit":                                         false,
		"Input tokens exceed the configured limit of 272000 tokens":                            true,
		"This model's maximum prompt length is 131072 but the request contains 200000 tokens.": true,
		"messages.0: input text is far too long a word for this field":                         false,
		"max_tokens is too large":                                                              false,
	} {
		if opOverContext(&llm.HTTPError{Status: 400, Message: msg}) != over {
			t.Errorf("%q: want %v", msg, over)
		}
	}
	if opOverContext(&llm.HTTPError{Status: 429, Message: "context length tokens per minute"}) {
		t.Error("a rate limit isn't a long request")
	}
}

// Logs and tables aren't counted as prose (counted with o200k_base).
func TestOperatorEstimatesData(t *testing.T) {
	for text, least := range map[string]int64{
		"2026-12-28T14:03:07.003Z INFO 10.0.3.3 GET /api/v1/x/9f3ab27c41de 200 3ms\n": 45,
		"48213,731.52,0.418,7\n": 13,
	} {
		if n := estimateTokensData(text); n < least || n > 2*least {
			t.Errorf("%q: %d, want at least %d", text, n, least)
		}
	}
}

// sbdoc's words for pages with no text, and not a document that says something like them.
func TestOperatorDocumentWithoutText(t *testing.T) {
	hint := "\n(no text on these pages: scanned pages or pictures of text. Look at them instead: sbdoc look /tmp/in/document.pdf --pages 1)\n"
	for text, none := range map[string]bool{
		"--- Page 1 ---\n\n\n--- Page 2 ---\n\n" + hint:                    true,
		"--- Page 1 ---\n\n" + hint:                                        true,
		"--- Page 1 ---\nReport\n(no text on page 3 was lost)\nTotal 42\n": false,
		"--- Page 1 ---\nReport\n(no text on page 3 was lost)\n":           false,
	} {
		if opNoDocText.MatchString(text) != none {
			t.Errorf("%q: none %v, want %v", text, !none, none)
		}
	}
}

func (s *opSetup) fakeKey() string { return "pv-key-" + strings.Repeat("z", 16) }

// A message carries only files uploaded to its own conversation, within a chat's limits.
func TestOperatorFileLimits(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c, other := s.conv(t, ""), s.conv(t, "")
	mine := s.attach(t, c.ID, "a.txt", []byte("a"))
	theirs := s.attach(t, other.ID, "b.txt", []byte("b"))
	chats, err := s.e.UploadAttachment(s.chat.ID, "c.txt", []byte("c"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]store.Attachment{{theirs}, {mine, *chats}, {{SHA: "../x"}}, slices.Repeat([]store.Attachment{mine}, MaxAttachments+1)} {
		if err := s.e.PostOperatorMessage(c.ID, "x", bad); err == nil {
			t.Errorf("sent %+v", bad)
		}
	}
	if len(opOf(s.events(t, c.ID), "user_message")) != 0 {
		t.Error("a refused message is in the transcript")
	}
	if _, err := s.e.UploadOperatorAttachment(c.ID, "e", nil); err == nil {
		t.Error("an empty file")
	}
	if _, err := s.e.UploadOperatorAttachment(c.ID, "e", make([]byte, MaxAttachmentSize+1)); err == nil {
		t.Error("a file over the limit")
	}
	if _, err := s.e.StartOperatorUpload(c.ID, "e", s.e.UploadLimits().MaxFile+1); err == nil {
		t.Error("a chunked upload over the limit")
	}
	if _, err := s.e.UploadOperatorAttachment("op_missing", "e", []byte("e")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("no conversation: %v", err)
	}
	if _, err := s.e.UploadAttachment(c.ID, "e", []byte("e")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a conversation as a chat: %v", err)
	}
	if a := s.attach(t, c.ID, "x.zip", []byte("PK\x03\x04\x00\x00")); !strings.Contains(a.Note, "can't open") {
		t.Errorf("note %q", a.Note)
	}
	res := opReadFile(&opCallCtx{ctx: context.Background(), e: s.e, t: &opTurnState{e: s.e, c: c}, c: c}, opArgs{"file": opFileID(theirs.SHA)})
	if res.err == nil {
		t.Error("another conversation's file was read")
	}
}

// What a conversation no longer needs leaves the storage at once, and nothing else does.
func TestOperatorFileCleanup(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c, other := s.conv(t, ""), s.conv(t, "")
	removed := s.attach(t, c.ID, "removed.txt", []byte("removed"))
	if !s.stored(removed.SHA) {
		t.Fatal("not stored")
	}
	if err := s.e.DropOperatorAttachment(c.ID, removed.SHA); err != nil || s.stored(removed.SHA) {
		t.Errorf("removed before it was sent: %v, stored %v", err, s.stored(removed.SHA))
	}
	if err := s.e.PostOperatorMessage(c.ID, "x", []store.Attachment{removed}); err == nil {
		t.Error("a removed file was sent")
	}

	only := s.attach(t, c.ID, "only.txt", []byte("only here"))
	shared := s.attach(t, c.ID, "shared.txt", []byte("in two conversations"))
	inChat := s.attach(t, c.ID, "chat.txt", []byte("in a chat too"))
	s.attach(t, other.ID, "shared.txt", []byte("in two conversations"))
	if _, err := s.e.UploadAttachment(s.chat.ID, "chat.txt", []byte("in a chat too")); err != nil {
		t.Fatal(err)
	}
	s.sendFiles(t, c.ID, "keep these", only, shared, inChat)
	unsent := s.attach(t, c.ID, "unsent.txt", []byte("never sent"))
	if err := s.e.DropOperatorAttachment(c.ID, only.SHA); err != nil || !s.stored(only.SHA) {
		t.Errorf("a sent file went: %v", err)
	}
	orphans, err := s.e.st.SweepUploads(-time.Second) // (as if a day passed)
	if err != nil {
		t.Fatal(err)
	}
	s.e.removeBlobs(orphans)
	if s.stored(unsent.SHA) || !s.stored(only.SHA) {
		t.Errorf("the sweep: unsent %v, sent %v", s.stored(unsent.SHA), s.stored(only.SHA))
	}
	s.attach(t, other.ID, "shared.txt", []byte("in two conversations"))
	if _, err := s.e.UploadAttachment(s.chat.ID, "chat.txt", []byte("in a chat too")); err != nil {
		t.Fatal(err)
	}
	unsent = s.attach(t, c.ID, "unsent.txt", []byte("never sent"))
	up, err := s.e.StartOperatorUpload(c.ID, "part.bin", 100)
	if err != nil {
		t.Fatal(err)
	}
	// (a project's delete doesn't reach them)
	if err := s.e.DeleteProject(newProject(t, s.e)); err != nil {
		t.Fatal(err)
	}
	if !s.stored(only.SHA) {
		t.Fatal("a project's delete took a conversation's file")
	}
	if err := s.e.DeleteOperatorConversation(c.ID); err != nil {
		t.Fatal(err)
	}
	if s.stored(only.SHA) || s.stored(unsent.SHA) {
		t.Error("the conversation's files stay")
	}
	if _, err := os.Stat(s.e.partPath(up.ID)); !os.IsNotExist(err) {
		t.Errorf("its unfinished upload's file: %v", err)
	}
	if !s.stored(shared.SHA) || !s.stored(inChat.SHA) {
		t.Error("a file something else holds went")
	}
	if err := s.e.DeleteOperatorConversations(); err != nil || s.stored(shared.SHA) || !s.stored(inChat.SHA) {
		t.Errorf("after deleting every conversation: %v shared %v, the chat's %v", err, s.stored(shared.SHA), s.stored(inChat.SHA))
	}
}

func newProject(t *testing.T, e *Engine) string {
	t.Helper()
	p := &store.Project{Name: "Short lived"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

// Files sent before the summary stay stored, are named beside it, and can be read.
func TestOperatorFilesSurviveCompaction(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	if err := s.e.st.SetModelContext(s.model, 24000); err != nil {
		t.Fatal(err)
	}
	c := s.conv(t, "")
	a := s.attach(t, c.ID, "notes.txt", []byte("the launch code word is heron"))
	s.sendFiles(t, c.ID, "keep this", a)
	long := strings.Repeat("the user explains their setup at length. ", 250)
	for range 7 {
		s.ask(t, c.ID, long)
	}
	if cur, _ := s.e.st.OpConversation(c.ID); cur.Summary == "" {
		t.Fatal("nothing was summarised")
	}
	if !s.stored(a.SHA) {
		t.Fatal("the summary took the file")
	}
	s.fake.script(opStep{calls: []opFakeCall{opCallOf("read_file", map[string]any{"file": opFileID(a.SHA)})}}, opStep{text: "Heron."})
	s.ask(t, c.ID, "what's the code word?")
	if r := s.lastRequest(t); !strings.Contains(r, "The files the user attached in this conversation:") || !strings.Contains(r, "code word is heron") {
		t.Error("the file isn't named or readable after the summary")
	}
}

// An approved card gives the project's orchestrator the files, as the user's: its runner
// fetches them into its workspace. They outlive the conversation there.
func TestOperatorPassesFilesOn(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, "")
	th := &store.Thread{ProjectID: s.p.ID, Kind: "orchestrator", Title: "Orchestrator", ModelID: s.model, Status: "idle"}
	if err := s.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	s.holdStart(t, th.ID)
	shot, zip := s.attach(t, c.ID, "shot.png", opTestPNG(t, 9)), s.attach(t, c.ID, "logs.zip", []byte("PK\x03\x04\x00\x00"))
	s.sendFiles(t, c.ID, "pass these on", shot, zip)
	value, _ := json.Marshal(map[string]any{"text": "Fix what the screenshot shows.", "files": []string{opFileID(shot.SHA), "logs.zip"}})
	if s.e.st.SentAttachment(th.ID, shot.SHA) {
		t.Fatal("given before it was approved")
	}
	p := s.approve(t, c, opSendMessage, th.ID, string(value))
	if i := slices.IndexFunc(p.Changes, func(ch store.OpChange) bool { return ch.Field == "files" }); i < 0 || p.Changes[i].After != "shot.png, logs.zip" {
		t.Errorf("the card: %+v", p.Changes)
	}
	mail, err := s.e.st.TakeMail(th.ID, 10, true)
	if err != nil || len(mail) != 1 || len(mail[0].Attachments) != 2 {
		t.Fatalf("mail: %v %+v", err, mail)
	}
	text := s.e.formatMail(mail, nil)
	files, _ := s.e.mailFiles(th, mail, true)
	for i, a := range []store.Attachment{shot, zip} {
		if !strings.Contains(text, AttachmentPath(a)) || files[i].Path != AttachmentPath(a) || !s.e.st.SentAttachment(th.ID, a.SHA) {
			t.Errorf("%s isn't delivered: %+v\n%s", a.Name, files, text)
		}
	}
	if _, err := s.e.opProposal(context.Background(), c, opSendMessage, th.ID, `{"text":"x","files":["nothing.txt"]}`, "why"); err == nil {
		t.Error("a card with a file there isn't")
	}
	s.approve(t, c, "start_chat", s.p.ID, `{"title":"Look","text":"Look at it.","files":["shot.png"]}`)
	if err := s.e.DeleteOperatorConversation(c.ID); err != nil || !s.stored(shot.SHA) || !s.stored(zip.SHA) {
		t.Errorf("the chat's files went with the conversation: %v", err)
	}
}

// A preview made after the message went reaches the conversation.
func TestOperatorPreviewArrives(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	gate := make(chan struct{})
	(&fakeRender{gate: gate, out: func(string) (previewMade, error) { return previewMade{PDF: fakePDF("p"), Pages: 2}, nil }}).install(s.e)
	c := s.conv(t, "")
	a := s.attach(t, c.ID, "plan.docx", officeZip(t, "hi"))
	s.sendFiles(t, c.ID, "see the plan", a)
	close(gate)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if evs := opOf(s.events(t, c.ID), "attachment_preview"); len(evs) > 0 {
			if evs[0].p["sha"] != a.SHA {
				t.Errorf("%s", evs[0].raw)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no attachment_preview event")
		}
	}
}
