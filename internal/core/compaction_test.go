package core

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Compaction itself is OpenCode's, configured by agentFiles: this test drives the real
// agent through one, against a provider that records every request, and checks what the
// next request carries. It is the only way to tell "the summary replaces the messages it
// summarised" from "the summary is appended to them".

// modelReq is as much of a model request as the stub reads.
type modelReq struct {
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []json.RawMessage `json:"tools"`
}

// stubProvider answers chat completions with filler of about replyTokens, and reports
// token counts the way OpenCode counts them itself (about four bytes to a token), so its
// overflow check sees real numbers. It keeps every request body.
type stubProvider struct {
	mu          sync.Mutex
	bodies      []string
	reqs        []modelReq
	replyTokens int
}

func (s *stubProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req modelReq
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.bodies = append(s.bodies, string(body))
	s.reqs = append(s.reqs, req)
	n := len(s.bodies)
	s.mu.Unlock()

	compaction := len(req.Tools) == 0 // the summariser's own call carries no tools (1.x; 2.x when it compacts by itself)
	if r, err := parseRequest(KindCompatible, "/chat/completions", body); err == nil && (r.Compaction || r.CompactAsk) {
		compaction = true // (2.x's /compact carries the agent's tools)
	}
	text := fmt.Sprintf("Step %d. ", n) + strings.Repeat("lorem ipsum dolor sit amet consectetur adipiscing elit. ", s.replyTokens/4)
	if compaction { // (in the template OpenCode 2.x asks for, and checks)
		text = "## Objective\n- SUMMARY of the conversation so far.\n\n## Requirements\n- (none)\n\n## Decisions\n- (none)\n\n" +
			"## Work State\n### Completed\n- (none)\n\n### Active\n- (none)\n\n### Blocked\n- (none)\n\n## Next Move\n1. (none)\n\n" +
			"## Relevant Files\n(none)\n\n## Important Context\n- (none)\n"
	}
	in := len(body) / 4
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	base := map[string]any{"id": fmt.Sprintf("c%d", n), "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": "m"}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	send(with(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}}}}))
	for len(text) > 0 {
		cut := min(2000, len(text))
		send(with(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text[:cut]}}}}))
		text = text[cut:]
	}
	send(with(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}}))
	send(with(map[string]any{"choices": []any{}, "usage": map[string]any{
		"prompt_tokens": in, "completion_tokens": s.replyTokens, "total_tokens": in + s.replyTokens}}))
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// agentStepsAfter returns the requests with tools (the agent's own steps) from index i on.
func (s *stubProvider) agentStepsAfter(i int) []modelReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []modelReq
	for ; i < len(s.reqs); i++ {
		if len(s.reqs[i].Tools) > 0 {
			out = append(out, s.reqs[i])
		}
	}
	return out
}

// firstCompaction is the index of the summariser's call, or -1.
func (s *stubProvider) firstCompaction() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.reqs {
		if len(r.Tools) == 0 && len(r.Messages) > 0 {
			return i
		}
	}
	return -1
}

func needOpenCode(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip("opencode is not installed")
	}
	// the chats run the version the base image pins: another one compacts differently
	df, err := os.ReadFile(filepath.Join("..", "..", "images", "base", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`ARG OPENCODE=([0-9][0-9.]*)`).FindSubmatch(df)
	if m == nil {
		t.Fatal("the base image pins no OpenCode version")
	}
	out, _ := exec.Command(p, "--version").Output()
	if f := strings.Fields(string(out)); len(f) == 0 || strings.TrimPrefix(f[len(f)-1], "v") != string(m[1]) {
		t.Skipf("opencode on PATH is %q, the chats run %s (put that one first on PATH)", strings.TrimSpace(string(out)), m[1])
	}
	return p
}

// openCodeHome sets up a home for the pinned OpenCode as a chat's container has it: the
// chat's own config (a coordinator's, with a 64k model), with the stub in place of the
// gateway. It returns the binary, the environment to run it in, and its work directory.
func openCodeHome(t *testing.T, stub *stubProvider) (bin string, env []string, work string) {
	t.Helper()
	return openCodeHomeFor(t, stub, false)
}

// openCodeHomeFor is openCodeHome for a coordinator, or for one of its working agents.
func openCodeHomeFor(t *testing.T, stub *stubProvider, agent bool) (bin string, env []string, work string) {
	t.Helper()
	bin = needOpenCode(t)
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)

	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", "openai-compatible", srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"m"}, map[string]store.Caps{"m": {Context: 64_000}})
	p := &store.Project{Name: "demo", DefaultModel: pv.ID + "/m"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/m"}
	_ = e.st.CreateThread(lead)
	chat := lead
	if agent {
		chat = &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: lead.ID, ModelID: pv.ID + "/m"}
		_ = e.st.CreateThread(chat)
	}
	files, err := e.agentFiles(p, chat)
	if err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	cfg := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	// the chat's own config, with the stub in place of the gateway and no plugin or MCP
	// server (they need the runner): the agent's built-in tools are enough for a step
	var oc map[string]any
	if err := json.Unmarshal([]byte(files["opencode.json"]), &oc); err != nil {
		t.Fatal(err)
	}
	delete(oc, "plugins")
	oc["provider"].(map[string]any)["sb"].(map[string]any)["options"].(map[string]any)["baseURL"] = srv.URL + "/v1"
	b, _ := json.Marshal(oc)
	if err := os.WriteFile(filepath.Join(cfg, "opencode.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "AGENTS.md"), []byte(files["AGENTS.md"]), 0o644); err != nil {
		t.Fatal(err)
	}

	work = filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	env = append(os.Environ(),
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"OPENCODE_DISABLE_MODELS_FETCH=1", "NO_COLOR=1")
	return bin, env, work
}

