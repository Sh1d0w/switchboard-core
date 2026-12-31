package setup_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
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

// dockerStepFails runs the setup expecting it to fail at the Docker step; it returns that
// step's line.
func (h *harness) dockerStepFails(t *testing.T) string {
	t.Helper()
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	s := stepTexts(ev)["docker"]
	if err == nil || !strings.HasPrefix(s, "fail ") {
		t.Fatalf("the step didn't fail: %v, %q\n%s", err, s, h.sb.Logs())
	}
	return s
}

// The move to Docker CE never leaves a computer without a Docker: with no installer or no
// repository to be had, nothing is stopped or removed; when Docker CE doesn't install after
// the distribution's went, that one is put back and started.
func TestScriptDockerMoveKeepsADocker(t *testing.T) {
	// Docker's installer can't be downloaded
	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io", "containerd", "runc")
	os.Remove(filepath.Join(h.sb.Fake, "serve", "get-docker.sh"))
	if s := h.dockerStepFails(t); !strings.Contains(s, "Couldn't download Docker's installer") || !strings.Contains(s, "nothing was changed") {
		t.Fatalf("docker: %q", s)
	}
	if strings.Contains(h.sb.Log("apt"), "remove") || strings.Contains(h.sb.Log("systemctl"), "stop docker") {
		t.Fatalf("changed Docker without an installer:\n%s", h.sb.Logs())
	}

	// Docker's repository doesn't answer
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io")
	h.sb.Switch(t, "docker-repo-down", "")
	if s := h.dockerStepFails(t); !strings.Contains(s, "download.docker.com") || !strings.Contains(s, "nothing was changed") {
		t.Fatalf("docker: %q", s)
	}
	if strings.Contains(h.sb.Log("apt"), "remove") || strings.Contains(h.sb.Log("systemctl"), "stop docker") {
		t.Fatalf("changed Docker without its repository:\n%s", h.sb.Logs())
	}

	// the installer fails once the distribution's Docker is gone: it comes back
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io", "containerd", "runc")
	h.sb.Switch(t, "serve/get-docker.sh", "#!/bin/sh\necho 'E: Unable to locate package docker-ce' >&2\nexit 100\n")
	s := h.dockerStepFails(t)
	if !strings.Contains(s, "Unable to locate package docker-ce") || !strings.Contains(s, "The distribution's Docker (docker.io containerd runc) runs again.") {
		t.Fatalf("docker: %q", s)
	}
	apt := h.sb.Log("apt")
	rm, back := strings.Index(apt, "remove -y -qq docker.io containerd runc"), strings.Index(apt, "install -y -qq docker.io containerd runc")
	if rm < 0 || back < rm {
		t.Fatalf("apt:\n%s", apt)
	}
	sys := h.sb.Log("systemctl")
	if stop, start := strings.Index(sys, "stop docker.socket docker.service containerd.service"), strings.LastIndex(sys, "start containerd.service docker.service"); stop < 0 || start < stop {
		t.Fatalf("systemctl:\n%s", sys)
	}
	for _, p := range []string{"docker.io", "containerd", "runc"} {
		if _, err := os.Stat(filepath.Join(h.sb.Fake, "dpkg", p)); err != nil {
			t.Fatalf("%s not put back", p)
		}
	}
}

// When the distribution's Docker can't be brought back either, the step says that this
// computer has no working Docker, not that it runs again.
func TestScriptDockerMoveSaysWhenNoDockerIsLeft(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io")
	h.sb.Switch(t, "serve/get-docker.sh", "#!/bin/sh\nrm -f \"$SB_FAKE_BIN/docker\"\necho 'E: broken' >&2\nexit 100\n")
	h.sb.WriteBin(t, "apt-get", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SB_FAKE/apt.log\"\ncase \"$1\" in install) exit 100 ;; esac\nexit 0\n")
	s := h.dockerStepFails(t)
	if !strings.Contains(s, "couldn't be started again: this computer has no working Docker") || strings.Contains(s, "runs again") {
		t.Fatalf("docker: %q", s)
	}
}

