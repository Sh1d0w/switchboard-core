package chatvm

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Units runs the VMs as transient systemd units: a reboot leaves none running, and stopping
// one ends everything it started (its control group).
type Units interface {
	Start(ctx context.Context, name string, s UnitSpec) error
	Stop(ctx context.Context, name string) error
	Active(ctx context.Context, name string) (bool, error)
	List(ctx context.Context) ([]string, error)           // the loaded sb-vm-* units
	Cgroup(ctx context.Context, name string) string       // its control group's folder ("": unknown)
	Holds(ctx context.Context, pid int, name string) bool // the process runs in it
}

// UnitSpec is a VM unit: its program, user, limits and the paths it sees (Binds: host path
// → path in the unit, read-write; ROBinds read-only).
type UnitSpec struct {
	Argv           []string
	User, Group    string // "": the unit manager's user (a user unit)
	Groups         []string
	MemoryMax      int64
	CPUQuotaPct    int
	Binds, ROBinds [][2]string
	// Engine: the compose tier's engine (a system unit), not a VM: its own sandbox (engineArgs),
	// with Hide's folders out of its sight.
	Engine bool
	Hide   []string
}

const unitPrefix = "sb-vm-"

// systemdUnits is Units on systemd: system units (as root, with the chat's user and a
// sandbox), or the agent's user manager's units otherwise.
type systemdUnits struct{ user bool }

