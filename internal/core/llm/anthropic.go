package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// anthropicTurn is a turn through the Anthropic SDK's streaming Messages API. The SDK sends
// through the model client's own sender (the effort, the retry, the refusals, the limits),
// never retrying by itself. The system prompt and the tools are cached, and so is the
// conversation up to its last message: each turn of a tool loop reads the earlier ones from
// the cache.
func anthropicTurn(ctx context.Context, r Request) (*Stream, error) {
	params, err := anthropicParams(r)
	if err != nil {
		return nil, err
	}
	c := AnthropicClient(r.Provider, sender{p: r.Provider, effort: r.Effort, route: "/messages"}, option.WithMaxRetries(0))
	st := c.Messages.NewStreaming(ctx, params)
	if err := st.Err(); err != nil {
		st.Close()
		return nil, anthropicError(err, r.Provider.APIKey)
	}
	var msg anthropic.Message
	inputs := map[int64]*strings.Builder{} // each tool call's input as it was streamed, by its block
	return newStream(ctx, KindAnthropic, st, func(a *assembly) error {
		if !st.Next() {
			if err := st.Err(); err != nil {
				return anthropicError(err, r.Provider.APIKey)
			}
			return errEarlyEnd
		}
		ev := st.Current()
		if err := msg.Accumulate(ev); err != nil {
			return err
		}
		a.usage = AnthropicUsage(msg.Usage) // (so far: the input from the start, the output as it grows)
		switch ev.Type {
		case "content_block_delta":
			switch ev.Delta.Type {
			case "text_delta":
				a.say(ev.Delta.Text)
			case "thinking_delta":
				a.thought(ev.Delta.Thinking)
			case "input_json_delta":
				in := inputs[ev.Index]
				if in == nil {
					in = &strings.Builder{}
					inputs[ev.Index] = in
				}
				in.WriteString(ev.Delta.PartialJSON)
			}
		case "content_block_stop":
			if b := msg.Content[ev.Index]; b.Type == "tool_use" {
				// The input as it was streamed: the SDK makes "{}" of one that was cut off
				// (max_tokens), which would pass for a call without arguments.
				args := string(b.Input)
				if in := inputs[ev.Index]; in != nil && in.Len() > 0 {
					args = in.String()
				}
				a.call(ToolCall{ID: b.ID, Name: b.Name, Args: args})
			}
		case "message_stop":
			if rs, ok := anthropicReasoning(msg.Content, a.calls); ok {
				a.reason = []Reasoning{rs}
			}
			a.finish(anthropicStop(msg.StopReason))
		}
		return nil
	}), nil
}

// anthropicParams is the request as the SDK takes it.
func anthropicParams(r Request) (anthropic.MessageNewParams, error) {
	p := anthropic.MessageNewParams{Model: r.Model, MaxTokens: int64(r.MaxTokens), Messages: anthropicMessages(r.Messages)}
	if r.System != "" {
		p.System = []anthropic.TextBlockParam{{Text: r.System, CacheControl: anthropic.NewCacheControlEphemeralParam()}}
	}
	if r.Thinking {
		p.Thinking = anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{
			Display: anthropic.ThinkingConfigAdaptiveDisplaySummarized}}
	}
	for i, t := range r.Tools {
		schema, err := schemaObject(t.Schema)
		if err != nil {
			return p, err
		}
		in := anthropic.ToolInputSchemaParam{Properties: schema["properties"]}
		if req, ok := schema["required"].([]any); ok {
			for _, x := range req {
				if s, ok := x.(string); ok {
					in.Required = append(in.Required, s)
				}
			}
		}
		delete(schema, "properties")
		delete(schema, "required")
		delete(schema, "type")
		if len(schema) > 0 {
			in.ExtraFields = schema
		}
		tool := &anthropic.ToolParam{Name: t.Name, InputSchema: in}
		if t.Description != "" {
			tool.Description = anthropic.String(t.Description)
		}
		if i == len(r.Tools)-1 && r.System == "" { // (with a system prompt, its breakpoint covers the tools)
			tool.CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		p.Tools = append(p.Tools, anthropic.ToolUnionParam{OfTool: tool})
	}
	if n := len(p.Messages); n > 0 {
		var blocks []anthropic.ContentBlockParamUnion
		if u := p.Messages[n-1].OfUser; u != nil {
			blocks = u.Content
		} else if as := p.Messages[n-1].OfAssistant; as != nil {
			blocks = as.Content
		}
		if k := len(blocks); k > 0 {
			if cc := blocks[k-1].GetCacheControl(); cc != nil {
				*cc = anthropic.NewCacheControlEphemeralParam()
			}
		}
	}
	return p, nil
}

