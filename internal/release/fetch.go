package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
)

// The release cache, shared by `swbctl release fetch`, `self-update`, `server update` and the
// setup (internal/setup's binaryFor):
//
//	<cache>/<version>/manifest.json        the signed manifest, verified before it was written
//	<cache>/<version>/manifest.json.sig
//	<cache>/<version>/swbctl.sig           both in one file: the PUT /server/update/swbctl.sig body
//	<cache>/<version>/linux-<arch>/swbctl  the binary, checked against the manifest
//
// <cache> is $XDG_CACHE_HOME/switchboard/releases (~/.cache/switchboard/releases). Nothing in it
// is trusted as it lies there: every use verifies the manifest's signature and the binary's hash
// again (CachedBinary), so a changed cache file is downloaded anew, never used.

// DefaultCacheDir is the release cache for getenv's XDG_CACHE_HOME and home.
func DefaultCacheDir(getenv func(string) string) string {
	h, _ := os.UserHomeDir()
	return filepath.Join(osutil.XDGDir(getenv, "XDG_CACHE_HOME", filepath.Join(h, ".cache")), "switchboard", "releases")
}

// Fetcher gets verified release binaries.
type Fetcher struct {
	Source *Source // where releases are downloaded from (nil with Dir)
	Dir    string  // --from DIR: the release's files are here instead (manifest.json, its .sig, the binaries)
	Cache  string  // DefaultCacheDir
	// Self is this program (os.Executable()) and SelfVersion its version (core.Build): when a
	// release asks for this very build, it is copied rather than downloaded, if its hash matches.
	Self, SelfVersion, SelfArch string
	// Progress reports a binary's download (bytes; total -1 when unknown).
	Progress func(done, total int64)
}

// Fetched is a verified release binary in the cache.
type Fetched struct {
	Version   string `json:"version"`
	Arch      string `json:"arch"`
	Binary    string `json:"binary"`     // <cache>/<version>/linux-<arch>/swbctl
	Manifest  string `json:"manifest"`   // <cache>/<version>/manifest.json
	Signature string `json:"signature"`  // <cache>/<version>/manifest.json.sig
	UpdateSig string `json:"update_sig"` // <cache>/<version>/swbctl.sig
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Key       string `json:"key"`  // the id of the key that signed it
	From      string `json:"from"` // cache, self, download or dir
	Levels    struct {
		API         int `json:"api"`
		APIMin      int `json:"api_min"`
		Protocol    int `json:"protocol"`
		SetupSchema int `json:"setup_schema"`
	} `json:"levels"`
}

// Fetch is what the setup engine asks for (internal/setup.ReleaseFetcher): the path of a
// verified swbctl of version for linux/arch.
func (f *Fetcher) Fetch(ctx context.Context, version, arch string, progress func(done, total int64)) (string, error) {
	g := *f
	if progress != nil {
		g.Progress = progress
	}
	r, err := g.Get(ctx, version, arch)
	if err != nil {
		return "", err
	}
	return r.Binary, nil
}

// UpdateSig is release version's swbctl.sig (its manifest and signature, the swbctl.sig
// upload's form), verified, from the cache when it holds them, else downloaded (or read from
// Dir) and kept in the cache: what the setup puts beside a release swbctl it installs as a
// server, so the server's machines follow it (GET /machine/v1/binary.sig).
func (f *Fetcher) UpdateSig(ctx context.Context, version string) ([]byte, error) {
	if !IsRelease(version) {
		return nil, fmt.Errorf("%q isn't a release version (like 1.0.0 or 1.0.0-rc.1)", version)
	}
	manifest, sig, m, _, err := f.manifest(ctx, version)
	if err != nil {
		return nil, err
	}
	if err := f.keepManifest(filepath.Join(f.Cache, m.Version), manifest, sig); err != nil {
		return nil, err
	}
	return MarshalUpdateSig(manifest, sig), nil
}

