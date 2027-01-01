package setup_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"debug/elf"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// fakeReleases is the release download: it records what was asked and hands out a file, and
// the release's swbctl.sig (sig; nil: "not found").
type fakeReleases struct {
	asked    []string
	path     string
	err      error
	sig      func(version string) []byte
	sigAsked []string
}

func (f *fakeReleases) Fetch(_ context.Context, version string, p release.Platform, progress func(done, total int64)) (string, error) {
	f.asked = append(f.asked, version+" "+p.Arch)
	if f.err != nil {
		return "", f.err
	}
	if f.path == "" {
		return "", fmt.Errorf("release %s has no swbctl for %s", version, p)
	}
	for _, d := range []int64{0, 4 << 20, 9 << 20, 12 << 20} {
		progress(d, 12<<20)
	}
	return f.path, nil
}

func (f *fakeReleases) UpdateSig(_ context.Context, version string) ([]byte, error) {
	f.sigAsked = append(f.sigAsked, version)
	if f.sig == nil {
		return nil, fmt.Errorf("release %s not found", version)
	}
	return f.sig(version), nil
}

// signedManifest is release version's manifest listing body as swbctl for every CPU, and its
// signature by priv (manifest.json.sig's content).
func signedManifest(priv ed25519.PrivateKey, version, body string) (manifest, sig []byte) {
	assets := map[string]string{}
	for _, a := range []string{"amd64", "arm64"} {
		sum := sha256.Sum256([]byte(body))
		assets[a] = fmt.Sprintf(`{"sha256":%q,"size":%d}`, hex.EncodeToString(sum[:]), len(body))
	}
	m := fmt.Sprintf(`{"version":%q,"commit":"abc","api":2,"api_min":1,"protocol":3,"setup_schema":1,"assets":{"swbctl-linux-amd64":%s,"swbctl-linux-arm64":%s}}`+"\n",
		version, assets["amd64"], assets["arm64"])
	return []byte(m), []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(m))) + "\n")
}

// signedSig is release version's swbctl.sig for body.
func signedSig(priv ed25519.PrivateKey, version, body string) []byte {
	return release.MarshalUpdateSig(signedManifest(priv, version, body))
}

// signedCache puts release version's swbctl for every CPU into cache, signed by priv, with
// body as the binary, as release.Fetcher keeps it (swbctl.sig too); it returns the arm64
// binary's path.
func signedCache(t *testing.T, cache string, priv ed25519.PrivateKey, version, body string) string {
	t.Helper()
	dir := filepath.Join(cache, version)
	for _, a := range []string{"amd64", "arm64"} {
		p := filepath.Join(dir, "linux-"+a, "swbctl")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o755)
	}
	m, sig := signedManifest(priv, version, body)
	os.WriteFile(filepath.Join(dir, "manifest.json"), m, 0o644)
	os.WriteFile(filepath.Join(dir, "manifest.json.sig"), sig, 0o644)
	os.WriteFile(filepath.Join(dir, "swbctl.sig"), release.MarshalUpdateSig(m, sig), 0o644)
	return filepath.Join(dir, "linux-arm64", "swbctl")
}

