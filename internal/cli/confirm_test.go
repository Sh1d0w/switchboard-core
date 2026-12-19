package cli

import (
	"bytes"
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
// the request's canonical target (query and all), the card is polled on
// GET /auth/confirmations/{id} (never by re-sending the request), and the request is sent once
// the card is approved. SWB_CONFIRM rides as given; SWB_CONFIRM_SECRET issues a token. The
// upload path gets its credential before it sends a byte, when it is paired.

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

// quietConfirm shrinks the poll delay and keeps the token file out of the user's config.
func quietConfirm(t *testing.T) *bytes.Buffer {
	t.Helper()
	old := confirmRetryDelay
	confirmRetryDelay = 0
	t.Cleanup(func() { confirmRetryDelay = old })
	t.Setenv("SWB_DEVICE_TOKEN_FILE", filepath.Join(t.TempDir(), "no-token"))
	for _, k := range []string{"SWB_DEVICE_TOKEN", "SWB_CONFIRM", "SWB_CONFIRM_SECRET"} {
		t.Setenv(k, "")
	}
	var out bytes.Buffer
	oldOut := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = oldOut })
	return &out
}

// TestCallConfirmedDance: DELETE /machines/m1?force=1 — the card is bound to the target with
// its query (the canonical target), not the bare path, and the empty body hashes as empty. The
// card is polled while it waits, and the request is sent twice in all: refused, then run.
func TestCallConfirmedDance(t *testing.T) {
	quietConfirm(t)
	var mu sync.Mutex
	var got raised
	deletes, polls := 0, 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "DELETE" && r.URL.Path == "/api/v1/machines/m1":
			deletes++
			switch r.Header.Get("X-Switchboard-Confirm") {
			case "":
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"confirm_required","detail":"this change needs a confirmation"}`)
			case "cf1":
				if polls < 2 {
					t.Error("the request was sent again before the card was approved")
				}
				fmt.Fprint(w, `{"removed":true}`)
			default:
				t.Errorf("unexpected credential %q", r.Header.Get("X-Switchboard-Confirm"))
			}
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/confirmations":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &got)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"confirmation_id":"cf1"}`)
		case r.Method == "GET" && r.URL.Path == "/api/v1/auth/confirmations/cf1":
			polls++
			if polls < 2 {
				fmt.Fprint(w, `{"id":"cf1","status":"pending"}`)
				return
			}
			fmt.Fprint(w, `{"id":"cf1","status":"approved"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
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
	if deletes != 2 {
		t.Errorf("the request was sent %d times, want 2 (refused, then run once approved)", deletes)
	}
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

// TestCallConfirmedDenied: a denied card ends the command with the reason, and the request is
// not sent again.
func TestCallConfirmedDenied(t *testing.T) {
	quietConfirm(t)
	deletes := 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "DELETE":
			deletes++
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":"confirm_required"}`)
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/confirmations":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"confirmation_id":"cf2"}`)
		case r.Method == "GET" && r.URL.Path == "/api/v1/auth/confirmations/cf2":
			fmt.Fprint(w, `{"id":"cf2","status":"denied"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	err := call("DELETE", "/machines/m1", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("denied card: %v, want an error that says denied", err)
	}
	if deletes != 1 {
		t.Errorf("the request was sent %d times, want 1", deletes)
	}
}

// TestCallConfirmedEnvCredential: SWB_CONFIRM rides as given (no card raised; a card id is
// polled until approved); SWB_CONFIRM_SECRET issues a token bound to the canonical target.
func TestCallConfirmedEnvCredential(t *testing.T) {
	t.Run("SWB_CONFIRM", func(t *testing.T) {
		quietConfirm(t)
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
			case "/api/v1/auth/confirmations/cf9":
				fmt.Fprint(w, `{"id":"cf9","status":"approved"}`)
			default: // a card raised would mean the env was ignored
				t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		})
		if err := call("DELETE", "/projects/p1", nil, nil); err != nil {
			t.Fatal(err)
		}
		if tries != 2 {
			t.Errorf("calls: %d, want 2 (refused, sent again with the env credential)", tries)
		}
	})

	t.Run("SWB_CONFIRM_SECRET", func(t *testing.T) {
		quietConfirm(t)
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

// TestAuthCodeConfirmFlag: `swbctl auth code --scope owner --confirm T` sends T on its first
// request — it used to raise its own card and wait out the card's life before using T.
func TestAuthCodeConfirmFlag(t *testing.T) {
	quietConfirm(t)
	codes := 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/pair/code":
			codes++
			if r.Header.Get("X-Switchboard-Confirm") != "sbd_given" {
				t.Errorf("the code request went without --confirm's token (%q)", r.Header.Get("X-Switchboard-Confirm"))
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"confirm_required"}`)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"code":"ABCD-EFGH","scope":"owner","caps":[],"expires_at":0}`)
		default:
			t.Errorf("unexpected call %s %s (no card may be raised)", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if err := authCode([]string{"--scope", "owner", "--confirm", "sbd_given"}); err != nil {
		t.Fatal(err)
	}
	if codes != 1 {
		t.Errorf("code requests: %d, want 1", codes)
	}
}

// TestAuthRevokeSelfSignsOut: revoking this computer's own device is signing out — no card, and
// the token file goes once the server ended the token; the last Owner's refusal keeps it.
func TestAuthRevokeSelfSignsOut(t *testing.T) {
	quietConfirm(t)
	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("sbd_mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWB_DEVICE_TOKEN_FILE", tokFile)
	lastOwner := true
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/whoami":
			fmt.Fprint(w, `{"security":{"device":{"id":"dev_me","scope":"owner","caps":[]}}}`)
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/devices/dev_me/revoke":
			if lastOwner {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"last_owner","detail":"the last Owner"}`)
				return
			}
			fmt.Fprint(w, `{"ok":true}`)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if err := authRevoke("dev_me", ""); err == nil || !strings.Contains(err.Error(), "last Owner") {
		t.Errorf("last Owner signing out: %v, want the last-Owner refusal", err)
	}
	if _, err := os.Stat(tokFile); err != nil {
		t.Errorf("the refused sign-out removed the token file: %v", err)
	}
	lastOwner = false
	if err := authRevoke("dev_me", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tokFile); !os.IsNotExist(err) {
		t.Errorf("the token file after signing out: %v, want it gone", err)
	}
}

