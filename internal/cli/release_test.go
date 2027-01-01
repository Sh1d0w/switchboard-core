package cli

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/hostsvc"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/release/releasetest"
)

// A throwaway release in a temp dir: shell-script "binaries" that print their version, a
// manifest as release.yml writes it, and its signature (by `swbctl release sign` itself).
func makeReleaseDir(t *testing.T, priv ed25519.PrivateKey, version string) string {
	t.Helper()
	dir := t.TempDir()
	assets := map[string]string{}
	for _, a := range release.Platforms {
		name := release.BinaryAsset(a)
		data := fmt.Sprintf("#!/bin/sh\necho %s\n# %s\n", version, a)
		os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755)
		sum := sha256.Sum256([]byte(data))
		assets[name] = fmt.Sprintf(`{"sha256":%q,"size":%d}`, hex.EncodeToString(sum[:]), len(data))
	}
	m := fmt.Sprintf(`{"version":%q,"commit":"abc","api":2,"api_min":1,"protocol":3,"setup_schema":1,"assets":{"swbctl-linux-amd64":%s,"swbctl-linux-arm64":%s,"swbctl-darwin-arm64":%s}}`+"\n",
		version, assets["swbctl-linux-amd64"], assets["swbctl-linux-arm64"], assets["swbctl-darwin-arm64"])
	os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(m), 0o644)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(m)))
	os.WriteFile(filepath.Join(dir, "manifest.json.sig"), []byte(sig+"\n"), 0o644)
	return dir
}

func throwawayKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	releasetest.UseKeys(t, priv.Public().(ed25519.PublicKey))
	return priv
}

func setBuild(t *testing.T, v string) {
	old := core.Build
	core.Build = v
	t.Cleanup(func() { core.Build = old })
}

func TestReleaseSignAndVerify(t *testing.T) {
	priv := throwawayKey(t)
	dir := makeReleaseDir(t, priv, "0.2.0")
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	secretBits := []string{pemKey, strings.Split(pemKey, "\n")[1], base64.StdEncoding.EncodeToString(priv.Seed())}
	noSecret := func(name, s string) {
		t.Helper()
		for _, b := range secretBits {
			if strings.Contains(s, b) {
				t.Fatalf("%s printed the key", name)
			}
		}
	}

	os.Remove(filepath.Join(dir, "manifest.json.sig"))
	for _, k := range []string{pemKey, base64.StdEncoding.EncodeToString(priv.Seed())} {
		t.Setenv("SB_RELEASE_KEY", k)
		code, out, errs := runMain(t, "release", "sign", filepath.Join(dir, "manifest.json"))
		if code != 0 || strings.Count(out, "\n") != 1 {
			t.Fatalf("sign: %d %q %q", code, out, errs)
		}
		noSecret("sign", out+errs)
		if sig, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(out)); len(sig) != 64 {
			t.Fatalf("not a signature: %q", out)
		}
		if !strings.Contains(errs, release.KeyID(priv.Public().(ed25519.PublicKey))) {
			t.Errorf("stderr doesn't name the key: %q", errs)
		}
		os.WriteFile(filepath.Join(dir, "manifest.json.sig"), []byte(out), 0o644)
	}
	if code, out, errs := runMain(t, "release", "verify", "--all", filepath.Join(dir, "manifest.json")); code != 0 ||
		!strings.Contains(out, "swbctl-linux-arm64: ok") || !strings.Contains(out, "release 0.2.0") {
		t.Fatalf("verify: %d %q %q", code, out, errs)
	}
	if code, out, _ := runMain(t, "release", "verify", filepath.Join(dir, "swbctl-linux-arm64")); code != 0 || !strings.Contains(out, "release 0.2.0's swbctl-linux-arm64") {
		t.Errorf("verify a binary: %d %q", code, out)
	}
	// a missing file: fine without --all, not with it
	os.Rename(filepath.Join(dir, "swbctl-linux-amd64"), filepath.Join(dir, "elsewhere"))
	if code, _, _ := runMain(t, "release", "verify", filepath.Join(dir, "manifest.json")); code != 0 {
		t.Error("a missing file failed without --all")
	}
	if code, _, _ := runMain(t, "release", "verify", "--all", filepath.Join(dir, "manifest.json")); code != 1 {
		t.Error("a missing file passed --all")
	}
	// a changed file, a changed manifest
	os.WriteFile(filepath.Join(dir, "swbctl-linux-amd64"), []byte("evil"), 0o755)
	if code, out, _ := runMain(t, "release", "verify", filepath.Join(dir, "manifest.json")); code != 1 || !strings.Contains(out, "DIFFERS") {
		t.Errorf("a changed file: %d %q", code, out)
	}
	if code, _, _ := runMain(t, "release", "verify", filepath.Join(dir, "swbctl-linux-amd64")); code != 1 {
		t.Error("verified a changed binary")
	}
	mb, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	os.WriteFile(filepath.Join(dir, "manifest.json"), append(mb, ' '), 0o644)
	if code, _, errs := runMain(t, "release", "verify", filepath.Join(dir, "manifest.json")); code != 1 || !strings.Contains(errs, "doesn't verify") {
		t.Errorf("a changed manifest: %d %q", code, errs)
	}

	// no key, a key this build doesn't trust, a bad key: refused, and nothing of the key printed
	t.Setenv("SB_RELEASE_KEY", "")
	if code, out, errs := runMain(t, "release", "sign", filepath.Join(dir, "manifest.json")); code != 1 || out != "" || !strings.Contains(errs, "SB_RELEASE_KEY is not set") {
		t.Errorf("no key: %d %q %q", code, out, errs)
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	os.WriteFile(filepath.Join(dir, "manifest.json"), mb, 0o644)
	t.Setenv("SB_RELEASE_KEY", base64.StdEncoding.EncodeToString(other.Seed()))
	secretBits = append(secretBits, base64.StdEncoding.EncodeToString(other.Seed()))
	code, out, errs := runMain(t, "release", "sign", filepath.Join(dir, "manifest.json"))
	if code != 1 || out != "" || !strings.Contains(errs, "isn't one this swbctl trusts") {
		t.Errorf("an untrusted key: %d %q %q", code, out, errs)
	}
	noSecret("untrusted", out+errs)
	t.Setenv("SB_RELEASE_KEY", "-----BEGIN PRIVATE KEY-----\n"+base64.StdEncoding.EncodeToString(priv.Seed())+"\n-----END PRIVATE KEY-----")
	code, out, errs = runMain(t, "release", "sign", filepath.Join(dir, "manifest.json"))
	if code != 1 || out != "" {
		t.Errorf("a bad key: %d %q", code, out)
	}
	noSecret("bad key", out+errs)
}

