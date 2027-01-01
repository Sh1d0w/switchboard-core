package chatweb

import (
	"fmt"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The browser's unit: the Android device's spec (chatdev/units.go) with what Chrome's sandbox
// needs, exactly as it ran in the browser spikes (browser-spikes/files/bspike-web.service,
// nr-userunit.sh, nr-chain.sh; RESULTS.md S1, S2). Chrome's namespace sandbox makes user, pid
// and network namespaces for its renderers, so the unit allows those three and no others;
// its own root (the image's folder) is the whole filesystem it sees.

const unitPrefix = "sb-web-"

// How a machine runs browsers (mode), from what it is (hostFacts).
type mode int

const (
	// modeSystem: a system unit as the chats' user (root installs).
	modeSystem mode = iota
	// modeUser: a user unit with PrivateUsers=yes and the system unit's spec (non-root installs
	// on systemd 257 or later where the user manager may make user namespaces: spike S1 case
	// 2 A, Debian 13).
	modeUser
	// modeChain: a user unit with the limits only; the launcher makes its own user, network,
	// mount and pid namespaces, pivots into the root, and starts Chrome as a plain uid one
	// user namespace further in (spike S1 case 2 B: nr-chain.sh; on Ubuntu 24.04 only under
	// the AppArmor profile, case 3). In a container (boxUnits) the same way.
	modeChain
)

func (m mode) String() string {
	switch m {
	case modeSystem:
		return "system"
	case modeUser:
		return "user"
	case modeChain:
		return "chain"
	}
	return "?"
}

// hostFacts is what decides how browsers run here.
type hostFacts struct {
	root    bool
	boxes   bool // browsers run in containers (Config.Boxes)
	systemd int  // the version (0: unknown)
	// noUserns says why unprivileged user namespaces are off ("": they're on)
	noUserns string
	// restricted: AppArmor keeps user namespaces from programs without a profile
	// (kernel.apparmor_restrict_unprivileged_userns = 1, Ubuntu 23.10 and later)
	restricted bool
	// profile: the switchboard-browser AppArmor profile is loaded
	profile bool
}

// plan is how this machine runs its browsers: the unit's kind, whether Chrome gets its own
// user and pid namespace from the launcher (no PrivatePIDs=), the AppArmor profile.
type plan struct {
	mode     mode
	ownPIDs  bool // the launcher starts Chrome in its own user and pid namespace
	pidsUnit bool // the unit has PrivatePIDs=yes (the launcher is its pid 1)
	apparmor bool
}

// planFor decides from a machine's facts, or says why browsers can't run there (and the fix:
// FixAppArmor, or "" when nothing can be done here).
func planFor(h hostFacts) (plan, string, string) {
	if h.noUserns != "" {
		return plan{}, "Chrome's sandbox needs user namespaces, and " + h.noUserns, ""
	}
	if h.systemd <= 0 && !h.boxes {
		return plan{}, "its systemd's version couldn't be read", ""
	}
	if h.restricted && !h.profile {
		if h.root {
			return plan{}, "AppArmor keeps user namespaces from programs without a profile here, and Switchboard's browser profile isn't loaded (Set up loads it)", FixAppArmor
		}
		return plan{}, "AppArmor keeps user namespaces from programs without a profile here, and Switchboard's browser profile isn't loaded (an administrator loads it once, as root: " + AppArmorPath + ", then apparmor_parser -r)", FixAppArmor
	}
	p := plan{apparmor: h.profile}
	switch {
	case h.boxes:
		p.mode = modeChain
	case h.root:
		p.mode = modeSystem
	case h.systemd >= 257 && !h.restricted:
		// (on Ubuntu the user manager's own namespace is refused by AppArmor before any
		// profile applies: spike S1 case 2, so the chain there)
		p.mode = modeUser
	default:
		p.mode = modeChain
	}
	switch {
	case p.mode == modeChain:
		// (the chain's own pid namespace and fresh /proc: no other process of the machine is
		// in its sight)
	case h.systemd >= 257:
		p.pidsUnit = true
	default:
		// systemd before 257 ignores PrivatePIDs=, and every browser unit is the same user:
		// another chat's profile is readable through /proc/<its pid>/root (spike S2). Chrome
		// one user and pid namespace further in closes it (spike S1 case 3, Ubuntu 24.04,
		// nothing else in the unit relaxed).
		p.ownPIDs = true
	}
	return p, "", ""
}

// FixAppArmor: the machine needs Switchboard's browser AppArmor profile loaded.
const FixAppArmor = "apparmor"

// Unit properties, from the spike's unit (bspike-web.service).
const (
	unitTasks    = 1024
	unitCPUPct   = 200
	unitStopSecs = 10
	// syscalls: systemd's service set and what Chrome's sandbox calls beyond it, found from
	// the kernel's audit records of each kill (spike S1): @pkey and chroot at start; mincore
	// later (the MemoryInfra thread: it killed the browser 27 s into a session with ten tabs,
	// and helper processes in nine others); seccomp and the landlock calls at start on
	// systemd 255, whose @system-service lacks them. ptrace (only the crash handler, while
	// handling a crash) is left out on purpose.
	extraSyscalls = "@pkey chroot mincore seccomp landlock_create_ruleset landlock_add_rule landlock_restrict_self"
)

// unitEnv is the unit's whole environment (none of the machine's).
var unitEnv = []string{"HOME=/tmp", "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "TZ=UTC"}

// webUnits is Units on systemd for browsers, by the machine's plan.
func webUnits(p plan) sidecar.Systemd {
	return sidecar.Systemd{User: p.mode != modeSystem, Prefix: unitPrefix, Env: true,
		Args: func(name string, s sidecar.UnitSpec) []string { return unitArgs(p, name, s) }}
}

// boxUnits is Units in containers (sidecar.Boxes), as the chats' user: the launcher builds the walls
// inside, as in the chain, with Docker's system call filter around them, which the chain's user unit
// hasn't.
func boxUnits(b sidecar.Boxes) sidecar.Boxes {
	return b.For(unitPrefix, func(s sidecar.UnitSpec) []string {
		// (Chrome's lock on a profile names the computer: with a name of each container's own, a
		// profile left locked would stay so)
		return []string{"--hostname", "browser", "--user", s.User + ":" + s.Group, "--security-opt", "no-new-privileges", "--pids-limit", strconv.Itoa(unitTasks)}
	})
}

// unitArgs are systemd-run's arguments for a browser's unit.
func unitArgs(p plan, name string, s sidecar.UnitSpec) []string {
	var args []string
	if p.mode != modeSystem {
		args = append(args, "--user")
	}
	args = append(args, "--unit="+name, "--collect", "--quiet")
	prop := func(kv ...string) {
		for _, x := range kv {
			args = append(args, "-p", x)
		}
	}
	// (a stop's SIGTERM goes to the launcher, which ends Chrome within a few seconds; then the
	// whole group is killed. The kernel's OOM kill takes a process of Chrome's; the launcher
	// stays to say why.)
	prop("Type=exec", "KillMode=mixed", "TimeoutStopSec="+strconv.Itoa(unitStopSecs), "OOMPolicy=continue",
		"Slice="+hostlimit.Slice, "OOMScoreAdjust="+strconv.Itoa(hostlimit.ChatScore),
		"MemoryMax="+strconv.FormatInt(s.MemoryMax, 10), "MemorySwapMax=0",
		fmt.Sprintf("CPUQuota=%d%%", s.CPUQuotaPct), "TasksMax="+strconv.Itoa(unitTasks), "LimitCORE=0")
	if p.mode == modeChain {
		// The launcher builds the walls itself (it needs mounts and namespaces the spec
		// refuses); the profile lets it make them where AppArmor restricts that.
		if p.apparmor && s.AppArmor != "" {
			prop("AppArmorProfile=" + s.AppArmor)
		}
		return args
	}
	if p.mode == modeSystem {
		prop("IOWeight=50", "Nice=5", "User="+s.User, "Group="+s.Group)
	} else {
		// (a user manager applies the spec in a user namespace of the unit's own, the user
		// mapped to itself: Chrome is not uid 0 there, spike S1 case 2 A. It can't apply
		// DevicePolicy=, IOWeight=, Nice= or RemoveIPC=.)
		prop("PrivateUsers=yes")
	}
	prop("NoNewPrivileges=yes", "CapabilityBoundingSet=",
		"PrivateNetwork=yes", "PrivateTmp=yes", "PrivateIPC=yes",
		"ProtectSystem=strict", "ProtectHome=yes",
		"RootDirectory="+s.Root, "MountAPIVFS=yes", "PrivateDevices=yes",
		// (PrivateDevices= alone leaves the host's /dev/shm, which every local user can list:
		// the unit's own, inside its memory cap, spike S1)
		"TemporaryFileSystem=/run", "TemporaryFileSystem=/dev/shm")
	if p.mode == modeSystem {
		prop("DevicePolicy=closed")
	}
	prop("ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes",
		"ProtectControlGroups=yes", "ProtectClock=yes",
		"RestrictNamespaces=user pid net",
		// (Chrome's network service reads the interface list over netlink)
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK",
		"LockPersonality=yes", "SystemCallFilter=@system-service", "SystemCallFilter="+extraSyscalls,
		"UMask=0077", "ProtectProc=invisible", "RestrictRealtime=yes")
	if p.mode == modeSystem {
		prop("RemoveIPC=yes")
	}
	if p.pidsUnit {
		// Every browser's unit runs as the same user, and ProtectProc=invisible hides only
		// other users' processes: without process ids of its own, another chat's profile is
		// a file input away, as /proc/<its pid>/root/sb/profile/… (spike S2, read over CDP).
		prop("PrivatePIDs=yes")
	}
	if p.apparmor && s.AppArmor != "" {
		prop("AppArmorProfile=" + s.AppArmor)
	}
	for _, e := range s.Env {
		prop("Environment=" + e)
	}
	for _, b := range s.Binds {
		prop("BindPaths=" + b[0] + ":" + b[1])
	}
	for _, b := range s.ROBinds {
		prop("BindReadOnlyPaths=" + b[0] + ":" + b[1])
	}
	return args
}
