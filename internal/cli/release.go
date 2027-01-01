package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/ui/jsonui"
)

// `swbctl release fetch|verify|sign`: the signed releases (docs/RELEASING.md, internal/release).

func releaseEntry(ctx context.Context, env *Env, args []string) error {
	if len(args) == 0 {
		return usagef("usage: swbctl release fetch [--arch A] [--version V|latest] [--from DIR] [--json] | verify <file> [--all] [--manifest PATH] | verify --update-sig SIG <swbctl> | sign <manifest.json>")
	}
	switch args[0] {
	case "fetch":
		return releaseFetch(ctx, env, args[1:])
	case "verify":
		return releaseVerify(env, args[1:])
	case "sign":
		return releaseSign(env, args[1:])
	}
	return usagef("swbctl release: unknown command %q (fetch, verify or sign)", args[0])
}

// newFetcher is the release fetcher for this computer: GitHub (or SB_RELEASE_TEST_URL's local
// fake), or the files in from; the cache in $XDG_CACHE_HOME/switchboard/releases.
func newFetcher(env *Env, from string) (*release.Fetcher, error) {
	f := &release.Fetcher{Cache: release.DefaultCacheDir(env.Getenv), Dir: from, SelfVersion: core.Build, SelfPlatform: release.Own()}
	if exe, err := os.Executable(); err == nil {
		if p, err := filepath.EvalSymlinks(exe); err == nil {
			exe = p
		}
		f.Self = exe
	}
	if from != "" {
		if fi, err := os.Stat(from); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("--from %s isn't a directory (it should hold the release's manifest.json, manifest.json.sig and swbctl-<os>-<arch>)", from)
		}
		return f, nil
	}
	src, err := release.NewSource(env.Getenv)
	if err != nil {
		return nil, err
	}
	if u := env.Getenv(release.TestURLEnv); u != "" {
		fmt.Fprintf(env.Stderr, "(releases from %s: %s is a test setting)\n", u, release.TestURLEnv)
	}
	f.Source = src
	return f, nil
}

// ownRelease is the version a command defaults to: this swbctl's own, when it is a release.
func ownRelease(flag string) (string, error) {
	if release.IsRelease(core.Build) {
		return core.Build, nil
	}
	return "", usagef("this swbctl is a development build (%s), which has no release: pass %s VERSION or %s latest", core.Build, flag, flag)
}

