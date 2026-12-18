package llm

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

var okStream = sse(`{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`)

func ask(p Provider) Request {
	return Request{Provider: p, Model: "m", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8}
}

// A refusal is an *HTTPError with the vendor's message, whatever shape its body has:
// clipped, on one line, the key masked, and not retried.
func TestVendorErrors(t *testing.T) {
	waits := noPause(t)
	long := strings.Repeat("too large ", 100)
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"OpenAI", 401, `{"error":{"message":"Incorrect API key provided: ` + testKey + `. You can find your API key at https://platform.openai.com/account/api-keys.","type":"invalid_request_error","param":null,"code":"invalid_api_key"}}`,
			"Incorrect API key provided: [key]. You can find your API key at https://platform.openai.com/account/api-keys."},
		{"Anthropic", 400, `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: Field required"},"request_id":"req_011CS"}`,
			"max_tokens: Field required"},
		{"Google", 400, `[{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}]`,
			"API key not valid. Please pass a valid API key."},
		{"FastAPI", 422, `{"detail":"model 'm' not found"}`, "model 'm' not found"},
		{"a plain text body", 404, "404 page not found\n", "404 page not found"},
		{"an empty body", 403, "", "Forbidden"},
		{"a long body", 413, long, strings.TrimSpace(long)[:300] + "…"},
	} {
		f := newFake(t, answer{status: c.status, body: c.body})
		r := turn(t, ask(compat(f)))
		var he *HTTPError
		if !errors.As(r.err, &he) || he.Status != c.status || he.Message != c.want {
			t.Errorf("%s: %v", c.name, r.err)
			continue
		}
		if strings.Contains(r.err.Error(), testKey) {
			t.Errorf("%s: the key in %q", c.name, r.err)
		}
		if n := len(f.requests()); n != 1 {
			t.Errorf("%s: %d requests, want 1 (a refusal isn't retried)", c.name, n)
		}
	}
	if len(*waits) != 0 {
		t.Errorf("waited %v", *waits)
	}
}

// One retry, before anything was streamed: on 429 and 5xx (after Retry-After, at most 10 s),
// and on no connection; never on another refusal, nor twice.
func TestRetry(t *testing.T) {
	for _, c := range []struct {
		name     string
		answers  []answer
		requests int
		waits    []time.Duration
		status   int // the error's (0: the turn works)
	}{
		{"503, then it works", []answer{{status: 503, body: "busy"}, streamed(okStream)}, 2, []time.Duration{time.Second}, 0},
		{"429 with Retry-After", []answer{{status: 429, header: map[string]string{"Retry-After": "3"}}, streamed(okStream)}, 2, []time.Duration{3 * time.Second}, 0},
		{"Retry-After past the cap", []answer{{status: 429, header: map[string]string{"Retry-After": "120"}}, streamed(okStream)}, 2, []time.Duration{10 * time.Second}, 0},
		{"Anthropic's 529", []answer{{status: 529, body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}, streamed(okStream)}, 2, []time.Duration{time.Second}, 0},
		{"500 twice", []answer{{status: 500, body: "boom"}}, 2, []time.Duration{time.Second}, 500},
		{"400", []answer{{status: 400, body: "bad"}}, 1, nil, 400},
	} {
		waits := noPause(t)
		f := newFake(t, c.answers...)
		r := turn(t, ask(compat(f)))
		var he *HTTPError
		switch {
		case c.status == 0 && r.err != nil:
			t.Errorf("%s: %v", c.name, r.err)
		case c.status != 0 && (!errors.As(r.err, &he) || he.Status != c.status):
			t.Errorf("%s: error %v, want HTTP %d", c.name, r.err, c.status)
		}
		if n := len(f.requests()); n != c.requests {
			t.Errorf("%s: %d requests, want %d", c.name, n, c.requests)
		}
		if !reflect.DeepEqual(*waits, c.waits) {
			t.Errorf("%s: waited %v, want %v", c.name, *waits, c.waits)
		}
	}
}

