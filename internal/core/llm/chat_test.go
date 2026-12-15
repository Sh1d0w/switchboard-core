package llm

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// A llama.cpp stream: a role chunk, reasoning_content, text, the finish, then the usage in a
// chunk of its own, then [DONE].
var llamaText = sse(
	`{"choices":[{"finish_reason":null,"index":0,"delta":{"role":"assistant","content":null}}],"created":1797310590,"id":"chatcmpl-q1","model":"qwen","system_fingerprint":"b7110-3f2a9c1b","object":"chat.completion.chunk"}`,
	`{"choices":[{"finish_reason":null,"index":0,"delta":{"reasoning_content":"The user"}}],"created":1797310590,"id":"chatcmpl-q1","model":"qwen","object":"chat.completion.chunk"}`,
	`{"choices":[{"finish_reason":null,"index":0,"delta":{"reasoning_content":" greets me."}}],"created":1797310590,"id":"chatcmpl-q1","model":"qwen","object":"chat.completion.chunk"}`,
	`{"choices":[{"finish_reason":null,"index":0,"delta":{"content":"Hel"}}],"created":1797310590,"id":"chatcmpl-q1","model":"qwen","object":"chat.completion.chunk"}`,
	`{"choices":[{"finish_reason":null,"index":0,"delta":{"content":"lo!"}}],"created":1797310590,"id":"chatcmpl-q1","model":"qwen","object":"chat.completion.chunk"}`,
	`{"choices":[{"finish_reason":"stop","index":0,"delta":{}}],"created":1797310591,"id":"chatcmpl-q1","model":"qwen","object":"chat.completion.chunk"}`,
	`{"choices":[],"created":1797310591,"id":"chatcmpl-q1","model":"qwen","object":"chat.completion.chunk","usage":{"completion_tokens":12,"prompt_tokens":40,"total_tokens":52,"prompt_tokens_details":{"cached_tokens":32}},"timings":{"prompt_n":8,"predicted_n":12}}`,
	`[DONE]`)

func compat(f *fake) Provider {
	return Provider{Kind: KindCompatible, BaseURL: f.URL + "/v1", APIKey: testKey}
}

func TestChatTextAndReasoning(t *testing.T) {
	f := newFake(t, streamed(llamaText))
	r := turn(t, Request{Provider: compat(f), Model: "qwen", System: "Be brief.", Messages: []Message{{Role: RoleUser, Text: "Hi"}}, MaxTokens: 256})
	if text, reasoning := r.texts(); text != "Hello!" || reasoning != "The user greets me." {
		t.Errorf("text %q, reasoning %q", text, reasoning)
	}
	if u, stop := r.tail(t); stop != StopEnd || u != (Usage{Input: 40, Cached: 32, Output: 12}) {
		t.Errorf("stop %s, usage %+v", stop, u)
	}
	want := Message{Role: RoleAssistant, Text: "Hello!", Reasoning: []Reasoning{{Kind: KindCompatible, Text: "The user greets me."}}}
	if !reflect.DeepEqual(r.msg, want) {
		t.Errorf("message %+v", r.msg)
	}
	req := f.only(t)
	if req.method != "POST" || req.path != "/v1/chat/completions" {
		t.Errorf("%s %s", req.method, req.path)
	}
	if req.header.Get("Authorization") != "Bearer "+testKey || req.header.Get("Accept") != "text/event-stream" ||
		req.header.Get("Content-Type") != "application/json" || req.header.Get("X-Title") != "" {
		t.Errorf("headers %v", req.header)
	}
	sameJSON(t, "body", req.body, `{"model":"qwen","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"Hi"}],
		"max_tokens":256,"stream":true,"stream_options":{"include_usage":true}}`)
}

