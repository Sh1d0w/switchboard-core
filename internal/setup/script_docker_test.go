package setup_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
)

// Docker CE and live-restore (setup-host.sh's docker step), on a Debian with apt: the fake
// dpkg-query says what's installed (SB_FAKE/dpkg/<package>), apt-get logs and installs or
// removes, apt-cache answers the installed and candidate versions of docker-ce.

func debian(t *testing.T, h *harness, installed ...string) {
	t.Helper()
	h.sb.Remove("pacman")
	h.sb.Switch(t, "nopasswd", "")
	os.MkdirAll(filepath.Join(h.sb.Fake, "dpkg"), 0o755)
	for _, p := range installed {
		h.sb.Switch(t, "dpkg/"+p, "")
	}
	h.sb.WriteBin(t, "dpkg-query", `#!/bin/sh
for a; do p=$a; done
[ -f "$SB_FAKE/dpkg/$p" ] && echo "install ok installed" || exit 1
`)
	h.sb.WriteBin(t, "apt-get", `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/apt.log"
case "$1" in
  remove) shift 3; for p; do rm -f "$SB_FAKE/dpkg/$p"; done ;;
  install) shift 3; for p; do : > "$SB_FAKE/dpkg/$p"; done ;;
esac
exit 0
`)
	h.sb.WriteBin(t, "apt-cache", `#!/bin/sh
echo "$2:"
if [ "$2" = containerd.io ]; then
  echo "  Installed: $(cat "$SB_FAKE/ctd-installed" 2>/dev/null || echo '2.4.3-1~debian.13~trixie')"
  echo "  Candidate: $(cat "$SB_FAKE/ctd-candidate" 2>/dev/null || echo '2.4.3-1~debian.13~trixie')"
  exit 0
fi
echo "  Installed: $(cat "$SB_FAKE/apt-installed" 2>/dev/null || echo '(none)')"
echo "  Candidate: $(cat "$SB_FAKE/apt-candidate" 2>/dev/null || echo '(none)')"
`)
	// Docker's script: Docker CE from its repository
	h.sb.Switch(t, "serve/get-docker.sh", "#!/bin/sh\nprintf 'get-docker %s\\n' \"$*\" >> \"$SB_FAKE/get-docker.log\"\ncp \"$SB_FAKE/docker-bin\" \"$SB_FAKE_BIN/docker\" && chmod 755 \"$SB_FAKE_BIN/docker\"\nfor p in docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin; do : > \"$SB_FAKE/dpkg/$p\"; done\n")
}

func (h *harness) dockerStep(t *testing.T) string {
	t.Helper()
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	return stepTexts(ev)["docker"]
}

