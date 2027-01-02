package core

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The /compact action (CompactContext) has the runner send OpenCode a prompt that is only
// "/compact": OpenCode's ACP agent takes it for its built-in command and summarises the
// session (session.summarize), as it does on its own when the context fills. This drives
// the pinned OpenCode over ACP, as the runner does, to hold that to the real thing.

// acpClient is as much of an ACP client as the test needs: requests, the session's updates,
// and every permission allowed.
type acpClient struct {
	t       *testing.T
	in      io.WriteCloser
	mu      sync.Mutex
	next    int
	pending map[int]chan acpReply
	updates []map[string]any
}

type acpReply struct {
	Result  json.RawMessage
	Err     string
	ErrName string
}

// endHome ends what OpenCode started and left (its server, Claude Code, the tools), known by
// the test's HOME, and waits for it: it still writes there while the test's folder is removed.
func endHome(t *testing.T, env []string) {
	home := ""
	for _, kv := range env { // (the last one counts)
		if strings.HasPrefix(kv, "HOME=") {
			home = kv
		}
	}
	if home == "" || home == "HOME="+os.Getenv("HOME") { // (never what the developer runs)
		return
	}
	waitUntil(t, "OpenCode's helpers to end", func() bool {
		left := 0
		files, _ := filepath.Glob("/proc/[0-9]*/environ")
		for _, f := range files {
			b, _ := os.ReadFile(f) // (empty once it ended)
			if !slices.Contains(strings.Split(string(b), "\x00"), home) {
				continue
			}
			left++
			if pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(f))); pid > 1 && pid != os.Getpid() {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		return left == 0
	})
}

