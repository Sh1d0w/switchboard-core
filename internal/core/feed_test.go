package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// postTool is a runner's tool call: POST /tool on the chat's control handler, with its answer
// as the tool's text and whether it was an error.
func postTool(t *testing.T, h http.Handler, body string) (string, bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/tool", strings.NewReader(body)))
	var out struct {
		Text  string `json:"text"`
		Error bool   `json:"is_error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("tool answer %q: %v", rec.Body.String(), err)
	}
	return strings.TrimPrefix(out.Text, "Error: "), out.Error
}

// A chat posts items with feed_post: the project and the source come from its record, the
// key replaces, a mistake is refused with what to do, and the change reaches the stream as an
// ephemeral feed event. Everything goes over the chat's control handler, as its runner calls
// a tool.
func TestFeedPostOverTheRunnerHandler(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "Storefront"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	digest := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Title: "Morning repo digest"}
	if err := e.st.CreateThread(digest); err != nil {
		t.Fatal(err)
	}
	other := &store.Thread{ProjectID: p.ID, Kind: "sub", Title: "Promo watch"}
	if err := e.st.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	sub := e.Hub().SubscribeWire(p.ID)
	ctl := e.ctlHandler(&threadRT{id: digest.ID, ch: make(chan struct{})})

	out, isErr := postTool(t, ctl, `{"name":"feed_post","args":{"kind":"digest","title":"Weekend digest","body":"a","key":"digest/p1"}}`)
	if isErr {
		t.Fatalf("post: %s", out)
	}
	items, _, err := e.st.ListFeed(store.FeedFilter{Project: p.ID})
	if err != nil || len(items) != 1 {
		t.Fatalf("feed: %v %+v", err, items)
	}
	it := items[0]
	if it.Source != "Morning repo digest" || it.ProjectID != p.ID || it.ThreadID != digest.ID || it.Read {
		t.Errorf("item = %+v, want this chat as its source, unread", it)
	}
	if ev := <-sub.C; ev.Type != "feed" || ev.ProjectID != p.ID || !ev.Ephemeral {
		t.Errorf("event = %+v, want an ephemeral feed event for the project", ev)
	}

	// the same key replaces it and marks it unread again; the same content writes nothing
	yes := true
	if _, err := e.st.PatchFeed(it.ID, &yes, nil, nil); err != nil {
		t.Fatal(err)
	}
	if out, isErr := postTool(t, ctl, `{"name":"feed_post","args":{"kind":"digest","title":"Weekend digest · newer","body":"b","key":"digest/p1"}}`); isErr {
		t.Fatalf("replace: %s", out)
	}
	if out, isErr := postTool(t, ctl, `{"name":"feed_post","args":{"kind":"digest","title":"Weekend digest · newer","body":"b","key":"digest/p1"}}`); isErr || !strings.HasPrefix(out, "Unchanged") {
		t.Fatalf("same content again: %q (error %v)", out, isErr)
	}
	got, err := e.st.FeedItemByID(it.ID)
	if err != nil || got.Title != "Weekend digest · newer" || got.Read {
		t.Fatalf("replaced item = %+v (%v)", got, err)
	}

	// an item is dismissed only by the chat that posted it; the other chat is refused
	if out, isErr := postTool(t, e.ctlHandler(&threadRT{id: other.ID, ch: make(chan struct{})}), `{"name":"feed_dismiss","args":{"key":"digest/p1"}}`); !isErr || !strings.Contains(out, "didn't post") {
		t.Errorf("another chat dismissed it: %q (error %v)", out, isErr)
	}
	if out, isErr := postTool(t, ctl, `{"name":"feed_dismiss","args":{"key":"digest/p1"}}`); isErr {
		t.Fatalf("dismiss: %s", out)
	}
	if items, _, _ := e.st.ListFeed(store.FeedFilter{Project: p.ID}); len(items) != 0 {
		t.Errorf("a dismissed item is still listed: %+v", items)
	}

	// the mistakes an agent will make, each with what to do
	for _, bad := range []string{
		`{"kind":"story","title":"x"}`,
		`{"kind":"note"}`,
		`{"kind":"note","title":"` + strings.Repeat("x", 121) + `"}`,
		`{"kind":"note","title":"a\nb"}`,
		`{"kind":"note","title":"x","severity":"urgent"}`,
		`{"kind":"note","title":"x","body":"` + strings.Repeat("x", 8<<10+1) + `"}`,
		`{"kind":"note","title":"x","key":"UPPER"}`,
		`{"kind":"note","title":"x","labels":["a","b","c","d","e","f","g"]}`,
		`{"kind":"note","title":"x","due":"tomorrow"}`,
		`{"kind":"reminder","title":"x","due":"2026-12-14 17:00","tz":"Mars/Olympus"}`,
		`{"kind":"note","title":"x","artifact":"report"}`,
		`{"kind":"note","title":"x","url":"file:///etc/passwd"}`,
	} {
		if out, isErr := postTool(t, ctl, `{"name":"feed_post","args":`+bad+`}`); !isErr {
			t.Errorf("accepted %s: %s", bad, out)
		}
	}

	// a reminder's due time is stored in its zone
	args := `{"kind":"reminder","title":"Send the campaign","due":"2026-12-14 17:00","tz":"Europe/Berlin"}`
	if out, isErr := postTool(t, ctl, `{"name":"feed_post","args":`+args+`}`); isErr {
		t.Fatalf("reminder: %s", out)
	}
	items, _, _ = e.st.ListFeed(store.FeedFilter{Project: p.ID})
	if len(items) != 1 || items[0].Due == 0 || items[0].TZ != "Europe/Berlin" {
		t.Errorf("reminder = %+v, want a due time", items)
	}
}

// An automation's runs are threads of their own: the next run may dismiss what an earlier one
// left (by key), and a chat of another automation or of none may not.
func TestFeedDismissByTheSameAutomation(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	a := &store.Automation{ID: "au_deploy", ProjectID: p.ID, Name: "Deploy watch"}
	if err := e.st.CreateAutomation(a); err != nil {
		t.Fatal(err)
	}
	run1 := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Title: "Deploy watch", Automation: a.ID}
	run2 := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Title: "Deploy watch", Automation: a.ID}
	other := &store.Thread{ProjectID: p.ID, Kind: "sub", Title: "Promo watch"}
	for _, th := range []*store.Thread{run1, run2, other} {
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	if out, isErr := postTool(t, e.ctlHandler(&threadRT{id: run1.ID, ch: make(chan struct{})}),
		`{"name":"feed_post","args":{"kind":"alert","title":"deploy/staging is down","body":"x","key":"deploy/staging"}}`); isErr {
		t.Fatalf("post: %s", out)
	}
	if out, isErr := postTool(t, e.ctlHandler(&threadRT{id: other.ID, ch: make(chan struct{})}),
		`{"name":"feed_dismiss","args":{"key":"deploy/staging"}}`); !isErr {
		t.Fatalf("another chat dismissed it: %s", out)
	}
	if out, isErr := postTool(t, e.ctlHandler(&threadRT{id: run2.ID, ch: make(chan struct{})}),
		`{"name":"feed_dismiss","args":{"key":"deploy/staging"}}`); isErr {
		t.Fatalf("the next run of the same automation was refused: %s", out)
	}
}

// A consult agent gets no feed tools: the feed is the project's, worn by its chats.
func TestFeedToolsNotForConsultAgents(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	c := &store.Thread{ProjectID: p.ID, Kind: "sub", Consult: "ended"}
	if err := e.st.CreateThread(c); err != nil {
		t.Fatal(err)
	}
	for _, d := range e.toolsFor(c) {
		if d.Name == "feed_post" || d.Name == "feed_dismiss" {
			t.Errorf("a consult agent has %s", d.Name)
		}
	}
}
