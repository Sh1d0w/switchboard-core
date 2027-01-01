package release

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
)

// Putting a new swbctl in place of an installed one (self-update, a server's update, a machine
// following its control plane), and what is kept beside it, all in the binary's directory:
//
//	swbctl            the build installed
//	swbctl.sig        its release's manifest and signature (the swbctl.sig upload), when it is a
//	                  signed release: what a server serves its machines (GET /machine/v1/binary.sig)
//	swbctl.old(.sig)  the last known-good build: the one that ran before the latest update proved
//	                  itself, to go back to by hand
//	swbctl.prev(.sig) while an update of a server is on trial: the build that ran before it
//	swbctl.lock       held (flock) while an update of the file runs: one at a time
//	swbctl.trial      while an update of a server is on trial: {"version": …}. The new server
//	                  clears it once it answers its own /health (PassTrial), and only then does
//	                  .prev become .old, so .old is never a build that didn't come up.
//
// There is no automatic rollback: a new server may have migrated the database, which an older
// build then refuses to open ("made by a newer Switchboard"). Going back is by hand
// (docs/site/how-to/update.md, "Going back").

// Staged is a file written by Stage: a private temporary file, and the SHA-256 and size of what
// was written to it.
type Staged struct {
	Path   string
	SHA256 string
	Size   int64
}

