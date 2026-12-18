package core

import (
	"bytes"
	"encoding/json"
	"log"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
)

// ContextBreakdown is where a chat's context went: the gateway classifies every agent step's
// request — the system prompt, the instructions (the rendered AGENTS.md), the tool schemas,
// the conversation and the tool results — estimates each with the len/4 estimator OpenCode
// itself uses (agentcfg.go), and scales the estimates to the vendor's reported input tokens,
// so the six categories add up to exactly the context the gauge shows less the last answer.
// Every category figure is an approximation ("≈"): the total is the vendor's exact number,
// the split is the estimate. Cached and New are the vendor's exact cache split of that same
// input (a second view of it, not more categories): Cached + New equals the six categories'
// sum. It travels with the chat's stats (the chat_stats event and GET /threads/{id}'s
// "stats"), and is absent when a step's usage says nothing about its input.
type ContextBreakdown struct {
	System       int64 `json:"system"`       // OpenCode's own prompt and its environment blocks
	Instructions int64 `json:"instructions"` // the instruction files: the rendered AGENTS.md (role prompt, memory, skills)
	AgentTools   int64 `json:"agent_tools"`  // OpenCode's own tool schemas
	MCPServers   int64 `json:"mcp_tools"`    // Switchboard's MCP tool schemas (named switchboard_<tool>)
	Conversation int64 `json:"conversation"` // the messages: user and assistant text, tool calls, inline attachments
	ToolResults  int64 `json:"tool_results"` // the tools' output fed back to the model
	Cached       int64 `json:"cached"`       // the vendor's exact cache split of the input: tokens read from cache
	New          int64 `json:"new"`          // tokens not read from cache (input + cache writes); Cached + New = the six categories' sum
}

// attachmentTokens is the fixed estimate for one inline attachment (an image sent as data,
// a document): vendors count those by their own rules — Anthropic by pixels, OpenAI by
// tiles, Google a flat rate — never by the bytes they arrive in, and len/4 over a megabyte
// of base64 would dwarf the whole conversation. This is the middle of what they charge
// (Anthropic's largest image ~1.6k, OpenAI's high detail ~0.8k, Google's ~0.26k); the
// vendor's own count is what the scaling fits the categories to, so the figure only keeps
// attachments from swamping the estimate. An attachment counts in the bucket it sits in
// (a user message's image with the conversation, one in a tool result with the results).
const attachmentTokens = 1500

// The instruction files' place on the wire: OpenCode puts them in the system prompt as text
// led by "Instructions from: <path>" — one block per file, the rendered AGENTS.md first.
// The layout is read from OpenCode 2.4.5's SessionContext (the binary on this host): its
// context sections are joined with blank lines in the order MCP, references, skills,
// machines, the instruction files, then the built-ins (the date, "Today's date: …", and the
// environment), then the rest — so what follows the last file is OpenCode's date and
// environment block, which goes back to the system bucket. (TestClassifyOpenCodeLayout pins
// that layout; the same text reaches every provider kind: Anthropic's system blocks, the
// OpenAI-style system message, Google's systemInstruction parts.)
// A request without the marker (an OpenCode that wraps the files differently) leaves
// everything in the system bucket.
const (
	instructionsMarker    = "Instructions from:"
	instructionsEndMarker = "\nToday's date:"
)

// mcpToolPrefixes are the MCP servers the runner gives OpenCode (runner/main.ts's
// mcpServers: exactly one, "switchboard"), whose tools arrive named <server>_<tool>.
// OpenCode's own tools keep their bare names (opencode_worktree_remove and the rest), so
// the prefix is what tells the two apart — not the presence of an underscore.
var mcpToolPrefixes = []string{"switchboard_"}

// bucket is one category's estimate before the scaling: content bytes plus a fixed
// estimate per inline attachment found in it. The envelope's own JSON (roles, ids, cache
// markers) is not counted: it is a few bytes a message, and the scaling fits the total.
type bucket struct {
	bytes  int64
	attach int64
}

func (b *bucket) tokens() int64 { return b.bytes/4 + b.attach*attachmentTokens }

func (b *bucket) add(o bucket) { b.bytes += o.bytes; b.attach += o.attach }

