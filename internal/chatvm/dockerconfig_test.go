package chatvm_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// The chat's own Docker configuration gets the VM's settings and keeps its logins; one that
// isn't JSON is left alone, with why.
func TestDockerConfigMerge(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	pub := filepath.Join(dir, "pub")
	_ = os.MkdirAll(filepath.Join(pub, "config"), 0o755)
	_ = os.WriteFile(filepath.Join(pub, "config", "config.json"), []byte(chatvm.ClientConfigForTests()), 0o644)
	shim := filepath.Join(dir, "sb-docker-ready")
	_ = os.WriteFile(shim, []byte(chatvm.ReadyShimForTests()), 0o755)
	cfgDir := filepath.Join(dir, "home", ".docker")
	run := func() (string, error) {
		cmd := exec.Command(node, shim, "--config")
		cmd.Env = append(os.Environ(), "SB_DOCKER_PUB="+pub, "DOCKER_CONFIG="+cfgDir)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// none yet: made, private
	if out, err := run(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if fi, err := os.Stat(filepath.Join(cfgDir, "config.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("made: %v %v", fi, err)
	}
	// a login and an old proxy: the login stays, the proxy is the VM's
	_ = os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"auths":{"ghcr.io":{"auth":"dTpw"}},"proxies":{"default":{"httpProxy":"http://x:1"}}}`), 0o600)
	if out, err := run(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	b, _ := os.ReadFile(filepath.Join(cfgDir, "config.json"))
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"dTpw"`) || !strings.Contains(string(b), "198.18.0.1:3128") || strings.Contains(string(b), "http://x:1") || got["cliPluginsExtraDirs"] == nil ||
		!strings.Contains(string(b), "localhost,127.0.0.1,") { // (what the docker shim looks for: wget reads no CIDR)
		t.Fatalf("merged: %s", b)
	}
	// not JSON: refused, left as it was
	_ = os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte("{oops"), 0o600)
	out, err := run()
	if err == nil || !strings.Contains(out, "isn't readable JSON") {
		t.Fatalf("broken file: %v %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(cfgDir, "config.json")); string(b) != "{oops" {
		t.Fatalf("broken file changed: %s", b)
	}
}

// A cause the user can fix comes with the docs and, where a root command fixes it, the command.
func TestCapabilityHelp(t *testing.T) {
	c := chatvm.WithHelpForTests(chatvm.Capability{Tier: chatvm.TierNone, Reason: "qemu isn't installed", Fix: "packages"})
	if !strings.HasPrefix(c.Docs, chatvm.DocsURL+"#") || !strings.Contains(c.Command, "machine setup --kvm") || !strings.HasPrefix(c.Command, "sudo ") {
		t.Fatalf("%+v", c)
	}
	if c := chatvm.WithHelpForTests(chatvm.Capability{Tier: chatvm.TierNone, Reason: "no /dev/kvm"}); c.Docs == "" || c.Command != "" {
		t.Fatalf("no kvm: %+v", c)
	}
	if c := chatvm.WithHelpForTests(chatvm.Capability{Tier: chatvm.TierVM}); c.Docs != "" || c.Command != "" {
		t.Fatalf("vm: %+v", c)
	}
}

// A non-root install whose user's own systemd doesn't answer: tier none, with the reason and
// the setup command (which turns on lingering), not a failure at each start.
func TestCapabilityUserSystemd(t *testing.T) {
	if _, ok := chatvm.UserSystemdCheckForTests(nil); !ok {
		t.Fatal("answering systemd refused")
	}
	c, ok := chatvm.UserSystemdCheckForTests(errors.New("exit status 1"))
	if ok || c.Tier != chatvm.TierNone || c.Fix != "kvm" || !strings.Contains(c.Reason, "own systemd isn't running") || !strings.Contains(c.Reason, "loginctl enable-linger") {
		t.Fatalf("%+v", c)
	}
	if c := chatvm.WithHelpForTests(c); !strings.Contains(c.Command, "machine setup --kvm") {
		t.Fatalf("no command: %+v", c)
	}
}
