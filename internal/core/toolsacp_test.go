package core

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// stdioMCPStub is a stdio MCP server that serves the tool list in $SB_FAKE_TOOLS, as
// runner/mcp.ts serves the server's (GET /tools), and answers every call with "ok". (The real
// one needs the chat's control socket.)
const stdioMCPStub = `
const fs = require("node:fs");
const rl = require("node:readline").createInterface({ input: process.stdin });
const tools = JSON.parse(fs.readFileSync(process.env.SB_FAKE_TOOLS, "utf8"));
const send = (m) => process.stdout.write(JSON.stringify(m) + "\n");
rl.on("line", (l) => {
  let m; try { m = JSON.parse(l); } catch { return; }
  if (m.id === undefined) return;
  if (m.method === "initialize") return send({ jsonrpc: "2.0", id: m.id, result: { protocolVersion: m.params?.protocolVersion ?? "2025-06-18", capabilities: { tools: {} }, serverInfo: { name: "switchboard", version: "0.1.0" } } });
  if (m.method === "tools/list") return send({ jsonrpc: "2.0", id: m.id, result: { tools } });
  if (m.method === "tools/call") return send({ jsonrpc: "2.0", id: m.id, result: { content: [{ type: "text", text: "ok" }] } });
  send({ jsonrpc: "2.0", id: m.id, error: { code: -32601, message: "no" } });
});
`

// reqToolNames are the names of the tools a model request carries, in its order.
func reqToolNames(body []byte) []string {
	var r struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(body, &r)
	var out []string
	for _, tl := range r.Tools {
		out = append(out, tl.Function.Name)
	}
	return out
}

// bodyRecorder keeps the bodies of the requests it passes on.
type bodyRecorder struct {
	next   http.Handler
	mu     sync.Mutex
	bodies [][]byte
}

func (b *bodyRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.bodies = append(b.bodies, body)
	b.mu.Unlock()
	r.Body = io.NopCloser(bytes.NewReader(body))
	b.next.ServeHTTP(w, r)
}

// steps are the bodies of the agent's own steps (requests with tools).
func (b *bodyRecorder) steps() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out [][]byte
	for _, x := range b.bodies {
		if len(reqToolNames(x)) > 0 {
			out = append(out, x)
		}
	}
	return out
}