// categoryEstimate is one request's size in every input category.
type categoryEstimate struct {
	system, instructions      bucket
	agentTools, mcpServers    bucket
	conversation, toolResults bucket
}

// order is the categories in the order a prompt is composed: the system prompt, the
// instruction files, the tool schemas, then the conversation and the tool results (the order
// the apps stack them in; their rows are sorted biggest first). It settles scaling ties.
func (e *categoryEstimate) order() []*bucket {
	return []*bucket{&e.system, &e.instructions, &e.agentTools, &e.mcpServers, &e.conversation, &e.toolResults}
}

// classifyBody reads an agent step's request body, as it goes to the vendor (after the
// gateway's own changes: the effort, the images it leaves out), into per-category content
// sizes. Only the system prompt, the conversation and the tools are read; the body itself is
// not kept, so a step's estimate is all that lives on while the response streams.
func classifyBody(kind string, body []byte) *categoryEstimate {
	fields, err := llm.TopLevel(body)
	if err != nil {
		return nil
	}
	var system, messages json.RawMessage
	var tools []map[string]any
	var oddTools bucket        // (a tools entry that isn't an object: the agent's, by its size)
	for _, f := range fields { // (the spellings parseRequest reads; it refuses a repeated field)
		switch f.Key {
		case "messages", "input", "contents":
			messages = f.Raw
		case "system", "systemInstruction", "system_instruction", "instructions": // Anthropic, Google, OpenAI's Responses
			system = f.Raw
		case "tools":
			var list []json.RawMessage
			_ = json.Unmarshal(f.Raw, &list)
			for _, raw := range list {
				var t map[string]any
				if json.Unmarshal(raw, &t) == nil && t != nil {
					tools = append(tools, t)
				} else {
					oddTools.add(measure(raw))
				}
			}
		}
	}
	e := classifyRequest(kind, system, messages, tools)
	e.agentTools.add(oddTools)
	return e
}

// classifyAsync classifies an agent step's body in the background, so the request goes out
// without waiting for it; the func returned waits for the estimate (when the response lands).
// The body is held only until the classification ends.
func classifyAsync(kind string, body []byte) func() *categoryEstimate {
	return classifyAsyncWith(func() *categoryEstimate { return classifyBody(kind, body) })
}

// classifyAsyncWith runs a classification in the background. A panic in it (a request shape
// nothing here foresaw) costs the step its breakdown, never the server: it's logged and the
// estimate is nil.
func classifyAsyncWith(classify func() *categoryEstimate) func() *categoryEstimate {
	ch := make(chan *categoryEstimate, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("context breakdown: %v", r)
				ch <- nil
			}
		}()
		ch <- classify()
	}()
	var est *categoryEstimate
	waited := false
	return func() *categoryEstimate {
		if !waited {
			est, waited = <-ch, true
		}
		return est
	}
}

// classifyRequest reads a request's system prompt, conversation and tools into per-category
// content sizes. Nothing is re-marshalled but the tool schemas, whose per-tool sizes the
// vendor's input total includes.
func classifyRequest(kind string, system, messages json.RawMessage, tools []map[string]any) *categoryEstimate {
	e := &categoryEstimate{}
	switch kind {
	case KindAnthropic:
		systemInto(system, e)
		classifyTools(kind, tools, &e.agentTools, &e.mcpServers)
		classifyAnthropicMessages(messages, e)
	case KindGoogle:
		systemInto(system, e)
		classifyTools(kind, tools, &e.agentTools, &e.mcpServers)
		classifyGoogleContents(messages, e)
	default: // OpenAI-style: the system prompt is a message (or, on Responses, "instructions")
		classifyTools(kind, tools, &e.agentTools, &e.mcpServers)
		classifyOpenAIMessages(messages, e)
		systemInto(system, e)
	}
	return e
}

