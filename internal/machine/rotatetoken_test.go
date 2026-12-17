package machine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// TestAgentUnknownTokenKeepsWork: a 401 without the removed header means this machine's token
// doesn't work — not that the machine is gone. It must not uninstall or wipe its work, and it
// picks up a new token the moment one is put on the machine; the removed header is still the
// only thing that means gone.
func TestAgentUnknownTokenKeepsWork(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("sbm_old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var removed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if removed.Load() {
			w.Header().Set(core.MachineRemovedHeader, "1")
			http.Error(w, "this machine was removed from the pool", http.StatusUnauthorized)
			return
		}
		http.Error(w, "unknown machine (was it removed from the pool?)", http.StatusUnauthorized)
	}))
	defer srv.Close()
	a := &Agent{Server: srv.URL, Token: "sbm_old", TokenFile: tokenFile, client: srv.Client()}

	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); !errors.Is(err, errTokenInvalid) {
		t.Fatalf("a bare 401: %v, want the token-invalid sentinel", err)
	}
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); errors.Is(err, ErrRemoved) || errors.Is(err, errUninstall) {
		t.Fatalf("a bare 401 must not read as removed: %v", err)
	}
	if a.reloadToken() {
		t.Fatal("reloadToken changed with the same token still on disk")
	}
	if err := os.WriteFile(tokenFile, []byte("sbm_fresh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !a.reloadToken() || a.Token != "sbm_fresh" {
		t.Fatalf("a token put on the machine was not picked up: %q", a.Token)
	}
	removed.Store(true)
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); !errors.Is(err, errUninstall) {
		t.Fatalf("the removed header: %v, want errUninstall", err)
	}
}

// The agent's side of machine token rotation (protocol 6): a route's rotation header is a
// call to rotate, the rotation keeps the new token where the service reads it from, and the
// env file beside it keeps its SB_TOKEN in step (so a restart, or an older agent's, reads the
// token that works).
func TestAgentRotatesToken(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	envPath := filepath.Join(dir, "env")
	if err := os.WriteFile(envPath, []byte("SB_SERVER=https://box.test\nSB_TOKEN=sbm_old\nSB_PLAIN_OK=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/machine/v1/token/rotate" {
			if tok := r.Header.Get("Authorization"); tok != "Bearer sbm_old" && tok != "Bearer sbm_new" {
				http.Error(w, "unknown machine", 401)
				return
			}
			w.Write([]byte(`{"ok":true,"token":"sbm_new"}`))
			return
		}
		w.Header().Set(core.MachineRotateHeader, "1")
		http.Error(w, "this machine's token has expired: rotate it", http.StatusForbidden)
	}))
	defer srv.Close()
	a := &Agent{Server: srv.URL, Token: "sbm_old", TokenFile: tokenFile, client: srv.Client()}

	// a route answers the rotation header: the agent takes it for a call to rotate
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("poll on an expired token: %v", err)
	}
	if err := a.rotateToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a.Token != "sbm_new" {
		t.Fatalf("the agent carried on with %q", a.Token)
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil || strings.TrimSpace(string(b)) != "sbm_new" {
		t.Fatalf("the token file: %q %v", b, err)
	}
	if fi, err := os.Stat(tokenFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the token file's permissions: %v %v", fi, err)
	}
	env, _ := os.ReadFile(envPath)
	if !strings.Contains(string(env), "SB_TOKEN=sbm_new\n") || !strings.Contains(string(env), "SB_PLAIN_OK=1") {
		t.Fatalf("the env file beside it: %q", env)
	}
	// and the next poll carries the new token (the server accepts it above)
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); err == nil {
		t.Fatal("the poll after the rotation should still meet the expired server")
	}

	// with no token file to keep it in, the rotation still works in memory
	a2 := &Agent{Server: srv.URL, Token: "sbm_old", client: srv.Client()}
	if err := a2.rotateToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a2.Token != "sbm_new" {
		t.Fatalf("a rotation with no token file: %q", a2.Token)
	}
}
