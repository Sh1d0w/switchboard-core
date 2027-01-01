package chatweb

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

func TestPlanFor(t *testing.T) {
	for _, c := range []struct {
		name string
		h    hostFacts
		want plan
		err  string
		fix  string
	}{
		{"root, systemd 257 (Debian 13)", hostFacts{root: true, systemd: 257}, plan{mode: modeSystem, pidsUnit: true}, "", ""},
		{"root, systemd 255, no AppArmor rule", hostFacts{root: true, systemd: 255}, plan{mode: modeSystem, ownPIDs: true}, "", ""},
		{"root, Ubuntu 24.04 with the profile", hostFacts{root: true, systemd: 255, restricted: true, profile: true},
			plan{mode: modeSystem, ownPIDs: true, apparmor: true}, "", ""},
		{"root, Ubuntu 24.04 without it", hostFacts{root: true, systemd: 255, restricted: true}, plan{}, "Set up loads it", FixAppArmor},
		{"non-root, systemd 257", hostFacts{systemd: 257}, plan{mode: modeUser, pidsUnit: true}, "", ""},
		{"non-root, systemd 255", hostFacts{systemd: 255}, plan{mode: modeChain}, "", ""},
		{"non-root, Ubuntu with the profile", hostFacts{systemd: 255, restricted: true, profile: true}, plan{mode: modeChain, apparmor: true}, "", ""},
		{"non-root, a 257 with AppArmor's rule", hostFacts{systemd: 258, restricted: true, profile: true}, plan{mode: modeChain, apparmor: true}, "", ""},
		{"non-root, Ubuntu without it", hostFacts{systemd: 255, restricted: true}, plan{}, "an administrator loads it once", FixAppArmor},
		{"no user namespaces", hostFacts{root: true, systemd: 257, noUserns: "this machine doesn't let users make them"}, plan{}, "needs user namespaces", ""},
		{"in containers", hostFacts{root: true, boxes: true}, plan{mode: modeChain}, "", ""},
		{"in containers, no user namespaces", hostFacts{root: true, boxes: true, noUserns: "its kernel doesn't"}, plan{}, "needs user namespaces", ""},
		{"no systemd version", hostFacts{root: true}, plan{}, "systemd", ""},
	} {
		p, why, fix := planFor(c.h)
		if p != c.want || !strings.Contains(why, c.err) || (c.err == "") != (why == "") || fix != c.fix {
			t.Errorf("%s: %+v %q %q, want %+v %q %q", c.name, p, why, fix, c.want, c.err, c.fix)
		}
	}
}

