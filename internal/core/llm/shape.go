package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Shape makes an inference request (POST: an agent's, after the gateway checked its body, or
// the model client's own) carry what Switchboard sets for the chat, and only that:
//
//   - the reasoning effort, on the agent's own steps (step: a request with tools that isn't a
//     compaction); titles and summaries keep whatever they asked for. Anthropic:
//     output_config.effort; OpenRouter: reasoning.effort, without reasoning.max_tokens (which
//     OpenRouter takes instead of an effort) or a top-level reasoning_effort; a self-hosted
//     (OpenAI-compatible) endpoint: the top-level reasoning_effort, on chat completions. With
//     no effort chosen, an effort the agent sent itself is taken out, so the model's (or the
//     server's) default holds.
//   - OpenRouter's service tier from the provider, on every chat completion.
//
// Other fields stay as they are, in their order; when nothing changes, or on any other route
// (count_tokens), the body is returned untouched. The agent never chooses the tier: the
// gateway's check refuses a request that names service_tier itself.
//
// suffix is the route after the API's version path ("/messages", "/chat/completions").
func Shape(kind, suffix string, body []byte, step bool, effort, tier string) ([]byte, error) {
	switch {
	case kind == KindAnthropic && suffix == "/messages" && step:
	case kind == KindOpenRouter && suffix == "/chat/completions" && (step || tier != ""):
	case kind == KindCompatible && suffix == "/chat/completions" && step:
	default:
		return body, nil
	}
	fields, err := TopLevel(body)
	if err != nil {
		return nil, err
	}
	s := &shaper{fields: fields}
	switch kind {
	case KindAnthropic:
		s.edit("output_config", func(o fieldMap) {
			if effort != "" {
				s.set(o, "effort", effort)
			} else {
				s.drop(o, "effort")
			}
		})
	case KindCompatible:
		if effort != "" {
			s.setTop("reasoning_effort", effort)
		} else {
			s.dropTop("reasoning_effort")
		}
	default: // OpenRouter
		if step {
			s.edit("reasoning", func(o fieldMap) {
				if effort == "" {
					s.drop(o, "effort")
					return
				}
				s.set(o, "effort", effort)
				s.drop(o, "max_tokens")
				if string(o["enabled"]) == "false" { // (an effort turns it on)
					s.drop(o, "enabled")
				}
			})
			s.dropTop("reasoning_effort")
		}
		if tier != "" {
			s.setTop("service_tier", tier)
		}
	}
	if !s.changed {
		return body, nil
	}
	return s.fields.JSON(len(body)), nil
}

// JSON writes the fields back as a JSON object, in their order (size: the original's, to
// size the buffer).
func (fs Fields) JSON(size int) []byte {
	var b bytes.Buffer
	b.Grow(size + 64)
	b.WriteByte('{')
	for i, f := range fs {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f.Key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.Raw)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// Fields are a JSON object's top-level fields, in their order (TopLevel reads them).
type Fields []Field

// Field is one of a JSON object's top-level fields: its key as written, its value untouched.
type Field struct {
	Key string
	Raw json.RawMessage
}

// Find is the index of the field named key, in any case (-1: none).
func (fs Fields) Find(key string) int {
	for i, f := range fs {
		if strings.EqualFold(f.Key, key) {
			return i
		}
	}
	return -1
}

type fieldMap = map[string]json.RawMessage

// shaper edits a request's top-level fields (in their order; keys matched in any case and
// written back in one spelling, so the vendor never sees two), noting whether anything
// changed.
type shaper struct {
	fields  Fields
	changed bool
}

func (s *shaper) set(o fieldMap, k, v string) {
	if b, _ := json.Marshal(v); string(o[k]) != string(b) {
		o[k], s.changed = b, true
	}
}

func (s *shaper) drop(o fieldMap, k string) {
	if _, ok := o[k]; ok {
		delete(o, k)
		s.changed = true
	}
}

// edit changes the object under key (missing or not an object: an empty one); it's written
// back only when edit changed it, and removed when it's left empty.
func (s *shaper) edit(key string, edit func(fieldMap)) {
	i, o := s.fields.Find(key), fieldMap{}
	if i >= 0 && (json.Unmarshal(s.fields[i].Raw, &o) != nil || o == nil) {
		o = fieldMap{}
	}
	was := s.changed
	s.changed = false
	edit(o)
	changed := s.changed
	s.changed = was || changed
	switch {
	case !changed:
	case len(o) == 0 && i >= 0:
		s.fields = append(s.fields[:i], s.fields[i+1:]...)
	case len(o) > 0:
		v, _ := json.Marshal(o)
		s.put(i, key, v)
	}
}

func (s *shaper) setTop(key, v string) {
	b, _ := json.Marshal(v)
	if i := s.fields.Find(key); i < 0 || string(s.fields[i].Raw) != string(b) || s.fields[i].Key != key {
		s.put(i, key, b)
		s.changed = true
	}
}

func (s *shaper) dropTop(key string) {
	if i := s.fields.Find(key); i >= 0 {
		s.fields = append(s.fields[:i], s.fields[i+1:]...)
		s.changed = true
	}
}

// put replaces field i (in place, as key) or, with i < 0, appends it.
func (s *shaper) put(i int, key string, v json.RawMessage) {
	if i < 0 {
		s.fields = append(s.fields, Field{key, v})
		return
	}
	s.fields[i] = Field{key, v}
}

// TopLevel reads a JSON object's fields in order, values untouched.
func TopLevel(body []byte) (Fields, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("the request isn't a JSON object")
	}
	var out Fields
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := t.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		out = append(out, Field{key, raw})
	}
	return out, nil
}

