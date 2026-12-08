package core

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// two chats without a model: a message wakes nothing that needs Docker
func twoChats(t *testing.T, e *Engine) (*store.Thread, *store.Thread) {
	t.Helper()
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	a, b := &store.Thread{ProjectID: p.ID, Kind: "chat"}, &store.Thread{ProjectID: p.ID, Kind: "chat"}
	for _, th := range []*store.Thread{a, b} {
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

func blobFiles(t *testing.T, e *Engine) int {
	t.Helper()
	ents, _ := os.ReadDir(filepath.Dir(e.BlobPath(strings.Repeat("0", 64))))
	n := 0
	for _, f := range ents {
		if store.ValidBlobSHA(f.Name()) {
			n++
		}
	}
	return n
}

// A message carries only files uploaded to its chat; the runner fetches only files sent.
func TestUploadsBelongToTheirChat(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	att, err := e.UploadAttachment(a.ID, "x.png", testPNG)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.PostUserMessage(b.ID, "", store.Grant{}, []store.Attachment{*att}); err == nil {
		t.Error("another chat's upload was accepted")
	}
	if e.st.SentAttachment(a.ID, att.SHA) {
		t.Error("an unsent upload is fetchable")
	}
	// a quote in a name can't pass for a sent file
	_ = e.st.PutMail(&store.Mail{ThreadID: b.ID, FromThread: "user", Kind: "user", Body: "x",
		Attachments: []store.Attachment{{SHA: strings.Repeat("c", 64), Name: `"` + att.SHA + `"`}}})
	if e.st.SentAttachment(b.ID, att.SHA) {
		t.Error("a name made the file fetchable")
	}
	if err := e.PostUserMessage(a.ID, "", store.Grant{}, []store.Attachment{*att}); err != nil {
		t.Fatal(err)
	}
	if !e.st.SentAttachment(a.ID, att.SHA) || e.st.SentAttachment(b.ID, att.SHA) {
		t.Error("the sent file isn't fetchable by (only) its chat")
	}
}

// A file removed before sending goes at once; one never sent goes after a day; a sent one
// stays.
func TestUnsentUploadsGo(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	removed, _ := e.UploadAttachment(a.ID, "key", []byte("-----BEGIN OPENSSH PRIVATE KEY-----"))
	forgotten, _ := e.UploadAttachment(a.ID, "old.txt", []byte("old"))
	sent, _ := e.UploadAttachment(a.ID, "sent.txt", []byte("sent"))
	if err := e.PostUserMessage(a.ID, "here", store.Grant{}, []store.Attachment{*sent}); err != nil {
		t.Fatal(err)
	}
	if err := e.DropAttachment(a.ID, removed.SHA); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.BlobPath(removed.SHA)); !os.IsNotExist(err) {
		t.Error("a removed upload's file stayed")
	}
	_ = e.DropAttachment(a.ID, sent.SHA) // sent: part of the transcript now
	if _, err := os.Stat(e.BlobPath(sent.SHA)); err != nil {
		t.Error("removing a sent file deleted it")
	}
	if orphans, _ := e.st.SweepUploads(time.Hour); len(orphans) != 0 {
		t.Errorf("a fresh upload was swept: %v", orphans)
	}
	orphans, _ := e.st.SweepUploads(-time.Second)
	if len(orphans) != 1 || orphans[0] != forgotten.SHA {
		t.Errorf("swept %v, want the unsent upload", orphans)
	}
}

// Deleting a chat takes its uploads (sent or not) and their files, unless another chat
// has the same file.
func TestDeleteChatTakesItsAttachments(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	before := blobFiles(t, e)
	img, _ := e.UploadAttachment(a.ID, "shot.png", testPNG)
	unsent, _ := e.UploadAttachment(a.ID, "draft.txt", []byte("draft"))
	shared, _ := e.UploadAttachment(a.ID, "shared.txt", []byte("both"))
	if _, err := e.UploadAttachment(b.ID, "shared.txt", []byte("both")); err != nil {
		t.Fatal(err)
	}
	if err := e.PostUserMessage(a.ID, "look", store.Grant{}, []store.Attachment{*img, *shared}); err != nil {
		t.Fatal(err)
	}
	if got := blobFiles(t, e); got != before+3 {
		t.Fatalf("%d blob files, want %d", got, before+3)
	}
	if err := e.DeleteChat(a.ID); err != nil {
		t.Fatal(err)
	}
	if got := blobFiles(t, e); got != before+1 {
		t.Errorf("%d blob files after deleting the chat, want %d (the shared one)", got, before+1)
	}
	for _, sha := range []string{img.SHA, unsent.SHA} {
		if _, err := e.st.Blob(sha); err == nil {
			t.Errorf("blob %s still recorded", sha[:8])
		}
	}
	if _, err := os.Stat(e.BlobPath(shared.SHA)); err != nil {
		t.Error("the file the other chat has went too")
	}
}

// Shown images are of a kind every vision API takes and a sane size in pixels.
func TestInlineImageLimits(t *testing.T) {
	e := newTestEngine(t)
	for _, c := range []struct {
		data []byte
		want string
	}{
		{pngOf(100, 80), "image/png"},
		{pngOf(maxInlineSide+1, 2), ""},
		{[]byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), ""},
		{append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), make([]byte, 64)...), ""}, // 0×0
	} {
		b, err := e.PutBlob("p", "x", c.data)
		if err != nil {
			t.Fatal(err)
		}
		if got := e.inlineImage(b.SHA); got != c.want {
			t.Errorf("%d bytes: %q, want %q", len(c.data), got, c.want)
		}
	}
	vp8x := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00"), 0x3f, 0x1f, 0x00, 0x7f, 0x00, 0x00)
	if w, h := webpSize(vp8x); w != 8000 || h != 128 {
		t.Errorf("webp size %d×%d", w, h)
	}
}

