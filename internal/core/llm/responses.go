package llm

import (
	"context"
	"encoding/json"
)

// responsesTurn is a turn through OpenAI's Responses API. Nothing is stored at OpenAI
// (store: false): each turn sends the conversation, as with the other kinds. Reasoning isn't
// sent back (it would need OpenAI's encrypted reasoning, which only reasoning models give).
func responsesTurn(ctx context.Context, r Request) (*Stream, error) {
	body := map[string]any{
		"model":             r.Model,
		"input":             responsesInput(r.Messages),
		"max_output_tokens": r.MaxTokens,
		"stream":            true,
		"store":             false,
	}
	if r.System != "" {
		body["instructions"] = r.System
	}
	if len(r.Tools) > 0 {
		tools := make([]map[string]any, 0, len(r.Tools))
		for _, t := range r.Tools {
			schema, _ := schemaObject(t.Schema) // (Turn checked it)
			tools = append(tools, map[string]any{"type": "function", "name": t.Name, "description": t.Description,
				"parameters": schema, "strict": false})
		}
		body["tools"] = tools
	}
	resp, err := post(ctx, r, "/responses", "", body)
	if err != nil {
		return nil, err
	}
	d := &responsesDecoder{key: r.Provider.APIKey}
	return sseTurn(ctx, r.Provider.Kind, resp, d.event, func(*assembly) error { return errEarlyEnd }), nil
}

// responsesInput is the conversation as the Responses API takes it: messages, and the
// calls and their outputs as items of their own.
func responsesInput(ms []Message) []map[string]any {
	var out []map[string]any
	for _, m := range ms {
		switch m.Role {
		case RoleUser:
			images := m.shown()
			if len(images) == 0 {
				out = append(out, map[string]any{"role": "user", "content": m.Text})
				continue
			}
			parts := []map[string]any{{"type": "input_text", "text": m.Text}}
			for _, i := range images {
				parts = append(parts, map[string]any{"type": "input_image", "image_url": i.dataURL()})
			}
			out = append(out, map[string]any{"role": "user", "content": parts})
		case RoleTool:
			out = append(out, map[string]any{"type": "function_call_output", "call_id": m.CallID, "output": resultText(m)})
		case RoleAssistant:
			if m.Text != "" {
				out = append(out, map[string]any{"role": "assistant", "content": m.Text})
			}
			for _, c := range m.Calls {
				out = append(out, map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name, "arguments": c.sendArgs()})
			}
		}
	}
	return out
}

// responsesEvent is one event of a Responses stream (the fields read of the kinds used).
type responsesEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"`
	Item  struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"item"`
	Response struct {
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"response"`
	Message string `json:"message"`
}

type responsesDecoder struct {
	key     string
	refused bool
}

func (d *responsesDecoder) event(a *assembly, _ string, data []byte) error {
	var e responsesEvent
	if err := json.Unmarshal(data, &e); err != nil {
		return nil // (not an event of the API's)
	}
	switch e.Type {
	case "response.output_text.delta":
		a.say(e.Delta)
	case "response.refusal.delta":
		d.refused = true
		a.say(e.Delta)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		a.thought(e.Delta)
	case "response.output_item.done":
		if e.Item.Type == "function_call" {
			a.call(ToolCall{ID: e.Item.CallID, Name: e.Item.Name, Args: e.Item.Arguments})
		}
	case "response.completed", "response.incomplete":
		var v any
		_ = json.Unmarshal(data, &v)
		a.usage.Read(v)
		stop := StopEnd
		switch {
		case e.Type == "response.completed" && d.refused:
			stop = StopRefusal
		case e.Type == "response.completed":
		case e.Response.IncompleteDetails.Reason == "max_output_tokens":
			stop = StopMaxTokens
		case e.Response.IncompleteDetails.Reason == "content_filter":
			stop = StopRefusal
		default:
			stop = StopOther
		}
		a.finish(stop)
	case "response.failed":
		msg := "the response failed"
		if e.Response.Error != nil && e.Response.Error.Message != "" {
			msg = e.Response.Error.Message
		}
		return &HTTPError{Message: clean(msg, d.key)}
	case "error":
		return &HTTPError{Message: clean(vendorMessage(data), d.key)}
	}
	return nil
}
