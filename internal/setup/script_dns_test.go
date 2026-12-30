package setup_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
)

// The setup gives Docker DNS servers only where `docker build` would get none it can reach, and
// only when the restart that takes stops nothing.
func TestScriptDockerDNS(t *testing.T) {
	const (
		stub   = "nameserver 127.0.0.53\n"
		on     = "{\n  \"live-restore\": true\n}\n"
		merged = "{\n  \"live-restore\": true,\n  \"dns\": [\"8.8.8.8\", \"8.8.4.4\"]\n}\n"
		gives  = "image builds use 8.8.8.8 and 8.8.4.4 for DNS"
		lacks  = "image builds can't resolve names here"
	)
	for _, c := range []struct {
		name, etc, resolved string
		daemon              string // (default: on)
		ipv6, ps, others    string
		swarm, old          bool // (swarm: no live-restore; old: a swbctl without docker-config dns)
		want                string
		restarts            bool
	}{
		{name: "the router's link-local server only", etc: stub, resolved: "nameserver fe80::603e:5fff:fe78:4364%2\nsearch x.ts.net\n", want: gives, restarts: true},
		{name: "the same without systemd-resolved, its interface's name with a dot", etc: "nameserver fe80::1%eth0.10\n", want: gives, restarts: true},
		{name: "chats run on: live-restore", etc: "nameserver fe80::1%2\n", ps: "abc\n", want: gives, restarts: true},
		{name: "IPv6 servers, a Docker without IPv6", etc: "nameserver 2001:db8::53\n", want: gives, restarts: true},
		{name: "IPv6 servers, a Docker with it", etc: "nameserver 2001:db8::53\n", ipv6: "true"},
		{name: "link-local, a Docker with IPv6", etc: "nameserver FE80::1%2\n", ipv6: "true", want: gives, restarts: true},
		{name: "an IPv4 server too", etc: stub, resolved: "nameserver fe80::1%2\nnameserver 192.168.64.1\n"},
		{name: "none: Docker has its own", etc: stub, resolved: "search .\n"},
		{name: "loopback only: Docker has its own", etc: "nameserver 127.0.0.1\nnameserver ::1\n"},
		{name: "no resolv.conf"},
		{name: "dns set already", etc: "nameserver fe80::1%2\n", daemon: "{\n  \"live-restore\": true,\n  \"dns\": [\"10.0.0.1\"]\n}\n"},
		{name: "an empty dns list", etc: "nameserver fe80::1%2\n", daemon: "{\n  \"live-restore\": true,\n  \"dns\": [\n  ]\n}\n", want: gives, restarts: true},
		{name: "a dns list over several lines", etc: "nameserver fe80::1%2\n", daemon: "{\n  \"live-restore\": true,\n  \"dns\": [\n    \"8.8.8.8\"\n  ]\n}\n"},
		{name: "a chat the restart would stop", etc: "nameserver fe80::1%2\n", daemon: "{}\n", swarm: true, ps: "abc\n", want: lacks},
		{name: "no live-restore, nothing runs", etc: "nameserver fe80::1%2\n", daemon: "{}\n", swarm: true, want: gives, restarts: true},
		{name: "an older swbctl", etc: "nameserver fe80::1%2\n", old: true, want: lacks},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.sb.InstallDocker(t)
			h.sb.Switch(t, "nopasswd", "")
			daemon := on
			if c.daemon != "" {
				daemon = c.daemon
			}
			h.sb.WriteDaemonJSON(t, daemon)
			if !c.old {
				h.sb.Switch(t, "merged-dns", merged)
			}
			if c.swarm {
				h.sb.Switch(t, "swarm", "active")
			}
			h.sb.Switch(t, "docker-ps", c.ps)
			h.sb.Switch(t, "docker-ipv6", c.ipv6)
			for p, body := range map[string]string{"etc/resolv.conf": c.etc, "run/systemd/resolve/resolv.conf": c.resolved} {
				if body == "" {
					continue
				}
				f := filepath.Join(h.sb.Dir, p)
				os.MkdirAll(filepath.Dir(f), 0o755)
				if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			s := h.dockerStep(t)
			if c.want == "" && strings.Contains(s, "image builds") || !strings.Contains(s, c.want) {
				t.Errorf("docker: %q, want %q", s, c.want)
			}
			if got := strings.Contains(h.sb.Log("systemctl"), "restart docker.service"); got != c.restarts {
				t.Errorf("restarted Docker: %v, want %v\n%s", got, c.restarts, h.sb.Logs())
			}
			after := daemon
			if c.restarts {
				after = merged
			}
			if got := h.sb.Read("etc/docker/daemon.json"); got != after {
				t.Errorf("daemon.json: %q, want %q", got, after)
			}
		})
	}
}

