package llm

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func claude(f *fake) Provider {
	return Provider{Kind: KindAnthropic, BaseURL: f.URL + "/v1", APIKey: testKey}
}

// ev is one Anthropic stream event (its name is its type).
func ev(data string) string {
	var x struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(data), &x)
	return "event: " + x.Type + "\ndata: " + data
}

const claudeStart = `{"type":"message_start","message":{"id":"msg_01XFDUDYJgAACzvnptvVoYEL","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"cache_creation_input_tokens":2048,"cache_read_input_tokens":4096,"output_tokens":1,"service_tier":"standard"}}}`

func claudeEnd(stop string, out int) []string {
	return []string{
		ev(`{"type":"message_delta","delta":{"stop_reason":"` + stop + `","stop_sequence":null},"usage":{"output_tokens":` + strings.Repeat("9", out) + `}}`),
		ev(`{"type":"message_stop"}`),
	}
}

var claudeOK = sse(append([]string{ev(claudeStart),
	ev(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
	ev(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`),
	ev(`{"type":"content_block_stop","index":0}`)}, claudeEnd("end_turn", 1)...)...)

// Thinking (signed), text, and two tool calls, the first's input in pieces, as the Messages
// API streams them; the usage with its cache reads and writes. (The SDK signs with the key
// as a bearer token, as core's own Anthropic calls always have.)
func TestAnthropicStream(t *testing.T) {
	f := newFake(t, streamed(sse(append([]string{ev(claudeStart),
		ev(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
		"event: ping\ndata: {\"type\": \"ping\"}",
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"I should"}}`),
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":" read it."}}`),
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQBCkgIBxABGAIiQ"}}`),
		ev(`{"type":"content_block_stop","index":0}`),
		ev(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
		ev(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Let me look."}}`),
		ev(`{"type":"content_block_stop","index":1}`),
		ev(`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_01A","name":"read_file","input":{}}}`),
		ev(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":""}}`),
		ev(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\": \"ma"}}`),
		ev(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"in.go\"}"}}`),
		ev(`{"type":"content_block_stop","index":2}`),
		ev(`{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_01B","name":"health_check","input":{}}}`),
		ev(`{"type":"content_block_stop","index":3}`)}, claudeEnd("tool_use", 2)...)...)))
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 1024})
	if text, reasoning := r.texts(); text != "Let me look." || reasoning != "I should read it." {
		t.Errorf("text %q, reasoning %q", text, reasoning)
	}
	want := []ToolCall{{ID: "toolu_01A", Name: "read_file", Args: `{"path": "main.go"}`}, {ID: "toolu_01B", Name: "health_check", Args: `{}`}}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %+v", got)
	}
	if u, stop := r.tail(t); stop != StopToolUse || u != (Usage{Input: 12, Cached: 4096, CacheWrite: 2048, Output: 99}) {
		t.Errorf("stop %s, usage %+v", stop, u)
	}
	if r.msg.Text != "Let me look." || !reflect.DeepEqual(r.msg.Calls, want) || len(r.msg.Reasoning) != 1 ||
		r.msg.Reasoning[0].Kind != KindAnthropic || r.msg.Reasoning[0].Text != "I should read it." {
		t.Fatalf("message %+v", r.msg)
	}
	sameJSON(t, "the blocks kept", r.msg.Reasoning[0].Details, `[
		{"type":"thinking","thinking":"I should read it.","signature":"EqQBCkgIBxABGAIiQ"},
		{"type":"text","text":"Let me look."},
		{"type":"tool_use","id":"toolu_01A","name":"read_file","input":{"path":"main.go"}},
		{"type":"tool_use","id":"toolu_01B","name":"health_check","input":{}}]`)
	req := f.only(t)
	if req.path != "/v1/messages" || req.header.Get("Authorization") != "Bearer "+testKey || req.header.Get("Anthropic-Version") == "" {
		t.Errorf("%s %v", req.path, req.header)
	}
}

