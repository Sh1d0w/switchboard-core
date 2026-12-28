package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// googleTurn is a turn through Google's Gemini API (streamGenerateContent, as server-sent
// events).
func googleTurn(ctx context.Context, r Request) (*Stream, error) {
	contents, err := googleContents(r.Messages)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"contents":         contents,
		"generationConfig": map[string]any{"maxOutputTokens": r.MaxTokens},
	}
	if r.System != "" {
		body["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": r.System}}}
	}
	if len(r.Tools) > 0 {
		decls := make([]map[string]any, 0, len(r.Tools))
		for _, t := range r.Tools {
			schema, _ := schemaObject(t.Schema) // (Turn checked it)
			decls = append(decls, map[string]any{"name": t.Name, "description": t.Description, "parametersJsonSchema": schema})
		}
		body["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	resp, err := post(ctx, r, "/models/"+url.PathEscape(r.Model)+":streamGenerateContent", "?alt=sse", body)
	if err != nil {
		return nil, err
	}
	d := &googleDecoder{key: r.Provider.APIKey}
	return sseTurn(ctx, r.Provider.Kind, resp, d.event, d.end), nil
}

// googleContents is the conversation as Gemini takes it: the model's turns as "model", the
// tools' results as function responses in a user turn (named by the call's tool: Gemini
// matches them by name and order), each call with the thought signature it came with.
// Consecutive turns of one role are one turn.
func googleContents(ms []Message) ([]map[string]any, error) {
	names := map[string]string{} // call id -> tool
	var out []map[string]any
	add := func(role string, parts ...map[string]any) {
		if len(parts) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1]["role"] == role {
			out[n-1]["parts"] = append(out[n-1]["parts"].([]map[string]any), parts...)
			return
		}
		out = append(out, map[string]any{"role": role, "parts": parts})
	}
	for _, m := range ms {
		switch m.Role {
		case RoleUser:
			if m.Text != "" {
				add("user", map[string]any{"text": m.Text})
			}
			for _, i := range m.shown() {
				add("user", map[string]any{"inlineData": map[string]any{"mimeType": i.Mime, "data": i.base64()}})
			}
		case RoleTool:
			name, ok := names[m.CallID]
			if !ok {
				return nil, fmt.Errorf("llm: a tool result answers no call of the conversation (%q)", m.CallID)
			}
			key := "output"
			if m.IsError {
				key = "error"
			}
			add("user", map[string]any{"functionResponse": map[string]any{"name": name, "response": map[string]any{key: m.Text}}})
		case RoleAssistant:
			var parts []map[string]any
			if m.Text != "" {
				parts = append(parts, map[string]any{"text": m.Text})
			}
			for _, c := range m.Calls {
				names[c.ID] = c.Name
				p := map[string]any{"functionCall": map[string]any{"name": c.Name, "args": json.RawMessage(c.sendArgs())}}
				if c.Signature != "" {
					p["thoughtSignature"] = c.Signature
				}
				parts = append(parts, p)
			}
			add("model", parts...)
		}
	}
	return out, nil
}

// googleChunk is one event of a Gemini stream.
type googleChunk struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text             string `json:"text"`
				Thought          bool   `json:"thought"`
				ThoughtSignature string `json:"thoughtSignature"`
				FunctionCall     *struct {
					ID   string          `json:"id"`
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

type googleDecoder struct {
	key  string
	stop StopReason
}

func (d *googleDecoder) event(a *assembly, _ string, data []byte) error {
	if bytes.Contains(data, []byte(`"usageMetadata"`)) || bytes.Contains(data, []byte(`"error"`)) {
		var v map[string]any
		if json.Unmarshal(data, &v) == nil {
			if err := streamError(v, d.key); err != nil {
				return err
			}
			a.usage.Read(v)
		}
	}
	var c googleChunk
	if err := json.Unmarshal(data, &c); err != nil {
		return nil // (not an event of the API's)
	}
	if c.PromptFeedback.BlockReason != "" {
		d.stop = StopRefusal
	}
	for _, cand := range c.Candidates {
		for _, p := range cand.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				a.call(ToolCall{ID: p.FunctionCall.ID, Name: p.FunctionCall.Name, Args: string(p.FunctionCall.Args), Signature: p.ThoughtSignature})
			case p.Thought:
				a.thought(p.Text)
			default:
				a.say(p.Text)
			}
		}
		if cand.FinishReason != "" {
			d.stop = googleStop(cand.FinishReason)
		}
	}
	return nil
}

// end: Gemini's stream ends after the chunk that finishes the turn (its usage with it).
func (d *googleDecoder) end(a *assembly) error {
	if d.stop == "" {
		return errEarlyEnd
	}
	a.finish(d.stop)
	return nil
}

func googleStop(reason string) StopReason {
	switch reason {
	case "STOP":
		return StopEnd
	case "MAX_TOKENS":
		return StopMaxTokens
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "LANGUAGE":
		return StopRefusal
	}
	return StopOther
}
