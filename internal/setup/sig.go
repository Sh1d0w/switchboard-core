package setup

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/hostsvc"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// The signature beside a server's binary. A server that is a signed release serves its
// machines that release's manifest and signature (GET /machine/v1/binary.sig), read from
// swbctl.sig beside its binary (~/.local/bin/swbctl.sig); a machine that isn't a development
// build runs its control plane's binary only when it checks out against them. So wherever the
// setup installs a server's swbctl, it puts the matching swbctl.sig beside it, or says clearly
// that it couldn't and how to put it there.

// SigName is the file beside the server's binary (~/.local/bin/swbctl.sig).
const SigName = release.UpdateSigName

// sigFor is the swbctl.sig for bin, about to be installed as the server's swbctl on a
// linux/arch computer: the release's manifest and signature, checked to vouch for bin's very
// bytes (release.CheckSigned). given is --binary: then only PATH.sig is looked at. Otherwise,
// in order: a signature kept beside bin, beside this computer's ~/.local/bin/swbctl or beside
// this program, the release cache's of this version, a download of it. A development build
// needs none (nil, ""). When none is found for a build that may be a release, warn says so and
// how to fix it.
func (e *Engine) sigFor(ctx context.Context, bin, arch string, given bool, where string) (sig []byte, warn string) {
	version := e.opts.Version
	if given {
		version = stampOf(bin)
	}
	if version != "" && release.IsDevBuild(version) {
		return nil, ""
	}
	sum, size, err := release.FileSHA256(bin)
	if err != nil {
		return nil, sigWarning(version, where, err.Error())
	}
	check := func(b []byte) error {
		_, err := release.CheckSigned(sum, size, release.Linux(arch), b)
		return err
	}
	read := func(p string) ([]byte, error) { return readSmall(p, release.MaxUpdateSig) }
	if given {
		b, err := read(bin + ".sig")
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, sigWarning(version, where, "there is no "+filepath.Base(bin)+".sig beside "+bin)
		case err != nil:
			return nil, sigWarning(version, where, err.Error())
		}
		if err := check(b); err != nil {
			return nil, sigWarning(version, where, bin+".sig doesn't vouch for it: "+err.Error())
		}
		return b, ""
	}
	// kept beside it, beside this program, or beside the one installed here: any that vouches
	// for bin's bytes is the one
	beside := []string{bin + ".sig", hostsvc.BinPath(e.deps.Host.Home()) + ".sig"}
	if self, err := e.deps.Host.Executable(); err == nil {
		beside = append(beside, self+".sig")
	}
	for _, p := range beside {
		if b, err := read(p); err == nil && check(b) == nil {
			return b, ""
		}
	}
	if !release.IsRelease(version) {
		return nil, sigWarning(version, where, "it isn't a release, so there is none to fetch")
	}
	if e.deps.CacheDir != "" {
		if b, err := read(filepath.Join(e.deps.CacheDir, version, SigName)); err == nil && check(b) == nil {
			return b, ""
		}
	}
	if e.deps.Releases == nil {
		return nil, sigWarning(version, where, "it isn't in the release cache")
	}
	b, err := e.deps.Releases.UpdateSig(ctx, version)
	if err == nil {
		if err = check(b); err != nil {
			err = fmt.Errorf("release %s's signature doesn't vouch for this swbctl (%v): it isn't that release's own build", version, err)
		}
	}
	if err != nil {
		return nil, sigWarning(version, where, err.Error())
	}
	return b, ""
}

// sigWarning is what the setup says when a server's swbctl goes in without its signature.
func sigWarning(version, where, why string) string {
	v := version
	if v == "" || !release.IsRelease(v) {
		v = "V"
	}
	build := version
	if build == "" {
		build = "a build of unknown version"
	}
	return fmt.Sprintf("No release signature for the server's swbctl (%s): %s. Machines that aren't development builds won't follow this server "+
		"until its release's swbctl.sig is beside it. If it is a release, run `swbctl release fetch --version %s`, then copy "+
		"~/.cache/switchboard/releases/%s/swbctl.sig to ~/.local/bin/swbctl.sig on %s (no restart needed).", build, why, v, v, where)
}

// stampOf is the version a swbctl program was stamped with, read from the file, never by
// running it: -X …/internal/core.Build=V leaves the string V in a symbol of its own,
// …/internal/core.Build.str (what release.yml checks for too). "dev" for a Go build of this
// file with no stamp and the symbols kept; "" when it can't be told (not a Go program for Linux,
// symbols stripped).
func stampOf(path string) string {
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	f, err := elf.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		return "" // (stripped)
	}
	for _, s := range syms {
		if !strings.HasSuffix(s.Name, "/internal/core.Build.str") || int(s.Section) >= len(f.Sections) || s.Size == 0 || s.Size > 256 {
			continue
		}
		sec := f.Sections[s.Section]
		if s.Value < sec.Addr {
			continue
		}
		b := make([]byte, s.Size)
		if _, err := sec.ReadAt(b, int64(s.Value-sec.Addr)); err != nil {
			return ""
		}
		if i := bytes.IndexByte(b, 0); i >= 0 { // (the symbol is padded)
			b = b[:i]
		}
		return string(b)
	}
	for _, s := range syms {
		if strings.HasSuffix(s.Name, "/internal/core.Build") {
			return "dev" // (the variable, never stamped)
		}
	}
	return ""
}