// The placeholder key (no releasetest.UseKeys): everything that verifies refuses, saying why.
func TestReleaseVerifyNoKeys(t *testing.T) {
	if len(release.Keys()) > 0 {
		t.Skip("real release keys are built in")
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	dir := makeReleaseDir(t, priv, "0.2.0")
	code, _, errs := runMain(t, "release", "verify", filepath.Join(dir, "manifest.json"))
	if code != 1 || !strings.Contains(errs, "no release key built in") {
		t.Errorf("%d %q", code, errs)
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	code, _, errs = runMain(t, "release", "fetch", "--from", dir, "--version", "0.2.0")
	if code != 1 || !strings.Contains(errs, "no release key built in") {
		t.Errorf("fetch: %d %q", code, errs)
	}
}

// readEvents splits NDJSON output into events, failing on anything that isn't one.
func readEvents(t *testing.T, out string) []map[string]any {
	t.Helper()
	var evs []map[string]any
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		var e map[string]any
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil || e["type"] == nil {
			t.Fatalf("not an event: %q", sc.Text())
		}
		evs = append(evs, e)
	}
	return evs
}

func TestReleaseFetchJSON(t *testing.T) {
	priv := throwawayKey(t)
	dir := makeReleaseDir(t, priv, "0.2.0")
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	code, out, errs := runMain(t, "release", "fetch", "--arch", "arm64", "--version", "0.2.0", "--from", dir, "--json", "--schema", "1")
	if code != 0 {
		t.Fatalf("%d %q", code, errs)
	}
	evs := readEvents(t, out)
	if len(evs) < 3 || evs[0]["type"] != "hello" || evs[0]["schema"] != float64(1) || evs[0]["command"] != "release fetch" ||
		evs[len(evs)-1]["type"] != "done" {
		t.Fatalf("events: %q", out)
	}
	res := evs[len(evs)-2]
	want := filepath.Join(cache, "switchboard", "releases", "0.2.0", "linux-arm64", "swbctl")
	if res["type"] != "result" || res["binary"] != want || res["version"] != "0.2.0" || res["from"] != "dir" {
		t.Errorf("result: %v", res)
	}
	if p, ok := release.CachedBinary(filepath.Join(cache, "switchboard", "releases"), "0.2.0", release.Linux("arm64")); !ok || p != want {
		t.Errorf("not in the cache: %v", ok)
	}
	sawProgress := false
	for _, e := range evs {
		sawProgress = sawProgress || e["type"] == "progress" && e["id"] == "download"
	}
	if !sawProgress {
		t.Error("no progress event")
	}
	// a schema this swbctl doesn't speak: exit 2
	if code, _, _ := runMain(t, "release", "fetch", "--json", "--schema", "2", "--from", dir, "--version", "0.2.0"); code != 2 {
		t.Errorf("schema 2: exit %d", code)
	}
	// an error: one error event after the hello, exit 1
	code, out, _ = runMain(t, "release", "fetch", "--json", "--from", dir, "--version", "0.3.0")
	evs = readEvents(t, out)
	if code != 1 || len(evs) != 2 || evs[1]["type"] != "error" || evs[1]["code"] != float64(1) || !strings.Contains(evs[1]["message"].(string), "says 0.2.0") {
		t.Errorf("an error: %d %q", code, out)
	}
	// a development swbctl has no version of its own to fetch
	setBuild(t, "0.2.1-dev.3+gabcdef0")
	if code, _, errs := runMain(t, "release", "fetch", "--from", dir); code != 2 || !strings.Contains(errs, "--version latest") {
		t.Errorf("dev build: %d %q", code, errs)
	}
}

// A local fake of GitHub's public release URLs (SB_RELEASE_TEST_URL), serving a release dir.
func TestReleaseFetchFromTestSource(t *testing.T) {
	priv := throwawayKey(t)
	dir := makeReleaseDir(t, priv, "0.2.0")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/"+release.Repo+"/releases/")
		p = strings.TrimPrefix(strings.TrimPrefix(p, "download/v0.2.0/"), "latest/download/")
		if strings.Contains(p, "/") {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, p))
	}))
	defer srv.Close()
	t.Setenv(release.TestURLEnv, srv.URL)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	code, out, errs := runMain(t, "release", "fetch", "--version", "latest", "--arch", "amd64")
	if code != 0 || !strings.Contains(out, "swbctl 0.2.0 for linux/amd64") || !strings.Contains(errs, "test setting") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
}