func startACP(t *testing.T, bin string, env []string, work string) *acpClient {
	t.Helper()
	cmd := exec.Command(bin, "acp") // (in work: OpenCode 2.x has no --cwd)
	cmd.Dir, cmd.Env = work, env
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait(); endHome(t, env) })
	c := &acpClient{t: t, in: in, pending: map[int]chan acpReply{}}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var m struct {
				ID     *int            `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
					Data    struct {
						ErrorName string `json:"errorName"`
					} `json:"data"`
				} `json:"error"`
			}
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			switch {
			case m.Method == "" && m.ID != nil:
				c.mu.Lock()
				ch := c.pending[*m.ID]
				delete(c.pending, *m.ID)
				c.mu.Unlock()
				if ch != nil {
					r := acpReply{Result: m.Result}
					if m.Error != nil {
						r.Err, r.ErrName = m.Error.Message, m.Error.Data.ErrorName
					}
					ch <- r
				}
			case m.Method == "session/update":
				var p struct {
					Update map[string]any `json:"update"`
				}
				_ = json.Unmarshal(m.Params, &p)
				c.mu.Lock()
				c.updates = append(c.updates, p.Update)
				c.mu.Unlock()
			case m.ID != nil && m.Method == "session/request_permission":
				var p struct {
					Options []struct {
						OptionID string `json:"optionId"`
						Kind     string `json:"kind"`
					} `json:"options"`
				}
				_ = json.Unmarshal(m.Params, &p)
				pick := ""
				for _, o := range p.Options {
					if strings.HasPrefix(o.Kind, "allow") {
						pick = o.OptionID
						break
					}
				}
				c.write(map[string]any{"jsonrpc": "2.0", "id": *m.ID, "result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": pick}}})
			case m.ID != nil:
				c.write(map[string]any{"jsonrpc": "2.0", "id": *m.ID, "error": map[string]any{"code": -32601, "message": "unsupported"}})
			}
		}
	}()
	return c
}

func (c *acpClient) write(v any) {
	b, _ := json.Marshal(v)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.in.Write(append(b, '\n'))
}

func (c *acpClient) request(method string, params any) (json.RawMessage, error) {
	c.t.Helper()
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan acpReply, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	select {
	case r := <-ch:
		if r.Err != "" {
			return nil, fmt.Errorf("%s", r.Err)
		}
		return r.Result, nil
	case <-time.After(90 * time.Second):
		c.t.Fatalf("%s: no answer", method)
		return nil, nil
	}
}

// takeUpdates returns the session updates so far, and forgets them.
func (c *acpClient) takeUpdates() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := c.updates
	c.updates = nil
	return u
}

// compactions is how many of the stub's requests the gateway takes for a compaction.
func (s *stubProvider) compactions() (n int, last int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last = -1
	for i, b := range s.bodies {
		if r, err := parseRequest(KindCompatible, "/chat/completions", []byte(b)); err == nil && (r.Compaction || r.CompactAsk) {
			n, last = n+1, i
		}
	}
	return n, last
}

func TestACPCompactCommandSummarises(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	stub := &stubProvider{replyTokens: 400} // small turns: OpenCode never compacts on its own here
	bin, env, work := openCodeHome(t, stub)
	c := startACP(t, bin, env, work)
	if _, err := c.request("initialize", map[string]any{"protocolVersion": 1,
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false}}); err != nil {
		t.Fatal(err)
	}
	raw, err := c.request("session/new", map[string]any{"cwd": work, "mcpServers": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	var sess struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw, &sess)
	prompt := func(text string) error {
		_, err := c.request("session/prompt", map[string]any{"sessionId": sess.SessionID,
			"prompt": []map[string]string{{"type": "text", "text": text}}})
		return err
	}

	// an empty session: nothing to summarise (the server refuses before it gets here; this
	// says what OpenCode itself does)
	err = prompt("/compact")
	n, _ := stub.compactions()
	t.Logf("/compact on an empty session: err=%v, compaction requests=%d", err, n)
	c.takeUpdates()

	marker := func(i int) string { return fmt.Sprintf("MARKERY%02d", i) }
	for i := 0; i < 3; i++ {
		if err := prompt("Turn " + marker(i) + ": carry on."); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}
	before, _ := stub.compactions()
	stub.mu.Lock()
	sizeBefore := len(stub.bodies[len(stub.bodies)-1])
	stub.mu.Unlock()
	c.takeUpdates()

	if err := prompt("/compact"); err != nil {
		t.Fatalf("/compact: %v", err)
	}
	after, at := stub.compactions()
	if after != before+1 {
		t.Fatalf("/compact sent %d compaction requests (the gateway's view), want 1", after-before)
	}
	// what the runner sees meanwhile: the summary arrives as the agent's text (the apps fold
	// it into the "Context compacted" line)
	var said strings.Builder
	for _, u := range c.takeUpdates() {
		if u["sessionUpdate"] == "agent_message_chunk" {
			if ct, _ := u["content"].(map[string]any); ct != nil {
				s, _ := ct["text"].(string)
				said.WriteString(s)
			}
		}
	}
	t.Logf("updates during /compact: agent text %q", said.String())

	// the next step carries the summary in place of the turns it stands for
	if err := prompt("Turn " + marker(9) + ": carry on."); err != nil {
		t.Fatal(err)
	}
	steps := stub.agentStepsAfter(at + 1) // (after it: 2.x's /compact request carries the tools too)
	if len(steps) == 0 {
		t.Fatal("no agent step after the compaction")
	}
	var text strings.Builder
	for _, m := range steps[0].Messages {
		text.Write(m.Content)
	}
	if !strings.Contains(text.String(), "SUMMARY of the conversation so far") {
		t.Error("the step after /compact carries no summary")
	}
	if strings.Contains(text.String(), marker(0)) {
		t.Errorf("the first turn (%s) survived /compact", marker(0))
	}
	stub.mu.Lock()
	sizeAfter := 0
	for i := at + 1; i < len(stub.bodies); i++ {
		if len(stub.reqs[i].Tools) > 0 {
			sizeAfter = len(stub.bodies[i])
			break
		}
	}
	stub.mu.Unlock()
	t.Logf("step before /compact %d bytes, after %d", sizeBefore, sizeAfter)
}