// A server on another CPU (arm64, from amd64): the release cache's swbctl of this very version
// when its signature and hash check out; a changed cache file is downloaded anew; a failed
// download, or a build that isn't a release, names --binary.
func TestOtherCPUBinaryOrder(t *testing.T) {
	opts := setup.Options{Mode: "server", Target: "me@box", Network: "local", Version: "0.2.0"}
	var priv ed25519.PrivateKey
	newArm := func(t *testing.T) (*harness, *fakeReleases) {
		h := newHarness(t)
		priv = h.priv
		h.sb.Switch(t, "arch", "aarch64\n")
		h.sb.Switch(t, "nopasswd", "")
		h.sb.InstallDocker(t)
		h.deps.CacheDir = filepath.Join(h.sb.Home, ".cache", "switchboard", "releases")
		f := &fakeReleases{}
		h.deps.Releases = f
		return h, f
	}

	t.Run("verified cache", func(t *testing.T) {
		h, f := newArm(t)
		body := fakeSwbctl + "# the cache's arm64\n"
		signedCache(t, h.deps.CacheDir, priv, "0.2.0", body)
		if _, err := h.run(opts, nil); err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if got := h.sb.Read("remote/.local/bin/swbctl"); got != body {
			t.Fatalf("installed %q", got)
		}
		if len(f.asked) != 0 {
			t.Fatalf("downloaded: %v", f.asked)
		}
	})

	t.Run("changed cache file", func(t *testing.T) {
		h, f := newArm(t)
		bin := signedCache(t, h.deps.CacheDir, priv, "0.2.0", fakeSwbctl+"# the cache's arm64\n")
		os.WriteFile(bin, []byte(fakeSwbctl+"# changed by someone\n"), 0o755)
		fetched := fakeSwbctl + "# downloaded arm64\n"
		f.path = filepath.Join(t.TempDir(), "swbctl")
		os.WriteFile(f.path, []byte(fetched), 0o755)
		ev, err := h.run(opts, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if got := h.sb.Read("remote/.local/bin/swbctl"); got != fetched {
			t.Fatalf("installed %q", got)
		}
		if strings.Join(f.asked, ",") != "0.2.0 arm64" {
			t.Fatalf("asked %v", f.asked)
		}
		progress := false
		for _, e := range ev {
			progress = progress || e.Type == ui.EventProgress && e.Progress.ID == "download"
		}
		if !progress {
			t.Fatal("no download progress")
		}
		golden(t, "server-download", ev)
	})

	t.Run("download fails", func(t *testing.T) {
		h, f := newArm(t)
		f.err = errors.New("release 0.2.0 not found")
		ev, err := h.run(opts, nil)
		msg := ev[len(ev)-1].Err.Message
		if code(err) != ui.ExitFailed || !strings.Contains(msg, "release 0.2.0 not found") || !strings.Contains(msg, "--binary") {
			t.Fatalf("exit %d %q", code(err), msg)
		}
	})

	t.Run("not a release", func(t *testing.T) {
		h, f := newArm(t)
		o := opts
		o.Version = "0.2.1-dev.3+gabcdef0"
		signedCache(t, h.deps.CacheDir, priv, "0.2.0", fakeSwbctl)
		ev, err := h.run(o, nil)
		msg := ev[len(ev)-1].Err.Message
		if code(err) != ui.ExitUsage || !strings.Contains(msg, "not a release") || !strings.Contains(msg, "--binary") || len(f.asked) != 0 {
			t.Fatalf("exit %d %q %v", code(err), msg, f.asked)
		}
	})
}

// --binary must be a program for Linux: a FIFO (never opened: it would hang), a folder or a
// shared library is refused as a usage error; a .sig that is a FIFO is passed over.
func TestBinaryFlagRefusesWhatIsntAProgram(t *testing.T) {
	d := t.TempDir()
	fifo := filepath.Join(d, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	paths := []string{fifo, d}
	if libs, _ := filepath.Glob("/usr/lib*/libm.so.6"); len(libs) > 0 {
		paths = append(paths, libs[0])
	}
	if libs, _ := filepath.Glob("/usr/lib/*-linux-gnu/libm.so.6"); len(libs) > 0 {
		paths = append(paths, libs[0])
	}
	for _, p := range paths {
		h := newHarness(t)
		h.sb.NativeCPU(t)
		done := make(chan struct{})
		var ev []ui.Event
		var err error
		go func() {
			ev, err = h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local", Binary: p}, nil)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: hangs", p)
		}
		want := "isn't a Linux program (--binary)"
		if p == fifo || p == d {
			want = "isn't a file (--binary)"
		}
		if code(err) != ui.ExitUsage || !strings.Contains(ev[len(ev)-1].Err.Message, want) {
			t.Fatalf("%s: exit %d %+v", p, code(err), ev[len(ev)-1].Err)
		}
	}
}

// --binary for another CPU than the target's is refused (here: this test program itself).
func TestBinaryFlagRefusesAnotherCPU(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	other := "amd64" // (the sandbox's default)
	if runtime.GOARCH == "amd64" {
		other = "arm64"
		h.sb.Switch(t, "arch", "aarch64\n")
	}
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local", Binary: self}, nil)
	want := " is for " + runtime.GOARCH + ", and me@box is " + other + " (--binary)"
	if code(err) != ui.ExitUsage || !strings.Contains(ev[len(ev)-1].Err.Message, want) {
		t.Fatalf("exit %d %+v", code(err), ev[len(ev)-1].Err)
	}
}

// A static PIE (ET_DYN, no interpreter, DF_1_PIE) is a program: --binary takes it. (Built
// with cgo and -static-pie; skipped without a C toolchain.)
func TestBinaryFlagTakesAStaticPIE(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Go program")
	}
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "go.mod"), []byte("module example.com/sw\n\ngo 1.22\n"), 0o644)
	os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"0.2.1-dev.1+gabc1234\") }\n"), 0o644)
	bin := filepath.Join(t.TempDir(), "swbctl")
	cmd := exec.Command("go", "build", "-buildmode=pie", "-ldflags", "-linkmode=external -extldflags=-static-pie", "-o", bin, ".")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1", "GOWORK=off", "GOFLAGS=")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("no static PIE here: %v\n%s", err, b)
	}
	f, err := elf.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			t.Fatal("it has an interpreter: not a static PIE")
		}
	}
	if f.Type != elf.ET_DYN {
		t.Fatalf("type %v", f.Type)
	}
	f.Close()
	h := newHarness(t)
	h.sb.NativeCPU(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.InstallDocker(t)
	if _, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local", Binary: bin}, nil); err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
}