func releaseFetch(ctx context.Context, env *Env, args []string) (err error) {
	asJSON, args, err := jsonFlags(args)
	if err != nil {
		return err
	}
	ev := &events{}
	if asJSON {
		ev.s = jsonui.NewStream(env.Stdout)
		ev.hello("release fetch")
		defer func() { err = ev.fail(err) }()
	}
	fs := flag.NewFlagSet("release fetch", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	arch := fs.String("arch", runtime.GOARCH, "")
	system := fs.String("os", "linux", "")
	version := fs.String("version", "", "")
	from := fs.String("from", "", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("usage: swbctl release fetch [--os linux|darwin] [--arch amd64|arm64] [--version V|latest] [--from DIR] [--json]")
	}
	p := release.Platform{OS: *system, Arch: *arch}
	if !p.Valid() {
		return usagef("there is a swbctl for %v, not %q", release.Platforms, p)
	}
	if *version == "" {
		if *version, err = ownRelease("--version"); err != nil {
			return err
		}
	}
	f, err := newFetcher(env, *from)
	if err != nil {
		return err
	}
	f.Progress = ev.progress("download")
	r, err := f.Get(ctx, *version, p)
	if err != nil {
		return err
	}
	if asJSON {
		ev.emit("result", "version", r.Version, "os", r.OS, "arch", r.Arch, "binary", r.Binary, "manifest", r.Manifest,
			"signature", r.Signature, "update_sig", r.UpdateSig, "sha256", r.SHA256, "size", r.Size, "key", r.Key,
			"from", r.From, "levels", r.Levels)
		ev.emit("done")
		return nil
	}
	fmt.Fprintf(env.Stdout, "swbctl %s for %s, signed by release key %s (%s)\n", r.Version, p, r.Key, fromWords[r.From])
	fmt.Fprintf(env.Stdout, "binary      %s\nmanifest    %s\nsignature   %s\nupdate sig  %s\n", r.Binary, r.Manifest, r.Signature, r.UpdateSig)
	return nil
}

var fromWords = map[string]string{"cache": "already in the cache", "self": "this very build", "download": "downloaded", "dir": "from --from"}

func releaseVerify(env *Env, args []string) error {
	fs := flag.NewFlagSet("release verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	all := fs.Bool("all", false, "")
	manifestPath := fs.String("manifest", "", "")
	updateSig := fs.String("update-sig", "", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("usage: swbctl release verify <manifest.json | a release file> [--all] [--manifest PATH]\n" +
			"       swbctl release verify --update-sig SWBCTL.SIG <swbctl>")
	}
	file := pos[0]
	if *updateSig != "" {
		// a swbctl against a swbctl.sig (the release's manifest and signature in one file, as a
		// server keeps and serves it): the binary must be that release's for this computer's CPU
		sb, err := os.ReadFile(*updateSig)
		if err != nil {
			return err
		}
		sum, size, err := release.FileSHA256(file)
		if err != nil {
			return err
		}
		m, err := release.CheckSigned(sum, size, release.Own(), sb)
		if err != nil {
			return fmt.Errorf("%s: %v", file, err)
		}
		fmt.Fprintf(env.Stdout, "%s: ok, release %s's %s\n", file, m.Version, release.BinaryAsset(release.Own()))
		return nil
	}
	isManifest := *manifestPath == "" && strings.HasSuffix(file, ".json") // (manifest.json, its signature beside it as <file>.sig)
	if *manifestPath == "" && !isManifest {
		// a release file: its manifest beside it, or one level up (the cache's linux-<arch>/swbctl)
		for _, d := range []string{filepath.Dir(file), filepath.Dir(filepath.Dir(file))} {
			if _, err := os.Stat(filepath.Join(d, release.ManifestName)); err == nil {
				*manifestPath = filepath.Join(d, release.ManifestName)
				break
			}
		}
		if *manifestPath == "" {
			return fmt.Errorf("no manifest.json beside %s: pass --manifest PATH", file)
		}
	}
	mp := file
	if !isManifest {
		mp = *manifestPath
	}
	mb, err := os.ReadFile(mp)
	if err != nil {
		return err
	}
	sb, err := os.ReadFile(mp + ".sig")
	if err != nil {
		return fmt.Errorf("the signature: %v", err)
	}
	m, k, err := release.Verify(mb, sb)
	if err != nil {
		return fmt.Errorf("%s: %v", mp, err)
	}
	fmt.Fprintf(env.Stdout, "%s: release %s (commit %s), signed by release key %s (%s)\n", mp, m.Version, m.Commit, k.ID, k.Status)
	if !isManifest {
		sum, size, err := release.FileSHA256(file)
		if err != nil {
			return err
		}
		for name, a := range m.Assets {
			if a.SHA256 == sum && a.Size == size {
				fmt.Fprintf(env.Stdout, "%s: ok, release %s's %s\n", file, m.Version, name)
				return nil
			}
		}
		return fmt.Errorf("%s isn't any file of release %s (its SHA-256 isn't in the signed manifest)", file, m.Version)
	}
	names := make([]string, 0, len(m.Assets))
	for n := range m.Assets {
		names = append(names, n)
	}
	sort.Strings(names)
	var bad []string
	for _, n := range names {
		p := filepath.Join(filepath.Dir(mp), n)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			if *all {
				bad = append(bad, n+" is missing")
			}
			fmt.Fprintf(env.Stdout, "%s: not here, not checked\n", n)
			continue
		}
		if err := m.CheckFile(n, p); err != nil {
			bad = append(bad, n+" differs from the signed manifest")
			fmt.Fprintf(env.Stdout, "%s: DIFFERS from the signed manifest\n", n)
			continue
		}
		fmt.Fprintf(env.Stdout, "%s: ok\n", n)
	}
	if len(bad) > 0 {
		return fmt.Errorf("release %s doesn't verify: %s", m.Version, strings.Join(bad, "; "))
	}
	return nil
}

// releaseSign is the release job's signing step (release.yml): the key from SB_RELEASE_KEY
// (PEM or raw base64), never from argv or a file; one line on stdout, the signature in base64,
// for manifest.json.sig. Nothing of the key is ever printed.
func releaseSign(env *Env, args []string) error {
	args, err := noFlags("release sign", args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return usagef("usage: swbctl release sign <manifest.json>   (the key in SB_RELEASE_KEY; the release job's step)")
	}
	raw := env.Getenv("SB_RELEASE_KEY")
	_ = os.Unsetenv("SB_RELEASE_KEY") // (nothing this process starts inherits it)
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("SB_RELEASE_KEY is not set: it holds the release's private key (docs/RELEASING.md, \"The signing key\"); " +
			"`swbctl release sign` is the release job's step")
	}
	priv, err := release.ParsePrivateKey([]byte(raw))
	if err != nil {
		return err
	}
	defer clear(priv)
	mb, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	line, k, err := release.Sign(priv, mb)
	if err != nil {
		return err
	}
	fmt.Fprintln(env.Stdout, line)
	m, _ := release.ParseManifest(mb)
	fmt.Fprintf(env.Stderr, "signed %s (release %s) with release key %s (%s)\n", args[0], m.Version, k.ID, k.Status)
	return nil
}
