package chatdev

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A killed emulator's locks go before the next run's emulator starts (with process ids of the
// unit's own, the new emulator has the killed one's pid and takes the lock for another
// emulator's); the AVD's own files stay, and a link named like a lock is removed, not followed.
func TestClearAVDLocks(t *testing.T) {
	dir := t.TempDir()
	out := t.TempDir()
	for _, f := range []string{"hardware-qemu.ini.lock", "multiinstance.lock", "config.ini", "userdata-qemu.img"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("8"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "cache.img.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out, filepath.Join(dir, "sdcard.img.lock")); err != nil {
		t.Fatal(err)
	}
	clearAVDLocks(dir)
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"config.ini", "userdata-qemu.img"}) {
		t.Errorf("left: %v", names)
	}
	if _, err := os.Stat(filepath.Join(out, "keep")); err != nil {
		t.Errorf("the link was followed: %v", err)
	}
	clearAVDLocks(filepath.Join(dir, "missing")) // (no AVD yet: nothing to do)
}
