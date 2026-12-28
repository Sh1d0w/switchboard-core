// Package llm is Switchboard's own model client: one multi-turn, streaming, tool-calling
// interface over the provider kinds the server supports (OpenAI-compatible endpoints and
// OpenRouter through chat completions, Anthropic through its SDK's Messages API, OpenAI
// through the Responses API, Google through streamGenerateContent). Turn sends one request
// (the conversation so far, the tools the model may call) and streams back what the model
// writes: text, reasoning, completed tool calls, its usage and why it stopped. The caller runs
// the tools and sends the next turn with their results.
//
// It also holds what the gateway and Switchboard's other calls share with it: how each kind's
// requests are signed (SetHeaders, NewRequest), the effort and service tier shaping (Shape)
// and the reading of vendors' usage reports (Usage). It is a leaf: package core imports it,
// never the other way.
package llm

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Request is one turn of a conversation with a model.
type Request struct {
	Provider Provider
	Model    string
	System   string
	Messages []Message
	Tools    []Tool
	// MaxTokens is the most the model may write this turn (thinking included where the
	// vendor counts it so). Required.
	MaxTokens int
	// Effort is the reasoning effort ("" the model's default), sent where the gateway sends an
	// agent's: Anthropic, OpenRouter and OpenAI-compatible endpoints (Shape); OpenAI's and
	// Google's models take none in Switchboard.
	Effort string
	// Thinking asks an Anthropic model to think before it answers (adaptive thinking, its
	// reasoning summarised). Only for a model that takes adaptive thinking: others refuse the
	// request. Models that always think do so without it. Other kinds ignore it.
	Thinking bool
}

// Tool is a tool the model may call.
type Tool struct {
	Name        string
	Description string
	// Schema is the JSON schema of the call's arguments: an object's (nil: no arguments).
	Schema json.RawMessage
}

// Role is who a message is from.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool" // a tool's result
)

