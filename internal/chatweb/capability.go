package chatweb

import (
	"os"
	"runtime"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Capability is whether agents' browser runs on this machine, and how.
type Capability struct {
	Runs   bool
	Reason string // why not
	Fix    string // what fixes it here (FixAppArmor; "": nothing Switchboard does)
	Mode   string // system | user | chain (units.go)
}

// Capability says whether browsers run here.
func (m *Manager) Capability() Capability {
	p, why, fix := m.planNow()
	if why != "" {
		return Capability{Reason: why, Fix: fix}
	}
	if _, ok := Pins().ForArch(runtime.GOARCH); !ok {
		return Capability{Reason: "no Chrome is pinned for its CPU (" + runtime.GOARCH + ")"}
	}
	if !m.RootReady() && m.cfg.Build == nil {
		return Capability{Reason: "Docker isn't there to build the browser"}
	}
	return Capability{Runs: true, Mode: p.mode.String()}
}

// readFacts reads how this machine is.
func readFacts() hostFacts {
	h := hostFacts{root: os.Geteuid() == 0, systemd: sidecar.SystemdVersion(), profile: profileLoaded()}
	h.noUserns, h.restricted = usernsFacts(func(f string) string {
		b, err := os.ReadFile(f)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	})
	return h
}

// usernsFacts: why unprivileged user namespaces are off ("": on), and whether AppArmor keeps
// them from programs without a profile. read is a /proc/sys file's value ("": none).
func usernsFacts(read func(string) string) (string, bool) {
	for _, fb := range [][2]string{{"/proc/sys/kernel/unprivileged_userns_clone", "0"}, {"/proc/sys/user/max_user_namespaces", "0"}} {
		if read(fb[0]) == fb[1] {
			return "this machine doesn't let users make them (" + strings.ReplaceAll(strings.TrimPrefix(fb[0], "/proc/sys/"), "/", ".") + " = " + fb[1] + ")", false
		}
	}
	return "", read("/proc/sys/kernel/apparmor_restrict_unprivileged_userns") == "1"
}
