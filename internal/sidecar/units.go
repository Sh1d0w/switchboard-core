package sidecar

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
	"sync"
	"syscall"
)

// Units runs the sidecars as transient systemd units: a reboot leaves none running, and
// stopping one ends everything it started (its control group).
type Units interface {
	Start(ctx context.Context, name string, s UnitSpec) error
	Stop(ctx context.Context, name string) error
	Active(ctx context.Context, name string) (bool, error)
	List(ctx context.Context) ([]string, error) // the loaded units with the prefix
	Cgroup(ctx context.Context, name string) string
}

// UnitSpec is a sidecar's unit: its program, user, limits and the paths it sees (Binds: host
// path → path in the unit, read-write; ROBinds read-only; Hide: folders it sees empty, a
// system unit's only). Root, Env and AppArmor are a browser's (internal/chatweb).
type UnitSpec struct {
	Hide           []string
	Argv           []string
	User, Group    string // "": the unit manager's user (a user unit)
	Groups         []string
	MemoryMax      int64
	CPUQuotaPct    int
	Binds, ROBinds [][2]string
	Sysctl         string // the sysctl program (system units: the port-53 step)
	// Root is the unit's whole filesystem (RootDirectory=; "": the host's). Binds then land
	// inside it.
	Root string
	// Env is the unit's whole environment (KEY=value), none of the manager's.
	Env []string
	// AppArmor names a loaded profile the unit runs under ("": none).
	AppArmor string
}

// Systemd is Units on systemd: system units (as root), or the agent's user manager's units
// otherwise. A sidecar kind gives its own sandbox (Args: systemd-run's arguments before the
// program) and its units' prefix.
type Systemd struct {
	User bool
	// Of: whose user manager, when it isn't this process's own (root stopping the units of an
	// install that ran as another user). A name or a uid.
	Of     string
	Prefix string
	Args   func(name string, s UnitSpec) []string
	// Env runs the program through /usr/bin/env in user units too (a unit with a root of its
	// own: the program's path is the root's, which systemd-run can't find on the host).
	Env bool
}

// CtlArgs is systemctl's arguments for args.
func (u Systemd) CtlArgs(args ...string) []string {
	// (never a password prompt: a stop this process may not do is refused)
	pre := []string{"--no-ask-password"}
	if u.User {
		pre = append(pre, "--user")
		if u.Of != "" {
			// (root's own `--user` is root's manager, or none under sudo: another user's is
			// reached as that user on this host)
			pre = append(pre, "--machine="+u.Of+"@.host")
		}
	}
	return append(pre, args...)
}

func (u Systemd) ctl(ctx context.Context, args ...string) (string, error) {
	args = u.CtlArgs(args...)
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// StartArgs is systemd-run's whole argument list for a unit.
func (u Systemd) StartArgs(name string, s UnitSpec) []string {
	args := append(u.Args(name, s), "--")
	if !u.User || u.Env {
		// (systemd-run looks the program up on the host, where its path inside the unit,
		// bound in, doesn't exist: env runs it there)
		args = append(args, "/usr/bin/env")
	}
	return append(args, s.Argv...)
}

func (u Systemd) Start(ctx context.Context, name string, s UnitSpec) error {
	out, err := exec.CommandContext(ctx, "systemd-run", u.StartArgs(name, s)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (u Systemd) Stop(ctx context.Context, name string) error {
	out, err := u.ctl(ctx, "stop", name+".service")
	if err != nil && !strings.Contains(out, "not loaded") {
		return fmt.Errorf("systemctl stop %s: %v: %s", name, err, out)
	}
	_, _ = u.ctl(ctx, "reset-failed", name+".service")
	return nil
}

func (u Systemd) Active(ctx context.Context, name string) (bool, error) {
	out, _ := u.ctl(ctx, "is-active", name+".service")
	switch out {
	case "active", "activating", "deactivating", "reloading":
		return true, nil
	}
	return false, nil
}

func (u Systemd) List(ctx context.Context) ([]string, error) {
	out, err := u.ctl(ctx, "list-units", "--all", "--plain", "--no-legend", "--no-pager", u.Prefix+"*")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) > 0 && strings.HasPrefix(f[0], u.Prefix) && strings.HasSuffix(f[0], ".service") {
			names = append(names, strings.TrimSuffix(f[0], ".service"))
		}
	}
	return names, nil
}

func (u Systemd) Cgroup(ctx context.Context, name string) string {
	out, err := u.ctl(ctx, "show", "-p", "ControlGroup", "--value", name+".service")
	if err != nil || !strings.HasPrefix(out, "/") {
		return ""
	}
	return "/sys/fs/cgroup" + out
}

// UnitPrefix is the prefix of the units a manager keeping its files in dir starts: the kind's
// prefix and a short hash of the folder, so servers and machine agents sharing one
// computer's systemd each keep to their own units.
func UnitPrefix(kind, dir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(dir)))
	return kind + hex.EncodeToString(sum[:3]) + "-"
}

// StopUnitsOf stops the units of the manager whose folder is dir (prefix: its kind's), of
// every kind of Units given: it returns how many. A kind this process can't see or stop is
// passed over.
func StopUnitsOf(ctx context.Context, prefix, dir string, kinds ...Units) int {
	pre := UnitPrefix(prefix, dir)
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

// OtherOwner is the user dir belongs to when this process runs as root and dir is another
// user's (an uninstall run with sudo for an install that ran as that user); "" otherwise.
func OtherOwner(dir string) string { return OtherOwnerAs(dir, os.Geteuid()) }

// OtherOwnerAs is the user dir belongs to (its name, or its uid where it has none) when root
// (euid 0) asks about another user's folder; "" otherwise.
func OtherOwnerAs(dir string, euid int) string {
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

// SystemdVersion is the host's systemd's version (0 when unknown), asked once.
var SystemdVersion = sync.OnceValue(func() int {
	out, err := exec.Command("systemctl", "--version").Output()
	if err != nil {
		return 0
	}
	return ParseSystemdVersion(string(out))
})

// ParseSystemdVersion reads `systemctl --version`'s first line ("systemd 257 (257.13-1)").
func ParseSystemdVersion(out string) int {
	f := strings.Fields(out)
	if len(f) < 2 || f[0] != "systemd" {
		return 0
	}
	// (the number's digits only: "257~rc1", "257.1")
	digits := f[1]
	if i := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		digits = digits[:i]
	}
	n, _ := strconv.Atoi(digits)
	return n
}
