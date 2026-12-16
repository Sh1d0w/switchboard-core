package chatweb

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The pin: which Chrome for Testing this swbctl runs as agents' browser, per CPU, by URL,
// size and SHA-256 (browser.lock, compiled in). Google's lists of Chrome for Testing builds
// (known-good-versions-with-downloads.json, last-known-good-versions-with-downloads.json)
// carry URLs and no checksums, so the SHA-256 is ours, taken when the pin moves; Google's
// storage gives each file's MD5 (its x-goog-hash header), recorded beside it as a second
// witness. 159.0.8154.59 was Stable on 2026-12-15; its linux64 file and checksum are the ones
// the browser spikes ran (browser-spikes/RESULTS.md, setup). Machines verify size and SHA-256
// before unpacking anything.
//
// The same version's chrome-headless-shell is the base image's renderer (Switchboard's own
// renders, runner/render.ts; browser-sidecar plan §12): one pin for both. Its sums are here, and
// images/base/Dockerfile repeats them as literal ARGs (the base image's tag hashes its own files,
// so a bump must change them there); a test keeps the two equal.

//go:embed browser.lock
var lockJSON []byte

// Archive is one pinned download.
type Archive struct {
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	MD5    string `json:"md5"` // Google's (base64, as its storage gives it)
}

// Chrome is the pinned Chrome for Testing.
type Chrome struct {
	Version  string `json:"version"`  // 159.0.8154.59
	Revision string `json:"revision"` // Chromium's
	// Downloads per Chrome for Testing platform (linux64, linux-arm64)
	Downloads map[string]Archive `json:"downloads"`
}

// Shell is the pinned chrome-headless-shell: the image's renderer, Chrome's version.
type Shell struct {
	Downloads map[string]Archive `json:"downloads"`
}

// Lock is browser.lock.
type Lock struct {
	Chrome Chrome `json:"chrome"`
	Shell  Shell  `json:"chrome-headless-shell"`
}

var pins = func() Lock {
	l, err := parseLock(lockJSON)
	if err != nil {
		panic("chatweb: browser.lock: " + err.Error())
	}
	return l
}()

// Pins is the compiled-in lock.
func Pins() Lock { return pins }

// cftBase is where Chrome for Testing's files are (and the only place a pin may point).
const cftBase = "https://storage.googleapis.com/chrome-for-testing-public/"

// platforms are Chrome for Testing's names for the CPUs machines run (GOARCH → platform).
var platforms = map[string]string{"amd64": "linux64", "arm64": "linux-arm64"}

var versionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)

func parseLock(b []byte) (Lock, error) {
	var l Lock
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return l, err
	}
	return l, l.check()
}

func (l Lock) check() error {
	c := l.Chrome
	if !versionRe.MatchString(c.Version) {
		return fmt.Errorf("chrome: version %q isn't a.b.c.d", c.Version)
	}
	if err := checkDownloads("chrome", c.Version, c.Downloads); err != nil {
		return err
	}
	return checkDownloads("chrome-headless-shell", c.Version, l.Shell.Downloads)
}

// checkDownloads: one archive per platform machines run, each Chrome for Testing's own file of
// that product and version, with its size and sums.
func checkDownloads(product, version string, d map[string]Archive) error {
	for _, p := range platforms {
		a, ok := d[p]
		if !ok {
			return fmt.Errorf("%s: no %s download", product, p)
		}
		if want := cftBase + version + "/" + p + "/" + product + "-" + p + ".zip"; a.URL != want {
			return fmt.Errorf("%s %s: url %q, want %q", product, p, a.URL, want)
		}
		if a.Size <= 0 || len(a.SHA256) != 64 || strings.Trim(a.SHA256, "0123456789abcdef") != "" {
			return fmt.Errorf("%s %s: size and a lower-case hex sha256 are required", product, p)
		}
		if m, err := base64.StdEncoding.DecodeString(a.MD5); err != nil || len(m) != 16 {
			return fmt.Errorf("%s %s: md5 isn't Google's base64 MD5", product, p)
		}
	}
	for p := range d {
		if !knownPlatform(p) {
			return fmt.Errorf("%s: %s isn't a platform machines run", product, p)
		}
	}
	return nil
}

func knownPlatform(p string) bool {
	for _, q := range platforms {
		if p == q {
			return true
		}
	}
	return false
}

// ForArch is the pinned download for a CPU (GOARCH), false where none is.
func (l Lock) ForArch(goarch string) (Archive, bool) {
	p, ok := platforms[goarch]
	if !ok {
		return Archive{}, false
	}
	a, ok := l.Chrome.Downloads[p]
	return a, ok
}

// download is a pin as the shared fetch takes it.
func (a Archive) download() sidecar.Download {
	return sidecar.Download{URL: a.URL, Size: a.Size, SHA256: a.SHA256}
}

// allowedURL: a pin only ever points at Chrome for Testing's storage (tests add theirs).
var allowedURL = func(u string) bool { return strings.HasPrefix(u, cftBase) }

// olderVersion: Chrome version a is older than b (a.b.c.d, compared part by part as numbers;
// a version that doesn't parse is never older).
func olderVersion(a, b string) bool {
	pa, oka := versionParts(a)
	pb, okb := versionParts(b)
	if !oka || !okb {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func versionParts(v string) ([4]int, bool) {
	var out [4]int
	if !versionRe.MatchString(v) {
		return out, false
	}
	for i, s := range strings.Split(v, ".") {
		n, err := strconv.Atoi(s)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
