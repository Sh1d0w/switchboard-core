package release

import (
	"bytes"
	"os"
)

// Install puts the program at src in place of dst (swbctl used as a CLI: self-update, install-self,
// a setup), never half-written: copied beside dst while hashed, checked to be sum and size (the
// release's, as verified), run with probe (nil: not), then renamed over dst, with sig (its
// swbctl.sig, nil: none) beside it. The build there before is kept as dst.old (with its
// swbctl.sig), to go back by hand. A running dst keeps running the old file until it restarts.
//
// When dst is that very build already (a setup run again), only sig is put beside it (nil: a
// stale one removed): installing it again would push the build before out of dst.old, the one
// to go back to.
func Install(src, dst, sum string, size int64, sig []byte, probe func(string) error) error {
	if same(dst, sum, size) {
		unlock, err := lockUpdate(dst)
		if err != nil {
			return err
		}
		if same(dst, sum, size) { // (still: another update may have run meanwhile)
			defer unlock()
			if old := readSig(dst); sig != nil && bytes.Equal(old, sig) {
				return nil
			}
			return writeSig(dst, sig)
		}
		unlock()
	}
	return Replace{Exe: dst, RunningSig: readSig(dst), Probe: probe}.Do(src, sum, size, sig)
}

// same: the file at p is the build of SHA-256 sum and size.
func same(p, sum string, size int64) bool {
	s, n, err := FileSHA256(p)
	return err == nil && s == sum && n == size
}

// readSig is the swbctl.sig kept beside bin, or nil.
func readSig(bin string) []byte {
	b, err := os.ReadFile(bin + ".sig")
	if err != nil || len(b) > MaxUpdateSig {
		return nil
	}
	return b
}
