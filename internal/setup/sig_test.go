package setup_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// The release's swbctl.sig goes beside every release swbctl the setup installs as a server
// (~/.local/bin/swbctl.sig): a server serves it to its machines (GET /machine/v1/binary.sig),
// and a machine that isn't a development build follows only a signed release.

// stepWarnings are the warnings of step id's "ok".
func stepWarnings(ev []ui.Event, id string) []string {
	var w []string
	for _, e := range ev {
		if e.Type == ui.EventStep && e.Step.ID == id && e.Step.State == ui.StateOK {
			w = append(w, e.Step.Warnings...)
		}
	}
	return w
}

const remoteSig = "remote/.local/bin/swbctl.sig"

func TestServerSignature(t *testing.T) {
	opts := setup.Options{Mode: "server", Target: "me@box", Network: "local"}
	newServer := func(t *testing.T) (*harness, *fakeReleases) {
		h := newHarness(t)
		h.sb.Switch(t, "nopasswd", "")
		h.sb.InstallDocker(t)
		return h, h.deps.Releases.(*fakeReleases)
	}
	seedStale := func(h *harness) {
		os.MkdirAll(filepath.Join(h.sb.Remote, ".local/bin"), 0o755)
		os.WriteFile(filepath.Join(h.sb.Remote, ".local/bin/swbctl.sig"), []byte("stale\n"), 0o644)
	}

	t.Run("this program, its release's signature downloaded", func(t *testing.T) {
		h, f := newServer(t)
		ev, err := h.run(opts, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if got, want := h.sb.Read(remoteSig), string(signedSig(h.priv, "0.2.0", fakeSwbctl)); got != want {
			t.Fatalf("swbctl.sig: %q, want %q", got, want)
		}
		if w := stepWarnings(ev, "install"); len(w) != 0 || strings.Join(f.sigAsked, ",") != "0.2.0" {
			t.Fatalf("warnings %q, asked %v", w, f.sigAsked)
		}
	})

	t.Run("this program, from the release cache", func(t *testing.T) {
		h, f := newServer(t)
		h.deps.CacheDir = filepath.Join(h.sb.Home, ".cache", "switchboard", "releases")
		signedCache(t, h.deps.CacheDir, h.priv, "0.2.0", fakeSwbctl)
		if _, err := h.run(opts, nil); err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if got, want := h.sb.Read(remoteSig), string(signedSig(h.priv, "0.2.0", fakeSwbctl)); got != want {
			t.Fatalf("swbctl.sig: %q", got)
		}
		if len(f.sigAsked) != 0 {
			t.Fatalf("downloaded: %v", f.sigAsked)
		}
	})

	t.Run("this program, the signature kept beside it", func(t *testing.T) {
		h, f := newServer(t)
		self, _ := h.deps.Host.Executable()
		os.WriteFile(self+".sig", signedSig(h.priv, "0.2.0", fakeSwbctl), 0o644)
		if _, err := h.run(opts, nil); err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if h.sb.Read(remoteSig) == "" || len(f.sigAsked) != 0 {
			t.Fatalf("swbctl.sig %q, asked %v", h.sb.Read(remoteSig), f.sigAsked)
		}
	})

	t.Run("none to be had: warned, a stale one removed", func(t *testing.T) {
		h, f := newServer(t)
		f.sig = nil
		seedStale(h)
		ev, err := h.run(opts, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		golden(t, "server-unsigned", ev) // (the views' fixture for the warning)
		w := stepWarnings(ev, "install")
		if len(w) != 1 || !strings.Contains(w[0], "release 0.2.0 not found") || !strings.Contains(w[0], "won't follow this server") ||
			!strings.Contains(w[0], "swbctl release fetch --version 0.2.0") || !strings.Contains(w[0], "~/.local/bin/swbctl.sig on me@box") {
			t.Fatalf("warnings %q", w)
		}
		if _, err := os.Stat(filepath.Join(h.sb.Remote, ".local/bin/swbctl.sig")); err == nil {
			t.Fatal("a stale swbctl.sig was left beside the new swbctl")
		}
	})

	t.Run("a build of the release's version that isn't the release's bytes", func(t *testing.T) {
		h, f := newServer(t)
		f.sig = func(v string) []byte { return signedSig(h.priv, v, "the real release's bytes") }
		ev, err := h.run(opts, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if w := stepWarnings(ev, "install"); len(w) != 1 || !strings.Contains(w[0], "isn't that release's own build") {
			t.Fatalf("warnings %q", w)
		}
		if h.sb.Read(remoteSig) != "" {
			t.Fatal("installed a signature that doesn't vouch for the binary")
		}
	})

	t.Run("a development build needs none", func(t *testing.T) {
		h, f := newServer(t)
		seedStale(h)
		o := opts
		o.Version = "0.2.1-dev.3+gabcdef0"
		ev, err := h.run(o, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if w := stepWarnings(ev, "install"); len(w) != 0 || len(f.sigAsked) != 0 {
			t.Fatalf("warnings %q, asked %v", w, f.sigAsked)
		}
		if _, err := os.Stat(filepath.Join(h.sb.Remote, ".local/bin/swbctl.sig")); err == nil {
			t.Fatal("a stale swbctl.sig was left beside the new swbctl")
		}
	})

	t.Run("a newer install is kept with its own", func(t *testing.T) {
		h, f := newServer(t)
		f.sig = nil // (none for the copied one: no warning either, it isn't installed)
		seedStale(h)
		os.WriteFile(filepath.Join(h.sb.Remote, ".local/bin/swbctl"), []byte("#!/bin/sh\necho 9.1.0\n"), 0o755)
		ev, err := h.run(opts, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if h.sb.Read(remoteSig) != "stale\n" {
			t.Fatalf("the kept install's swbctl.sig was touched: %q", h.sb.Read(remoteSig))
		}
		if w := stepWarnings(ev, "install"); len(w) != 0 {
			t.Fatalf("warned about a swbctl that wasn't installed: %q", w)
		}
	})

	t.Run("another CPU, from the cache", func(t *testing.T) {
		h, f := newServer(t)
		h.sb.Switch(t, "arch", "aarch64\n")
		h.deps.CacheDir = filepath.Join(h.sb.Home, ".cache", "switchboard", "releases")
		body := fakeSwbctl + "# the cache's arm64\n"
		signedCache(t, h.deps.CacheDir, h.priv, "0.2.0", body)
		if _, err := h.run(opts, nil); err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if got, want := h.sb.Read(remoteSig), string(signedSig(h.priv, "0.2.0", body)); got != want || len(f.sigAsked) != 0 {
			t.Fatalf("swbctl.sig %q, asked %v", got, f.sigAsked)
		}
	})
}

// buildStamped builds a small Go program for this CPU whose …/internal/core.Build is
// stamped version ("": not stamped), as release.yml builds swbctl (-trimpath, -X).
func buildStamped(t *testing.T, version string, flags ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a Go program")
	}
	src := t.TempDir()
	files := map[string]string{
		"go.mod":                "module example.com/sw\n\ngo 1.22\n",
		"internal/core/core.go": "package core\n\nvar Build = \"dev\"\n",
		// it prints its version, and installs itself as swbctl install-self does (setup-host.sh)
		"main.go": `package main

import (
	"fmt"
	"os"
	"strings"

	"example.com/sw/internal/core"
)

func main() {
	if len(os.Args) > 2 && os.Args[1] == "install-self" {
		self, _ := os.Executable()
		b, _ := os.ReadFile(self)
		dst := os.Args[2]
		os.WriteFile(dst+".new", b, 0o755)
		os.Rename(dst+".new", dst)
		os.Remove(dst + ".sig")
		if len(os.Args) > 3 && strings.HasPrefix(os.Args[3], "--sig=") {
			sig, _ := os.ReadFile(strings.TrimPrefix(os.Args[3], "--sig="))
			os.WriteFile(dst+".sig", sig, 0o644)
		}
		return
	}
	fmt.Println(core.Build)
}
`,
	}
	for n, b := range files {
		os.MkdirAll(filepath.Join(src, filepath.Dir(n)), 0o755)
		os.WriteFile(filepath.Join(src, n), []byte(b), 0o644)
	}
	out := filepath.Join(t.TempDir(), "swbctl")
	args := append([]string{"build", "-trimpath", "-o", out}, flags...)
	if version != "" {
		args = append(args, "-ldflags", "-X example.com/sw/internal/core.Build="+version)
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	return out
}

// --binary PATH: PATH.sig, checked to vouch for PATH; a release build without a valid one is
// installed with a warning; a development build needs none. (The Go builds stand in for swbctl
// in the script too: they print their version.)
func TestBinaryFlagSignature(t *testing.T) {
	stamped := buildStamped(t, "0.2.0")
	dev := buildStamped(t, "")
	stripped := buildStamped(t, "", "-ldflags=-s -X example.com/sw/internal/core.Build=0.2.0")
	// run installs a copy of build with --binary; sig (given the harness) is PATH.sig's content,
	// nil: none
	run := func(t *testing.T, build string, sig func(h *harness, body string) []byte) (*harness, []ui.Event) {
		h := newHarness(t)
		h.sb.NativeCPU(t)
		h.sb.Switch(t, "nopasswd", "")
		h.sb.InstallDocker(t)
		b, _ := os.ReadFile(build)
		bin := filepath.Join(t.TempDir(), "swbctl")
		os.WriteFile(bin, b, 0o755)
		if sig != nil {
			os.WriteFile(bin+".sig", sig(h, string(b)), 0o644)
		}
		ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local", Binary: bin}, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if got := h.sb.Read("remote/.local/bin/swbctl"); got != string(b) {
			t.Fatal("--binary wasn't installed")
		}
		if f := h.deps.Releases.(*fakeReleases); len(f.sigAsked) != 0 || len(f.asked) != 0 {
			t.Fatalf("asked the releases: %v %v", f.asked, f.sigAsked)
		}
		return h, ev
	}

	t.Run("PATH.sig vouches for it", func(t *testing.T) {
		var want []byte
		h, ev := run(t, stamped, func(h *harness, body string) []byte { want = signedSig(h.priv, "0.2.0", body); return want })
		if got := h.sb.Read(remoteSig); got != string(want) {
			t.Fatalf("swbctl.sig %q", got)
		}
		if w := stepWarnings(ev, "install"); len(w) != 0 {
			t.Fatalf("warnings %q", w)
		}
	})

	t.Run("PATH.sig is another binary's", func(t *testing.T) {
		h, ev := run(t, stamped, func(h *harness, _ string) []byte { return signedSig(h.priv, "0.2.0", "another build") })
		if w := stepWarnings(ev, "install"); len(w) != 1 || !strings.Contains(w[0], ".sig doesn't vouch for it") || !strings.Contains(w[0], "(0.2.0)") {
			t.Fatalf("warnings %q", w)
		}
		if h.sb.Read(remoteSig) != "" {
			t.Fatal("installed a signature that doesn't vouch for the binary")
		}
	})

	t.Run("no PATH.sig, a release build", func(t *testing.T) {
		h, ev := run(t, stamped, nil)
		if w := stepWarnings(ev, "install"); len(w) != 1 || !strings.Contains(w[0], "there is no swbctl.sig beside") || !strings.Contains(w[0], "--version 0.2.0") {
			t.Fatalf("warnings %q", w)
		}
		if h.sb.Read(remoteSig) != "" {
			t.Fatal("a swbctl.sig appeared")
		}
	})

	t.Run("PATH.sig is a FIFO: passed over, never opened", func(t *testing.T) {
		h := newHarness(t)
		h.sb.NativeCPU(t)
		h.sb.Switch(t, "nopasswd", "")
		h.sb.InstallDocker(t)
		b, _ := os.ReadFile(stamped)
		bin := filepath.Join(t.TempDir(), "swbctl")
		os.WriteFile(bin, b, 0o755)
		if err := syscall.Mkfifo(bin+".sig", 0o600); err != nil {
			t.Fatal(err)
		}
		ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local", Binary: bin}, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		if w := stepWarnings(ev, "install"); len(w) != 1 || !strings.Contains(w[0], "isn't a regular file") {
			t.Fatalf("warnings %q", w)
		}
	})

	t.Run("no PATH.sig, a development build", func(t *testing.T) {
		_, ev := run(t, dev, nil)
		if w := stepWarnings(ev, "install"); len(w) != 0 {
			t.Fatalf("warnings %q", w)
		}
	})

	t.Run("no PATH.sig, a build that can't be told", func(t *testing.T) {
		_, ev := run(t, stripped, nil)
		if w := stepWarnings(ev, "install"); len(w) != 1 || !strings.Contains(w[0], "a build of unknown version") {
			t.Fatalf("warnings %q", w)
		}
	})
}

// --here: the signature beside ~/.local/bin/swbctl too, the same way; a newer install that is
// kept keeps its own.
func TestHereSignature(t *testing.T) {
	sigPath := func(f *fakeHost) string { return filepath.Join(f.home, ".local/bin/swbctl.sig") }
	seedStale := func(f *fakeHost) {
		os.MkdirAll(filepath.Join(f.home, ".local/bin"), 0o755)
		os.WriteFile(sigPath(f), []byte("stale\n"), 0o644)
	}

	t.Run("a release", func(t *testing.T) {
		f := newFakeHost(t)
		seedStale(f)
		h := newHarness(t)
		h.deps.Host = f
		ev, err := h.run(setup.Options{Mode: "server", Here: true, Version: "0.2.0"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		exe, _ := os.ReadFile(f.exe)
		if got, _ := os.ReadFile(sigPath(f)); string(got) != string(signedSig(h.priv, "0.2.0", string(exe))) {
			t.Fatalf("swbctl.sig %q", got)
		}
		if w := stepWarnings(ev, "check"); len(w) != 0 {
			t.Fatalf("warnings %q", w)
		}
		// again, run from there: the same signature stays
		f.exe = filepath.Join(f.home, ".local/bin/swbctl")
		if _, err := h.run(setup.Options{Mode: "server", Here: true, Version: "0.2.0"}, nil); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(sigPath(f)); string(got) != string(signedSig(h.priv, "0.2.0", string(exe))) {
			t.Fatalf("swbctl.sig %q", got)
		}
	})

	t.Run("none to be had", func(t *testing.T) {
		f := newFakeHost(t)
		seedStale(f)
		h := newHarness(t)
		h.deps.Host = f
		h.deps.Releases.(*fakeReleases).sig = nil
		ev, err := h.run(setup.Options{Mode: "server", Here: true, Version: "0.2.0"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if w := stepWarnings(ev, "check"); len(w) != 1 || !strings.Contains(w[0], "on this computer") || !strings.Contains(w[0], "won't follow this server") {
			t.Fatalf("warnings %q", w)
		}
		if _, err := os.Stat(sigPath(f)); err == nil {
			t.Fatal("a stale swbctl.sig was left")
		}
	})

	t.Run("a development build", func(t *testing.T) {
		f := newFakeHost(t)
		os.WriteFile(f.exe, []byte("#!/bin/sh\necho 0.2.1-dev.2+g1234567\n"), 0o755)
		seedStale(f)
		h := newHarness(t)
		h.deps.Host = f
		ev, err := h.run(setup.Options{Mode: "server", Here: true, Version: "0.2.1-dev.2+g1234567"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if w := stepWarnings(ev, "check"); len(w) != 0 || len(h.deps.Releases.(*fakeReleases).sigAsked) != 0 {
			t.Fatalf("warnings %q", w)
		}
		if _, err := os.Stat(sigPath(f)); err == nil {
			t.Fatal("a stale swbctl.sig was left")
		}
	})

	t.Run("a newer install is kept with its own", func(t *testing.T) {
		f := newFakeHost(t)
		seedStale(f)
		os.WriteFile(filepath.Join(f.home, ".local/bin/swbctl"), []byte("newer"), 0o755)
		f.installed = "0.3.0"
		h := newHarness(t)
		h.deps.Host = f
		if _, err := h.run(setup.Options{Mode: "server", Here: true, Version: "0.2.0"}, nil); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(sigPath(f)); string(got) != "stale\n" || len(h.deps.Releases.(*fakeReleases).sigAsked) != 0 {
			t.Fatalf("swbctl.sig %q", got)
		}
	})
}

// remoteHome is "this computer" with its HOME in the sandbox's remote: --here with a network
// runs the script here (the Local transport).
type remoteHome struct {
	selfHost
	home string
}

func (r remoteHome) Home() string { return r.home }

// --here with a network (the script, run on this computer): the signature lands too.
func TestHereScriptSignature(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	withCheck := strings.Replace(fakeSwbctl, `  *) exit 1 ;;`, `  "network check") echo url=http://10.8.0.1:7777; echo sources=10.8.0.0/24 ;;
  *) exit 1 ;;`, 1)
	self := filepath.Join(h.sb.Dir, "swbctl-self")
	os.WriteFile(self, []byte(withCheck), 0o755)
	h.deps.Host = remoteHome{selfHost{self}, h.sb.Remote}
	var env []string
	for _, kv := range h.sb.Env() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") && !strings.HasPrefix(kv, "XDG_CACHE_HOME=") {
			env = append(env, kv)
		}
	}
	h.deps.Env = append(env, "HOME="+h.sb.Remote, "XDG_CONFIG_HOME="+filepath.Join(h.sb.Remote, ".config"))
	ev, err := h.run(setup.Options{Mode: "server", Here: true, Network: "mesh", Iface: "wg0", CIDR: "10.8.0.0/24"}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if got, want := h.sb.Read(remoteSig), string(signedSig(h.priv, "0.2.0", withCheck)); got != want {
		t.Fatalf("swbctl.sig %q\n%s", got, h.sb.Logs())
	}
	if h.sb.Read("remote/.local/bin/swbctl") != withCheck || h.sb.Log("ssh") != "" {
		t.Fatalf("not installed here, or ssh ran")
	}
	if w := stepWarnings(ev, "install"); len(w) != 0 {
		t.Fatalf("warnings %q", w)
	}
}
