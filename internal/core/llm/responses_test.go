package llm

import (
	"errors"
	"reflect"
	"testing"
)

func openai(f *fake) Provider {
	return Provider{Kind: KindOpenAI, BaseURL: f.URL + "/v1", APIKey: testKey}
}

// A Responses stream as OpenAI sends it: a reasoning summary, then the message's text, then
// the usage with the completed response.
func TestResponsesText(t *testing.T) {
	f := newFake(t, streamed(sse(
		"event: response.created\ndata: "+`{"type":"response.created","sequence_number":0,"response":{"id":"resp_68c1","object":"response","created_at":1797310590,"status":"in_progress","model":"gpt-5.1","output":[],"usage":null,"error":null,"incomplete_details":null}}`,
		"event: response.in_progress\ndata: "+`{"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_68c1","object":"response","status":"in_progress","output":[],"usage":null}}`,
		"event: response.output_item.added\ndata: "+`{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"rs_68c1","type":"reasoning","summary":[]}}`,
		"event: response.reasoning_summary_text.delta\ndata: "+`{"type":"response.reasoning_summary_text.delta","sequence_number":3,"item_id":"rs_68c1","output_index":0,"summary_index":0,"delta":"Checking the"}`,
		"event: response.reasoning_summary_text.delta\ndata: "+`{"type":"response.reasoning_summary_text.delta","sequence_number":4,"item_id":"rs_68c1","output_index":0,"summary_index":0,"delta":" greeting."}`,
		"event: response.output_item.done\ndata: "+`{"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"id":"rs_68c1","type":"reasoning","summary":[{"type":"summary_text","text":"Checking the greeting."}]}}`,
		"event: response.output_item.added\ndata: "+`{"type":"response.output_item.added","sequence_number":6,"output_index":1,"item":{"id":"msg_68c1","type":"message","status":"in_progress","content":[],"role":"assistant"}}`,
		"event: response.content_part.added\ndata: "+`{"type":"response.content_part.added","sequence_number":7,"item_id":"msg_68c1","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"text":""}}`,
		"event: response.output_text.delta\ndata: "+`{"type":"response.output_text.delta","sequence_number":8,"item_id":"msg_68c1","output_index":1,"content_index":0,"delta":"Hello","logprobs":[]}`,
		"event: response.output_text.delta\ndata: "+`{"type":"response.output_text.delta","sequence_number":9,"item_id":"msg_68c1","output_index":1,"content_index":0,"delta":" there.","logprobs":[]}`,
		"event: response.output_text.done\ndata: "+`{"type":"response.output_text.done","sequence_number":10,"item_id":"msg_68c1","output_index":1,"content_index":0,"text":"Hello there.","logprobs":[]}`,
		"event: response.content_part.done\ndata: "+`{"type":"response.content_part.done","sequence_number":11,"item_id":"msg_68c1","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"text":"Hello there."}}`,
		"event: response.output_item.done\ndata: "+`{"type":"response.output_item.done","sequence_number":12,"output_index":1,"item":{"id":"msg_68c1","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"text":"Hello there."}],"role":"assistant"}}`,
		"event: response.completed\ndata: "+`{"type":"response.completed","sequence_number":13,"response":{"id":"resp_68c1","object":"response","created_at":1797310590,"status":"completed","error":null,"incomplete_details":null,"model":"gpt-5.1","output":[{"id":"msg_68c1","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"text":"Hello there."}],"role":"assistant"}],"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":64},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12},"total_tokens":150}}}`)))
	r := turn(t, Request{Provider: openai(f), Model: "gpt-5.1", Messages: []Message{{Role: RoleUser, Text: "Hi"}}, MaxTokens: 256})
	if text, reasoning := r.texts(); text != "Hello there." || reasoning != "Checking the greeting." {
		t.Errorf("text %q, reasoning %q", text, reasoning)
	}
	if u, stop := r.tail(t); stop != StopEnd || u != (Usage{Input: 120, Cached: 64, Output: 30, Reasoning: 12}) {
		t.Errorf("stop %s, usage %+v", stop, u)
	}
	req := f.only(t)
	if req.path != "/v1/responses" || req.header.Get("Authorization") != "Bearer "+testKey {
		t.Errorf("%s %v", req.path, req.header)
	}
}