// A message that thought goes back as it came: its blocks in their order (the redacted
// thinking between the calls too), whatever its text and calls say. The system prompt and
// the conversation's last block are cached; the effort is output_config's; thinking is
// adaptive, summarised.
func TestAnthropicRoundTrip(t *testing.T) {
	f := newFake(t, streamed(claudeOK))
	details := json.RawMessage(`[
		{"type":"thinking","thinking":"I should read it.","signature":"EqQBCkgIBxABGAIiQ"},
		{"type":"text","text":"Let me look."},
		{"type":"tool_use","id":"call_1","name":"read_file","input":{"path":"main.go"}},
		{"type":"redacted_thinking","data":"EmwKAhgBEgy3va3pzix"},
		{"type":"tool_use","id":"call_2","name":"read_file","input":{}}]`)
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", System: "Be brief.", Tools: testTools, MaxTokens: 1000, Effort: "high", Thinking: true,
		Messages: history(KindAnthropic, Reasoning{Kind: KindAnthropic, Text: "I should read it.", Details: details})})
	if r.err != nil {
		t.Fatal(r.err)
	}
	sameJSON(t, "body", f.only(t).body, `{
		"model":"claude-opus-5-5","max_tokens":1000,"stream":true,
		"system":[{"type":"text","text":"Be brief.","cache_control":{"type":"ephemeral"}}],
		"thinking":{"type":"adaptive","display":"summarized"},
		"tools":[
			{"name":"read_file","description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}},
			{"name":"health_check","description":"The server's health","input_schema":{"type":"object","properties":{}}}],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"What is in main.go?"}]},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"I should read it.","signature":"EqQBCkgIBxABGAIiQ"},
				{"type":"text","text":"Let me look."},
				{"type":"tool_use","id":"call_1","name":"read_file","input":{"path":"main.go"}},
				{"type":"redacted_thinking","data":"EmwKAhgBEgy3va3pzix"},
				{"type":"tool_use","id":"call_2","name":"read_file","input":{}}]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"package main"}]},
				{"type":"tool_result","tool_use_id":"call_2","is_error":true,"content":[{"type":"text","text":"bad arguments"}]},
				{"type":"text","text":"Thanks","cache_control":{"type":"ephemeral"}}]}],
		"output_config":{"effort":"high"}}`)
}

// A message without Anthropic's thinking (another kind's, or none) is made of its text and
// calls; with no system prompt, the tools carry the cache breakpoint; no effort, no thinking.
func TestAnthropicRoundTripRebuilt(t *testing.T) {
	f := newFake(t, streamed(claudeOK))
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Tools: testTools, MaxTokens: 1000, Messages: history(KindAnthropic)})
	if r.err != nil {
		t.Fatal(r.err)
	}
	sameJSON(t, "body", f.only(t).body, `{
		"model":"claude-opus-5-5","max_tokens":1000,"stream":true,
		"tools":[
			{"name":"read_file","description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}},
			{"name":"health_check","description":"The server's health","input_schema":{"type":"object","properties":{}},"cache_control":{"type":"ephemeral"}}],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"What is in main.go?"}]},
			{"role":"assistant","content":[
				{"type":"text","text":"Let me look."},
				{"type":"tool_use","id":"call_1","name":"read_file","input":{"path":"main.go"}},
				{"type":"tool_use","id":"call_2","name":"read_file","input":{}}]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"package main"}]},
				{"type":"tool_result","tool_use_id":"call_2","is_error":true,"content":[{"type":"text","text":"bad arguments"}]},
				{"type":"text","text":"Thanks","cache_control":{"type":"ephemeral"}}]}]}`)
}

