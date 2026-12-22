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

func (s *skillStub) stepsSince(i int) [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.steps[i:])
}

// The real agent (the pinned OpenCode) with the real MCP bridge (runner/mcp.ts) on the chat's
// control API: a skill-gated tool isn't sent to the model until the agent loads its skill,
// and is sent from the very next step; a /name skill's tool is there from its prompt's first
// step, once the runner syncs the list before the prompt (main.ts sendPrompt).
func TestSkillToolsReachModel(t *testing.T) {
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
	b, _ := json.Marshal(oc)
	_ = os.WriteFile(filepath.Join(cfg, "opencode.json"), b, 0o644)
	work := filepath.Join(home, "work")
	_ = os.MkdirAll(work, 0o755)
	toolsSock := filepath.Join(home, "tools.sock")
	env := append(os.Environ(),
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "NO_COLOR=1")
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
