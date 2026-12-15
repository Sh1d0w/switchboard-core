package llm

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func google(f *fake) Provider {
	return Provider{Kind: KindGoogle, BaseURL: f.URL + "/v1beta", APIKey: testKey}
}

// Gemini's stream: a thought, text in pieces, the usage growing chunk by chunk (thoughts
// counted in the output).
func TestGoogleText(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"candidates": [{"content": {"parts": [{"text": "**Greeting** The user says hi.","thought": true}],"role": "model"},"index": 0}],"usageMetadata": {"promptTokenCount": 9,"totalTokenCount": 57,"thoughtsTokenCount": 48},"modelVersion": "gemini-3-pro","responseId": "7a2a8862"}`,
		`{"candidates": [{"content": {"parts": [{"text": "Hel"}],"role": "model"},"index": 0}],"usageMetadata": {"promptTokenCount": 9,"candidatesTokenCount": 1,"totalTokenCount": 58,"thoughtsTokenCount": 48},"modelVersion": "gemini-3-pro","responseId": "7a2a8862"}`,
		`{"candidates": [{"content": {"parts": [{"text": "lo!"}],"role": "model"},"finishReason": "STOP","index": 0}],"usageMetadata": {"promptTokenCount": 9,"candidatesTokenCount": 3,"totalTokenCount": 60,"cachedContentTokenCount": 4,"promptTokensDetails": [{"modality": "TEXT","tokenCount": 9}],"thoughtsTokenCount": 48},"modelVersion": "gemini-3-pro","responseId": "7a2a8862"}`)))
	r := turn(t, Request{Provider: google(f), Model: "gemini-3-pro", Messages: []Message{{Role: RoleUser, Text: "Hi"}}, MaxTokens: 256})
	if text, reasoning := r.texts(); text != "Hello!" || reasoning != "**Greeting** The user says hi." {
		t.Errorf("text %q, reasoning %q", text, reasoning)
	}
	if u, stop := r.tail(t); stop != StopEnd || u != (Usage{Input: 9, Cached: 4, Output: 51, Reasoning: 48}) {
		t.Errorf("stop %s, usage %+v", stop, u)
	}
	req := f.only(t)
	if req.path != "/v1beta/models/gemini-3-pro:streamGenerateContent?alt=sse" || req.header.Get("X-Goog-Api-Key") != testKey ||
		req.header.Get("Authorization") != "" {
		t.Errorf("%s %v", req.path, req.header)
	}
}

// Parallel calls arrive whole, the first with its thought signature; Gemini gives them no
// ids, so they get the client's own: random ones, which never repeat from turn to turn (a
// conversation's ids must differ when it goes on with another kind).
func TestGoogleToolCalls(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"candidates": [{"content": {"parts": [{"functionCall": {"name": "read_file","args": {"path": "main.go"}},"thoughtSignature": "CiQBjz1rX3b0"},{"functionCall": {"name": "health_check","args": {}}}],"role": "model"},"finishReason": "STOP","index": 0}],"usageMetadata": {"promptTokenCount": 300,"candidatesTokenCount": 20,"totalTokenCount": 320},"modelVersion": "gemini-3-pro"}`)))
	r := turn(t, Request{Provider: google(f), Model: "gemini-3-pro", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 256})
	got := r.calls()
	if len(got) != 2 || !strings.HasPrefix(got[0].ID, "call_") || len(got[0].ID) != 21 || got[0].ID == got[1].ID {
		t.Fatalf("calls %+v", got)
	}
	if !reflect.DeepEqual(r.msg.Calls, got) {
		t.Errorf("message calls %+v", r.msg.Calls)
	}
	ids := map[string]bool{got[0].ID: true, got[1].ID: true}
	want := []ToolCall{
		{Name: "read_file", Args: `{"path": "main.go"}`, Signature: "CiQBjz1rX3b0"},
		{Name: "health_check", Args: `{}`},
	}
	got[0].ID, got[1].ID = "", ""
	if !reflect.DeepEqual(got, want) {
		t.Errorf("calls\n got %+v\nwant %+v", got, want)
	}
	if _, stop := r.tail(t); stop != StopToolUse {
		t.Errorf("stop %s", stop)
	}
	// the same answer to a second turn: other ids
	again := turn(t, Request{Provider: google(f), Model: "gemini-3-pro", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 256})
	for _, c := range again.calls() {
		if ids[c.ID] {
			t.Errorf("the id %s came twice", c.ID)
		}
	}
	if len(again.calls()) != 2 {
		t.Errorf("second turn's calls %+v", again.calls())
	}
}

