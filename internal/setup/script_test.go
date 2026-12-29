package setup_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// The embedded setup-host.sh itself, run by the fake ssh in a sandboxed "remote" home with fake
// sudo, systemctl, pacman, curl…: the section-4 changes, checked on what the script writes.

func stepTexts(ev []ui.Event) map[string]string {
	out := map[string]string{}
	for _, e := range ev {
		if e.Type == ui.EventStep && e.Step.State != ui.StateRun {
			out[e.Step.ID] = e.Step.State + " " + e.Step.Text
		}
	}
	return out
}

// A server on Arch without Docker, this computer only: sudo is asked for (exit 10), Docker
// comes from pacman (get.docker.com has no Arch branch), swbctl alone is installed, and the
// unit is switchboard.service running `swbctl serve`.
func TestScriptServerOnArch(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "password", "pw")
	h.reply = func(p ui.Prompt) ui.Answer {
		if p.ID == "sudo" {
			return ui.Answer{ID: "sudo", Secret: []byte("pw")}
		}
		return ui.Answer{ID: p.ID, None: true}
	}
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if n := strings.Count(h.sb.Log("ssh"), setup.RunCommand([]string{"server", "local"})); n != 2 {
		t.Fatalf("the script ran %d times, want 2 (exit 10, then with the password)", n)
	}
	if h.sb.Read("fake/sudo-accepted.log") == "" {
		t.Fatalf("sudo never got the password on its stdin")
	}
	steps := stepTexts(ev)
	if steps["docker"] != "ok Installed Docker 29.1.0; live-restore on" || !strings.Contains(h.sb.Log("pacman"), "-S --noconfirm --needed docker docker-buildx docker-compose") {
		t.Fatalf("docker: %q\n%s", steps["docker"], h.sb.Logs())
	}
	if h.sb.Read("fake/get-docker.log") != "" || strings.Contains(h.sb.Log("curl"), "get.docker.com") {
		t.Fatalf("get.docker.com used on Arch")
	}
	if steps["install"] != "ok Running 0.2.0" {
		t.Fatalf("install: %q", steps["install"])
	}
	bin := h.sb.Read("remote/.local/bin/swbctl")
	if bin != fakeSwbctl {
		t.Fatalf("~/.local/bin/swbctl: %q", bin)
	}
	for _, gone := range []string{"remote/.local/bin/switchboardd", "remote/.local/bin/sbctl", "remote/.config/systemd/user/switchboardd.service"} {
		if _, err := os.Stat(filepath.Join(h.sb.Dir, gone)); err == nil {
			t.Fatalf("%s exists", gone)
		}
	}
	unit := h.sb.Read("remote/.config/systemd/user/switchboard.service")
	if !strings.Contains(unit, "ExecStart=%h/.local/bin/swbctl serve -addr 127.0.0.1:7777 -network local\n") {
		t.Fatalf("unit:\n%s", unit)
	}
	sys := h.sb.Log("systemctl")
	if !strings.Contains(sys, "--user enable switchboard\n") || !strings.Contains(sys, "--user restart switchboard\n") {
		t.Fatalf("systemctl:\n%s", sys)
	}
	for _, l := range strings.Split(sys, "\n") { // (only asked about: is it there?)
		if strings.Contains(l, "switchboardd") && !strings.Contains(l, "is-active") && !strings.Contains(l, "is-enabled") {
			t.Fatalf("systemctl touched the old unit: %s", l)
		}
	}
	// the copied files went away on success
	if _, err := os.Stat(filepath.Join(h.sb.Remote, ".cache/switchboard-setup")); err == nil {
		t.Fatalf("the setup's files were left behind")
	}
}