// TestCompactionReplacesTheSummarisedMessages: after a compaction, the conversation sent
// to the model holds the summary and the recent turns it kept, and no longer holds the
// messages the summary stands for.
func TestCompactionReplacesTheSummarisedMessages(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	stub := &stubProvider{replyTokens: 6000}
	bin, env, work := openCodeHome(t, stub)
	// Each turn is a marker only that turn carries, so what a request still holds is plain.
	marker := func(i int) string { return fmt.Sprintf("MARKERX%02d", i) }
	run := func(i int) {
		t.Helper()
		args := []string{"run", "Turn " + marker(i) + ": carry on."}
		if i > 0 {
			args = []string{"run", "-c", "Turn " + marker(i) + ": carry on."}
		}
		cmd := exec.Command(bin, args...)
		cmd.Dir, cmd.Env = work, env
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		if err := cmd.Run(); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}
	const turns = 12
	var compactedAfter = -1
	for i := 0; i < turns; i++ {
		run(i)
		if compactedAfter = stub.firstCompaction(); compactedAfter >= 0 {
			break
		}
	}
	if compactedAfter < 0 {
		t.Fatalf("no compaction in %d turns (%d requests)", turns, len(stub.bodies))
	}
	// the gateway tells the summariser's request from the agent's (context_compacted is
	// reported from it): the real OpenCode's request, not a fixture of what it once sent
	stub.mu.Lock()
	summariser := stub.bodies[compactedAfter]
	stub.mu.Unlock()
	if r, err := parseRequest(KindCompatible, "/chat/completions", []byte(summariser)); err != nil || !r.Compaction {
		last := ""
		if req := stub.reqs[compactedAfter]; len(req.Messages) > 0 {
			last = string(req.Messages[len(req.Messages)-1].Content)
		}
		t.Errorf("the gateway doesn't take OpenCode's compaction request for one (%v); its last message starts %.200q", err, last)
	}
	steps := stub.agentStepsAfter(compactedAfter)
	if len(steps) == 0 { // the turn after the compaction has not been sent yet
		run(turns)
		steps = stub.agentStepsAfter(compactedAfter)
	}
	if len(steps) == 0 {
		t.Fatal("no agent step after the compaction")
	}
	after := steps[0]
	text := func(r modelReq) string {
		var b strings.Builder
		for _, m := range r.Messages {
			b.Write(m.Content)
		}
		return b.String()
	}(after)

	// the summary is there, in place of what it summarised
	if !strings.Contains(text, "SUMMARY of the conversation so far") {
		t.Error("the step after a compaction carries no summary")
	}
	// the first turns were summarised: their markers must be gone
	var kept, dropped []string
	for i := 0; i < turns; i++ {
		if strings.Contains(text, marker(i)) {
			kept = append(kept, marker(i))
		} else {
			dropped = append(dropped, marker(i))
		}
	}
	if len(dropped) == 0 {
		t.Errorf("the summary was added to the conversation, not put in its place: every turn is still there (%v)", kept)
	}
	if !strings.Contains(text, marker(0)) {
		t.Logf("turns kept verbatim after the compaction: %v (summarised: %v)", kept, dropped)
	} else {
		t.Errorf("the first turn (%s) survived a compaction that summarised it", marker(0))
	}
	// and the conversation really did shrink
	stub.mu.Lock()
	before, afterLen := len(stub.bodies[compactedAfter-1]), 0
	for i := compactedAfter + 1; i < len(stub.bodies); i++ {
		if len(stub.reqs[i].Tools) > 0 {
			afterLen = len(stub.bodies[i])
			break
		}
	}
	stub.mu.Unlock()
	if afterLen == 0 || afterLen >= before {
		t.Errorf("request before the compaction %d bytes, after %d: it did not shrink", before, afterLen)
	}
	t.Logf("request before the compaction %d bytes, after %d", before, afterLen)
}

// TestAgentToolsOnOpenCode: a working agent's config, on the pinned OpenCode, gives its model
// the shell, file and todo tools, and none of OpenCode's own that Switchboard serves itself
// or can't see (chatPermissions): sub-agents, Code Mode, its scheduler, questions, search.
func TestAgentToolsOnOpenCode(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	stub := &stubProvider{replyTokens: 20}
	bin, env, work := openCodeHomeFor(t, stub, true)
	cmd := exec.Command(bin, "run", "hello")
	cmd.Dir, cmd.Env = work, env
	var eb strings.Builder
	cmd.Stdout, cmd.Stderr = io.Discard, &eb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v\n%s", err, eb.String())
	}
	steps := stub.agentStepsAfter(0)
	if len(steps) == 0 {
		t.Fatal("no step reached the model")
	}
	var sent []string
	for _, raw := range steps[0].Tools {
		var tl struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		_ = json.Unmarshal(raw, &tl)
		sent = append(sent, tl.Function.Name)
	}
	t.Logf("%d tools: %s", len(sent), strings.Join(sent, " "))
	shell := slices.Contains(sent, "shell")
	if !shell {
		t.Error("the agent has no shell")
	}
	for _, n := range []string{"read", "edit", "write", "glob", "grep", "todowrite", "webfetch"} {
		if !slices.Contains(sent, n) && !(n == "write" && slices.Contains(sent, "apply_patch")) {
			t.Errorf("the agent isn't sent %s", n)
		}
	}
	for _, n := range sent { // (opencode_worktree_remove goes with edit: chatPermissions)
		if slices.Contains([]string{"task", "subagent", "skill", "question", "websearch", "execute"}, n) ||
			strings.HasPrefix(n, "opencode_") && n != "opencode_worktree_remove" || strings.HasPrefix(n, "automation_") {
			t.Errorf("the agent is sent %s", n)
		}
	}
}
