package core

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"sort"
	"testing"

	"github.com/Sh1d0w/switchboard-core/images"
	"github.com/Sh1d0w/switchboard-core/runner"
)

// Version and RunnerVersion, made in one read of the files, are what hashing each set
// alone gives (the way they were made before): machines and containers compare them.
func TestAssetsVersionsUnchanged(t *testing.T) {
	old := func(protocol bool, files ...fs.FS) string {
		h := sha256.New()
		if protocol {
			h.Write([]byte{ProtocolVersion})
		}
		for _, f := range files {
			var names []string
			_ = fs.WalkDir(f, ".", func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					names = append(names, p)
				}
				return nil
			})
			sort.Strings(names)
			for _, n := range names {
				b, _ := fs.ReadFile(f, n)
				h.Write([]byte(n + "\x00"))
				h.Write(b)
			}
		}
		return hex.EncodeToString(h.Sum(nil))[:12]
	}
	if want := old(true, runner.Files, images.Files); Version != want {
		t.Errorf("Version %s, want %s", Version, want)
	}
	if want := old(false, runner.Files); RunnerVersion != want {
		t.Errorf("RunnerVersion %s, want %s", RunnerVersion, want)
	}
}