// Elsewhere (apt, no pacman): Docker's own installer; a newer swbctl already there is kept
// (`swbctl version --compare`).
func TestScriptServerOnDebianKeepsANewerInstall(t *testing.T) {
	h := newHarness(t)
	h.sb.Remove("pacman")
	h.sb.WriteBin(t, "apt-get", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SB_FAKE/apt.log\"\n")
	h.sb.Switch(t, "nopasswd", "")
	os.MkdirAll(filepath.Join(h.sb.Remote, ".local/bin"), 0o755)
	newer := "#!/bin/sh\necho 9.1.0\n"
	os.WriteFile(filepath.Join(h.sb.Remote, ".local/bin/swbctl"), []byte(newer), 0o755)
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	steps := stepTexts(ev)
	if steps["docker"] != "ok Installed Docker 29.1.0; live-restore on" || h.sb.Read("fake/get-docker.log") == "" {
		t.Fatalf("docker: %q\n%s", steps["docker"], h.sb.Logs())
	}
	if steps["install"] != "ok Running 9.1.0 (newer than this swbctl's 0.2.0, so kept)" {
		t.Fatalf("install: %q", steps["install"])
	}
	if h.sb.Read("remote/.local/bin/swbctl") != newer {
		t.Fatalf("the newer install was replaced")
	}
}

// A server set up before the single binary (switchboardd.service, only enabled): the os step
// stops with what to run, before anything is installed (not even Docker), and leaves the old
// unit alone.
func TestScriptServerRefusesBesideSwitchboardd(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.Switch(t, "unit-switchboardd", "")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	last := ev[len(ev)-1]
	if ui.Code(err) != ui.ExitFailed || last.Type != ui.EventError || last.Err.Step != "os" || !strings.Contains(last.Err.Message, setup.OldServerMessage) {
		t.Fatalf("%v %+v\n%s", err, last.Err, h.sb.Logs())
	}
	if _, err := os.Stat(filepath.Join(h.sb.Remote, ".local/bin/swbctl")); err == nil {
		t.Fatal("swbctl was installed beside the old server")
	}
	if h.sb.Log("pacman") != "" || h.sb.Read("fake/get-docker.log") != "" {
		t.Fatalf("installed things before refusing:\n%s", h.sb.Logs())
	}
	for _, l := range strings.Split(h.sb.Log("systemctl"), "\n") {
		if strings.Contains(l, "switchboardd") && !strings.Contains(l, "is-active") && !strings.Contains(l, "is-enabled") {
			t.Fatalf("systemctl touched the old unit: %s", l)
		}
	}
}

// A machine: the server's installer (internal/api/assets/install-machine.sh, served by the
// fake curl) installs swbctl and switchboard-machine.service running `swbctl machine serve`;
// the token reaches curl only on its stdin.
func TestScriptMachine(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	inst, err := os.ReadFile("../api/assets/install-machine.sh")
	if err != nil {
		t.Fatal(err)
	}
	h.sb.Switch(t, "serve/install-machine.sh", string(inst))
	h.sb.Switch(t, "serve/swbctl", "#!/bin/sh\necho 0.2.0\n")
	tok := "sbm_" + strings.Repeat("7", 32)
	ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Network: "none", ServerURL: "https://box.tail1234.ts.net"}, &setup.Secrets{Token: []byte(tok)})
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if s := stepTexts(ev)["agent"]; s != "ok Connected to https://box.tail1234.ts.net" {
		t.Fatalf("agent step: %q\n%s", s, h.sb.Logs())
	}
	unit := h.sb.Read("remote/.config/systemd/user/switchboard-machine.service")
	if !strings.Contains(unit, "ExecStart="+h.sb.Remote+"/.local/bin/swbctl machine serve\n") {
		t.Fatalf("machine unit:\n%s", unit)
	}
	if h.sb.Read("remote/.local/bin/swbctl") == "" {
		t.Fatalf("swbctl wasn't installed")
	}
	if strings.Contains(h.sb.Logs(), tok) {
		t.Fatalf("the token reached a command line:\n%s", h.sb.Logs())
	}
	if got := h.sb.Read("fake/curl-config"); got != `header = "Authorization: Bearer `+tok+`"`+"\n" {
		t.Fatalf("curl's stdin config: %q", got)
	}
	if env := h.sb.Read("remote/.config/switchboard-machine/env"); !strings.Contains(env, "SB_TOKEN="+tok) {
		t.Fatalf("env file: %q", env)
	}
}

