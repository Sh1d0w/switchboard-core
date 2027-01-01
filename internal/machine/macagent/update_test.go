package macagent

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// The Mac takes two programs of its control plane's: its own, and the helper's for the VM's CPU,
// kept in its data folder by build, with the earlier ones gone. A token due to rotate is rotated
// and the fetch made again.
func TestProgramsFromTheControlPlane(t *testing.T) {
	good, due := tokOld, true
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+good {
			http.Error(w, "unknown machine", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/machine/v1/binary.sig":
			if due {
				w.Header().Set(core.MachineRotateHeader, "1")
				http.Error(w, "rotate first", http.StatusForbidden)
				return
			}
			http.NotFound(w, r)
		case "/machine/v1/binary":
			asked = append(asked, r.URL.RawQuery)
			fmt.Fprint(w, "#!/bin/sh\necho 9.9.9\n")
		case rotatePath:
			good, due = tokNew, false
			fmt.Fprintf(w, `{"token":%q}`, tokNew)
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	up, err := upstream.New(srv.URL, tokOld, filepath.Join(dir, "token"), false)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{Up: up, DataDir: filepath.Join(dir, "data")}
	p := release.Platform{OS: "linux", Arch: "other"}
	_ = os.Mkdir(a.DataDir, 0o700)
	old := filepath.Join(a.DataDir, release.BinaryAsset(p)+"-0.1.0")
	_ = os.WriteFile(old, nil, 0o600)
	path, err := a.program(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "9.9.9") {
		t.Errorf("the helper's program: %q", b)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("an earlier build's program is still there")
	}
	if again, err := a.program(t.Context(), p); err != nil || again != path || len(asked) != 1 {
		t.Errorf("fetched again: %v, %v, asked %q", again, err, asked)
	}

	exe := filepath.Join(dir, "swbctl")
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	oldExe, oldSelf, oldExec := selfExe, runningSelf, execSelf
	t.Cleanup(func() { selfExe, runningSelf, execSelf = oldExe, oldSelf, oldExec })
	ran := ""
	selfExe, runningSelf = func() (string, error) { return exe, nil }, func() string { return exe }
	execSelf = func(p string, _, _ []string) error { ran = p; return nil }
	if err := a.update(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); ran == "" || !strings.Contains(string(b), "9.9.9") {
		t.Errorf("after the update: ran %q, %q", ran, b)
	}
	if want := []string{"arch=other&os=linux", ""}; strings.Join(asked, "|") != strings.Join(want, "|") {
		t.Errorf("asked for %q, want %q", asked, want)
	}
}
