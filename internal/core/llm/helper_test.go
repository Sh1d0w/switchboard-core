package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// testKey is the API key the tests send: it must never appear in an error.
const testKey = "sk-test-0123456789abcdefSECRET"

// answer is what the fake provider answers one request with.
type answer struct {
	status int
	header map[string]string
	body   string
}

// streamed is a 200 with server-sent events.
func streamed(body string) answer {
	return answer{status: 200, header: map[string]string{"Content-Type": "text/event-stream"}, body: body}
}

// sse makes server-sent events of data lines ("event: name\ndata: …" pairs and ": comments"
// pass as written).
func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		if !strings.HasPrefix(e, "event:") && !strings.HasPrefix(e, ":") {
			e = "data: " + e
		}
		b.WriteString(e + "\n\n")
	}
	return b.String()
}

// seen is a request the fake provider got.
type seen struct {
	method, path string
	header       http.Header
	body         []byte
}

// fake is a provider that answers requests in order (the last answer repeats) and keeps
// what it got.
type fake struct {
	*httptest.Server
	mu      sync.Mutex
	answers []answer
	got     []seen
}

func newFake(t *testing.T, answers ...answer) *fake {
	t.Helper()
	f := &fake{answers: answers}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.got = append(f.got, seen{r.Method, r.URL.RequestURI(), r.Header.Clone(), b})
		a := f.answers[min(len(f.got), len(f.answers))-1]
		f.mu.Unlock()
		for k, v := range a.header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.body)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.got...)
}

// only is the one request the fake got.
func (f *fake) only(t *testing.T) seen {
	t.Helper()
	got := f.requests()
	if len(got) != 1 {
		t.Fatalf("%d requests, want 1", len(got))
	}
	return got[0]
}

// result is a whole turn as the stream told it.
type result struct {
	events []Event
	msg    Message
	usage  Usage // the stream's own count, as far as it came
	err    error
}

// texts are the stream's text and reasoning, each joined.
func (r result) texts() (text, reasoning string) {
	var t, rs strings.Builder
	for _, e := range r.events {
		switch e.Kind {
		case EventText:
			t.WriteString(e.Text)
		case EventReasoning:
			rs.WriteString(e.Text)
		}
	}
	return t.String(), rs.String()
}

func (r result) calls() []ToolCall {
	var out []ToolCall
	for _, e := range r.events {
		if e.Kind == EventToolCall {
			out = append(out, e.Call)
		}
	}
	return out
}

// tail is the usage and the stop the stream ended with (the usage zero when it told none).
func (r result) tail(t *testing.T) (Usage, StopReason) {
	t.Helper()
	n := len(r.events)
	if r.err != nil || n == 0 || r.events[n-1].Kind != EventStop {
		t.Fatalf("the stream didn't end with a stop: %v, %+v", r.err, r.events)
	}
	var u Usage
	if n > 1 && r.events[n-2].Kind == EventUsage {
		u = r.events[n-2].Usage
	}
	return u, r.events[n-1].Stop
}

// turn runs a turn to its end.
func turn(t *testing.T, r Request) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := Turn(ctx, r)
	if err != nil {
		return result{err: err}
	}
	defer s.Close()
	var out result
	for s.Next() {
		out.events = append(out.events, s.Event())
	}
	out.err, out.msg, out.usage = s.Err(), s.Message(), s.Usage()
	return out
}

// sameJSON fails the test when got isn't the JSON want says (compared as values).
func sameJSON(t *testing.T, what string, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: not JSON (%v): %s", what, err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: the test's JSON: %v", what, err)
	}
	if !reflect.DeepEqual(g, w) {
		gb, _ := json.Marshal(g)
		wb, _ := json.Marshal(w)
		t.Errorf("%s:\n got %s\nwant %s", what, gb, wb)
	}
}

// noPause makes the retry's waits instant, noting each.
func noPause(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	var mu sync.Mutex
	was := pause
	pause = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return ctx.Err()
	}
	t.Cleanup(func() { pause = was })
	return &waits
}

// tools are the tools the round-trip tests offer.
var testTools = []Tool{
	{Name: "read_file", Description: "Read a file", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`)},
	{Name: "health_check", Description: "The server's health"},
}

// history is a conversation with every kind of message: the user, the model's text, its
// calls (one malformed) and its reasoning from this kind and another, the tools' results
// (one failed), and the user again.
func history(kind string, reasoning ...Reasoning) []Message {
	return []Message{
		{Role: RoleUser, Text: "What is in main.go?"},
		{Role: RoleAssistant, Text: "Let me look.", Reasoning: append(reasoning, Reasoning{Kind: "other-kind", Text: "not sent"}), Calls: []ToolCall{
			{ID: "call_1", Name: "read_file", Args: `{"path":"main.go"}`, Signature: "sig-" + kind},
			{ID: "call_2", Name: "read_file", Args: `{"path":`, Malformed: "its arguments aren't a JSON object"},
		}},
		{Role: RoleTool, CallID: "call_1", Text: "package main"},
		{Role: RoleTool, CallID: "call_2", Text: "bad arguments", IsError: true},
		{Role: RoleUser, Text: "Thanks"},
	}
}