func TestAnthropicEnds(t *testing.T) {
	text := []string{ev(claudeStart),
		ev(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cut"}}`),
		ev(`{"type":"content_block_stop","index":0}`)}
	for _, c := range []struct {
		stop string
		want StopReason
	}{
		{"max_tokens", StopMaxTokens}, {"model_context_window_exceeded", StopMaxTokens}, {"refusal", StopRefusal},
		{"stop_sequence", StopEnd}, {"pause_turn", StopOther},
	} {
		f := newFake(t, streamed(sse(append(append([]string{}, text...), claudeEnd(c.stop, 1)...)...)))
		r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
		if _, stop := r.tail(t); stop != c.want {
			t.Errorf("%s: stop %s, want %s", c.stop, stop, c.want)
		}
		if r.msg.Reasoning != nil {
			t.Errorf("%s: reasoning kept for a message that didn't think: %+v", c.stop, r.msg.Reasoning)
		}
	}

	// an error event inside the stream
	f := newFake(t, streamed(sse(append(append([]string{}, text...),
		"event: error\ndata: "+`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"},"request_id":"req_011CSHoEeqs5C35K2UUqR7Fy"}`)...)))
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
	var he *HTTPError
	if !errors.As(r.err, &he) || he.Status != 0 || he.Message != "Overloaded" {
		t.Errorf("error event: %v", r.err)
	}

	// cut short
	f = newFake(t, streamed(sse(text...)))
	if r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8}); !errors.Is(r.err, errEarlyEnd) {
		t.Errorf("cut short: %v", r.err)
	}
}

// The SDK sends through the model client's sender: one retry on 529, never its own; a
// refusal is an *HTTPError, the key masked.
func TestAnthropicSender(t *testing.T) {
	waits := noPause(t)
	f := newFake(t, answer{status: 529, header: map[string]string{"Content-Type": "application/json"},
		body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}, streamed(claudeOK))
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
	if r.err != nil || len(f.requests()) != 2 || len(*waits) != 1 {
		t.Errorf("error %v, %d requests, waits %v", r.err, len(f.requests()), *waits)
	}

	f = newFake(t, answer{status: 401, header: map[string]string{"Content-Type": "application/json"},
		body: `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key: ` + testKey + `"}}`})
	r = turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
	var he *HTTPError
	if !errors.As(r.err, &he) || he.Status != 401 || he.Message != "invalid x-api-key: [key]" || strings.Contains(r.err.Error(), testKey) {
		t.Errorf("error %v", r.err)
	}
	if len(f.requests()) != 1 {
		t.Errorf("%d requests", len(f.requests()))
	}
}

// A tool call cut off by max_tokens is malformed, with what came of its input: never a call
// without arguments (which the SDK's own accumulator makes of it). The stream's usage is
// there whether the turn ended or not.
func TestAnthropicCutOffCall(t *testing.T) {
	events := []string{ev(claudeStart),
		ev(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01A","name":"read_file","input":{}}}`),
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\": \"ma"}}`),
		ev(`{"type":"content_block_stop","index":0}`)}
	f := newFake(t, streamed(sse(append(append([]string{}, events...), claudeEnd("max_tokens", 2)...)...)))
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 16})
	want := []ToolCall{{ID: "toolu_01A", Name: "read_file", Args: `{"path": "ma`, Malformed: "its arguments aren't a JSON object"}}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %+v", got)
	}
	u, stop := r.tail(t)
	if stop != StopMaxTokens || u != (Usage{Input: 12, Cached: 4096, CacheWrite: 2048, Output: 99}) || r.usage != u {
		t.Errorf("stop %s, usage %+v, the stream's %+v", stop, u, r.usage)
	}

	// the stream cut short: no usage event, but the input the vendor counted at the start
	f = newFake(t, streamed(sse(events...)))
	r = turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 16})
	if !errors.Is(r.err, errEarlyEnd) || r.usage != (Usage{Input: 12, Cached: 4096, CacheWrite: 2048, Output: 1}) {
		t.Errorf("cut short: %v, usage %+v", r.err, r.usage)
	}
}

