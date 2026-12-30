package core

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func status(err error) int {
	var ue *UploadError
	if errors.As(err, &ue) {
		return ue.Status
	}
	if errors.Is(err, store.ErrNotFound) {
		return 404
	}
	return 0
}

func offsetOf(err error) int64 {
	var ue *UploadError
	if errors.As(err, &ue) && ue.Offset != nil {
		return *ue.Offset
	}
	return -1
}

// tornReader gives n bytes, then fails (a connection cut midway).
type tornReader struct {
	r io.Reader
	n int
}

func (t *tornReader) Read(p []byte) (int, error) {
	if t.n <= 0 {
		return 0, errors.New("connection reset")
	}
	if len(p) > t.n {
		p = p[:t.n]
	}
	k, err := t.r.Read(p)
	t.n -= k
	return k, err
}

func partFiles(t *testing.T, e *Engine) []string {
	t.Helper()
	ents, _ := os.ReadDir(e.uploadsDir())
	var out []string
	for _, d := range ents {
		out = append(out, d.Name())
	}
	return out
}

// A chunked upload: created, written in chunks at the server's offset (a torn request keeps
// what it wrote, a wrong offset is told the right one), completed into a blob uploaded to its
// chat that a message can carry; completing it again answers the same.
func TestChunkedUpload(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	data := []byte{0, 0, 0, 0x14, 'f', 't', 'y', 'p', 'q', 't', ' ', ' ', 0, 0, 0, 0, 'q', 't', ' ', ' '} // (a QuickTime file's start)
	data = append(data, bytes.Repeat([]byte("0123456789abcdef"), 1<<16)...)                               // 1 MB
	u, err := e.StartUpload(a.ID, "../clip\x00.mov", int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if !store.ValidUploadID(u.ID) || u.Name != "clip.mov" || u.Offset != 0 {
		t.Fatalf("%+v", u)
	}
	// a request cut off after 300 KB: the offset is what it wrote
	if _, err := e.WriteUpload(u.ID, 0, &tornReader{bytes.NewReader(data), 300 << 10}, -1); err == nil {
		t.Fatal("a torn request succeeded")
	}
	if s, _ := e.UploadStatus(u.ID); s.Offset != 300<<10 {
		t.Fatalf("after a torn request: offset %d", s.Offset)
	}
	// the app goes on from the wrong place: told the right one
	if _, err := e.WriteUpload(u.ID, 0, bytes.NewReader(data[:10]), 10); status(err) != 409 || offsetOf(err) != 300<<10 {
		t.Fatalf("offset mismatch: %v (%d)", err, offsetOf(err))
	}
	// too many bytes for the file
	if _, err := e.WriteUpload(u.ID, 300<<10, bytes.NewReader(append(append([]byte{}, data[300<<10:]...), 'x')), int64(len(data)-300<<10+1)); status(err) != 413 {
		t.Fatalf("past the size: %v", err)
	}
	// not complete yet
	if _, err := e.CompleteUpload(u.ID); status(err) != 409 || offsetOf(err) != 300<<10 {
		t.Fatalf("complete early: %v", err)
	}
	next, err := e.WriteUpload(u.ID, 300<<10, bytes.NewReader(data[300<<10:]), -1)
	if err != nil || next != int64(len(data)) {
		t.Fatalf("the rest: %d %v", next, err)
	}
	att, err := e.CompleteUpload(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if att.SHA != hex.EncodeToString(sum[:]) || att.Name != "clip.mov" || att.Mime != "video/quicktime" || att.Size != int64(len(data)) {
		t.Fatalf("%+v", att)
	}
	if got, _ := os.ReadFile(e.BlobPath(att.SHA)); !bytes.Equal(got, data) {
		t.Fatal("the blob isn't the file")
	}
	if len(partFiles(t, e)) != 0 {
		t.Errorf("part files left: %v", partFiles(t, e))
	}
	again, err := e.CompleteUpload(u.ID)
	if err != nil || again.SHA != att.SHA {
		t.Fatalf("complete again: %+v %v", again, err)
	}
	if _, err := e.WriteUpload(u.ID, 0, bytes.NewReader(data[:1]), 1); status(err) != 409 || offsetOf(err) != int64(len(data)) {
		t.Errorf("a write after complete: %v", err)
	}
	// it belongs to its chat: a message there carries it, one elsewhere doesn't
	if err := e.PostUserMessage(b.ID, "", store.Grant{}, []store.Attachment{*att}); err == nil {
		t.Error("another chat's upload was accepted")
	}
	if err := e.PostUserMessage(a.ID, "here", store.Grant{}, []store.Attachment{*att}); err != nil {
		t.Fatal(err)
	}
	if !e.st.SentAttachment(a.ID, att.SHA) {
		t.Error("sent, but the runner can't fetch it")
	}
	// the same bytes uploaded again: the part goes, the blob is the one there
	u2, _ := e.StartUpload(a.ID, "again.mov", int64(len(data)))
	if _, err := e.WriteUpload(u2.ID, 0, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if att2, err := e.CompleteUpload(u2.ID); err != nil || att2.SHA != att.SHA || att2.Name != "again.mov" {
		t.Fatalf("the same bytes again: %+v %v", att2, err)
	}
	if len(partFiles(t, e)) != 0 || blobFiles(t, e) != 1 {
		t.Errorf("after the same bytes: parts %v, %d blobs", partFiles(t, e), blobFiles(t, e))
	}
	// cancel: gone, and again is fine
	u3, _ := e.StartUpload(a.ID, "c.bin", 10)
	if err := e.CancelUpload(u3.ID); err != nil || len(partFiles(t, e)) != 0 {
		t.Fatalf("cancel: %v %v", err, partFiles(t, e))
	}
	if err := e.CancelUpload(u3.ID); err != nil {
		t.Error(err)
	}
	if _, err := e.UploadStatus(u3.ID); status(err) != 404 {
		t.Errorf("a cancelled upload: %v", err)
	}
	if _, err := e.UploadStatus("up_../../etc"); status(err) != 404 {
		t.Errorf("a bad id: %v", err)
	}
}

// The refusals: no name, nothing to send, an unknown chat, too large (the setting), too many at
// once in a chat, and too little room on the disk (2 × the file + the 5 GB floor).
func TestChunkedUploadRefusals(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	var free uint64 = 100 << 30
	e.freeSpace = func(string) (uint64, error) { return free, nil }
	for _, c := range []struct {
		name string
		size int64
		chat string
		want int
	}{{"", 10, a.ID, 400}, {"x", 0, a.ID, 400}, {"x", 10, "t_none", 404}, {"x", 5<<30 + 1, a.ID, 413}} {
		if _, err := e.StartUpload(c.chat, c.name, c.size); status(err) != c.want {
			t.Errorf("%q %d: %v, want %d", c.name, c.size, err, c.want)
		}
	}
	if _, err := e.StartUpload(a.ID, "x", 4<<30+1); status(err) != 413 || !strings.Contains(err.Error(), "max 4 GB") {
		t.Errorf("over 4 GB: %v", err)
	}
	if _, err := e.SetUploadLimits(1<<20, 0); err == nil {
		t.Error("a limit under 20 MB was taken")
	}
	if _, err := e.SetUploadLimits(10<<30, 0); err == nil {
		t.Error("a file limit over the message limit was taken")
	}
	if lim, err := e.SetUploadLimits(6<<30, 12<<30); err != nil || lim.MaxFile != 6<<30 || lim.MaxMessage != 12<<30 {
		t.Fatalf("%+v %v", lim, err)
	}
	if _, err := e.StartUpload(a.ID, "x", 5<<30); err != nil {
		t.Errorf("5 GB under a 6 GB limit: %v", err)
	}
	free = 2*(1<<30) + 5<<30 - 1
	if _, err := e.StartUpload(a.ID, "x", 1<<30); status(err) != 507 || err.Error() != "not enough disk space on the server" {
		t.Errorf("no room: %v", err)
	}
	free = 100 << 30
	for i := 1; i < maxOpenUploads; i++ { // (one is open already)
		if _, err := e.StartUpload(a.ID, "x", 1); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err := e.StartUpload(a.ID, "x", 1); status(err) != 429 {
		t.Errorf("the 11th: %v", err)
	}
}

// Part files survive a restart (the spool is emptied around them) and the upload resumes;
// the sweep forgets uploads untouched for a day, a part file without its row, and a runner's
// stream cut off; deleting the chat takes its unfinished uploads and their files.
func TestChunkedUploadRestartSweepAndDelete(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	u, _ := e.StartUpload(a.ID, "x.bin", 20)
	if _, err := e.WriteUpload(u.ID, 0, strings.NewReader("0123456789"), 10); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(e.cfg.DataDir, "tmp", "bundle-1"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(e.uploadsDir(), "out-abc.part"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(e.uploadsDir(), "up_"+strings.Repeat("0", 32)+".part"), []byte("x"), 0o600)
	e2, err := New(e.cfg, e.st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e2.Close)
	if got := partFiles(t, e2); len(got) != 1 || got[0] != u.ID+".part" {
		t.Fatalf("after a restart: %v", got)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.DataDir, "tmp", "bundle-1")); !os.IsNotExist(err) {
		t.Error("the spool kept a crash's file")
	}
	if s, err := e2.UploadStatus(u.ID); err != nil || s.Offset != 10 {
		t.Fatalf("resume: %+v %v", s, err)
	}
	if _, err := e2.WriteUpload(u.ID, 10, strings.NewReader("abcdefghij"), 10); err != nil {
		t.Fatal(err)
	}
	if att, err := e2.CompleteUpload(u.ID); err != nil || att.Size != 20 {
		t.Fatalf("%+v %v", att, err)
	}
	// a part file gone (a restore without the spool): the upload is forgotten, not written into
	u2, _ := e2.StartUpload(a.ID, "y.bin", 5)
	_ = os.Remove(e2.partPath(u2.ID))
	if _, err := e2.WriteUpload(u2.ID, 0, strings.NewReader("12345"), 5); status(err) != 404 {
		t.Errorf("no part file: %v", err)
	}
	// untouched for a day: swept with its file; a runner's stream an hour stale too
	u3, _ := e2.StartUpload(b.ID, "z.bin", 5)
	_, _ = e2.st.SweepPendingUploads(-time.Second) // (as if a day passed)
	stale := filepath.Join(e2.uploadsDir(), "out-stale.part")
	_ = os.WriteFile(stale, []byte("x"), 0o600)
	_ = os.Chtimes(stale, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour))
	fresh := filepath.Join(e2.uploadsDir(), "out-fresh.part")
	_ = os.WriteFile(fresh, []byte("x"), 0o600)
	e2.sweepParts(false)
	if got := partFiles(t, e2); len(got) != 1 || got[0] != "out-fresh.part" {
		t.Errorf("after the sweep: %v (%s)", got, u3.ID)
	}
	_ = os.Remove(fresh)
	// deleting a chat: its unfinished uploads go, files and all
	u4, _ := e2.StartUpload(b.ID, "w.bin", 5)
	_, _ = e2.WriteUpload(u4.ID, 0, strings.NewReader("12"), 2)
	if err := e2.DeleteChat(b.ID); err != nil {
		t.Fatal(err)
	}
	if got := partFiles(t, e2); len(got) != 0 {
		t.Errorf("after deleting the chat: %v", got)
	}
	if _, err := e2.st.PendingUploadByID(u4.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("its upload's row: %v", err)
	}
}

// fakeMP4 is enough of an MP4 for the server's sniffing (an ftyp box).
func fakeMP4(fill byte, n int) []byte {
	b := append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0, 'i', 's', 'o', 'm', 'i', 's', 'o', '2'}, bytes.Repeat([]byte{fill}, n)...)
	return b
}

func fakeJPEG(fill byte) []byte {
	return append([]byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, bytes.Repeat([]byte{fill}, 100)...)
}

// ctlDo sends a request to a chat's control API.
func ctlDo(t *testing.T, e *Engine, th *store.Thread, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	rt := &threadRT{id: th.ID, ch: make(chan struct{})}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	rec := httptest.NewRecorder()
	e.consultRoute(rt, e.ctlHandler(rt), false).ServeHTTP(rec, req)
	return rec
}

func putBlob(t *testing.T, e *Engine, th *store.Thread, name string, data []byte) string {
	t.Helper()
	rec := ctlDo(t, e, th, "PUT", "/blob?name="+name, data)
	var out struct{ SHA, Mime string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("PUT /blob %s: %d %s", name, rec.Code, rec.Body)
	}
	return out.SHA
}

func ctlTool(t *testing.T, e *Engine, th *store.Thread, name string, args any) (string, bool) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"name": name, "args": args})
	rec := ctlDo(t, e, th, "POST", "/tool", b)
	var out struct {
		Text    string
		IsError bool `json:"is_error"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
	}
	return out.Text, out.IsError
}

func videoManifestFor(file, review, poster string) map[string]any {
	return map[string]any{"sbvideo": 1, "duration": 84.633, "width": 1920, "height": 1080, "fps": 30,
		"file":    map[string]any{"sha": file, "name": "thank-you.mp4", "mime": "text/html", "size": 1},
		"review":  map[string]any{"sha": review, "size": 1, "width": 1280, "height": 720},
		"poster":  map[string]any{"sha": poster, "w": 1280, "h": 720, "at": 6.2},
		"summary": "Cut the pauses.", "changes": []any{map[string]any{"n": 1, "status": "done", "at": 19.6, "text": "Circle on the button."}},
		"extra": "dropped"}
}

// A video goes out of the container by PUT /blob (held for the call that names it) and in
// by video_deliver: checked, written as a version of kind video; a second version retires the
// first's full-quality file (its blob goes, its review copy and poster stay). Only the
// manifest's files come back by GET /blob/{sha}; a page write is refused.
func TestVideoDeliverAndRetention(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	file1, rev1, post1 := putBlob(t, e, a, "v1.mp4", fakeMP4(1, 5000)), putBlob(t, e, a, "v1-review.mp4", fakeMP4(2, 3000)), putBlob(t, e, a, "v1.jpg", fakeJPEG(3))
	if !e.st.HeldBy(a.ID, file1) {
		t.Fatal("a PUT blob isn't held")
	}
	// nothing to name yet: a sweep of other blobs leaves it
	orphans, _ := e.st.SweepHolds(time.Now().UnixMilli())
	if len(orphans) != 0 {
		t.Fatalf("held blobs went: %v", orphans)
	}
	out, isErr := ctlTool(t, e, a, "video_deliver", map[string]any{"title": "  Thank you,\n Wikimedia ", "manifest": videoManifestFor(file1, rev1, post1)})
	if isErr {
		t.Fatal(out)
	}
	var v struct {
		ID      string
		Version int
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Version != 1 {
		t.Fatalf("%s %v", out, err)
	}
	ar, _ := e.st.Artifact(v.ID, 0)
	if ar.Kind != "video" || ar.Title != "Thank you, Wikimedia" || ar.Author != a.ID || strings.Contains(ar.Content, "extra") ||
		!strings.Contains(ar.Content, `"mime":"video/mp4","size":5024`) {
		t.Fatalf("%+v", ar)
	}
	if e.st.HeldBy(a.ID, file1) {
		t.Error("the hold outlived the delivery")
	}
	list, _, _ := e.st.ListArtifacts(a.ProjectID, store.ArtifactFilter{})
	if len(list) != 1 || list[0].Size != 5024 || list[0].Snippet != "Cut the pauses." {
		t.Errorf("listed: %+v", list)
	}
	// version 2: version 1's file goes
	file2, rev2, post2 := putBlob(t, e, a, "v2.mp4", fakeMP4(4, 6000)), putBlob(t, e, a, "v2-review.mp4", fakeMP4(5, 3000)), putBlob(t, e, a, "v2.jpg", fakeJPEG(6))
	m2 := videoManifestFor(file2, rev2, post2)
	m2["from_notes"] = map[string]any{"version": 1, "count": 1}
	if out, isErr := ctlTool(t, e, a, "video_deliver", map[string]any{"artifact": v.ID, "manifest": m2}); isErr || !strings.Contains(out, `"version":2`) {
		t.Fatal(out)
	}
	v1, _ := e.st.Artifact(v.ID, 1)
	if !strings.Contains(v1.Content, `"file":null`) || !strings.Contains(v1.Content, `"file_removed":true`) || !strings.Contains(v1.Content, rev1) {
		t.Errorf("version 1 after 2: %s", v1.Content)
	}
	for sha, want := range map[string]bool{file1: false, rev1: true, post1: true, file2: true, rev2: true} {
		_, err := os.Stat(e.BlobPath(sha))
		if _, rerr := e.st.Blob(sha); (err == nil) != want || (rerr == nil) != want {
			t.Errorf("blob %s kept %v, want %v", sha[:8], err == nil, want)
		}
	}
	// the files come back to the runner only as a video's
	if rec := ctlDo(t, e, a, "GET", "/blob/"+rev1, nil); rec.Code != 200 || rec.Body.Len() != 3024 {
		t.Errorf("the review copy of version 1: %d", rec.Code)
	}
	if rec := ctlDo(t, e, a, "GET", "/blob/"+file1, nil); rec.Code != 404 {
		t.Errorf("a retired file: %d", rec.Code)
	}
	att, _ := e.UploadAttachment(b.ID, "notes.png", testPNG)
	if rec := ctlDo(t, e, a, "GET", "/blob/"+att.SHA, nil); rec.Code != 404 {
		t.Errorf("an upload of another chat: %d", rec.Code)
	}
	// a summary that quotes an id doesn't make it a video's file
	m3 := videoManifestFor(file2, rev2, post2)
	m3["summary"] = "see " + att.SHA
	if out, isErr := ctlTool(t, e, a, "video_deliver", map[string]any{"artifact": v.ID, "manifest": m3}); isErr {
		t.Fatal(out)
	}
	if rec := ctlDo(t, e, a, "GET", "/blob/"+att.SHA, nil); rec.Code != 404 {
		t.Errorf("an id quoted in a summary: %d", rec.Code)
	}
	// another project's chat can't add to it, or name its files
	p2 := &store.Project{Name: "other"}
	_ = e.st.CreateProject(p2)
	c := &store.Thread{ProjectID: p2.ID, Kind: "chat"}
	_ = e.st.CreateThread(c)
	// bytes that aren't an MP4, sent under an MP4's name, aren't taken as the video
	notMP4 := putBlob(t, e, a, "fake.mp4", []byte("#!/bin/sh\necho not a video at all\n"))
	if out, isErr := ctlTool(t, e, a, "video_deliver", map[string]any{"artifact": v.ID, "manifest": videoManifestFor(notMP4, rev2, post2)}); !isErr || !strings.Contains(out, "isn't an MP4 file") {
		t.Fatalf("a script named .mp4 was delivered as the video: %s", out)
	}
	if out, isErr := ctlTool(t, e, c, "video_deliver", map[string]any{"artifact": v.ID, "manifest": videoManifestFor(file2, rev2, post2)}); !isErr || !strings.Contains(out, "no file of this project") {
		t.Errorf("another project's files: %v %s", isErr, out)
	}
	if rec := ctlDo(t, e, c, "GET", "/blob/"+rev2, nil); rec.Code != 404 {
		t.Errorf("another project's video: %d", rec.Code)
	}
	// read as words; never written as a page
	if out, _ := ctlTool(t, e, a, "artifact_read", map[string]any{"id": v.ID}); !strings.Contains(out, "kind: video") || !strings.Contains(out, "1:24.6 long") ||
		strings.Contains(out, rev2) || !strings.Contains(out, "1. done at 0:19.6: Circle on the button.") {
		t.Errorf("artifact_read: %s", out)
	}
	if v1 := videoReadBack(v1, 3); !strings.Contains(v1, "File: removed") {
		t.Errorf("an older version read: %s", v1)
	}
	if out, isErr := ctlTool(t, e, a, "artifact_update", map[string]any{"id": v.ID, "base_version": 3, "content": "{}"}); !isErr || !strings.Contains(out, "switchboard_video deliver") {
		t.Errorf("artifact_update of a video: %v %s", isErr, out)
	}
	if out, isErr := ctlTool(t, e, a, "artifact_create", map[string]any{"title": "x", "kind": "video", "content": "{}"}); !isErr || !strings.Contains(out, "switchboard_video deliver") {
		t.Errorf("artifact_create of a video: %v %s", isErr, out)
	}
	if _, err := e.st.UpdateArtifact(v.ID, 3, "{}", "user", ""); !errors.Is(err, store.ErrConflict) {
		t.Errorf("a page write of a video: %v", err)
	}
	// deleting the chat leaves no blob
	if err := e.DeleteChat(a.ID); err != nil {
		t.Fatal(err)
	}
	if n := blobFiles(t, e); n != 1 { // (b's upload)
		t.Errorf("%d blobs left after deleting the chat", n)
	}
}

// A file the runner streamed out that no call names goes once its hold expires; one attach
// names is shown (a media event keeps it), and only to the chat that streamed it.
func TestHeldBlobsAndStreamedAttach(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	lone := putBlob(t, e, a, "lone.mp4", fakeMP4(7, 100))
	shot := putBlob(t, e, a, "shot.png", testPNG)
	if out, isErr := ctlTool(t, e, b, "attach", map[string]any{"sha": shot, "path": "/work/shot.png"}); !isErr {
		t.Errorf("another chat attached a held file: %s", out)
	}
	out, isErr := ctlTool(t, e, a, "attach", map[string]any{"sha": shot, "path": "/work/.scratch/shot.png", "caption": "the page"})
	if isErr || !strings.Contains(out, "Shown to the user: shot.png") {
		t.Fatalf("%v %s", isErr, out)
	}
	evs, _ := e.st.Events(a.ProjectID, a.ID, 0, 100)
	var media map[string]any
	for _, ev := range evs {
		if ev.Type == "media" {
			_ = json.Unmarshal(ev.Payload, &media)
		}
	}
	if media["sha"] != shot || media["mime"] != "image/png" || media["w"] != float64(40) {
		t.Errorf("media: %v", media)
	}
	if e.st.HeldBy(a.ID, shot) {
		t.Error("attach left its hold")
	}
	// the hour passes
	orphans, err := e.st.SweepHolds(time.Now().Add(heldBlobGrace + time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	e.removeBlobs(orphans)
	if _, err := os.Stat(e.BlobPath(lone)); !os.IsNotExist(err) {
		t.Error("an unnamed file outlived its hold")
	}
	if _, err := os.Stat(e.BlobPath(shot)); err != nil {
		t.Error("an attached file went with the holds")
	}
	// the server's limit, said as the agent reads it
	if _, err := e.SetUploadLimits(20<<20, 0); err != nil {
		t.Fatal(err)
	}
	big := httptest.NewRequest("PUT", "/blob?name=x.mp4", nil)
	big.ContentLength = 21 << 20
	rec := httptest.NewRecorder()
	rt := &threadRT{id: a.ID, ch: make(chan struct{})}
	e.ctlHandler(rt).ServeHTTP(rec, big)
	if rec.Code != 413 || !strings.Contains(rec.Body.String(), "file too large (max 20 MB)") {
		t.Errorf("over the limit: %d %s", rec.Code, rec.Body)
	}
}

// A video attached with the poster the runner streamed just before: the media event names it
// with its size, the hold on it is used up, and it stays with the event after the holds are swept.
// A poster that isn't a picture, or one this chat doesn't hold, is left out; a picture gets none.
func TestStreamedAttachPoster(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	media := func(c *store.Thread) map[string]any {
		evs, _ := e.st.Events(c.ProjectID, c.ID, 0, 100)
		var m map[string]any
		for _, ev := range evs {
			if ev.Type == "media" {
				m = nil
				_ = json.Unmarshal(ev.Payload, &m)
			}
		}
		return m
	}
	vid := putBlob(t, e, a, "flow.mp4", fakeMP4(7, 100))
	poster := putBlob(t, e, a, "flow-poster.png", testPNG)
	if out, isErr := ctlTool(t, e, a, "attach", map[string]any{"sha": vid, "path": "/work/flow.mp4", "poster_sha": poster}); isErr {
		t.Fatal(out)
	}
	p, _ := media(a)["poster"].(map[string]any)
	if p == nil || p["sha"] != poster || p["w"] != float64(40) || p["h"] == nil {
		t.Errorf("poster: %v", media(a))
	}
	if e.st.HeldBy(a.ID, poster) {
		t.Error("attach left the poster's hold")
	}
	orphans, err := e.st.SweepHolds(time.Now().Add(heldBlobGrace + time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	e.removeBlobs(orphans)
	if _, err := os.Stat(e.BlobPath(poster)); err != nil {
		t.Error("the poster went with the holds")
	}
	// not a picture; held by another chat; on a picture
	vid2 := putBlob(t, e, a, "two.mp4", fakeMP4(8, 100))
	notPic := putBlob(t, e, a, "x.mp4", fakeMP4(9, 100))
	if out, isErr := ctlTool(t, e, a, "attach", map[string]any{"sha": vid2, "path": "/work/two.mp4", "poster_sha": notPic}); isErr || media(a)["poster"] != nil {
		t.Errorf("a poster that's a video: %v %s %v", isErr, out, media(a))
	}
	vid3 := putBlob(t, e, a, "three.mp4", fakeMP4(10, 100))
	theirs := putBlob(t, e, b, "theirs.png", pngOf(30, 20))
	if out, isErr := ctlTool(t, e, a, "attach", map[string]any{"sha": vid3, "path": "/work/three.mp4", "poster_sha": theirs}); isErr || media(a)["poster"] != nil {
		t.Errorf("another chat's poster: %v %s %v", isErr, out, media(a))
	}
	shot := putBlob(t, e, a, "shot.png", testPNG)
	pic := putBlob(t, e, a, "p.png", pngOf(30, 20))
	if out, isErr := ctlTool(t, e, a, "attach", map[string]any{"sha": shot, "path": "/work/shot.png", "poster_sha": pic}); isErr || media(a)["poster"] != nil {
		t.Errorf("a picture with a poster: %v %s %v", isErr, out, media(a))
	}
}

// The manifest's checks, one refusal each.
func TestVideoManifestChecks(t *testing.T) {
	blobs := map[string]*store.Blob{}
	add := func(fill, mime string) string {
		sha := strings.Repeat(fill, 64)
		blobs[sha] = &store.Blob{SHA: sha, Mime: mime, Size: 10, Name: "n"}
		return sha
	}
	mp4, review, jpg, srt, png := add("a", "video/mp4"), add("b", "video/mp4"), add("c", "image/jpeg"), add("d", "text/plain; charset=utf-8"), add("e", "image/png")
	lookup := func(sha string) (*store.Blob, error) {
		if b, ok := blobs[sha]; ok {
			return b, nil
		}
		return nil, store.ErrNotFound
	}
	good := func() map[string]any {
		m := videoManifestFor(mp4, review, jpg)
		m["captions"] = []any{map[string]any{"sha": srt, "name": "a.srt", "lang": "pt-BR"}}
		m["chapters"] = []any{map[string]any{"t": 0, "title": " Hello\nthere "}}
		return m
	}
	m, err := ParseVideoManifest(mustJSON(good()), lookup)
	if err != nil || m.Chapters[0].Title != "Hello there" || m.File.Mime != "video/mp4" || m.File.Size != 10 {
		t.Fatalf("%+v %v", m, err)
	}
	long := good()
	long["summary"] = strings.Repeat("é", 2500)
	if m, err := ParseVideoManifest(mustJSON(long), lookup); err != nil || len([]rune(m.Summary)) != 2000 {
		t.Errorf("a long summary: %v", err)
	}
	for name, change := range map[string]func(m map[string]any){
		"sbvideo":       func(m map[string]any) { m["sbvideo"] = 2 },
		"duration":      func(m map[string]any) { m["duration"] = 0 },
		"width":         func(m map[string]any) { m["width"] = 0 },
		"fps":           func(m map[string]any) { m["fps"] = -1 },
		"file is":       func(m map[string]any) { delete(m, "file") },
		"file.sha":      func(m map[string]any) { m["file"] = map[string]any{"sha": "nope"} },
		"no file of":    func(m map[string]any) { m["file"] = map[string]any{"sha": strings.Repeat("f", 64)} },
		"must be video": func(m map[string]any) { m["file"] = map[string]any{"sha": jpg} },
		"review is":     func(m map[string]any) { delete(m, "review") },
		"review.width":  func(m map[string]any) { m["review"] = map[string]any{"sha": review} },
		"poster must":   func(m map[string]any) { m["poster"] = map[string]any{"sha": mp4, "w": 1, "h": 1} },
		"poster needs":  func(m map[string]any) { m["poster"] = map[string]any{"sha": png, "w": 1, "h": 1, "at": 999} },
		"captions[0]":   func(m map[string]any) { m["captions"] = []any{map[string]any{"sha": mp4}} },
		"language tag":  func(m map[string]any) { m["captions"] = []any{map[string]any{"sha": srt, "lang": "<b>"}} },
		"chapters[0].t": func(m map[string]any) { m["chapters"] = []any{map[string]any{"t": 100, "title": "x"}} },
		"needs a title": func(m map[string]any) { m["chapters"] = []any{map[string]any{"t": 1, "title": " "}} },
		"status must":   func(m map[string]any) { m["changes"] = []any{map[string]any{"n": 1, "status": "maybe", "text": "x"}} },
		"note's number": func(m map[string]any) { m["changes"] = []any{map[string]any{"n": 0, "status": "done", "text": "x"}} },
		"changes[0].at": func(m map[string]any) {
			m["changes"] = []any{map[string]any{"n": 1, "status": "done", "at": -1, "text": "x"}}
		},
		"at most 100":    func(m map[string]any) { m["changes"] = make([]any, 101) },
		"from_notes":     func(m map[string]any) { m["from_notes"] = map[string]any{"version": 0, "count": 1} },
		"at most 200 ch": func(m map[string]any) { m["chapters"] = make([]any, 201) },
	} {
		m := good()
		change(m)
		_, err := ParseVideoManifest(mustJSON(m), lookup)
		want := strings.TrimSuffix(name, " ch")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// retention: the file goes, nothing else
	content := (&VideoManifest{SBVideo: 1, Duration: 1, Width: 1, Height: 1, FPS: 1, File: &VideoFile{SHA: mp4}, Review: &VideoReview{SHA: review}, Poster: &VideoPoster{SHA: jpg}}).Content()
	retired, ok := RetireVideoFile(content)
	if !ok || strings.Contains(retired, mp4) || !strings.Contains(retired, review) || !strings.Contains(retired, `"file":null,"file_removed":true`) {
		t.Errorf("retired: %v %s", ok, retired)
	}
	if _, ok := RetireVideoFile(retired); ok {
		t.Error("retired twice")
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// The type table: sniffed bytes, the extension where sniffing can't tell.
func TestBlobMime(t *testing.T) {
	for name, want := range map[string]string{
		"a.mov": "video/quicktime", "a.mkv": "video/x-matroska", "a.m4v": "video/mp4", "a.mp4": "video/mp4", "a.mp3": "audio/mpeg",
		"a.wav": "audio/wav", "a.m4a": "audio/mp4", "a.srt": "text/plain; charset=utf-8", "a.vtt": "text/plain; charset=utf-8",
		"a.docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "a.bin": "application/octet-stream",
	} {
		head := []byte{0, 1, 2, 3}
		if name == "a.docx" {
			head = []byte("PK\x03\x04")
		}
		if got := blobMime(name, head); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	// real files' first bytes (ffmpeg's, 48 bytes): the sniffer calls some of them otherwise
	for name, c := range map[string]struct{ head, want string }{
		"a.mkv":  {"1a45dfa3a34286810142f7810142f2810442f381084282886d6174726f736b6142878104428581021853806701000000", "video/x-matroska"},
		"a.webm": {"1a45dfa39f4286810142f7810142f2810442f381084282847765626d428781024285810218538067010000000000b002", "video/webm"},
		"a.wav":  {"52494646ce58010057415645666d7420100000000100010044ac000088580100020010004c4953541a000000494e464f", "audio/wav"},
		"a.m4a":  {"0000001c667479704d344120000002004d34412069736f6d69736f320000000866726565000021f86d646174de02004c", "audio/mp4"},
		"a.mov":  {"000000146674797071742020000002007174202000000008776964650000b6bc6d646174000002ae0605ffffaadc45e9", "video/quicktime"},
		"a.mp3":  {"49443304000000000023545353450000000f0000034c61766636332e31362e3130300000000000000000000000fffb40", "audio/mpeg"},
	} {
		head, _ := hex.DecodeString(c.head)
		if got := blobMime(name, head); got != c.want {
			t.Errorf("a real %s: %s, want %s", name, got, c.want)
		}
	}
	if got := blobMime("a.mov", testPNG); got != "image/png" { // (the bytes win over a name)
		t.Errorf("a PNG named .mov: %s", got)
	}
	if got := sizeLimit(4 << 30); got != "4 GB" {
		t.Error(got)
	}
	if got := humanSize(3 << 30); got != "3.0 GB" {
		t.Error(got)
	}
}

// zeros is an endless reader of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// heapWatch samples the heap in use while f runs and returns how far it rose above where it
// started.
func heapWatch(f func()) uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapInuse
	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	f()
	close(stop)
	<-done
	if peak.Load() < base {
		return 0
	}
	return peak.Load() - base
}

// 300 MB out of a container (PUT /blob through a real socket's HTTP server) and back (GET
// /blob/{sha}) while the server's heap stays flat: no whole-file buffers on these hops.
func TestRunnerBlobsStreamWithFlatMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("moves 600 MB")
	}
	const big = 300 << 20
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	rt := &threadRT{id: a.ID, ch: make(chan struct{})}
	srv := httptest.NewServer(e.ctlHandler(rt))
	defer srv.Close()
	var sha string
	grew := heapWatch(func() {
		req, _ := http.NewRequest("PUT", srv.URL+"/blob?name=big.mp4", io.MultiReader(bytes.NewReader(fakeMP4(0, 0)), io.LimitReader(zeros{}, big-int64(len(fakeMP4(0, 0))))))
		req.ContentLength = big
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ SHA string }
		_ = json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("PUT: %d", res.StatusCode)
		}
		sha = out.SHA
	})
	h := sha256.New()
	_, _ = h.Write(fakeMP4(0, 0)) // (an MP4's first box, then zeros: it is delivered as a video below)
	_, _ = io.CopyN(h, zeros{}, big-int64(len(fakeMP4(0, 0))))
	if sha != hex.EncodeToString(h.Sum(nil)) {
		t.Fatalf("stored as %s", sha)
	}
	if fi, err := os.Stat(e.BlobPath(sha)); err != nil || fi.Size() != big {
		t.Fatal(fi, err)
	}
	t.Logf("PUT 300 MB: the heap rose %.1f MB", float64(grew)/(1<<20))
	if grew > 48<<20 {
		t.Errorf("PUT 300 MB: the heap rose %d MB", grew>>20)
	}
	// delivered as a video, it comes back
	rev, post := putBlob(t, e, a, "r.mp4", fakeMP4(1, 10)), putBlob(t, e, a, "p.jpg", fakeJPEG(1))
	if out, isErr := ctlTool(t, e, a, "video_deliver", map[string]any{"title": "Big", "manifest": videoManifestFor(sha, rev, post)}); isErr {
		t.Fatal(out)
	}
	grew = heapWatch(func() {
		res, err := http.Get(srv.URL + "/blob/" + sha)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if n != big {
			t.Fatalf("GET: %d bytes", n)
		}
	})
	t.Logf("GET 300 MB: the heap rose %.1f MB", float64(grew)/(1<<20))
	if grew > 48<<20 {
		t.Errorf("GET 300 MB: the heap rose %d MB", grew>>20)
	}
}

// A remote machine's chat sends files through the machine API (the machine's relay: its
// token, the chat placed on it), to the chat's own control API, a consult agent's too.
func TestMachineBlobRoutes(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	m, tok, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadMachine(a.ID, m.ID)
	rt := &threadRT{id: a.ID, ch: make(chan struct{}), machine: m.ID}
	rt.ctl = e.consultRoute(rt, e.ctlHandler(rt), false)
	e.mu.Lock()
	e.rts[a.ID] = rt
	e.mu.Unlock()
	defer func() { e.mu.Lock(); delete(e.rts, a.ID); e.mu.Unlock() }()
	do := func(method, path, token string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(rec, req)
		return rec
	}
	data := fakeMP4(9, 4096)
	rec := do("PUT", "/machine/v1/t/"+a.ID+"/blobs?name=cut.mp4", tok, data)
	var out struct{ SHA, Mime string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Mime != "video/mp4" || !e.st.HeldBy(a.ID, out.SHA) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := do("PUT", "/machine/v1/t/"+a.ID+"/blobs?name=x.mp4", "sbm_nope", data); rec.Code != 401 {
		t.Errorf("a stranger's token: %d", rec.Code)
	}
	if rec := do("PUT", "/machine/v1/t/"+a.ID+"/blobs?name=x.mp4&consult=../x", tok, data); rec.Code != 400 {
		t.Errorf("a bad consult id: %d", rec.Code)
	}
	if rec := do("PUT", "/machine/v1/t/"+a.ID+"/blobs?name=x.mp4&consult=c_none", tok, data); rec.Code == 200 {
		t.Errorf("a consult agent that isn't there: %d", rec.Code)
	}
	if rec := do("GET", "/machine/v1/t/"+a.ID+"/blobs/"+out.SHA, tok, nil); rec.Code != 404 {
		t.Errorf("a file no video names: %d", rec.Code)
	}
	rev, post := putBlob(t, e, a, "r.mp4", fakeMP4(1, 10)), putBlob(t, e, a, "p.jpg", fakeJPEG(1))
	if out, isErr := ctlTool(t, e, a, "video_deliver", map[string]any{"title": "Remote", "manifest": videoManifestFor(out.SHA, rev, post)}); isErr {
		t.Fatal(out)
	}
	req := httptest.NewRequest("GET", "/machine/v1/t/"+a.ID+"/blobs/"+out.SHA, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Range", "bytes=0-3")
	rec = httptest.NewRecorder()
	e.MachineAPI().ServeHTTP(rec, req)
	if rec.Code != 206 || rec.Body.String() != string(data[:4]) {
		t.Errorf("a range of the video: %d %q", rec.Code, rec.Body)
	}
}

// A message's files together stay under the setting's message limit.
func TestMessageLimitFromTheSetting(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	if _, err := e.SetUploadLimits(20<<20, 30<<20); err != nil {
		t.Fatal(err)
	}
	var atts []store.Attachment
	for i := range 2 {
		att, err := e.UploadAttachment(a.ID, fmt.Sprintf("part%d.bin", i), bytes.Repeat([]byte{byte(i + 1)}, 16<<20))
		if err != nil {
			t.Fatal(err)
		}
		atts = append(atts, *att)
	}
	if err := e.PostUserMessage(a.ID, "both", store.Grant{}, atts); err == nil || !strings.Contains(err.Error(), "attachments too large together (max 30 MB)") {
		t.Errorf("32 MB over a 30 MB message: %v", err)
	}
	if _, err := e.SetUploadLimits(20<<20, 40<<20); err != nil {
		t.Fatal(err)
	}
	if err := e.PostUserMessage(a.ID, "both", store.Grant{}, atts); err != nil {
		t.Errorf("32 MB under 40 MB: %v", err)
	}
}

// A request that asks where an upload stands while another completes it (its part file has
// left for the blob, its row doesn't say so yet) doesn't forget the upload; with no request
// on it, an upload whose part file is gone is forgotten.
func TestUploadStatusDuringComplete(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	u, _ := e.StartUpload(a.ID, "x.bin", 4)
	if _, err := e.WriteUpload(u.ID, 0, strings.NewReader("abcd"), 4); err != nil {
		t.Fatal(err)
	}
	if !e.uploads.take(u.ID) { // (a complete under way)
		t.Fatal("the upload is taken")
	}
	held := e.partPath(u.ID) + ".moved"
	if err := os.Rename(e.partPath(u.ID), held); err != nil {
		t.Fatal(err)
	}
	if s, err := e.UploadStatus(u.ID); err != nil || s.Offset != 4 {
		t.Fatalf("status during a complete: %+v %v", s, err)
	}
	if _, err := e.WriteUpload(u.ID, 4, strings.NewReader(""), 0); status(err) != 409 {
		t.Errorf("a write during a complete: %v", err)
	}
	if _, err := e.st.PendingUploadByID(u.ID); err != nil {
		t.Fatalf("the upload was forgotten under its complete: %v", err)
	}
	_ = os.Rename(held, e.partPath(u.ID))
	e.uploads.put(u.ID)
	if att, err := e.CompleteUpload(u.ID); err != nil || att.Size != 4 {
		t.Fatalf("%+v %v", att, err)
	}
	u2, _ := e.StartUpload(a.ID, "y.bin", 4)
	_ = os.Remove(e.partPath(u2.ID))
	if _, err := e.UploadStatus(u2.ID); status(err) != 404 {
		t.Errorf("no part file, no request: %v", err)
	}
	if _, err := e.st.PendingUploadByID(u2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("its row: %v", err)
	}
}

// A file whose rows can't be written stays in the spool (a complete can be tried again) and
// leaves no blob; once they are written, the spooled file is gone and the blob is it.
func TestKeepSpoolKeepsTheFileUntilItsRows(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	data := []byte("the footage")
	u, _ := e.StartUpload(a.ID, "x.bin", int64(len(data)))
	if _, err := e.WriteUpload(u.ID, 0, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	if err := e.keepSpool(e.partPath(u.ID), sha, func() error { return errors.New("the database is busy") }); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(e.BlobPath(sha)); !os.IsNotExist(err) {
		t.Errorf("a blob without rows was left: %v", err)
	}
	if s, err := e.UploadStatus(u.ID); err != nil || s.Offset != int64(len(data)) {
		t.Fatalf("the upload after a failed complete: %+v %v", s, err)
	}
	att, err := e.CompleteUpload(u.ID)
	if err != nil || att.SHA != sha {
		t.Fatalf("%+v %v", att, err)
	}
	if got, _ := os.ReadFile(e.BlobPath(sha)); !bytes.Equal(got, data) || len(partFiles(t, e)) != 0 {
		t.Errorf("blob %q, parts %v", got, partFiles(t, e))
	}
	// a volume without hard links: the file is moved, and moved back when its rows fail
	linkFile = func(string, string) error { return errors.New("no hard links here") }
	t.Cleanup(func() { linkFile = os.Link })
	data2 := []byte("more footage")
	u2, _ := e.StartUpload(a.ID, "y.bin", int64(len(data2)))
	if _, err := e.WriteUpload(u2.ID, 0, bytes.NewReader(data2), int64(len(data2))); err != nil {
		t.Fatal(err)
	}
	sum2 := sha256.Sum256(data2)
	sha2 := hex.EncodeToString(sum2[:])
	if err := e.keepSpool(e.partPath(u2.ID), sha2, func() error { return errors.New("the database is busy") }); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(e.BlobPath(sha2)); !os.IsNotExist(err) {
		t.Errorf("a moved blob without rows was left: %v", err)
	}
	if att, err := e.CompleteUpload(u2.ID); err != nil || att.SHA != sha2 {
		t.Fatalf("without hard links: %+v %v", att, err)
	}
	if got, _ := os.ReadFile(e.BlobPath(sha2)); !bytes.Equal(got, data2) || len(partFiles(t, e)) != 0 {
		t.Errorf("blob %q, parts %v", got, partFiles(t, e))
	}
	if att, err := e.UploadAttachment(a.ID, "note.txt", []byte("a single request")); err != nil || att.Size != 16 {
		t.Errorf("a single request without hard links: %+v %v", att, err)
	}
}

// The volume filling while an upload is under way: a chunk is refused with 507 before it is
// written, and a write the volume has no room for is said the same way.
func TestChunkRefusedWhenTheDiskFills(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	var free uint64 = 100 << 30
	e.freeSpace = func(string) (uint64, error) { return free, nil }
	u, _ := e.StartUpload(a.ID, "x.bin", 10)
	free = diskFloor + 5
	if _, err := e.WriteUpload(u.ID, 0, strings.NewReader("0123456789"), 10); status(err) != 507 {
		t.Errorf("a chunk past the floor: %v", err)
	}
	if s, _ := e.UploadStatus(u.ID); s == nil || s.Offset != 0 {
		t.Errorf("it wrote: %+v", s)
	}
	free = diskFloor + 10
	if _, err := e.WriteUpload(u.ID, 0, strings.NewReader("0123456789"), 10); err != nil {
		t.Errorf("a chunk that fits: %v", err)
	}
	full := fmt.Errorf("writing: %w", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC})
	if code, body, ok := UploadRefusal(full); !ok || code != 507 || body["error"] != "not enough disk space on the server" {
		t.Errorf("a full disk: %d %v", code, body)
	}
}

// A connection that goes quiet mid-chunk is cut off after the idle time: the upload keeps what
// came, and the next request can write to it (the stalled one doesn't hold it).
func TestStalledChunkIsCutOff(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	// one wording for a stall, from a chunk's write and from any other body read (the contract's)
	const stalled = "the upload stalled: no bytes for 120 seconds"
	if code, body, ok := UploadRefusal(fmt.Errorf("reading: %w", os.ErrDeadlineExceeded)); !ok || code != 503 || body["error"] != stalled || errStalled().Msg != stalled {
		t.Errorf("a stalled body: %d %v, and a stalled chunk: %q", code, body, errStalled().Msg)
	}
	was := uploadIdle
	uploadIdle = 300 * time.Millisecond
	t.Cleanup(func() { uploadIdle = was })
	u, _ := e.StartUpload(a.ID, "x.bin", 2<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, done := IdleBody(w, r.Body)
		defer done()
		if _, err := e.WriteUpload(u.ID, 0, body, r.ContentLength); err != nil {
			writeUploadErr(w, err)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// the headers and the first megabyte, then nothing
	fmt.Fprintf(conn, "PATCH / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", 2<<20)
	if _, err := conn.Write(make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("the stalled request was never answered: %v", err)
	}
	var said struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&said)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || said.Error != errStalled().Msg { // (a 5xx: the apps resume after one)
		t.Errorf("a stalled chunk: %d %q", resp.StatusCode, said.Error)
	}
	s, err := e.UploadStatus(u.ID)
	if err != nil || s.Offset != 1<<20 {
		t.Fatalf("after the stall: %+v %v", s, err)
	}
	if next, err := e.WriteUpload(u.ID, s.Offset, io.LimitReader(zeros{}, 1<<20), 1<<20); err != nil || next != 2<<20 {
		t.Errorf("the rest: %d %v", next, err)
	}
}

// A delivery whose file went between its check and its write (a sweep, a delete) writes
// nothing; an attach renews its hold, so the sweep can't take the file under it.
func TestDeliverAndAttachAgainstTheSweep(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	gone := strings.Repeat("ab", 32)
	if _, _, _, err := e.st.PutVideoVersion(store.VideoVersion{ProjectID: a.ProjectID, ThreadID: a.ID, Title: "Cut", Author: a.ID,
		Content: `{"sbvideo":1}`, Files: []string{gone}}); err == nil || !strings.Contains(err.Error(), "no longer stored") {
		t.Fatalf("a version naming a file that went: %v", err)
	}
	if arts, _, _ := e.st.ListArtifacts(a.ProjectID, store.ArtifactFilter{}); len(arts) != 0 {
		t.Errorf("it left an artifact: %v", arts)
	}
	shot := putBlob(t, e, a, "shot.png", testPNG)
	late := time.Now().Add(2 * heldBlobGrace)
	if !e.st.RenewHold(a.ID, shot, late.UnixMilli()) {
		t.Fatal("a held file's hold wasn't renewed")
	}
	if orphans, _ := e.st.SweepHolds(time.Now().Add(heldBlobGrace + time.Minute).UnixMilli()); len(orphans) != 0 {
		t.Errorf("a renewed hold was swept: %v", orphans)
	}
	if e.st.RenewHold(a.ID, gone, late.UnixMilli()) {
		t.Error("a hold nobody has was renewed")
	}
	orphans, _ := e.st.SweepHolds(late.Add(time.Minute).UnixMilli())
	e.removeBlobs(orphans)
	if out, isErr := ctlTool(t, e, a, "attach", map[string]any{"sha": shot, "path": "/work/shot.png"}); !isErr || !strings.Contains(out, "send it again") {
		t.Errorf("attach after its hold went: %v %s", isErr, out)
	}
}

// An Office file too large to hold in memory gets no preview (and isn't read for one).
func TestNoPreviewOfAHugeDocument(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	f := (&fakeRender{out: pdfOut(fakePDF("x"), 1)}).install(e)
	size := int64(maxPreviewSource + 1)
	u, err := e.StartUpload(a.ID, "huge.docx", size)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.WriteUpload(u.ID, 0, io.MultiReader(strings.NewReader("PK\x03\x04"), io.LimitReader(zeros{}, size-4)), -1); err != nil {
		t.Fatal(err)
	}
	att, err := e.CompleteUpload(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		p, err := e.st.BlobPreview(att.SHA)
		if err == nil && p.State == store.PreviewFailed {
			if !strings.Contains(p.Error, "over 50 MB") {
				t.Errorf("why: %q", p.Error)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the preview never failed: %+v %v", p, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if f.n() != 0 {
		t.Error("the document was read for the converter")
	}
}

// A chat's streamed files that no call named are held up to three times the largest file:
// past that the oldest go, the newest stay.
func TestHeldBlobsCap(t *testing.T) {
	e := newTestEngine(t)
	a, b := twoChats(t, e)
	if _, err := e.SetUploadLimits(20<<20, 0); err != nil { // (the cap: 60 MB)
		t.Fatal(err)
	}
	if _, err := e.SetUploadLimits(2<<50, 2<<50); err == nil {
		t.Error("a limit past the largest was taken")
	}
	other := putBlob(t, e, b, "other.mp4", fakeMP4(9, 18<<20))
	first := putBlob(t, e, a, "1.mp4", fakeMP4(1, 18<<20))
	second := putBlob(t, e, a, "2.mp4", fakeMP4(2, 18<<20))
	third := putBlob(t, e, a, "3.mp4", fakeMP4(3, 18<<20))
	if !e.st.HeldBy(a.ID, first) {
		t.Fatal("three files under the cap: the first went")
	}
	fourth := putBlob(t, e, a, "4.mp4", fakeMP4(4, 18<<20))
	if e.st.HeldBy(a.ID, first) {
		t.Error("the oldest file is still held past the cap")
	}
	if _, err := os.Stat(e.BlobPath(first)); !os.IsNotExist(err) {
		t.Errorf("its file stayed: %v", err)
	}
	for _, sha := range []string{second, third, fourth} {
		if _, err := os.Stat(e.BlobPath(sha)); err != nil || !e.st.HeldBy(a.ID, sha) {
			t.Errorf("a newer file %s went: %v", sha[:8], err)
		}
	}
	if !e.st.HeldBy(b.ID, other) {
		t.Error("another chat's file went with this chat's cap")
	}
}

// A file in blobs/ that no row names goes once it is an hour old (a server stopped between
// placing it and writing its rows); a young one, and a stored blob's, stay.
func TestStrayBlobFilesAreSwept(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	att, err := e.UploadAttachment(a.ID, "kept.txt", []byte("kept"))
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * strayBlobAge)
	_ = os.Chtimes(e.BlobPath(att.SHA), old, old)
	stray, young := strings.Repeat("c", 64), strings.Repeat("d", 64)
	for _, sha := range []string{stray, young} {
		if err := os.WriteFile(e.BlobPath(sha), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chtimes(e.BlobPath(stray), old, old)
	e.sweepUploads()
	if _, err := os.Stat(e.BlobPath(stray)); !os.IsNotExist(err) {
		t.Errorf("an old file without a row stayed: %v", err)
	}
	if _, err := os.Stat(e.BlobPath(young)); err != nil {
		t.Errorf("a young file went: %v", err)
	}
	if _, err := os.Stat(e.BlobPath(att.SHA)); err != nil {
		t.Errorf("a stored blob's file went: %v", err)
	}
}

// A file in blobs/ that isn't the size of the bytes its name says (a write cut short) is
// replaced by the upload of those bytes, not trusted.
func TestWrongSizedBlobFileIsReplaced(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	data := []byte("the whole document")
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	if err := os.WriteFile(e.BlobPath(sha), data[:5], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.UploadAttachment(a.ID, "doc.txt", data); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(e.BlobPath(sha)); !bytes.Equal(got, data) {
		t.Errorf("the blob is %q", got)
	}
}

// Files begun together can't each count the same free space: an upload's promise (the bytes
// it has yet to send and its workspace copy) and a stream's remaining bytes count against
// the next one, and are given back when it is cancelled or its bytes have landed.
func TestRoomIsPromisedOnce(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	e.freeSpace = func(string) (uint64, error) { return diskFloor + 30<<20, nil }
	u, err := e.StartUpload(a.ID, "a.bin", 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.StartUpload(a.ID, "b.bin", 10<<20); status(err) != 507 {
		t.Fatalf("a second upload into the first's room: %v", err)
	}
	if err := e.CancelUpload(u.ID); err != nil {
		t.Fatal(err)
	}
	u2, err := e.StartUpload(a.ID, "b.bin", 10<<20)
	if err != nil {
		t.Fatalf("after the first was cancelled: %v", err)
	}
	_ = e.CancelUpload(u2.ID)
	r, done, err := e.streamRoom(zeros{}, 20<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.streamRoom(zeros{}, 20<<20); status(err) != 507 {
		t.Fatalf("a second stream into the first's room: %v", err)
	}
	if _, err := io.CopyN(io.Discard, r, 15<<20); err != nil { // (landed: the volume's free space says them now)
		t.Fatal(err)
	}
	_, done2, err := e.streamRoom(zeros{}, 20<<20)
	if err != nil {
		t.Fatalf("after 15 MB of the first landed: %v", err)
	}
	done()
	done2()
	if e.room.inflight != 0 {
		t.Errorf("room still promised: %d", e.room.inflight)
	}
}

// cancelMidway cancels its upload after the first read.
type cancelMidway struct {
	r      io.Reader
	cancel func()
}

func (c *cancelMidway) Read(p []byte) (int, error) {
	n, err := c.r.Read(p[:min(len(p), 4)])
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	return n, err
}

// An upload cancelled while a chunk is being written: the chunk answers 404, not an offset
// of an upload that is gone, and nothing is left.
func TestCancelDuringAChunk(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	u, _ := e.StartUpload(a.ID, "x.bin", 10)
	body := &cancelMidway{r: strings.NewReader("0123456789"), cancel: func() { _ = e.CancelUpload(u.ID) }}
	if _, err := e.WriteUpload(u.ID, 0, body, 10); status(err) != 404 {
		t.Errorf("a chunk of a cancelled upload: %v", err)
	}
	if got := partFiles(t, e); len(got) != 0 {
		t.Errorf("part files left: %v", got)
	}
	if _, err := e.UploadStatus(u.ID); status(err) != 404 {
		t.Errorf("its status: %v", err)
	}
}