// splitSystemText puts the system prompt's text into the system and instructions buckets:
// everything before the first "Instructions from:" block is OpenCode's own, the blocks are
// the instruction files, and OpenCode's date and environment tail goes back to the system.
// The tail starts at the LAST "Today's date:" line: the instruction files come first and can
// hold the phrase themselves (a memory note quoting it), the date block can't come earlier.
// Chunks are the request's system texts (Anthropic's blocks, Google's parts, one message).
func splitSystemText(system, instructions *bucket, chunks []string) {
	for _, text := range chunks {
		i := strings.Index(text, instructionsMarker)
		if i < 0 {
			system.bytes += int64(len(text))
			continue
		}
		system.bytes += int64(i)
		rest := text[i:]
		if j := strings.LastIndex(rest, instructionsEndMarker); j >= 0 {
			instructions.bytes += int64(j)
			system.bytes += int64(len(rest)) - int64(j)
		} else {
			instructions.bytes += int64(len(rest))
		}
	}
}

// systemInto puts a request's system prompt into the system and instructions buckets: a
// string, a list of text blocks (Anthropic's; a system message's parts), or Google's
// systemInstruction with its parts. A block that isn't text (an odd element in the list, a
// text that is an object) counts with the system by its size, and never makes the rest of
// the prompt unreadable.
func systemInto(raw json.RawMessage, e *categoryEstimate) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		splitSystemText(&e.system, &e.instructions, []string{s})
		return
	}
	if parts := partsOf(raw); parts != nil {
		for _, p := range parts {
			if text, ok := p.textString(); ok {
				splitSystemText(&e.system, &e.instructions, []string{text})
			} else if p.raw != nil {
				e.system.add(measure(p.raw))
			} else {
				e.system.add(measure(p.Text))
			}
		}
		return
	}
	var si struct {
		Parts json.RawMessage `json:"parts"`
	}
	if json.Unmarshal(raw, &si) == nil && len(si.Parts) > 0 {
		systemInto(si.Parts, e)
		return
	}
	e.system.add(measure(raw))
}

// loose is a routing field (a role, a type): a string as itself, anything else as nothing —
// never an error, so one odd field never makes a whole message or list unreadable.
type loose string

func (t *loose) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*t = loose(s)
	}
	return nil
}

// present is a field whose value isn't read, only whether it's there (anything but null):
// a megabyte of base64 under it is scanned past, not copied, and any shape counts.
type present bool

func (p *present) UnmarshalJSON(b []byte) error {
	*p = present(string(bytes.TrimSpace(b)) != "null")
	return nil
}

// measure is what raw JSON counts for when it isn't read part by part: walked token by
// token, its strings' text and its structure (quotes, colons, commas, brackets, numbers,
// literals: the bytes of its compact form, which the estimate was calibrated on), with each
// piece of inline data counted once as an attachment at the fixed estimate, never by its
// base64's length — vendors never count it that way. Inline data is recognised by where it
// sits, never by what a string looks like: anything under inlineData, inline_data (Google)
// or input_audio, a source's data when the source's type is base64 (Anthropic's image and
// document blocks, in either key order), an image_url's data URL (chat completions'
// image_url.url, the Responses API's input_image), a file_data that is a base64 data URL.
// Anywhere else a data URL is text, and vendors tokenise it as text: a string content, a
// text part, a tool's string result, a call's arguments. A bare string is its text (no
// quotes); null is nothing.
//
// (Unlike the parts read through wirePart, a value measured here is copied: the decoder
// buffers it and each string token is a string of its own, inline data included. The raw
// path is the rare one: odd shapes, tool calls' arguments, Google's function parts.)
func measure(raw []byte) bucket {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return bucket{}
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return bucket{bytes: int64(len(s))}
		}
	}
	m := &jsonMeter{dec: json.NewDecoder(bytes.NewReader(raw))}
	m.dec.UseNumber() // (a number counts as its digits)
	if err := m.value(""); err != nil {
		return bucket{bytes: int64(len(raw))} // (not JSON after all: its bytes)
	}
	return m.b
}

// dataURLHeader is a data: URL's header, up to its first comma ("data:image/png;base64"),
// looked for in the first KB (a media type's parameters are short); ok is false when s
// isn't a data URL.
func dataURLHeader(s string) (header string, ok bool) {
	if !strings.HasPrefix(s, "data:") {
		return "", false
	}
	i := strings.IndexByte(s[:min(len(s), 1<<10)], ',')
	if i < 0 {
		return "", false
	}
	return s[:i], true
}

