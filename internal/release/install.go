package release

import (
	"io"
	"os"
	"path/filepath"
)

// Install puts the program at src in place of dst (swbctl used as a CLI: self-update), never
// half-written: copied beside dst while hashed, checked to be sum and size (the release's, as
// verified), run with probe (nil: not), then renamed over dst, with sig (its swbctl.sig, nil:
// none) beside it. The build there before is kept as dst.old (with its swbctl.sig), to go back by
// hand. A running dst keeps running the old file until it restarts.
func Install(src, dst, sum string, size int64, sig []byte, probe func(string) error) error {
	return Replace{Exe: dst, RunningSig: readSig(dst), Probe: probe}.Do(src, sum, size, sig)
}

// readSig is the swbctl.sig kept beside bin, or nil.
func readSig(bin string) []byte {
	b, err := os.ReadFile(bin + ".sig")
	if err != nil || len(b) > MaxUpdateSig {
		return nil
	}
	return b
}

// writeFile writes r to path through a fresh temporary file beside it (os.CreateTemp, never a
// predictable name), mode set explicitly, synced, then renamed over path.
func writeFile(path string, r io.Reader, mode os.FileMode) error {
	tmp, err := writeTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.new", r, mode)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// writeTemp writes r to a new file in dir and returns its name (the caller renames it into
// place): two processes filling the same cache never share a temporary file.
func writeTemp(dir, pattern string, r io.Reader, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}