// Stage copies r into a new temporary file in dir (os.CreateTemp: a fresh name, opened
// exclusively, mode 0600, so nothing planted under a predictable name is reused), hashing it on
// the way, and stops past max bytes (ErrTooBig). The caller checks Staged's hash, then Places or
// Removes it.
func Stage(dir, pattern string, r io.Reader, max int64) (*Staged, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, max+1))
	if err == nil && n > max {
		err = ErrTooBig
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return nil, err
	}
	return &Staged{Path: f.Name(), SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

// ErrTooBig: more than Stage's max.
var ErrTooBig = errors.New("the file is larger than a release's swbctl can be")

// MaxBinary bounds a swbctl being staged.
const MaxBinary = 512 << 20

// Remove deletes the staged file.
func (s *Staged) Remove() { os.Remove(s.Path) }

// Executable makes the staged file runnable by its owner (to probe it before it is placed).
func (s *Staged) Executable() error { return os.Chmod(s.Path, 0o700) }

// Place renames the staged file over dst, mode 0755 set explicitly (whatever the umask), and
// syncs the directory. It must be in dst's directory.
func (s *Staged) Place(dst string) error {
	if err := os.Chmod(s.Path, 0o755); err != nil {
		return err
	}
	if err := os.Rename(s.Path, dst); err != nil {
		return err
	}
	osutil.SyncDir(filepath.Dir(dst))
	return nil
}

// stageChecked copies the file at src beside dst (Stage) and checks the copy is sum and size:
// what is placed is the bytes that were checked, not a file opened again later. sum "" checks
// nothing (a development build's upload).
func stageChecked(src, dst, sum string, size int64) (*Staged, error) {
	in, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	s, err := Stage(filepath.Dir(dst), "."+filepath.Base(dst)+".*.new", in, MaxBinary)
	if err != nil {
		return nil, err
	}
	if sum != "" && (s.SHA256 != sum || s.Size != size) {
		s.Remove()
		return nil, fmt.Errorf("%s changed while it was being installed (its SHA-256 or size is no longer the checked one): not installed", src)
	}
	return s, nil
}

// Replace puts a new build in place of Exe.
type Replace struct {
	Exe string
	// Running is the file of the build running now, which is known good (a server: the
	// program it runs, /proc/self/exe; "" is Exe itself), and RunningSig its swbctl.sig (nil:
	// none).
	Running    string
	RunningSig []byte
	// Trial is the new build's version when it must prove itself first (a server): the build
	// running now is kept as .prev, and becomes .old only once the new one passed (PassTrial).
	// "" keeps it as .old at once (swbctl used as a CLI).
	Trial string
	// Probe runs the new build before it is placed (its `version`); nil: none.
	Probe func(path string) error
}

// Do installs the file src, whose checked SHA-256 and size are sum and size ("" for an
// unchecked development upload), with its swbctl.sig sig (nil: none). Every file is written
// beside its target and renamed into place, never half-written.
//
// Failing before the binary is placed, it puts back what it changed (review R1): the trial
// marker, .prev and swbctl.sig are as before, so the running server takes the next update. Once
// the binary is placed the update is real: on trial, the marker stays for the new server, which
// passes it once it answers its /health (it must be started: a server restarts itself into it;
// `swbctl self-update --restart` restarts it).
func (r Replace) Do(src, sum string, size int64, sig []byte) (err error) {
	// one update of exe at a time (a CLI's self-update and a server's update of the same file)
	unlock, err := lockUpdate(r.Exe)
	if err != nil {
		return err
	}
	defer unlock()
	running := r.Running
	if running == "" {
		running = r.Exe
	}
	// An update on trial whose server hasn't answered its /health yet: refused until it has
	// (review residual 1). Its .prev is the last proven build and its swbctl.sig the only copy
	// of its signature, which another update would overwrite before anything proved it.
	if r.Trial != "" {
		if b, err := os.ReadFile(r.Exe + ".trial"); err == nil {
			var t trial
			_ = json.Unmarshal(b, &t)
			return fmt.Errorf("%w (%s, %s): try again once it answers; if it never does, go back by hand "+
				"(docs: Update the server and app, \"Going back\")", ErrTrialOpen, t.Version, r.Exe+".trial")
		}
	}
	sweepUndo(r.Exe, time.Minute) // backups a crash of an earlier run left (below: restore)
	s, err := stageChecked(src, r.Exe, sum, size)
	if err != nil {
		return err
	}
	defer s.Remove() // (gone once placed)
	if r.Probe != nil {
		if err := s.Executable(); err != nil {
			return err
		}
		if err := r.Probe(s.Path); err != nil {
			return err
		}
	}
	// the known-good build: kept as .prev while on trial, else as .old
	keep := r.Exe + ".old"
	if r.Trial != "" {
		keep = r.Exe + ".prev"
	}
	// what to put back if this fails before the binary is placed
	var undo, done []func()
	placed := false
	defer func() {
		if errors.Is(err, errCrash) { // (a test's crash: nothing runs after it)
			return
		}
		if err != nil && !placed {
			for i := len(undo) - 1; i >= 0; i-- {
				undo[i]()
			}
			osutil.SyncDir(filepath.Dir(r.Exe))
			return
		}
		for _, f := range done {
			f()
		}
	}()
	// restore: p as it is now comes back on undo (a hard link to it, which a later rename over p
	// leaves alone), or goes if it doesn't exist now
	restore := func(p string) error {
		if _, serr := os.Lstat(p); errors.Is(serr, os.ErrNotExist) {
			undo = append(undo, func() { _ = os.Remove(p) })
			return nil
		}
		b := fmt.Sprintf("%s.%d.undo", p, time.Now().UnixNano())
		if err := linkFile(p, b); err != nil {
			// no hard link here (protected_hardlinks on a file another user owns, vfat, some
			// FUSE file systems): a copy does the same, as long as nothing writes p in place
			if err := copyFile(p, b); err != nil {
				return fmt.Errorf("keeping a copy of %s to put back on failure: %v", filepath.Base(p), err)
			}
		}
		undo = append(undo, func() {
			// (rename between two links of one file does nothing: p unchanged, the link goes)
			if bi, err := os.Stat(b); err == nil {
				if pi, err := os.Stat(p); err == nil && os.SameFile(bi, pi) {
					_ = os.Remove(b)
					return
				}
			}
			_ = os.Rename(b, p)
		})
		done = append(done, func() { _ = os.Remove(b) })
		return nil
	}
	// the trial marker first: a crash from here on leaves a marker the next start (PassTrial)
	// ends, undoing what was done if the new binary wasn't placed
	if r.Trial != "" {
		undo = append(undo, func() { _ = os.Remove(r.Exe + ".trial") })
		b, _ := json.Marshal(trial{Version: r.Trial})
		if err := osutil.WriteFile(r.Exe+".trial", strings.NewReader(string(b)+"\n"), 0o644); err != nil {
			return err
		}
	}
	if err := crashPoint("trial written"); err != nil {
		return err
	}
	if err := crashPoint("trial noted"); err != nil {
		return err
	}
	if _, err := os.Stat(running); err == nil {
		if err := restore(keep); err != nil {
			return err
		}
		if err := restore(keep + ".sig"); err != nil {
			return err
		}
		if err := crashPoint("keeping"); err != nil {
			return err
		}
		k, err := stageChecked(running, keep, "", 0)
		if err != nil {
			return fmt.Errorf("keeping the current %s: %v", filepath.Base(r.Exe), err)
		}
		// its signature first, then the binary (review S1): a crash between them leaves a
		// signature without its .prev, which PassTrial drops; never a .prev without the
		// signature it had, which would make the undo take the running build's away
		if err := writeSig(keep, r.RunningSig); err != nil {
			k.Remove()
			return err
		}
		if err := crashPoint("prev sig written"); err != nil {
			k.Remove()
			return err
		}
		if err := k.Place(keep); err != nil {
			k.Remove()
			return fmt.Errorf("keeping the current %s: %v", filepath.Base(r.Exe), err)
		}
	}
	if err := crashPoint("kept"); err != nil {
		return err
	}
	// The new signature beside its target under a temporary name, then renamed into place
	// around the binary (review N4):
	//   - on trial (a server): the signature, then the binary. A crash before the binary's rename
	//     leaves the build that runs now, whose signature is in .prev.sig (what a server serves
	//     its machines is found by the running file's hash: SigFor), and a marker of another
	//     version, which PassTrial undoes; after it, the new build with its signature and trial.
	//   - otherwise (swbctl as a CLI): the old signature removed, the binary, then the new
	//     signature. A crash at any point leaves no signature beside a binary it isn't for (the
	//     old one is in .old.sig).
	var sigTmp string
	if sig != nil {
		t, err := osutil.WriteTemp(filepath.Dir(r.Exe), "."+filepath.Base(r.Exe)+".sig.*.new", strings.NewReader(string(sig)), 0o644)
		if err != nil {
			return err
		}
		sigTmp = t
		defer os.Remove(sigTmp) // (gone once renamed)
	}
	if err := crashPoint("sig staged"); err != nil {
		return err
	}
	if err := restore(r.Exe + ".sig"); err != nil {
		return err
	}
	placeSig := func() error {
		if sigTmp != "" {
			return os.Rename(sigTmp, r.Exe+".sig")
		}
		return writeSig(r.Exe, nil)
	}
	if r.Trial != "" {
		if err := placeSig(); err != nil {
			return err
		}
		if err := crashPoint("sig placed"); err != nil {
			return err
		}
	} else {
		if err := writeSig(r.Exe, nil); err != nil {
			return err
		}
		if err := crashPoint("sig removed"); err != nil {
			return err
		}
	}
	if err := crashPoint("placing"); err != nil {
		return err
	}
	if err := s.Place(r.Exe); err != nil {
		return fmt.Errorf("installing %s: %v", filepath.Base(r.Exe), err)
	}
	placed = true
	if r.Trial == "" {
		if err := crashPoint("binary placed"); err != nil {
			return err
		}
		if err := placeSig(); err != nil {
			return err
		}
		osutil.SyncDir(filepath.Dir(r.Exe))
	}
	return nil
}

// linkFile makes a hard link (tests make it fail).
var linkFile = os.Link

// copyFile copies src to a new file dst (created exclusively), with src's mode.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// sweepUndo removes the backups (restore) a crashed run of Do left beside exe: exactly
// <exe>{,.sig,.prev,.prev.sig,.old,.old.sig}.<digits>.undo, older than age (a younger one may be
// a running Do's). Names are compared as they are, never as patterns.
func sweepUndo(exe string, age time.Duration) {
	dir, base := filepath.Dir(exe), filepath.Base(exe)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		n := e.Name()
		rest, ok := strings.CutSuffix(n, ".undo")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		i := strings.LastIndexByte(rest, '.')
		if i < 0 || !allDigits(rest[i+1:]) {
			continue
		}
		switch rest[:i] {
		case base, base + ".sig", base + ".prev", base + ".prev.sig", base + ".old", base + ".old.sig":
		default:
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > age {
			os.Remove(filepath.Join(dir, n))
		}
	}
}

// lockUpdate takes <exe>.lock (flock, exclusive, not waiting): one Do per file at a time. The
// lock file stays; the lock goes with the process.
func lockUpdate(exe string) (func(), error) {
	f, err := os.OpenFile(exe+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("locking %s for the update: %v", filepath.Base(exe), err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrUpdateRunning
		}
		return nil, fmt.Errorf("locking %s for the update: %v", filepath.Base(exe), err)
	}
	return func() { f.Close() }, nil
}

// ErrUpdateRunning: another update of the same file is running (a self-update and a server's).
var ErrUpdateRunning = errors.New("another update of this swbctl is running: try again when it has finished")

// ErrTrialOpen: an update was asked for while the last one is still on trial.
var ErrTrialOpen = errors.New("the last update hasn't proven itself yet: the server hasn't answered its own /health since it was installed")

// crashPoint lets a test stop Replace or PassTrial between two steps, as a crash would
// (crashAt: nothing is put back), or fail there as an error would (failAt: Do puts back what it
// changed). Both nil in a build: no effect.
var crashAt, failAt func(point string) bool

var (
	errCrash = errors.New("crashed (test)")
	errFail  = errors.New("failed (test)")
)

func crashPoint(point string) error {
	if crashAt != nil && crashAt(point) {
		return errCrash
	}
	if failAt != nil && failAt(point) {
		return errFail
	}
	return nil
}

type trial struct {
	Version string `json:"version"`
}

// writeSig puts sig beside bin as bin.sig, or removes a stale one (nil).
func writeSig(bin string, sig []byte) error {
	if sig == nil {
		if err := os.Remove(bin + ".sig"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return osutil.WriteFile(bin+".sig", strings.NewReader(string(sig)), 0o644)
}

// PassTrial is called by a server once it answers its own /health: if exe's update to build was
// on trial, the build kept before it (.prev) becomes the known-good .old, with its signature, and
// the trial ends. A trial of another version means the update never took (it stopped before the
// binary was placed) or the build was put back by hand: the trial just ends, and when the build
// kept as .prev is the one running, the state before the update is restored. It says whether a
// trial of build passed.
//
// Each step can be repeated after a crash (review N2): the next start finishes it.
func PassTrial(exe, build string) (bool, error) {
	b, err := os.ReadFile(exe + ".trial")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var t trial
	_ = json.Unmarshal(b, &t)
	passed := t.Version == build
	if passed {
		if err := promotePrev(exe); err != nil {
			return false, err
		}
	} else if err := undoUnplaced(exe); err != nil {
		return false, err
	}
	if err := crashPoint("before trial removed"); err != nil {
		return false, err
	}
	if err := os.Remove(exe + ".trial"); err != nil {
		return false, err
	}
	osutil.SyncDir(filepath.Dir(exe))
	return passed, nil
}

// promotePrev makes .prev (and .prev.sig) the .old pair. The binary moves first; a crash after
// it leaves .prev.sig, which the next run adopts (there is no .prev any more). A .prev without a
// signature first clears .old.sig, so .old never carries another build's signature.
func promotePrev(exe string) error {
	_, prevErr := os.Stat(exe + ".prev")
	_, sigErr := os.Stat(exe + ".prev.sig")
	if prevErr == nil {
		if errors.Is(sigErr, os.ErrNotExist) {
			if err := os.Remove(exe + ".old.sig"); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := os.Rename(exe+".prev", exe+".old"); err != nil {
			return err
		}
		if err := crashPoint("prev renamed"); err != nil {
			return err
		}
	}
	if sigErr == nil { // with its binary just renamed, or orphaned by a crash after that
		if err := os.Rename(exe+".prev.sig", exe+".old.sig"); err != nil {
			return err
		}
	}
	return nil
}

// undoUnplaced: an update stopped before its binary was placed leaves .prev identical to exe,
// its signature in .prev.sig and the new one in exe.sig. Put the pair back as it was.
func undoUnplaced(exe string) error {
	ps, pn, err := FileSHA256(exe + ".prev")
	if err != nil {
		// no .prev: nothing to undo, but a .prev.sig written just before a crash (review S1)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Remove(exe + ".prev.sig"); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	es, en, err := FileSHA256(exe)
	if err != nil || ps != es || pn != en {
		return nil // the update was placed (or another build put there): keep .prev as it is
	}
	if _, err := os.Stat(exe + ".prev.sig"); err == nil {
		if err := os.Rename(exe+".prev.sig", exe+".sig"); err != nil {
			return err
		}
	} else if err := os.Remove(exe + ".sig"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Remove(exe + ".prev")
}

// SigFor is the swbctl.sig of the build in the file bin (a server's /proc/self/exe), found
// beside exe: swbctl.sig, swbctl.prev.sig or swbctl.old.sig, whichever is a signed release
// manifest (Verify, with this build's keys) listing bin's exact SHA-256 and size for p. nil
// when none is: then bin isn't a signed release here, or its signature wasn't kept.
func SigFor(bin, exe string, p Platform) []byte {
	sum, size, err := FileSHA256(bin)
	if err != nil {
		return nil
	}
	return SigMatching(sum, size, exe, p)
}

// SigFiles are the signatures kept beside exe, in the order SigMatching reads them.
func SigFiles(exe string) []string {
	return []string{exe + ".sig", exe + ".prev.sig", exe + ".old.sig"}
}

// SigMatching is SigFor for a build whose SHA-256 and size are known.
func SigMatching(sum string, size int64, exe string, p Platform) []byte {
	for _, c := range SigFiles(exe) {
		b, err := os.ReadFile(c)
		if err != nil || len(b) > MaxUpdateSig {
			continue
		}
		if _, err := CheckSigned(sum, size, p, b); err == nil {
			return b
		}
	}
	return nil
}

// RunningBinary is the path of the program this process runs: /proc/self/exe on Linux (the
// running file itself, even after the file at its path was replaced), else os.Executable().
func RunningBinary() string {
	if _, err := os.Stat("/proc/self/exe"); err == nil {
		return "/proc/self/exe"
	}
	exe, _ := os.Executable()
	return exe
}
