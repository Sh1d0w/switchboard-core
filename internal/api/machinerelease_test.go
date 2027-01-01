package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/release/releasetest"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

var mac = release.Platform{OS: "darwin", Arch: "arm64"}

const macBin = "swbctl 1.1.0 for a Mac"

// otherCPUPool is a control plane of the given build with one machine on another CPU, and a
// GitHub that has release 1.1.0.
type otherCPUPool struct {
	t         *testing.T
	e         *core.Engine
	h         http.Handler
	id, token string
	os        string
	arch, bin string       // the machine's CPU, and release 1.1.0's swbctl for it
	down      atomic.Bool  // GitHub answers 500
	downloads atomic.Int32 // of the binary
	asked     atomic.Int32 // requests to GitHub
}

func newOtherCPUPool(t *testing.T, build string) *otherCPUPool {
	p := &otherCPUPool{t: t, os: "linux", arch: "arm64", bin: "swbctl 1.1.0 for the machine's CPU"}
	if runtime.GOARCH == "arm64" {
		p.arch = "amd64"
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	releasetest.UseKeys(t, priv.Public().(ed25519.PublicKey))
	sum, macSum := sha256.Sum256([]byte(p.bin)), sha256.Sum256([]byte(macBin))
	manifest := []byte(fmt.Sprintf(`{"version":"1.1.0","commit":"abc","api":5,"api_min":1,"protocol":8,"setup_schema":1,"assets":{%q:{"sha256":%q,"size":%d},%q:{"sha256":%q,"size":%d}}}`,
		release.BinaryAsset(release.Linux(p.arch)), hex.EncodeToString(sum[:]), len(p.bin), release.BinaryAsset(mac), hex.EncodeToString(macSum[:]), len(macBin)))
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, manifest))
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.asked.Add(1)
		if p.down.Load() {
			http.Error(w, "down", 500)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/"+release.Repo+"/releases/download/v1.1.0/") {
		case release.ManifestName:
			w.Write(manifest)
		case release.SignatureName:
			fmt.Fprint(w, sig)
		case release.BinaryAsset(release.Linux(p.arch)):
			p.downloads.Add(1)
			fmt.Fprint(w, p.bin)
		case release.BinaryAsset(mac):
			fmt.Fprint(w, macBin)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gh.Close)
	t.Setenv(release.TestURLEnv, gh.URL)
	t.Cleanup(core.SetReleaseBackoffForTest(0))
	old := core.Build
	core.Build = build
	t.Cleanup(func() { core.Build = old })

	p.e, p.h = newTestAPIEngine(t)
	t.Cleanup(p.e.Close) // (before core.Build and GitHub go: cleanups run last first)
	if err := p.e.Store().CreateProject(&store.Project{Name: "p"}); err != nil {
		t.Fatal(err)
	}
	m, tok, err := p.e.CreateMachine("macbook", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	p.id, p.token = m.ID, tok
	return p
}

func (p *otherCPUPool) send(method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+p.token)
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	return w
}

func (p *otherCPUPool) hello(version, build string) *httptest.ResponseRecorder {
	return p.helloFailed(version, build, "")
}

// helloFailed is the hello of a machine whose last update failed.
func (p *otherCPUPool) helloFailed(version, build, updateError string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]any{"boot": "b", "update_error": updateError, "info": map[string]any{"version": version, "build": build, "arch": p.arch, "os": p.os, "hostname": "vm"}})
	return p.send("POST", "/machine/v1/hello", string(b))
}

func (p *otherCPUPool) outdated() *core.MachineOutdated {
	p.t.Helper()
	ms, err := p.e.Machines()
	if err != nil {
		p.t.Fatal(err)
	}
	for _, m := range ms {
		if m.ID == p.id {
			return m.Outdated
		}
	}
	p.t.Fatal("not in the pool")
	return nil
}

// A Mac is served this release's swbctl for macOS, and for Linux when it names that (its helper
// runs there), each of which passes the machine's check for its platform only. A server with the
// Mac's own CPU serves it a release too, never its own program.
func TestMacIsServedItsOwnBinary(t *testing.T) {
	p := newOtherCPUPool(t, "1.1.0")
	p.os, p.arch = mac.OS, mac.Arch
	if w := p.hello("an-older-runner", "1.0.0"); w.Code != 409 {
		t.Fatalf("hello: %d %s", w.Code, w.Body)
	}
	if o := p.outdated(); o == nil || !o.SelfUpdate || o.OS != "darwin" {
		t.Fatalf("outdated: %+v", o)
	}
	sig := p.send("GET", "/machine/v1/binary.sig", "").Body.Bytes()
	for _, path := range []string{"/machine/v1/binary", "/machine/v1/binary?os=darwin&arch=arm64"} {
		bin := p.send("GET", path, "")
		if bin.Code != 200 || bin.Body.String() != macBin {
			t.Fatalf("%s: %d %q", path, bin.Code, bin.Body)
		}
		sum := sha256.Sum256(bin.Body.Bytes())
		if _, err := release.CheckFollow("1.0.0", hex.EncodeToString(sum[:]), int64(bin.Body.Len()), mac, sig); err != nil {
			t.Errorf("%s: the Mac's check: %v", path, err)
		}
		if _, err := release.CheckFollow("1.0.0", hex.EncodeToString(sum[:]), int64(bin.Body.Len()), release.Linux("arm64"), sig); err == nil {
			t.Errorf("%s: the Mac's program passed for Linux's", path)
		}
	}
	if runtime.GOARCH != "arm64" {
		if bin := p.send("GET", "/machine/v1/binary?os=linux&arch=arm64", ""); bin.Code != 200 || bin.Body.String() != p.bin {
			t.Errorf("the helper's: %d %q", bin.Code, bin.Body)
		}
	}
	for _, q := range []string{"os=windows&arch=arm64", "os=darwin"} {
		if bin := p.send("GET", "/machine/v1/binary?"+q, ""); bin.Code != http.StatusConflict {
			t.Errorf("%s, which has no release: %d %q", q, bin.Code, bin.Body)
		}
	}
}

// A machine on another CPU whose runner no longer fits is served this release's swbctl for its
// own CPU on the route machines have always used, and it passes the check they have always made.
func TestOtherCPUMachineIsServedItsOwnBinary(t *testing.T) {
	p := newOtherCPUPool(t, "1.1.0")
	stale := filepath.Join(p.e.DataDir(), "releases", "1.0.0")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if w := p.hello("an-older-runner", "1.0.0"); w.Code != 409 {
		t.Fatalf("hello: %d %s", w.Code, w.Body)
	}
	if o := p.outdated(); o == nil || !o.SelfUpdate || o.Reason != "" || o.Arch != p.arch {
		t.Fatalf("outdated: %+v", o)
	}
	sig := p.send("GET", "/machine/v1/binary.sig", "")
	if sig.Code != 200 {
		t.Fatalf("the signature: %d %s", sig.Code, sig.Body)
	}
	for range 2 {
		bin := p.send("GET", "/machine/v1/binary", "")
		if bin.Code != 200 || bin.Body.String() != p.bin {
			t.Fatalf("the binary: %d %q", bin.Code, bin.Body)
		}
		sum := sha256.Sum256(bin.Body.Bytes())
		if v, err := release.CheckFollow("1.0.0", hex.EncodeToString(sum[:]), int64(bin.Body.Len()), release.Linux(p.arch), sig.Body.Bytes()); err != nil || v != "1.1.0" {
			t.Fatalf("the machine's check: %q %v", v, err)
		}
	}
	if n := p.downloads.Load(); n != 1 {
		t.Errorf("downloaded %d times", n)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("an earlier release is still kept")
	}
	// lost from the disk: downloaded again
	if err := os.RemoveAll(filepath.Join(p.e.DataDir(), "releases")); err != nil {
		t.Fatal(err)
	}
	if bin := p.send("GET", "/machine/v1/binary", ""); bin.Code != 200 || bin.Body.String() != p.bin {
		t.Errorf("after its file went: %d %q", bin.Code, bin.Body)
	}
}

// A new machine says which CPU it has (?arch=) before its first hello: it is served that
// release's swbctl, or this server's own when it has the same CPU.
func TestNewMachineIsServedTheBinaryItAsksFor(t *testing.T) {
	p := newOtherCPUPool(t, "1.1.0")
	sig := p.send("GET", "/machine/v1/binary.sig?arch="+p.arch, "")
	bin := p.send("GET", "/machine/v1/binary?arch="+p.arch, "")
	if sig.Code != 200 || bin.Code != 200 || bin.Body.String() != p.bin {
		t.Fatalf("another CPU: %d, %d %.200s", sig.Code, bin.Code, bin.Body)
	}
	sum := sha256.Sum256(bin.Body.Bytes())
	if _, err := release.CheckFollow("1.0.0", hex.EncodeToString(sum[:]), int64(bin.Body.Len()), release.Linux(p.arch), sig.Body.Bytes()); err != nil {
		t.Errorf("the machine's check: %v", err)
	}
	asked := p.asked.Load()
	if w := p.send("GET", "/machine/v1/binary?arch="+runtime.GOARCH, ""); w.Code != 200 || w.Body.String() == p.bin {
		t.Errorf("this CPU: %d", w.Code)
	}
	if w := p.send("GET", "/machine/v1/binary?arch=riscv64", ""); w.Code != 409 || w.Body.Len() > 1000 {
		t.Errorf("an unknown CPU: %d %.200s", w.Code, w.Body)
	}
	if p.asked.Load() != asked {
		t.Error("asked GitHub for this CPU's or an unknown one's")
	}
	p.token = "sbm_wrong"
	if w := p.send("GET", "/machine/v1/binary?arch="+p.arch, ""); w.Code != 401 {
		t.Errorf("without the machine's token: %d", w.Code)
	}
	p = newOtherCPUPool(t, "1.1.1-dev.3+gabcdef0")
	if w := p.send("GET", "/machine/v1/binary?arch="+p.arch, ""); w.Code != 409 || !strings.Contains(w.Body.String(), "development build") {
		t.Errorf("a development server: %d %.200s", w.Code, w.Body)
	}
}

// One that still fits keeps working while its update is downloaded, then is told to say hello
// again (its poll is refused, once no chat is mid-turn) and updates. A newer one is left alone.
func TestOtherCPUMachineThatFitsUpdatesWhenReady(t *testing.T) {
	p := newOtherCPUPool(t, "1.1.0")
	if w := p.hello(core.Version, "1.2.0"); w.Code != 200 {
		t.Fatalf("a newer build: %d %s", w.Code, w.Body)
	}
	if w := p.hello(core.Version, "1.1.0"); w.Code != 200 {
		t.Fatalf("this build: %d %s", w.Code, w.Body)
	}
	if n := p.downloads.Load(); n != 0 {
		t.Fatalf("downloaded %d times for machines that need nothing", n)
	}
	if w := p.hello(core.Version, "1.0.0"); w.Code != 200 {
		t.Fatalf("an older build, before its update is here: %d %s", w.Code, w.Body)
	}
	if _, err := p.e.MachineRelease(t.Context(), release.Linux(p.arch)); err != nil {
		t.Fatal(err)
	}
	// a reconnect doesn't end its work: only its refused poll does
	if w := p.hello(core.Version, "1.0.0"); w.Code != 200 {
		t.Fatalf("a hello of its own: %d %s", w.Code, w.Body)
	}
	// (polls carry its commands until none is on its way, then one is refused)
	var acked []string
	refused := false
	for range 10 {
		b, _ := json.Marshal(map[string]any{"running": []string{}, "acked": acked, "boot": "b"})
		w := p.send("POST", "/machine/v1/poll", string(b))
		if w.Code == 409 {
			refused = true
			break
		}
		var cmds []core.MachineCommand
		if err := json.Unmarshal(w.Body.Bytes(), &cmds); w.Code != 200 || err != nil {
			t.Fatalf("poll: %d %s", w.Code, w.Body)
		}
		acked = nil
		for _, c := range cmds {
			acked = append(acked, c.ID)
		}
	}
	if !refused {
		t.Fatal("never told to say hello again")
	}
	if w := p.hello(core.Version, "1.0.0"); w.Code != 409 {
		t.Fatalf("an older build, its update here: %d %s", w.Code, w.Body)
	}
	if bin := p.send("GET", "/machine/v1/binary", ""); bin.Code != 200 || bin.Body.String() != p.bin {
		t.Fatalf("the binary: %d %q", bin.Code, bin.Body)
	}
	if w := p.hello(core.Version, "1.1.0"); w.Code != 200 || p.outdated() != nil {
		t.Fatalf("updated: %d %s, outdated %+v", w.Code, w.Body, p.outdated())
	}
}

// GitHub out of reach: the machine is told why, and the next try gets it.
func TestOtherCPUReleaseCantBeDownloaded(t *testing.T) {
	p := newOtherCPUPool(t, "1.1.0")
	p.down.Store(true)
	p.hello("an-older-runner", "1.0.0")
	if w := p.send("GET", "/machine/v1/binary", ""); w.Code != 503 || !strings.Contains(w.Body.String(), "HTTP 500") {
		t.Fatalf("the binary: %d %s", w.Code, w.Body)
	}
	if o := p.outdated(); o == nil || !o.SelfUpdate || !strings.Contains(o.Reason, "couldn't download release 1.1.0") || !strings.Contains(o.Reason, "HTTP 500") {
		t.Fatalf("outdated: %+v", o)
	}
	if w := p.hello(core.Version, "1.0.0"); w.Code != 200 {
		t.Fatalf("one that still fits is kept waiting: %d %s", w.Code, w.Body)
	}
	p.hello("an-older-runner", "1.0.0")
	_, _ = p.e.MachineRelease(t.Context(), release.Linux(p.arch)) // (a try that hello may have begun has ended)
	restore := core.SetReleaseBackoffForTest(time.Hour)
	n := p.asked.Load()
	if w := p.send("GET", "/machine/v1/binary", ""); w.Code != 503 || !strings.Contains(w.Body.String(), "HTTP 500") || p.asked.Load() != n {
		t.Fatalf("asked GitHub again at once (%d requests): %d %s", p.asked.Load()-n, w.Code, w.Body)
	}
	restore()
	p.down.Store(false)
	// (a try begun while it was down may still be ending)
	for i := 0; ; i++ {
		w := p.send("GET", "/machine/v1/binary", "")
		if w.Code == 200 {
			break
		}
		if i == 2 {
			t.Fatalf("GitHub is back: %d %s", w.Code, w.Body)
		}
	}
}

// One newer than the server that doesn't fit it (the server went back) never takes the server's
// older release: updated by hand, and its hello starts no download.
func TestOtherCPUMachineNewerThanTheServer(t *testing.T) {
	p := newOtherCPUPool(t, "1.1.0")
	if w := p.hello("a-newer-runner", "1.2.0"); w.Code != 409 || !strings.Contains(w.Body.String(), "update it by hand: it runs a newer release than the server (1.1.0)") {
		t.Fatalf("hello: %d %s", w.Code, w.Body)
	}
	if o := p.outdated(); o == nil || o.SelfUpdate || !strings.Contains(o.Reason, "newer release") {
		t.Fatalf("outdated: %+v", o)
	}
	if n := p.downloads.Load(); n != 0 {
		t.Errorf("downloaded %d times", n)
	}
}

// A development build has no release: by hand, saying why, and never this CPU's program.
func TestOtherCPUMachineOfADevelopmentServer(t *testing.T) {
	const build = "1.1.1-dev.3+gabcdef0"
	p := newOtherCPUPool(t, build)
	if w := p.hello(core.Version, "1.0.0"); w.Code != 200 {
		t.Fatalf("one that fits: %d %s", w.Code, w.Body)
	}
	w := p.hello("an-older-runner", "1.0.0")
	if w.Code != 409 || !strings.Contains(w.Body.String(), "runs a different Switchboard") || !strings.Contains(w.Body.String(), "update it by hand: the server runs a development build ("+build+")") {
		t.Fatalf("hello: %d %s", w.Code, w.Body)
	}
	if o := p.outdated(); o == nil || o.SelfUpdate || !strings.Contains(o.Reason, "development build") {
		t.Fatalf("outdated: %+v", o)
	}
	if w := p.send("GET", "/machine/v1/binary", ""); w.Code != 409 || !strings.Contains(w.Body.String(), "development build") {
		t.Errorf("the binary: %d %.200s", w.Code, w.Body)
	}
	if w := p.send("GET", "/machine/v1/binary.sig", ""); w.Code != 404 {
		t.Errorf("the signature: %d", w.Code)
	}
}

// A machine that couldn't put its update in place says why, and the apps show it until it says
// something else.
func TestMachineSaysWhyItsUpdateFailed(t *testing.T) {
	p := newOtherCPUPool(t, "1.1.0")
	p.hello("an-older-runner", "1.0.0")
	if _, err := p.e.MachineRelease(t.Context(), release.Linux(p.arch)); err != nil {
		t.Fatal(err)
	}
	since := p.outdated().Since
	for _, c := range [][2]string{
		{"can't \x1b\u202eupdate\n/x/swbctl:\x07 no space left on device", "its last try failed: can't update /x/swbctl: no space left on device"},
		{"", ""},
	} {
		said, want := c[0], c[1]
		if w := p.helloFailed("an-older-runner", "1.0.0", said); w.Code != 409 {
			t.Fatalf("hello: %d %s", w.Code, w.Body)
		}
		if o := p.outdated(); o == nil || !o.SelfUpdate || o.Reason != want || o.Since != since {
			t.Errorf("said %q: %+v", said, o)
		}
	}
}