func TestSelfUpdate(t *testing.T) {
	priv := throwawayKey(t)
	dir := makeReleaseDir(t, priv, "0.2.0")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	setBuild(t, "0.1.9")
	self := filepath.Join(t.TempDir(), "swbctl")
	os.WriteFile(self, []byte("old"), 0o755)
	oldSelf, oldUsing, oldRestart := selfPath, servicesUsing, restartUnit
	t.Cleanup(func() { selfPath, servicesUsing, restartUnit = oldSelf, oldUsing, oldRestart })
	selfPath = func() (string, error) { return self, nil }
	var units []string
	var usingErr error
	servicesUsing = func(exe string) ([]string, error) {
		if exe != self {
			t.Errorf("asked about %s", exe)
		}
		return units, usingErr
	}
	var restarted []string
	restartUnit = func(u string) error { restarted = append(restarted, u); return nil }

	// the server on this computer runs this file: not without --restart
	units = []string{hostsvc.ServerUnit}
	if code, _, errs := runMain(t, "self-update", "--from", dir); code != 1 || !strings.Contains(errs, "swbctl server update") {
		t.Errorf("under a running server: %d %q", code, errs)
	}
	// a machine of a pool: never (it follows its server)
	units = []string{hostsvc.MachineUnit}
	if code, _, errs := runMain(t, "self-update", "--from", dir, "--restart"); code != 1 || !strings.Contains(errs, "machine of a pool") {
		t.Errorf("a machine: %d %q", code, errs)
	}
	if b, _ := os.ReadFile(self); string(b) != "old" {
		t.Fatal("replaced anyway")
	}
	// (review L9) systemd can't be asked: refused unless --force
	units, usingErr = nil, errors.New("no user bus")
	if code, _, errs := runMain(t, "self-update", "--from", dir); code != 1 || !strings.Contains(errs, "--force") {
		t.Errorf("systemctl failing: %d %q", code, errs)
	}
	usingErr = nil
	units = []string{hostsvc.ServerUnit}
	code, out, errs := runMain(t, "self-update", "--from", dir, "--restart")
	if code != 0 || !strings.Contains(out, "0.1.9 → 0.2.0") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if b, _ := os.ReadFile(self); !strings.Contains(string(b), "echo 0.2.0") {
		t.Errorf("swbctl is %q", b)
	}
	// the server's binary: the previous build is .prev until the server answers, with the
	// release's signature beside the new one (for its machines)
	if b, _ := os.ReadFile(self + ".prev"); string(b) != "old" {
		t.Errorf(".prev is %q", b)
	}
	if b, _ := os.ReadFile(self + ".sig"); !strings.Contains(string(b), `"manifest"`) {
		t.Errorf("swbctl.sig is %q", b)
	}
	if len(restarted) != 1 || restarted[0] != hostsvc.ServerUnit {
		t.Errorf("restarted %v", restarted)
	}
	// the same version: nothing to do; a newer swbctl isn't taken back to latest unless named
	units = nil
	setBuild(t, "0.2.0")
	if code, out, _ := runMain(t, "self-update", "--from", dir); code != 0 || !strings.Contains(out, "already") {
		t.Errorf("same: %d %q", code, out)
	}
	setBuild(t, "0.3.0")
	if code, out, _ := runMain(t, "self-update", "--from", dir); code != 0 || !strings.Contains(out, "nothing to do") {
		t.Errorf("newer: %d %q", code, out)
	}
	os.Remove(self + ".trial")
	os.WriteFile(self, []byte("#!/bin/sh\necho 0.3.0\n"), 0o755) // (the 0.3.0 it says it is)
	if code, out, _ := runMain(t, "self-update", "--from", dir, "--to", "0.2.0"); code != 0 || !strings.Contains(out, "0.3.0 → 0.2.0") {
		t.Errorf("--to an older one: %d %q", code, out)
	}
	if b, _ := os.ReadFile(self + ".old"); !strings.Contains(string(b), "echo 0.3.0") {
		t.Errorf("a CLI's self-update keeps the previous build as .old at once: %q", b)
	}
	// (review R1) --restart whose restart fails: the build is in place and on trial, and it says
	// the server must be restarted (the old one refuses further updates until the new one runs)
	units = []string{hostsvc.ServerUnit}
	restartUnit = func(string) error { return errors.New("no user bus") }
	code, _, errs = runMain(t, "self-update", "--from", dir, "--to", "0.2.0", "--restart")
	if code != 1 || !strings.Contains(errs, "is installed, but restarting") || !strings.Contains(errs, "systemctl --user restart") {
		t.Errorf("a failed restart: %d %q", code, errs)
	}
	if _, err := os.Stat(self + ".trial"); err != nil {
		t.Errorf("no trial for the installed build: %v", err)
	}
}

