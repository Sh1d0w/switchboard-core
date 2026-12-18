package api

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// GET /threads/{id}/mail lists a chat's stored mail (no bodies), and
// GET /threads/{id}/mail/{mail_id} serves the whole stored body (paged with offset/limit),
// from either side of the exchange.
func TestThreadMailRecoveryRoutes(t *testing.T) {
	e, h := newTestAPIEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.Store().CreateProject(p); err != nil {
		t.Fatal(err)
	}
	parent := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.Store().CreateThread(parent); err != nil {
		t.Fatal(err)
	}
	sender := &store.Thread{ProjectID: p.ID, ParentID: parent.ID, Kind: "sub"}
	if err := e.Store().CreateThread(sender); err != nil {
		t.Fatal(err)
	}
	other := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.Store().CreateThread(other); err != nil {
		t.Fatal(err)
	}
	body := "LONG-START\n"
	for len(body) < 60000 {
		body += "a finding line that makes the report long\n"
	}
	body += "LONG-END"
	m := &store.Mail{ThreadID: parent.ID, FromThread: sender.ID, Kind: "report", Body: body, RunLine: "ran: tests passed"}
	if err := e.Store().PutMail(m); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/"+parent.ID+"/mail", nil))
	if rec.Code != 200 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("list: %v %s", err, rec.Body)
	}
	if int64(list[0]["id"].(float64)) != m.ID || int(list[0]["bytes"].(float64)) != len(body) || list[0]["body"] != nil {
		t.Errorf("list row: %v", list[0])
	}

	for _, th := range []*store.Thread{parent, sender} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/"+th.ID+"/mail/"+strconv.FormatInt(m.ID, 10), nil))
		if rec.Code != 200 {
			t.Fatalf("%s read: %d %s", th.ID, rec.Code, rec.Body)
		}
		var got map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got["body"] != body || got["run_line"] != "ran: tests passed" || int(got["bytes"].(float64)) != len(body) {
			t.Errorf("%s read: %d bytes, want %d (run line %q)", th.ID, len(got["body"].(string)), len(body), got["run_line"])
		}
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/"+parent.ID+"/mail/"+strconv.FormatInt(m.ID, 10)+"?offset=10&limit=100", nil))
	var page map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if rec.Code != 200 || page["body"] != body[10:110] || int(page["offset"].(float64)) != 10 || int(page["end"].(float64)) != 110 || int(page["next_offset"].(float64)) != 110 {
		t.Errorf("page: %d %v", rec.Code, page)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/"+other.ID+"/mail/"+strconv.FormatInt(m.ID, 10), nil))
	if rec.Code != 404 {
		t.Errorf("unrelated chat read: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/"+parent.ID+"/mail/999999", nil))
	if rec.Code != 404 {
		t.Errorf("missing mail: %d", rec.Code)
	}
}