// isInlineData: a data: URL carrying base64 — ";base64" ends its header, right at the
// first comma ("data:text/plain;charset=utf-8,hello;base64,x" is text that says base64).
func isInlineData(s string) bool {
	h, ok := dataURLHeader(s)
	return ok && strings.HasSuffix(h, ";base64")
}

// jsonMeter sizes a JSON value from a token stream (measure).
type jsonMeter struct {
	dec *json.Decoder
	b   bucket
}

// value sizes the next value; key is the member it sits under ("" in a list or at the top).
func (m *jsonMeter) value(key string) error {
	tok, err := m.dec.Token()
	if err != nil {
		return err
	}
	return m.token(tok, key)
}

func (m *jsonMeter) token(tok json.Token, key string) error {
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			return m.object(key)
		}
		return m.array()
	case string:
		_, dataURL := dataURLHeader(t)
		if key == "image_url" && dataURL || key == "file_data" && isInlineData(t) {
			m.b.attach++ // (an image_url's data URL is the image, base64 or not)
		} else {
			m.b.bytes += int64(len(t)) + 2
		}
	case json.Number:
		m.b.bytes += int64(len(t))
	case bool:
		if t {
			m.b.bytes += 4
		} else {
			m.b.bytes += 5
		}
	case nil:
		m.b.bytes += 4
	}
	return nil
}

func (m *jsonMeter) array() error {
	m.b.bytes += 2
	for n := 0; m.dec.More(); n++ {
		if n > 0 {
			m.b.bytes++
		}
		if err := m.value(""); err != nil {
			return err
		}
	}
	_, err := m.dec.Token() // ']'
	return err
}

func (m *jsonMeter) object(key string) error {
	m.b.bytes += 2
	// a source's data is decided at the close: its type may come after it
	var data *bucket
	base64 := false
	for n := 0; m.dec.More(); n++ {
		tok, err := m.dec.Token()
		if err != nil {
			return err
		}
		k, _ := tok.(string)
		if n > 0 {
			m.b.bytes++
		}
		m.b.bytes += int64(len(k)) + 3
		switch {
		case k == "inlineData" || k == "inline_data" || k == "input_audio":
			null, err := m.skip()
			if err != nil {
				return err
			}
			if null {
				m.b.bytes += 4
			} else {
				m.b.attach++
			}
		case key == "source" && k == "data":
			sub := &jsonMeter{dec: m.dec}
			if err := sub.value(k); err != nil {
				return err
			}
			data = &sub.b
		case key == "source" && k == "type":
			tok, err := m.dec.Token()
			if err != nil {
				return err
			}
			base64 = tok == "base64"
			if err := m.token(tok, k); err != nil {
				return err
			}
		case key == "image_url" && k == "url":
			if err := m.value("image_url"); err != nil { // (its data URL is the image, base64 or not)
				return err
			}
		default:
			if err := m.value(k); err != nil {
				return err
			}
		}
	}
	if data != nil {
		if base64 {
			m.b.attach++
		} else {
			m.b.add(*data)
		}
	}
	_, err := m.dec.Token() // '}'
	return err
}

// skip passes over the next value; null says it was JSON null.
func (m *jsonMeter) skip() (null bool, err error) {
	tok, err := m.dec.Token()
	if err != nil || tok == nil {
		return tok == nil && err == nil, err
	}
	if d, ok := tok.(json.Delim); ok && (d == '{' || d == '[') {
		for depth := 1; depth > 0; {
			tok, err := m.dec.Token()
			if err != nil {
				return false, err
			}
			switch tok {
			case json.Delim('{'), json.Delim('['):
				depth++
			case json.Delim('}'), json.Delim(']'):
				depth--
			}
		}
	}
	return false, nil
}