// Get makes sure the cache holds release version's swbctl for linux/arch, verified, and says
// where. version "latest" (or "") is the newest release.
func (f *Fetcher) Get(ctx context.Context, version, arch string) (*Fetched, error) {
	if !ValidArch(arch) {
		return nil, fmt.Errorf("there is no release of swbctl for linux/%q (only %v)", arch, Arches)
	}
	if version == "" {
		version = "latest"
	}
	if version != "latest" && !IsRelease(version) {
		return nil, fmt.Errorf("%q isn't a release version (like 1.0.0 or 1.0.0-rc.1)", version)
	}
	manifest, sig, m, key, err := f.manifest(ctx, version)
	if err != nil {
		return nil, err
	}
	asset, err := m.Binary(arch)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(f.Cache, m.Version)
	r := &Fetched{Version: m.Version, Arch: arch, Binary: filepath.Join(dir, "linux-"+arch, BinName),
		Manifest: filepath.Join(dir, ManifestName), Signature: filepath.Join(dir, SignatureName),
		UpdateSig: filepath.Join(dir, UpdateSigName), SHA256: asset.SHA256, Size: asset.Size, Key: key.ID}
	r.Levels.API, r.Levels.APIMin, r.Levels.Protocol, r.Levels.SetupSchema = m.API, m.APIMin, m.Protocol, m.SetupSchema
	if err := f.keepManifest(dir, manifest, sig); err != nil {
		return nil, err
	}
	if m.CheckFile(BinaryAsset(arch), r.Binary) == nil {
		r.From = "cache"
		return r, nil
	}
	if err := os.MkdirAll(filepath.Dir(r.Binary), 0o755); err != nil {
		return nil, err
	}
	sweepParts(filepath.Dir(r.Binary), partPattern)
	src, from, size, err := f.binary(ctx, m, arch)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if err := saveChecked(r.Binary, src, asset, size, f.progress()); err != nil {
		return nil, fmt.Errorf("release %s's swbctl for linux/%s: %v", m.Version, arch, err)
	}
	r.From = from
	return r, nil
}

func (f *Fetcher) progress() func(done, total int64) {
	if f.Progress == nil {
		return func(int64, int64) {}
	}
	return f.Progress
}

// BinName is the binary's name in the cache (and installed: ~/.local/bin/swbctl).
const BinName = "swbctl"

// manifest is the verified manifest of version ("latest": the newest), from the cache when it
// holds a valid one, else downloaded (or read from Dir).
func (f *Fetcher) manifest(ctx context.Context, version string) (manifest, sig []byte, m *Manifest, k Key, err error) {
	if version != "latest" && f.Dir == "" { // the cache first: no network for a release already here
		dir := filepath.Join(f.Cache, version)
		mb, err1 := os.ReadFile(filepath.Join(dir, ManifestName))
		sb, err2 := os.ReadFile(filepath.Join(dir, SignatureName))
		if err1 == nil && err2 == nil {
			if m, k, err := Verify(mb, sb); err == nil && m.Version == version {
				return mb, sb, m, k, nil
			}
		}
	}
	if f.Dir != "" {
		manifest, err = os.ReadFile(filepath.Join(f.Dir, ManifestName))
		if err == nil {
			sig, err = os.ReadFile(filepath.Join(f.Dir, SignatureName))
		}
		if err != nil {
			return nil, nil, nil, Key{}, fmt.Errorf("--from %s: %v (it needs the release's manifest.json, manifest.json.sig and swbctl-linux-<arch>)", f.Dir, err)
		}
	} else {
		if f.Source == nil {
			return nil, nil, nil, Key{}, errors.New("no release source")
		}
		body, _, err := f.Source.Open(ctx, version, ManifestName)
		if err != nil {
			return nil, nil, nil, Key{}, err
		}
		if manifest, err = readSmall(body, ManifestName); err != nil {
			return nil, nil, nil, Key{}, err
		}
		if version == "latest" {
			// the signature by the version the manifest names (unverified until it verifies),
			// so a release published in between can't pair one release's manifest with another's
			// signature
			p, err := ParseManifest(manifest)
			if err != nil {
				return nil, nil, nil, Key{}, err
			}
			version = p.Version
		}
		body, _, err = f.Source.Open(ctx, version, SignatureName)
		if err != nil {
			return nil, nil, nil, Key{}, err
		}
		if sig, err = readSmall(body, SignatureName); err != nil {
			return nil, nil, nil, Key{}, err
		}
	}
	m, k, err = Verify(manifest, sig)
	if err != nil {
		return nil, nil, nil, Key{}, err
	}
	if version != "latest" && m.Version != version {
		return nil, nil, nil, Key{}, fmt.Errorf("asked for release %s, and its signed manifest says %s", version, m.Version)
	}
	return manifest, sig, m, k, nil
}

// keepManifest writes a verified manifest, its signature and the swbctl.sig upload into dir.
func (f *Fetcher) keepManifest(dir string, manifest, sig []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("the release cache: %v", err)
	}
	for _, name := range []string{ManifestName, SignatureName, UpdateSigName} {
		sweepParts(dir, "."+name+".*")
	}
	for name, b := range map[string][]byte{ManifestName: manifest, SignatureName: sig, UpdateSigName: MarshalUpdateSig(manifest, sig)} {
		p := filepath.Join(dir, name)
		if old, err := os.ReadFile(p); err == nil && bytes.Equal(old, b) {
			continue
		}
		tmp, err := osutil.WriteTemp(dir, "."+name+".*", bytes.NewReader(b), 0o644)
		if err == nil {
			err = os.Rename(tmp, p)
		}
		if err != nil {
			return fmt.Errorf("the release cache: %v", err)
		}
	}
	return nil
}