func (u systemdUnits) ctl(ctx context.Context, args ...string) (string, error) {
	if u.user {
		args = append([]string{"--user"}, args...)
	}
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// baseArgs are systemd-run's arguments every unit has: its limits, and its place among the
// chats' work (hostlimit).
func baseArgs(name string, s UnitSpec) []string {
	return []string{"--unit=" + name, "--collect", "--quiet",
		"-p", "Type=exec", "-p", "KillMode=control-group", "-p", "TimeoutStopSec=10",
		"-p", "Slice=" + hostlimit.Slice, "-p", "OOMScoreAdjust=" + strconv.Itoa(hostlimit.ChatScore),
		"-p", "MemoryMax=" + strconv.FormatInt(s.MemoryMax, 10), "-p", "MemorySwapMax=0",
		"-p", fmt.Sprintf("CPUQuota=%d%%", s.CPUQuotaPct), "-p", "TasksMax=" + tasksMax(s), "-p", "LimitCORE=0"}
}

func (u systemdUnits) Start(ctx context.Context, name string, s UnitSpec) error {
	args := baseArgs(name, s)
	if u.user {
		args = append([]string{"--user"}, args...)
	} else if s.Engine {
		args = append(args, engineArgs(name, s)...)
	} else {
		// QEMU and virtiofsd as the chat's user, in a sandbox: no network (the VM has none;
		// vsock isn't a network namespace's), a read-only system, only the KVM and vsock
		// devices, and the folders it needs bound in at fixed paths (the data folder itself
		// stays out of reach). Measured on Debian 13 (systemd 257): virtiofsd maps the guest's
		// users with newuidmap (setuid root) and then needs its user namespace's capabilities,
		// so the unit can't narrow the capability bounding set, nor set ProtectKernelTunables,
		// ProtectKernelLogs, ProtectHostname or RestrictSUIDSGID (each breaks the mapping).
		// QEMU denies itself new privileges (-sandbox elevateprivileges=deny) and virtiofsd
		// runs under its own seccomp filter.
		args = append(args, "-p", "User="+s.User, "-p", "Group="+s.Group,
			"-p", "PrivateNetwork=yes", "-p", "PrivateTmp=yes", "-p", "PrivateIPC=yes",
			"-p", "ProtectSystem=strict", "-p", "ProtectHome=yes", "-p", "ProtectControlGroups=yes",
			"-p", "ProtectKernelModules=yes", "-p", "ProtectClock=yes", "-p", "ProtectProc=invisible",
			"-p", "LockPersonality=yes", "-p", "RestrictRealtime=yes", "-p", "RemoveIPC=yes",
			"-p", "RestrictAddressFamilies=AF_UNIX AF_VSOCK",
			"-p", "DevicePolicy=closed", "-p", "DeviceAllow=/dev/kvm rw", "-p", "DeviceAllow=/dev/vhost-vsock rw",
			"-p", "UMask=0077")
		if systemdVersion() >= 257 { // (its own process ids: the chats' processes, run as the same user, out of sight)
			args = append(args, "-p", "PrivatePIDs=yes")
		} else {
			oldSystemd.Do(func() {
				log.Printf("docker for agents: systemd %d is older than 257: the VMs' units see the chats' processes (no PrivatePIDs)", systemdVersion())
			})
		}
		if len(s.Groups) > 0 {
			args = append(args, "-p", "SupplementaryGroups="+strings.Join(s.Groups, " "))
		}
		for _, b := range s.Binds {
			args = append(args, "-p", "BindPaths="+b[0]+":"+b[1])
		}
		for _, b := range s.ROBinds {
			args = append(args, "-p", "BindReadOnlyPaths="+b[0]+":"+b[1])
		}
	}
	args = append(args, "--")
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

// tasksMax: a VM's unit runs QEMU and virtiofsd; an engine's, every container's processes.
const engineSubgroup = "supervisor"

func tasksMax(s UnitSpec) string {
	if s.Engine {
		return "8192"
	}
	return "512"
}

// engineArgs is the compose tier's engine unit's sandbox, as measured on Debian 13 (systemd
// 257) with RootlessKit and Docker 29: as the chats' user, with its control group delegated
// (the engine's leaf in "supervisor": the containers' groups go beside it), a read-only
// system, no home folders, its own /tmp and no network of its own (RootlessKit makes the
// engine's: it reaches the egress and registry cache sockets, which are files), none of the
// host's /run (where D-Bus's, systemd's and others' sockets are) or /dev/shm, the basic
// devices only, and the data folders and the machine's other top folders hidden but for its
// chat's folder and workspace, bound in.
//
// Every engine runs as the same user, the chats', and a privileged container undoes what the
// engine itself mounts over the unit's view (RootlessKit's /proc of its own process ids, for
// one). So what must stay out of a chat's reach is kept out here, by the unit, whose mounts a
// user namespace can't take off: process ids of the unit's own (PrivatePIDs: the /proc below
// RootlessKit's lists the unit's processes, not the machine's with their command lines), and
// the unit's own control group as its whole /sys/fs/cgroup (the machine's tree has every
// other engine's delegated group, the same user's to freeze, kill or limit; systemd 258's
// ProtectControlGroups=private would do, 257 hasn't it).
//
// newuidmap is setuid, and RootlessKit and Docker need their user namespace's capabilities,
// mounts and control groups: so no NoNewPrivileges, capability bounds, ProtectControlGroups,
// ProtectKernelTunables, RestrictNamespaces, address family or system call filters (Docker
// applies its own seccomp profile to the containers).
func engineArgs(name string, s UnitSpec) []string {
	args := []string{"-p", "User=" + s.User, "-p", "Group=" + s.Group,
		"-p", "Delegate=yes", "-p", "DelegateSubgroup=" + engineSubgroup,
		"-p", "PrivatePIDs=yes", "-p", "BindPaths=/sys/fs/cgroup/" + hostlimit.Slice + "/" + name + ".service:/sys/fs/cgroup",
		"-p", "PrivateNetwork=yes", "-p", "PrivateTmp=yes", "-p", "PrivateIPC=yes",
		"-p", "ProtectSystem=strict", "-p", "ProtectHome=yes", "-p", "ProtectKernelModules=yes",
		// (the host's /run: its sockets, D-Bus's and systemd's among them, which any user may
		// open; and a /dev of the basic devices only)
		"-p", "TemporaryFileSystem=/run", "-p", "PrivateDevices=yes", "-p", "TemporaryFileSystem=/dev/shm",
		"-p", "ProtectClock=yes", "-p", "LockPersonality=yes", "-p", "RestrictRealtime=yes",
		"-p", "RemoveIPC=yes", "-p", "UMask=0077"}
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

func (u systemdUnits) Stop(ctx context.Context, name string) error {
	out, err := u.ctl(ctx, "stop", name+".service")
	if err != nil && !strings.Contains(out, "not loaded") {
		return fmt.Errorf("systemctl stop %s: %v: %s", name, err, out)
	}
	return nil
}

func (u systemdUnits) Active(ctx context.Context, name string) (bool, error) {
	out, err := u.ctl(ctx, "is-active", name+".service")
	switch out {
	case "active", "activating", "deactivating", "reloading":
		return true, nil
	case "inactive", "failed", "unknown": // (its answers for a unit that doesn't run, with exit status 3)
		return false, nil
	}
	if err != nil { // (it didn't say: ctx ended, systemctl couldn't run or reach systemd)
		return false, fmt.Errorf("systemctl is-active %s: %v: %s", name, err, out)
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
	return filepath.Join("/sys/fs/cgroup", out)
}

// Holds: a system unit's control group is the chats' slice's, or system.slice's when an older
// build started it. A process's path starts with the unit's group: an engine names the groups
// below its own, and one named as another chat's unit there isn't that unit.
func (u systemdUnits) Holds(_ context.Context, pid int, name string) bool {
	return inUnit(sidecar.ProcessGroup(pid), name)
}

func inUnit(group, name string) bool {
	return sidecar.InGroup(group, "/"+hostlimit.Slice+"/"+name+".service") || sidecar.InGroup(group, "/system.slice/"+name+".service")
}

// boxUnits is Units in containers, where the machine agent is in one itself (a Mac's helper):
// engines only. An engine starts as root of its container, to hand its control group to the chats'
// user, and goes on as that user (Engine): the capabilities are for that, and for newuidmap.
type boxUnits struct{ sidecar.Boxes }

func newBoxUnits(b sidecar.Boxes) boxUnits {
	return boxUnits{b.For(unitPrefix, func(sidecar.UnitSpec) []string {
		args := []string{"--cgroupns", "private", "--security-opt", "writable-cgroups=true", "--pids-limit", tasksMax(UnitSpec{Engine: true})}
		for _, c := range []string{"SETUID", "SETGID", "CHOWN", "DAC_OVERRIDE", "SETFCAP", "FOWNER", "KILL"} {
			args = append(args, "--cap-add", c)
		}
		return args
	})}
}

func (u boxUnits) Start(ctx context.Context, name string, s UnitSpec) error {
	return u.Boxes.Start(ctx, name, sidecar.UnitSpec{Argv: s.Argv, MemoryMax: s.MemoryMax, CPUQuotaPct: s.CPUQuotaPct, Binds: s.Binds, ROBinds: s.ROBinds})
}

var oldSystemd sync.Once

// systemdVersion is the host's systemd's version (0 when unknown).
var systemdVersion = sync.OnceValue(func() int {
	out, err := exec.Command("systemctl", "--version").Output()
	if err != nil {
		return 0
	}
	f := strings.Fields(string(out))
	if len(f) < 2 || f[0] != "systemd" {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
})