// planUnsupported are the fields OpenAI refuses on a ChatGPT plan, and service_tier, whose
// override it refuses too (developers.openai.com/siwc/token-sharing-open-source/preview-limitations).
var planUnsupported = strings.Fields(`background max_output_tokens max_tool_calls metadata moderation multi_agent
	prompt prompt_cache_retention safety_identifier temperature top_logprobs top_p truncation user service_tier`)

// ShapeChatGPTPlan makes a Responses request one a ChatGPT plan takes: never stored, always
// streamed, without the fields OpenAI refuses there, the history as a list without system
// items, and the agent's tools where OpenAI wants them (planTools). step and effort are as
// for Shape.
func ShapeChatGPTPlan(body []byte, step bool, effort string) ([]byte, error) {
	fields, err := TopLevel(body)
	if err != nil {
		return nil, err
	}
	s := &shaper{fields: fields}
	if i := s.fields.Find("stream"); i < 0 || string(s.fields[i].Raw) != "true" {
		return nil, fmt.Errorf("a ChatGPT plan only answers as a stream")
	}
	for _, k := range []string{"previous_response_id", "conversation"} { // (dropped, the model would answer without its history)
		if i := s.fields.Find(k); i >= 0 && string(s.fields[i].Raw) != "null" {
			return nil, fmt.Errorf("a ChatGPT plan keeps no conversation at OpenAI (%s)", k)
		}
		s.dropTop(k)
	}
	for _, k := range planUnsupported {
		s.dropTop(k)
	}
	if step {
		s.edit("reasoning", func(o fieldMap) {
			if effort != "" {
				s.set(o, "effort", effort)
			} else {
				s.drop(o, "effort")
			}
		})
	}
	s.put(s.fields.Find("store"), "store", json.RawMessage("false"))

	var input []json.RawMessage
	at := s.fields.Find("input")
	if at >= 0 {
		var text string
		if json.Unmarshal(s.fields[at].Raw, &text) == nil {
			b, _ := json.Marshal(map[string]string{"role": "user", "content": text})
			input = []json.RawMessage{b}
		} else if err := json.Unmarshal(s.fields[at].Raw, &input); err != nil {
			return nil, fmt.Errorf("input isn't a list")
		}
	}
	for i, raw := range input {
		var item struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &item) != nil || item.Role != "system" {
			continue
		}
		o, err := TopLevel(raw)
		if err != nil {
			return nil, err
		}
		o[o.Find("role")].Raw = json.RawMessage(`"developer"`)
		input[i] = o.JSON(len(raw))
	}
	if input, err = s.planTools(input); err != nil {
		return nil, err
	}
	if input == nil {
		return nil, fmt.Errorf("input is missing")
	}
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	s.put(at, "input", b)
	return s.fields.JSON(len(body)), nil
}

// planTools moves the agent's own (function and custom) tools from the top of the request to a
// leading additional_tools item: on a plan OpenAI takes them there or in namespaces, and calls
// to them come back unchanged. Tools OpenAI runs itself stay where they are.
func (s *shaper) planTools(input []json.RawMessage) ([]json.RawMessage, error) {
	i := s.fields.Find("tools")
	if i < 0 {
		return input, nil
	}
	var tools, own, hosted []json.RawMessage
	if err := json.Unmarshal(s.fields[i].Raw, &tools); err != nil {
		return nil, fmt.Errorf("tools isn't a list")
	}
	for _, raw := range tools {
		var t struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &t) == nil && (t.Type == "function" || t.Type == "custom") {
			own = append(own, raw)
		} else {
			hosted = append(hosted, raw)
		}
	}
	if len(hosted) == 0 {
		s.dropTop("tools")
	} else {
		b, err := json.Marshal(hosted)
		if err != nil {
			return nil, err
		}
		s.put(i, "tools", b)
	}
	if len(own) == 0 {
		return input, nil
	}
	item, err := json.Marshal(struct {
		Type  string            `json:"type"`
		Role  string            `json:"role"`
		Tools []json.RawMessage `json:"tools"`
	}{"additional_tools", "developer", own})
	if err != nil {
		return nil, err
	}
	return append([]json.RawMessage{item}, input...), nil
}
