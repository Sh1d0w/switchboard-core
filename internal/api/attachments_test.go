package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A PNG's first bytes: enough for the server to sniff it as one.
var pngBytes = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), make([]byte, 64)...)

func attachmentAPI(t *testing.T) (*API, *store.Thread) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close) // (before the store closes and the directory goes)
	p := &store.Project{Name: "p"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return &API{e: e, st: st, base: "http://x"}, th
}

func upload(t *testing.T, a *API, threadID, name string, data []byte) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/threads/"+threadID+"/attachments?name="+name, bytes.NewReader(data))
	rec := httptest.NewRecorder()
	New(a.e, a.base, nil).ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// Files are uploaded as blobs (type sniffed, name cleaned), then sent with a message: the
// transcript and the chat's mailbox carry the server's view of them.
func TestUserMessageWithAttachments(t *testing.T) {
	a, th := attachmentAPI(t)
	h := New(a.e, a.base, nil)

	code, att := upload(t, a, th.ID, "..%2F..%2Fetc%2Fshot.png", pngBytes)
	if code != 201 || att["name"] != "shot.png" || att["mime"] != "image/png" || att["size"] != float64(len(pngBytes)) {
		t.Fatalf("upload: %d %v", code, att)
	}
	sha := att["sha"].(string)
	code, doc := upload(t, a, th.ID, "notes.txt", []byte("hello"))
	if code != 201 || !strings.HasPrefix(doc["mime"].(string), "text/plain") {
		t.Fatalf("upload text: %d %v", code, doc)
	}

	// the client's type is ignored, its name is cleaned; no text is fine with files
	body := fmt.Sprintf(`{"text":"","attachments":[{"sha":%q,"name":"../a/../b.png","mime":"text/html"},{"sha":%q,"name":"notes.txt"}]}`, sha, doc["sha"])
	if code, out := do(t, h, "POST", "/api/v1/threads/"+th.ID+"/messages", "", body); code != 200 {
		t.Fatalf("send: %d %v", code, out)
	}
	evs, _ := a.st.Events("", th.ID, 0, 100)
	var payload struct {
		Attachments []store.Attachment `json:"attachments"`
	}
	for _, ev := range evs {
		if ev.Type == "user_message" {
			_ = json.Unmarshal(ev.Payload, &payload)
		}
	}
	if len(payload.Attachments) != 2 || payload.Attachments[0] != (store.Attachment{SHA: sha, Name: "b.png", Mime: "image/png", Size: int64(len(pngBytes))}) {
		t.Fatalf("event attachments: %+v", payload.Attachments)
	}
	mails, _ := a.st.TakeMail(th.ID, 10, true)
	if len(mails) != 1 || len(mails[0].Attachments) != 2 || mails[0].Attachments[0].Name != "b.png" {
		t.Fatalf("mail: %+v", mails)
	}
	if !a.st.SentAttachment(th.ID, sha) || a.st.SentAttachment("other", sha) {
		t.Error("the chat (and only it) may fetch what it was sent")
	}

	// a file removed in the composer is gone from the server at once
	_, key := upload(t, a, th.ID, "id_ed25519", []byte("-----BEGIN OPENSSH PRIVATE KEY-----"))
	ksha := key["sha"].(string)
	if code, out := do(t, h, "DELETE", "/api/v1/threads/"+th.ID+"/attachments/"+ksha, "", ""); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	if _, err := os.Stat(a.e.BlobPath(ksha)); !os.IsNotExist(err) {
		t.Error("the removed file is still on the server")
	}
	if code, _ := do(t, h, "POST", "/api/v1/threads/"+th.ID+"/messages", "", fmt.Sprintf(`{"attachments":[{"sha":%q,"name":"k"}]}`, ksha)); code != 400 {
		t.Errorf("sending a removed file: %d", code)
	}
}

func TestAttachmentValidation(t *testing.T) {
	a, th := attachmentAPI(t)
	h := New(a.e, a.base, nil)
	if code, _ := upload(t, a, th.ID, "big.bin", make([]byte, core.MaxAttachmentSize+1)); code != 413 {
		t.Errorf("oversized upload: %d", code)
	}
	if code, _ := upload(t, a, th.ID, "empty.txt", nil); code != 400 {
		t.Errorf("empty upload: %d", code)
	}
	if code, _ := upload(t, a, "nope", "x.txt", []byte("x")); code != 404 {
		t.Errorf("upload to an unknown chat: %d", code)
	}
	_, att := upload(t, a, th.ID, "ok.png", pngBytes)
	ref := fmt.Sprintf(`{"sha":%q,"name":"ok.png"}`, att["sha"])
	many := strings.TrimSuffix(strings.Repeat(ref+",", core.MaxAttachments+1), ",")
	for name, body := range map[string]string{
		"nothing":      `{"text":"  "}`,
		"unknown blob": `{"text":"x","attachments":[{"sha":"` + strings.Repeat("a", 64) + `","name":"x"}]}`,
		"bad sha":      `{"text":"x","attachments":[{"sha":"../../db","name":"x"}]}`,
		"too many":     `{"text":"x","attachments":[` + many + `]}`,
	} {
		if code, _ := do(t, h, "POST", "/api/v1/threads/"+th.ID+"/messages", "", body); code != 400 {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}
	if n, _ := a.st.PendingMail(th.ID); n != 0 {
		t.Errorf("refused messages were queued: %d", n)
	}
}

func TestCleanAttachmentName(t *testing.T) {
	for in, want := range map[string]string{
		"photo.jpg": "photo.jpg", "../../etc/passwd": "passwd", `..\..\win.ini`: "win.ini", "..": "file",
		"/": "file", ".bashrc": "bashrc", "a\x00b\nc.txt": "abc.txt", "  spaced name.pdf ": "spaced name.pdf",
		strings.Repeat("x", 300) + ".png": strings.Repeat("x", 196) + ".png",
		strings.Repeat("é", 150) + ".png": strings.Repeat("é", 98) + ".png", // whole characters, 200 bytes at most
		"a\u2028b\u202ec\u200b.txt":       "abc.txt",                        // line separator, bidi override, zero width
	} {
		if got := core.CleanAttachmentName(in); got != want {
			t.Errorf("CleanAttachmentName(%q) = %q, want %q", in, got, want)
		}
	}
}
