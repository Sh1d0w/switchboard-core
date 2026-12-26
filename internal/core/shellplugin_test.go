package core

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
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

// The agent's shell commands, run by OpenCode with Switchboard's plugin (as in a chat), come
// from a file (wrapCommand): `pkill -f` of a process started earlier kills that process and not
// the shell running the command, `pgrep -f` doesn't find the shell, and a pattern used again
// later in the command (which the old rewrite had to leave as written) is no different. The
// model is a stub whose first answer is that shell call.
func TestShellCommandsRunFromAFile(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	bin := needOpenCode(t)
	if _, err := exec.LookPath("pkill"); err != nil {
		t.Skip("no pkill")
	}
	pat := "zq" + "-sleeper" // (built here: no command line of the test's own holds it)
	sleeper := exec.Command("bash", "-c", "exec -a "+pat+" sleep 60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill() }()
	command := "pgrep -f " + pat + " >/dev/null && echo RUNNING; pkill -f " + pat + "; echo " + pat + " gone"

	stub, _ := runShellCall(t, bin, command, os.Environ())
	out := stub.result()
	if !strings.Contains(out, "RUNNING") || !strings.Contains(out, pat+" gone") {
		t.Fatalf("the shell call's result: %q (tool %q)", out, stub.tool)
	}
	done := make(chan error, 1)
	go func() { done <- sleeper.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pkill -f left the process running")
	}
	if left, _ := filepath.Glob("/tmp/.sb-shell-*"); len(left) > 0 {
		for _, f := range left { // (another test's or chat's may be running: only a stale one counts)
			if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) > time.Minute {
				t.Errorf("a script file was left behind: %s", f)
			}
		}
	}
}

// runShellCall has OpenCode, with Switchboard's plugin and env, run command through its shell tool.
func runShellCall(t *testing.T, bin, command string, env []string) (stub *shellCallStub, home string) {
	t.Helper()
	stub = &shellCallStub{command: command}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", "openai-compatible", srv.URL+"/v1", "")
	yes := true
	_ = e.st.SyncModels(pv.ID, []string{"m"}, map[string]store.Caps{"m": {Context: 262_000, Tools: &yes}})
	p := &store.Project{Name: "demo", DefaultModel: pv.ID + "/m", Network: "open"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: pv.ID + "/m"}
	_ = e.st.CreateThread(th)
	files, err := e.agentFiles(p, th)
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(newGateway(e, th.ID))
	t.Cleanup(gw.Close)

	home = t.TempDir()
	cfg := filepath.Join(home, ".config", "opencode")
	_ = os.MkdirAll(cfg, 0o755)
	var oc map[string]any
	if err := json.Unmarshal([]byte(files["opencode.json"]), &oc); err != nil {
		t.Fatal(err)
	}
	plugin, _ := filepath.Abs(filepath.Join("..", "..", "runner", "opencode-plugin"))
	oc["plugins"] = []map[string]string{{"package": plugin}}
	oc["provider"].(map[string]any)["sb"].(map[string]any)["options"].(map[string]any)["baseURL"] = gw.URL + "/v1"
	b, _ := json.Marshal(oc)
	_ = os.WriteFile(filepath.Join(cfg, "opencode.json"), b, 0o644)
	work := filepath.Join(home, "work")
	_ = os.MkdirAll(work, 0o755)
	env = append(slices.Clone(env),
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "NO_COLOR=1")

	c := startACP(t, bin, env, work)
	if _, err := c.request("initialize", map[string]any{"protocolVersion": 1,
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false}}); err != nil {
		t.Fatal(err)
	}
	raw, err := c.request("session/new", map[string]any{"cwd": work, "mcpServers": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw, &s)
	if _, err := c.request("session/prompt", map[string]any{"sessionId": s.SessionID,
		"prompt": []map[string]string{{"type": "text", "text": "run the check"}}}); err != nil {
		t.Fatal(err)
	}
	return stub, home
}

// A shell command gets the project's variables as they are, whatever OpenCode sets for shell
// commands: a variable a later OpenCode adds fails here and belongs in the plugin's SHELL_DEFAULTS.
func TestShellCommandsKeepTheProjectsVariables(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	bin := needOpenCode(t)
	want := map[string]string{}
	for _, k := range []string{"TERM", "NO_COLOR", "COLORTERM", "PAGER", "GIT_PAGER", "GH_PAGER", "GIT_TERMINAL_PROMPT", "DEBIAN_FRONTEND",
		"CARGO_TERM_PROGRESS_WHEN", "PIP_NO_INPUT", "PIP_PROGRESS_BAR"} {
		want[k] = "project"
	}
	env := []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range want {
		env = append(env, k+"="+v)
	}
	want["NO_COLOR"] = "1" // (runShellCall's)
	stub, home := runShellCall(t, bin, `env -0 > "$HOME/env"`, env)
	b, err := os.ReadFile(filepath.Join(home, "env"))
	if err != nil {
		t.Fatalf("%v (the call's result: %q)", err, stub.result())
	}
	own := regexp.MustCompile(`^(PATH|HOME|PWD|OLDPWD|SHLVL|_|XDG_\w+|OPENCODE\w*|AGENT|AI_AGENT|NO_PROXY|no_proxy)$`)
	got := map[string]string{}
	for _, kv := range strings.Split(strings.TrimRight(string(b), "\x00"), "\x00") {
		if k, v, _ := strings.Cut(kv, "="); !own.MatchString(k) {
			got[k] = v
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("a shell command's variables: %v, want the project's %v", got, want)
	}
}

// shellCallStub answers the agent's first step with a call of its shell tool running command,
// and the next with a text, keeping the call's result.
type shellCallStub struct {
	command string
	mu      sync.Mutex
	tool    string
	out     string
}

func (s *shellCallStub) result() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out
}

func (s *shellCallStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(body, &req)
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": "c", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	var tool string
	for _, x := range req.Tools {
		if x.Function.Name == "shell" || x.Function.Name == "bash" {
			tool = x.Function.Name
		}
	}
	answered := false
	s.mu.Lock()
	for _, m := range req.Messages {
		if m.Role == "tool" {
			answered = true
			var text string
			if json.Unmarshal(m.Content, &text) != nil {
				text = string(m.Content)
			}
			s.out = text
		}
	}
	s.tool = tool
	s.mu.Unlock()
	if tool == "" || answered {
		send(chunk(map[string]any{"role": "assistant", "content": "Done."}, nil))
		send(chunk(map[string]any{}, "stop"))
	} else {
		args, _ := json.Marshal(map[string]any{"command": s.command, "description": "Check the processes", "timeout": 60000})
		send(chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call_1", "type": "function",
			"function": map[string]any{"name": tool, "arguments": string(args)}}}}, nil))
		send(chunk(map[string]any{}, "tool_calls"))
	}
	send(map[string]any{"id": "c", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": "m", "choices": []any{},
		"usage": map[string]any{"prompt_tokens": len(body) / 4, "completion_tokens": 20, "total_tokens": len(body)/4 + 20}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}
