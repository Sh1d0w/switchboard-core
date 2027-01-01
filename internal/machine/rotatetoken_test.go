package machine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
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
	var removed, expired atomic.Bool
	var carried atomic.Value // the last call's token
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		carried.Store(r.Header.Get("Authorization"))
		if expired.Load() {
			w.Header().Set(core.MachineRotateHeader, "1")
			http.Error(w, "this machine's token has expired: rotate it", http.StatusForbidden)
			return
		}
		if removed.Load() {
			w.Header().Set(core.MachineRemovedHeader, "1")
			http.Error(w, "this machine was removed from the pool", http.StatusUnauthorized)
			return
		}
		http.Error(w, "unknown machine (was it removed from the pool?)", http.StatusUnauthorized)
	}))
	defer srv.Close()
	a := linked(t, srv.URL, testTokOld, tokenFile, &Agent{})

	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); !errors.Is(err, errTokenInvalid) {
		t.Fatalf("a bare 401: %v, want the token-invalid sentinel", err)
	}
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); errors.Is(err, ErrRemoved) || errors.Is(err, errUninstall) {
		t.Fatalf("a bare 401 must not read as removed: %v", err)
	}
	if a.reloadToken(t.Context()) {
		t.Fatal("reloadToken changed with the same token still on disk")
	}
	if err := os.WriteFile(tokenFile, []byte(testTokFresh+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !a.reloadToken(t.Context()) {
		t.Fatal("a token put on the machine was not picked up")
	}
	if _, _, _ = a.do(t.Context(), "GET", "/machine/v1/poll", nil, nil); carried.Load() != "Bearer "+testTokFresh {
		t.Fatalf("the next call carried %q", carried.Load())
	}
	// a file whose content isn't a token's shape is not picked up (it would go into the env
	// file the service manager loads verbatim)
	if err := os.WriteFile(tokenFile, []byte("sbm_not-a-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a.reloadToken(t.Context()) {
		t.Fatal("a malformed token file was picked up")
	}
	expired.Store(true)
	if _, _, err := a.do(t.Context(), "GET", "/machine/v1/poll", nil, nil); !errors.Is(err, errTokenRotate) {
		t.Fatalf("poll on an expired token: %v, want errTokenRotate", err)
	}
	expired.Store(false)
	removed.Store(true)
	if _, _, err := a.do(context.Background(), "GET", "/machine/v1/poll", nil, nil); !errors.Is(err, errUninstall) {
		t.Fatalf("the removed header: %v, want errUninstall", err)
	}
}

// linked is a reaching the control plane at address with token.
func linked(t *testing.T, address, token, file string, a *Agent) *Agent {
	t.Helper()
	up, err := upstream.New(address, token, file, false)
	if err != nil {
		t.Fatal(err)
	}
	a.Up = up
	a.connect()
	return a
}
