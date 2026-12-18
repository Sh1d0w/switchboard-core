package chatvm

import (
	"os"
	"path/filepath"
	"testing"
)

// An engine started after one that went without its shutdown (the machine down, the unit
// killed) isn't refused by its own leftover pidfile: its process ids are its own, so the old
// number is one of its own processes and dockerd took it for itself still running.
func TestClearPidfile(t *testing.T) {
	run := t.TempDir()
	pid, sock := filepath.Join(run, "docker.pid"), filepath.Join(run, "agent.sock")
	for _, f := range []string{pid, sock} {
		if err := os.WriteFile(f, []byte("34"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := clearPidfile(run); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pid); !os.IsNotExist(err) {
		t.Fatalf("the pidfile stayed: %v", err)
	}
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("another file went: %v", err)
	}
	if err := clearPidfile(run); err != nil { // (none: nothing to do)
		t.Fatal(err)
	}
}
