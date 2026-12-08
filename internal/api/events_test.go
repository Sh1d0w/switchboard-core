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