// A fresh workspace gets the files sent before (the runner writes what's missing).
func TestHelloRedeliversFiles(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	att, _ := e.UploadAttachment(a.ID, "notes.txt", []byte("n"))
	if err := e.PostUserMessage(a.ID, "x", store.Grant{}, []store.Attachment{*att}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e.ctlHandler(&threadRT{id: a.ID, ch: make(chan struct{})}).ServeHTTP(rec, httptest.NewRequest("GET", "/hello", nil))
	var hello struct {
		Files []PromptFile `json:"files"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &hello)
	if len(hello.Files) != 1 || hello.Files[0].Path != AttachmentPath(*att) {
		t.Errorf("hello files %+v", hello.Files)
	}
}

// A chat on another machine gets its files streamed, outside the call relay, and only those.
func TestMachineStreamsAttachments(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	m, tok, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetThreadMachine(a.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.runtimeOn(a.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	att, _ := e.UploadAttachment(a.ID, "big.bin", []byte(strings.Repeat("z", 1<<20)))
	_ = e.st.MarkSent(a.ID, []string{att.SHA})
	other, _ := e.UploadAttachment(a.ID, "unsent.txt", []byte("not sent"))
	api := e.MachineAPI()
	get := func(thread, sha, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/machine/v1/t/"+thread+"/attachments/"+sha, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(a.ID, att.SHA, tok); rec.Code != 200 || rec.Body.Len() != 1<<20 {
		t.Errorf("sent file: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if rec := get(a.ID, other.SHA, tok); rec.Code != 404 {
		t.Errorf("unsent file: %d", rec.Code)
	}
	if rec := get(b.ID, att.SHA, tok); rec.Code != 403 {
		t.Errorf("a chat not on the machine: %d", rec.Code)
	}
	if rec := get(a.ID, att.SHA, "sbm_nope"); rec.Code != 401 {
		t.Errorf("unknown machine: %d", rec.Code)
	}
}

func TestReservedRepoName(t *testing.T) {
	if err := ValidateRepos([]store.Repo{{Name: ".attachments", URL: "https://example.com/x.git"}}); err == nil {
		t.Error(".attachments was accepted as a repo name")
	}
}