// Pagination, clamp, bad parameters and paging edges of the recovery routes.
func TestThreadMailEdges(t *testing.T) {
	e, h := newTestAPIEngine(t)
	p := &store.Project{Name: "p"}
	_ = e.Store().CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = e.Store().CreateThread(th)
	for i := 0; i < 202; i++ {
		if err := e.Store().PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) (int, map[string]any, []map[string]any) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var one map[string]any
		var list []map[string]any
		b := rec.Body.Bytes()
		_ = json.Unmarshal(b, &one)
		_ = json.Unmarshal(b, &list)
		return rec.Code, one, list
	}
	if code, _, list := get("/api/v1/threads/" + th.ID + "/mail"); code != 200 || len(list) != 50 {
		t.Errorf("default list: %d %d rows, want 50", code, len(list))
	}
	if code, _, list := get("/api/v1/threads/" + th.ID + "/mail?limit=999&offset=0"); code != 200 || len(list) != 200 {
		t.Errorf("clamped list: %d %d rows, want 200", code, len(list))
	}
	if code, _, list := get("/api/v1/threads/" + th.ID + "/mail?limit=10&offset=200"); code != 200 || len(list) != 2 {
		t.Errorf("tail page: %d %d rows, want 2", code, len(list))
	}
	for _, q := range []string{"limit=0", "limit=-1", "limit=x", "offset=-1", "offset=x"} {
		if code, _, _ := get("/api/v1/threads/" + th.ID + "/mail?" + q); code != 400 {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}
	big := &store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: strings.Repeat("aé😀", 8000)}
	_ = e.Store().PutMail(big)
	base := "/api/v1/threads/" + th.ID + "/mail/" + strconv.FormatInt(big.ID, 10)
	if code, one, _ := get(base + "?limit=99999"); code != 200 || len(one["body"].(string)) != 32000 || int(one["end"].(float64)) != 32000 || int(one["next_offset"].(float64)) != 32000 {
		t.Errorf("clamp page: %d body=%d end=%v next=%v", code, len(one["body"].(string)), one["end"], one["next_offset"])
	}
	if code, one, _ := get(base + "?offset=" + strconv.Itoa(len(big.Body))); code != 200 || one["body"] != "" || int(one["offset"].(float64)) != len(big.Body) || one["next_offset"] != nil {
		t.Errorf("at end: %d %v", code, one)
	}
	if code, one, _ := get(base + "?offset=100000"); code != 200 || one["body"] != "" || int(one["offset"].(float64)) != len(big.Body) {
		t.Errorf("past end: %d %v", code, one)
	}
	empty := &store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: ""}
	_ = e.Store().PutMail(empty)
	if code, one, _ := get("/api/v1/threads/" + th.ID + "/mail/" + strconv.FormatInt(empty.ID, 10) + "?offset=0&limit=5"); code != 200 || one["body"] != "" || int(one["bytes"].(float64)) != 0 || int(one["lines"].(float64)) != 0 || one["next_offset"] != nil {
		t.Errorf("empty mail: %d %v", code, one)
	}
	if code, _, _ := get("/api/v1/threads/" + th.ID + "/mail/notanumber"); code != 400 {
		t.Errorf("bad mail id: %d, want 400", code)
	}
}

// The mail routes mask the project's secret values as events do: a read, a page of it (paged
// over the masked text, so a page never holds part of a secret), the run line and an
// attachment's name; the list's offset is bounded.
func TestThreadMailMasksSecrets(t *testing.T) {
	e, h := newTestAPIEngine(t)
	p := &store.Project{Name: "p"}
	_ = e.Store().CreateProject(p)
	parent := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.Store().CreateThread(parent)
	sender := &store.Thread{ProjectID: p.ID, ParentID: parent.ID, Kind: "sub"}
	_ = e.Store().CreateThread(sender)
	const secret = "sk-live-mail-0123456789abcdef"
	if err := e.Store().PutSecret(p.ID, "STRIPE_KEY", secret, "chat"); err != nil {
		t.Fatal(err)
	}
	body := "env output:\nSTRIPE_KEY=" + secret + "\n" + strings.Repeat("filler line\n", 100) + "again " + secret
	m := &store.Mail{ThreadID: parent.ID, FromThread: sender.ID, Kind: "report", Body: body, RunLine: "ran: curl -H 'Authorization: " + secret + "'"}
	if err := e.Store().PutMail(m); err != nil {
		t.Fatal(err)
	}
	get := func(path string) (int, string, map[string]any) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var one map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &one)
		return rec.Code, rec.Body.String(), one
	}
	base := "/api/v1/threads/" + parent.ID + "/mail/" + strconv.FormatInt(m.ID, 10)
	code, raw, one := get(base)
	if code != 200 || strings.Contains(raw, secret) || !strings.Contains(one["body"].(string), "STRIPE_KEY=") {
		t.Fatalf("read: %d %s", code, raw)
	}
	if int(one["bytes"].(float64)) != len(one["body"].(string)) {
		t.Errorf("bytes %v is not the masked body's %d", one["bytes"], len(one["body"].(string)))
	}
	if strings.Contains(one["run_line"].(string), secret) {
		t.Errorf("run line unmasked: %q", one["run_line"])
	}
	// pages over the masked text: put back together, they are the masked body, and none holds part of the secret
	var all strings.Builder
	for off := 0; ; {
		code, raw, page := get(base + "?offset=" + strconv.Itoa(off) + "&limit=13")
		if code != 200 || strings.Contains(raw, secret[:12]) {
			t.Fatalf("page at %d: %d %s", off, code, raw)
		}
		all.WriteString(page["body"].(string))
		next, ok := page["next_offset"].(float64)
		if !ok {
			break
		}
		off = int(next)
	}
	if all.String() != one["body"].(string) {
		t.Errorf("pages don't make up the masked body")
	}
	if code, _, _ := get("/api/v1/threads/" + parent.ID + "/mail?offset=100001"); code != 400 {
		t.Errorf("offset past the bound: %d, want 400", code)
	}
}
