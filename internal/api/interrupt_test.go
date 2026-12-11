package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// POST /threads/{id}/interrupt takes no body (a released app's Send now), an empty one, or
// {"defer": …}; anything else is a 400. (What defer does: core's runcmd_test.go.)
func TestInterruptBody(t *testing.T) {
	a, th := attachmentAPI(t)
	h := New(a.e, a.base, nil)
	for _, c := range []struct {
		body string
		code int
	}{{"", 200}, {"{}", 200}, {`{"defer":true}`, 200}, {`{"defer":false}`, 200}, {"nonsense", 400}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/threads/"+th.ID+"/interrupt", strings.NewReader(c.body)))
		if rec.Code != c.code || c.code == 200 && !strings.Contains(rec.Body.String(), `"interrupted":false`) {
			t.Errorf("body %q: %d %s", c.body, rec.Code, rec.Body)
		}
	}
}
