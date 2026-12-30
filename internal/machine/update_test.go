package machine

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/release/releasetest"
)

// Review M3: a machine that isn't a development build runs its control plane's binary only as
// a signed release (GET /machine/v1/binary.sig), checked before it is run at all; it follows the
// control plane's build exactly, older too. A development machine takes any, as before.
func TestMachineUpdateSigned(t *testing.T) {
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	releasetest.UseKeys(t, priv.Public().(ed25519.PublicKey))
	ran := filepath.Join(dir, "ran")
	bin := fmt.Sprintf("#!/bin/sh\necho run >> %s\necho 0.2.0\n", ran) // the control plane's: release 0.2.0
	sum := sha256.Sum256([]byte(bin))
	manifest := []byte(fmt.Sprintf(`{"version":"0.2.0","commit":"abc","api":2,"api_min":1,"protocol":3,"setup_schema":1,"assets":{%q:{"sha256":%q,"size":%d}}}`,
		release.BinaryAsset(runtime.GOARCH), hex.EncodeToString(sum[:]), len(bin)))
	sigOf := func(k ed25519.PrivateKey) string {
		return string(release.MarshalUpdateSig(manifest, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(k, manifest)))))
	}
	var served, servedSig string
	binaryGets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sbm_test" {
			http.Error(w, "unknown machine", 401)
			return
		}
		switch r.URL.Path {
		case "/machine/v1/binary":
			binaryGets++
			fmt.Fprint(w, served)
		case "/machine/v1/binary.sig":
			if servedSig == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, servedSig)
		}
	}))
	t.Cleanup(srv.Close)

	exe := filepath.Join(dir, "swbctl")
	self := filepath.Join(dir, "self") // what this machine runs
	os.WriteFile(self, []byte("this build"), 0o755)
	var execed string
	oldExe, oldRun, oldExec, oldBuild := selfExe, runningSelf, execSelf, core.Build
	selfExe = func() (string, error) { return exe, nil }
	runningSelf = func() string { return self }
	execSelf = func(p string, _, _ []string) error {
		execed = p
		// nothing staged left behind: the exec replaces the process, so no deferred clean-up runs
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".new") {
				t.Errorf("%s left at the exec", e.Name())
			}
		}
		return nil
	}
	t.Cleanup(func() { selfExe, runningSelf, execSelf, core.Build = oldExe, oldRun, oldExec, oldBuild })
	a := &Agent{Server: srv.URL, Token: "sbm_test", client: srv.Client()}

	try := func(name, build, binary, sig, want string) {
		t.Helper()
		core.Build, served, servedSig, execed = build, binary, sig, ""
		os.WriteFile(exe, []byte("old"), 0o755)
		os.Remove(ran)
		os.Remove(exe + ".sig")
		os.Remove(exe + ".old")
		err := a.update(context.Background())
		if want == "" {
			if err != nil || execed != exe {
				t.Errorf("%s: %v (exec'd %q)", name, err, execed)
			}
			if b, _ := os.ReadFile(exe); string(b) != binary {
				t.Errorf("%s: swbctl is %q", name, b)
			}
			// (review N5) the checked signature beside it, the build it replaced kept as .old
			if b, _ := os.ReadFile(exe + ".sig"); string(b) != sig {
				t.Errorf("%s: swbctl.sig is %q, want %q", name, b, sig)
			}
			if b, _ := os.ReadFile(exe + ".old"); string(b) != "this build" {
				t.Errorf("%s: swbctl.old is %q", name, b)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v (want %q)", name, err, want)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("%s: the refused binary was run", name)
		}
		if b, _ := os.ReadFile(exe); string(b) != "old" || execed != "" {
			t.Errorf("%s: replaced (%q) or exec'd", name, b)
		}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".new") {
				t.Errorf("%s: left %s", name, e.Name())
			}
		}
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	try("release machine, unsigned control plane", "0.3.0", bin, "", "serves no signature")
	if binaryGets != 0 { // (refused before it's downloaded: a machine checks every 5 minutes)
		t.Errorf("an unsigned control plane's binary was downloaded %d times", binaryGets)
	}
	try("release machine, another key", "0.3.0", bin, sigOf(other), "doesn't verify")
	try("release machine, another binary", "0.3.0", strings.Replace(bin, "0.2.0", "0.2.0 ", 1), sigOf(priv), "isn't release 0.2.0's")
	try("a stamp of another shape, unsigned", "0.3.0+local", bin, "", "serves no signature")
	// signed: taken, but never older than the machine (review S6)
	try("release machine, signed, back to 0.2.0", "0.3.0", bin, sigOf(priv), "never goes back")
	try("release machine, signed, up to 0.2.0", "0.1.9", bin, sigOf(priv), "")
	// a development machine takes an unsigned binary, as before
	try("development machine, unsigned", "0.3.1-dev.4+gabcdef0", bin, "", "")
}

