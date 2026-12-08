package machine

import (
	"os"
	"path/filepath"
	"testing"
)

// Uninstall removes a data directory whole only when it is a machine agent's, and never the
// home directory, a top-level one or a relative path.
func TestUninstallRemovesOnlyAgentDirectories(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, ".local", "share", "switchboard-machine")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if agentDataDir(data, home) {
		t.Error("a directory without the agent's identity")
	}
	if err := os.WriteFile(filepath.Join(data, "machine-id"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if agentDataDir(data, home) {
		t.Error("a control plane's data directory (a machine-id, no registry port)")
	}
	if err := os.WriteFile(filepath.Join(data, "registry-port"), []byte("40000"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !agentDataDir(data, home) {
		t.Error("the agent's data directory")
	}
	for _, d := range []string{"", "/", "/home", home, filepath.Dir(home), "rel/switchboard-machine"} {
		if agentDataDir(d, home) {
			t.Errorf("%q would be removed", d)
		}
	}
	for d, want := range map[string]bool{"/run/user/1000/sbm": true, "/tmp/sbm-1000": true, "/run/user/1000": false, "/tmp": false, "sbm": false, home: false} {
		if got := agentRunDir(d, home); got != want {
			t.Errorf("run dir %q: %v", d, got)
		}
	}
}