// fakeUpdatable is a server that takes an update the way internal/api does (uploads, then POST
// /server/update), and comes back as the new version.
type fakeUpdatable struct {
	mu      sync.Mutex
	version string
	files   map[string][]byte
	posted  string
	pre     bool              // the POST asked for a pre-release on purpose
	sums    map[string]string // the SHA-256s the POST named
	// oneConfirm: whoami says update_one_confirm (its uploads need no card); cards counts
	// the confirmations raised
	oneConfirm bool
	cards      int
}

func (f *fakeUpdatable) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/v1/whoami":
		fmt.Fprintf(w, `{"version":%q,"arch":"arm64","updatable":true,"update_one_confirm":%v,"api":2,"api_min":1}`, f.version, f.oneConfirm)
	case strings.HasPrefix(r.URL.Path, "/api/v1/auth/confirmations"):
		f.cards++
		http.NotFound(w, r)
	case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/v1/server/update/"):
		b, _ := io.ReadAll(r.Body)
		f.files[strings.TrimPrefix(r.URL.Path, "/api/v1/server/update/")] = b
		fmt.Fprint(w, `{}`)
	case r.Method == "POST" && r.URL.Path == "/api/v1/server/update":
		var req struct {
			Version    string
			Prerelease bool
			Binary     string `json:"binary_sha256"`
			Sig        string `json:"sig_sha256"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		f.posted, f.pre = req.Version, req.Prerelease
		f.sums = map[string]string{"swbctl": req.Binary, "swbctl.sig": req.Sig}
		w.WriteHeader(202)
		fmt.Fprintf(w, `{"version":%q}`, req.Version)
		go func() { time.Sleep(50 * time.Millisecond); f.mu.Lock(); f.version = req.Version; f.mu.Unlock() }()
	default:
		http.NotFound(w, r)
	}
}

func TestServerUpdateCommand(t *testing.T) {
	was := versionPoll
	versionPoll = 20 * time.Millisecond
	defer func() { versionPoll = was }()
	priv := throwawayKey(t)
	dir := makeReleaseDir(t, priv, "0.2.0")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	setBuild(t, "0.2.0")
	// a paired swbctl and a server whose uploads are staging: no card is raised for them
	t.Setenv("SWB_DEVICE_TOKEN", "sbd_paired")
	fake := &fakeUpdatable{version: "0.1.9", files: map[string][]byte{}, oneConfirm: true}
	fakeServer(t, "1-2", "", ok200) // (for its clean-up of base and the levels; the server is srv)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Switchboard-Api", "1-2")
		if r.URL.Path == "/api/v1/health" {
			fake.mu.Lock()
			fmt.Fprintf(w, `{"version":%q,"api":2,"api_min":1}`, fake.version)
			fake.mu.Unlock()
			return
		}
		fake.handler(w, r)
	}))
	defer srv.Close()
	base = srv.URL

	code, out, errs := runMain(t, "server", "update", "--from", dir, "--json")
	if code != 0 {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	evs := readEvents(t, out)
	if evs[0]["command"] != "server update" || evs[len(evs)-1]["type"] != "done" || evs[len(evs)-2]["version"] != "0.2.0" || evs[len(evs)-2]["changed"] != true {
		t.Errorf("events: %q", out)
	}
	bin, _ := os.ReadFile(filepath.Join(dir, "swbctl-linux-arm64")) // the server's CPU, not ours
	mb, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	fake.mu.Lock()
	if fake.cards != 0 {
		t.Errorf("%d confirmations raised for the uploads", fake.cards)
	}
	if string(fake.files["swbctl"]) != string(bin) || fake.posted != "0.2.0" || fake.pre {
		t.Errorf("uploaded %q, posted %q", fake.files["swbctl"], fake.posted)
	}
	if m, _, err := release.UnmarshalUpdateSig(fake.files["swbctl.sig"]); err != nil || string(m) != string(mb) {
		t.Errorf("swbctl.sig: %v", err)
	}
	// the install names the bytes it installs: its one confirmation covers them
	for name, b := range fake.files {
		if fake.sums[name] != shaOf(b) {
			t.Errorf("the POST names %s as %q, not its upload's %s", name, fake.sums[name], shaOf(b))
		}
	}
	fake.mu.Unlock()
	// once more: it is that version already
	if code, out, _ := runMain(t, "server", "update", "--from", dir); code != 0 || !strings.Contains(out, "already") {
		t.Errorf("again: %d %q", code, out)
	}
	// a server newer than the default: nothing, unless --to names it
	fake.mu.Lock()
	fake.version = "0.3.0"
	fake.mu.Unlock()
	if code, out, _ := runMain(t, "server", "update", "--from", dir); code != 0 || !strings.Contains(out, "nothing to do") {
		t.Errorf("newer server: %d %q", code, out)
	}
	// (review M1) --to an older release: a release server never goes back through the API
	if code, _, errs := runMain(t, "server", "update", "--from", dir, "--to", "0.2.0"); code != 1 || !strings.Contains(errs, "never goes back") {
		t.Errorf("--to older on a release server: %d %q", code, errs)
	}
	// (review S4) a pre-release named with --to is asked for on purpose; its own release, not
	rc := makeReleaseDir(t, priv, "0.3.1-rc.1")
	if code, _, errs := runMain(t, "server", "update", "--from", rc, "--to", "0.3.1-rc.1"); code != 0 {
		t.Fatalf("--to an rc: %d %q", code, errs)
	}
	fake.mu.Lock()
	if fake.posted != "0.3.1-rc.1" || !fake.pre {
		t.Errorf("--to an rc posted %q, prerelease %v", fake.posted, fake.pre)
	}
	fake.version = "0.3.0"
	fake.mu.Unlock()
	setBuild(t, "0.3.1-rc.1")
	if code, _, errs := runMain(t, "server", "update", "--from", rc); code != 0 {
		t.Fatalf("to its own rc: %d %q", code, errs)
	}
	fake.mu.Lock()
	if fake.posted != "0.3.1-rc.1" || fake.pre {
		t.Errorf("to its own rc posted %q, prerelease %v (only --to asks on purpose)", fake.posted, fake.pre)
	}
	fake.mu.Unlock()
	// a build of your own, for a development server: no swbctl.sig
	fake.mu.Lock()
	fake.files = map[string][]byte{}
	fake.mu.Unlock()
	own := filepath.Join(t.TempDir(), "swbctl")
	os.WriteFile(own, []byte("#!/bin/sh\necho 0.3.1-dev.1+gabcdef0\n"), 0o755)
	code, out, errs = runMain(t, "server", "update", "--binary", own)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if code != 0 || fake.posted != "0.3.1-dev.1+gabcdef0" {
		t.Errorf("--binary: %d %q %q", code, out, errs)
	}
	if _, ok := fake.files["swbctl.sig"]; ok {
		t.Error("--binary uploaded a signature")
	}
}

// Review L9: a unit runs exe when its process runs the same file (inode, under any name), or
// a file that was at exe's path when it started (replaced since); another file is not it.
func TestRunsFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	// The process runs this test binary (TestRunsFileHelper), copied as swbctl: not a system
	// program (Ubuntu's coreutils is one multicall binary, which exits at once under another
	// name). The directory is resolved, as selfPath resolves exe: /proc/<pid>/exe is too.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "swbctl")
	if err := os.WriteFile(exe, b, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRunsFileHelper$")
	cmd.Env = append(os.Environ(), "SWBCTL_TEST_RUNSFILE_HELPER=1")
	stdin, err := cmd.StdinPipe() // (it runs until this ends)
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready, _ := bufio.NewReader(stdout).ReadString('\n')
	var waitErr error
	done := make(chan struct{})
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		stdin.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	})
	alive := func(when string) {
		t.Helper()
		select {
		case <-done:
			t.Fatalf("the helper process ended %s (%v, stderr %q): runsFile can't be checked on it", when, waitErr, stderr.String())
		default:
		}
	}
	if ready != "ready\n" {
		<-done
		t.Fatalf("the helper process didn't start: %q (%v, stderr %q)", ready, waitErr, stderr.String())
	}
	alive("before the checks")
	pid := strconv.Itoa(cmd.Process.Pid)
	stat := func(p string) os.FileInfo { fi, _ := os.Stat(p); return fi }
	if !runsFile(pid, exe, stat(exe)) {
		t.Error("the file it runs")
	}
	link := filepath.Join(dir, "other-name")
	if err := os.Link(exe, link); err == nil && !runsFile(pid, link, stat(link)) {
		t.Error("the same file under another name (inode)")
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, b, 0o755); err != nil {
		t.Fatal(err)
	}
	if runsFile(pid, other, stat(other)) {
		t.Error("another file with the same bytes")
	}
	os.WriteFile(exe+".new", []byte("new"), 0o755)
	if err := os.Rename(exe+".new", exe); err != nil { // replaced since it started
		t.Fatal(err)
	}
	if !runsFile(pid, exe, stat(exe)) {
		t.Error("the path it was started from, replaced since")
	}
	alive("during the checks")
}

// TestRunsFileHelper is TestRunsFile's process (its own test binary, copied): it says it runs,
// then runs until its stdin ends.
func TestRunsFileHelper(t *testing.T) {
	if os.Getenv("SWBCTL_TEST_RUNSFILE_HELPER") != "1" {
		return
	}
	os.Stdout.WriteString("ready\n")
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// A swbctl checked against a swbctl.sig (the machine installer's self-check of its first
// download): the release's binary for this CPU passes; another file, or another CPU's, doesn't.
func TestReleaseVerifyUpdateSig(t *testing.T) {
	priv := throwawayKey(t)
	dir := makeReleaseDir(t, priv, "0.2.0")
	mb, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	sb, _ := os.ReadFile(filepath.Join(dir, "manifest.json.sig"))
	us := filepath.Join(t.TempDir(), "swbctl.sig")
	os.WriteFile(us, release.MarshalUpdateSig(mb, []byte(strings.TrimSpace(string(sb)))), 0o644)
	own := filepath.Join(dir, release.BinaryAsset(release.Own()))
	if code, out, errs := runMain(t, "release", "verify", "--update-sig", us, own); code != 0 || !strings.Contains(out, "ok, release 0.2.0") {
		t.Errorf("the release's binary: %d %q %q", code, out, errs)
	}
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	for _, f := range []string{filepath.Join(dir, release.BinaryAsset(release.Linux(other))), filepath.Join(dir, "manifest.json")} {
		if code, _, errs := runMain(t, "release", "verify", "--update-sig", us, f); code == 0 {
			t.Errorf("%s passed: %q", f, errs)
		}
	}
}

// Review S8: `swbctl install-self <file>` (what setup-host.sh runs) puts this swbctl at file as
// every update does: the build there kept as .old with its signature, the release's signature
// beside the new one only when it vouches for it, one update of the file at a time.
func TestInstallSelf(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("flock")
	}
	priv := throwawayKey(t)
	rel := makeReleaseDir(t, priv, "0.2.0")
	self := filepath.Join(rel, release.BinaryAsset(release.Own()))
	oldSelf := selfPath
	selfPath = func() (string, error) { return self, nil }
	t.Cleanup(func() { selfPath = oldSelf })
	mb, _ := os.ReadFile(filepath.Join(rel, "manifest.json"))
	ms, _ := os.ReadFile(filepath.Join(rel, "manifest.json.sig"))
	sigFile := filepath.Join(t.TempDir(), "swbctl.sig")
	os.WriteFile(sigFile, release.MarshalUpdateSig(mb, ms), 0o644)
	want, _ := os.ReadFile(self)

	dst := filepath.Join(t.TempDir(), "bin", "swbctl")
	os.MkdirAll(filepath.Dir(dst), 0o755)
	os.WriteFile(dst, []byte("old build"), 0o755)
	os.WriteFile(dst+".sig", []byte("old sig"), 0o644)
	if code, out, errs := runMain(t, "install-self", dst, "--sig", sigFile); code != 0 || !strings.Contains(out, "as "+dst) {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if b, _ := os.ReadFile(dst); string(b) != string(want) {
		t.Errorf("installed %q", b)
	}
	if b, _ := os.ReadFile(dst + ".sig"); string(b) != string(release.MarshalUpdateSig(mb, ms)) {
		t.Errorf("swbctl.sig %q", b)
	}
	if b, _ := os.ReadFile(dst + ".old"); string(b) != "old build" {
		t.Errorf("the build before isn't kept as .old: %q", b)
	}
	if b, _ := os.ReadFile(dst + ".old.sig"); string(b) != "old sig" {
		t.Errorf("its signature isn't kept as .old.sig: %q", b)
	}
	// run again (a setup run twice): the build before stays in .old
	if code, _, errs := runMain(t, "install-self", dst, "--sig", sigFile); code != 0 {
		t.Fatalf("again: %d %q", code, errs)
	}
	if b, _ := os.ReadFile(dst + ".old"); string(b) != "old build" {
		t.Errorf("installed again, the build before left .old: %q", b)
	}
	// without --sig, a stale signature goes; a signature that isn't this build's is refused
	os.WriteFile(dst, []byte("other build"), 0o755)
	if code, _, errs := runMain(t, "install-self", dst); code != 0 {
		t.Fatalf("without --sig: %d %q", code, errs)
	}
	if _, err := os.Stat(dst + ".sig"); err == nil {
		t.Error("a stale swbctl.sig was left beside it")
	}
	other := makeReleaseDir(t, priv, "0.2.1")
	ob, _ := os.ReadFile(filepath.Join(other, "manifest.json"))
	os2, _ := os.ReadFile(filepath.Join(other, "manifest.json.sig"))
	os.WriteFile(sigFile, release.MarshalUpdateSig(ob, os2), 0o644)
	os.WriteFile(dst, []byte("other build"), 0o755)
	if code, _, errs := runMain(t, "install-self", dst, "--sig="+sigFile); code == 0 || !strings.Contains(errs, "isn't this swbctl's release signature") {
		t.Errorf("another release's signature: %d %q", code, errs)
	}
	if b, _ := os.ReadFile(dst); string(b) != "other build" {
		t.Errorf("replaced with a signature that doesn't vouch for it: %q", b)
	}
	// one update of the file at a time: refused while another holds its lock
	lock, err := os.OpenFile(dst+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runMain(t, "install-self", dst); code == 0 || !strings.Contains(errs, "another update of this swbctl is running") {
		t.Errorf("beside another update: %d %q", code, errs)
	}
	if code, _, _ := runMain(t, "install-self"); code != ExitUsage {
		t.Errorf("no file: %d", code)
	}
}
