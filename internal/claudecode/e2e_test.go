package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPinnedBinaryOffline (by hand, and for every new pin: SB_CLAUDE_E2E=1, network to npm)
// downloads the pinned Claude Code into a temporary folder and runs it as a chat does
// (core/claudesub.go's environment: the placeholder token, no nonessential traffic, no
// updates) against a local mock of Anthropic's Messages API, with every other request sent to
// a proxy that refuses and records it. It passes when the model's answer comes back and the
// only request made is POST /v1/messages with the placeholder as Bearer and the OAuth beta.
// SB_CLAUDE_DIR=<data dir> keeps the download between runs.
func TestPinnedBinaryOffline(t *testing.T) {
	if os.Getenv("SB_CLAUDE_E2E") == "" {
		t.Skip("SB_CLAUDE_E2E not set (downloads Claude Code from npm)")
	}
	data := os.Getenv("SB_CLAUDE_DIR")
	if data == "" {
		data = t.TempDir()
	}
	in := New(data)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := in.Ensure(ctx, nil); err != nil {
		t.Fatal(err)
	}
	const placeholder = "sk-ant-oat01-switchboard-placeholder" // (core's claudePlaceholder)
	var mu sync.Mutex
	var api []string
	var stray []string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var named struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &named)
		mu.Lock() // (the model too: the gateway refuses a request on any model but the chat's)
		api = append(api, fmt.Sprintf("%s %s model=%q auth=%q beta=%q", r.Method, r.URL.Path, named.Model, r.Header.Get("Authorization"), r.Header.Get("Anthropic-Beta")))
		mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"mock"}}`, http.StatusNotFound)
			return
		}
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.Unmarshal(body, &req)
		usage := map[string]any{"input_tokens": 10, "output_tokens": 0}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_mock", "type": "message", "role": "assistant", "model": req.Model,
				"content": []any{map[string]any{"type": "text", "text": "MOCK-ANSWER"}}, "stop_reason": "end_turn", "usage": usage})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		ev := func(typ string, data map[string]any) {
			data["type"] = typ
			b, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
		}
		ev("message_start", map[string]any{"message": map[string]any{"id": "msg_mock", "type": "message", "role": "assistant", "model": req.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage}})
		ev("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		ev("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": "MOCK-ANSWER"}})
		ev("content_block_stop", map[string]any{"index": 0})
		ev("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 3}})
		ev("message_stop", map[string]any{})
	}))
	defer mock.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stray = append(stray, r.Method+" "+r.Host+r.URL.Path)
		mu.Unlock()
		http.Error(w, "refused by the test", http.StatusForbidden)
	}))
	defer proxy.Close()

	home := t.TempDir()
	cmd := exec.CommandContext(ctx, filepath.Join(in.Dir(), "claude"), "-p", "Say OK.", "--model", "claude-sonnet-5-5")
	cmd.Dir = home
	cmd.Env = []string{
		"HOME=" + home, "PATH=/usr/bin:/bin",
		"ANTHROPIC_BASE_URL=" + mock.URL,
		"CLAUDE_CODE_OAUTH_TOKEN=" + placeholder,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1", "DISABLE_UPDATES=1",
		"HTTP_PROXY=" + proxy.URL, "HTTPS_PROXY=" + proxy.URL, "http_proxy=" + proxy.URL, "https_proxy=" + proxy.URL,
		"NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1",
	}
	out, err := cmd.CombinedOutput()
	time.Sleep(2 * time.Second) // (anything sent as it exits)
	mu.Lock()
	defer mu.Unlock()
	t.Logf("claude %s: %v\n%s\napi: %v\nelsewhere: %v", Version(), err, out, api, stray)
	if err != nil || !strings.Contains(string(out), "MOCK-ANSWER") {
		t.Fatalf("no answer from the mock: %v", err)
	}
	if len(stray) > 0 {
		t.Errorf("requests outside the Messages API: %v", stray)
	}
	for _, a := range api {
		if !strings.HasPrefix(a, `POST /v1/messages model="claude-sonnet-5-5" `) || !strings.Contains(a, `auth="Bearer `+placeholder+`"`) || !strings.Contains(a, "oauth-2025-04-20") {
			t.Errorf("unexpected request: %s", a)
		}
	}
}
