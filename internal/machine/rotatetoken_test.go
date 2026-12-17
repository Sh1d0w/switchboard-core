package machine

import (
	"context"
	"encoding/json"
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

// The fixtures are real tokens' shape (sbm_ + 64 hex): a token is validated everywhere it is
// accepted, so the loose "sbm_old"/"sbm_new" a test once used would not pass.
const (
	testTokOld   = "sbm_0000000000000000000000000000000000000000000000000000000000000000"
	testTokNew   = "sbm_1111111111111111111111111111111111111111111111111111111111111111"
	testTokFresh = "sbm_2222222222222222222222222222222222222222222222222222222222222222"
)

// TestAgentUnknownTokenKeepsWork: a 401 without the removed header means this machine's token
// doesn't work — not that the machine is gone. It must not uninstall or wipe its work, and it
// picks up a new token the moment one is put on the machine; the removed header is still the
// only thing that means gone.
func TestAgentUnknownTokenKeepsWork(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // (no env file of this computer's user is read)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(testTokOld+"\n"), 0o600); err != nil {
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
	a := &Agent{Server: srv.URL, Token: testTokOld, TokenFile: tokenFile, client: srv.Client()}

	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); !errors.Is(err, errTokenInvalid) {
		t.Fatalf("a bare 401: %v, want the token-invalid sentinel", err)
	}
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); errors.Is(err, ErrRemoved) || errors.Is(err, errUninstall) {
		t.Fatalf("a bare 401 must not read as removed: %v", err)
	}
	if a.reloadToken() {
		t.Fatal("reloadToken changed with the same token still on disk")
	}
	if err := os.WriteFile(tokenFile, []byte(testTokFresh+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !a.reloadToken() || a.Token != testTokFresh {
		t.Fatalf("a token put on the machine was not picked up: %q", a.Token)
	}
	// a file whose content isn't a token's shape is not picked up (it would go into the env
	// file the service manager loads verbatim)
	if err := os.WriteFile(tokenFile, []byte("sbm_not-a-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a.reloadToken() {
		t.Fatal("a malformed token file was picked up")
	}
	removed.Store(true)
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); !errors.Is(err, errUninstall) {
		t.Fatalf("the removed header: %v, want errUninstall", err)
	}
}

// The agent's side of machine token rotation (protocol 6): a route's rotation header is a
// call to rotate, the rotation keeps the new token where the service reads it from, and the
// env file beside it keeps its SB_TOKEN in step (so a restart reads the token that works).
func TestAgentRotatesToken(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	envPath := filepath.Join(dir, "env")
	if err := os.WriteFile(envPath, []byte("SB_SERVER=https://box.test\nSB_TOKEN="+testTokOld+"\nSB_PLAIN_OK=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/machine/v1/token/rotate" {
			if tok := r.Header.Get("Authorization"); tok != "Bearer "+testTokOld && tok != "Bearer "+testTokNew {
				http.Error(w, "unknown machine", 401)
				return
			}
			w.Write([]byte(`{"ok":true,"token":"` + testTokNew + `"}`))
			return
		}
		w.Header().Set(core.MachineRotateHeader, "1")
		http.Error(w, "this machine's token has expired: rotate it", http.StatusForbidden)
	}))
	defer srv.Close()
	a := &Agent{Server: srv.URL, Token: testTokOld, TokenFile: tokenFile, client: srv.Client()}

	// a route answers the rotation header: the agent takes it for a call to rotate
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("poll on an expired token: %v", err)
	}
	if err := a.rotateToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a.Token != testTokNew {
		t.Fatalf("the agent carried on with %q", a.Token)
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil || strings.TrimSpace(string(b)) != testTokNew {
		t.Fatalf("the token file: %q %v", b, err)
	}
	if fi, err := os.Stat(tokenFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the token file's permissions: %v %v", fi, err)
	}
	if _, err := os.Stat(tokenFile + ".rotating"); !os.IsNotExist(err) {
		t.Fatalf("the rotation id is kept after the rotation landed: %v", err)
	}
	env, _ := os.ReadFile(envPath)
	if !strings.Contains(string(env), "SB_TOKEN="+testTokNew+"\n") || !strings.Contains(string(env), "SB_PLAIN_OK=1") {
		t.Fatalf("the env file beside it: %q", env)
	}
	// and the next poll carries the new token (the server accepts it above)
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); err == nil {
		t.Fatal("the poll after the rotation should still meet the expired server")
	}

	// with no token file to keep it in, the rotation still works in memory
	a2 := &Agent{Server: srv.URL, Token: testTokOld, client: srv.Client()}
	if err := a2.rotateToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a2.Token != testTokNew {
		t.Fatalf("a rotation with no token file: %q", a2.Token)
	}
}

// TestAgentRotateRetriesWithSameRotationID: the rotation's answer was lost (the server
// committed, the machine never got the token). The retry must carry the rotation id it
// started with — the server binds the pending token to it, so the retry gets the same token
// instead of being refused ("a rotation is in flight, another id"). It must survive a restart
// too: the id is kept beside the token file until the rotation lands.
func TestAgentRotateRetriesWithSameRotationID(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	var firstRID atomic.Value // string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/machine/v1/token/rotate" {
			http.Error(w, "no", 404)
			return
		}
		calls++
		var req struct {
			RotationID string `json:"rotation_id"`
		}
		decodeJSON(t, r, &req)
		if calls == 1 {
			firstRID.Store(req.RotationID)
			// the server committed the rotation; the answer is lost on the way back
			http.Error(w, "try again", http.StatusInternalServerError)
			return
		}
		if rid, _ := firstRID.Load().(string); req.RotationID != rid {
			http.Error(w, "a rotation is in flight for this machine: retry it with the rotation id it started with", http.StatusConflict)
			return
		}
		w.Write([]byte(`{"ok":true,"token":"` + testTokNew + `"}`))
	}))
	defer srv.Close()
	a := &Agent{Server: srv.URL, Token: testTokOld, TokenFile: tokenFile, client: srv.Client()}

	if err := a.rotateToken(context.Background()); err == nil {
		t.Fatal("the first rotate should fail (its answer was lost)")
	}
	// the id is kept for the retry — also across a restart: a fresh agent on the same files
	// picks it up from the token file's side
	kept, err := os.ReadFile(tokenFile + ".rotating")
	if err != nil || strings.TrimSpace(string(kept)) != firstRID.Load().(string) {
		t.Fatalf("the rotation id kept for the retry: %q %v", kept, err)
	}
	restarted := &Agent{Server: srv.URL, Token: testTokOld, TokenFile: tokenFile, client: srv.Client()}
	if err := restarted.rotateToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if restarted.Token != testTokNew {
		t.Fatalf("the retry carried on with %q", restarted.Token)
	}
	if _, err := os.Stat(tokenFile + ".rotating"); !os.IsNotExist(err) {
		t.Fatalf("the rotation id is kept after the rotation landed: %v", err)
	}
}

func decodeJSON(t *testing.T, r *http.Request, v any) {
	t.Helper()
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		t.Fatalf("the rotate request: %v", err)
	}
}
