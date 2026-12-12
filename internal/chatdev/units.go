package chatdev

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// Units runs the devices as transient systemd units: a reboot leaves none running, and
// stopping one ends everything it started (its control group).
type Units interface {
	Start(ctx context.Context, name string, s UnitSpec) error
	Stop(ctx context.Context, name string) error
	Active(ctx context.Context, name string) (bool, error)
	List(ctx context.Context) ([]string, error) // the loaded units with the prefix
	Cgroup(ctx context.Context, name string) string
}

// UnitSpec is a device unit: its program, user, limits and the paths it sees (Binds: host
// path → path in the unit, read-write; ROBinds read-only; Hide: folders it sees empty, a
// system unit's only).
type UnitSpec struct {
	Hide           []string
	Argv           []string
	User, Group    string // "": the unit manager's user (a user unit)
	Groups         []string
	MemoryMax      int64
	CPUQuotaPct    int
	Binds, ROBinds [][2]string
	Sysctl         string // the sysctl program (system units: the port-53 step)
}

const unitPrefix = "sb-dev-"

// systemdUnits is Units on systemd: system units (as root, with the VM user and the sandbox
// measured in spike S4), or the agent's user manager's units otherwise (the launcher then
// makes its own user and network namespaces).
type systemdUnits struct {
	user bool
	// of: whose user manager, when it isn't this process's own (root stopping the units of an
	// install that ran as another user: StopUnitsOf). A name or a uid.
	of string
}

// ctlArgs is systemctl's arguments for args.
func (u systemdUnits) ctlArgs(args ...string) []string {
	// (never a password prompt: a stop this process may not do is refused)
	pre := []string{"--no-ask-password"}
	if u.user {
		pre = append(pre, "--user")
		if u.of != "" {
			// (root's own `--user` is root's manager, or none under sudo: another user's is
			// reached as that user on this host)
			pre = append(pre, "--machine="+u.of+"@.host")
		}
	}
	return append(pre, args...)
}

func (u systemdUnits) ctl(ctx context.Context, args ...string) (string, error) {
	args = u.ctlArgs(args...)
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// unitArgs are systemd-run's arguments for a device unit.
func (u systemdUnits) unitArgs(name string, s UnitSpec) []string {
	args := []string{"--unit=" + name, "--collect", "--quiet",
		"-p", "Type=exec", "-p", "KillMode=mixed", "-p", "TimeoutStopSec=45",
		// (a stop's SIGTERM goes to the launcher alone, which powers the guest off cleanly
		// within 35 s; then the whole group is killed. The kernel's OOM kill takes the
		// emulator, at the top score; the launcher stays to say why.)
		"-p", "OOMPolicy=continue",
		"-p", "MemoryMax=" + strconv.FormatInt(s.MemoryMax, 10), "-p", "MemorySwapMax=0",
		"-p", fmt.Sprintf("CPUQuota=%d%%", s.CPUQuotaPct), "-p", "TasksMax=512", "-p", "IOWeight=50",
		"-p", "LimitCORE=0", "-p", "Nice=5"}
	if u.user {
		return append([]string{"--user"}, args...)
	}
	// Spike S4 (Debian 13, systemd 257, emulator 37.3.10): the emulator boots under all of
	// these. RestrictSUIDSGID=yes breaks a fresh device's first boot (and NoNewPrivileges
	// makes it moot); the emulator needs AF_NETLINK besides the inet families (its own
	// loopback networking). Port 53 for the relay's DNS: the `+` step sets the unit's own
	// network namespace's unprivileged port start to 0 (the host's stays as it is), so the
	// unit needs no capability.
	// The launcher is never the kernel's choice in an out-of-memory kill (it starts the
	// emulator at the top score, startOOMFirst): measured, a cap lowered under a running
	// device killed the emulator, then netsimd, then the launcher, before the emulator's
	// memory was given back, and the device failed without its reason. (A user manager can't
	// lower a score: there the launcher stays at its own, under the emulator's.)
	args = append(args, "-p", "OOMScoreAdjust=-1000", "-p", "User="+s.User, "-p", "Group="+s.Group,
		"-p", "NoNewPrivileges=yes", "-p", "CapabilityBoundingSet=",
		"-p", "PrivateNetwork=yes", "-p", "PrivateTmp=yes", "-p", "PrivateIPC=yes",
		"-p", "ProtectSystem=strict", "-p", "ProtectHome=yes",
		// (the host's /run: its sockets, D-Bus's and systemd's among them, which any user may
		// open; the emulator and the launcher need nothing there, measured: boot, adb and the
		// network through the relay as before)
		"-p", "TemporaryFileSystem=/run",
		"-p", "DevicePolicy=closed", "-p", "DeviceAllow=/dev/kvm rw",
		"-p", "ProtectKernelTunables=yes", "-p", "ProtectKernelModules=yes", "-p", "ProtectKernelLogs=yes",
		"-p", "ProtectControlGroups=yes", "-p", "ProtectClock=yes", "-p", "RestrictNamespaces=yes",
		"-p", "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK",
		"-p", "LockPersonality=yes", "-p", "SystemCallFilter=@system-service", "-p", "UMask=0077",
		"-p", "ProtectProc=invisible", "-p", "RestrictRealtime=yes", "-p", "RemoveIPC=yes")
	if s.Sysctl != "" {
		args = append(args, "-p", "ExecStartPre=+"+s.Sysctl+" -q -w net.ipv4.ip_unprivileged_port_start=0")
	}
	if len(s.Groups) > 0 {
		args = append(args, "-p", "SupplementaryGroups="+strings.Join(s.Groups, " "))
	}
	// Every device's unit is the same user, which is also the chats' own: without this an
	// emulator that was broken out of would read the other chats' device disks, workspaces
	// and secrets and connect to their sockets (another device's adb and control, another
	// chat's network way out), all the same user's and all in its sight, read-only or not.
	// The unit sees those folders empty; what it needs of them is bound under /sbdev (binds
	// are taken from the machine's own view, hidden here or not).
	for _, h := range s.Hide {
		args = append(args, "-p", "TemporaryFileSystem="+h+":ro")
	}
	for _, b := range s.Binds {
		args = append(args, "-p", "BindPaths="+b[0]+":"+b[1])
	}
	for _, b := range s.ROBinds {
		args = append(args, "-p", "BindReadOnlyPaths="+b[0]+":"+b[1])
	}
	return args
}

func (u systemdUnits) Start(ctx context.Context, name string, s UnitSpec) error {
	args := append(u.unitArgs(name, s), "--")
	if !u.user {
		// (systemd-run looks the program up on the host, where its path inside the unit,
		// bound in above, doesn't exist: env runs it there)
		args = append(args, "/usr/bin/env")
	}
	args = append(args, s.Argv...)
	out, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (u systemdUnits) Stop(ctx context.Context, name string) error {
	out, err := u.ctl(ctx, "stop", name+".service")
	if err != nil && !strings.Contains(out, "not loaded") {
		return fmt.Errorf("systemctl stop %s: %v: %s", name, err, out)
	}
	_, _ = u.ctl(ctx, "reset-failed", name+".service")
	return nil
}

func (u systemdUnits) Active(ctx context.Context, name string) (bool, error) {
	out, _ := u.ctl(ctx, "is-active", name+".service")
	switch out {
	case "active", "activating", "deactivating", "reloading":
		return true, nil
	}
	return false, nil
}

func (u systemdUnits) List(ctx context.Context) ([]string, error) {
	out, err := u.ctl(ctx, "list-units", "--all", "--plain", "--no-legend", "--no-pager", unitPrefix+"*")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) > 0 && strings.HasPrefix(f[0], unitPrefix) && strings.HasSuffix(f[0], ".service") {
			names = append(names, strings.TrimSuffix(f[0], ".service"))
		}
	}
	return names, nil
}

