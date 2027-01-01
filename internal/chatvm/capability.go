package chatvm

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// What this machine can run: a VM per chat (vm), a rootless Docker per chat without a VM
// (compose: machines without KVM whose owner turned it on, engine_linux.go), or nothing
// (none) with the reason, and what fixes it (Fix: "kvm", the KVM device; "packages", the VM
// packages; "": nothing the user can do). Offer "compose": none, but the owner can turn on
// Docker without a VM (weaker isolation) for this machine.
const (
	TierVM      = "vm"
	TierCompose = "compose"
	TierNone    = "none"
)

// Capability is what the probe found.
type Capability struct {
	Tier, Reason, Fix string
	Offer             string // "compose": the machine setting would give the compose tier
	// Docs is the how-to page's part about the cause; Command the root command that fixes it
	// (Fix "kvm" or "packages"), to copy
	Docs, Command string
	noKVM         bool // (probe: a VM can't run for want of KVM; the compose tier may)
}

// withHelp adds the docs and, where a command fixes it, the command.
func withHelp(c Capability) Capability {
	if c.Tier == TierVM {
		return c
	}
	if c.Tier == TierCompose || c.Offer == TierCompose {
		c.Docs = DocsURL + "#docker-without-a-vm"
		return c
	}
	c.Docs = DocsURL + "#machines-that-cant-run-it"
	if c.Fix == "kvm" || c.Fix == "packages" {
		c.Command = SetupCommand()
	}
	return c
}

// Runs: Docker for agents runs in this tier (a VM or the compose tier's engine).
func Runs(tier string) bool { return tier == TierVM || tier == TierCompose }

// probeHook is guarded: tests swap it while an agent's goroutines (which outlive its Run) may
// be probing.
var (
	probeMu   sync.Mutex
	probeHook func() Capability
)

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
	c := m.probe()
	m.mu.Lock()
	m.cap, m.capAt = c, time.Now()
	m.mu.Unlock()
	if was := m.compose.Swap(c.Tier == TierCompose); was != (c.Tier == TierCompose) {
		if d, _ := m.image(); d != "" { // (this tier's client for the chats)
			_ = m.publishClient(d)
		}
	}
	return c
}

func (m *Manager) probe() Capability {
	if m.cfg.Boxes == nil {
		return ProbeWith(m.cfg.User, m.NoVM())
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return withHelp(Capability{Tier: TierNone, Reason: "its Docker app's virtual machine has no cgroup v2"})
	}
	return withHelp(Capability{Tier: TierCompose})
}

// Probe checks this machine for a VM per chat: an x86-64 or arm64 CPU, the KVM and vsock devices
// (usable by the chats' user), QEMU, virtiofsd, systemd and Docker's build.
func Probe(chatUser string) Capability { return ProbeWith(chatUser, false) }

// ProbeWith is Probe on a machine whose owner turned on Docker without a VM (noVM): where a
// VM can't run for want of KVM, the compose tier when this machine can run it; with noVM off,
// the offer of it. (x86-64 only: that tier hasn't run on arm64 yet.)
func ProbeWith(chatUser string, noVM bool) Capability {
	probeMu.Lock()
	hook := probeHook
	probeMu.Unlock()
	if hook != nil {
		return hook()
	}
	c := baseProbe(chatUser)
	if c.Tier == TierNone && c.noKVM {
		if why := composeProbe(chatUser); why != "" {
			c.Reason += "; Docker without a VM can't run either: " + why
		} else if noVM {
			c = Capability{Tier: TierCompose}
		} else {
			c.Offer = TierCompose
		}
	}
	c.noKVM = false
	return withHelp(c)
}

var baseProbe = probe // (tests: a machine of their own)

// whyNoKVM is whose setting a missing /dev/kvm is: no setup on this computer can add it.
func whyNoKVM(arch string, vm bool) string {
	switch {
	case !vm:
		return "this computer's processor has no hardware virtualisation, or it is off in its firmware settings"
	case arch == "arm64": // (most are on a Mac)
		return "this is a virtual machine without nested virtualisation, which is a setting of the VM on the computer it runs on; on a Mac that takes an M3 or later, macOS 15 or later and, in UTM, Apple Virtualization"
	}
	return "this is a virtual machine without nested virtualisation, which is a setting of the VM on the computer it runs on; a VPS rarely has it"
}

func inVM() bool { return exec.Command("systemd-detect-virt", "--vm", "--quiet").Run() == nil }

