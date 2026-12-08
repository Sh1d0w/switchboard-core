package machine

import (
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