// An arm64 pool machine is refused before anything is installed.
func TestScriptMachineRefusesArm64(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.Switch(t, "arch", "aarch64\n")
	h.sb.Switch(t, "arch-name", "aarch64\n")
	ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Network: "none", ServerURL: "https://box.tail1234.ts.net"}, &setup.Secrets{Token: []byte("sbm_x")})
	last := ev[len(ev)-1]
	if code(err) != ui.ExitFailed || last.Err.Step != "os" || !strings.Contains(last.Err.Message, "x86-64 for now (this is aarch64)") {
		t.Fatalf("exit %d %+v", code(err), last.Err)
	}
	if h.sb.Log("sudo")+h.sb.Log("curl")+h.sb.Log("pacman") != "" {
		t.Fatalf("it went on:\n%s", h.sb.Logs())
	}
}

// A mesh (WireGuard wg0 with the peers' network): the copied swbctl's `network check` decides
// where it may listen (setup-host.sh runs "$HERE/swbctl" network check, so the server and the
// script agree on the addresses), and the unit runs
// `swbctl serve` with the same flags.
func TestScriptServerMesh(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	withCheck := strings.Replace(fakeSwbctl, `  *) exit 1 ;;`, `  "network check") shift 2; printf '%s\n' "$*" >> "$SB_FAKE/network-check.log"; echo url=http://10.8.0.1:7777; echo sources=10.8.0.0/24 ;;
  *) exit 1 ;;`, 1)
	if err := os.WriteFile(filepath.Join(h.sb.Dir, "swbctl-self"), []byte(withCheck), 0o755); err != nil {
		t.Fatal(err)
	}
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "mesh", Iface: "wg0", CIDR: "10.8.0.0/24"}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if got := strings.TrimSpace(h.sb.Read("fake/network-check.log")); got != "-listen-iface wg0 -allow-cidr 10.8.0.0/24" {
		t.Fatalf("network check %q", got)
	}
	if s := stepTexts(ev)["tailscale"]; s != "ok wg0 (wireguard): open to every device in 10.8.0.0/24. These must all be your own devices." {
		t.Fatalf("mesh step %q", s)
	}
	unit := h.sb.Read("remote/.config/systemd/user/switchboard.service")
	if !strings.Contains(unit, "ExecStart=%h/.local/bin/swbctl serve -addr 127.0.0.1:7777 -listen-iface wg0 -allow-cidr 10.8.0.0/24 -public-url http://10.8.0.1:7777 -network wireguard\n") {
		t.Fatalf("unit:\n%s", unit)
	}
	for _, e := range ev {
		if e.Type == ui.EventResult && e.Result.Values["url"] != "http://10.8.0.1:7777" {
			t.Fatalf("result %v", e.Result.Values)
		}
	}
}

// Review S8: the script has the copied swbctl install itself (swbctl install-self: the update's
// lock, the build there kept as swbctl.old), never copying over the server's binary itself; one
// too old to know how is refused, saying so, and the installed one is left as it was.
func TestScriptServerInstallsThroughSwbctl(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	if _, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if got := strings.TrimSpace(h.sb.Read("fake/install-self.log")); !strings.HasPrefix(got, "install-self "+filepath.Join(h.sb.Remote, ".local/bin/swbctl")) {
		t.Fatalf("install-self ran as %q", got)
	}

	h = newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	// a swbctl from before install-self
	old := `#!/bin/sh
case "$1 $2" in
  "version --compare") echo older ;;
  "version ") echo 0.2.0 ;;
  *) echo "swbctl: unknown command \"$1\" (swbctl help lists them)" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(h.sb.Dir, "swbctl-self"), []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(h.sb.Remote, ".local/bin"), 0o755)
	os.WriteFile(filepath.Join(h.sb.Remote, ".local/bin/swbctl"), []byte("#!/bin/sh\necho 0.1.0\n"), 0o755)
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	last := ev[len(ev)-1]
	if ui.Code(err) != ui.ExitFailed || last.Type != ui.EventError || last.Err.Step != "install" || !strings.Contains(last.Err.Message, "too old to install itself") {
		t.Fatalf("%v %+v\n%s", err, last.Err, h.sb.Logs())
	}
	if got := h.sb.Read("remote/.local/bin/swbctl"); got != "#!/bin/sh\necho 0.1.0\n" {
		t.Fatalf("the installed swbctl was replaced: %q", got)
	}
}
