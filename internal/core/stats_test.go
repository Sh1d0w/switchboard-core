package core

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"testing"
	"time"
)

// fakeStream is a model server's stream on a fake clock: each event arrives at its time.
type fakeStream struct {
	now    *time.Time
	start  time.Time
	events []fakeEvent
}

type fakeEvent struct {
	at   time.Duration
	data string
}

func (f *fakeStream) Read(p []byte) (int, error) {
	if len(f.events) == 0 {
		return 0, io.EOF
	}
	ev := f.events[0]
	f.events = f.events[1:]
	*f.now = f.start.Add(ev.at)
	return copy(p, "data: "+ev.data+"\n\n"), nil
}

func (f *fakeStream) Close() error { return nil }

// compatStream is an OpenAI-compatible reasoning model's stream as the server logs it: the
// role chunk at once, prefill (ending with the first token), then the other tokens over
// decode (reasoning, then text), then the usage chunk (left out when usage is false).
func compatStream(prefill, decode time.Duration, gen int, usage bool) []fakeEvent {
	evs := []fakeEvent{{0, `{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`}}
	for i := range gen {
		field := "reasoning_content"
		if i >= gen/2 {
			field = "content"
		}
		d, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]string{field: "tok"}}}})
		evs = append(evs, fakeEvent{prefill + decode*time.Duration(i)/time.Duration(max(1, gen-1)), string(d)})
	}
	end := prefill + decode
	evs = append(evs, fakeEvent{end, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`})
	if usage {
		evs = append(evs, fakeEvent{end, fmt.Sprintf(`{"choices":[],"usage":{"prompt_tokens":140000,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":139000}}}`, gen)})
	}
	return append(evs, fakeEvent{end, "[DONE]"})
}

// step runs one stream through the gateway's meter and returns its usage and timing.
func step(t *testing.T, evs []fakeEvent) (tokenUsage, timing) {
	t.Helper()
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	now := start
	var u tokenUsage
	var tm timing
	m := &meter{ReadCloser: &fakeStream{now: &now, start: start, events: evs}, sse: true, t: timing{start: start}, clock: func() time.Time { return now }}
	m.done = func(gu tokenUsage, gt timing) { u, tm = gu, gt }
	if _, err := io.Copy(io.Discard, m); err != nil {
		t.Fatal(err)
	}
	m.Close()
	return u, tm
}

func near(got, want, pct float64) bool { return math.Abs(got-want) <= want*pct/100 }

// The chat reads the speed the server reports for decoding, not one that counts prefill:
// these are a reasoning model's steps as its server logged them.
func TestChatSpeedIsDecodeSpeed(t *testing.T) {
	steps := []struct {
		prefill, decode time.Duration
		gen             int
		server          float64 // the server's tok/s for this step
		want            float64 // the chat's speed after it
	}{
		{187 * time.Millisecond, 120 * time.Millisecond, 53, 433.6, 433.6}, // alone: its own decode speed
		{182 * time.Millisecond, 9811 * time.Millisecond, 2289, 233.2, 234},
		{244 * time.Millisecond, 4518 * time.Millisecond, 1062, 234.9, 234},
		// a short tool call after a long prefill: 65 / (0.463 + 0.180) s ≈ 101 tok/s counting
		// from the first byte; its decode, weighted by its few tokens, barely moves the speed
		{463 * time.Millisecond, 180 * time.Millisecond, 65, 356.1, 236},
		{211 * time.Millisecond, 5596 * time.Millisecond, 1318, 235.3, 237},
	}
	var recent []decode
	var tps float64
	for i, s := range steps {
		u, tm := step(t, compatStream(s.prefill, s.decode, s.gen, true))
		if u.output != int64(s.gen) {
			t.Fatalf("step %d: output %d, want %d", i, u.output, s.gen)
		}
		if got := tm.first.Sub(tm.start); got != s.prefill {
			t.Errorf("step %d: first token after %v, want the end of prefill", i, got)
		}
		recent, tps = decodeSpeed(recent, u, tm)
		if !near(tps, s.want, 3) {
			t.Errorf("step %d (server %.1f tok/s): chat shows %.1f tok/s, want about %.0f", i, s.server, tps, s.want)
		}
	}
}

func TestChatSpeedWithoutUsage(t *testing.T) {
	// no usage chunk: tokens are counted by the events that carried output
	u, tm := step(t, compatStream(300*time.Millisecond, 4*time.Second, 1000, false))
	if u.output != 0 || tm.chunks != 1000 {
		t.Fatalf("output %d, chunks %d; want 0 and 1000", u.output, tm.chunks)
	}
	if _, tps := decodeSpeed(nil, u, tm); !near(tps, 250, 3) {
		t.Errorf("speed %.1f tok/s, want about 250", tps)
	}
}

func TestChatSpeedSkipsUnmeasurableSteps(t *testing.T) {
	u, tm := step(t, compatStream(200*time.Millisecond, 2*time.Second, 500, true))
	recent, tps := decodeSpeed(nil, u, tm)
	for name, evs := range map[string][]fakeEvent{
		"a tool call in one event": {
			{0, `{"choices":[{"delta":{"role":"assistant"}}]}`},
			{time.Second, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"bash","arguments":"{\"cmd\":\"ls -la\"}"}}]}}]}`},
			{time.Second, `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":40}}`},
		},
		"a few tokens":     compatStream(200*time.Millisecond, 2*time.Second, 10, true),
		"no output at all": {{0, `{"choices":[{"delta":{"role":"assistant"}}]}`}, {time.Second, "[DONE]"}},
	} {
		u, tm := step(t, evs)
		_, got := decodeSpeed(recent, u, tm)
		if got != tps {
			t.Errorf("%s: speed %v, want it unchanged at %v", name, got, tps)
		}
	}
	if _, err := json.Marshal(ChatStats{TPS: tps}); err != nil {
		t.Fatal(err)
	}
}

