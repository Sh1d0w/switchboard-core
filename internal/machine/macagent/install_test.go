package macagent

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/hostsvc"
)

// localDocker is this computer's Docker in a Docker app's place.
type localDocker struct{}

func (localDocker) Name() string { return "docker-desktop" }
func (localDocker) Command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", args...)
}
func (localDocker) Start(context.Context) error { return nil }

// answering is a Docker app that answers.
type answering struct{ localDocker }

func (answering) Command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "echo", "arm64")
}

// An install asks for the yes before it changes anything, keeps the token out of the service's
// file and everyone's reach, and ends once the machine is online; run again it repairs, with the
// token this machine rotated to; a removal leaves nothing.
func TestInstallAndRemove(t *testing.T) {
	good := tokOld
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+good {
			http.Error(w, "unknown machine", http.StatusUnauthorized)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	prog := filepath.Join(dir, "downloaded")
	_ = os.WriteFile(prog, []byte("swbctl"), 0o755)
	_ = os.WriteFile(prog+".sig", []byte("signature"), 0o600)
	old := selfExe
	t.Cleanup(func() { selfExe = old })
	selfExe = func() (string, error) { return prog, nil }

	home := filepath.Join(dir, "Home & <Son>")
	_ = os.Mkdir(home, 0o700)
	var out strings.Builder
	var calls []string
	session := errors.New("no such domain")
	s := &Setup{Folders: Folders{home}, Provider: answering{}, Out: &out}
	s.Launchctl = func(_ context.Context, args ...string) error {
		if args[0] == "print" {
			return session
		}
		calls = append(calls, args[0])
		if args[0] == "bootstrap" {
			_ = os.WriteFile(s.Log(), []byte("started the helper\n"), 0o600)
			return os.WriteFile(onlinePath(s.Data()), nil, 0o600)
		}
		return errors.New("not loaded")
	}
	asked := 0
	yes := func(string) error { asked++; return nil }
	j := Join{Server: srv.URL + "/", Token: tokOld, UpdateSig: prog + ".sig", Agree: func(string) error { return errors.New("no") }}
	if err := s.Install(t.Context(), j); err == nil || !strings.Contains(err.Error(), "sign in") {
		t.Errorf("nobody signed in: %v", err)
	}
	session = nil
	if err := s.Install(t.Context(), j); err == nil || err.Error() != "no" {
		t.Errorf("not accepted: %v", err)
	}
	if left, _ := os.ReadDir(home); len(left) != 0 || len(calls) != 0 {
		t.Errorf("not accepted, and there are %v, %q", left, calls)
	}
	j.Token, j.Agree = tokNew, yes
	if err := s.Install(t.Context(), j); err == nil || !strings.Contains(err.Error(), "refuses this machine token") {
		t.Errorf("a refused token: %v", err)
	}
	j.Token = tokOld
	if err := s.Install(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "started the helper") {
		t.Errorf("its log isn't shown: %s", &out)
	}
	bin := hostsvc.BinPath(home)
	for p, want := range map[string]string{bin: "swbctl", bin + ".sig": "signature", s.Token(): tokOld + "\n"} {
		if b, err := os.ReadFile(p); string(b) != want {
			t.Errorf("%s: %q, %v", p, b, err)
		}
	}
	for _, p := range []string{s.Token(), s.env()} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", p, fi, err)
		}
	}
	plist, _ := os.ReadFile(s.plist())
	if strings.Contains(string(plist), "sbm_") {
		t.Errorf("the service's file has the token: %s", plist)
	}
	var texts []string
	for d := xml.NewDecoder(strings.NewReader(string(plist))); ; {
		tok, err := d.Token()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("%v: %s", err, plist)
		}
		if c, ok := tok.(xml.CharData); ok {
			if s := strings.TrimSpace(string(c)); s != "" {
				texts = append(texts, s)
			}
		}
	}
	echo, _ := exec.LookPath("echo")
	want := []string{"Label", Label, "ProgramArguments", bin, "machine", "serve", "EnvironmentVariables", "SB_SERVER", srv.URL, "SB_TOKEN_FILE", s.Token(),
		"PATH", filepath.Dir(echo) + ":/usr/bin:/bin:/usr/sbin:/sbin",
		"RunAtLoad", "KeepAlive", "SuccessfulExit", "StandardOutPath", s.Log(), "StandardErrorPath", s.Log()}
	if strings.Join(texts, "|") != strings.Join(want, "|") {
		t.Errorf("the service's file:\n%q\nwant\n%q", texts, want)
	}

	// rotated since, and repaired with the command it was first given
	good = tokNew
	_ = os.WriteFile(s.Token(), []byte(tokNew), 0o600)
	for _, given := range []string{tokOld, ""} {
		j.Token = given
		if err := s.Install(t.Context(), j); err != nil {
			t.Fatalf("repaired with %q: %v", given, err)
		}
		if b, _ := os.ReadFile(s.Token()); strings.TrimSpace(string(b)) != tokNew {
			t.Errorf("repaired with %q, its token is %q", given, b)
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
	if err := s.RemoveFiles(); err != nil {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("left %s", p)
		}
		return err
	})
}