// A distribution's Docker with no chat running: removed (not purged: images and volumes stay)
// and Docker CE installed from Docker's repository.
func TestScriptDockerMovesToCE(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io", "containerd", "runc")
	if s := h.dockerStep(t); s != "ok Moved to Docker CE 29.1.0 (from docker.io; images and volumes kept); live-restore on" {
		t.Fatalf("docker: %q\n%s", s, h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("apt"), "remove -y -qq docker.io containerd runc") || strings.Contains(h.sb.Log("apt"), "purge") {
		t.Fatalf("apt:\n%s", h.sb.Log("apt"))
	}
	if h.sb.Read("fake/get-docker.log") == "" {
		t.Fatal("Docker CE not installed")
	}
	// the old daemon stopped before its package goes, the new one started after
	sys := h.sb.Log("systemctl")
	stop, restart := strings.Index(sys, "stop docker.socket docker.service containerd.service"), strings.Index(sys, "restart docker.service")
	if stop < 0 || restart < stop || !strings.Contains(sys, "restart containerd.service") {
		t.Fatalf("systemctl:\n%s", sys)
	}
}

// Chats running: the move waits (it restarts Docker), and the step says why (one chat: "1 chat
// is running").
func TestScriptDockerWaitsForChats(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io")
	h.sb.Switch(t, "docker-ps", "a1\nb2\n")
	s := h.dockerStep(t)
	if s != "skip Docker 29.1.0 is the distribution's (docker.io): 2 chats are running: the move to Docker CE waits until they stop (Set up again then); live-restore on" {
		t.Fatalf("docker: %q", s)
	}
	if strings.Contains(h.sb.Log("apt"), "remove") || h.sb.Read("fake/get-docker.log") != "" {
		t.Fatalf("changed Docker while chats ran:\n%s", h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("docker"), "ps -q --filter label=switchboard.thread") {
		t.Fatalf("docker:\n%s", h.sb.Log("docker"))
	}
	h.sb.Switch(t, "docker-ps", "a1\n")
	if s := h.dockerStep(t); !strings.Contains(s, ": 1 chat is running: the move to Docker CE waits") {
		t.Fatalf("one chat: %q", s)
	}
}

// Docker CE with an update: updated, with the plugins; up to date but a plugin missing: added.
func TestScriptDockerCEUpdate(t *testing.T) {
	ce := []string{"docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin"}
	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, ce...)
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.2.1-1~debian.13~trixie")
	if s := h.dockerStep(t); s != "ok Updated Docker CE to 29.1.0; live-restore on" {
		t.Fatalf("docker: %q\n%s", s, h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("apt"), "install -y -qq docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin") {
		t.Fatalf("apt:\n%s", h.sb.Log("apt"))
	}
	if !strings.Contains(h.sb.Log("systemctl"), "restart docker.service") {
		t.Fatalf("not restarted after the update:\n%s", h.sb.Log("systemctl"))
	}

	// chats running: a patch release with live-restore on goes ahead, a minor one waits
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, ce...)
	h.sb.Switch(t, "docker-ps", "a1\nb2\n")
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.1.3-1~debian.13~trixie")
	if s := h.dockerStep(t); s != "ok Updated Docker CE to 29.1.0 (2 chats are running on: live-restore); live-restore on" {
		t.Fatalf("patch, chats running: %q\n%s", s, h.sb.Logs())
	}
	// ... but not with containerd.io moving to a new release line, nor with live-restore off
	for _, c := range []struct{ name, ctd, daemon string }{
		{"containerd 2.5", "2.5.0-1~debian.13~trixie", ""},
		{"live-restore off", "", "{\"log-driver\": \"local\"}\n"},
	} {
		h = newHarness(t)
		h.sb.InstallDocker(t)
		debian(t, h, ce...)
		h.sb.Switch(t, "docker-ps", "a1\n")
		h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
		h.sb.Switch(t, "apt-candidate", "5:29.1.3-1~debian.13~trixie")
		if c.ctd != "" {
			h.sb.Switch(t, "ctd-candidate", c.ctd)
		}
		if c.daemon != "" {
			h.sb.WriteDaemonJSON(t, c.daemon)
			h.sb.Switch(t, "merged", "{\n  \"log-driver\": \"local\",\n  \"live-restore\": true\n}\n")
		}
		if s := h.dockerStep(t); !strings.Contains(s, "1 chat is running: the update to 29.1.3 waits until they stop") {
			t.Fatalf("%s: %q\n%s", c.name, s, h.sb.Logs())
		}
		if strings.Contains(h.sb.Log("apt"), "install") {
			t.Fatalf("%s: updated with chats running:\n%s", c.name, h.sb.Log("apt"))
		}
	}

	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, ce...)
	h.sb.Switch(t, "docker-ps", "a1\n")
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.2.0-1~debian.13~trixie")
	if s := h.dockerStep(t); s != "skip Docker 29.1.0: 1 chat is running: the update to 29.2.0 waits until they stop (Set up again then); live-restore on" {
		t.Fatalf("minor, chats running: %q", s)
	}
	if strings.Contains(h.sb.Log("apt"), "install") {
		t.Fatalf("updated with chats running:\n%s", h.sb.Log("apt"))
	}

	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, ce[:4]...)
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.1.0-1~debian.13~trixie")
	if s := h.dockerStep(t); s != "ok Docker CE 29.1.0, added docker-compose-plugin; live-restore on" {
		t.Fatalf("docker, a plugin missing: %q\n%s", s, h.sb.Logs())
	}

	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, ce...)
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.1.0-1~debian.13~trixie")
	if s := h.dockerStep(t); s != "skip Docker 29.1.0 (Docker CE, up to date); live-restore on" {
		t.Fatalf("docker, up to date: %q\n%s", s, h.sb.Logs())
	}
	if strings.Contains(h.sb.Log("apt"), "install") {
		t.Fatalf("installed something:\n%s", h.sb.Log("apt"))
	}
}