// Two function calls, each told when its item is done, its arguments whole.
func TestResponsesToolCalls(t *testing.T) {
	f := newFake(t, streamed(sse(
		"event: response.created\ndata: "+`{"type":"response.created","sequence_number":0,"response":{"id":"resp_2","status":"in_progress","output":[],"usage":null}}`,
		"event: response.output_item.added\ndata: "+`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","arguments":"","call_id":"call_A","name":"read_file"}}`,
		"event: response.function_call_arguments.delta\ndata: "+`{"type":"response.function_call_arguments.delta","sequence_number":2,"item_id":"fc_1","output_index":0,"delta":"{\"path\":"}`,
		"event: response.function_call_arguments.delta\ndata: "+`{"type":"response.function_call_arguments.delta","sequence_number":3,"item_id":"fc_1","output_index":0,"delta":"\"main.go\"}"}`,
		"event: response.function_call_arguments.done\ndata: "+`{"type":"response.function_call_arguments.done","sequence_number":4,"item_id":"fc_1","output_index":0,"arguments":"{\"path\":\"main.go\"}"}`,
		"event: response.output_item.done\ndata: "+`{"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","arguments":"{\"path\":\"main.go\"}","call_id":"call_A","name":"read_file"}}`,
		"event: response.output_item.added\ndata: "+`{"type":"response.output_item.added","sequence_number":6,"output_index":1,"item":{"id":"fc_2","type":"function_call","status":"in_progress","arguments":"","call_id":"call_B","name":"health_check"}}`,
		"event: response.output_item.done\ndata: "+`{"type":"response.output_item.done","sequence_number":7,"output_index":1,"item":{"id":"fc_2","type":"function_call","status":"completed","arguments":"{}","call_id":"call_B","name":"health_check"}}`,
		"event: response.completed\ndata: "+`{"type":"response.completed","sequence_number":8,"response":{"id":"resp_2","status":"completed","error":null,"incomplete_details":null,"usage":{"input_tokens":400,"input_tokens_details":{"cached_tokens":0},"output_tokens":40,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":440}}}`)))
	r := turn(t, Request{Provider: openai(f), Model: "gpt-5.1", Messages: []Message{{Role: RoleUser, Text: "Look"}}, Tools: testTools, MaxTokens: 256})
	want := []ToolCall{{ID: "call_A", Name: "read_file", Args: `{"path":"main.go"}`}, {ID: "call_B", Name: "health_check", Args: `{}`}}
	if got := r.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %+v", got)
	}
	if _, stop := r.tail(t); stop != StopToolUse {
		t.Errorf("stop %s", stop)
	}
}

// The conversation as input items (no reasoning: OpenAI's isn't sent back), the tools as
// functions, nothing stored at OpenAI, and no effort (OpenAI's models take none in
// Switchboard).
func TestResponsesRoundTrip(t *testing.T) {
	f := newFake(t, streamed(sse("event: response.completed\ndata: "+`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}`)))
	r := turn(t, Request{Provider: openai(f), Model: "gpt-5.1", System: "Be brief.", Tools: testTools, MaxTokens: 1000, Effort: "high",
		Messages: history(KindOpenAI, Reasoning{Kind: KindOpenAI, Text: "I should read it."})})
	if r.err != nil {
		t.Fatal(r.err)
	}
	sameJSON(t, "body", f.only(t).body, `{
		"model":"gpt-5.1","instructions":"Be brief.",
		"input":[
			{"role":"user","content":"What is in main.go?"},
			{"role":"assistant","content":"Let me look."},
			{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},
			{"type":"function_call","call_id":"call_2","name":"read_file","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"package main"},
			{"type":"function_call_output","call_id":"call_2","output":"Error: bad arguments"},
			{"role":"user","content":"Thanks"}],
		"tools":[
			{"type":"function","name":"read_file","description":"Read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false},"strict":false},
			{"type":"function","name":"health_check","description":"The server's health","parameters":{"type":"object","properties":{}},"strict":false}],
		"max_output_tokens":1000,"stream":true,"store":false}`)
}

func TestResponsesEnds(t *testing.T) {
	for _, c := range []struct {
		name, event string
		stop        StopReason
		err         string
	}{
		{"max tokens", "event: response.incomplete\ndata: " + `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":8}}}`, StopMaxTokens, ""},
		{"filtered", "event: response.incomplete\ndata: " + `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`, StopRefusal, ""},
		{"refused", "event: response.refusal.delta\ndata: " + `{"type":"response.refusal.delta","delta":"I can't help with that."}` + "\n\nevent: response.completed\ndata: " + `{"type":"response.completed","response":{"status":"completed"}}`, StopRefusal, ""},
		{"failed", "event: response.failed\ndata: " + `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"The model failed for ` + testKey + `"}}}`, "", "the model's provider failed the request: The model failed for [key]"},
		{"an error event", "event: error\ndata: " + `{"type":"error","code":"rate_limit_exceeded","message":"Rate limit reached","param":null,"sequence_number":1}`, "", "the model's provider failed the request: Rate limit reached"},
		{"cut short", "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"Hel"}`, "", errEarlyEnd.Error()},
	} {
		f := newFake(t, streamed(sse(c.event)))
		r := turn(t, Request{Provider: openai(f), Model: "gpt-5.1", Messages: []Message{{Role: RoleUser, Text: "x"}}, MaxTokens: 8})
		if c.err != "" {
			if r.err == nil || r.err.Error() != c.err {
				t.Errorf("%s: error %v, want %q", c.name, r.err, c.err)
			}
			var he *HTTPError
			if c.err != errEarlyEnd.Error() && !errors.As(r.err, &he) {
				t.Errorf("%s: not an *HTTPError: %T", c.name, r.err)
			}
			continue
		}
		if _, stop := r.tail(t); stop != c.stop {
			t.Errorf("%s: stop %s, want %s", c.name, stop, c.stop)
		}
	}
}