// vLLM's spelling of reasoning, and Mistral's content parts.
func TestChatReasoningSpellings(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"id":"chatcmpl-v","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning":"Hmm."},"finish_reason":null}]}`,
		`{"id":"chatcmpl-v","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":" More."}]},{"type":"text","text":"Answer"}]},"finish_reason":null}]}`,
		`{"id":"chatcmpl-v","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"."},"finish_reason":"stop"}]}`,
		`[DONE]`)))
	r := turn(t, Request{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "Hi"}}, MaxTokens: 64})
	if text, reasoning := r.texts(); text != "Answer." || reasoning != "Hmm. More." {
		t.Errorf("text %q, reasoning %q", text, reasoning)
	}
	if _, stop := r.tail(t); stop != StopEnd {
		t.Errorf("stop %s", stop)
	}
}

// Two calls in parallel, their argument fragments interleaved: each is put together by its
// index; the id and name come only with the first fragment; no arguments are "{}".
func TestChatParallelToolCalls(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"id":"chatcmpl-p","object":"chat.completion.chunk","created":1797310590,"model":"gpt-5","choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":""}}]},"finish_reason":null}]}`,
		`{"id":"chatcmpl-p","object":"chat.completion.chunk","created":1797310590,"model":"gpt-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"health_check","arguments":""}}]},"finish_reason":null}]}`,
		`{"id":"chatcmpl-p","object":"chat.completion.chunk","created":1797310590,"model":"gpt-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"pa"}}]},"finish_reason":null}]}`,
		`{"id":"chatcmpl-p","object":"chat.completion.chunk","created":1797310590,"model":"gpt-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_c","type":"function","function":{"name":"read_file","arguments":"{\"path\": "}}]},"finish_reason":null}]}`,
		`{"id":"chatcmpl-p","object":"chat.completion.chunk","created":1797310590,"model":"gpt-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\": \"main.go\"}"}}]},"finish_reason":null}]}`,
		`{"id":"chatcmpl-p","object":"chat.completion.chunk","created":1797310590,"model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"chatcmpl-p","object":"chat.completion.chunk","created":1797310590,"model":"gpt-5","choices":[],"usage":{"prompt_tokens":900,"completion_tokens":44,"total_tokens":944,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`,
		`[DONE]`)))
	r := turn(t, Request{Provider: compat(f), Model: "gpt-5", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 512})
	want := []ToolCall{
		{ID: "call_a", Name: "read_file", Args: `{"path": "main.go"}`},
		{ID: "call_b", Name: "health_check", Args: `{}`},
		{ID: "call_c", Name: "read_file", Args: `{"path":`, Malformed: "its arguments aren't a JSON object"},
	}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls\n got %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(r.msg.Calls, want) {
		t.Errorf("message calls %+v", r.msg.Calls)
	}
	if u, stop := r.tail(t); stop != StopToolUse || u.Input != 900 || u.Output != 44 {
		t.Errorf("stop %s, usage %+v", stop, u)
	}
}

// Servers that give calls no index (each call whole, by id), and that say "stop" after
// calling tools: the turn still waits for the tools.
func TestChatCallsWithoutIndex(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"x1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"x2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"b\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`[DONE]`)))
	r := turn(t, Request{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "Look"}}, MaxTokens: 64})
	want := []ToolCall{{ID: "x1", Name: "read_file", Args: `{"path":"a"}`}, {ID: "x2", Name: "read_file", Args: `{"path":"b"}`}}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %+v", got)
	}
	if _, stop := r.tail(t); stop != StopToolUse {
		t.Errorf("stop %s", stop)
	}
}

// Servers that give every call the same index, each whole with its own id (Gemini's
// OpenAI-compatible endpoint): the calls stay apart.
func TestChatCallsSharingAnIndex(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"function-call-1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"function-call-2","type":"function","function":{"name":"health_check","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		`[DONE]`)))
	r := turn(t, Request{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "Look"}}, MaxTokens: 64})
	want := []ToolCall{{ID: "function-call-1", Name: "read_file", Args: `{"path":"a"}`}, {ID: "function-call-2", Name: "health_check", Args: `{}`}}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %+v", got)
	}
	if _, stop := r.tail(t); stop != StopToolUse {
		t.Errorf("stop %s", stop)
	}
}

