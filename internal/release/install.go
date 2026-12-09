package release

import "os"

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
