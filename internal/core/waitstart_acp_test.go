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
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// consultStub is the model of both chats: the asker starts a tester and waits in one step, the
// tester reports. It keeps what the asker's calls returned.
type consultStub struct {
	mu        sync.Mutex
	waitFirst bool
	results   map[string]string // by the call's id
	ready     map[string]bool   // by the asking prompt (toolsAsk): that chat has Switchboard's tools
}

const toolsAsk = "Are your tools there? "

func (s *consultStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
			CallID  string          `json:"tool_call_id"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	tools := reqToolNames(body)
	call := func(i int, id, name, args string) map[string]any {
		return map[string]any{"index": i, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
	}
	var calls []any
	if n := len(req.Messages); n > 0 && len(tools) > 0 && strings.Contains(string(req.Messages[n-1].Content), toolsAsk) {
		_, who, _ := strings.Cut(string(req.Messages[n-1].Content), toolsAsk)
		who, _, _ = strings.Cut(who, ".")
		s.mu.Lock()
		s.ready[who] = slices.Contains(tools, "switchboard_report")
		s.mu.Unlock()
	} else if n > 0 && len(tools) > 0 {
		asker := slices.Contains(tools, "switchboard_request_consult")
		s.mu.Lock()
		switch first := req.Messages[n-1].Role == "user"; {
		case asker && first:
			start := []string{"start", "switchboard_request_consult", `{"stage":"tester","task":"look at the change"}`}
			wait := []string{"wait", "switchboard_wait_for_messages", `{"timeout_seconds":60}`}
			order := [][]string{start, wait}
			if s.waitFirst {
				order = [][]string{wait, start}
			}
			for i, c := range order {
				calls = append(calls, call(i, c[0], c[1], c[2]))
			}
		case asker:
			for _, m := range req.Messages {
				if m.Role == "tool" {
					s.results[m.CallID] = string(m.Content)
				}
			}
		case first:
			calls = []any{call(0, "report", "switchboard_report", `{"result":"All 12 checks pass on the change","verdict":"pass"}`)}
		}
		s.mu.Unlock()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	if len(calls) > 0 {
		chunk(map[string]any{"role": "assistant", "tool_calls": calls}, nil)
		chunk(map[string]any{}, "tool_calls")
	} else {
		chunk(map[string]any{"role": "assistant", "content": "done"}, nil)
		chunk(map[string]any{}, "stop")
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// A consult cycle with the real agent (the pinned OpenCode) and the real MCP bridge
// (runner/mcp.ts) in both chats: the asker starts its second tester and waits in the same
// step, and that wait returns the tester's report. (It heard at once that none of its agents
// was working: the wait overtook the start, which reads the branch first.)
func TestWaitWithConsultStart(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	bin := needOpenCode(t)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for name, waitFirst := range map[string]bool{"start then wait": false, "wait then start": true} {
		t.Run(name, func(t *testing.T) {
			stub := &consultStub{waitFirst: waitFirst, results: map[string]string{}, ready: map[string]bool{}}
			llm := httptest.NewServer(stub)
			t.Cleanup(llm.Close)
			s := newStageRig(t, stageTester)
			m, _ := s.e.st.Machine(store.LocalMachine) // (its report's wake starts no container)
			m.State = "draining"
			_ = s.e.st.UpdateMachine(m)
			setRT(s.e, s.agent.ID, s.rt)
			s.endedConsult(t)
			s.edit(s.agent.ID, "app/main.go")

			s.rt.machine = store.LocalMachine
			s.rt.ctl = s.e.ctlHandler(s.rt)
			sockDir := t.TempDir()
			ln, err := net.Listen("unix", filepath.Join(sockDir, "ctl.sock"))
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Handler: s.e.consultRoute(s.rt, s.rt.ctl, false)}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })

			// prompt runs one turn of a chat's agent (guest: a consult's id)
			prompt := func(home, guest, text string) error {
				cfg, work := filepath.Join(home, ".config", "opencode"), filepath.Join(home, "work")
				_, _ = os.MkdirAll(cfg, 0o755), os.MkdirAll(work, 0o755)
				b, _ := json.Marshal(map[string]any{
					"$schema": "https://opencode.ai/config.json", "model": "fake/m", "small_model": "fake/m",
					"provider": map[string]any{"fake": map[string]any{"npm": "@ai-sdk/openai-compatible", "name": "fake",
						"options": map[string]any{"baseURL": llm.URL + "/v1", "apiKey": "x"},
						"models":  map[string]any{"m": map[string]any{"name": "m", "tool_call": true}}}},
					"permission":   map[string]string{"*": "allow", "execute": "deny", "task": "deny", "skill": "deny"},
					"experimental": map[string]any{"mcp_timeout": 300000},
				})
				_ = os.WriteFile(filepath.Join(cfg, "opencode.json"), b, 0o644)
				env := append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SB_") }),
					"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
					"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
					"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "NO_COLOR=1")
				mcpEnv := []any{}
				for k, v := range map[string]string{"SB_SOCK_DIR": sockDir, "SB_WORK_DIR": work, "SB_GUEST": guest,
					"SB_RUNNER_FLUSH": filepath.Join(home, "flush.sock"), "SB_RUNNER_TOOLS": filepath.Join(home, "tools.sock")} {
					mcpEnv = append(mcpEnv, map[string]string{"name": k, "value": v})
				}
				runner, _ := filepath.Abs(filepath.Join("..", "..", "runner"))
				c := startACP(t, bin, env, work)
				if _, err := c.request("initialize", map[string]any{"protocolVersion": 1,
					"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false}}); err != nil {
					return err
				}
				raw, err := c.request("session/new", map[string]any{"cwd": work, "mcpServers": []any{map[string]any{
					"name": "switchboard", "command": node, "args": []string{filepath.Join(runner, "mcp.ts")}, "env": mcpEnv}}})
				if err != nil {
					return err
				}
				var ses struct {
					SessionID string `json:"sessionId"`
				}
				_ = json.Unmarshal(raw, &ses)
				say := func(text string) error {
					_, err := c.request("session/prompt", map[string]any{"sessionId": ses.SessionID, "prompt": []map[string]string{{"type": "text", "text": text}}})
					return err
				}
				// (OpenCode doesn't hold a prompt for an MCP server that is still starting)
				for ready, end := false, time.Now().Add(2*time.Minute); !ready; {
					if time.Now().After(end) {
						return fmt.Errorf("Switchboard's tools never reached chat %q", guest)
					}
					if err := say(toolsAsk + guest + "."); err != nil {
						return err
					}
					stub.mu.Lock()
					ready = stub.ready[guest]
					stub.mu.Unlock()
				}
				return say(text)
			}

			// the consult's runner, as the host's starts it: hello, its prompt, its turn, its end
			askerHome, consultHome := t.TempDir(), t.TempDir()
			ended := make(chan error, 1)
			s.e.consultSeams.config = func(string, bool) error { return nil }
			s.e.consultSeams.sweep = func(string, string) (int, error) { return 0, nil }
			s.e.consultSeams.start = func(id string) {
				g := s.e.guestRuntime(id, s.agent.ID, store.LocalMachine)
				s.e.updateConsult(id, func(r *consultRecord) { r.Seen = true })
				rec := httptest.NewRecorder()
				g.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil))
				var cmd Command
				if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil || cmd.Type != "prompt" {
					ended <- fmt.Errorf("the consult's /next: %d %s", rec.Code, rec.Body)
					return
				}
				ids, _ := json.Marshal(cmd.MailIDs)
				event := func(b string) {
					g.ctl.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/events", strings.NewReader(b)))
				}
				event(`[{"type":"run_started","payload":{"mail_ids":` + string(ids) + `}}]`)
				s.step(id, map[string]any{"title": "go test ./...", "kind": "execute", "exit": 0})
				err := prompt(consultHome, id, cmd.Text)
				event(`[{"type":"run_finished","payload":{"stop_reason":"end_turn"}}]`)
				ended <- err
			}

			start := time.Now()
			if err := prompt(askerHome, "", "Test the change"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(90 * time.Second):
				t.Fatal("the consult never ended")
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			t.Logf("after %s\nstart: %s\nwait: %s", time.Since(start).Round(time.Millisecond), stub.results["start"], stub.results["wait"])
			if !strings.Contains(stub.results["start"], "Started the tester") {
				t.Errorf("the start: %s", stub.results["start"])
			}
			if got := stub.results["wait"]; !strings.Contains(got, "All 12 checks pass on the change") || strings.Contains(got, "None of your agents") {
				t.Errorf("the wait: %s", got)
			}
		})
	}
}
