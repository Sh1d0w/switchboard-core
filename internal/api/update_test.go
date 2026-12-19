package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/release/releasetest"
)

// A release-build server installs only a signed release: an upload without swbctl.sig, with
// another key's, or not the manifest's bytes is refused before it is ever run, and the signed
// one installs. (TestServerUpdate covers the development server, which takes any.)
func TestServerUpdateSigned(t *testing.T) {
	dir := t.TempDir()
	old := core.Build
	core.Build = "0.1.9"
	t.Cleanup(func() { core.Build = old })
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	releasetest.UseKeys(t, priv.Public().(ed25519.PublicKey))

	ran := filepath.Join(dir, "ran")
	bin := fmt.Sprintf("#!/bin/sh\necho run >> %s\necho 0.2.0\n", ran)
	sum := sha256.Sum256([]byte(bin))
	manifest := []byte(fmt.Sprintf(`{"version":"0.2.0","commit":"abc","api":2,"api_min":1,"protocol":3,"setup_schema":1,"assets":{%q:{"sha256":%q,"size":%d}}}`,
		release.BinaryAsset(runtime.GOARCH), hex.EncodeToString(sum[:]), len(bin)))
	sign := func(k ed25519.PrivateKey) string {
		return string(release.MarshalUpdateSig(manifest, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(k, manifest)))))
	}

	restarted := make(chan struct{}, 1)
	exe := filepath.Join(dir, "bin", "swbctl")
	up := &updater{dir: filepath.Join(dir, "update"), restart: func() { restarted <- struct{}{} }, exe: exe, running: exe}
	_ = os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	_ = os.WriteFile(up.exe, []byte("old"), 0o755)
	if up.runningSig() != nil {
		t.Fatal("a signature for a build with none")
	}
	a := &API{up: up}
	mux := http.NewServeMux()
	a.updateRoutes(func(p string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			}
		})
	})
	try := func(name, binary, sig, want string, version ...string) {
		t.Helper()
		v := "0.2.0"
		if len(version) > 0 {
			v = version[0]
		}
		if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl", "", binary); code != 200 {
			t.Fatalf("%s: upload: %d %v", name, code, r)
		}
		if sig != "" {
			if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl.sig", "", sig); code != 200 {
				t.Fatalf("%s: upload swbctl.sig: %d %v", name, code, r)
			}
		}
		code, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"`+v+`"}`)
		if code == 202 || !strings.Contains(fmt.Sprint(r["error"]), want) {
			t.Errorf("%s: %d %v (want %q)", name, code, r, want)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Fatalf("%s: the refused upload was run", name)
		}
		if b, _ := os.ReadFile(up.exe); string(b) != "old" {
			t.Fatalf("%s: swbctl was replaced", name)
		}
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	try("unsigned", bin, "", "installs only a signed release")
	try("another key", bin, sign(other), "doesn't verify")
	try("not the manifest's binary", strings.Replace(bin, "0.2.0", "0.2.0 ", 1), sign(priv), "isn't release 0.2.0's")
	try("garbage signature file", bin, "nonsense", "isn't a release's manifest")
	// (review M1) a signed release older than the server: refused, so a rollback can't bring
	// back a release that trusts a key revoked since
	core.Build = "0.3.0"
	try("a signed downgrade", bin, sign(priv), "older than this server")
	// (review M4) a stamp that isn't a development build's shape is no development server
	core.Build = "0.1.9+local"
	try("unsigned, on a 0.1.9+local server", bin, "", "installs only a signed release")
	core.Build = "0.1.9"

	if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl.sig", "", strings.Repeat("x", release.MaxUpdateSig+1)); code == 200 {
		t.Errorf("a huge swbctl.sig was taken: %v", r)
	}
	stage := func() {
		t.Helper()
		if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl", "", bin); code != 200 {
			t.Fatalf("upload: %d %v", code, r)
		}
		if code, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl.sig", "", sign(priv)); code != 200 {
			t.Fatalf("upload swbctl.sig: %d %v", code, r)
		}
	}
	hex256 := func(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }
	// the confirmed POST names the staged files: another upload in between is refused
	for name, body := range map[string]string{
		"another binary":       fmt.Sprintf(`{"version":"0.2.0","binary_sha256":%q}`, hex256("other")),
		"another signature":    fmt.Sprintf(`{"version":"0.2.0","binary_sha256":%q,"sig_sha256":%q}`, hex256(bin), hex256("other")),
		"an unnamed signature": fmt.Sprintf(`{"version":"0.2.0","binary_sha256":%q}`, hex256(bin)),
	} {
		stage()
		if code, r := do(t, mux, "POST", "/api/v1/server/update", "", body); code == 202 || r["code"] != codeStagedChanged {
			t.Errorf("%s: %d %v", name, code, r)
		}
		if b, _ := os.ReadFile(up.exe); string(b) != "old" {
			t.Fatalf("%s: swbctl was replaced", name)
		}
	}
	stage()
	if code, r := do(t, mux, "POST", "/api/v1/server/update", "", fmt.Sprintf(`{"version":"0.2.0","binary_sha256":%q,"sig_sha256":%q}`, strings.ToUpper(hex256(bin)), hex256(sign(priv)))); code != 202 {
		t.Fatalf("the signed update: %d %v", code, r)
	}
	if b, _ := os.ReadFile(up.exe); string(b) != bin {
		t.Errorf("swbctl is %q", b)
	}
	// its signature is kept beside it, for its machines (GET /machine/v1/binary.sig serves the
	// running build's), and the build before it as .prev while it is on trial
	if b, _ := os.ReadFile(up.exe + ".sig"); string(b) != sign(priv) {
		t.Errorf("swbctl.sig is %q", b)
	}
	if b, _ := os.ReadFile(up.exe + ".prev"); string(b) != "old" {
		t.Errorf("swbctl.prev is %q", b)
	}
	if got := release.SigFor(up.exe, up.exe, runtime.GOARCH); string(got) != sign(priv) {
		t.Errorf("the new build's signature isn't found for it: %q", got)
	}
	// what it serves its machines: found now, though it was looked for (and missing) before
	if got := up.runningSig(); string(got) != sign(priv) {
		t.Errorf("binary.sig would serve %q", got)
	}
	select {
	case <-restarted:
	case <-time.After(3 * time.Second):
		t.Error("it didn't restart")
	}
}

// Machines get the build the server runs: the running file, even when the file at its path was
// replaced since (renamed over, as an update or a copy by hand does).
func TestRunningBinaryIsTheRunningFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/self/exe is Linux's")
	}
	dir := t.TempDir()
	self, _ := os.Executable()
	exe := filepath.Join(dir, "api.test")
	if b, err := os.ReadFile(self); err != nil || os.WriteFile(exe, b, 0o755) != nil {
		t.Fatal(err)
	}
	// a copy of this test binary runs only TestRunningBinaryChild, which prints the hash of what
	// runningBinary serves after its own file was renamed over
	cmd := exec.Command(exe, "-test.run", "^TestRunningBinaryChild$")
	cmd.Env = append(os.Environ(), "SB_RUNNING_BINARY_CHILD="+exe)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := fileSum(t, self)
	if !strings.Contains(string(out), "served "+want) {
		t.Errorf("served another file than the running one:\n%s\nwant %s", out, want)
	}
}

func TestRunningBinaryChild(t *testing.T) {
	exe := os.Getenv("SB_RUNNING_BINARY_CHILD")
	if exe == "" {
		t.Skip("run by TestRunningBinaryIsTheRunningFile")
	}
	// replace the file this process runs, as an update does: a new file renamed over it
	if err := os.WriteFile(exe+".new", []byte("#!/bin/sh\necho another build\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(exe+".new", exe); err != nil {
		t.Fatal(err)
	}
	f, err := runningBinary()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("served %s\n", hex.EncodeToString(h.Sum(nil)))
}

func fileSum(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Review N3: the running binary is hashed only when there is something to check it for, and once:
// a POST with nothing uploaded hashes nothing, and binary.sig's answer (none included) is kept
// until a signature file changes.
func TestRunningSigCached(t *testing.T) {
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	releasetest.UseKeys(t, priv.Public().(ed25519.PublicKey))
	exe := filepath.Join(dir, "swbctl")
	bin := "#!/bin/sh\necho 0.2.0\n"
	os.WriteFile(exe, []byte(bin), 0o755)
	hashes := 0
	old := fileSHA256
	fileSHA256 = func(p string) (string, int64, error) { hashes++; return old(p) }
	t.Cleanup(func() { fileSHA256 = old })
	up := &updater{dir: filepath.Join(dir, "update"), restart: func() {}, exe: exe, running: exe}

	if err := up.apply("0.2.0", false, stagedSums{}); err == nil || !strings.Contains(err.Error(), "upload swbctl first") || hashes != 0 {
		t.Errorf("a POST with nothing uploaded: %v, %d hashes", err, hashes)
	}
	for i := 0; i < 3; i++ {
		if up.runningSig() != nil {
			t.Fatal("a signature for an unsigned build")
		}
	}
	if hashes != 1 {
		t.Errorf("no signature: hashed %d times for 3 requests", hashes)
	}
	// a signature put beside it later is found, without hashing the binary again
	sum := sha256.Sum256([]byte(bin))
	manifest := []byte(fmt.Sprintf(`{"version":"0.2.0","commit":"abc","api":2,"api_min":1,"protocol":3,"setup_schema":1,"assets":{%q:{"sha256":%q,"size":%d}}}`,
		release.BinaryAsset(runtime.GOARCH), hex.EncodeToString(sum[:]), len(bin)))
	sig := release.MarshalUpdateSig(manifest, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, manifest))))
	os.WriteFile(exe+".sig", sig, 0o644)
	if got := up.runningSig(); string(got) != string(sig) {
		t.Errorf("the signature put beside it: %q", got)
	}
	up.runningSig()
	if hashes != 1 {
		t.Errorf("hashed %d times", hashes)
	}
}

// Every refusal of an update carries a stable code beside its text ({"error", "code"}), which
// clients map to their own words: each one is pinned here (docs: rest-api.md "Refusal codes").
func TestServerUpdateRefusalCodes(t *testing.T) {
	dir := t.TempDir()
	old := core.Build
	core.Build = "0.1.9"
	t.Cleanup(func() { core.Build = old })
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	releasetest.UseKeys(t, priv.Public().(ed25519.PublicKey))
	_, other, _ := ed25519.GenerateKey(rand.Reader)

	script := func(says string) string { return "#!/bin/sh\necho " + says + "\n" }
	manifestFor := func(bin, version string) []byte {
		sum := sha256.Sum256([]byte(bin))
		return []byte(fmt.Sprintf(`{"version":%q,"commit":"abc","api":2,"api_min":1,"protocol":3,"setup_schema":1,"assets":{%q:{"sha256":%q,"size":%d}}}`,
			version, release.BinaryAsset(runtime.GOARCH), hex.EncodeToString(sum[:]), len(bin)))
	}
	sign := func(k ed25519.PrivateKey, manifest []byte) string {
		return string(release.MarshalUpdateSig(manifest, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(k, manifest)))))
	}
	good := script("0.2.0")

	exe := filepath.Join(dir, "bin", "swbctl")
	_ = os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	up := &updater{dir: filepath.Join(dir, "update"), restart: func() {}, exe: exe, running: exe}
	mux := http.NewServeMux()
	(&API{up: up}).updateRoutes(func(p string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
			}
		})
	})
	expect := func(name string, status int, r map[string]any, code string) {
		t.Helper()
		if status != 400 || r["code"] != code || fmt.Sprint(r["error"]) == "" {
			t.Errorf("%s: %d %v (want 400 with code %q)", name, status, r, code)
		}
	}
	apply := func(name, bin, sig, version, code string) {
		t.Helper()
		if bin != "" {
			if status, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl", "", bin); status != 200 {
				t.Fatalf("%s: upload: %d %v", name, status, r)
			}
		}
		if sig != "" {
			if status, r := do(t, mux, "PUT", "/api/v1/server/update/swbctl.sig", "", sig); status != 200 {
				t.Fatalf("%s: upload swbctl.sig: %d %v", name, status, r)
			}
		}
		status, r := do(t, mux, "POST", "/api/v1/server/update", "", `{"version":"`+version+`"}`)
		expect(name, status, r, code)
	}

	// the uploads
	status, r := do(t, mux, "PUT", "/api/v1/server/update/switchboardd", "", "x")
	expect("a legacy upload", status, r, "app_older")
	status, r = do(t, mux, "PUT", "/api/v1/server/update/other", "", "x")
	expect("an unknown name", status, r, "unknown_file")
	status, r = do(t, mux, "PUT", "/api/v1/server/update/swbctl.sig", "", strings.Repeat("x", release.MaxUpdateSig+1))
	expect("a huge swbctl.sig", status, r, "too_big")

	// (review S3) one upload at a time: another answers 409
	up.uploading.Lock()
	status, r = do(t, mux, "PUT", "/api/v1/server/update/swbctl", "", good)
	if status != http.StatusConflict || r["code"] != "upload_busy" {
		t.Errorf("an upload beside another: %d %v (want 409 upload_busy)", status, r)
	}
	status, r = do(t, mux, "PUT", "/api/v1/server/update/swbctl.sig", "", "{}")
	if status != http.StatusConflict || r["code"] != "upload_busy" {
		t.Errorf("a swbctl.sig beside another upload: %d %v (want 409 upload_busy)", status, r)
	}
	up.uploading.Unlock()

	// the install
	apply("nothing uploaded", "", "", "0.2.0", "no_upload")
	apply("unsigned", good, "", "0.2.0", release.CodeUnsigned)
	apply("not a signature file", good, "nonsense", "0.2.0", release.CodeBadSig)
	apply("another key", good, sign(other, manifestFor(good, "0.2.0")), "0.2.0", release.CodeUntrustedKey)
	apply("a manifest that doesn't read", good, sign(priv, []byte(`{"version":"0.2.0","version":"0.2.1"}`)), "0.2.0", release.CodeBadManifest)
	apply("not the manifest's binary", script("0.2.0 "), sign(priv, manifestFor(good, "0.2.0")), "0.2.0", release.CodeManifestMismatch)
	apply("another version than asked", good, sign(priv, manifestFor(good, "0.2.0")), "0.2.1", release.CodeVersionMismatch)
	apply("runs as another version", script("0.1.5"), sign(priv, manifestFor(script("0.1.5"), "0.2.0")), "0.2.0", "doesnt_run")
	core.Build = "0.3.0"
	apply("a downgrade", good, sign(priv, manifestFor(good, "0.2.0")), "0.2.0", release.CodeOlderThanServer)
	// (review S4) a pre-release for a release server: only when the request asks for it
	core.Build = "0.1.9"
	rcBin := script("0.2.0-rc.1")
	apply("a pre-release not asked for", rcBin, sign(priv, manifestFor(rcBin, "0.2.0-rc.1")), "0.2.0-rc.1", release.CodePrerelease)
	core.Build = "nightly"
	apply("a server's version that can't be ordered", good, sign(priv, manifestFor(good, "0.2.0")), "0.2.0", release.CodeUnorderedVersion)
	core.Build = "0.1.9"
	// (review S5) the very build running: installing it again would push the last known-good
	// build out of swbctl.old
	apply("the build running now", "old", "", "0.1.9", "already_running")
	_ = os.WriteFile(exe+".trial", []byte(`{"version":"0.1.9"}`), 0o600)
	apply("the last update on trial", good, sign(priv, manifestFor(good, "0.2.0")), "0.2.0", release.CodeTrialOpen)
	_ = os.Remove(exe + ".trial")
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatalf("a refused update replaced swbctl: %q", b)
	}

	// a server that can't take one
	up.restart = nil
	apply("can't restart", good, sign(priv, manifestFor(good, "0.2.0")), "0.2.0", "not_restartable")
	up.restart = func() {}
	if os.Getuid() != 0 { // (root writes anywhere)
		_ = os.Chmod(filepath.Join(dir, "bin"), 0o555)
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "bin"), 0o755) })
		apply("installed by a package", good, sign(priv, manifestFor(good, "0.2.0")), "0.2.0", "package")
	}

	// any other failure has no code, as before
	_ = os.Chmod(filepath.Join(dir, "bin"), 0o755)
	if status, r := do(t, mux, "POST", "/api/v1/server/update", "", `not json`); status != 400 || r["code"] != nil {
		t.Errorf("bad JSON: %d %v", status, r)
	}
}

// Review S3: what an earlier run left in the upload directory goes at startup, and an install
// (done or refused) removes its own upload only, never one being received meanwhile.
func TestUpdateUploadsCleared(t *testing.T) {
	dir := t.TempDir()
	updir := filepath.Join(dir, "update")
	_ = os.MkdirAll(updir, 0o700)
	_ = os.WriteFile(filepath.Join(updir, ".upload-123"), []byte("left by a crash"), 0o600)
	_ = os.WriteFile(filepath.Join(updir, release.UpdateSigName), []byte("stale"), 0o600)
	exe := filepath.Join(dir, "bin", "swbctl")
	_ = os.MkdirAll(filepath.Dir(exe), 0o755)
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	up := newUpdater(updir, Updates{Restart: func() {}})
	up.exe, up.running = exe, exe
	if _, err := os.Stat(updir); !os.IsNotExist(err) {
		t.Fatalf("the upload directory survived the start: %v", err)
	}
	if err := up.put("swbctl", "", strings.NewReader("#!/bin/sh\necho 0.2.0\n")); err != nil {
		t.Fatal(err)
	}
	if err := up.put(release.UpdateSigName, "", strings.NewReader("{}")); err != nil {
		t.Fatal(err)
	}
	// an upload being received while the install runs: its own temporary file
	inflight := filepath.Join(updir, ".upload-inflight")
	_ = os.WriteFile(inflight, []byte("half"), 0o600)
	if err := up.apply("0.2.0", false, stagedSums{}); err == nil {
		t.Fatal("an upload with a bad signature was installed")
	}
	left, _ := os.ReadDir(updir)
	if len(left) != 1 || left[0].Name() != ".upload-inflight" {
		t.Errorf("after the install the upload directory holds %v, want only the upload being received", left)
	}
}