// kvmProbe is probe's first step, for a CPU, whether the machine has /dev/kvm and whether it
// is a virtual machine itself.
func kvmProbe(arch string, kvm, vm bool) (Capability, bool) {
	switch {
	case arch != "amd64" && arch != "arm64":
		return Capability{Tier: TierNone, Reason: "Docker for agents needs an x86-64 or arm64 machine"}, false
	case !kvm: // (Docker without a VM hasn't run on arm64 yet)
		return Capability{Tier: TierNone, Reason: "no KVM: no /dev/kvm (" + whyNoKVM(arch, vm) + ")", noKVM: arch == "amd64"}, false
	}
	return Capability{}, true
}

func probe(chatUser string) Capability {
	_, err := os.Stat("/dev/kvm")
	if c, ok := kvmProbe(runtime.GOARCH, err == nil, err != nil && inVM()); !ok {
		return c
	}
	if _, err := os.Stat("/dev/vhost-vsock"); err != nil {
		return Capability{Tier: TierNone, Reason: "no /dev/vhost-vsock (the vhost_vsock kernel module isn't loaded)", Fix: "kvm"}
	}
	if os.Geteuid() != 0 {
		for _, d := range []string{"/dev/kvm", "/dev/vhost-vsock"} {
			if unix.Access(d, unix.R_OK|unix.W_OK) != nil {
				return Capability{Tier: TierNone, Reason: "Switchboard's user can't open " + d + " (just ran the setup command? Restart that machine)", Fix: "kvm"}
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

// composeProbe says why this machine can't run the compose tier ("": it can): Switchboard
// installed as root (its engines are system units as the chats' user, and only root removes
// what their user namespaces leave), systemd 257 or later (PrivatePIDs: an engine's unit has
// process ids of its own, or its containers could list the machine's processes), cgroup v2, the
// chats' user with subordinate ids and newuidmap, user namespaces it may use with their
// capabilities (Ubuntu restricts them through AppArmor), ip and iptables, and Docker for the
// engine's build.
var composeProbe = func(chatUser string) string {
	if os.Geteuid() != 0 {
		return "it needs Switchboard installed as root"
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return "this machine has no systemd"
	}
	if v := systemdVersion(); v < 257 {
		return fmt.Sprintf("it needs systemd 257 or later (this machine has %d)", v)
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return "it needs cgroup v2"
	}
	if chatUser == "" {
		return "no chats' user"
	}
	if _, err := user.Lookup(chatUser); err != nil {
		return "the chats' user " + chatUser + " is missing"
	}
	for _, p := range []string{"newuidmap", "newgidmap"} {
		if _, err := exec.LookPath(p); err != nil {
			return p + " isn't installed (the uidmap package)"
		}
	}
	if u, g := SubIDs(chatUser); u <= 0 || g <= 0 {
		return "the chats' user " + chatUser + " has no subordinate ids (/etc/subuid, /etc/subgid)"
	}
	for _, p := range []string{"ip", "iptables"} {
		if _, err := exec.LookPath(p); err != nil {
			return p + " isn't installed"
		}
	}
	for _, fb := range [][2]string{{"/proc/sys/kernel/unprivileged_userns_clone", "0"}, {"/proc/sys/user/max_user_namespaces", "0"},
		{"/proc/sys/kernel/apparmor_restrict_unprivileged_userns", "1"}} {
		f, bad := fb[0], fb[1]
		if b, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(b)) == bad {
			return "this machine doesn't let users make user namespaces (" + strings.ReplaceAll(strings.TrimPrefix(f, "/proc/sys/"), "/", ".") + " = " + bad + ")"
		}
	}
	if why := usernsProbe(chatUser); why != "" {
		return why
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return "Docker isn't installed (it builds the engine)"
	}
	return ""
}

// usernsProbe tries a user namespace as the chats' user, with a mount in it (where AppArmor
// or a seccomp policy takes the namespace's capabilities away, the mount fails).
func usernsProbe(chatUser string) string {
	un, err := exec.LookPath("unshare")
	if err != nil {
		return "" // (util-linux's: without it the engine's own start says)
	}
	u, err := user.Lookup(chatUser)
	if err != nil {
		return "the chats' user " + chatUser + " is missing"
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, un, "--user", "--map-root-user", "--mount", "--", "mount", "-t", "tmpfs", "none", "/mnt")
	c.Dir = "/"
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
	if out, err := c.CombinedOutput(); err != nil {
		return "its user can't use a user namespace here (" + clipLine(strings.TrimSpace(string(out))) + ")"
	}
	return ""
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
	probeMu.Lock()
	prev := probeHook
	probeHook = func() Capability { return c }
	probeMu.Unlock()
	return func() {
		probeMu.Lock()
		probeHook = prev
		probeMu.Unlock()
	}
}

func clipLine(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}
