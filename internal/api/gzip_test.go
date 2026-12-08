package api

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// JSON answers are compressed for clients that accept gzip; others get them as they are,
// and the event stream is never compressed (it must arrive as it's written).
func TestGzipJSON(t *testing.T) {
	h := newTestAPI(t)
	get := func(path, enc string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if enc != "" {
			req.Header.Set("Accept-Encoding", enc)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := get("/api/v1/projects", "gzip, deflate")
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip: %d %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	var list []any
	if err := json.NewDecoder(zr).Decode(&list); err != nil {
		t.Fatalf("compressed JSON: %v", err)
	}
	for _, enc := range []string{"", "deflate", "gzip;q=0", "gzip; q=0.0", "br, gzip;q=0.000"} {
		if rec := get("/api/v1/projects", enc); rec.Header().Get("Content-Encoding") != "" || !strings.HasPrefix(rec.Body.String(), "[") {
			t.Errorf("%q: compressed (%q)", enc, rec.Header().Get("Content-Encoding"))
		}
	}
	// the stream: plain, even though gzip is accepted
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Encoding") != "" || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %q %q", res.Header.Get("Content-Encoding"), res.Header.Get("Content-Type"))
	}
	buf := make([]byte, 1)
	if _, err := io.ReadAtLeast(res.Body, buf, 1); err != nil {
		t.Fatalf("stream didn't flush: %v", err)
	}
}

// lean=1 drops tool output and reasoning text from a chat's history, and nothing else.
func TestLeanEvents(t *testing.T) {
	evs := []store.Event{
		{ID: 1, Type: "tool_call", Payload: json.RawMessage(`{"id":"c1","title":"ls","input":"{}","output":"lots"}`)},
		{ID: 2, Type: "reasoning", Payload: json.RawMessage(`{"message_id":"m1","text":"long thoughts"}`)},
		{ID: 3, Type: "assistant_text", Payload: json.RawMessage(`{"text":"the answer"}`)},
	}
	leanEvents(evs)
	var tool, why, said map[string]any
	_ = json.Unmarshal(evs[0].Payload, &tool)
	_ = json.Unmarshal(evs[1].Payload, &why)
	_ = json.Unmarshal(evs[2].Payload, &said)
	if _, ok := tool["output"]; ok || tool["title"] != "ls" || tool["input"] != "{}" || tool["id"] != "c1" {
		t.Errorf("tool call: %v", tool)
	}
	if _, ok := why["text"]; ok || why["message_id"] != "m1" {
		t.Errorf("reasoning: %v", why)
	}
	if said["text"] != "the answer" {
		t.Errorf("assistant text: %v", said)
	}
}
