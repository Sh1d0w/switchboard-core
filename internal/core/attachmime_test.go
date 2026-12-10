package core

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A file attached from the container gets the same type as an upload of it (blobMime), and the
// cap is the uploads setting, not a fixed 50 MB.
func TestAttachTypesAndCap(t *testing.T) {
	e := newTestEngine(t)
	for _, c := range []struct{ name, data, want string }{
		{"talk.srt", "1\n00:00:01,000 --> 00:00:02,000\nHi\n", "text/plain; charset=utf-8"},
		{"take.mov", "\x00\x00\x00\x14ftypqt  \x00\x00\x02\x00qt  ", "video/quicktime"},
		{"cut.mp4", "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2", "video/mp4"},
		{"notes.md", "# Notes\n", "text/markdown; charset=utf-8"},
	} {
		b, err := e.PutBlob("p", c.name, []byte(c.data))
		if err != nil || b.Mime != c.want {
			t.Errorf("%s: %v %q, want %q", c.name, err, b.Mime, c.want)
		}
	}
	lead := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	th := &store.Thread{ProjectID: lead.ProjectID, ParentID: lead.ID, Kind: "sub", Role: "implementer"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	attach := func(n int) error {
		args, _ := json.Marshal(map[string]string{"path": "/work/big.txt", "data_b64": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", n)))})
		_, err := call(t, e, th, "attach", string(args))
		return err
	}
	// past the old 50 MB, under the default setting: sent
	if err := attach(50<<20 + 1); err != nil {
		t.Errorf("51 MB under the uploads setting: %v", err)
	}
	_ = e.st.SetSetting(settingMaxFile, strconv.Itoa(minUploadLimit))
	if err := attach(minUploadLimit + 1); err == nil || !strings.Contains(err.Error(), "file too large (max 20 MB)") {
		t.Errorf("over the uploads setting: %v", err)
	}
}

// A blob stored by PutBlob over a stray file of the same bytes (an hour old, no row) is never
// left with a row and no file when the stray sweep runs between PutBlob's look at the file and
// its row.
func TestPutBlobAgainstTheStraySweep(t *testing.T) {
	e := newTestEngine(t)
	data := []byte("the same bytes, left by a server that stopped")
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	p := e.BlobPath(sha)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(p, old, old)
	var wg sync.WaitGroup
	putBlobPause = func() {
		wg.Add(1)
		go func() { defer wg.Done(); e.sweepStrayBlobs() }()
		time.Sleep(100 * time.Millisecond)
	}
	defer func() { putBlobPause = nil }()
	if _, err := e.PutBlob("p", "a.txt", data); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if _, err := e.st.Blob(sha); err != nil {
		t.Fatalf("no row: %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("the blob has its row and no file: %v", err)
	}
}
