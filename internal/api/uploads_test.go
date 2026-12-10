package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func jsonDo(t *testing.T, c *http.Client, method, url, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// The chunked upload over HTTP, as the apps use it: a 300 MB file (sparse: zeros) in 8 MB
// PATCHes from a file on disk, completed and sent with a message, while the server's heap
// stays flat. The limits route, the refusals' statuses and bodies, and the settings route.
func TestChunkedUploadOverHTTP(t *testing.T) {
	a, th := attachmentAPI(t)
	srv := httptest.NewServer(New(a.e, a.base, nil))
	defer srv.Close()
	c := srv.Client()
	base := srv.URL + "/api/v1"

	code, lim := jsonDo(t, c, "GET", base+"/uploads/limits", "")
	if code != 200 || fmt.Sprint(lim) != "map[chunk:8.388608e+06 max_file:4.294967296e+09 max_files:10 max_message:8.589934592e+09]" {
		t.Fatalf("limits: %d %v", code, lim)
	}
	const big = 300 << 20
	src := t.TempDir() + "/footage.mov"
	f, _ := os.Create(src)
	_ = f.Truncate(big)
	f.Close()

	code, up := jsonDo(t, c, "POST", base+"/threads/"+th.ID+"/uploads", `{"name":"footage.mov","size":314572800}`)
	if code != 201 || up["offset"] != float64(0) || up["chunk"] != float64(8<<20) || up["name"] != "footage.mov" {
		t.Fatalf("create: %d %v", code, up)
	}
	id := up["id"].(string)
	var att map[string]any
	grew := heapWatch(func() {
		in, _ := os.Open(src)
		defer in.Close()
		for off := int64(0); off < big; off += 8 << 20 {
			n := min(8<<20, big-off)
			req, _ := http.NewRequest("PATCH", fmt.Sprintf("%s/uploads/%s?offset=%d", base, id, off), io.NewSectionReader(in, off, n))
			req.ContentLength = n
			res, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var out map[string]int64
			_ = json.NewDecoder(res.Body).Decode(&out)
			res.Body.Close()
			if res.StatusCode != 200 || out["offset"] != off+n {
				t.Fatalf("PATCH at %d: %d %v", off, res.StatusCode, out)
			}
		}
		code, att = jsonDo(t, c, "POST", base+"/uploads/"+id+"/complete", "")
	})
	h := sha256.New()
	_, _ = io.CopyN(h, zeros{}, big)
	if code != 201 || att["sha"] != hex.EncodeToString(h.Sum(nil)) || att["size"] != float64(big) || att["name"] != "footage.mov" {
		t.Fatalf("complete: %d %v", code, att)
	}
	t.Logf("300 MB in chunks: the heap rose %.1f MB", float64(grew)/(1<<20))
	if grew > 64<<20 {
		t.Errorf("300 MB in chunks: the heap rose %d MB", grew>>20)
	}
	if code, st := jsonDo(t, c, "GET", base+"/uploads/"+id, ""); code != 200 || st["offset"] != float64(big) {
		t.Errorf("status after complete: %d %v", code, st)
	}
	body := fmt.Sprintf(`{"text":"cut this","attachments":[{"sha":%q,"name":"footage.mov"}]}`, att["sha"])
	if code, out := jsonDo(t, c, "POST", base+"/threads/"+th.ID+"/messages", body); code/100 != 2 {
		t.Fatalf("send: %d %v", code, out)
	}

	// refusals, each with its status and words (and the offset to go on from)
	code, up = jsonDo(t, c, "POST", base+"/threads/"+th.ID+"/uploads", `{"name":"b.bin","size":20}`)
	id2 := up["id"].(string)
	for _, r := range []struct {
		method, path, body string
		want               int
		has                string
	}{
		{"POST", "/threads/" + th.ID + "/uploads", `{"name":"x","size":5368709120}`, 413, `"file too large (max 4 GB)"`},
		{"POST", "/threads/" + th.ID + "/uploads", `{"name":"","size":5}`, 400, "name is required"},
		{"POST", "/threads/t_none/uploads", `{"name":"x","size":5}`, 404, "no such upload or chat"},
		{"PATCH", "/uploads/" + id2 + "?offset=4", "abc", 409, `"offset":0`},
		{"PATCH", "/uploads/" + id2 + "?offset=x", "abc", 400, "offset"},
		{"PATCH", "/uploads/" + id2 + "?offset=0", strings.Repeat("x", 21), 413, "size"},
		{"POST", "/uploads/" + id2 + "/complete", "", 409, `"upload incomplete"`},
		{"GET", "/uploads/up_" + strings.Repeat("0", 32), "", 404, "no such upload"},
		{"DELETE", "/uploads/up_" + strings.Repeat("0", 32), "", 204, ""},
	} {
		req, _ := http.NewRequest(r.method, base+r.path, strings.NewReader(r.body))
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != r.want || !strings.Contains(string(b), r.has) {
			t.Errorf("%s %s: %d %s, want %d with %s", r.method, r.path, res.StatusCode, b, r.want, r.has)
		}
	}
	req, _ := http.NewRequest("PATCH", base+"/uploads/"+id2+"?offset=0", io.LimitReader(zeros{}, 33<<20))
	req.ContentLength = 33 << 20
	if res, err := c.Do(req); err != nil || res.StatusCode != 413 {
		t.Errorf("a 33 MB chunk: %v %v", res.StatusCode, err)
	}
	if code, _ := jsonDo(t, c, "DELETE", base+"/uploads/"+id2, ""); code != 204 {
		t.Errorf("cancel: %d", code)
	}

	if code, out := jsonDo(t, c, "PUT", base+"/settings/uploads", `{"max_file":1073741824}`); code != 200 || out["max_file"] != float64(1<<30) || out["max_message"] != float64(8<<30) {
		t.Errorf("settings: %d %v", code, out)
	}
	if code, out := jsonDo(t, c, "PUT", base+"/settings/uploads", `{"max_file":1000}`); code != 400 || !strings.Contains(fmt.Sprint(out), "at least 20 MB") {
		t.Errorf("a tiny limit: %d %v", code, out)
	}
	if code, out := jsonDo(t, c, "GET", base+"/uploads/limits", ""); code != 200 || out["max_file"] != float64(1<<30) {
		t.Errorf("limits after the setting: %v", out)
	}
}

// A video artifact isn't a page: the apps' PUT is refused (409), and the read is as for any.
func TestVideoArtifactPutRefused(t *testing.T) {
	a, th := attachmentAPI(t)
	h := New(a.e, a.base, nil)
	blob := func(fill byte, mime string) string {
		sha := strings.Repeat(string("0123456789abcdef"[fill]), 64)
		_ = a.st.PutBlob(&store.Blob{SHA: sha, Mime: mime, Size: 1, Name: "x", ProjectID: th.ProjectID})
		return sha
	}
	content := fmt.Sprintf(`{"sbvideo":1,"duration":1,"width":2,"height":2,"fps":30,"file":{"sha":%q},"review":{"sha":%q,"width":2,"height":2},"poster":{"sha":%q,"w":2,"h":2,"at":0}}`,
		blob(1, "video/mp4"), blob(2, "video/mp4"), blob(3, "image/jpeg"))
	ar, _, _, err := a.st.PutVideoVersion(store.VideoVersion{ProjectID: th.ProjectID, ThreadID: th.ID, Title: "v", Author: th.ID, Content: content, Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	code, out := do(t, h, "PUT", "/api/v1/artifacts/"+ar.ID, "", `{"content":"x","base_version":1}`)
	if code != 409 || !strings.Contains(fmt.Sprint(out["error"]), "switchboard_video deliver") {
		t.Errorf("PUT a video: %d %v", code, out)
	}
	if code, out := do(t, h, "GET", "/api/v1/artifacts/"+ar.ID, "", ""); code != 200 || out["kind"] != "video" || out["content"] != content {
		t.Errorf("GET: %d %v", code, out)
	}
}

// heapWatch samples the heap in use while f runs and returns how far it rose.
func heapWatch(f func()) uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapInuse
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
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
	return max(peak.Load(), base) - base
}