// A chunk with a field of an unexpected type isn't dropped: the call in it is still read.
// Arguments may come as the object itself; a call's id repeated with each fragment is the
// same call.
func TestChatOddChunks(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning":{"text":"an object, not a string"},"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":{"path":"a"}}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"refusal":0,"reasoning_details":["odd"],"tool_calls":[{"index":1,"id":"c2","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"arguments":"\"b\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`not json`,
		`[DONE]`)))
	r := turn(t, Request{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "Look"}}, MaxTokens: 64})
	want := []ToolCall{{ID: "c1", Name: "read_file", Args: `{"path":"a"}`}, {ID: "c2", Name: "read_file", Args: `{"path":"b"}`}}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %+v", got)
	}
	if _, stop := r.tail(t); stop != StopToolUse {
		t.Errorf("stop %s", stop)
	}
	if r.msg.Reasoning != nil {
		t.Errorf("reasoning %+v", r.msg.Reasoning)
	}
}

// An assistant message with nothing in it goes back with an empty text, not null (null is
// only for a message that is all calls).
func TestChatEmptyAssistant(t *testing.T) {
	f := newFake(t, streamed(okStream))
	r := turn(t, Request{Provider: compat(f), Model: "m", MaxTokens: 8, Messages: []Message{
		{Role: RoleUser, Text: "a"}, {Role: RoleAssistant},
		{Role: RoleAssistant, Calls: []ToolCall{{ID: "c1", Name: "health_check", Args: "{}"}}}, {Role: RoleTool, CallID: "c1", Text: "ok"}}})
	if r.err != nil {
		t.Fatal(r.err)
	}
	var body struct {
		Messages json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal(f.only(t).body, &body)
	sameJSON(t, "messages", body.Messages, `[{"role":"user","content":"a"},{"role":"assistant","content":""},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"health_check","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"}]`)
}

func TestChatStops(t *testing.T) {
	for _, c := range []struct {
		name, delta, finish string
		want                StopReason
	}{
		{"max_tokens", `{"content":"cut"}`, "length", StopMaxTokens},
		{"filtered", `{"content":"no"}`, "content_filter", StopRefusal},
		{"refused", `{"refusal":"I can't help with that."}`, "stop", StopRefusal},
		{"something else", `{"content":"x"}`, "eos_token", StopOther},
		{"tool calls said, none made", `{"content":"x"}`, "tool_calls", StopEnd},
	} {
		f := newFake(t, streamed(sse(`{"choices":[{"index":0,"delta":`+c.delta+`,"finish_reason":"`+c.finish+`"}]}`, `[DONE]`)))
		r := turn(t, Request{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
		if _, stop := r.tail(t); stop != c.want {
			t.Errorf("%s: stop %s, want %s", c.name, stop, c.want)
		}
	}
}

// The conversation goes back with everything in its place: the system prompt first, the
// calls (a malformed one's arguments as "{}"), this kind's reasoning (not another kind's),
// the results (a failed one said so), the tools and the effort.
func TestChatRoundTrip(t *testing.T) {
	f := newFake(t, streamed(sse(`{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`)))
	r := turn(t, Request{Provider: compat(f), Model: "qwen", System: "Be brief.", Tools: testTools, MaxTokens: 1000, Effort: "high",
		Messages: history(KindCompatible, Reasoning{Kind: KindCompatible, Text: "I should read it."})})
	if r.err != nil {
		t.Fatal(r.err)
	}
	sameJSON(t, "body", f.only(t).body, `{
		"model":"qwen",
		"messages":[
			{"role":"system","content":"Be brief."},
			{"role":"user","content":"What is in main.go?"},
			{"role":"assistant","content":"Let me look.","reasoning_content":"I should read it.","tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}},
				{"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"package main"},
			{"role":"tool","tool_call_id":"call_2","content":"Error: bad arguments"},
			{"role":"user","content":"Thanks"}],
		"tools":[
			{"type":"function","function":{"name":"read_file","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}}},
			{"type":"function","function":{"name":"health_check","description":"The server's health","parameters":{"type":"object","properties":{}}}}],
		"max_tokens":1000,"stream":true,"stream_options":{"include_usage":true},
		"reasoning_effort":"high"}`)
}

// OpenRouter: its attribution, the provider's service tier, the effort as reasoning.effort,
// and its own reasoning_details sent back as they came.
func TestOpenRouterRoundTrip(t *testing.T) {
	f := newFake(t, streamed(sse(`{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`)))
	details := json.RawMessage(`[{"type":"reasoning.text","text":"I should read it.","signature":"EqQBCkgIBxABGAIiQ","format":"anthropic-claude-v1","index":0}]`)
	p := Provider{Kind: KindOpenRouter, BaseURL: f.URL + "/api/v1", APIKey: testKey, Tier: "flex"}
	r := turn(t, Request{Provider: p, Model: "anthropic/claude-sonnet-5.5", Tools: testTools[1:], MaxTokens: 1000, Effort: "low",
		Messages: history(KindOpenRouter, Reasoning{Kind: KindOpenRouter, Text: "I should read it.", Details: details})})
	if r.err != nil {
		t.Fatal(r.err)
	}
	req := f.only(t)
	if req.path != "/api/v1/chat/completions" || req.header.Get("Authorization") != "Bearer "+testKey ||
		req.header.Get("X-Title") != "Switchboard" || req.header.Get("X-Openrouter-Title") != "Switchboard" {
		t.Errorf("%s %v", req.path, req.header)
	}
	sameJSON(t, "body", req.body, `{
		"model":"anthropic/claude-sonnet-5.5",
		"messages":[
			{"role":"user","content":"What is in main.go?"},
			{"role":"assistant","content":"Let me look.","reasoning_details":`+string(details)+`,"tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}},
				{"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"package main"},
			{"role":"tool","tool_call_id":"call_2","content":"Error: bad arguments"},
			{"role":"user","content":"Thanks"}],
		"tools":[{"type":"function","function":{"name":"health_check","description":"The server's health","parameters":{"type":"object","properties":{}}}}],
		"max_tokens":1000,"stream":true,"stream_options":{"include_usage":true},
		"reasoning":{"effort":"low"},"service_tier":"flex"}`)
}

// OpenRouter's stream: reasoning with its reasoning_details in pieces (merged by index, the
// signature last), a comment line, and the usage with what it charged.
func TestOpenRouterStream(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"id":"gen-1797310590-a","provider":"Anthropic","model":"anthropic/claude-sonnet-5.5","object":"chat.completion.chunk","created":1797310590,"choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning":"Think","reasoning_details":[{"type":"reasoning.text","text":"Think","format":"anthropic-claude-v1","index":0}]},"finish_reason":null,"native_finish_reason":null,"logprobs":null}]}`,
		`: OPENROUTER PROCESSING`,
		`{"id":"gen-1797310590-a","provider":"Anthropic","model":"anthropic/claude-sonnet-5.5","object":"chat.completion.chunk","created":1797310590,"choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning":"ing.","reasoning_details":[{"type":"reasoning.text","text":"ing.","format":"anthropic-claude-v1","index":0}]},"finish_reason":null,"native_finish_reason":null,"logprobs":null}]}`,
		`{"id":"gen-1797310590-a","provider":"Anthropic","model":"anthropic/claude-sonnet-5.5","object":"chat.completion.chunk","created":1797310590,"choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning":null,"reasoning_details":[{"type":"reasoning.text","signature":"EqQBCkgIBxABGAIiQ","format":"anthropic-claude-v1","index":0}]},"finish_reason":null,"native_finish_reason":null,"logprobs":null}]}`,
		`{"id":"gen-1797310590-a","provider":"Anthropic","model":"anthropic/claude-sonnet-5.5","object":"chat.completion.chunk","created":1797310590,"choices":[{"index":0,"delta":{"role":"assistant","content":"Done."},"finish_reason":null,"native_finish_reason":null,"logprobs":null}]}`,
		`{"id":"gen-1797310590-a","provider":"Anthropic","model":"anthropic/claude-sonnet-5.5","object":"chat.completion.chunk","created":1797310590,"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop","native_finish_reason":"end_turn","logprobs":null}]}`,
		`{"id":"gen-1797310590-a","provider":"Anthropic","model":"anthropic/claude-sonnet-5.5","object":"chat.completion.chunk","created":1797310590,"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null,"native_finish_reason":null,"logprobs":null}],"usage":{"prompt_tokens":1200,"completion_tokens":30,"total_tokens":1230,"cost":0.00123,"is_byok":false,"prompt_tokens_details":{"cached_tokens":1000,"cache_write_tokens":150,"audio_tokens":0},"cost_details":{"upstream_inference_cost":null},"completion_tokens_details":{"reasoning_tokens":20,"image_tokens":0}}}`,
		`[DONE]`)))
	p := Provider{Kind: KindOpenRouter, BaseURL: f.URL + "/api/v1", APIKey: testKey}
	r := turn(t, Request{Provider: p, Model: "anthropic/claude-sonnet-5.5", Messages: []Message{{Role: RoleUser, Text: "Hi"}}, MaxTokens: 100})
	if text, reasoning := r.texts(); text != "Done." || reasoning != "Thinking." {
		t.Errorf("text %q, reasoning %q", text, reasoning)
	}
	u, stop := r.tail(t)
	if stop != StopEnd || u != (Usage{Input: 1200, Cached: 1000, CacheWrite: 150, Output: 30, Reasoning: 20, Cost: 0.00123}) {
		t.Errorf("stop %s, usage %+v", stop, u)
	}
	if n := u.Normalise(KindOpenRouter); n.Input != 50 || n.Cost != 0.00123 {
		t.Errorf("normalised %+v", n)
	}
	if len(r.msg.Reasoning) != 1 || r.msg.Reasoning[0].Kind != KindOpenRouter || r.msg.Reasoning[0].Text != "Thinking." {
		t.Fatalf("reasoning %+v", r.msg.Reasoning)
	}
	sameJSON(t, "details", r.msg.Reasoning[0].Details,
		`[{"type":"reasoning.text","text":"Thinking.","signature":"EqQBCkgIBxABGAIiQ","format":"anthropic-claude-v1","index":0}]`)
}