// binary opens the release's swbctl for arch: this program when it is that very build, else
// from Dir, else downloaded.
func (f *Fetcher) binary(ctx context.Context, m *Manifest, arch string) (io.ReadCloser, string, int64, error) {
	if f.Self != "" && f.SelfVersion == m.Version && f.SelfArch == arch {
		if m.CheckFile(BinaryAsset(arch), f.Self) == nil {
			if r, err := os.Open(f.Self); err == nil {
				return r, "self", m.Assets[BinaryAsset(arch)].Size, nil
			}
		}
		// (a local build of the same version isn't the release's bytes: download it)
	}
	if f.Dir != "" {
		p := filepath.Join(f.Dir, BinaryAsset(arch))
		r, err := os.Open(p)
		if err != nil {
			return nil, "", 0, fmt.Errorf("--from %s: %v", f.Dir, err)
		}
		return r, "dir", m.Assets[BinaryAsset(arch)].Size, nil
	}
	body, size, err := f.Source.Open(ctx, m.Version, BinaryAsset(arch))
	if err != nil {
		return nil, "", 0, err
	}
	return body, "download", size, nil
}

// saveChecked writes r to path (through a temporary file beside it) only if it is exactly the
// manifest's asset; anything else is deleted.
func saveChecked(path string, r io.Reader, a Asset, size int64, progress func(done, total int64)) error {
	total := a.Size
	if size > 0 && size != a.Size {
		return fmt.Errorf("the download is %d bytes, and the signed manifest says %d", size, a.Size)
	}
	h := sha256.New()
	pr := &progressReader{r: io.LimitReader(r, a.Size+1), total: total, report: progress}
	// not executable, and readable by this user only, until it is known to be the release's
	tmp, err := osutil.WriteTemp(filepath.Dir(path), partPattern, io.TeeReader(pr, h), 0o600)
	if err != nil {
		return err
	}
	pr.flush()
	if pr.done != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		os.Remove(tmp)
		return fmt.Errorf("the file doesn't match the signed manifest (its SHA-256 or size differs): not kept")
	}
	err = os.Chmod(tmp, 0o755)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	osutil.SyncDir(filepath.Dir(path))
	return nil
}

// partPattern names a download in progress (os.CreateTemp).
const partPattern = ".swbctl.*.part"

// sweepParts removes what an interrupted download left in dir: temporary files of pattern
// (os.CreateTemp's, the * a run of digits) older than an hour, so a running one is left alone.
func sweepParts(dir, pattern string) {
	pre, suf, _ := strings.Cut(pattern, "*")
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		n := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(n, pre) || !strings.HasSuffix(n, suf) || len(n) <= len(pre)+len(suf) {
			continue
		}
		if !allDigits(n[len(pre) : len(n)-len(suf)]) {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > time.Hour {
			os.Remove(filepath.Join(dir, n))
		}
	}
}

type progressReader struct {
	r           io.Reader
	done, total int64
	last        time.Time
	report      func(done, total int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if now := time.Now(); now.Sub(p.last) >= 200*time.Millisecond {
		p.last = now
		p.report(p.done, p.total)
	}
	return n, err
}

func (p *progressReader) flush() { p.report(p.done, p.total) }

// CachedBinary is the cache's swbctl of version for linux/arch, if the cache holds it verified:
// its manifest's signature checks out and the binary's hash is the manifest's. For the setup
// (internal/setup), which must not trust a cached file by its name or CPU alone.
func CachedBinary(cache, version, arch string) (string, bool) {
	if !IsRelease(version) || !ValidArch(arch) {
		return "", false
	}
	dir := filepath.Join(cache, version)
	mb, err1 := os.ReadFile(filepath.Join(dir, ManifestName))
	sb, err2 := os.ReadFile(filepath.Join(dir, SignatureName))
	if err1 != nil || err2 != nil {
		return "", false
	}
	m, _, err := Verify(mb, sb)
	if err != nil || m.Version != version {
		return "", false
	}
	p := filepath.Join(dir, "linux-"+arch, BinName)
	if m.CheckFile(BinaryAsset(arch), p) != nil {
		return "", false
	}
	return p, true
}