// Message is one message of the conversation. It is plain data (JSON), so a conversation
// can be stored and sent again, to the same model or another.
type Message struct {
	Role Role `json:"role"`
	// Text: what the user or the model wrote, or the tool's result.
	Text string `json:"text,omitempty"`
	// Calls are the tools the model called (an assistant's), in its order.
	Calls []ToolCall `json:"calls,omitempty"`
	// Reasoning is what the model thought first (an assistant's), kept to be sent back with
	// it: some vendors need it to go on after a tool call.
	Reasoning []Reasoning `json:"reasoning,omitempty"`
	// CallID is the call a tool result answers; IsError, that the call failed.
	CallID  string `json:"call_id,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	// Images go with a user's message, after its text: those with their Data, to a model that
	// can see (the caller's to know).
	Images []Image `json:"images,omitempty"`
}

// Image is an image the user shows the model: PNG, JPEG, GIF or WebP. Its bytes aren't stored
// with the message: the caller fills them in, by ID, for each request.
type Image struct {
	ID   string `json:"id"`
	Mime string `json:"mime,omitempty"`
	Data []byte `json:"-"`
}

func (i Image) base64() string  { return base64.StdEncoding.EncodeToString(i.Data) }
func (i Image) dataURL() string { return "data:" + i.Mime + ";base64," + i.base64() }

// shown are the message's images that can be sent.
func (m Message) shown() []Image {
	var out []Image
	for _, i := range m.Images {
		if len(i.Data) > 0 && i.Mime != "" {
			out = append(out, i)
		}
	}
	return out
}

// ToolCall is one tool call the model made.
type ToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Args are the arguments as the model wrote them: a JSON object, unless Malformed says
	// why not ("{}" when the model wrote none).
	Args string `json:"args"`
	// Malformed is why the call can't be run as written ("" when it can): arguments that
	// aren't a JSON object, no tool name. It is still a call: answer it with an error result
	// that says so, and the model can try again.
	Malformed string `json:"malformed,omitempty"`
	// Signature is Google's thought signature for the call, sent back with it.
	Signature string `json:"signature,omitempty"`
}

// Reasoning is what a model thought, as its vendor sent it. Kind is the provider kind that
// wrote it: it goes back only to that kind, which may need it (signed, or carrying the
// vendor's own state), and other kinds never see it.
type Reasoning struct {
	Kind string `json:"kind"`
	Text string `json:"text,omitempty"`
	// Details are the vendor's own record, sent back as it came: OpenRouter's
	// reasoning_details; Anthropic's content blocks (its signed thinking, in its place among
	// the text and the calls, which is how it must go back).
	Details json.RawMessage `json:"details,omitempty"`
}

// EventKind says what an Event carries.
type EventKind int

const (
	EventText      EventKind = iota + 1 // Text: more of the answer
	EventReasoning                      // Text: more of the model's reasoning
	EventToolCall                       // Call: a tool call, complete
	EventUsage                          // Usage: the turn's tokens
	EventStop                           // Stop: the turn is over; the last event
)

// Event is one thing a stream says.
type Event struct {
	Kind EventKind
	Text string
	Call ToolCall
	// Usage is the turn's tokens as the vendor counts them (Usage.Normalise makes them
	// Switchboard's count). It comes once, before the stop, when the vendor reported any.
	Usage Usage
	Stop  StopReason
}

// StopReason is why a turn ended.
type StopReason string

const (
	StopEnd     StopReason = "end"      // the model finished
	StopToolUse StopReason = "tool_use" // the model called tools and waits for their results
	// MaxTokens (or the context) ran out. The message may still hold calls (one that was cut
	// off is Malformed): they aren't to be run, and a conversation that goes on must answer
	// each or leave the message out.
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal" // the vendor or the model declined
	StopOther     StopReason = "other"   // anything else the vendor says
)

// Turn sends a turn to the model. The stream says what the model writes, as it writes it.
// An error before anything was streamed (the provider can't be reached, or refused the
// request: an *HTTPError) comes from Turn itself, after one retry when that may help.
func Turn(ctx context.Context, r Request) (*Stream, error) {
	if strings.TrimSpace(r.Model) == "" {
		return nil, errors.New("llm: no model")
	}
	if r.MaxTokens <= 0 {
		return nil, errors.New("llm: MaxTokens is required")
	}
	for _, t := range r.Tools {
		if t.Name == "" {
			return nil, errors.New("llm: a tool without a name")
		}
		if len(t.Schema) > 0 {
			if _, err := schemaObject(t.Schema); err != nil {
				return nil, fmt.Errorf("llm: tool %s: %v", t.Name, err)
			}
		}
	}
	switch r.Provider.Kind {
	case KindAnthropic:
		return anthropicTurn(ctx, r)
	case KindOpenAI:
		return responsesTurn(ctx, r)
	case KindGoogle:
		return googleTurn(ctx, r)
	default: // OpenRouter, OpenAI-compatible endpoints (and any other kind, spoken to as one)
		return chatTurn(ctx, r)
	}
}

// schemaObject is a tool's schema decoded (nil: an object without properties).
func schemaObject(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("its schema isn't a JSON object")
	}
	return m, nil
}

// Stream is a turn's answer as it arrives. Next moves to the next event; after it returns
// false, Err says why (nil: the turn ended with its stop event) and Message is the model's
// message, to send back in the next turn. Close lets go of the response early; the stream
// closes itself when it ends.
type Stream struct {
	ctx    context.Context
	closer io.Closer
	read   func(*assembly) error // reads on until there are events to tell or the turn is over
	a      assembly
	ev     Event
	err    error
	closed bool
}

func newStream(ctx context.Context, kind string, closer io.Closer, read func(*assembly) error) *Stream {
	return &Stream{ctx: ctx, closer: closer, read: read, a: assembly{kind: kind}}
}

// Next moves to the next event (Event), false at the end or on an error (Err).
func (s *Stream) Next() bool {
	for len(s.a.out) == 0 {
		if s.a.ended || s.err != nil {
			s.Close()
			return false
		}
		err := s.ctx.Err()
		if err == nil {
			err = s.read(&s.a)
		}
		if err != nil {
			if cerr := s.ctx.Err(); cerr != nil { // (a read the cancelled context cut short)
				err = cerr
			}
			s.err = err
		}
	}
	s.ev = s.a.out[0]
	s.a.out = s.a.out[1:]
	return true
}

// Event is the event Next moved to.
func (s *Stream) Event() Event { return s.ev }

// Err is why the stream ended early (nil when the turn ended normally).
func (s *Stream) Err() error { return s.err }

// Message is the model's message, as far as it came: complete after the stop event.
func (s *Stream) Message() Message { return s.a.message() }

// Usage is the turn's tokens as far as the vendor has reported them: what the usage event
// says once the turn ended, and what there is to record when the stream failed first (the
// input is charged all the same; chat completions report nothing before the end).
func (s *Stream) Usage() Usage { return s.a.usage }

// Close lets go of the response.
func (s *Stream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	return s.closer.Close()
}

// assembly is a turn's answer as it is read: the events not yet told, and the message.
type assembly struct {
	kind   string
	out    []Event
	text   strings.Builder
	think  strings.Builder // the reasoning, for kinds that send it as one text
	calls  []ToolCall
	reason []Reasoning // the reasoning with the vendor's details (Anthropic, OpenRouter)
	usage  Usage
	ended  bool
}

func (a *assembly) say(s string) {
	if s != "" {
		a.text.WriteString(s)
		a.out = append(a.out, Event{Kind: EventText, Text: s})
	}
}

func (a *assembly) thought(s string) {
	if s != "" {
		a.think.WriteString(s)
		a.out = append(a.out, Event{Kind: EventReasoning, Text: s})
	}
}

// call tells a complete tool call: arguments trimmed ("" becomes "{}"), checked, and an id
// given when the vendor gave none (Gemini): a random one, since a conversation's call ids
// must differ from turn to turn (Anthropic refuses a conversation that repeats one).
func (a *assembly) call(c ToolCall) {
	c.Args = strings.TrimSpace(c.Args)
	if c.Args == "" {
		c.Args = "{}"
	}
	var obj map[string]json.RawMessage
	switch {
	case c.Name == "":
		c.Malformed = "the call names no tool"
	case json.Unmarshal([]byte(c.Args), &obj) != nil || obj == nil:
		c.Malformed = "its arguments aren't a JSON object"
	}
	if c.ID == "" {
		c.ID = newCallID()
	}
	a.calls = append(a.calls, c)
	a.out = append(a.out, Event{Kind: EventToolCall, Call: c})
}

// newCallID is an id for a call whose vendor gave it none.
func newCallID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

// finish ends the turn: its usage, then its stop. A model that called tools waits for their
// results, whatever its vendor says (some say it stopped); one that called none doesn't
// (some say it called tools, and a loop would wait for results nobody owes).
func (a *assembly) finish(stop StopReason) {
	switch {
	case stop == StopEnd && len(a.calls) > 0:
		stop = StopToolUse
	case stop == StopToolUse && len(a.calls) == 0:
		stop = StopEnd
	}
	if a.usage != (Usage{}) {
		a.out = append(a.out, Event{Kind: EventUsage, Usage: a.usage})
	}
	a.out = append(a.out, Event{Kind: EventStop, Stop: stop})
	a.ended = true
}

func (a *assembly) message() Message {
	m := Message{Role: RoleAssistant, Text: a.text.String(), Calls: a.calls, Reasoning: a.reason}
	if a.think.Len() > 0 && len(a.reason) == 0 {
		m.Reasoning = []Reasoning{{Kind: a.kind, Text: a.think.String()}}
	}
	return m
}

// errEarlyEnd: the stream ended before the vendor said the turn was over.
var errEarlyEnd = errors.New("the model's stream ended before the turn did")

// sendArgs are a call's arguments as they go back to the vendor: "{}" for malformed ones
// (a vendor may refuse to read them again).
func (c ToolCall) sendArgs() string {
	if c.Malformed != "" {
		return "{}"
	}
	return c.Args
}

// resultText is a tool result as it goes to a vendor that has no error flag for it.
func resultText(m Message) string {
	if m.IsError {
		return "Error: " + m.Text
	}
	return m.Text
}
