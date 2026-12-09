package machine

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
