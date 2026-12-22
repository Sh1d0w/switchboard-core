package core

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/claudecode"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// skillStub is a model whose first step of each prompt loads a skill (callSkill, when set)
// and then answers; it keeps the tools each agent step was sent.
type skillStub struct {
	mu        sync.Mutex
	steps     [][]string
	callSkill string
}

func (s *skillStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		s.anthropic(w, r, body)
		return
	}
	tools := reqToolNames(body)
	var req modelReq
	_ = json.Unmarshal(body, &req)
	s.mu.Lock()
	call := ""
	if len(tools) > 0 {
		s.steps = append(s.steps, tools)
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" && s.callSkill != "" {
			call = s.callSkill
		}
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	if call != "" {
		args, _ := json.Marshal(map[string]string{"name": call})
		chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "c1", "type": "function",
			"function": map[string]any{"name": "switchboard_skill", "arguments": string(args)}}}}, nil)
		chunk(map[string]any{}, "tool_calls")
	} else {
		chunk(map[string]any{"role": "assistant", "content": "done"}, nil)
		chunk(map[string]any{}, "stop")
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// anthropic is the same model on Anthropic's Messages API, as Claude Code (the Claude
// subscription's Claude Agent provider) calls it; tool names lose Claude Code's MCP prefix.
func (s *skillStub) anthropic(w http.ResponseWriter, r *http.Request, body []byte) {
	if strings.HasSuffix(r.URL.Path, "/count_tokens") {
		fmt.Fprint(w, `{"input_tokens":10}`)
		return
	}
	var req struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	var tools []string
	prefixed := ""
	for _, tl := range req.Tools {
		n := tl.Name
		if i := strings.LastIndex(n, "__"); i >= 0 {
			n = n[i+2:]
		}
		if n == "switchboard_skill" {
			prefixed = tl.Name
		}
		tools = append(tools, n)
	}
	s.mu.Lock()
	call := ""
	if len(tools) > 0 {
		s.steps = append(s.steps, tools)
		if n := len(req.Messages); n > 0 && !strings.Contains(string(req.Messages[n-1].Content), "tool_result") && s.callSkill != "" {
			call = s.callSkill
		}
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	ev := func(name string, v map[string]any) {
		v["type"] = name
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
	}
	ev("message_start", map[string]any{"message": map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-sonnet-5-5",
		"content": []any{}, "stop_reason": nil, "usage": map[string]int{"input_tokens": 10, "output_tokens": 1}}})
	stop := "end_turn"
	if call != "" {
		args, _ := json.Marshal(map[string]string{"name": call})
		ev("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": prefixed, "input": map[string]any{}}})
		ev("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(args)}})
		stop = "tool_use"
	} else {
		ev("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		ev("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": "done"}})
	}
	ev("content_block_stop", map[string]any{"index": 0})
	ev("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 1}})
	ev("message_stop", map[string]any{})
}

func (s *skillStub) stepsSince(i int) [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.steps[i:])
}

// The real agent (the pinned OpenCode) with the real MCP bridge (runner/mcp.ts) on the chat's
// control API: a skill-gated tool isn't sent to the model until the agent loads its skill,
// and is sent from the very next step; a /name skill's tool is there from its prompt's first
// step, once the runner syncs the list before the prompt (main.ts sendPrompt).
func TestSkillToolsReachModel(t *testing.T) { skillToolsReachModel(t, false) }

// With a Claude subscription, OpenCode's Claude Agent provider runs the pinned Claude Code as
// the model, which takes the tool list once per prompt: so its chats get the gated tools from
// the first step (relistsTools).
func TestSkillToolsReachClaudeCode(t *testing.T) {
	if _, err := os.Stat(claudecode.Binary); err != nil {
		t.Skip("Claude Code is not installed")
	}
	skillToolsReachModel(t, true)
}

func skillToolsReachModel(t *testing.T, claude bool) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	bin := needOpenCode(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	stub := &skillStub{callSkill: "graphics"}
	llm := httptest.NewServer(stub)
	t.Cleanup(llm.Close)

	m := newMcpEnv(t)
	e, th := m.e, m.th
	if claude {
		_, th = claudeSubChat(t, e, "https://api.anthropic.com/v1", "sk-ant-oat01-x", "open")
	}
	rt := &threadRT{id: th.ID}
	rt.ctl = e.ctlHandler(rt)
	home := t.TempDir()
	sockDir := filepath.Join(home, "sock")
	_ = os.MkdirAll(sockDir, 0o755)
	ln, err := net.Listen("unix", filepath.Join(sockDir, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ctlSrv := &http.Server{Handler: rt.ctl}
	go func() { _ = ctlSrv.Serve(ln) }()
	t.Cleanup(func() { _ = ctlSrv.Close() })

	cfg := filepath.Join(home, ".config", "opencode")
	_ = os.MkdirAll(cfg, 0o755)
	oc := map[string]any{
		"$schema": "https://opencode.ai/config.json", "model": "fake/m", "small_model": "fake/m",
		"provider": map[string]any{"fake": map[string]any{"npm": "@ai-sdk/openai-compatible", "name": "fake",
			"options": map[string]any{"baseURL": llm.URL + "/v1", "apiKey": "x"},
			"models":  map[string]any{"m": map[string]any{"name": "m", "tool_call": true}}}},
		"permission": map[string]string{"*": "allow", "execute": "deny", "task": "deny", "skill": "deny"},
	}
	if claude {
		oc["model"], oc["small_model"] = "claude-agent/claude-sonnet-5-5", "claude-agent/claude-sonnet-5-5"
		oc["provider"] = map[string]any{"claude-agent": map[string]any{"options": map[string]any{"baseURL": llm.URL},
			"models": map[string]any{"claude-sonnet-5-5": map[string]any{"name": "claude-sonnet-5-5", "tool_call": true}}}}
	}
	b, _ := json.Marshal(oc)
	_ = os.WriteFile(filepath.Join(cfg, "opencode.json"), b, 0o644)
	work := filepath.Join(home, "work")
	_ = os.MkdirAll(work, 0o755)
	toolsSock := filepath.Join(home, "tools.sock")
	env := append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SB_") }), // (not this shell's runner: a consult's SB_GUEST)
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "NO_COLOR=1")
	if claude {
		env = append(env, claudeSubEnv()...)
	}
	runner, _ := filepath.Abs(filepath.Join("..", "..", "runner"))
	mcp := []any{map[string]any{"name": "switchboard", "command": node, "args": []string{filepath.Join(runner, "mcp.ts")},
		"env": []any{
			map[string]string{"name": "SB_SOCK_DIR", "value": sockDir},
			map[string]string{"name": "SB_WORK_DIR", "value": work},
			map[string]string{"name": "SB_RUNNER_FLUSH", "value": filepath.Join(home, "flush.sock")},
			map[string]string{"name": "SB_RUNNER_TOOLS", "value": toolsSock},
		}}}

	c := startACP(t, bin, env, work)
	if _, err := c.request("initialize", map[string]any{"protocolVersion": 1,
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false}}); err != nil {
		t.Fatal(err)
	}
	raw, err := c.request("session/new", map[string]any{"cwd": work, "mcpServers": mcp})
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw, &s)
	prompt := func(text string) [][]string {
		t.Helper()
		from := len(stub.stepsSince(0))
		if _, err := c.request("session/prompt", map[string]any{"sessionId": s.SessionID,
			"prompt": []map[string]string{{"type": "text", "text": text}}}); err != nil {
			t.Fatal(err)
		}
		return stub.stepsSince(from)
	}

	if claude {
		steps := prompt("make a social card")
		if len(steps) == 0 || !slices.Contains(steps[0], "switchboard_graphic") || !slices.Contains(steps[0], "switchboard_design_kit") {
			t.Errorf("Claude Code's first step: %v", steps)
		}
		return
	}
	// the agent loads graphics: its first step had no switchboard_graphic, its next one has
	steps := prompt("make a social card")
	if len(steps) < 2 {
		t.Fatalf("%d steps", len(steps))
	}
	if !slices.Contains(steps[0], "switchboard_skill") || slices.Contains(steps[0], "switchboard_graphic") {
		t.Errorf("first step: %v", steps[0])
	}
	if !slices.Contains(steps[1], "switchboard_graphic") || slices.Contains(steps[1], "switchboard_design_kit") {
		t.Errorf("the step after loading graphics: %v", steps[1])
	}
	t.Logf("before: %d tools, after: %d", len(steps[0]), len(steps[1]))

	// the user's /design-canvas: handed over by /next, synced by the runner, there from the first step
	stub.mu.Lock()
	stub.callSkill = ""
	stub.mu.Unlock()
	body, _ := e.expandSlash(th.ProjectID, "/design-canvas a settings screen")
	_ = e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: body})
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
	var cmd Command
	if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil || cmd.Type != "prompt" {
		t.Fatalf("/next: %d %s", rec.Code, rec.Body)
	}
	sync := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
		`import { syncTools } from "./toolsync.ts"; console.log(await syncTools(process.argv[1]));`, toolsSock)
	sync.Dir = runner
	if out, err := sync.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "true" {
		t.Fatalf("syncTools: %v %s", err, out)
	}
	steps = prompt(cmd.Text)
	if len(steps) == 0 || !slices.Contains(steps[0], "switchboard_design_kit") {
		t.Errorf("the /design-canvas prompt's first step: %v", steps)
	}
}
