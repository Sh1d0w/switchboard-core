package machine

import (
	"os"
	"path/filepath"
	"slices"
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

// A machine or control plane set up before the single binary is still recognised: its unit
// (switchboardd.service, or a machine unit running `switchboardd machine`) and its binary
// (~/.local/bin/switchboardd).
func TestUninstallKnowsTheOldNames(t *testing.T) {
	conf := t.TempDir()
	if user, any := serverHere(conf); user || any {
		t.Error("a server with no unit")
	}
	units := filepath.Join(conf, "systemd", "user")
	os.MkdirAll(filepath.Join(units, "default.target.wants"), 0o755)
	os.WriteFile(filepath.Join(units, "default.target.wants", "switchboardd.service"), nil, 0o644)
	if user, any := serverHere(conf); user || !any {
		t.Errorf("enabled elsewhere: %v %v", user, any)
	}
	for _, u := range []string{"switchboardd.service", "switchboard.service"} {
		c := t.TempDir()
		os.MkdirAll(filepath.Join(c, "systemd", "user"), 0o755)
		os.WriteFile(filepath.Join(c, "systemd", "user", u), nil, 0o644)
		if user, any := serverHere(c); !user || !any {
			t.Errorf("%s: %v %v", u, user, any)
		}
	}
	for content, want := range map[string]bool{
		"ExecStart=/home/u/.local/bin/swbctl machine serve\n":                     true,
		"ExecStart=/home/u/.local/bin/switchboardd machine\n":                     true,
		"ExecStart=sg docker -c 'exec /home/u/.local/bin/switchboardd machine'\n": true,
		"ExecStart=/usr/bin/something-else\n":                                     false,
		"ExecStart=/home/u/.local/bin/switchboardd -addr 127.0.0.1:7777\n":        false,
	} {
		if isMachineUnit(content) != want {
			t.Errorf("isMachineUnit(%q) != %v", content, want)
		}
	}
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	for _, name := range []string{"swbctl", "switchboardd"} {
		p := filepath.Join(bin, name)
		os.WriteFile(p, nil, 0o755)
		if got, ok := ownBinary(p, home); !ok || got != p {
			t.Errorf("%s: %s %v", name, got, ok)
		}
	}
	other := filepath.Join(home, "elsewhere")
	os.WriteFile(other, nil, 0o755)
	if _, ok := ownBinary(other, home); ok {
		t.Error("claimed another file")
	}
}

// Run as root (sudo) for an install that ran as another user, the uninstall asks that user's
// manager (root's own --user never reaches it); otherwise this user's own.
func TestUninstallUserCtl(t *testing.T) {
	if got := UserCtl(""); !slices.Equal(got, []string{"--user"}) {
		t.Fatalf("own: %v", got)
	}
	if got := UserCtl("sbm"); !slices.Equal(got, []string{"--machine=sbm@.host", "--user"}) {
		t.Fatalf("another's: %v", got)
	}
	if o, h := InstallOwner(""); o != "" || h != "" {
		t.Fatalf("no data folder: %q %q", o, h)
	}
	if os.Geteuid() != 0 { // (only root acts for another user)
		if o, _ := InstallOwner(t.TempDir()); o != "" {
			t.Fatalf("not root: %q", o)
		}
	}
}
