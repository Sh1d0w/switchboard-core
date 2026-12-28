package core

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// opFake is a scripted model for Operator's tests: an OpenAI-compatible endpoint (SSE chat
// completions) or Anthropic's (SSE messages). Each request takes the next step of its script
// (a summary request, which carries no tools, takes summary instead); with none left it
// answers "Done.". It keeps every request body.
type opFake struct {
	kind string
	srv  *httptest.Server

	mu      sync.Mutex
	steps   []opStep
	loop    *opStep // answers every request once the script is done (nil: "Done.")
	summary string
	bodies  []string
	inTok   int  // the input tokens each answer reports (0: about a quarter of its bytes)
	limit   int  // it refuses a request of more bytes, as one over its context (0: none)
	noUsage bool // it reports no usage at all, as some self-hosted endpoints do
}

// opStep is one answer: text, tool calls, or nothing until release is closed (or the request
// ends).
type opStep struct {
	text    string
	calls   []opFakeCall
	release chan struct{} // hang until closed
	stop    string        // a finish reason of its own ("length")
	silent  bool          // no usage event (the fake's noUsage)
}

type opFakeCall struct{ name, args string }

func opCallOf(name string, args any) opFakeCall {
	b, _ := json.Marshal(args)
	return opFakeCall{name, string(b)}
}

func newOpFake(t *testing.T, kind string, steps ...opStep) *opFake {
	t.Helper()
	f := &opFake{kind: kind, steps: steps, summary: "SUMMARY: the user asked about their server."}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *opFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	_ = json.Unmarshal(body, &req)
	f.mu.Lock()
	f.bodies = append(f.bodies, string(body))
	n := len(f.bodies)
	if f.limit > 0 && len(body) > f.limit && len(req.Tools) > 0 {
		f.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error": {"message": "This model's maximum context length is 32000 tokens. Please reduce the length of the messages."}}`)
		return
	}
	var step opStep
	switch {
	case len(req.Tools) == 0:
		step = opStep{text: f.summary}
	case len(f.steps) > 0:
		step, f.steps = f.steps[0], f.steps[1:]
	case f.loop != nil:
		step = *f.loop
	default:
		step = opStep{text: "Done."}
	}
	in := f.inTok
	if f.noUsage {
		in = -1
	}
	f.mu.Unlock()
	if in < 0 {
		step.silent = true
	} else if in == 0 {
		in = len(body) / 4
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flush := func() {
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}
	if step.release != nil {
		flush()
		select {
		case <-step.release:
		case <-r.Context().Done():
			return
		}
	}
	if f.kind == KindAnthropic {
		f.anthropic(w, flush, n, in, step)
	} else {
		f.chat(w, flush, n, in, step)
	}
}

func (f *opFake) chat(w io.Writer, flush func(), n, in int, step opStep) {
	send := func(v map[string]any) {
		v["id"], v["object"], v["created"], v["model"] = fmt.Sprintf("c%d", n), "chat.completion.chunk", time.Now().Unix(), "m"
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flush()
	}
	choice := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	send(choice(map[string]any{"role": "assistant"}, nil))
	if step.text != "" {
		send(choice(map[string]any{"content": step.text}, nil))
	}
	for i, c := range step.calls {
		send(choice(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("call_%d_%d", n, i), "type": "function",
			"function": map[string]any{"name": c.name, "arguments": c.args}}}}, nil))
	}
	finish := "stop"
	if len(step.calls) > 0 {
		finish = "tool_calls"
	}
	if step.stop != "" {
		finish = step.stop
	}
	send(choice(map[string]any{}, finish))
	if !step.silent {
		send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": in, "completion_tokens": 20, "total_tokens": in + 20}})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flush()
}

func (f *opFake) anthropic(w io.Writer, flush func(), n, in int, step opStep) {
	send := func(typ string, v map[string]any) {
		v["type"] = typ
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
		flush()
	}
	send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%d", n), "type": "message", "role": "assistant", "model": "m",
		"content": []any{}, "stop_reason": nil, "usage": map[string]any{"input_tokens": in, "output_tokens": 1}}})
	idx := 0
	if step.text != "" {
		send("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
		send("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "text_delta", "text": step.text}})
		send("content_block_stop", map[string]any{"index": idx})
		idx++
	}
	for i, c := range step.calls {
		send("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d_%d", n, i), "name": c.name, "input": map[string]any{}}})
		send("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": c.args}})
		send("content_block_stop", map[string]any{"index": idx})
		idx++
	}
	stop := "end_turn"
	if len(step.calls) > 0 {
		stop = "tool_use"
	}
	if step.stop == "length" {
		stop = "max_tokens"
	}
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 20}})
	send("message_stop", map[string]any{})
}

