package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The feed's page, its two counts and its cursor; a change made by a client (read, pinned,
// dismissed) goes out live as an ephemeral feed event, and read-all too.
func TestFeedPagesAndLiveChanges(t *testing.T) {
	e, st, h := newStreamTestAPI(t)
	post := func(project, title string) *store.FeedItem {
		t.Helper()
		it := &store.FeedItem{ProjectID: project, ThreadID: "t1", Source: "Digest", Kind: "note", Title: title}
		if _, err := st.PostFeedItem(it, 200); err != nil {
			t.Fatal(err)
		}
		return it
	}
	a := post("p1", "first")
	b := post("p1", "second")
	post("p2", "another project's")

	var page struct {
		Items      []store.FeedItem `json:"items"`
		Next       string           `json:"next"`
		Unread     int              `json:"unread"`
		OpenAlerts int              `json:"open_alerts"`
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/feed?project=p1", nil))
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
		t.Fatalf("GET /feed: %d %s", rec.Code, rec.Body.String())
	}
	if len(page.Items) != 2 || page.Unread != 2 || page.OpenAlerts != 0 {
		t.Fatalf("page = %+v, want two unread items of p1", page)
	}
	if page.Items[0].ID != b.ID {
		t.Errorf("order: newest first, got %s first", page.Items[0].ID)
	}

	// the stream, from now on
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/stream?project=p1", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	var events []store.Event
	for sc.Scan() {
		line := sc.Text()
		if line == "event: ready" { // (the replay is behind us)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("PATCH", "/api/v1/feed/"+a.ID, strings.NewReader(`{"pinned":true,"dismissed":true}`)))
			if rec.Code != 200 {
				t.Fatalf("PATCH: %d %s", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/feed/read-all", strings.NewReader(`{"project":"p1"}`)))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"changed":1`) {
				t.Fatalf("read-all: %d %s", rec.Code, rec.Body.String())
			}
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev store.Event
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil || ev.Type != "feed" {
			continue
		}
		events = append(events, ev)
		if len(events) == 2 {
			break
		}
	}
	if len(events) != 2 {
		t.Fatalf("got %d feed events, want 2", len(events))
	}
	var patched struct {
		Item *store.FeedItem `json:"item"`
	}
	_ = json.Unmarshal(events[0].Payload, &patched)
	if patched.Item == nil || patched.Item.ID != a.ID || !patched.Item.Pinned || !patched.Item.Dismissed || !events[0].Ephemeral {
		t.Errorf("first event = %s, want the dismissed, pinned item", events[0].Payload)
	}
	if !strings.Contains(string(events[1].Payload), `"read_all":true`) || !events[1].Ephemeral {
		t.Errorf("second event = %s, want read_all", events[1].Payload)
	}

	// a dismissed item is out of the page; the other one is read now
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/feed?project=p1", nil))
	page.Items, page.Unread = nil, -1
	if json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].ID != b.ID || page.Unread != 0 {
		t.Fatalf("after: %+v, want only the read item", page)
	}

	// one kind only, and unread only
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/feed?project=p1&kinds=alert&unread=1", nil))
	page.Items = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page.Items) != 0 {
		t.Errorf("kinds/unread filter: %+v", page.Items)
	}

	// nothing to change is a refusal, not a silent no-op
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("PATCH", "/api/v1/feed/"+b.ID, strings.NewReader(`{}`)))
	if rec.Code != 400 {
		t.Errorf("empty PATCH: %d, want 400", rec.Code)
	}
	_ = e
}