// wireMessage is one conversation message, typed enough to route it: the content stays raw
// until classified (its parts may be typed, a string, or — Google — under "parts"). On
// OpenAI's Responses API the conversation is a list of typed items: messages, and the
// model's function calls, their outputs and its reasoning as items of their own. An element
// that isn't an object is kept as raw (sized as it is), so one odd element never makes the
// whole conversation unreadable.
type wireMessage struct {
	Role      loose           `json:"role"`
	Content   json.RawMessage `json:"content"`
	Parts     json.RawMessage `json:"parts"`      // Google
	ToolCalls json.RawMessage `json:"tool_calls"` // OpenAI-style assistant calls
	// Responses items (kept raw where a server might send another shape: one odd item must
	// not make the whole conversation unreadable)
	Type      loose           `json:"type"`              // message, function_call, function_call_output, reasoning…
	Name      json.RawMessage `json:"name"`              // function_call: the tool called
	Arguments json.RawMessage `json:"arguments"`         // function_call: its arguments (a JSON text)
	Input     json.RawMessage `json:"input"`             // custom_tool_call: its input
	Output    json.RawMessage `json:"output"`            // a call's output: a string or content parts
	Summary   json.RawMessage `json:"summary"`           // reasoning: its summary parts
	Encrypted json.RawMessage `json:"encrypted_content"` // reasoning: the vendor's encrypted reasoning, sent back
	raw       json.RawMessage // an element that isn't an object: sized as it is
}

func (m *wireMessage) UnmarshalJSON(b []byte) error {
	type fields wireMessage // (the same fields, without this method)
	if json.Unmarshal(b, (*fields)(m)) != nil {
		*m = wireMessage{raw: bytes.Clone(b)}
	}
	return nil
}

// wirePart is one content part, typed enough to classify without holding what it carries:
// only the fields named here are materialised, so a megabyte of base64 in an image part is
// scanned past, not copied. (Google's parts carry no type: inlineData and fileData are
// matched by their keys, down to nothing but their presence, whatever they hold.) An
// element that isn't an object (a string in a content list) is kept as raw, sized as it is.
type wirePart struct {
	Type     loose           `json:"type"`
	Text     json.RawMessage `json:"text"`
	Thinking json.RawMessage `json:"thinking"` // Anthropic's thinking block
	Input    json.RawMessage `json:"input"`    // Anthropic's tool_use arguments
	Content  json.RawMessage `json:"content"`  // Anthropic's tool_result content
	// Google's tool call and result, with their args and response
	FunctionCall     json.RawMessage `json:"functionCall"`
	FunctionResponse json.RawMessage `json:"functionResponse"`
	InlineData       present         `json:"inlineData"`
	FileData         present         `json:"fileData"`
	// (the same in snake_case: Google's REST API takes both spellings)
	FunctionCallSnake     json.RawMessage `json:"function_call"`
	FunctionResponseSnake json.RawMessage `json:"function_response"`
	InlineDataSnake       present         `json:"inline_data"`
	FileDataSnake         present         `json:"file_data"`
	raw                   json.RawMessage // an element that isn't an object: sized as it is
}

func (p *wirePart) UnmarshalJSON(b []byte) error {
	type fields wirePart // (the same fields, without this method)
	if json.Unmarshal(b, (*fields)(p)) != nil {
		*p = wirePart{raw: bytes.Clone(b)}
	}
	return nil
}

// textString is the part's text when it is a string.
func (p wirePart) textString() (string, bool) {
	var s string
	if len(p.Text) == 0 || json.Unmarshal(p.Text, &s) != nil {
		return "", false
	}
	return s, true
}

func (p wirePart) isText() bool {
	switch p.Type {
	case "text", "input_text", "output_text":
		return true
	}
	return p.Type == "" && measure(p.Text) != bucket{} // Google's text parts carry no type
}

func (p wirePart) isAttachment() bool {
	switch p.Type {
	case "image", "image_url", "input_image", "input_file", "input_audio", "document", "file":
		return true
	}
	return bool(p.InlineData || p.FileData || p.InlineDataSnake || p.FileDataSnake)
}

// functionCall and functionResponse are Google's call and result parts, in either spelling.
func (p wirePart) functionCall() json.RawMessage { return either(p.FunctionCall, p.FunctionCallSnake) }
func (p wirePart) functionResponse() json.RawMessage {
	return either(p.FunctionResponse, p.FunctionResponseSnake)
}

func either(a, b json.RawMessage) json.RawMessage {
	if len(a) > 0 {
		return a
	}
	return b
}

// partsOf is a content list's parts, each element read on its own; nil when the content
// isn't a list.
func partsOf(raw json.RawMessage) []wirePart {
	if len(raw) == 0 {
		return nil
	}
	var parts []wirePart
	if json.Unmarshal(raw, &parts) != nil {
		return nil
	}
	return parts
}