// setFor sets a variable of the package for one test.
func setFor[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// A download that goes quiet on an open connection is given up, tried again and told to the
// control plane: it used to be waited on for ever, and the machine stayed offline with nothing
// in its log.
func TestMachineUpdateStalls(t *testing.T) {
	dir := t.TempDir()
	exe, self := filepath.Join(dir, "swbctl"), filepath.Join(dir, "self")
	for _, p := range []string{exe, self} {
		if err := os.WriteFile(p, []byte("old "+p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	over := make(chan struct{})
	errs := make(chan string, 10)
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/v1/hello":
			var req struct {
				UpdateError string `json:"update_error"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			errs <- req.UpdateError
			http.Error(w, "this machine runs a different Switchboard", http.StatusConflict)
		case "/machine/v1/binary":
			if downloads.Add(1) == 1 {
				w.Header().Set("Content-Length", "1000")
				fmt.Fprint(w, "partial")
				w.(http.Flusher).Flush()
				<-over
				return
			}
			fmt.Fprint(w, "#!/bin/sh\necho 0.2.0\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(over) })

	setFor(t, &core.Build, "dev")
	setFor(t, &release.DownloadStall, 200*time.Millisecond)
	setFor(t, &updateRetry, 0)
	setFor(t, &selfExe, func() (string, error) { return exe, nil })
	setFor(t, &runningSelf, func() string { return self })
	ctx, cancel := context.WithCancel(t.Context())
	setFor(t, &execSelf, func(string, []string, []string) error {
		cancel()
		return errors.New("exec'd (test)")
	})
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	a := &Agent{Server: srv.URL, Token: testTokOld, TokenFile: filepath.Join(t.TempDir(), "token"), DataDir: t.TempDir(), RunDir: t.TempDir()}
	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "#!/bin/sh\necho 0.2.0\n" {
		t.Errorf("not updated on the second try: %q", b)
	}
	if first, second := <-errs, <-errs; first != "" || !strings.Contains(second, "stalled") {
		t.Errorf("the hellos said %q, then %q", first, second)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".swbctl.*.new")); len(left) != 0 {
		t.Errorf("left %q", left)
	}
}

// A control plane that takes the connection and never answers doesn't hold the agent either.
func TestMachineCallsUnanswered(t *testing.T) {
	over := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-over }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(over) })
	setFor(t, &callMax, 100*time.Millisecond)
	setFor(t, &answerMax, 100*time.Millisecond)
	setFor(t, &core.Build, "0.1.0")
	setFor(t, &selfExe, func() (string, error) { return filepath.Join(t.TempDir(), "swbctl"), nil })
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	a := &Agent{Server: srv.URL, Token: testTokOld, client: srv.Client(), DataDir: t.TempDir()}
	for name, call := range map[string]func(context.Context) error{
		"hello": a.session, "rotation": a.rotateToken,
		"memory": func(ctx context.Context) error { return a.syncMemory(ctx, "pj_1234567890") },
		"skills": func(ctx context.Context) error { return a.syncSkills(ctx, "pj_1234567890") },
	} {
		if err := call(t.Context()); !errors.Is(err, context.DeadlineExceeded) && (err == nil || !strings.Contains(err.Error(), "no answer for 100ms")) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// (its signature is asked for first: not answered isn't "serves none")
	if err := a.update(t.Context()); err == nil || !strings.Contains(err.Error(), "no answer for 100ms") {
		t.Errorf("update: %v", err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// slowBody gives a tenth of b every 30 s, until ctx ends.
type slowBody struct {
	ctx  context.Context
	b    []byte
	step int
}

func (s *slowBody) Read(p []byte) (int, error) {
	if len(s.b) == 0 {
		return 0, io.EOF
	}
	select {
	case <-s.ctx.Done():
		return 0, s.ctx.Err()
	case <-time.After(30 * time.Second):
	}
	n := copy(p[:min(len(p), s.step)], s.b)
	s.b = s.b[n:]
	return n, nil
}

func (s *slowBody) Close() error { return nil }

// A slow answer that keeps coming is waited for, however long it takes (on a fake clock).
func TestMachineSkillsSlowButMoving(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	skill := "slow but whole"
	if err := tw.WriteHeader(&tar.Header{Name: "a/SKILL.md", Mode: 0o644, Size: int64(len(skill))}); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(tw, skill)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		a := &Agent{Server: "https://box", Token: testTokOld, DataDir: dir, client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: &slowBody{ctx: r.Context(), b: buf.Bytes(), step: buf.Len()/10 + 1}}, nil
		})}}
		start := time.Now()
		if err := a.syncSkills(t.Context(), "pj_1234567890"); err != nil {
			t.Fatalf("after %s: %v", time.Since(start), err)
		}
		if d := time.Since(start); d <= callMax {
			t.Errorf("took %s: not past the limit this is about", d)
		}
		if b, _ := os.ReadFile(filepath.Join(a.skillsDir("pj_1234567890"), "a", "SKILL.md")); string(b) != skill {
			t.Errorf("the skill is %q", b)
		}
	})
}
