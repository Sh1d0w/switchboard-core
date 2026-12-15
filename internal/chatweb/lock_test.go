package chatweb

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/images"
)

func TestPinnedChrome(t *testing.T) {
	l := Pins()
	if l.Chrome.Version != "159.0.8154.59" {
		t.Fatalf("version %q", l.Chrome.Version)
	}
	// (the spikes' file: RESULTS.md, setup; arm64 recorded when the pin was written)
	for arch, want := range map[string]Archive{
		"amd64": {Size: 208943154, SHA256: "90a50ae501264dcba9ebacf3986475a8ca4fc42c455d06e431da85bea4cca423"},
		"arm64": {Size: 207208211, SHA256: "fe56e982b4c76a71884a0ebc624ad8c0e47a8b64675bca90e588036adfac3fe9"},
	} {
		a, ok := l.ForArch(arch)
		if !ok || a.Size != want.Size || a.SHA256 != want.SHA256 || !allowedURL(a.URL) {
			t.Errorf("%s: %+v", arch, a)
		}
	}
	if _, ok := l.ForArch("riscv64"); ok {
		t.Error("no pin for riscv64")
	}
}

func TestLockRefusesWhatIsNotAPin(t *testing.T) {
	good := string(lockJSON)
	for name, bad := range map[string]string{
		"another host":             strings.Replace(good, "https://storage.googleapis.com/chrome-for-testing-public/159.0.8154.59/linux64/", "https://example.com/159.0.8154.59/linux64/", 1),
		"another version":          strings.Replace(good, "/159.0.8154.59/linux64/", "/158.0.1.1/linux64/", 1),
		"short sum":                strings.Replace(good, "90a50ae501264dcba9ebacf3986475a8ca4fc42c455d06e431da85bea4cca423", "90a50ae5", 1),
		"upper-case sum":           strings.Replace(good, "90a50ae501264dcba9ebacf3986475a8ca4fc42c455d06e431da85bea4cca423", "90A50AE501264DCBA9EBACF3986475A8CA4FC42C455D06E431DA85BEA4CCA423", 1),
		"no size":                  strings.Replace(good, `"size": 208943154`, `"size": 0`, 1),
		"bad md5":                  strings.Replace(good, "Q4BGXAchstn7gF55U4qXJg==", "nope", 1),
		"unknown key":              strings.Replace(good, `"revision"`, `"revisions"`, 1),
		"no arm64":                 strings.Replace(good, `"linux-arm64":`, `"mac-arm64":`, 1),
		"bad version":              strings.Replace(good, `"version": "159.0.8154.59"`, `"version": "159"`, 1),
		"shell of another version": strings.Replace(good, "/159.0.8154.59/linux64/chrome-headless-shell-linux64.zip", "/158.0.1.1/linux64/chrome-headless-shell-linux64.zip", 1),
		"shell is chrome":          strings.Replace(good, "/linux64/chrome-headless-shell-linux64.zip", "/linux64/chrome-linux64.zip", 1),
		"no shell for arm64": strings.Replace(good, `"linux-arm64": {
        "url": "https://storage.googleapis.com/chrome-for-testing-public/159.0.8154.59/linux-arm64/chrome-headless-shell`, `"mac-arm64": {
        "url": "https://storage.googleapis.com/chrome-for-testing-public/159.0.8154.59/linux-arm64/chrome-headless-shell`, 1),
	} {
		if bad == good {
			t.Fatalf("%s: the test's change didn't apply", name)
		}
		if _, err := parseLock([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseLock(lockJSON); err != nil {
		t.Fatal(err)
	}
}

func TestOlderVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"158.0.9999.1", "159.0.8154.59", true},
		{"159.0.8154.59", "159.0.8154.59", false},
		{"159.0.8154.60", "159.0.8154.59", false},
		{"159.0.8154.9", "159.0.8154.59", true}, // (numbers, not text)
		{"160.0.1.1", "159.0.8154.59", false},
		{"", "159.0.8154.59", false},
		{"159.0.8154", "159.0.8154.59", false},
		{"159.0.8154.59", "junk", false},
	} {
		if got := olderVersion(c.a, c.b); got != c.want {
			t.Errorf("olderVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// The base image's renderer is the pinned Chrome's chrome-headless-shell (one pin): the
// Dockerfile's literal ARGs equal the lock's version and sums, and its download is the lock's.
func TestImageRendererIsThePin(t *testing.T) {
	b, err := fs.ReadFile(images.Files, "base/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	arg := func(name string) string {
		m := regexp.MustCompile(`(?m)^ARG ` + name + `=(\S+)$`).FindStringSubmatch(string(b))
		if m == nil {
			t.Fatalf("no ARG %s in images/base/Dockerfile", name)
		}
		return m[1]
	}
	l := Pins()
	if v := arg("RENDER_CHROME"); v != l.Chrome.Version {
		t.Errorf("the image's renderer is %s, the lock's Chrome %s", v, l.Chrome.Version)
	}
	for name, p := range map[string]string{"RENDER_SHA256_AMD64": "linux64", "RENDER_SHA256_ARM64": "linux-arm64"} {
		if got, want := arg(name), l.Shell.Downloads[p].SHA256; got != want {
			t.Errorf("%s = %s, the lock's %s chrome-headless-shell is %s", name, got, p, want)
		}
	}
	url := `https://storage.googleapis.com/chrome-for-testing-public/${RENDER_CHROME}/$p/chrome-headless-shell-$p.zip`
	if !strings.Contains(string(b), url) {
		t.Errorf("the render stage doesn't download %s", url)
	}
	for _, p := range []string{"linux64", "linux-arm64"} {
		if a := l.Shell.Downloads[p]; a.URL != strings.NewReplacer("${RENDER_CHROME}", l.Chrome.Version, "$p", p).Replace(url) {
			t.Errorf("the lock's %s chrome-headless-shell is at %s", p, a.URL)
		}
	}
}