// live-restore: merged into the settings there (a copy of them kept), applied by a reload;
// settings that aren't JSON are left alone, and so is a Docker in swarm mode.
func TestScriptLiveRestore(t *testing.T) {
	daemon := func(h *harness) string { return h.sb.Read("etc/docker/daemon.json") }
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	orig := "{\"log-driver\": \"local\", \"data-root\": \"/srv/docker\"}\n"
	merged := "{\n  \"log-driver\": \"local\",\n  \"data-root\": \"/srv/docker\",\n  \"live-restore\": true\n}\n"
	h.sb.WriteDaemonJSON(t, orig)
	h.sb.Switch(t, "merged", merged)
	if s := h.dockerStep(t); s != "ok Docker 29.1.0; live-restore on" {
		t.Fatalf("docker: %q\n%s", s, h.sb.Logs())
	}
	if daemon(h) != merged || h.sb.Read("etc/docker/daemon.json.before-switchboard") != orig {
		t.Fatalf("daemon.json: %q, kept: %q", daemon(h), h.sb.Read("etc/docker/daemon.json.before-switchboard"))
	}
	if !strings.Contains(h.sb.Log("systemctl"), "reload docker") || strings.Contains(h.sb.Log("systemctl"), "restart docker") {
		t.Fatalf("systemctl:\n%s", h.sb.Log("systemctl"))
	}

	h = newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	bad := "{\"log-driver\": \"local\",, }\n"
	h.sb.WriteDaemonJSON(t, bad)
	s := h.dockerStep(t)
	if !strings.Contains(s, "live-restore off: ") || !strings.Contains(s, "daemon.json was left alone, it isn't valid JSON") || !strings.HasPrefix(s, "skip ") {
		t.Fatalf("not JSON: %q", s)
	}
	if daemon(h) != bad || strings.Contains(h.sb.Log("systemctl"), "reload docker") {
		t.Fatalf("changed settings that aren't JSON: %q\n%s", daemon(h), h.sb.Log("systemctl"))
	}

	h = newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.WriteDaemonJSON(t, orig)
	h.sb.Switch(t, "swarm", "active")
	if s := h.dockerStep(t); s != "skip Docker 29.1.0; live-restore off: this Docker is in swarm mode, which can't have it" {
		t.Fatalf("swarm: %q", s)
	}
	if daemon(h) != orig {
		t.Fatalf("changed a swarm's settings: %q", daemon(h))
	}
}

// `swbctl docker-config update` runs the script as "docker": the Docker step, then nothing else.
func TestScriptDockerModeOnly(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin")
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.1.3-1~debian.13~trixie")
	dir := t.TempDir()
	script := filepath.Join(dir, "setup-host.sh")
	if err := os.WriteFile(script, setup.Script, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, "docker")
	cmd.Env = append(h.sb.Env(), "SB_SWBCTL="+filepath.Join(h.sb.Dir, "swbctl-self"))
	cmd.Stdin = strings.NewReader("\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, h.sb.Logs())
	}
	if !strings.Contains(string(out), "@step docker ok Updated Docker CE") || strings.Contains(string(out), "@step docker-access") || strings.Contains(string(out), "@step linger") {
		t.Fatalf("%s", out)
	}
}