// contentInto measures a message content into one bucket: a string by its bytes, a list of
// parts per part (text by its bytes, an attachment at the fixed estimate, a nested tool
// result recursed into, an element that isn't an object by its size), anything else by its
// size (measure).
func contentInto(raw json.RawMessage, b *bucket) {
	parts := partsOf(raw)
	if parts == nil {
		b.add(measure(raw)) // (a string, or an object nothing here reads)
		return
	}
	for _, p := range parts {
		switch {
		case p.raw != nil:
			b.add(measure(p.raw))
		case p.Type == "tool_result":
			contentInto(p.Content, b)
		case p.isAttachment():
			b.attach++
		case p.Type == "thinking":
			b.add(measure(p.Thinking))
		default:
			b.add(measure(p.Text))
		}
	}
}

// classifyAnthropicMessages walks /v1/messages' conversation: the system prompt is a field
// of its own (counted by the caller), so every message is conversation or a tool result.
func classifyAnthropicMessages(raw json.RawMessage, e *categoryEstimate) {
	var msgs []wireMessage
	if json.Unmarshal(raw, &msgs) != nil {
		e.conversation.add(measure(raw)) // (not a list)
		return
	}
	for _, m := range msgs {
		if m.raw != nil {
			e.conversation.add(measure(m.raw))
			continue
		}
		if m.Role == "system" || m.Role == "developer" { // (not Anthropic's shape; counted if it ever arrives)
			systemInto(m.Content, e)
			continue
		}
		parts := partsOf(m.Content)
		if len(parts) == 0 { // a string content, or a shape not recognised
			contentInto(m.Content, &e.conversation)
			continue
		}
		for _, p := range parts {
			switch {
			case p.raw != nil:
				e.conversation.add(measure(p.raw))
			case p.Type == "tool_result":
				contentInto(p.Content, &e.toolResults)
			case p.Type == "tool_use":
				e.conversation.add(measure(p.Input))
			case p.isAttachment():
				e.conversation.attach++
			case p.Type == "thinking":
				e.conversation.add(measure(p.Thinking))
			default:
				e.conversation.add(measure(p.Text))
			}
		}
	}
}

// classifyOpenAIMessages walks the OpenAI-style conversation: system and developer messages
// are the system prompt (or, with a Responses "instructions" field, none of them are), tool
// messages are tool results, the rest is conversation. Responses items are routed by their
// type before their role: a function call's output is a tool result, the call itself and
// the model's reasoning are conversation. A Responses input may also be a bare string.
func classifyOpenAIMessages(raw json.RawMessage, e *categoryEstimate) {
	var msgs []wireMessage
	if len(raw) == 0 || json.Unmarshal(raw, &msgs) != nil {
		e.conversation.add(measure(raw)) // (a bare string, or not a list)
		return
	}
	for _, m := range msgs {
		if m.raw != nil {
			e.conversation.add(measure(m.raw))
			continue
		}
		switch m.Type {
		case "function_call_output", "custom_tool_call_output", "computer_call_output", "local_shell_call_output":
			contentInto(m.Output, &e.toolResults)
			continue
		case "function_call", "custom_tool_call":
			e.conversation.add(measure(m.Name))
			e.conversation.add(measure(m.Arguments))
			e.conversation.add(measure(m.Input))
			continue
		case "reasoning":
			contentInto(m.Summary, &e.conversation)
			contentInto(m.Content, &e.conversation)
			// (the reasoning the vendor encrypted and the agent sends back: counted at its
			// decoded size, the only measure of it the request holds)
			e.conversation.bytes += measure(m.Encrypted).bytes * 3 / 4
			continue
		}
		switch m.Role {
		case "system", "developer":
			systemInto(m.Content, e)
		case "tool", "function": // (function: the older spelling of a tool's result)
			contentInto(m.Content, &e.toolResults)
		case "assistant":
			contentInto(m.Content, &e.conversation)
			e.conversation.add(measure(m.ToolCalls))
		default: // user, and anything else a server adds
			contentInto(m.Content, &e.conversation)
		}
	}
}