func (u systemdUnits) Cgroup(ctx context.Context, name string) string {
	out, err := u.ctl(ctx, "show", "-p", "ControlGroup", "--value", name+".service")
	if err != nil || !strings.HasPrefix(out, "/") {
		return ""
	}
	return "/sys/fs/cgroup" + out
}

// StopUnitsOf stops every unit of the devices kept in dir (an uninstall, with no manager
// running), system and user units alike (a root install's are system units, another's its
// user's; an install may have run both ways over time): it returns how many. Run as root for
// an install that ran as another user (dir is that user's), that user's manager is asked too:
// root's own `--user` never reaches it. A kind this process can't see or stop (another user's
// system units, a user manager that doesn't run) is passed over.
func StopUnitsOf(ctx context.Context, dir string) int {
	kinds := []Units{systemdUnits{}, systemdUnits{user: true}}
	if of := otherOwner(dir, os.Geteuid()); of != "" {
		kinds = append(kinds, systemdUnits{user: true, of: of})
	}
	return stopUnitsOf(ctx, dir, kinds...)
}

// OtherOwner is the user dir belongs to when this process runs as root and dir is another
// user's (an uninstall run with sudo for an install that ran as that user); "" otherwise.
func OtherOwner(dir string) string { return otherOwner(dir, os.Geteuid()) }

// otherOwner is the user dir belongs to (its name, or its uid where it has none) when root
// (euid 0) asks about another user's folder; "" otherwise.
func otherOwner(dir string, euid int) string {
	if euid != 0 {
		return ""
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return ""
	}
	uid := strconv.FormatUint(uint64(st.Uid), 10)
	if u, err := user.LookupId(uid); err == nil && userNameRe.MatchString(u.Username) {
		return u.Username
	}
	return uid
}

// userNameRe: a user name that is safe as systemctl's --machine=<user>@.host.
var userNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

func stopUnitsOf(ctx context.Context, dir string, kinds ...Units) int {
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	pre := unitPrefix + hex.EncodeToString(sum[:3]) + "-"
	n := 0
	for _, u := range kinds {
		names, err := u.List(ctx)
		if err != nil {
			continue
		}
		for _, name := range names {
			if strings.HasPrefix(name, pre) && u.Stop(ctx, name) == nil {
				n++
			}
		}
	}
	return n
}