func uploadFixture(t *testing.T) (string, []byte) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "swbctl")
	content := []byte("a fake server binary, enough bytes to matter")
	if err := os.WriteFile(file, content, 0o755); err != nil {
		t.Fatal(err)
	}
	return file, content
}

// TestUploadConfirmDance (unpaired): the upload goes, the server asks for a confirmation, the
// card is bound to the file's hash and polled, and the file goes up once more, with it.
func TestUploadConfirmDance(t *testing.T) {
	quietConfirm(t)
	file, content := uploadFixture(t)
	var mu sync.Mutex
	var got raised
	puts := 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "PUT" && r.URL.Path == "/api/v1/server/update/swbctl":
			puts++
			if r.Header.Get("X-Switchboard-Confirm") == "" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"confirm_required"}`)
				return
			}
			b, _ := io.ReadAll(r.Body)
			if shaOf(b) != shaOf(content) {
				t.Errorf("the upload sent different bytes (%d)", len(b))
			}
			fmt.Fprint(w, `{}`)
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/confirmations":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &got)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"confirmation_id":"cf3"}`)
		case r.Method == "GET" && r.URL.Path == "/api/v1/auth/confirmations/cf3":
			fmt.Fprint(w, `{"id":"cf3","status":"approved"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if _, err := upload("swbctl", file, "", nil, true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if puts != 2 {
		t.Errorf("uploads: %d, want 2 (refused, then sent once with the approved card)", puts)
	}
	if got.Body != shaOf(content) {
		t.Errorf("card bound to body hash %s, want the upload's own hash %s", got.Body, shaOf(content))
	}
	if got.Path != "/api/v1/server/update/swbctl" || got.Method != "PUT" {
		t.Errorf("card bound to %s %s", got.Method, got.Path)
	}
}

// TestUploadPairedConfirmsFirst: a paired swbctl gets its credential before the upload and
// sends the file once — it used to upload it to learn confirm_required and again on every poll
// while the card waited.
func TestUploadPairedConfirmsFirst(t *testing.T) {
	quietConfirm(t)
	t.Setenv("SWB_DEVICE_TOKEN", "sbd_paired")
	file, content := uploadFixture(t)
	var mu sync.Mutex
	puts, polls := 0, 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "PUT" && r.URL.Path == "/api/v1/server/update/swbctl":
			puts++
			if r.Header.Get("X-Switchboard-Confirm") != "cf4" || polls < 3 {
				t.Errorf("an upload before the card was approved (credential %q, polls %d)", r.Header.Get("X-Switchboard-Confirm"), polls)
			}
			b, _ := io.ReadAll(r.Body)
			if shaOf(b) != shaOf(content) {
				t.Errorf("the upload sent different bytes (%d)", len(b))
			}
			fmt.Fprint(w, `{}`)
		case r.Method == "POST" && r.URL.Path == "/api/v1/auth/confirmations":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"confirmation_id":"cf4"}`)
		case r.Method == "GET" && r.URL.Path == "/api/v1/auth/confirmations/cf4":
			polls++
			if polls < 3 {
				fmt.Fprint(w, `{"id":"cf4","status":"pending"}`)
				return
			}
			fmt.Fprint(w, `{"id":"cf4","status":"approved"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if _, err := upload("swbctl", file, shaOf(content), nil, true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if puts != 1 {
		t.Errorf("uploads: %d, want 1", puts)
	}
}

// TestUploadOneConfirmServerSendsStraight: on a server whose uploads are staging (the POST that
// installs them is the confirmed request), a paired swbctl raises no card for an upload.
func TestUploadOneConfirmServerSendsStraight(t *testing.T) {
	quietConfirm(t)
	t.Setenv("SWB_DEVICE_TOKEN", "sbd_paired")
	file, content := uploadFixture(t)
	var mu sync.Mutex
	puts, cards := 0, 0
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "PUT" && r.URL.Path == "/api/v1/server/update/swbctl":
			puts++
			io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, `{}`)
		case strings.HasPrefix(r.URL.Path, "/api/v1/auth/confirm"):
			cards++
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"confirmation_id":"cf5"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	sum, err := upload("swbctl", file, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if puts != 1 || cards != 0 || sum != shaOf(content) {
		t.Errorf("uploads %d, cards %d, sum %s", puts, cards, sum)
	}
}
