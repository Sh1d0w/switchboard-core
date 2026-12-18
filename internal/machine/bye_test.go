package machine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// An agent that stops (its service stopped or restarting: Run's context ends) tells the control
// plane, with its token and the boot it said hello with, so the machine reads offline at once.
// One that never connected says nothing, also on a machine an earlier process paired.
func TestAgentSaysByeWhenItStops(t *testing.T) {
	for _, connects := range []bool{true, false} {
		var mu sync.Mutex
		var helloBoot, byeBoot, byeAuth string
		hello := make(chan struct{}, 1)
		cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Boot string `json:"boot"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			defer mu.Unlock()
			switch r.URL.Path {
			case "/machine/v1/hello":
				if !connects {
					http.Error(w, "try again", http.StatusServiceUnavailable)
				} else {
					helloBoot = req.Boot
					_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "mc_0123456789", "name": "box"})
				}
				select {
				case hello <- struct{}{}:
				default:
				}
			case "/machine/v1/bye":
				byeBoot, byeAuth = req.Boot, r.Header.Get("Authorization")
				w.WriteHeader(http.StatusNoContent)
			default: // (the session's next steps need Docker, which this test has none of)
				http.Error(w, "no", http.StatusNotFound)
			}
		}))
		t.Setenv("DOCKER_HOST", "unix:///nonexistent")
		a := &Agent{Server: cp.URL, Token: testTokOld, DataDir: t.TempDir(), RunDir: t.TempDir()}
		if !connects { // (paired by an earlier process: this one still never connected)
			if err := os.WriteFile(filepath.Join(a.DataDir, "id"), []byte("mc_0123456789\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx) }()
		select {
		case <-hello:
		case <-time.After(30 * time.Second):
			t.Fatal("no hello")
		}
		for i := 0; connects && a.machineID() == "" && i < 3000; i++ { // (its answer read)
			time.Sleep(10 * time.Millisecond)
		}
		cancel() // (SIGTERM: systemctl stop or restart)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("Run didn't return")
		}
		cp.Close()
		mu.Lock()
		switch {
		case connects && (byeBoot == "" || byeBoot != helloBoot || byeAuth != "Bearer "+testTokOld):
			t.Errorf("goodbye: boot %q (hello's %q), auth %q", byeBoot, helloBoot, byeAuth)
		case !connects && byeBoot != "":
			t.Errorf("a goodbye from an agent that never connected: %q", byeBoot)
		}
		mu.Unlock()
	}
}

// A goodbye the control plane doesn't answer holds the stop up for a few seconds at most (a
// service's stop must never wait for a server that hangs or is gone).
func TestAgentStopDoesNotWaitForItsGoodbye(t *testing.T) {
	hello, hang := make(chan struct{}, 1), make(chan struct{})
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/v1/hello":
			_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "mc_0123456789", "name": "box"})
			select {
			case hello <- struct{}{}:
			default:
			}
		case "/machine/v1/bye":
			<-hang
		default:
			http.Error(w, "no", http.StatusNotFound)
		}
	}))
	defer cp.Close()
	defer close(hang)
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
	for i := 0; !a.greeted.Load() && i < 3000; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	at := time.Now()
	cancel()
	select {
	case <-done:
		if d := time.Since(at); d < 2*time.Second || d > 8*time.Second {
			t.Fatalf("the stop took %s with a goodbye that hangs (its 3 s)", d)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the stop waits for its goodbye")
	}
}
