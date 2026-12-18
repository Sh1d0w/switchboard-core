package api

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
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
