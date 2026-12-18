package machine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/claudecode"
)

// Claude Code's download on a machine runs under the agent's lifetime: once the agent stops,
// an install fails at once instead of downloading on (with no agent left to use it).
func TestClaudeDownloadEndsWithTheAgent(t *testing.T) {
	if _, ok := claudecode.Pin().Archives[runtime.GOARCH]; !ok {
		t.Skipf("no Claude Code for %s", runtime.GOARCH)
	}
	hello := make(chan struct{}, 1)
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/v1/hello":
			_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "mc_0123456789", "name": "box"})
			select {
			case hello <- struct{}{}:
			default:
			}
		case "/machine/v1/bye":
			w.WriteHeader(http.StatusNoContent)
		default: // (the session's next steps need Docker, which this test has none of)
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	defer cp.Close()
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	a := &Agent{Server: cp.URL, Token: testTokOld, DataDir: t.TempDir(), RunDir: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-hello:
	case <-time.After(30 * time.Second):
		t.Fatal("no hello")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the agent didn't stop")
	}
	// (unbound, this would start the real 186 MB download and still be at it when wait ends)
	wait, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := a.claude.Ensure(wait, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("an install after the agent stopped: %v, want it cancelled", err)
	}
}