// TestCoordinatorToolsReachModel drives the pinned OpenCode over ACP as the runner does
// (runner/main.ts: session/new and session/load with the Switchboard MCP server), with a
// coordinator's config, through the real gateway, and checks the tools the model is sent: on
// a new session, after a clear (a new agent process and session) and after a restart
// (session/load). OpenCode's todowrite and the Switchboard tools must reach the model in
// each; a coordinator's denied edit and bash must not.
//
// With SB_CTX_MEMORY=<dir> the project's memory is seeded from a copy of a real project's (as
// TestDumpLeanContext), and with SB_CTX_DUMP=<dir> the model requests are written there, to
// measure what a request carries.
func TestCoordinatorToolsReachModel(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	bin := needOpenCode(t)
	stub := &stubProvider{replyTokens: 50}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)

	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", "openai-compatible", srv.URL+"/v1", "")
	yes := true
	_ = e.st.SyncModels(pv.ID, []string{"m"}, map[string]store.Caps{"m": {Context: 262_000, Tools: &yes, Vision: &yes, Reason: &yes}})
	p := &store.Project{Name: "demo", DefaultModel: pv.ID + "/m", Network: "open",
		Repos: []store.Repo{{Name: "app", URL: "https://example.invalid/app.git", Branch: "main"}}}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/m"}
	_ = e.st.CreateThread(lead)
	if src := os.Getenv("SB_CTX_MEMORY"); src != "" {
		ents, _ := os.ReadDir(src)
		for _, ent := range ents {
			if b, err := os.ReadFile(filepath.Join(src, ent.Name())); err == nil && !ent.IsDir() {
				if err := e.MemoryWrite(p.ID, lead.ID, ent.Name(), string(b), "seed"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	files, err := e.agentFiles(p, lead)
	if err != nil {
		t.Fatal(err)
	}
	// OpenCode → the gateway (as at 127.0.0.1:4000 in the container) → the stub
	in := &bodyRecorder{next: newGateway(e, lead.ID)}
	gw := httptest.NewServer(in)
	t.Cleanup(gw.Close)

	home := t.TempDir()
	cfg := filepath.Join(home, ".config", "opencode")
	_ = os.MkdirAll(cfg, 0o755)
	var oc map[string]any
	if err := json.Unmarshal([]byte(files["opencode.json"]), &oc); err != nil {
		t.Fatal(err)
	}
	delete(oc, "plugins")
	oc["provider"].(map[string]any)["sb"].(map[string]any)["options"].(map[string]any)["baseURL"] = gw.URL + "/v1"
	b, _ := json.Marshal(oc)
	_ = os.WriteFile(filepath.Join(cfg, "opencode.json"), b, 0o644)
	_ = os.WriteFile(filepath.Join(cfg, "AGENTS.md"), []byte(files["AGENTS.md"]), 0o644)
	served := e.toolsFor(lead)
	tb, _ := json.Marshal(served)
	toolsFile := filepath.Join(home, "tools.json")
	_ = os.WriteFile(toolsFile, tb, 0o644)
	mcpJS := filepath.Join(home, "mcp.cjs")
	_ = os.WriteFile(mcpJS, []byte(stdioMCPStub), 0o644)
	work := filepath.Join(home, "work")
	_ = os.MkdirAll(work, 0o755)
	env := append(os.Environ(),
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "NO_COLOR=1")
	// as runner/main.ts passes it (MCP)
	mcp := []any{map[string]any{"name": "switchboard", "command": "node", "args": []string{mcpJS},
		"env": []any{map[string]string{"name": "SB_FAKE_TOOLS", "value": toolsFile}}}}

	start := func() *acpClient {
		c := startACP(t, bin, env, work)
		if _, err := c.request("initialize", map[string]any{"protocolVersion": 1,
			"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false}}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	newSession := func(c *acpClient) string {
		raw, err := c.request("session/new", map[string]any{"cwd": work, "mcpServers": mcp})
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &s)
		return s.SessionID
	}
	check := func(c *acpClient, sid, label string) {
		t.Helper()
		before, forwarded := len(in.steps()), len(stub.agentStepsAfter(0))
		if _, err := c.request("session/prompt", map[string]any{"sessionId": sid,
			"prompt": []map[string]string{{"type": "text", "text": "hello " + label}}}); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		steps := in.steps()
		if len(steps) <= before || len(stub.agentStepsAfter(0)) <= forwarded {
			t.Fatalf("%s: no agent step reached the model", label)
		}
		sent := reqToolNames(steps[before])
		stub.mu.Lock()
		var out []string
		for i, n := 0, 0; i < len(stub.bodies); i++ { // (the gateway's forwarded copy of the same step)
			if len(stub.reqs[i].Tools) > 0 {
				if n == forwarded {
					out = reqToolNames([]byte(stub.bodies[i]))
				}
				n++
			}
		}
		stub.mu.Unlock()
		t.Logf("%s: %d tools, in order: %s", label, len(sent), strings.Join(sent, " "))
		if d := os.Getenv("SB_CTX_DUMP"); d != "" {
			_ = os.MkdirAll(d, 0o755)
			_ = os.WriteFile(filepath.Join(d, strings.ReplaceAll(label, " ", "-")+".json"), steps[before], 0o644)
		}
		if !slices.Equal(sent, out) {
			t.Errorf("%s: the gateway changed the tools: in %v, out %v", label, sent, out)
		}
		for _, n := range []string{"todowrite", "read", "glob", "grep", "webfetch"} {
			if !slices.Contains(sent, n) {
				t.Errorf("%s: the model isn't sent OpenCode's %s", label, n)
			}
		}
		for _, d := range served {
			if !slices.Contains(sent, "switchboard_"+d.Name) {
				t.Errorf("%s: the model isn't sent switchboard_%s", label, d.Name)
			}
		}
		for _, n := range sent { // denied to a coordinator, or served by Switchboard (chatPermissions)
			if slices.Contains([]string{"bash", "shell", "edit", "write", "task", "skill", "question", "websearch", "execute"}, n) ||
				strings.HasPrefix(n, "opencode_") || strings.HasPrefix(n, "automation_") {
				t.Errorf("%s: a coordinator is sent %s", label, n)
			}
		}
	}

	c := start()
	sid := newSession(c)
	check(c, sid, "new session")

	// /clear: the runner stops the agent and starts it again with a new session (clearContext)
	_ = c.in.Close()
	c2 := start()
	sid2 := newSession(c2)
	check(c2, sid2, "after a clear")

	// a container restart: the same session, loaded (startAgent with a session to resume)
	_ = c2.in.Close()
	c3 := start()
	if _, err := c3.request("session/load", map[string]any{"sessionId": sid2, "cwd": work, "mcpServers": mcp}); err != nil {
		t.Fatal(err)
	}
	check(c3, sid2, "after a resume")
}
