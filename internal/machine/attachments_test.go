package machine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The runner's GET /attachments/<sha> is streamed from the control plane, with the
// machine's token, past the call relay.
func TestAttachmentIsStreamed(t *testing.T) {
	sha := strings.Repeat("a", 64)
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/machine/v1/t/t1/attachments/"+sha || r.Header.Get("Authorization") != "Bearer sbm_x" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(strings.Repeat("z", 3<<20)))
	}))
	defer cp.Close()
	a := &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client()}
	h := a.ctl(savedChat{ThreadID: "t1"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/attachments/"+sha, nil))
	if rec.Code != 200 || rec.Body.Len() != 3<<20 {
		t.Errorf("%d, %d bytes", rec.Code, rec.Body.Len())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/attachments/..%2F..%2Fx", nil))
	if rec.Code != 404 {
		t.Errorf("bad id: %d", rec.Code)
	}
}

// A file out of the container (PUT /blob) and a delivered video's file back (GET /blob/<sha>)
// stream through the machine to the control plane with its token, past the call relay (which
// buffers 90 MB at most), a consult agent's under its own id; Range passes both ways.
func TestBlobsAreStreamed(t *testing.T) {
	sha := strings.Repeat("a", 64)
	const big = 200 << 20
	var got int64
	var gotQuery string
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sbm_x" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		switch {
		case r.Method == "PUT" && r.URL.Path == "/machine/v1/t/t1/blobs":
			if r.ContentLength != big {
				http.Error(w, "length", http.StatusLengthRequired)
				return
			}
			got, _ = io.Copy(io.Discard, r.Body)
			gotQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"sha":"` + sha + `"}`))
		case r.Method == "GET" && r.URL.Path == "/machine/v1/t/t1/blobs/"+sha && r.Header.Get("Range") == "bytes=10-19":
			w.Header().Set("Content-Range", "bytes 10-19/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("0123456789"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cp.Close()
	a := &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client()}
	h := a.ctl(savedChat{ThreadID: "t1"})
	srv := httptest.NewServer(h)
	defer srv.Close()
	put := func(path string) (int, string) {
		req, _ := http.NewRequest("PUT", srv.URL+path, io.LimitReader(zeroReader{}, big))
		req.ContentLength = big
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := put("/blob?name=my%20cut.mp4"); code != 200 || got != big || gotQuery != "name=my+cut.mp4" || !strings.Contains(body, sha) {
		t.Errorf("PUT: %d %q, the control plane got %d bytes, ?%s", code, body, got, gotQuery)
	}
	if code, _ := put("/consult/c_1/blob?name=x.mp4"); code != 200 || gotQuery != "consult=c_1&name=x.mp4" {
		t.Errorf("a consult agent's PUT: %d ?%s", code, gotQuery)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/blob/"+sha, nil)
	req.Header.Set("Range", "bytes=10-19")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 206 || string(b) != "0123456789" || res.Header.Get("Content-Range") != "bytes 10-19/100" {
		t.Errorf("GET a range: %d %q %q", res.StatusCode, b, res.Header.Get("Content-Range"))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/blob/..%2F..%2Fx", nil))
	if rec.Code != 404 {
		t.Errorf("bad id: %d", rec.Code)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }
