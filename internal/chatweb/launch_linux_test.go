package chatweb

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// spikeFlags is the launch line every spike ran (browser-spikes/files/launch.sh, with the
// default --disable-gpu), for a 1280 × 600 viewport.
var spikeFlags = strings.Fields(`--headless=new --user-data-dir=/sb/profile --disk-cache-dir=/sb/cache --disk-cache-size=268435456
--remote-debugging-port=9222 --proxy-server=http://127.0.0.1:3128 --proxy-bypass-list=<-loopback>
--no-first-run --no-default-browser-check --disable-search-engine-choice-screen --password-store=basic
--disable-sync --disable-background-networking --disable-component-update --disable-default-apps
--disable-domain-reliability --no-pings --disable-breakpad --breakpad-dump-location=/sb/cache/crash
--noerrdialogs --hide-crash-restore-bubble --disable-extensions --disable-notifications
--deny-permission-prompts --disable-prompt-on-repost --disable-popup-blocking
--disable-features=Translate,MediaRouter,OptimizationHints,DialMediaRouteProvider,AutofillServerCommunication
--disable-quic --enable-automation --window-size=1280,800 --force-device-scale-factor=1
--lang=en-US --force-color-profile=srgb --disable-gpu about:blank`)

// The spikes' line, and D21's user agent (not measured in the spikes, so a flag of its own).
func TestChromeArgsAreTheSpikes(t *testing.T) {
	const ua = "--user-agent=Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
	got := chromeArgs("159.0.8154.59", 1280, 600, false)
	if i := slices.Index(got, ua); i < 0 || got[i-1] != "--enable-automation" {
		t.Errorf("no user agent of Chrome 159's after --enable-automation: %v", got)
	} else {
		got = slices.Delete(got, i, i+1)
	}
	if !slices.Equal(got, spikeFlags) {
		t.Errorf("flags differ from the measured launch line:\n got %v\nwant %v", got, spikeFlags)
	}
}

// D21 (b): a normal Chrome's user agent of the pinned version, never "Headless"; navigator.webdriver
// stays true (--enable-automation is kept).
func TestUserAgentIsAPlainChromes(t *testing.T) {
	for v, major := range map[string]string{"159.0.8154.59": "159", "160.0.1.2": "160"} {
		ua := userAgent(v)
		if strings.Contains(ua, "Headless") || !strings.Contains(ua, " Chrome/"+major+".0.0.0 ") || strings.ContainsAny(ua, "\"\n") {
			t.Errorf("%s: %q", v, ua)
		}
		if !slices.Contains(chromeArgs(v, 1280, 800, false), "--enable-automation") {
			t.Error("navigator.webdriver would go")
		}
	}
}

func TestLaunchSpecCheck(t *testing.T) {
	good := LaunchSpec{Mode: "system", Chrome: "159.0.8154.59", Width: 1280, Height: 800}
	if err := good.check(); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]LaunchSpec{
		"mode":        {Mode: "root", Chrome: "159.0.8154.59", Width: 1280, Height: 800},
		"version":     {Mode: "system", Width: 1280, Height: 800},
		"tiny":        {Mode: "system", Chrome: "159.0.8154.59", Width: 10, Height: 800},
		"huge":        {Mode: "system", Chrome: "159.0.8154.59", Width: 1280, Height: 90000},
		"chain alone": {Mode: "chain", Chrome: "159.0.8154.59", Width: 1280, Height: 800},
		"chain root":  {Mode: "chain", Chrome: "159.0.8154.59", Width: 1280, Height: 800, Root: "rel", Chat: "/c", UID: 1000},
		"chain uid 0": {Mode: "chain", Chrome: "159.0.8154.59", Width: 1280, Height: 800, Root: "/r", Chat: "/c"},
	} {
		if s.check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestResetIfNewer(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "Cookies"), []byte("c"), 0o600)
	os.WriteFile(filepath.Join(dir, "Last Version"), []byte("159.0.8154.59"), 0o600)
	if note := resetIfNewer(dir, "159.0.8154.59"); note != "" {
		t.Errorf("the same Chrome: %q", note)
	}
	if note := resetIfNewer(dir, "160.0.1.2"); note != "" {
		t.Errorf("a newer Chrome: %q", note)
	}
	os.WriteFile(filepath.Join(dir, "Last Version"), []byte("160.0.7000.1\n"), 0o600)
	note := resetIfNewer(dir, "159.0.8154.59")
	if !strings.Contains(note, "160.0.7000.1") || !strings.Contains(note, "reset") {
		t.Errorf("note %q", note)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("the profile kept %v", ents)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error("the profile's folder (a mount point) went")
	}
}

func TestProxyTarget(t *testing.T) {
	for in, want := range map[string]string{
		"Example.COM.:443":    "example.com:443",
		"10.0.0.1:80":         "10.0.0.1:80",
		"[::1]:8080":          "::1:8080",
		"localhost:3000":      "localhost:3000",
		"under_score.dev:443": "under_score.dev:443",
	} {
		h, p, err := proxyTarget(in)
		if err != nil || h+":"+p != want {
			t.Errorf("%s: %s:%s %v", in, h, p, err)
		}
	}
	for _, in := range []string{"[fe80::1%eth0]:80", "no-port", "bad host:80", "-x.com:80", "a..b:80", strings.Repeat("a", 64) + ".com:80", "x/y:80"} {
		if _, _, err := proxyTarget(in); err == nil {
			t.Errorf("%q taken", in)
		}
	}
}

// The chain's root, as nr-chain.sh built it (spike S1 case 2 B): private mounts first, the
// root read-only before anything is mounted in it, every device of six bound, the chat's five
// folders, the pivot last.
func TestChainPlan(t *testing.T) {
	ops := chainPlan("/d/root", "/d/chats/c1")
	if ops[0].dst != "/" || ops[0].flags&unix.MS_PRIVATE == 0 || ops[0].flags&unix.MS_REC == 0 {
		t.Errorf("first: %+v", ops[0])
	}
	if ops[1].src != "/d/root" || ops[1].dst != "/d/root" || ops[2].kind != opRemountRO {
		t.Errorf("the root: %+v %+v", ops[1], ops[2])
	}
	if last := ops[len(ops)-1]; last.kind != opPivot || last.dst != "/d/root" {
		t.Errorf("last: %+v", last)
	}
	var binds, devs []string
	for _, o := range ops {
		if o.kind == opMount && o.flags&unix.MS_BIND != 0 && o.dst != "/d/root" {
			if strings.HasPrefix(o.src, "/dev/") {
				devs = append(devs, strings.TrimPrefix(o.src, "/dev/"))
			} else {
				binds = append(binds, o.src+"→"+strings.TrimPrefix(o.dst, "/d/root"))
			}
		}
		if o.kind == opMount && o.fs == "tmpfs" && o.flags&unix.MS_NOSUID == 0 {
			t.Errorf("a tmpfs without nosuid: %+v", o)
		}
		if !strings.HasPrefix(o.dst, "/d/root") && o.dst != "/" {
			t.Errorf("a step outside the root: %+v", o)
		}
	}
	if !slices.Equal(devs, chainDevices) {
		t.Errorf("devices %v", devs)
	}
	ro := 0
	for i, o := range ops {
		if o.kind == opRemountRO && o.dst == "/d/root/sb/net" && ops[i-1].dst == o.dst {
			ro++
		}
	}
	if ro != 1 {
		t.Error("the manager's net folder isn't read-only in the chain")
	}
	want := []string{"/d/chats/c1/profile→/sb/profile", "/d/chats/c1/cache→/sb/cache", "/d/chats/c1/share→/sb/browser",
		"/d/chats/c1/run→/sb/run", "/d/chats/c1/net→/sb/net"}
	if !slices.Equal(binds, want) {
		t.Errorf("binds %v", binds)
	}
}

func TestROFlagsKeepLockedOnes(t *testing.T) {
	f := roFlags(unix.ST_NODEV | unix.ST_NOEXEC | unix.ST_RELATIME)
	for _, want := range []uintptr{unix.MS_REMOUNT, unix.MS_BIND, unix.MS_RDONLY, unix.MS_NOSUID, unix.MS_NODEV, unix.MS_NOEXEC, unix.MS_RELATIME} {
		if f&want == 0 {
			t.Errorf("lacks %#x", want)
		}
	}
	if f&unix.MS_NOATIME != 0 {
		t.Error("noatime added")
	}
}

func TestChromeArgsWebGL(t *testing.T) {
	got := chromeArgs("159.0.8154.59", 1280, 600, true)
	if got[len(got)-1] != "about:blank" || got[len(got)-2] != "--enable-unsafe-swiftshader" {
		t.Errorf("WebGL on: want --enable-unsafe-swiftshader before the page, got %v", got[len(got)-3:])
	}
	if slices.Contains(chromeArgs("159.0.8154.59", 1280, 600, false), "--enable-unsafe-swiftshader") {
		t.Error("WebGL off: the flag is there")
	}
}