// requests are the bodies the fake was sent, oldest first.
func (f *opFake) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

func (f *opFake) script(steps ...opStep) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, steps...)
}

// opSetup is an engine with Operator on a fake model, and a project with a chat.
type opSetup struct {
	e     *Engine
	fake  *opFake
	model string
	p     *store.Project
	chat  *store.Thread
}

func newOpSetup(t *testing.T, kind string, steps ...opStep) *opSetup {
	t.Helper()
	s := &opSetup{e: newTestEngine(t), fake: newOpFake(t, kind, steps...)}
	pv, err := s.e.st.CreateProvider("fake", kind, s.fake.srv.URL+"/v1", "pv-key-"+strings.Repeat("z", 16))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.SyncModels(pv.ID, []string{"m"}, nil); err != nil {
		t.Fatal(err)
	}
	s.model = pv.ID + "/m"
	yes := true
	if err := s.e.st.UpdateModelTest(s.model, func(c *store.Caps) { c.Tools = &yes }); err != nil {
		t.Fatal(err)
	}
	s.p = &store.Project{Name: "Harbor Lights", DefaultModel: s.model}
	if err := s.e.st.CreateProject(s.p); err != nil {
		t.Fatal(err)
	}
	s.chat = &store.Thread{ProjectID: s.p.ID, Kind: "chat", Title: "Booking regression tests", ModelID: s.model, Status: "idle"}
	if err := s.e.st.CreateThread(s.chat); err != nil {
		t.Fatal(err)
	}
	if _, err := s.e.SetOperatorSettings(OperatorSettingsPatch{ModelID: &s.model}); err != nil {
		t.Fatal(err)
	}
	return s
}

// conv starts a conversation (scope "" the server).
func (s *opSetup) conv(t *testing.T, scope string) *store.OpConversation {
	t.Helper()
	c, err := s.e.CreateOperatorConversation(scope, "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ask sends a message and waits for the turns it starts to end.
func (s *opSetup) ask(t *testing.T, conv, text string) {
	t.Helper()
	if err := s.e.PostOperatorMessage(conv, text, nil); err != nil {
		t.Fatal(err)
	}
	s.idle(t, conv)
}

// idle waits until a conversation has no runner.
func (s *opSetup) idle(t *testing.T, conv string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		s.e.op.mu.Lock()
		r := s.e.op.runs[conv]
		s.e.op.mu.Unlock()
		if r == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: the turn didn't end", conv)
}

// running waits until a conversation's turn is under way.
func (s *opSetup) running(t *testing.T, conv string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := s.e.st.OpConversation(conv); err == nil && c.Running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: no turn started", conv)
}

// events are a conversation's stored events, with their payloads decoded.
func (s *opSetup) events(t *testing.T, conv string) []opEv {
	t.Helper()
	evs, err := s.e.st.OpEvents(conv, store.EventsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]opEv, len(evs))
	for i, ev := range evs {
		out[i].typ, out[i].raw = ev.Type, string(ev.Payload)
		_ = json.Unmarshal(ev.Payload, &out[i].p)
	}
	return out
}

type opEv struct {
	typ string
	raw string
	p   map[string]any
}

// opOf are the events of a type.
func opOf(evs []opEv, typ string) []opEv {
	var out []opEv
	for _, ev := range evs {
		if ev.typ == typ {
			out = append(out, ev)
		}
	}
	return out
}

// opFinished is the reason the conversation's last turn ended.
func opFinished(t *testing.T, evs []opEv) opEv {
	t.Helper()
	fs := opOf(evs, "run_finished")
	if len(fs) == 0 {
		t.Fatalf("no run_finished in %v", opTypes(evs))
	}
	return fs[len(fs)-1]
}

func opTypes(evs []opEv) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = ev.typ
	}
	return out
}
