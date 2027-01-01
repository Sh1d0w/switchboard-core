package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// Review finding 21: a command's result posted while the token is swapped (the replaced one
// answers 403 with the rotate header) is sent again with the new token, not lost.
func TestAgentResultRetriedAfterRotation(t *testing.T) {
	var got atomic.Value // the token the result arrived with
	refused := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/machine/v1/token/rotate" {
			fmt.Fprintf(w, `{"ok":true,"token":%q}`, testTokNew)
			return
		}
		if r.URL.Path != "/machine/v1/results/c1" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testTokNew {
			w.Header().Set(core.MachineRotateHeader, "1")
			http.Error(w, "this machine's token was replaced: rotate it", http.StatusForbidden)
			close(refused)
			return
		}
		got.Store(testTokNew)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	a := linked(t, srv.URL, testTokOld, "", &Agent{})
	go func() {
		<-refused // (the main loop's rotation lands)
		if err := a.rotateToken(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.postResult(ctx, "c1", map[string]any{"ok": true})
	if v, _ := got.Load().(string); v != testTokNew {
		t.Fatal("the result posted during the rotation was lost")
	}
}

// Review finding 22: a token picked up after a bare 401 isn't written over the token file
// before a hello takes it (a refusal by something that isn't the control plane must not
// replace the token that works with the installer's original), each candidate is tried once,
// and then the agent goes back to the token that last worked and waits (no back-to-back
// hellos).
func TestAgentPickedUpTokenKeptOnlyOnceTaken(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if err := os.MkdirAll(filepath.Join(xdg, "switchboard-machine"), 0o700); err != nil {
		t.Fatal(err)
	}
	// a legacy install: the installer's original token in the env file, the rotated one (the
	// only one that works) in the data directory's token file, no env file beside it
	if err := os.WriteFile(filepath.Join(xdg, "switchboard-machine", "env"), []byte("SB_SERVER=https://box.test\nSB_TOKEN="+testTokOld+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	tokenFile := filepath.Join(data, "token")
	if err := os.WriteFile(tokenFile, []byte(testTokNew+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var hellos atomic.Int32
	var carried atomic.Value // the last call's token
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		carried.Store(r.Header.Get("Authorization"))
		if r.URL.Path == "/machine/v1/hello" {
			hellos.Add(1)
		}
		// a front door answering 401 for a moment (no removed header)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	a := linked(t, srv.URL, testTokNew, tokenFile, &Agent{DataDir: data, RunDir: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	for i := 0; hellos.Load() < 2 && i < 3000; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(time.Second) // (a hot loop would say hello hundreds of times meanwhile)
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run didn't return")
	}
	if n := hellos.Load(); n != 2 {
		t.Fatalf("%d hellos: want the working token, then the env file's, once each, then the wait", n)
	}
	if b, _ := os.ReadFile(tokenFile); strings.TrimSpace(string(b)) != testTokNew {
		t.Fatalf("the token file was overwritten with a token the control plane never took: %q", b)
	}
	if _, _, _ = a.do(t.Context(), "GET", "/machine/v1/poll", nil, nil); carried.Load() != "Bearer "+testTokNew {
		t.Fatalf("after trying them all, the agent waits on %q, not the token that last worked", carried.Load())
	}
}

// Review finding 19: a long session says hello again (by default once a day), so the machine
// hears its token is due at the start of its last week rather than whenever it next
// reconnects.
func TestAgentSessionSaysHelloAgain(t *testing.T) {
	var hellos, polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/v1/hello":
			hellos.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "mc_0123456789", "name": "box"})
		case "/machine/v1/poll":
			polls.Add(1)
			time.Sleep(20 * time.Millisecond)
			w.Write([]byte("[]"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	oldRunning, oldChats, oldEvery := runningChats, chatsRunning, rehelloEvery
	runningChats = func(context.Context, string, string) (map[string]bool, error) { return map[string]bool{}, nil }
	chatsRunning = func(context.Context, string, string) (map[string]bool, map[string]bool, map[string]string, error) {
		return map[string]bool{}, map[string]bool{}, map[string]string{}, nil
	}
	rehelloEvery = 100 * time.Millisecond
	t.Cleanup(func() { runningChats, chatsRunning, rehelloEvery = oldRunning, oldChats, oldEvery })
	a := linked(t, srv.URL, testTokOld, "", &Agent{DataDir: t.TempDir(), RunDir: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.session(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a long session never said hello again")
	}
	if hellos.Load() != 1 || polls.Load() < 1 {
		t.Fatalf("hellos %d, polls %d", hellos.Load(), polls.Load())
	}
	if rehelloEvery = oldEvery; rehelloEvery != 24*time.Hour {
		t.Fatalf("the re-hello interval: %s, want a day", rehelloEvery)
	}
}

// Review finding 26: an outdated machine whose token is due rotates and updates. Its hello's
// 409 carries the rotate header: the agent rotates first, then the hello's 409 again (no
// header) sends it to the update, which fetches the binary with the new token. And a binary
// route that answers the rotate 403 sends the update back to a rotation, not to a 5-minute
// wait.
func TestAgentOutdatedAndDueRotatesThenUpdates(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var steps []string
	step := func(s string) {
		mu.Lock()
		steps = append(steps, s)
		mu.Unlock()
	}
	bin := "#!/bin/sh\necho 0.2.0\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/machine/v1/hello":
			step("hello " + map[bool]string{true: "new", false: "old"}[auth == "Bearer "+testTokNew])
			if auth != "Bearer "+testTokNew {
				w.Header().Set(core.MachineRotateHeader, "1")
			}
			http.Error(w, "this machine runs a different Switchboard", http.StatusConflict)
		case "/machine/v1/token/rotate":
			step("rotate")
			w.Write([]byte(`{"ok":true,"token":"` + testTokNew + `"}`))
		case "/machine/v1/binary.sig":
			http.NotFound(w, r)
		case "/machine/v1/binary":
			if auth != "Bearer "+testTokNew {
				step("binary refused")
				w.Header().Set(core.MachineRotateHeader, "1")
				http.Error(w, "this machine's token has expired: rotate it", http.StatusForbidden)
				return
			}
			step("binary")
			fmt.Fprint(w, bin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exe := filepath.Join(dir, "swbctl")
	self := filepath.Join(dir, "self")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self, []byte("this build"), 0o755); err != nil {
		t.Fatal(err)
	}
	execed := make(chan string, 1)
	oldExe, oldRun, oldExec, oldBuild := selfExe, runningSelf, execSelf, core.Build
	selfExe = func() (string, error) { return exe, nil }
	runningSelf = func() string { return self }
	execSelf = func(p string, _, _ []string) error {
		select {
		case execed <- p:
		default:
		}
		return errors.New("exec'd (test)")
	}
	core.Build = "dev"
	t.Cleanup(func() { selfExe, runningSelf, execSelf, core.Build = oldExe, oldRun, oldExec, oldBuild })

	// the update's own side: the binary route's rotate 403 is a call to rotate
	a0 := linked(t, srv.URL, testTokOld, "", &Agent{})
	if err := a0.update(context.Background()); !errors.Is(err, errTokenRotate) {
		t.Fatalf("an update refused with the rotate header: %v, want errTokenRotate", err)
	}
	mu.Lock()
	steps = nil
	mu.Unlock()

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	tokenFile := filepath.Join(t.TempDir(), "token")
	a := linked(t, srv.URL, testTokOld, tokenFile, &Agent{DataDir: t.TempDir(), RunDir: t.TempDir()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case p := <-execed:
		if p != exe {
			t.Errorf("exec'd %q", p)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the outdated machine never updated")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run didn't return")
	}
	mu.Lock()
	got := strings.Join(steps, ", ")
	mu.Unlock()
	if !strings.HasPrefix(got, "hello old, rotate, hello new, binary") {
		t.Fatalf("the steps: %s", got)
	}
	if b, _ := os.ReadFile(exe); string(b) != bin {
		t.Fatalf("swbctl after the update: %q", b)
	}
	if b, _ := os.ReadFile(tokenFile); strings.TrimSpace(string(b)) != testTokNew {
		t.Fatalf("the rotated token isn't kept: %q", b)
	}
}