// The conversation as contents: the model's turn with its calls and their signatures, the
// results as function responses named by their call's tool (a failed one as an error), the
// user's next message in the same turn; the tools with their JSON schemas; no effort.
func TestGoogleRoundTrip(t *testing.T) {
	f := newFake(t, streamed(sse(`{"candidates": [{"content": {"parts": [{"text": "ok"}],"role": "model"},"finishReason": "STOP","index": 0}]}`)))
	r := turn(t, Request{Provider: google(f), Model: "gemini-3-pro", System: "Be brief.", Tools: testTools, MaxTokens: 1000, Effort: "high",
		Messages: history(KindGoogle, Reasoning{Kind: KindGoogle, Text: "I should read it."})})
	if r.err != nil {
		t.Fatal(r.err)
	}
	sameJSON(t, "body", f.only(t).body, `{
		"systemInstruction":{"parts":[{"text":"Be brief."}]},
		"contents":[
			{"role":"user","parts":[{"text":"What is in main.go?"}]},
			{"role":"model","parts":[
				{"text":"Let me look."},
				{"functionCall":{"name":"read_file","args":{"path":"main.go"}},"thoughtSignature":"sig-google"},
				{"functionCall":{"name":"read_file","args":{}}}]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"read_file","response":{"output":"package main"}}},
				{"functionResponse":{"name":"read_file","response":{"error":"bad arguments"}}},
				{"text":"Thanks"}]}],
		"tools":[{"functionDeclarations":[
			{"name":"read_file","description":"Read a file","parametersJsonSchema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}},
			{"name":"health_check","description":"The server's health","parametersJsonSchema":{"type":"object","properties":{}}}]}],
		"generationConfig":{"maxOutputTokens":1000}}`)
}

// A result for a call the conversation doesn't have can't be named for Gemini: refused.
func TestGoogleUnknownResult(t *testing.T) {
	f := newFake(t, streamed(sse(`{}`)))
	r := turn(t, Request{Provider: google(f), Model: "gemini-3-pro", MaxTokens: 8,
		Messages: []Message{{Role: RoleUser, Text: "x"}, {Role: RoleTool, CallID: "nope", Text: "y"}}})
	if r.err == nil || !strings.Contains(r.err.Error(), "nope") || len(f.requests()) != 0 {
		t.Errorf("error %v, %d requests", r.err, len(f.requests()))
	}
}

func TestGoogleEnds(t *testing.T) {
	for _, c := range []struct {
		name, event string
		stop        StopReason
		status      int
	}{
		{"max tokens", `{"candidates": [{"content": {"parts": [{"text": "cut"}],"role": "model"},"finishReason": "MAX_TOKENS","index": 0}]}`, StopMaxTokens, 0},
		{"safety", `{"candidates": [{"content": {"parts": [],"role": "model"},"finishReason": "SAFETY","index": 0}]}`, StopRefusal, 0},
		{"a blocked prompt", `{"promptFeedback": {"blockReason": "PROHIBITED_CONTENT"},"usageMetadata": {"promptTokenCount": 9,"totalTokenCount": 9}}`, StopRefusal, 0},
		{"a malformed call", `{"candidates": [{"content": {},"finishReason": "MALFORMED_FUNCTION_CALL","index": 0}]}`, StopOther, 0},
		{"an error in the stream", `{"error": {"code": 503,"message": "The model is overloaded. Please try again later.","status": "UNAVAILABLE"}}`, "", 503},
	} {
		f := newFake(t, streamed(sse(c.event)))
		r := turn(t, Request{Provider: google(f), Model: "gemini-3-pro", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
		if c.status != 0 {
			var he *HTTPError
			if !errors.As(r.err, &he) || he.Status != c.status || he.Message != "The model is overloaded. Please try again later." {
				t.Errorf("%s: error %v", c.name, r.err)
			}
			continue
		}
		if _, stop := r.tail(t); stop != c.stop {
			t.Errorf("%s: stop %s, want %s", c.name, stop, c.stop)
		}
	}
	f := newFake(t, streamed(sse(`{"candidates": [{"content": {"parts": [{"text": "Hel"}],"role": "model"},"index": 0}]}`)))
	if r := turn(t, Request{Provider: google(f), Model: "gemini-3-pro", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8}); !errors.Is(r.err, errEarlyEnd) {
		t.Errorf("cut short: %v", r.err)
	}
}
