// Package osutil holds the small file-system and shell helpers several packages need, so each
// has one implementation: atomic file writes, the XDG base directories and shell quoting.
package osutil

import (
	"io"
	"os"
	"path/filepath"
)

// WriteFile writes r to path, never half-written: a fresh temporary file beside it
// (os.CreateTemp, never a predictable name), its mode set explicitly, synced, then renamed over
// path, and the directory synced so the rename survives a crash. A reader sees the old file or
// the new one, and two writers never share a temporary file.
func WriteFile(path string, r io.Reader, mode os.FileMode) error {
	tmp, err := WriteTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.new", r, mode)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	SyncDir(filepath.Dir(path))
	return nil
}

// WriteTemp writes r to a new file in dir (named by pattern, as os.CreateTemp) with mode,
// synced, and returns its name for the caller to rename into place. On an error nothing is left
// behind.
func WriteTemp(dir, pattern string, r io.Reader, mode os.FileMode) (string, error) {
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

// SyncDir syncs a directory, so a rename in it is on disk (best effort).
func SyncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}