// anthropicMessages is the conversation as the Messages API takes it: tool results in the
// user's turn, consecutive messages of one role in one turn, call ids another vendor wrote in
// the form Anthropic takes (SafeCallID). An assistant message that
// thought goes back as it came (anthropicReplay); others are made of their text and calls.
// Text that is empty or only spaces is left out: the API refuses such a block.
func anthropicMessages(ms []Message) []anthropic.MessageParam {
	type turn struct {
		assistant bool
		blocks    []anthropic.ContentBlockParamUnion
	}
	var turns []turn
	add := func(assistant bool, blocks ...anthropic.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if n := len(turns); n > 0 && turns[n-1].assistant == assistant {
			turns[n-1].blocks = append(turns[n-1].blocks, blocks...)
			return
		}
		turns = append(turns, turn{assistant, blocks})
	}
	for _, m := range ms {
		switch m.Role {
		case RoleUser:
			if strings.TrimSpace(m.Text) != "" {
				add(false, anthropic.NewTextBlock(m.Text))
			}
			for _, i := range m.shown() {
				add(false, anthropic.NewImageBlockBase64(i.Mime, i.base64()))
			}
		case RoleTool:
			res := anthropic.ToolResultBlockParam{ToolUseID: SafeCallID(m.CallID)}
			if strings.TrimSpace(m.Text) != "" { // (an empty text block is refused)
				res.Content = []anthropic.ToolResultBlockParamContentUnion{{OfText: &anthropic.TextBlockParam{Text: m.Text}}}
			}
			if m.IsError {
				res.IsError = anthropic.Bool(true)
			}
			add(false, anthropic.ContentBlockParamUnion{OfToolResult: &res})
		case RoleAssistant:
			if blocks, ok := anthropicReplay(m); ok {
				add(true, blocks...)
				continue
			}
			var blocks []anthropic.ContentBlockParamUnion
			if strings.TrimSpace(m.Text) != "" {
				blocks = append(blocks, anthropic.NewTextBlock(m.Text))
			}
			for _, c := range m.Calls {
				blocks = append(blocks, anthropic.NewToolUseBlock(SafeCallID(c.ID), json.RawMessage(c.sendArgs()), c.Name))
			}
			add(true, blocks...)
		}
	}
	out := make([]anthropic.MessageParam, 0, len(turns))
	for _, t := range turns {
		if t.assistant {
			out = append(out, anthropic.NewAssistantMessage(t.blocks...))
		} else {
			out = append(out, anthropic.NewUserMessage(t.blocks...))
		}
	}
	return out
}

// anthropicBlock is a content block of an assistant message that thought, kept to go back
// as it came: Anthropic checks that its signed thinking is unchanged and in its place.
type anthropicBlock struct {
	Type      string          `json:"type"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
}

// anthropicReasoning is a message's thinking with its content blocks in their order (calls:
// the message's calls as told, whose arguments go back as sendArgs), false when it didn't
// think.
func anthropicReasoning(content []anthropic.ContentBlockUnion, calls []ToolCall) (Reasoning, bool) {
	var blocks []anthropicBlock
	var text strings.Builder
	thought := false
	for _, b := range content {
		switch b.Type {
		case "thinking":
			thought = true
			text.WriteString(b.Thinking)
			blocks = append(blocks, anthropicBlock{Type: b.Type, Thinking: b.Thinking, Signature: b.Signature})
		case "redacted_thinking":
			thought = true
			blocks = append(blocks, anthropicBlock{Type: b.Type, Data: b.Data})
		case "text":
			if strings.TrimSpace(b.Text) != "" { // (the model may write an empty one; it can't go back)
				blocks = append(blocks, anthropicBlock{Type: b.Type, Text: b.Text})
			}
		case "tool_use":
			for _, c := range calls {
				if c.ID == b.ID {
					blocks = append(blocks, anthropicBlock{Type: b.Type, ID: c.ID, Name: c.Name, Input: json.RawMessage(c.sendArgs())})
				}
			}
		}
	}
	if !thought {
		return Reasoning{}, false
	}
	raw, _ := json.Marshal(blocks)
	return Reasoning{Kind: KindAnthropic, Text: text.String(), Details: raw}, true
}

// anthropicReplay is an assistant message's content blocks as they came, when it thought.
func anthropicReplay(m Message) ([]anthropic.ContentBlockParamUnion, bool) {
	for _, rs := range m.Reasoning {
		var blocks []anthropicBlock
		if rs.Kind != KindAnthropic || json.Unmarshal(rs.Details, &blocks) != nil || len(blocks) == 0 {
			continue
		}
		out := make([]anthropic.ContentBlockParamUnion, 0, len(blocks))
		for _, b := range blocks {
			switch b.Type {
			case "thinking":
				out = append(out, anthropic.NewThinkingBlock(b.Signature, b.Thinking))
			case "redacted_thinking":
				out = append(out, anthropic.NewRedactedThinkingBlock(b.Data))
			case "text":
				if strings.TrimSpace(b.Text) != "" {
					out = append(out, anthropic.NewTextBlock(b.Text))
				}
			case "tool_use":
				out = append(out, anthropic.NewToolUseBlock(b.ID, b.Input, b.Name))
			}
		}
		return out, true
	}
	return nil, false
}

// anthropicError is an error from the SDK as the model client says it: the sender's own
// (an *HTTPError, a connection's) as they are; an error event inside the stream as an
// *HTTPError with the vendor's message.
func anthropicError(err error, key string) error {
	var he *HTTPError
	if errors.As(err, &he) {
		return he
	}
	var ae *anthropic.Error
	if errors.As(err, &ae) {
		msg := ae.Message
		if msg == "" {
			msg = vendorMessage([]byte(ae.RawJSON()))
		}
		status := ae.StatusCode
		if status < 400 { // (an error event in a stream that began with 200)
			status = 0
		}
		return &HTTPError{Status: status, Message: clean(msg, key)}
	}
	return masked(err, key)
}

func anthropicStop(r anthropic.StopReason) StopReason {
	switch r {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
		return StopEnd
	case anthropic.StopReasonToolUse:
		return StopToolUse
	case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
		return StopMaxTokens
	case anthropic.StopReasonRefusal:
		return StopRefusal
	}
	return StopOther
}