// A browser's container: the chats' user, no capability, no network, its own chat's folder and the
// shared root, and the same name at each start.
func TestBoxUnits(t *testing.T) {
	var ran []string
	boxes := &sidecar.Boxes{Image: "helper", Label: "l=1", Docker: func(_ context.Context, args ...string) (string, error) {
		ran = args
		return "", nil
	}}
	dir := t.TempDir()
	m, err := New(Config{Dir: dir, User: "sb-chat", Group: "sb-chat", Boxes: boxes, Facts: func() hostFacts { return hostFacts{} }})
	if err != nil {
		t.Fatal(err)
	}
	us, err := m.unitFor("c1", LaunchSpec{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.units.Start(context.Background(), m.UnitName("c1"), us); err != nil {
		t.Fatal(err)
	}
	line := strings.Join(ran, " ")
	chat, spec := filepath.Join(dir, "chats", "c1"), m.specPath(m.UnitName("c1"))
	for _, want := range []string{"--network none", "--read-only", "--cap-drop ALL", "--security-opt no-new-privileges", "--user sb-chat:sb-chat",
		"--hostname browser", "--memory 2147483648 --memory-swap 2147483648", "-v " + chat + ":" + chat + " ",
		"-v " + chat + "/net:" + chat + "/net:ro", "-v " + m.rootDir() + ":" + m.rootDir() + ":ro",
		"--entrypoint " + sidecar.BoxProgram + " helper browser launch " + spec} {
		if !strings.Contains(line, want) {
			t.Errorf("no %q in: %s", want, line)
		}
	}
	if strings.Contains(line, "--cap-add") || strings.Count(line, " -v ") != 4 {
		t.Errorf("more than it needs: %s", line)
	}
	if fi, err := os.Stat(spec); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("the spec the container's user reads: %v", err)
	}
}

// spikeUnit is the unit that passed every check of the browser spikes (files/
// bspike-web.service, S1 to S5), as properties: the system unit on systemd 257 must be
// exactly it, the binds, program, slice and OOM score aside.
var spikeUnit = []string{
	"Type=exec", "KillMode=mixed", "TimeoutStopSec=10", "OOMPolicy=continue", "Slice=switchboard.slice", "OOMScoreAdjust=500",
	"MemoryMax=2147483648", "MemorySwapMax=0", "CPUQuota=200%", "TasksMax=1024", "IOWeight=50", "LimitCORE=0", "Nice=5",
	"User=sb-chat", "Group=sb-chat", "NoNewPrivileges=yes", "CapabilityBoundingSet=",
	"PrivateNetwork=yes", "PrivateTmp=yes", "PrivateIPC=yes", "ProtectSystem=strict", "ProtectHome=yes",
	"RootDirectory=/d/shared/images/x/root", "MountAPIVFS=yes", "PrivateDevices=yes",
	"TemporaryFileSystem=/run", "TemporaryFileSystem=/dev/shm", "DevicePolicy=closed",
	"ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes", "ProtectControlGroups=yes", "ProtectClock=yes",
	"RestrictNamespaces=user pid net", "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK", "LockPersonality=yes",
	"SystemCallFilter=@system-service",
	"SystemCallFilter=@pkey chroot mincore seccomp landlock_create_ruleset landlock_add_rule landlock_restrict_self",
	"UMask=0077", "ProtectProc=invisible", "PrivatePIDs=yes", "RestrictRealtime=yes", "RemoveIPC=yes",
	"Environment=HOME=/tmp", "Environment=PATH=/usr/bin:/bin", "Environment=LANG=C.UTF-8", "Environment=TZ=UTC",
	"BindPaths=/d/chats/c1/profile:/sb/profile", "BindPaths=/d/chats/c1/cache:/sb/cache", "BindPaths=/d/chats/c1/share:/sb/browser",
	"BindPaths=/d/chats/c1/run:/sb/run",
	"BindReadOnlyPaths=/d/chats/c1/net:/sb/net", "BindReadOnlyPaths=/d/shared/specs/u.json:/sb/spec.json",
	"BindReadOnlyPaths=/usr/bin/swbctl:/sb/swbctl",
}

func testSpec() sidecar.UnitSpec {
	s := sidecar.UnitSpec{User: "sb-chat", Group: "sb-chat", MemoryMax: unitMem, CPUQuotaPct: unitCPUPct, AppArmor: AppArmorName,
		Root: "/d/shared/images/x/root", Env: unitEnv, Argv: []string{viewProg, "browser", "launch", viewSpec}}
	for _, b := range chatBinds("/d/chats/c1") {
		if b[1] == viewNet {
			s.ROBinds = append(s.ROBinds, b)
		} else {
			s.Binds = append(s.Binds, b)
		}
	}
	s.ROBinds = append(s.ROBinds, [2]string{"/d/shared/specs/u.json", viewSpec}, [2]string{"/usr/bin/swbctl", viewProg})
	return s
}

// props are the -p values of systemd-run's arguments, and the arguments before them.
func props(args []string) (head, ps []string) {
	for i := 0; i < len(args); i++ {
		if args[i] == "-p" && i+1 < len(args) {
			ps = append(ps, args[i+1])
			i++
		} else {
			head = append(head, args[i])
		}
	}
	return head, ps
}

func sameSet(t *testing.T, name string, got, want []string) {
	t.Helper()
	g, w := slices.Clone(got), slices.Clone(want)
	slices.Sort(g)
	slices.Sort(w)
	for _, x := range g {
		if !slices.Contains(w, x) {
			t.Errorf("%s: %q isn't in the measured unit", name, x)
		}
	}
	for _, x := range w {
		if !slices.Contains(g, x) {
			t.Errorf("%s: lacks %q", name, x)
		}
	}
}

func without(xs []string, drop ...string) []string {
	var out []string
	for _, x := range xs {
		if !slices.Contains(drop, x) {
			out = append(out, x)
		}
	}
	return out
}

func TestUnitIsTheSpikes(t *testing.T) {
	// root, systemd 257: the measured unit, exactly
	head, ps := props(unitArgs(plan{mode: modeSystem, pidsUnit: true}, "sb-web-x", testSpec()))
	sameSet(t, "system 257", ps, spikeUnit)
	if !slices.Equal(head, []string{"--unit=sb-web-x", "--collect", "--quiet"}) {
		t.Errorf("head %v", head)
	}
	// root, systemd 255 on Ubuntu: no PrivatePIDs (systemd ignores it; the launcher's own pid
	// namespace instead), the named AppArmor profile (spike S1 case 3)
	_, ps = props(unitArgs(plan{mode: modeSystem, ownPIDs: true, apparmor: true}, "sb-web-x", testSpec()))
	sameSet(t, "system 255", ps, append(without(spikeUnit, "PrivatePIDs=yes"), "AppArmorProfile=switchboard-browser"))
	// (the profile only where it is loaded: a unit naming a missing one doesn't start)
	_, ps = props(unitArgs(plan{mode: modeSystem, ownPIDs: true}, "sb-web-x", testSpec()))
	if slices.ContainsFunc(ps, func(p string) bool { return strings.HasPrefix(p, "AppArmorProfile=") }) {
		t.Error("an AppArmor profile asked for where none is loaded")
	}
	// non-root, systemd 257: the same spec in a user unit with PrivateUsers=yes, without what
	// a user manager can't apply (spike S1 case 2 A, files/nr-userunit.sh)
	head, ps = props(unitArgs(plan{mode: modeUser, pidsUnit: true}, "sb-web-x", testSpec()))
	sameSet(t, "user 257", ps, append(without(spikeUnit, "User=sb-chat", "Group=sb-chat", "DevicePolicy=closed", "IOWeight=50", "Nice=5", "RemoveIPC=yes"),
		"PrivateUsers=yes"))
	if head[0] != "--user" {
		t.Errorf("a user unit: %v", head)
	}
	// non-root elsewhere: the chain's unit has the limits only (the launcher builds the walls)
	chain := sidecar.UnitSpec{MemoryMax: unitMem, CPUQuotaPct: unitCPUPct, AppArmor: AppArmorName, Argv: []string{"/usr/bin/swbctl", "browser", "launch", "/d/s.json"}}
	head, ps = props(unitArgs(plan{mode: modeChain, apparmor: true}, "sb-web-x", chain))
	sameSet(t, "chain", ps, []string{"Type=exec", "KillMode=mixed", "TimeoutStopSec=10", "OOMPolicy=continue", "Slice=switchboard.slice", "OOMScoreAdjust=500", "MemoryMax=2147483648",
		"MemorySwapMax=0", "CPUQuota=200%", "TasksMax=1024", "LimitCORE=0", "AppArmorProfile=switchboard-browser"})
	if head[0] != "--user" {
		t.Errorf("the chain's unit is a user unit: %v", head)
	}
	// the whole command: the program through env (its path is the root's, not the host's)
	all := webUnits(plan{mode: modeSystem, pidsUnit: true}).StartArgs("sb-web-x", testSpec())
	if tail := all[len(all)-6:]; !slices.Equal(tail, []string{"--", "/usr/bin/env", viewProg, "browser", "launch", viewSpec}) {
		t.Errorf("program: %v", tail)
	}
	if got := webUnits(plan{mode: modeUser}).StartArgs("sb-web-x", testSpec()); !slices.Contains(got, "/usr/bin/env") {
		t.Error("a user unit with a root of its own runs its program through env too")
	}
}

// The device's unit keeps its own spec (chatdev): the browser's runs nothing of it.
func TestUnitPrefixIsTheBrowsers(t *testing.T) {
	if p := sidecar.UnitPrefix(unitPrefix, "/d"); !strings.HasPrefix(p, "sb-web-") {
		t.Errorf("prefix %q", p)
	}
}

func TestUsernsFacts(t *testing.T) {
	for _, c := range []struct {
		files      map[string]string
		why        string
		restricted bool
	}{
		{map[string]string{}, "", false},
		{map[string]string{"/proc/sys/kernel/apparmor_restrict_unprivileged_userns": "1"}, "", true},
		{map[string]string{"/proc/sys/user/max_user_namespaces": "0"}, "user.max_user_namespaces = 0", false},
		{map[string]string{"/proc/sys/kernel/unprivileged_userns_clone": "0"}, "kernel.unprivileged_userns_clone = 0", false},
	} {
		why, r := usernsFacts(func(f string) string { return c.files[f] })
		if !strings.Contains(why, c.why) || (c.why == "") != (why == "") || r != c.restricted {
			t.Errorf("%v: %q %v", c.files, why, r)
		}
	}
}