// Reasoning a vendor counts in its usage but doesn't stream isn't decoded in the time the
// stream shows: it's left out, or, when the usage doesn't say how much it was, the step is.
func TestChatSpeedHiddenReasoning(t *testing.T) {
	// 60 visible tokens streamed over 295 ms after the hidden ones: about 200 tok/s
	visible := func(gen int, event func(i int) string, usage string) []fakeEvent {
		evs := []fakeEvent{}
		for i := range gen {
			evs = append(evs, fakeEvent{3*time.Second + 295*time.Millisecond*time.Duration(i)/time.Duration(gen-1), event(i)})
		}
		return append(evs, fakeEvent{3295 * time.Millisecond, usage})
	}
	for name, c := range map[string]struct {
		evs  []fakeEvent
		want float64 // 0: the step isn't measured
	}{
		"OpenAI chat completions": {visible(60, func(int) string { return `{"choices":[{"delta":{"content":"tok"}}]}` },
			`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":2060,"completion_tokens_details":{"reasoning_tokens":2000}}}`), 203},
		"OpenAI Responses": {visible(60, func(int) string { return `{"type":"response.output_text.delta","delta":"tok"}` },
			`{"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":2060,"output_tokens_details":{"reasoning_tokens":2000}}}}`), 203},
		"Google, two tokens a chunk": {visible(30, func(int) string { return `{"candidates":[{"content":{"parts":[{"text":"to ken"}]}}]}` },
			`{"candidates":[{"content":{"parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":60,"thoughtsTokenCount":1500}}`), 203},
		"Anthropic, thinking omitted": {visible(10, func(int) string { return `{"type":"content_block_delta","delta":{"type":"text_delta","text":"tok"}}` },
			`{"type":"message_delta","usage":{"output_tokens":3060}}`), 0},
	} {
		u, tm := step(t, c.evs)
		if _, tps := decodeSpeed(nil, u, tm); c.want == 0 && tps != 0 || c.want != 0 && !near(tps, c.want, 3) {
			t.Errorf("%s: speed %.1f tok/s, want %v", name, tps, c.want)
		}
	}
	// streamed reasoning counts: it was decoded in the time shown
	evs := compatStream(200*time.Millisecond, 2*time.Second, 500, false)
	evs[len(evs)-1] = fakeEvent{2200 * time.Millisecond, `{"choices":[],"usage":{"completion_tokens":500,"completion_tokens_details":{"reasoning_tokens":250}}}`}
	u, tm := step(t, evs)
	if _, tps := decodeSpeed(nil, u, tm); !near(tps, 250, 3) {
		t.Errorf("streamed reasoning: speed %.1f tok/s, want about 250", tps)
	}
}

// A plain (not streamed) response's first token is its first byte; it has no decode speed.
func TestPlainResponseTiming(t *testing.T) {
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	now := start
	f := &fakeStream{now: &now, start: start, events: []fakeEvent{{1500 * time.Millisecond, ""}}}
	var u tokenUsage
	var tm timing
	m := &meter{ReadCloser: f, t: timing{start: start}, clock: func() time.Time { return now }}
	m.done = func(gu tokenUsage, gt timing) { u, tm = gu, gt }
	io.Copy(io.Discard, m)
	if got := tm.first.Sub(tm.start); got != 1500*time.Millisecond {
		t.Errorf("first byte after %v, want 1.5s", got)
	}
	if _, tps := decodeSpeed(nil, u, tm); tps != 0 {
		t.Errorf("speed %v, want none", tps)
	}
}

// Each vendor's stream: its output events are timed, the rest aren't, and reasoning is told
// from the rest.
func TestStreamed(t *testing.T) {
	const none, text, reasoning = 0, 1, 2
	for data, want := range map[string]int{
		`{"choices":[{"delta":{"role":"assistant","content":""}}]}`:                                          none,
		`{"choices":[{"delta":{"content":"hi"}}]}`:                                                           text,
		`{"choices":[{"delta":{"reasoning_content":"hm"}}]}`:                                                 reasoning,
		`{"choices":[{"delta":{"reasoning":"hm"}}]}`:                                                         reasoning,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}]}`:                  text,
		`{"choices":[{"delta":{"content":[{"type":"text","text":"hi"}]}}]}`:                                  text,
		`{"choices":[{"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"hm"}]}]}}]}`: reasoning,
		`{"choices":[],"usage":{"completion_tokens":5}}`:                                                     none,
		`{"type":"message_start","message":{"usage":{"input_tokens":5}}}`:                                    none,
		`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hm"}}`:                   reasoning,
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`:                           text,
		`{"type":"response.created","response":{}}`:                                                          none,
		`{"type":"response.reasoning_summary_text.delta","delta":"hm"}`:                                      reasoning,
		`{"type":"response.output_text.delta","delta":"hi"}`:                                                 text,
		`{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`:                                             text,
		`{"candidates":[{"content":{"parts":[{"text":"hm","thought":true}]}}]}`:                              reasoning,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"ls","args":{}}}]}}]}`:                  text,
		`{"candidates":[{"content":{"parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":5}}`:        none,
	} {
		var v any
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			t.Fatal(err)
		}
		out, r := streamed(v)
		got := none
		if r {
			got = reasoning
		} else if out {
			got = text
		}
		if got != want {
			t.Errorf("streamed(%s) = %d, want %d", data, got, want)
		}
	}
}