// classifyGoogleContents walks generateContent's contents: text parts are conversation,
// functionResponse parts are tool results, functionCall parts are the model's own calls
// (conversation), and inline data and file references are attachments.
func classifyGoogleContents(raw json.RawMessage, e *categoryEstimate) {
	var msgs []wireMessage
	if json.Unmarshal(raw, &msgs) != nil {
		e.conversation.add(measure(raw)) // (not a list)
		return
	}
	for _, m := range msgs {
		if m.raw != nil {
			e.conversation.add(measure(m.raw))
			continue
		}
		for _, p := range partsOf(m.Parts) {
			switch {
			case p.raw != nil:
				e.conversation.add(measure(p.raw))
			case len(p.functionResponse()) > 0:
				e.toolResults.add(measure(p.functionResponse()))
			case len(p.functionCall()) > 0:
				e.conversation.add(measure(p.functionCall()))
			case p.isAttachment():
				e.conversation.attach++
			case p.isText():
				e.conversation.add(measure(p.Text))
			}
		}
	}
}

// classifyTools sizes the tool schemas and splits them by whose they are: an MCP server's
// (a name under a prefix the runner configures) or OpenCode's own.
func classifyTools(kind string, tools []map[string]any, agent, mcp *bucket) {
	for _, t := range tools {
		if kind == KindGoogle { // the declarations, nested (several per entry)
			decls := toolDeclarations(t)
			if len(decls) == 0 { // (a tool that isn't a declaration: still the agent's)
				agent.bytes += int64(len(jsonOf(t)))
				continue
			}
			for _, decl := range decls {
				name, _ := decl["name"].(string)
				size := int64(len(jsonOf(decl)))
				if isMCPTool(name) {
					mcp.bytes += size
				} else {
					agent.bytes += size
				}
			}
			continue
		}
		// the tool's name: chat completions nest it under "function"; Anthropic's tools and
		// OpenAI's Responses tools are flat ({"type":"function","name":…})
		name, _ := t["name"].(string)
		if fn, ok := t["function"].(map[string]any); ok && name == "" {
			name, _ = fn["name"].(string)
		}
		size := int64(len(jsonOf(t)))
		if isMCPTool(name) {
			mcp.bytes += size
		} else {
			agent.bytes += size
		}
	}
}

func toolDeclarations(t map[string]any) []map[string]any {
	raw, _ := t["functionDeclarations"]
	if raw == nil {
		raw = t["function_declarations"]
	}
	list, _ := raw.([]any)
	var out []map[string]any
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func isMCPTool(name string) bool {
	for _, p := range mcpToolPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// jsonOf is the value's bytes, for sizing what the vendor was sent (nil when it can't be
// marshalled: nothing to count).
func jsonOf(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// scaleBreakdown fits the category estimates to the vendor's reported input tokens (u's
// input + cached + cache writes): the categories keep their proportions and their integers
// add up to exactly that total (largest remainder; a tie keeps the category order). Cached
// and New are the vendor's exact cache split of the same total. nil when there is nothing to
// fit: no reported input, or nothing classified in the request.
func scaleBreakdown(est *categoryEstimate, u tokenUsage) *ContextBreakdown {
	vendorInput := u.Input + u.Cached + u.CacheWrite
	if est == nil || vendorInput <= 0 {
		return nil
	}
	buckets := est.order()
	var total int64
	for _, b := range buckets {
		total += b.tokens()
	}
	if total <= 0 {
		return nil
	}
	out := &ContextBreakdown{Cached: u.Cached, New: u.Input + u.CacheWrite}
	vals := []*int64{&out.System, &out.Instructions, &out.AgentTools, &out.MCPServers, &out.Conversation, &out.ToolResults}
	type remainder struct {
		i int
		v int64
	}
	rems := make([]remainder, len(buckets))
	var assigned int64
	for i, b := range buckets {
		n := b.tokens() * vendorInput
		q, r := n/total, n%total
		*vals[i] = q
		assigned += q
		rems[i] = remainder{i, r}
	}
	for left := vendorInput - assigned; left > 0; left-- { // (less than one per category)
		best := 0
		for j := 1; j < len(rems); j++ {
			if rems[j].v > rems[best].v {
				best = j
			}
		}
		*vals[rems[best].i]++
		rems[best].v = -1 // (spent)
	}
	return out
}
