package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// acpServer is the pid of the "opencode serve" that the OpenCode with this HOME started.
func acpServer(t *testing.T, home string) int {
	t.Helper()
	pid := 0
	waitUntil(t, "OpenCode's server", func() bool {
		files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
		for _, f := range files {
			b, _ := os.ReadFile(f) // (empty once it ended)
			args := strings.Split(string(b), "\x00")
			if len(args) < 2 || args[1] != "serve" {
				continue
			}
			env, _ := os.ReadFile(filepath.Join(filepath.Dir(f), "environ"))
			if strings.Contains("\x00"+string(env), "\x00HOME="+home+"\x00") {
				pid, _ = strconv.Atoi(filepath.Base(filepath.Dir(f)))
				return true
			}
		}
		return false
	})
	return pid
}

// What runner/lost.ts and main.ts rely on, held to the pinned OpenCode: when its server ends
// during a turn, "opencode acp" says why in its last line on stderr, and a request it still
// answers fails with errorName ServerUnavailable.
func TestACPSaysWhyItsServerEnded(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the agent: slow")
	}
	stub := &stubProvider{}
	bin, env, work := openCodeHome(t, stub)
	home := filepath.Dir(work)
	stderr := filepath.Join(home, "stderr")
	wrap := filepath.Join(home, "opencode-acp")
	if err := os.WriteFile(wrap, []byte("#!/bin/sh\nexec '"+bin+"' \"$@\" 2>'"+stderr+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := startACP(t, wrap, env, work)
	if _, err := c.request("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}); err != nil {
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

	stub.mu.Lock() // (the model doesn't answer: the turn is under way)
	t.Cleanup(stub.mu.Unlock)
	reply := make(chan acpReply, 1)
	c.mu.Lock()
	c.pending[1000] = reply
	c.mu.Unlock()
	c.write(map[string]any{"jsonrpc": "2.0", "id": 1000, "method": "session/prompt", "params": map[string]any{
		"sessionId": sess.SessionID, "prompt": []map[string]string{{"type": "text", "text": "Carry on."}}}})
	if err := syscall.Kill(acpServer(t, home), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	var said string
	waitUntil(t, "OpenCode's last line", func() bool {
		b, _ := os.ReadFile(stderr)
		said = strings.TrimSpace(string(b))
		return strings.HasSuffix(said, "server exited unexpectedly (signal SIGKILL)")
	})
	select {
	case r := <-reply:
		if r.ErrName != "ServerUnavailable" {
			t.Errorf("the prompt failed with %q, errorName %q", r.Err, r.ErrName)
		}
	default: // (it exited before it answered: main.ts's other path)
	}
}
