package chatvm

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// What this machine can run: a VM per chat (vm), or nothing (none) with the reason, and
// what fixes it (Fix: "kvm", the KVM device; "packages", the VM packages; "": nothing the
// user can do). The no-KVM tier ("compose") comes with its own change.
const (
	TierVM      = "vm"
	TierCompose = "compose"
	TierNone    = "none"
)

// Capability is what the probe found.
type Capability struct {
	Tier, Reason, Fix string
	// Docs is the how-to page's part about the cause; Command the root command that fixes it
	// (Fix "kvm" or "packages"), to copy
	Docs, Command string
}

// withHelp adds the docs and, where a command fixes it, the command.
func withHelp(c Capability) Capability {
	if c.Tier == TierVM {
		return c
	}
	c.Docs = DocsURL + "#machines-that-cant-run-it"
	if c.Fix == "kvm" || c.Fix == "packages" {
		c.Command = SetupCommand()
	}
	return c
}

// Probe for tests.
var probeHook func() Capability

// Capability is this machine's, probed at most once a minute (Recheck probes at once).
func (m *Manager) Capability() Capability {
	m.mu.Lock()
	if !m.capAt.IsZero() && time.Since(m.capAt) < time.Minute {
		c := m.cap
		m.mu.Unlock()
		return c
	}
	m.mu.Unlock()
	return m.Recheck()
}

// Recheck probes again (Check again; every agent start; every 10 minutes).
func (m *Manager) Recheck() Capability {
	c := Probe(m.cfg.User)
	m.mu.Lock()
	m.cap, m.capAt = c, time.Now()
	m.mu.Unlock()
	return c
}

// Probe checks this machine for a VM per chat: an x86-64 CPU, the KVM and vsock devices
// (usable by the chats' user), QEMU, virtiofsd, systemd and Docker's build.
func Probe(chatUser string) Capability {
	if probeHook != nil {
		return probeHook()
	}
	return withHelp(probe(chatUser))
}

func probe(chatUser string) Capability {
	if runtime.GOARCH != "amd64" {
		return Capability{Tier: TierNone, Reason: "Docker for agents needs an x86-64 machine for now"}
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return Capability{Tier: TierNone, Reason: "no /dev/kvm (this machine has no hardware virtualisation, or it is off)", Fix: ""}
	}
	if _, err := os.Stat("/dev/vhost-vsock"); err != nil {
		return Capability{Tier: TierNone, Reason: "no /dev/vhost-vsock (the vhost_vsock kernel module isn't loaded)", Fix: "kvm"}
	}
	if os.Geteuid() != 0 {
		for _, d := range []string{"/dev/kvm", "/dev/vhost-vsock"} {
			if unix.Access(d, unix.R_OK|unix.W_OK) != nil {
				return Capability{Tier: TierNone, Reason: "Switchboard's user can't open " + d, Fix: "kvm"}
			}
		}
	}
	if qemuPath() == "" {
		return Capability{Tier: TierNone, Reason: "qemu isn't installed", Fix: "packages"}
	}
	if virtiofsdPath() == "" {
		return Capability{Tier: TierNone, Reason: "virtiofsd isn't installed", Fix: "packages"}
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return Capability{Tier: TierNone, Reason: "this machine has no systemd"}
	}
	if os.Geteuid() != 0 { // (the VMs are its user units: its own systemd must run)
		if c, ok := userSystemdCheck(userSystemd()); !ok {
			return c
		}
	}
	if os.Geteuid() == 0 && chatUser != "" {
		if _, err := user.Lookup(chatUser); err != nil {
			return Capability{Tier: TierNone, Reason: "the chats' user " + chatUser + " is missing"}
		}
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return Capability{Tier: TierNone, Reason: "Docker isn't installed (it builds the VM's image)"}
	}
	return Capability{Tier: TierVM}
}

// userSystemd asks the user's own systemd (non-root installs: the VMs are its units).
var userSystemd = func() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Run()
}

// userSystemdCheck: with the user's systemd not answering (err), tier none, saying why and
// what fixes it (setup --kvm --user turns on lingering).
func userSystemdCheck(err error) (Capability, bool) {
	if err == nil {
		return Capability{}, true
	}
	who := "Switchboard's user"
	if u, err := user.Current(); err == nil {
		who = u.Username
	}
	return Capability{Tier: TierNone, Reason: who + "'s own systemd isn't running (it runs the VMs): loginctl enable-linger " + who, Fix: "kvm"}, false
}

func hostMemMB() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) >= 2 && f[0] == "MemTotal:" {
			n, _ := strconv.Atoi(f[1])
			return n / 1024
		}
	}
	return 0
}

func numCPU() int { return runtime.NumCPU() }

func groupName(gid int) string {
	g, err := user.LookupGroupId(strconv.Itoa(gid))
	if err != nil {
		return ""
	}
	return g.Name
}

// SubIDs is the first of a user's subordinate uids and gids with 65535 or more of them
// (/etc/subuid, /etc/subgid; 0: none).
func SubIDs(name string) (uid, gid int) {
	return subID("/etc/subuid", name), subID("/etc/subgid", name)
}

func subID(file, name string) int {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(strings.TrimSpace(l), ":")
		if len(f) != 3 || f[0] != name {
			continue
		}
		start, err1 := strconv.Atoi(f[1])
		n, err2 := strconv.Atoi(f[2])
		if err1 == nil && err2 == nil && n >= 65535 && start > 0 {
			return start
		}
	}
	return 0
}

// EnsureSubIDs gives a system user 65536 subordinate uids and gids when it has none (as root:
// the VM maps the guest's users other than root to them in the chat's workspace). It
// picks a range past every one in use.
func EnsureSubIDs(name string) (uid, gid int) {
	uid, gid = SubIDs(name)
	if uid > 0 && gid > 0 || os.Geteuid() != 0 {
		return uid, gid
	}
	next := 100000
	for _, file := range []string{"/etc/subuid", "/etc/subgid"} {
		b, _ := os.ReadFile(file)
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Split(strings.TrimSpace(l), ":")
			if len(f) != 3 {
				continue
			}
			s, err1 := strconv.Atoi(f[1])
			n, err2 := strconv.Atoi(f[2])
			if err1 == nil && err2 == nil && s+n > next {
				next = s + n
			}
		}
	}
	next = (next + 65535) / 65536 * 65536
	r := strconv.Itoa(next) + "-" + strconv.Itoa(next+65535)
	if out, err := exec.Command("usermod", "--add-subuids", r, "--add-subgids", r, name).CombinedOutput(); err != nil {
		_ = out
		return SubIDs(name)
	}
	return SubIDs(name)
}

// SetProbeForTests makes Probe answer c (tests of other packages); the returned func undoes it.
func SetProbeForTests(c Capability) (restore func()) {
	prev := probeHook
	probeHook = func() Capability { return c }
	return func() { probeHook = prev }
}