// An empty text block the model wrote between its thinking and a call isn't kept, and one
// in a stored message isn't sent: the API refuses empty text. Nor is a message of spaces.
func TestAnthropicEmptyText(t *testing.T) {
	f := newFake(t, streamed(sse(append([]string{ev(claudeStart),
		ev(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Read it."}}`),
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQBCkgIBxABGAIiQ"}}`),
		ev(`{"type":"content_block_stop","index":0}`),
		ev(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
		ev(`{"type":"content_block_stop","index":1}`),
		ev(`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_01B","name":"health_check","input":{}}}`),
		ev(`{"type":"content_block_stop","index":2}`)}, claudeEnd("tool_use", 2)...)...)), streamed(claudeOK))
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 1024})
	if r.err != nil || len(r.msg.Reasoning) != 1 {
		t.Fatalf("%v, message %+v", r.err, r.msg)
	}
	sameJSON(t, "the blocks kept", r.msg.Reasoning[0].Details, `[
		{"type":"thinking","thinking":"Read it.","signature":"EqQBCkgIBxABGAIiQ"},
		{"type":"tool_use","id":"toolu_01B","name":"health_check","input":{}}]`)

	stored := r.msg
	stored.Reasoning = []Reasoning{{Kind: KindAnthropic, Text: "Read it.", Details: json.RawMessage(`[
		{"type":"thinking","thinking":"Read it.","signature":"EqQBCkgIBxABGAIiQ"},
		{"type":"text","text":""},
		{"type":"tool_use","id":"toolu_01B","name":"health_check","input":{}}]`)}}
	r = turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", MaxTokens: 1024, Messages: []Message{
		{Role: RoleUser, Text: "Look"}, stored, {Role: RoleTool, CallID: "toolu_01B"}, {Role: RoleAssistant, Text: " \n"}, {Role: RoleUser, Text: "And?"}}})
	if r.err != nil {
		t.Fatal(r.err)
	}
	var body struct {
		Messages json.RawMessage `json:"messages"`
	}
	reqs := f.requests()
	_ = json.Unmarshal(reqs[len(reqs)-1].body, &body)
	sameJSON(t, "messages", body.Messages, `[
		{"role":"user","content":[{"type":"text","text":"Look"}]},
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"Read it.","signature":"EqQBCkgIBxABGAIiQ"},
			{"type":"tool_use","id":"toolu_01B","name":"health_check","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"toolu_01B"},
			{"type":"text","text":"And?","cache_control":{"type":"ephemeral"}}]}]`)
}

// A conversation that started on another vendor goes on with Anthropic: the calls' ids that
// vendor wrote ("call:0", one with dots, a long one) are sent in the form Anthropic takes, the
// same form in the call and in its result, and two ids that clean to the same text stay apart.
func TestAnthropicForeignCallIDs(t *testing.T) {
	f := newFake(t, streamed(claudeOK))
	long := strings.Repeat("x", 80)
	msgs := []Message{
		{Role: RoleUser, Text: "Look"},
		{Role: RoleAssistant, Calls: []ToolCall{
			{ID: "call:0", Name: "health_check", Args: "{}"},
			{ID: "call.0", Name: "health_check", Args: "{}"},
			{ID: long, Name: "health_check", Args: "{}"},
			{ID: "toolu_01A", Name: "health_check", Args: "{}"},
		}},
		{Role: RoleTool, CallID: "call:0", Text: "a"},
		{Role: RoleTool, CallID: "call.0", Text: "b"},
		{Role: RoleTool, CallID: long, Text: "c"},
		{Role: RoleTool, CallID: "toolu_01A", Text: "d"},
	}
	r := turn(t, Request{Provider: claude(f), Model: "claude-opus-5-5", Tools: testTools, MaxTokens: 100, Messages: msgs})
	if r.err != nil {
		t.Fatal(r.err)
	}
	var body struct {
		Messages []struct {
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(f.only(t).body, &body); err != nil {
		t.Fatal(err)
	}
	var uses, results []string
	for _, m := range body.Messages {
		for _, c := range m.Content {
			switch c.Type {
			case "tool_use":
				uses = append(uses, c.ID)
			case "tool_result":
				results = append(results, c.ToolUseID)
			}
		}
	}
	if !reflect.DeepEqual(uses, results) || len(uses) != 4 {
		t.Fatalf("calls %v, results %v: want the same ids, in order", uses, results)
	}
	seen := map[string]bool{}
	for _, id := range uses {
		if strings.Trim(id, callIDChars) != "" || len(id) > maxCallID || id == "" || seen[id] {
			t.Errorf("id %q: want letters, digits, _ and - only, at most 64, each its own", id)
		}
		seen[id] = true
	}
	if uses[3] != "toolu_01A" {
		t.Errorf("an id Anthropic takes was changed: %q", uses[3])
	}
	if SafeCallID("call:0") != uses[0] || SafeCallID("") == "" {
		t.Errorf("SafeCallID isn't stable, or makes an empty id")
	}
}
