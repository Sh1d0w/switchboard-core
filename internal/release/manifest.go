package release

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// Manifest is a release's manifest.json, as .github/workflows/release.yml writes it:
//
//	{"version": "1.0.0", "commit": "<sha>", "api": 2, "api_min": 1, "protocol": 3, "setup_schema": 1,
//	 "assets": {"swbctl-linux-amd64": {"sha256": "<hex>", "size": 41234567}, "swbctl-linux-arm64": …,
//	            "contract-fixtures.tar.gz": …}}
//
// The levels are compat.json's at that commit (docs/site/reference/versions.md), so a client can
// tell what a release speaks before it downloads it. manifest.json.sig signs its exact bytes:
// they are verified as read and never re-encoded. Fields a reader doesn't know are ignored.
type Manifest struct {
	Version     string           `json:"version"`
	Commit      string           `json:"commit"`
	API         int              `json:"api"`
	APIMin      int              `json:"api_min"`
	Protocol    int              `json:"protocol"`
	SetupSchema int              `json:"setup_schema"`
	Assets      map[string]Asset `json:"assets"`
}

// Asset is one file of a release.
type Asset struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// The release's file names.
const (
	ManifestName  = "manifest.json"
	SignatureName = "manifest.json.sig"
)

// Platform is the system and CPU a swbctl is built for, as Go names them.
type Platform struct{ OS, Arch string }

func (p Platform) String() string { return p.OS + "/" + p.Arch }

// Linux is Linux on arch: what servers, and the machines' chats, run on.
func Linux(arch string) Platform { return Platform{OS: "linux", Arch: arch} }

// Own is the platform this program was built for.
func Own() Platform { return Platform{OS: runtime.GOOS, Arch: runtime.GOARCH} }

// Platforms are what a release is built for (docs/RELEASING.md lists the files): Linux for
// servers and machines, macOS for a Mac's machine agent, whose chats run in Linux too.
var Platforms = []Platform{Linux("amd64"), Linux("arm64"), {OS: "darwin", Arch: "arm64"}}

// Valid says whether p is one a release has. (One read from a server or a machine goes into a
// file name and a URL: nothing else may.)
func (p Platform) Valid() bool { return slices.Contains(Platforms, p) }

// BinaryAsset is swbctl's asset name for a platform: swbctl-<os>-<arch>.
func BinaryAsset(p Platform) string { return "swbctl-" + p.OS + "-" + p.Arch }

var (
	hexSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)
	assetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// ParseManifest reads and checks a manifest.json (not its signature: Verify does both).
func ParseManifest(b []byte) (*Manifest, error) {
	if err := strictJSON(b); err != nil {
		return nil, fmt.Errorf("manifest.json isn't a release manifest: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest.json isn't a release manifest: %v", err)
	}
	if !IsRelease(m.Version) {
		return nil, fmt.Errorf("manifest.json's version %q isn't a release version", m.Version)
	}
	if len(m.Assets) == 0 {
		return nil, fmt.Errorf("manifest.json lists no files")
	}
	for name, a := range m.Assets {
		if !assetName.MatchString(name) || name == ManifestName || name == SignatureName {
			return nil, fmt.Errorf("manifest.json lists a file named %q", name)
		}
		if !hexSHA256.MatchString(a.SHA256) || a.Size <= 0 {
			return nil, fmt.Errorf("manifest.json's entry for %s has no valid sha256 and size", name)
		}
	}
	return &m, nil
}

// Binary is the entry for swbctl on p.
func (m *Manifest) Binary(p Platform) (Asset, error) {
	a, ok := m.Assets[BinaryAsset(p)]
	if !ok {
		return Asset{}, fmt.Errorf("release %s has no swbctl for %s", m.Version, p)
	}
	return a, nil
}

// strictJSON refuses what encoding/json would read leniently, so the manifest that was signed
// reads one way only: a key twice in one object (json keeps the last), or two keys that differ
// only in case (json matches field names case-insensitively, so "Version" would fill version).
// Unknown keys are fine (fields a reader doesn't know are ignored), and so is any key's case
// when no other key in the object folds to it, except that the manifest's own fields must be
// spelt as they are.
func strictJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := strictValue(d, 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more after the manifest's object")
	}
	return nil
}

// the fields as signed: a key folding to one of these must be exactly it
var manifestFields = []string{"version", "commit", "api", "api_min", "protocol", "setup_schema", "assets", "sha256", "size"}

func strictValue(d *json.Decoder, depth int) error {
	if depth > 16 {
		return errors.New("nested too deep")
	}
	t, err := d.Token()
	if err != nil {
		return err
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]string{} // folded → as written
		for d.More() {
			kt, err := d.Token()
			if err != nil {
				return err
			}
			k := kt.(string)
			// ASCII only: encoding/json matches field names with Unicode case folding, so
			// "verſion" (U+017F) or a Kelvin sign would fill "version"/"sha256"'s neighbours
			for i := 0; i < len(k); i++ {
				if k[i] >= 0x80 {
					return fmt.Errorf("the key %q isn't plain ASCII", k)
				}
			}
			f := strings.ToLower(k)
			if prev, ok := seen[f]; ok {
				if prev == k {
					return fmt.Errorf("the key %q appears twice", k)
				}
				return fmt.Errorf("the keys %q and %q differ only in case", prev, k)
			}
			seen[f] = k
			for _, mf := range manifestFields {
				if f == mf && k != mf {
					return fmt.Errorf("the key %q must be spelt %q", k, mf)
				}
			}
			if err := strictValue(d, depth+1); err != nil {
				return err
			}
		}
		_, err := d.Token() // }
		return err
	case json.Delim('['):
		for d.More() {
			if err := strictValue(d, depth+1); err != nil {
				return err
			}
		}
		_, err := d.Token() // ]
		return err
	}
	return nil
}
