package core

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
)

// tokenUsage is one model response's tokens (llm.Usage: the model client reads them the same
// way).
type tokenUsage = llm.Usage

// meter passes a model response through unchanged while reading the vendor's usage report
// from it: the JSON body, or the events of a stream (taking the largest value each field
// reaches, since vendors repeat or grow it event by event). done gets the total when the
// body ends.
type meter struct {
	io.ReadCloser
	sse      bool
	overflow bool // a body too large to read the usage from
	// captureText keeps the text the model wrote (a compaction's summary) in text.
	captureText bool
	text        strings.Builder
	line, body  bytes.Buffer
	raw         tokenUsage // as the vendor counts
	done        func(tokenUsage, timing)
	once        sync.Once
	t           timing
	clock       func() time.Time // time.Now when nil (tests set it)
	// errCode is the code of an error the vendor sent inside a response that had already
	// started (OpenRouter streams {"error": {"code": 429, …}} with HTTP 200), 0 when none
	errCode int
	// onEvent sees each event before it is passed on (nil: nobody asks)
	onEvent func(map[string]any)
}

// timing is when a stream's request started and its first and last output tokens arrived
// (text, reasoning or a tool call: not the role chunk a server may send before prefill),
// how many events carried output, and whether any carried reasoning (a vendor may count
// reasoning it never streams). A plain response's first token is its first byte.
type timing struct {
	start, first, last time.Time
	chunks             int64
	reasoning          bool
}

const meterBodyCap = 4 << 20

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	if n > 0 && !m.sse && m.t.first.IsZero() {
		m.t.first = m.now()
	}
	m.feed(p[:n])
	if err == io.EOF {
		m.finish()
	}
	return n, err
}

func (m *meter) Close() error {
	m.finish()
	return m.ReadCloser.Close()
}

func (m *meter) feed(b []byte) {
	if !m.sse {
		if m.overflow || m.body.Len()+len(b) > meterBodyCap {
			m.overflow = true
			m.body.Reset()
			return
		}
		m.body.Write(b)
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if m.line.Len()+len(b) <= meterBodyCap {
				m.line.Write(b)
			}
			return
		}
		m.line.Write(b[:i])
		m.event(m.line.Bytes())
		m.line.Reset()
		b = b[i+1:]
	}
}

func (m *meter) event(line []byte) {
	if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
		m.parse(data)
	}
}

func (m *meter) parse(b []byte) {
	var v any
	if json.Unmarshal(b, &v) == nil {
		m.walk(v)
		if ev, ok := v.(map[string]any); ok && m.onEvent != nil {
			m.onEvent(ev)
		}
		if m.captureText && m.text.Len() < 256<<10 {
			m.text.WriteString(modelText(v, m.sse))
		}
		if out, reasoning := streamed(v); m.sse && out {
			now := m.now()
			if m.t.first.IsZero() {
				m.t.first = now
			}
			m.t.last = now
			m.t.chunks++
			m.t.reasoning = m.t.reasoning || reasoning
		}
	}
}

func (m *meter) now() time.Time {
	if m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

// streamed is whether a stream event carries tokens the model wrote (text, reasoning or a
// tool call's arguments, in any of the vendors' formats), and whether they're reasoning.
func streamed(v any) (out, reasoning bool) {
	x, _ := v.(map[string]any)
	list := func(v any) []any { l, _ := v.([]any); return l }
	obj := func(v any) map[string]any { o, _ := v.(map[string]any); return o }
	str := func(v any) bool { s, _ := v.(string); return s != "" }
	for _, c := range list(x["choices"]) { // OpenAI-style chat completions
		d := obj(obj(c)["delta"])
		if str(d["reasoning_content"]) || str(d["reasoning"]) {
			return true, true
		}
		if str(d["content"]) || str(d["refusal"]) || len(list(d["tool_calls"])) > 0 {
			return true, false
		}
		for _, p := range list(d["content"]) { // Mistral: a list of text and thinking parts
			if obj(p)["type"] == "thinking" {
				return true, true
			}
			out = out || str(obj(p)["text"])
		}
	}
	for _, c := range list(x["candidates"]) { // Google
		for _, p := range list(obj(obj(c)["content"])["parts"]) {
			if str(obj(p)["text"]) || obj(p)["functionCall"] != nil {
				out, reasoning = true, reasoning || obj(p)["thought"] == true
			}
		}
	}
	switch typ, _ := x["type"].(string); {
	case typ == "content_block_delta": // Anthropic
		return true, obj(x["delta"])["type"] == "thinking_delta"
	case strings.HasPrefix(typ, "response.") && strings.HasSuffix(typ, ".delta"): // OpenAI Responses
		return true, strings.Contains(typ, "reasoning")
	}
	return out, reasoning
}

// modelText is the text a model wrote in one response (or, streaming, one event), in any
// of the vendors' formats.
func modelText(v any, delta bool) string {
	x, _ := v.(map[string]any)
	var out strings.Builder
	str := func(v any) { s, _ := v.(string); out.WriteString(s) }
	list := func(v any) []any { l, _ := v.([]any); return l }
	obj := func(v any) map[string]any { o, _ := v.(map[string]any); return o }
	for _, c := range list(x["choices"]) { // OpenAI-style chat completions
		if delta {
			str(obj(obj(c)["delta"])["content"])
		} else {
			str(obj(obj(c)["message"])["content"])
		}
	}
	for _, c := range list(x["candidates"]) { // Google
		for _, p := range list(obj(obj(c)["content"])["parts"]) {
			str(obj(p)["text"])
		}
	}
	switch x["type"] {
	case "content_block_delta": // Anthropic stream
		str(obj(x["delta"])["text"])
	case "response.output_text.delta": // OpenAI Responses stream
		str(x["delta"])
	}
	if !delta {
		for _, b := range list(x["content"]) { // Anthropic message
			str(obj(b)["text"])
		}
		for _, o := range list(x["output"]) { // OpenAI Responses
			for _, c := range list(obj(o)["content"]) {
				str(obj(c)["text"])
			}
		}
	}
	return out.String()
}

// walk reads an error the vendor sent after the response began, and the usage objects
// (llm.Usage.Read says where vendors put them).
func (m *meter) walk(v any) {
	if x, ok := v.(map[string]any); ok {
		if e, ok := x["error"].(map[string]any); ok { // an error after the response began
			if c, ok := e["code"].(float64); ok && c >= 400 && c < 600 {
				m.errCode = int(c)
			}
		}
	}
	m.raw.Read(v)
}

func (m *meter) finish() {
	m.once.Do(func() {
		if m.sse {
			m.event(m.line.Bytes())
		} else if !m.overflow {
			m.parse(m.body.Bytes())
		}
		m.done(m.raw, m.t)
	})
}