// No connection: one retry, then the error, without the key (here in the URL's path).
func TestRetryNoConnection(t *testing.T) {
	waits := noPause(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	r := turn(t, ask(Provider{Kind: KindCompatible, BaseURL: "http://" + addr + "/" + testKey + "/v1", APIKey: testKey}))
	if r.err == nil || strings.Contains(r.err.Error(), testKey) || !strings.Contains(r.err.Error(), "[key]") {
		t.Fatalf("error %v", r.err)
	}
	if len(*waits) != 1 {
		t.Errorf("waited %v, want one retry", *waits)
	}
}

// Once the answer has begun, nothing is sent again: a stream cut short is an error.
func TestNoRetryOnceStreamed(t *testing.T) {
	waits := noPause(t)
	f := newFake(t, streamed(sse(`{"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`)))
	r := turn(t, ask(compat(f)))
	if !errors.Is(r.err, errEarlyEnd) || len(f.requests()) != 1 || len(*waits) != 0 {
		t.Errorf("error %v, %d requests, waits %v", r.err, len(f.requests()), *waits)
	}
}

// A redirect isn't followed (the next host would get the key): it's an error, and the other
// host never hears of the request.
func TestRedirectRefused(t *testing.T) {
	other := newFake(t, streamed(okStream))
	f := newFake(t, answer{status: 307, header: map[string]string{"Location": other.URL + "/v1/chat/completions"}})
	r := turn(t, ask(compat(f)))
	var he *HTTPError
	if !errors.As(r.err, &he) || he.Status != 307 || !strings.Contains(he.Message, "redirect") {
		t.Fatalf("error %v", r.err)
	}
	if len(other.requests()) != 0 {
		t.Error("the redirect was followed")
	}
}

// An event past the limit, or a stream past its own, ends the turn with an error.
func TestStreamLimits(t *testing.T) {
	was, wasStream := maxEvent, maxStream
	t.Cleanup(func() { maxEvent, maxStream = was, wasStream })
	maxEvent, maxStream = 1024, 64<<10

	big := `{"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("x", 2000) + `"},"finish_reason":null}]}`
	f := newFake(t, streamed(sse(`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}]}`, big, `[DONE]`)))
	r := turn(t, ask(compat(f)))
	if r.err == nil || !strings.Contains(r.err.Error(), "an event over 1024 bytes") {
		t.Errorf("a big event: %v", r.err)
	}

	small := `{"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("y", 500) + `"},"finish_reason":null}]}`
	many := make([]string, 200) // 200 events of about 560 bytes: about 110 KB
	for i := range many {
		many[i] = small
	}
	f = newFake(t, streamed(sse(append(many, `[DONE]`)...)))
	r = turn(t, ask(compat(f)))
	if r.err == nil || !strings.Contains(r.err.Error(), "went over 65536 bytes") {
		t.Errorf("a long stream: %v", r.err)
	}
}

// Cancelling the turn's context ends the stream at once, and lets go of the connection: the
// server sees its client gone.
func TestCancelMidStream(t *testing.T) {
	gone := make(chan struct{})
	release := make(chan struct{})
	var srv *httptest.Server
	defer func() { // (the handler let go first: Close waits for it)
		close(release)
		srv.Close()
	}()
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse(`{"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(gone)
		case <-release:
		}
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := Turn(ctx, ask(Provider{Kind: KindCompatible, BaseURL: srv.URL + "/v1"}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.Next() || s.Event().Text != "Hel" {
		t.Fatalf("first event %+v, %v", s.Event(), s.Err())
	}
	done := make(chan bool)
	go func() { done <- s.Next() }()
	time.Sleep(50 * time.Millisecond) // (Next is waiting on the server)
	cancel()
	select {
	case more := <-done:
		if more || !errors.Is(s.Err(), context.Canceled) {
			t.Errorf("Next %v, error %v", more, s.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream didn't end when its context was cancelled")
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was kept")
	}
}

// What a turn can't be sent with is refused before anything is sent.
func TestTurnChecks(t *testing.T) {
	f := newFake(t, streamed(okStream))
	for _, r := range []Request{
		{Provider: compat(f), Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8},
		{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "x"}}},
		{Provider: compat(f), Model: "m", MaxTokens: 8, Tools: []Tool{{Description: "no name"}}},
		{Provider: compat(f), Model: "m", MaxTokens: 8, Tools: []Tool{{Name: "t", Schema: []byte(`[1]`)}}},
	} {
		if _, err := Turn(context.Background(), r); err == nil {
			t.Errorf("%+v was sent", r)
		}
	}
	if len(f.requests()) != 0 {
		t.Error("a request was sent")
	}
}
