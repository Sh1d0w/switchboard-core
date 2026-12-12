package chatdev

import (
	"os"
	"path/filepath"
	"testing"
)

// A device the kernel killed for its memory limit fails with that reason, in GB; other ends
// (no kill, no limit, unreadable) don't claim it.
func TestOOMReason(t *testing.T) {
	cg := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(cg, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if r := oomReason(cg); r != "" {
		t.Fatalf("no files: %q", r)
	}
	write("memory.events", "low 0\nhigh 0\nmax 12\noom 1\noom_kill 0\noom_group_kill 0\n")
	write("memory.max", "8589934592\n")
	if r := oomReason(cg); r != "" {
		t.Fatalf("no kill: %q", r)
	}
	write("memory.events", "low 0\nhigh 0\nmax 40\noom 3\noom_kill 1\noom_group_kill 0\n")
	if r := oomReason(cg); r != "the emulator ran out of the device's 8 GB of memory" {
		t.Fatalf("killed: %q", r)
	}
	write("memory.max", "max\n")
	if r := oomReason(cg); r != "the emulator ran out of the device's memory" {
		t.Fatalf("no limit: %q", r)
	}
	// The unit's limit is unitMemMB: 8 GB, no swap.
	if unitMemMB != 8<<10 {
		t.Fatalf("unitMemMB %d", unitMemMB)
	}
}
