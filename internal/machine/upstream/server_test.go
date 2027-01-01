package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	testTokOld   = "sbm_0000000000000000000000000000000000000000000000000000000000000000"
	testTokNew   = "sbm_1111111111111111111111111111111111111111111111111111111111111111"
	testTokFresh = "sbm_2222222222222222222222222222222222222222222222222222222222222222"
)

func at(t *testing.T, address, token, file string) *Server {
	t.Helper()
	s, err := New(address, token, file, false)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A redirect to another server never carries the machine's token, and a caller's own
// Authorization never leaves this machine.
func TestTokenGoesOnlyToTheControlPlane(t *testing.T) {
	var elsewhere atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Store(r.Header.Get("Authorization"))
	}))
	defer other.Close()
	var own atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		own.Store(r.Header.Get("Authorization"))
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/x", nil)
	req.Header.Set("Authorization", "Bearer chat's own")
	resp, err := (&http.Client{Transport: at(t, srv.URL, testTokOld, "")}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if own.Load() != "Bearer "+testTokOld || elsewhere.Load() != "" {
		t.Fatalf("the control plane got %q, the other server %q", own.Load(), elsewhere.Load())
	}
}

// The machine's side of token rotation (protocol 6): the rotation keeps the new token where the service reads it from, and the
// env file beside it keeps its SB_TOKEN in step (so a restart reads the token that works).
func TestRotatesToken(t *testing.T) {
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
		http.NotFound(w, r)
	}))
	defer srv.Close()
	a := at(t, srv.URL, testTokOld, tokenFile)

	if err := a.Rotate(context.Background(), "b1"); err != nil {
		t.Fatal(err)
	}
	if a.token != testTokNew {
		t.Fatalf("the agent carried on with %q", a.token)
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

	// with no token file to keep it in, the rotation still works in memory
	a2 := at(t, srv.URL, testTokOld, "")
	if err := a2.Rotate(context.Background(), "b1"); err != nil {
		t.Fatal(err)
	}
	if a2.token != testTokNew {
		t.Fatalf("a rotation with no token file: %q", a2.token)
	}
}

// TestRotateRetriesWithSameRotationID: the rotation's answer was lost (the server
// committed, the machine never got the token). The retry must carry the rotation id it
// started with — the server binds the pending token to it, so the retry gets the same token
// instead of being refused ("a rotation is in flight, another id"). It must survive a restart
// too: the id is kept beside the token file until the rotation lands.
func TestRotateRetriesWithSameRotationID(t *testing.T) {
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
	a := at(t, srv.URL, testTokOld, tokenFile)

	if err := a.Rotate(context.Background(), "b1"); err == nil {
		t.Fatal("the first rotate should fail (its answer was lost)")
	}
	// the id is kept for the retry — also across a restart: a fresh agent on the same files
	// picks it up from the token file's side
	kept, err := os.ReadFile(tokenFile + ".rotating")
	if err != nil || strings.TrimSpace(string(kept)) != firstRID.Load().(string) {
		t.Fatalf("the rotation id kept for the retry: %q %v", kept, err)
	}
	restarted := at(t, srv.URL, testTokOld, tokenFile)
	if err := restarted.Rotate(context.Background(), "b1"); err != nil {
		t.Fatal(err)
	}
	if restarted.token != testTokNew {
		t.Fatalf("the retry carried on with %q", restarted.token)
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

// Review finding 21: the rotated token is the agent's as soon as the rotation answers, and
// stays its own when the write fails (the replaced token serves nothing but hello and the
// rotation now); the next hello that takes it writes it.
func TestRotationKeepsTokenWhenWriteFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"token":"` + testTokNew + `"}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.Mkdir(tokenFile, 0o700); err != nil { // (a directory where the file goes: the write fails, even as root)
		t.Fatal(err)
	}
	a := at(t, srv.URL, testTokOld, tokenFile)
	if err := a.Rotate(context.Background(), "b1"); err != nil {
		t.Fatalf("a rotation whose write failed: %v", err)
	}
	if a.current() != testTokNew {
		t.Fatalf("the agent carried on with %q after the write failed", a.current())
	}
	// the next hello that takes it keeps it
	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	a.Accepted(context.Background())
	if b, err := os.ReadFile(tokenFile); err != nil || strings.TrimSpace(string(b)) != testTokNew {
		t.Fatalf("the token file after the hello: %q %v", b, err)
	}
	a.mu.Lock()
	unsaved := a.unsaved
	a.mu.Unlock()
	if unsaved != "" {
		t.Fatalf("still unsaved after it was kept: %q", unsaved)
	}
}

// Review finding 22: reloadToken tries each candidate once per refusal, then goes back to the
// token that last worked; a hello that takes a picked-up token keeps it in the token file.
func TestReloadTokenTriesEachOnce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(testTokFresh+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "env"), []byte("SB_TOKEN="+testTokNew+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := at(t, "https://box.test", testTokOld, tokenFile)
	var seen []string
	for a.Reload(context.Background()) {
		seen = append(seen, a.current())
		if len(seen) > 5 {
			t.Fatal("reloadToken never runs out")
		}
	}
	if fmt.Sprint(seen) != fmt.Sprint([]string{testTokFresh, testTokNew}) {
		t.Fatalf("the candidates tried: %v", seen)
	}
	if a.current() != testTokOld {
		t.Fatalf("after them all: %q, want the last good one", a.current())
	}
	// the next refusal tries them all again; a hello takes the env file's: kept
	if !a.Reload(context.Background()) || !a.Reload(context.Background()) || a.current() != testTokNew {
		t.Fatalf("the second round: %q", a.current())
	}
	if b, _ := os.ReadFile(tokenFile); strings.TrimSpace(string(b)) != testTokFresh {
		t.Fatalf("written before a hello took it: %q", b)
	}
	a.Accepted(context.Background())
	if b, _ := os.ReadFile(tokenFile); strings.TrimSpace(string(b)) != testTokNew {
		t.Fatalf("not kept once a hello took it: %q", b)
	}
}

// A rotation survives a crash at any point: the new token is kept in the token file before
// this process uses it (its first use ends the control plane's answer to a retry), and the
// rotation id is forgotten only after — so a restart finds either the replaced token with the
// id its retry needs, or the new token.
func TestRotationKeepsTokenBeforeUsingIt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"token":"` + testTokNew + `"}`))
	}))
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	a := at(t, srv.URL, testTokOld, tokenFile)
	steps := 0
	rotateStep = func(step string) {
		if step != "kept" {
			return
		}
		steps++
		if b, err := os.ReadFile(tokenFile); err != nil || strings.TrimSpace(string(b)) != testTokNew {
			t.Errorf("the token file when the token comes into use: %q %v, want the new token", b, err)
		}
		if got := a.current(); got != testTokOld {
			t.Errorf("the token in use before it was kept: %q, want the replaced one", got)
		}
		if _, err := os.Stat(tokenFile + ".rotating"); err != nil {
			t.Errorf("the rotation id was forgotten before the token was kept: %v", err)
		}
	}
	t.Cleanup(func() { rotateStep = nil })
	if err := a.Rotate(context.Background(), "b1"); err != nil {
		t.Fatal(err)
	}
	if steps != 1 {
		t.Fatalf("the kept step ran %d times, want 1", steps)
	}
	if a.current() != testTokNew {
		t.Fatalf("the agent carried on with %q", a.current())
	}
	if _, err := os.Stat(tokenFile + ".rotating"); !os.IsNotExist(err) {
		t.Fatalf("the rotation id is kept after the rotation landed: %v", err)
	}
}
