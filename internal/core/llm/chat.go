package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// chatTurn is a turn through chat completions: OpenAI-compatible endpoints (llama.cpp, vLLM,
// …) and OpenRouter.
func chatTurn(ctx context.Context, r Request) (*Stream, error) {
	body := map[string]any{
		"model":          r.Model,
		"messages":       chatMessages(r),
		"max_tokens":     r.MaxTokens,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if len(r.Tools) > 0 {
		tools := make([]map[string]any, 0, len(r.Tools))
		for _, t := range r.Tools {
			schema, _ := schemaObject(t.Schema) // (Turn checked it)
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": schema}})
		}
		body["tools"] = tools
	}
	resp, err := post(ctx, r, "/chat/completions", "", body)
	if err != nil {
		return nil, err
	}
	d := &chatDecoder{key: r.Provider.APIKey, byIndex: map[int]int{}}
	return sseTurn(ctx, r.Provider.Kind, resp, d.event, d.end), nil
}

// chatMessages is the conversation as chat completions take it. An assistant's reasoning
// goes back to the kind that wrote it: a self-hosted server's as reasoning_content (which
// llama.cpp's templates read, so a model goes on thinking where it left off before a tool
// call), OpenRouter's as its reasoning_details (signed reasoning some of its vendors need).
func chatMessages(r Request) []map[string]any {
	var out []map[string]any
	if r.System != "" {
		out = append(out, map[string]any{"role": "system", "content": r.System})
	}
	for _, m := range r.Messages {
		switch m.Role {
		case RoleUser:
			images := m.shown()
			if len(images) == 0 {
				out = append(out, map[string]any{"role": "user", "content": m.Text})
				continue
			}
			parts := []map[string]any{{"type": "text", "text": m.Text}}
			for _, i := range images {
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": i.dataURL()}})
			}
			out = append(out, map[string]any{"role": "user", "content": parts})
		case RoleTool:
			out = append(out, map[string]any{"role": "tool", "tool_call_id": m.CallID, "content": resultText(m)})
		case RoleAssistant:
			x := map[string]any{"role": "assistant", "content": m.Text}
			if m.Text == "" && len(m.Calls) > 0 { // (null only beside calls: alone, servers refuse it)
				x["content"] = nil
			}
			if len(m.Calls) > 0 {
				calls := make([]map[string]any, 0, len(m.Calls))
				for _, c := range m.Calls {
					calls = append(calls, map[string]any{"id": c.ID, "type": "function",
						"function": map[string]any{"name": c.Name, "arguments": c.sendArgs()}})
				}
				x["tool_calls"] = calls
			}
			var thought strings.Builder
			for _, rs := range m.Reasoning {
				switch {
				case rs.Kind != r.Provider.Kind:
				case rs.Kind == KindOpenRouter:
					if len(rs.Details) > 0 {
						x["reasoning_details"] = rs.Details
					}
				default:
					thought.WriteString(rs.Text)
				}
			}
			if thought.Len() > 0 {
				x["reasoning_content"] = thought.String()
			}
			out = append(out, x)
		}
	}
	return out
}

// chatChunk is one event of a chat completions stream.
type chatChunk struct {
	Choices []struct {
		Delta struct {
			Content          json.RawMessage `json:"content"` // a string; Mistral: a list of text and thinking parts
			ReasoningContent string          `json:"reasoning_content"`
			Reasoning        string          `json:"reasoning"`
			Refusal          string          `json:"refusal"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"` // a string; some servers: the object itself
				} `json:"function"`
			} `json:"tool_calls"`
			ReasoningDetails []map[string]any `json:"reasoning_details"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// chatCall is a tool call as its fragments arrive.
type chatCall struct {
	id, name string
	args     strings.Builder
}

type chatDecoder struct {
	key     string
	calls   []*chatCall // in the order they began
	byIndex map[int]int // the vendor's index: the call it is putting together
	last    int         // the call of the last fragment
	stop    StopReason  // "" until a finish reason came
	refused bool
	details []map[string]any // OpenRouter's reasoning_details, merged by index
}

func (d *chatDecoder) event(a *assembly, _ string, data []byte) error {
	if string(bytes.TrimSpace(data)) == "[DONE]" {
		return d.end(a)
	}
	if bytes.Contains(data, []byte(`"usage"`)) || bytes.Contains(data, []byte(`"error"`)) {
		var v map[string]any
		if json.Unmarshal(data, &v) == nil {
			if err := streamError(v, d.key); err != nil {
				return err
			}
			a.usage.Read(v)
		}
	}
	// A field of another type than expected is skipped (the rest of the chunk, a call's
	// fragment say, is still read); data that isn't JSON at all is a comment or keep-alive
	// some servers send.
	var c chatChunk
	var odd *json.UnmarshalTypeError
	if err := json.Unmarshal(data, &c); err != nil && !errors.As(err, &odd) {
		return nil
	}
	for _, ch := range c.Choices {
		dl := ch.Delta
		if dl.ReasoningContent != "" {
			a.thought(dl.ReasoningContent)
		} else {
			a.thought(dl.Reasoning)
		}
		d.content(a, dl.Content)
		if dl.Refusal != "" {
			d.refused = true
			a.say(dl.Refusal)
		}
		for _, tc := range dl.ToolCalls {
			d.fragment(tc.Index, tc.ID, tc.Function.Name, argText(tc.Function.Arguments))
		}
		d.reasoningDetails(dl.ReasoningDetails)
		if ch.FinishReason != "" && d.stop == "" {
			if ch.FinishReason == "error" {
				return &HTTPError{Message: "the model's stream ended with an error"}
			}
			d.stop = chatStop(ch.FinishReason)
			d.tellCalls(a)
		}
	}
	return nil
}

// content reads a delta's content: a string, or a list of parts (text, and Mistral's thinking).
func (d *chatDecoder) content(a *assembly, raw json.RawMessage) {
	if len(raw) == 0 || raw[0] == 'n' {
		return
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		a.say(s)
		return
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking []struct {
			Text string `json:"text"`
		} `json:"thinking"`
	}
	_ = json.Unmarshal(raw, &parts)
	for _, p := range parts {
		if p.Type == "thinking" {
			for _, t := range p.Thinking {
				a.thought(t.Text)
			}
			continue
		}
		a.say(p.Text)
	}
}

// argText is a fragment of a call's arguments: a string, or the object itself.
func argText(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] == 'n' {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	return string(raw)
}

// fragment adds a piece of a tool call. The first piece of a call has its id and name; the
// rest, more of its arguments, by the call's index (calls may interleave). A server that
// gives no index starts a new call with each new id; so does one that gives every call the
// same index (Gemini's OpenAI-compatible endpoint: each call whole, all at index 0).
func (d *chatDecoder) fragment(index *int, id, name, args string) {
	at := -1
	if index != nil {
		if i, ok := d.byIndex[*index]; ok {
			at = i
		}
	} else if len(d.calls) > 0 {
		at = d.last
	}
	if at >= 0 && id != "" && d.calls[at].id != id && (index == nil || d.calls[at].id != "" && name != "") {
		at = -1 // another call's id (at an index in use: with its name, as a call begins)
	}
	if at < 0 {
		d.calls = append(d.calls, &chatCall{})
		at = len(d.calls) - 1
		if index != nil {
			d.byIndex[*index] = at
		}
	}
	c := d.calls[at]
	if id != "" {
		c.id = id
	}
	if name != "" {
		c.name = name
	}
	c.args.WriteString(args)
	d.last = at
}

// tellCalls tells the calls, complete once the model finished, in the order they began.
func (d *chatDecoder) tellCalls(a *assembly) {
	for _, c := range d.calls {
		a.call(ToolCall{ID: c.id, Name: c.name, Args: c.args.String()})
	}
	d.calls = nil
	clear(d.byIndex)
}

// reasoningDetails merges OpenRouter's streamed reasoning_details: pieces of one detail share
// its index; their text, summary and data add up, other fields take the latest value.
func (d *chatDecoder) reasoningDetails(parts []map[string]any) {
	for _, p := range parts {
		if len(p) == 0 { // (not an object)
			continue
		}
		var into map[string]any
		if idx, ok := p["index"].(float64); ok {
			for _, have := range d.details {
				if have["index"] == idx {
					into = have
					break
				}
			}
		}
		if into == nil {
			into = map[string]any{}
			d.details = append(d.details, into)
		}
		for k, v := range p {
			switch s, ok := v.(string); {
			case ok && (k == "text" || k == "summary" || k == "data"):
				prev, _ := into[k].(string)
				into[k] = prev + s
			case v != nil:
				into[k] = v
			}
		}
	}
}

// end: the stream ended, after the model finished (and the usage that follows it).
func (d *chatDecoder) end(a *assembly) error {
	if d.stop == "" {
		return errEarlyEnd
	}
	if len(d.details) > 0 {
		raw, _ := json.Marshal(d.details)
		a.reason = []Reasoning{{Kind: a.kind, Text: a.think.String(), Details: raw}}
	}
	if d.refused && d.stop == StopEnd {
		d.stop = StopRefusal
	}
	a.finish(d.stop)
	return nil
}

func chatStop(reason string) StopReason {
	switch reason {
	case "stop":
		return StopEnd
	case "tool_calls", "function_call":
		return StopToolUse
	case "length":
		return StopMaxTokens
	case "content_filter":
		return StopRefusal
	}
	return StopOther
}