// live-restore set on dockerd's command line is left there (Docker refuses to start with it
// in its settings too), and settings Docker's own check refuses with it added aren't written.
func TestScriptLiveRestoreFlagAndValidate(t *testing.T) {
	orig := "{\"log-driver\": \"local\"}\n"
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.WriteDaemonJSON(t, orig)
	h.sb.WriteBin(t, "pgrep", "#!/bin/sh\ncase \"$*\" in *dockerd*) ;; *) exit 1 ;; esac\necho '812 /usr/bin/dockerd -H fd:// --live-restore --containerd=/run/containerd/containerd.sock'\n")
	s := h.dockerStep(t)
	if !strings.HasPrefix(s, "skip ") || !strings.Contains(s, "live-restore left to you: it is set on dockerd's command line") {
		t.Fatalf("docker: %q", s)
	}
	if h.sb.Read("etc/docker/daemon.json") != orig {
		t.Fatalf("daemon.json: %q", h.sb.Read("etc/docker/daemon.json"))
	}

	dockerd := `#!/bin/sh
case "$1" in
--help) echo '      --validate   Validate daemon configuration and exit' ;;
--validate)
  printf '%s\n' "$*" >> "$SB_FAKE/dockerd.log"
  if [ -f "$SB_FAKE/dockerd-refuses" ]; then echo 'unable to configure the Docker daemon with file: the following directives are specified both as a flag and in the configuration file: log-driver' >&2; exit 1; fi
  echo 'configuration OK' ;;
esac
`
	h = newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.WriteDaemonJSON(t, orig)
	h.sb.Switch(t, "merged", "{\n  \"log-driver\": \"local\",\n  \"live-restore\": true\n}\n")
	h.sb.WriteBin(t, "dockerd", dockerd)
	h.sb.Switch(t, "dockerd-refuses", "")
	s = h.dockerStep(t)
	if !strings.HasPrefix(s, "skip ") || !strings.Contains(s, "live-restore off: ") || !strings.Contains(s, "Docker doesn't accept it with live-restore added") || !strings.Contains(s, "both as a flag") {
		t.Fatalf("docker: %q", s)
	}
	if h.sb.Read("etc/docker/daemon.json") != orig || strings.Contains(h.sb.Log("systemctl"), "reload docker") {
		t.Fatalf("wrote settings Docker refuses: %q\n%s", h.sb.Read("etc/docker/daemon.json"), h.sb.Log("systemctl"))
	}

	// (accepted: written)
	h = newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.WriteDaemonJSON(t, orig)
	h.sb.Switch(t, "merged", "{\n  \"log-driver\": \"local\",\n  \"live-restore\": true\n}\n")
	h.sb.WriteBin(t, "dockerd", dockerd)
	if s := h.dockerStep(t); s != "ok Docker 29.1.0; live-restore on" {
		t.Fatalf("docker: %q\n%s", s, h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("dockerd"), "--validate --config-file") || !strings.Contains(h.sb.Read("etc/docker/daemon.json"), "live-restore") {
		t.Fatalf("dockerd:\n%s", h.sb.Log("dockerd"))
	}
}

// An update of Docker CE that can't be installed (the package is held, apt is locked) doesn't
// fail the setup of a computer whose Docker works: it is left as it is, and said.
func TestScriptDockerUpdateThatCantInstall(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin")
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.2.1-1~debian.13~trixie")
	h.sb.WriteBin(t, "apt-get", `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/apt.log"
case "$1" in install) echo "E: Held packages were changed and -y was used without --allow-change-held-packages."; exit 100 ;; esac
exit 0
`)
	s := h.dockerStep(t)
	if s != "skip Docker 29.1.0: the update to 29.2.1 couldn't be installed (E: Held packages were changed and -y was used without --allow-change-held-packages.); Docker was left as it is; live-restore on" {
		t.Fatalf("docker: %q\n%s", s, h.sb.Logs())
	}
	if strings.Contains(h.sb.Log("systemctl"), "restart docker") {
		t.Fatalf("restarted a Docker that wasn't updated:\n%s", h.sb.Log("systemctl"))
	}
}

// Docker's settings kept private (a proxy's password in them) stay private when live-restore
// is merged in, and a link to them is followed, not replaced.
func TestScriptLiveRestoreKeepsMode(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	orig := "{\"log-driver\": \"local\", \"data-root\": \"/srv/docker\"}\n"
	merged := "{\n  \"log-driver\": \"local\",\n  \"data-root\": \"/srv/docker\",\n  \"live-restore\": true\n}\n"
	h.sb.WriteDaemonJSON(t, orig)
	h.sb.Switch(t, "merged", merged)
	dj := filepath.Join(h.sb.Dir, "etc", "docker", "daemon.json")
	real := filepath.Join(h.sb.Dir, "etc", "docker", "daemon.real.json")
	if err := os.Rename(dj, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(real, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("daemon.real.json", dj); err != nil {
		t.Fatal(err)
	}
	if s := h.dockerStep(t); s != "ok Docker 29.1.0; live-restore on" {
		t.Fatalf("docker: %q\n%s", s, h.sb.Logs())
	}
	if fi, err := os.Lstat(dj); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v", fi)
	}
	fi, err := os.Stat(real)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode now %v (%v)", fi.Mode().Perm(), err)
	}
	if b, _ := os.ReadFile(real); string(b) != merged {
		t.Fatalf("daemon.json: %q", b)
	}
}

// Containers that aren't Switchboard's (the user's own) hold back the move and an update that
// would stop them, named, with how to go on; --move-docker-anyway goes ahead and says which
// it stopped. A patch update with live-restore keeps them running: it goes ahead.
func TestScriptDockerWaitsForOthers(t *testing.T) {
	ce := []string{"docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin"}
	others := "1 sb-searxng\n web\n db\n"
	run := func(h *harness, anyway bool) string {
		t.Helper()
		ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local", MoveDocker: anyway}, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, h.sb.Logs())
		}
		return stepTexts(ev)["docker"]
	}

	m := newHereMachine(t)
	debian(t, m, "docker.io")
	m.sb.Switch(t, "docker-ps-all", others)
	ev, err := m.joinHere(token1)
	if err != nil {
		t.Fatalf("%v %s", err, lastErr(ev))
	}
	next := func(ev []ui.Event) (out string) {
		for _, e := range ev {
			if e.Type == ui.EventResult {
				for _, n := range e.Result.Next {
					out += n.Title + "\n"
				}
			}
		}
		return out
	}
	if !strings.Contains(next(ev), "web, db. Stop them and set up again, or set up again with --move-docker-anyway at the end of the command") {
		t.Errorf("the closing words don't say what holds Docker back:\n%s", next(ev))
	}

	h := newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io")
	h.sb.Switch(t, "docker-ps-all", others)
	want := "skip Docker 29.1.0 is the distribution's (docker.io): the move to Docker CE restarts Docker, which can stop containers that aren't Switchboard's: web, db. Stop them and set up again, or set up again with --move-docker-anyway (the restart may stop them); live-restore on"
	if s := run(h, false); s != want {
		t.Fatalf("move, others running:\n got %q\nwant %q", s, want)
	}
	if strings.Contains(h.sb.Log("apt"), "remove") || h.sb.Read("fake/get-docker.log") != "" || strings.Contains(h.sb.Log("systemctl"), "stop docker") {
		t.Fatalf("changed Docker while others ran:\n%s", h.sb.Logs())
	}
	h.sb.Switch(t, "docker-names", "db\n") // (after the restart: web stopped, db kept by live-restore)
	if s := run(h, true); s != "ok Moved to Docker CE 29.1.0 (from docker.io; images and volumes kept); stopped by the restart: web; live-restore on" {
		t.Fatalf("move anyway: %q\n%s", s, h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("ssh"), "--move-docker-anyway") {
		t.Fatalf("the flag didn't reach the script:\n%s", h.sb.Log("ssh"))
	}

	m = newHereMachine(t)
	debian(t, m, "docker.io")
	m.sb.Switch(t, "docker-ps-all", others)
	m.sb.Switch(t, "docker-names", "db\n")
	ev, err = m.run(setup.Options{Mode: "machine", Here: true, Network: "none", ServerURL: poolServer, MoveDocker: true}, &setup.Secrets{Token: []byte(token1)})
	if err != nil {
		t.Fatalf("%v %s", err, lastErr(ev))
	}
	if n := next(ev); !strings.Contains(n, "if you need them: web\n") {
		t.Errorf("the closing words don't name what the restart stopped:\n%s", n)
	}

	// all kept running through it (live-restore): said so
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io")
	h.sb.Switch(t, "docker-ps-all", " web\n")
	h.sb.Switch(t, "docker-names", "web\n")
	if s := run(h, true); !strings.HasSuffix(s, "; containers that aren't Switchboard's kept running; live-restore on") {
		t.Fatalf("kept: %q", s)
	}

	// only Switchboard's (labelled) running: the move goes ahead
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io")
	h.sb.Switch(t, "docker-ps-all", "1 sb-searxng\n")
	if s := run(h, false); !strings.HasPrefix(s, "ok Moved to Docker CE") || strings.Contains(s, "stopped by") {
		t.Fatalf("only Switchboard's: %q", s)
	}

	// a minor update waits for them; many are counted past the first 10
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, ce...)
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.2.0-1~debian.13~trixie")
	var many strings.Builder
	for i := range 12 {
		fmt.Fprintf(&many, " c%d\n", i)
	}
	h.sb.Switch(t, "docker-ps-all", many.String())
	if s := run(h, false); !strings.HasPrefix(s, "skip Docker 29.1.0: the update to 29.2.0 restarts Docker, which can stop containers that aren't Switchboard's: c0, c1, c2, c3, c4, c5, c6, c7, c8, c9 and 2 more. Stop them") {
		t.Fatalf("minor update, others running: %q", s)
	}
	if strings.Contains(h.sb.Log("apt"), "install") {
		t.Fatalf("updated while others ran:\n%s", h.sb.Log("apt"))
	}

	// --move-docker-anyway: the update goes ahead and names what its restart stopped, past
	// the first 10 named before it too (c11 is one of the "2 more")
	h.sb.Switch(t, "docker-names", "c0\nc1\nc2\nc3\nc4\nc5\nc6\nc7\nc8\nc9\nc10\n")
	if s := run(h, true); s != "ok Updated Docker CE to 29.1.0; stopped by the restart: c11; live-restore on" {
		t.Fatalf("minor update anyway: %q\n%s", s, h.sb.Logs())
	}
	h.sb.Switch(t, "docker-names", "")
	if s := run(h, true); s != "ok Updated Docker CE to 29.1.0; stopped by the restart: c0, c1, c2, c3, c4, c5, c6, c7, c8, c9 and 2 more; live-restore on" {
		t.Fatalf("minor update anyway, all stopped: %q\n%s", s, h.sb.Logs())
	}

	// a patch update with live-restore on keeps them running: it goes ahead
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, ce...)
	h.sb.Switch(t, "apt-installed", "5:29.1.0-1~debian.13~trixie")
	h.sb.Switch(t, "apt-candidate", "5:29.1.3-1~debian.13~trixie")
	h.sb.Switch(t, "docker-ps-all", " web\n")
	if s := run(h, false); s != "ok Updated Docker CE to 29.1.0 (containers running on: live-restore); live-restore on" {
		t.Fatalf("patch, others running: %q\n%s", s, h.sb.Logs())
	}

	// chats running still wait, flag or not
	h = newHarness(t)
	h.sb.InstallDocker(t)
	debian(t, h, "docker.io")
	h.sb.Switch(t, "docker-ps", "a1\n")
	h.sb.Switch(t, "docker-ps-all", "1 sb-t1\n web\n")
	if s := run(h, true); !strings.Contains(s, "1 chat is running: the move to Docker CE waits") {
		t.Fatalf("chats and the flag: %q", s)
	}
}
