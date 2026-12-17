package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The confirm dance on the generic call path: a 409 confirm_required raises a card bound to
// the request's canonical target (query and all), the retry waits out confirm_pending, and
// the request runs once the card is approved. SWB_CONFIRM rides as given; SWB_CONFIRM_SECRET
// issues a token. The upload path (a streamed body the server hashes itself) dances the same.

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type raised struct {
	Purpose string `json:"purpose"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Body    string `json:"body_sha256"`
	Secret  string `json:"secret"`
}

// TestCallConfirmedDance: DELETE /machines/m1?force=1 — the card is bound to the target with
// its query (the canonical target), not the bare path, and the empty body hashes as empty.
func TestCallConfirmedDance(t *testing.T) {
	old := confirmRetryDelay
	confirmRetryDelay = 0
	t.Cleanup(func() { confirmRetryDelay = old })

	var mu sync.Mutex
	var got raised
	tries := 0
	_, out := fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "DELETE" && r.URL.Path == "/api/v1/machines/m1":
			tries++
			if r.Header.Get("X-Switchboard-Confirm") == "" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"confirm_required","detail":"this change needs a confirmation"}`)
				return
			}
			if tries == 1 { // (the retry with the card id: not answered yet)
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"confirm_pending"}`)
				return
			}
			fmt.Fprint(w, `{"removed":true}`)
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/confirmations":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &got)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"confirmation_id":"cf1"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Cleanup(func() { _ = out })

	var r struct {
		Removed bool `json:"removed"`
	}
	if err := call("DELETE", "/machines/m1?force=1", nil, &r); err != nil {
		t.Fatal(err)
	}
	if !r.Removed {
		t.Error("the request did not run once the card was approved")
	}
	mu.Lock()
	defer mu.Unlock()
	if got.Method != "DELETE" || got.Path != "/api/v1/machines/m1?force=1" {
		t.Errorf("card bound to %s %s, want DELETE /api/v1/machines/m1?force=1 (the query counts)", got.Method, got.Path)
	}
	if got.Body != shaOf(nil) {
		t.Errorf("card body hash %s, want the empty body's hash %s", got.Body, shaOf(nil))
	}
	if !strings.Contains(got.Purpose, "/api/v1/machines/m1?force=1") {
		t.Errorf("purpose %q doesn't say what the request is", got.Purpose)
	}
}

// TestCallConfirmedEnvCredential: SWB_CONFIRM rides as given (no card raised);
// SWB_CONFIRM_SECRET issues a token bound to the canonical target.
func TestCallConfirmedEnvCredential(t *testing.T) {
	old := confirmRetryDelay
	confirmRetryDelay = 0
	t.Cleanup(func() { confirmRetryDelay = old })

	t.Run("SWB_CONFIRM", func(t *testing.T) {
		t.Setenv("SWB_CONFIRM", "cf9")
		tries := 0
		fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/projects/p1":
				tries++
				if tries == 1 { // (the first attempt carries no credential yet)
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"error":"confirm_required"}`)
					return
				}
				if r.Header.Get("X-Switchboard-Confirm") != "cf9" {
					t.Errorf("retry without the env credential: %q", r.Header.Get("X-Switchboard-Confirm"))
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"error":"confirm_required"}`)
					return
				}
				fmt.Fprint(w, `{}`)
			default: // a card raised would mean the env was ignored
				t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		})
		if err := call("DELETE", "/projects/p1", nil, nil); err != nil {
			t.Fatal(err)
		}
		if tries != 2 {
			t.Errorf("calls: %d, want 2 (refused, retried with the env credential)", tries)
		}
	})

	t.Run("SWB_CONFIRM_SECRET", func(t *testing.T) {
		t.Setenv("SWB_CONFIRM_SECRET", "SBO-test")
		var got raised
		fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/machines/m2":
				if r.Header.Get("X-Switchboard-Confirm") != "sbd_tok" {
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"error":"confirm_required"}`)
					return
				}
				fmt.Fprint(w, `{"removed":true}`)
			case "/api/v1/auth/confirm":
				b, _ := io.ReadAll(r.Body)
				json.Unmarshal(b, &got)
				fmt.Fprint(w, `{"token":"sbd_tok","confirmation_id":"cf2","expires_at":0}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		if err := call("DELETE", "/machines/m2", nil, nil); err != nil {
			t.Fatal(err)
		}
		if got.Secret != "SBO-test" || got.Path != "/api/v1/machines/m2" {
			t.Errorf("the secret issued for %s %s with secret %q", got.Method, got.Path, got.Secret)
		}
	})
}

// TestUploadConfirmDance: the streamed upload is hashed as it goes on the wire, and the card
// is bound to that hash; the retry re-sends the same bytes with the credential.
func TestUploadConfirmDance(t *testing.T) {
	old := confirmRetryDelay
	confirmRetryDelay = 0
	t.Cleanup(func() { confirmRetryDelay = old })

	dir := t.TempDir()
	file := filepath.Join(dir, "swbctl")
	content := []byte("a fake server binary, enough bytes to matter")
	if err := os.WriteFile(file, content, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got raised
	sawHeader := false
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && r.URL.Path == "/api/v1/server/update/swbctl":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			if shaOf(b) != shaOf(content) {
				t.Errorf("the retry sent different bytes (%d)", len(b))
			}
			if r.Header.Get("X-Switchboard-Confirm") == "" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"confirm_required"}`)
				return
			}
			sawHeader = true
			fmt.Fprint(w, `{}`)
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/confirmations":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &got)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"confirmation_id":"cf3"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if err := upload("swbctl", file, "", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !sawHeader {
		t.Error("the upload never retried with a credential")
	}
	if got.Body != shaOf(content) {
		t.Errorf("card bound to body hash %s, want the upload's own hash %s", got.Body, shaOf(content))
	}
	if got.Path != "/api/v1/server/update/swbctl" || got.Method != "PUT" {
		t.Errorf("card bound to %s %s", got.Method, got.Path)
	}
}