// An error inside a stream that began with 200 (OpenRouter's way) ends it with the vendor's
// message and code, the key masked.
func TestChatStreamError(t *testing.T) {
	f := newFake(t, streamed(sse(
		`{"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`{"id":"gen-x","object":"chat.completion.chunk","error":{"code":429,"message":"Rate limit exceeded for key `+testKey+`"},"choices":[{"index":0,"delta":{"content":""},"finish_reason":"error"}]}`)))
	r := turn(t, Request{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
	var he *HTTPError
	if !errors.As(r.err, &he) || he.Status != 429 || he.Message != "Rate limit exceeded for key [key]" {
		t.Fatalf("error %v", r.err)
	}
	if text, _ := r.texts(); text != "Hel" {
		t.Errorf("text before the error %q", text)
	}
}

// A stream that ends before the model finished is an error, not a turn that ended.
func TestChatEarlyEnd(t *testing.T) {
	f := newFake(t, streamed(sse(`{"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`)))
	r := turn(t, Request{Provider: compat(f), Model: "m", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
	if !errors.Is(r.err, errEarlyEnd) {
		t.Fatalf("error %v", r.err)
	}
	if r.msg.Text != "Hel" {
		t.Errorf("message so far %+v", r.msg)
	}
	if strings.Contains(r.err.Error(), testKey) {
		t.Error("the key in the error")
	}
}
