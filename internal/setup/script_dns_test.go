package setup_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