// A machine's first setup has no swbctl to merge Docker's settings with until its installer ran:
// live-restore and then the DNS servers are set at the end, though a container runs.
func TestScriptDockerDNSFirstMachineSetup(t *testing.T) {
	const merged = "{\n  \"live-restore\": true,\n  \"dns\": [\"8.8.8.8\", \"8.8.4.4\"]\n}\n"
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.WriteDaemonJSON(t, "{}\n ")
	h.sb.Switch(t, "docker-ps", "abc\n")
	h.sb.Switch(t, "docker-ps-all", " web\n")
	h.sb.Switch(t, "docker-names", "web\n")
	h.sb.Switch(t, "merged", "{\n  \"live-restore\": true\n}\n")
	h.sb.Switch(t, "merged-dns", merged)
	if err := os.WriteFile(filepath.Join(h.sb.Dir, "etc/resolv.conf"), []byte("nameserver fe80::1%2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inst, err := os.ReadFile("../api/assets/install-machine.sh")
	if err != nil {
		t.Fatal(err)
	}
	h.sb.Switch(t, "serve/install-machine.sh", string(inst))
	h.sb.Switch(t, "serve/swbctl", fakeSwbctl)
	ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Network: "none", ServerURL: "https://box.tail1234.ts.net"}, &setup.Secrets{Token: []byte("sbm_" + strings.Repeat("7", 32))})
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if s := stepTexts(ev)["docker"]; !strings.HasPrefix(s, "ok ") || !strings.Contains(s, "live-restore on; image builds use 8.8.8.8") || strings.Contains(s, "stopped") {
		t.Errorf("docker: %q", s)
	}
	if n := strings.Count(h.sb.Log("systemctl"), "restart docker.service"); n != 1 {
		t.Errorf("Docker restarted %d times", n)
	}
	if got := h.sb.Read("etc/docker/daemon.json"); got != merged {
		t.Errorf("daemon.json: %q", got)
	}
}

// Without live-restore the restart waits for the user's containers, named; --move-docker-anyway
// goes ahead and names those it stopped.
func TestScriptDockerDNSWaitsForOthers(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.Switch(t, "swarm", "active")
	h.sb.WriteDaemonJSON(t, "{}\n")
	h.sb.Switch(t, "merged-dns", "{\"dns\": []}\n")
	h.sb.Switch(t, "docker-ps-all", " web\n db\n")
	if err := os.WriteFile(filepath.Join(h.sb.Dir, "etc/resolv.conf"), []byte("nameserver fe80::1%2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// (docker ps -q: containers run; the chats' filter finds none)
	h.sb.Remove("pacman") // (it puts the plain fake docker back)
	h.sb.WriteBin(t, "docker", strings.Replace(setuptest.DockerFake, "#!/bin/sh\n", "#!/bin/sh\n[ \"$*\" = \"ps -q\" ] && { echo abc; exit 0; }\n", 1))
	if s := h.dockerStep(t); !strings.HasPrefix(s, "skip ") || !strings.Contains(s, "can stop containers: web, db. Stop them") || !strings.Contains(s, "--move-docker-anyway") {
		t.Errorf("docker: %q", s)
	}
	if strings.Contains(h.sb.Log("systemctl"), "restart docker.service") {
		t.Errorf("restarted Docker:\n%s", h.sb.Log("systemctl"))
	}
	h.sb.Switch(t, "docker-names", "db\n")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local", MoveDocker: true}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if s := stepTexts(ev)["docker"]; !strings.HasPrefix(s, "ok ") || !strings.HasSuffix(s, "; stopped by the restart: web") {
		t.Errorf("docker, anyway: %q", s)
	}
}

// Docker doesn't come back with the setting: its file is put back, it is started again and the
// setup goes on.
func TestScriptDockerDNSRestartFails(t *testing.T) {
	const on = "{\n  \"live-restore\": true\n}\n"
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.Switch(t, "merged-dns", "{\"live-restore\": true, \"dns\": [\"8.8.8.8\"]}\n")
	if err := os.WriteFile(filepath.Join(h.sb.Dir, "etc/resolv.conf"), []byte("nameserver fe80::1%2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.sb.WriteBin(t, "systemctl", `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/systemctl.log"
case "$*" in
  *is-active*|*is-enabled*) exit 3 ;;
  "restart docker.service") ! grep -q '"dns"' "$SB_TEST_ETC/docker/daemon.json" ;;
esac
`)
	if s := h.dockerStep(t); !strings.HasPrefix(s, "skip ") || !strings.Contains(s, "was put back as it was") {
		t.Errorf("docker: %q", s)
	}
	if got := h.sb.Read("etc/docker/daemon.json"); got != on {
		t.Errorf("daemon.json: %q", got)
	}
	if n := strings.Count(h.sb.Log("systemctl"), "restart docker.service"); n != 2 {
		t.Errorf("Docker restarted %d times", n)
	}
}

// `swbctl docker-config update` (the script as "docker") does it too, in the one step.
func TestScriptDockerDNSDockerMode(t *testing.T) {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.Switch(t, "merged-dns", "{\"live-restore\": true, \"dns\": [\"8.8.8.8\"]}\n")
	if err := os.WriteFile(filepath.Join(h.sb.Dir, "etc/resolv.conf"), []byte("nameserver fe80::1%2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "setup-host.sh")
	if err := os.WriteFile(script, setup.Script, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, "docker")
	cmd.Env = append(h.sb.Env(), "SB_SWBCTL="+filepath.Join(h.sb.Dir, "swbctl-self"))
	cmd.Stdin = strings.NewReader("\n")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "@step docker ok ") || !strings.Contains(string(out), "image builds use 8.8.8.8 and 8.8.4.4 for DNS") {
		t.Errorf("%v\n%s", err, out)
	}
	if n := strings.Count(h.sb.Log("systemctl"), "restart docker.service"); n != 1 {
		t.Errorf("Docker restarted %d times", n)
	}
}
