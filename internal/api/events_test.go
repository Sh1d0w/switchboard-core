package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat's history read from its end (?last=, then &before= the oldest id read), lean when
// asked; ?since= still reads it from its start.
func TestThreadEventsFromTheEnd(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	h := New(e, "https://box.example.ts.net", nil)
	var ids []int64
	for i := 0; i < 7; i++ {
		ev := &store.Event{ProjectID: "p", ThreadID: "t1", Type: "tool_call", Payload: json.RawMessage(`{"id":"c","output":"long"}`)}
		if err := st.AppendEvent(ev); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ev.ID)
	}
	get := func(q string) []map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/t1/events"+q, nil))
		var out []map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
		return out
	}
	idsOf := func(evs []map[string]any) []int64 {
		var out []int64
		for _, ev := range evs {
			out = append(out, int64(ev["id"].(float64)))
		}
		return out
	}
	same := func(a, b []int64) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

	tail := get("?last=3&lean=1")
	if got := idsOf(tail); !same(got, ids[4:]) {
		t.Fatalf("newest 3: %v, want %v", got, ids[4:])
	}
	if p := tail[0]["payload"].(map[string]any); p["output"] != nil || p["id"] != "c" {
		t.Errorf("not lean: %v", p)
	}
	if got := idsOf(get("?last=3&before=" + strconv.FormatInt(ids[4], 10))); !same(got, ids[1:4]) {
		t.Errorf("3 before: %v, want %v", got, ids[1:4])
	}
	if got := idsOf(get("?last=3&before=" + strconv.FormatInt(ids[0], 10))); len(got) != 0 {
		t.Errorf("before the first: %v", got)
	}
	if got := get("?since=" + strconv.FormatInt(ids[4], 10)); !same(idsOf(got), ids[5:]) || got[0]["payload"].(map[string]any)["output"] != "long" {
		t.Errorf("since: %v", got)
	}
}

// oldLean is how lean=1 was made in Go before SQLite made it (the oracle).
func oldLean(typ string, payload json.RawMessage) json.RawMessage {
	drop := map[string]string{"tool_call": "output", "reasoning": "text"}[typ]
	var p map[string]json.RawMessage
	if drop == "" || json.Unmarshal(payload, &p) != nil {
		return payload
	}
	if _, ok := p[drop]; !ok {
		return payload
	}
	delete(p, drop)
	b, _ := json.Marshal(p)
	return b
}

// lean=1 drops tool output and reasoning text and nothing else, as it did; a history longer
// than a page is sent whole, in order, as one JSON array.
func TestThreadEventsLeanAndPaged(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	h := New(e, "https://box.example.ts.net", nil)
	payloads := []struct{ typ, p string }{
		{"tool_call", `{"id":"c1","title":"ls <a> & b","input":"{}","output":"lots","n":1.50,"u":"\u00e9\u2028"}`},
		{"tool_call", `{"id":"c2","title":"no output"}`},
		{"tool_call", `["an","array"]`},
		{"reasoning", `{"message_id":"m1","text":"long thoughts","nested":{"text":"stays"}}`},
		{"assistant_text", `{"text":"the answer"}`},
		{"user_message", `{"text":"hi","attachments":[]}`},
	}
	var want []store.Event
	for i := 0; i < 1200; i++ { // (more than two pages)
		pl := payloads[i%len(payloads)]
		ev := &store.Event{ProjectID: "p", ThreadID: "t1", Type: pl.typ, Payload: json.RawMessage(pl.p)}
		if err := st.AppendEvent(ev); err != nil {
			t.Fatal(err)
		}
		want = append(want, *ev)
	}
	_ = st.AppendEvent(&store.Event{ProjectID: "p", ThreadID: "t2", Type: "tool_call", Payload: json.RawMessage(`{}`)}) // another chat's
	get := func(q string) []store.Event {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/t1/events"+q, nil))
		var out []store.Event
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %.200s", q, rec.Code, rec.Body.String())
		}
		return out
	}
	check := func(q string, got, want []store.Event, lean bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d events, want %d", q, len(got), len(want))
		}
		for i := range want {
			w := want[i].Payload
			if lean {
				w = oldLean(want[i].Type, w)
			}
			var a, b any
			errA, errB := json.Unmarshal(got[i].Payload, &a), json.Unmarshal(w, &b)
			if got[i].ID != want[i].ID || got[i].Type != want[i].Type || (errB == nil && (errA != nil || fmt.Sprint(a) != fmt.Sprint(b))) {
				t.Fatalf("%s: event %d: %d %s %s, want %d %s %s", q, i, got[i].ID, got[i].Type, got[i].Payload, want[i].ID, want[i].Type, w)
			}
		}
	}
	check("?since=0&lean=1", get("?since=0&lean=1"), want, true)
	check("?since=0", get("?since=0"), want, false)
	from := strconv.FormatInt(want[99].ID, 10)
	check("?since="+from, get("?since="+from), want[100:], false)
	before := strconv.FormatInt(want[1100].ID, 10)
	check("?last=700&before=", get("?last=700&lean=1&before="+before), want[400:1100], true)
	if got := get("?last=5&before=" + strconv.FormatInt(want[0].ID, 10)); len(got) != 0 {
		t.Fatalf("before the first: %d events", len(got))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/threads/none/events", nil))
	if rec.Body.String() != "[]\n" {
		t.Fatalf("no events: %q", rec.Body.String())
	}
}

// A project's chat list counts each chat's waiting mail (one PendingMailCounts read) as
// PendingMail does for the chat alone.
func TestThreadListPending(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	h := New(e, "https://box.example.ts.net", nil)
	p := &store.Project{Name: "p"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{}
	for i, n := range []int{0, 1, 3} {
		th := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: strconv.Itoa(i), Status: "idle"}
		if err := st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < n; j++ {
			if err := st.PutMail(&store.Mail{ThreadID: th.ID, Kind: "user", Body: "hi"}); err != nil {
				t.Fatal(err)
			}
		}
		_ = st.PutMail(&store.Mail{ThreadID: th.ID, Kind: store.NoteMail, Body: "a note doesn't count"})
		got, _ := st.PendingMail(th.ID)
		if got != n {
			t.Fatalf("PendingMail %d, want %d", got, n)
		}
		want[th.ID] = n
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/"+p.ID+"/threads", nil))
	var out []struct {
		ID      string `json:"id"`
		Pending int    `json:"pending"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(out) != len(want) {
		t.Fatalf("listed %d chats, want %d", len(out), len(want))
	}
	for _, c := range out {
		if c.Pending != want[c.ID] {
			t.Errorf("chat %s: pending %d, want %d", c.ID, c.Pending, want[c.ID])
		}
	}
}
