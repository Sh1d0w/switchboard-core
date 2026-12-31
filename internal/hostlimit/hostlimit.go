// Package hostlimit keeps a computer up under its chats: all their work runs in one slice with a
// memory ceiling below the computer's memory, and what the kernel ends when memory runs out is
// a chat's process, never the server or the machine agent.
//
// Containers land in the system's slice (Docker's systemd makes it). A root install's VMs,
// devices and browsers do too; another user's are units of that user's own systemd, which has a
// slice of the same name, given the same ceiling.
package hostlimit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// Slice holds every chat's work, in the system's systemd and in a user's.
	Slice = "switchboard.slice"
	// ChatScore is chat work's oom_score_adj: above every service's, so the kernel picks it
	// first. (Raising a score needs no privilege; lowering one does.)
	ChatScore = 500
	// ownScores are the server's and the agent's own, the first the kernel allows: as root,
	// Docker's; else a user manager's, below its services' 200.
	rootScore, userScore = -500, 100

	gib = 1 << 30
)

// Changed is touched whenever the system slice's limits are set.
const Changed = "/etc/systemd/system.control/" + Slice + ".d"

// Budget is the ceiling for a computer with total bytes of memory.
func Budget(total uint64) uint64 {
	return total - min(max(total/8, 3*gib/2), 8*gib, total/2)
}

// ceilingHolds: a ceiling that leaves the computer something for itself.
func ceilingHolds(most, total uint64) bool {
	return most > 0 && most <= total-min(gib, total/2)
}

// ParseMemory reads a ceiling as given by hand: "24G", "24GB", "2048M" or "75%" of total.
func ParseMemory(s string, total uint64) (uint64, error) {
	bad := fmt.Errorf("%q isn't an amount of memory (like 24G, 2048M or 75%%)", s)
	t := strings.TrimSuffix(strings.ToUpper(strings.TrimSpace(s)), "B")
	if t == "" {
		return 0, bad
	}
	unit := map[byte]float64{'M': 1 << 20, 'G': gib, '%': float64(total) / 100}[t[len(t)-1]]
	v, err := strconv.ParseFloat(t[:len(t)-1], 64)
	if err != nil || unit == 0 || !(v > 0) || v*unit > 1<<50 {
		return 0, bad
	}
	n := uint64(v * unit)
	if n < gib/2 {
		return 0, fmt.Errorf("%s is too little for any chat", s)
	}
	if !ceilingHolds(n, total) {
		return 0, fmt.Errorf("%s leaves this computer (%.1f GB) too little for itself", s, float64(total)/gib)
	}
	return n, nil
}

// Usage is the memory chat work takes here, and its ceiling (0: none).
type Usage struct {
	Memory, Max uint64
}

// Host is the computer's files; tests give a tree of their own.
type Host struct {
	Cgroup string // /sys/fs/cgroup
	Proc   string // /proc
	Run    string // /run
	UID    int
	// Ctl runs systemctl
	Ctl func(ctx context.Context, args ...string) (string, error)
}

// Here is this computer.
func Here() Host {
	return Host{Cgroup: "/sys/fs/cgroup", Proc: "/proc", Run: "/run", UID: os.Geteuid(), Ctl: func(ctx context.Context, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "systemctl", append([]string{"--no-ask-password"}, args...)...).CombinedOutput()
		s := strings.TrimSpace(string(out))
		if err != nil {
			return s, fmt.Errorf("systemctl: %v: %s", err, s)
		}
		return s, nil
	}}
}

// Supported: this computer runs systemd with one cgroup tree (v2).
func (h Host) Supported() bool {
	if _, err := os.Stat(filepath.Join(h.Run, "systemd", "system")); err != nil {
		return false
	}
	_, err := os.Stat(filepath.Join(h.Cgroup, "cgroup.controllers"))
	return err == nil
}

func (h Host) userSlice() string {
	u := strconv.Itoa(h.UID)
	return filepath.Join(h.Cgroup, "user.slice", "user-"+u+".slice", "user@"+u+".service", Slice)
}

// Read is what chat work takes, and its ceiling; false when there is neither slice. Each slice
// has a ceiling of its own: with one in either, it is the slice nearest to its own; with none,
// both together.
func (h Host) Read() (Usage, bool) {
	var all, fullest Usage
	found := false
	for _, dir := range []string{filepath.Join(h.Cgroup, Slice), h.userSlice()} {
		cur, err := readBytes(filepath.Join(dir, "memory.current"))
		if err != nil {
			continue
		}
		found = true
		// (what the kernel can drop at once isn't in the way of anything, as in MemAvailable)
		cur -= min(cur, statOf(filepath.Join(dir, "memory.stat"), "inactive_file"))
		all.Memory += cur
		most, _ := readBytes(filepath.Join(dir, "memory.max"))
		if most > 0 && (fullest.Max == 0 || float64(cur)/float64(most) > float64(fullest.Memory)/float64(fullest.Max)) {
			fullest = Usage{Memory: cur, Max: most}
		}
	}
	if fullest.Max > 0 {
		return fullest, true
	}
	return all, found
}

func readBytes(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64) // ("max" is an error: no limit)
}

func statOf(path, key string) uint64 {
	b, _ := os.ReadFile(path)
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, key+" "); ok {
			n, _ := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}

// Total is the computer's memory.
func (h Host) Total() uint64 {
	b, _ := os.ReadFile(filepath.Join(h.Proc, "meminfo"))
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
			n, _ := strconv.ParseUint(f[1], 10, 64)
			return n << 10
		}
	}
	return 0
}

// ProtectSelf lowers this process's OOM score as far as it may, never raises it, and gives the
// score it has then ("": it can't be read). What the process starts itself (git, the docker
// command) has the same score; chats' work sets its own. (Here and not in the service's file:
// an update replaces the program, never that file.)
func (h Host) ProtectSelf() string {
	p := filepath.Join(h.Proc, "self", "oom_score_adj")
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	now := strings.TrimSpace(string(b))
	has, err := strconv.Atoi(now)
	if err != nil {
		return ""
	}
	for _, s := range []int{rootScore, userScore} {
		if has <= s {
			break
		}
		if os.WriteFile(p, []byte(strconv.Itoa(s)), 0) == nil {
			return strconv.Itoa(s)
		}
	}
	return now
}

// systemMax is the system slice's ceiling as systemd has it (0: none), with or without chats in
// it. An error: systemd didn't say.
func (h Host) systemMax(ctx context.Context) (uint64, error) {
	out, err := h.Ctl(ctx, "show", "-p", "MemoryMax", "--value", Slice)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(out, 10, 64)
	if err != nil || n == 1<<64-1 { // ("infinity")
		return 0, nil
	}
	return n, nil
}

// NeedsSetup: the system slice has no ceiling that keeps the computer up, and this process may
// not set it.
func (h Host) NeedsSetup(ctx context.Context) bool {
	total := h.Total()
	if h.UID == 0 || total == 0 || !h.Supported() {
		return false
	}
	most, err := h.systemMax(ctx)
	return err == nil && !ceilingHolds(most, total)
}

func limits(most uint64, io bool) []string {
	// (no MemoryHigh: past it a runaway in a container crawls for minutes, unkilled, and every chat with it)
	out := []string{"MemoryHigh=infinity", "MemoryMax=" + strconv.FormatUint(most, 10), "CPUWeight=50"}
	if io { // (a user's systemd isn't given the io controller)
		out = append(out, "IOWeight=50")
	}
	return out
}

// Setup gives the system's slice its ceiling, now and at every boot (as root). memory: "auto" for
// what suits this computer, "" for that unless it has one already that holds.
func (h Host) Setup(ctx context.Context, out io.Writer, memory string) error {
	if h.UID != 0 {
		return errors.New("run it as root (sudo)")
	}
	if !h.Supported() {
		return errors.New("this computer has no systemd with cgroup v2: its chats can't be held to a share of its memory")
	}
	total := h.Total()
	if total == 0 {
		return errors.New("this computer's memory can't be read")
	}
	most := Budget(total)
	switch memory {
	case "auto":
	case "":
		if set, err := h.systemMax(ctx); err == nil && ceilingHolds(set, total) {
			most = set
		}
	default:
		var err error
		if most, err = ParseMemory(memory, total); err != nil {
			return err
		}
	}
	if _, err := h.Ctl(ctx, append([]string{"set-property", Slice}, limits(most, true)...)...); err != nil {
		return err
	}
	fmt.Fprintf(out, "chats here share at most %.1f of %.1f GB of memory (%s)\n", float64(most)/gib, float64(total)/gib, Slice)
	return nil
}

// Remove takes the system slice's limits off again (as root).
func (h Host) Remove(ctx context.Context) error {
	// (lifted first: revert only drops the settings' files, and a slice in use keeps its limits)
	if _, err := h.Ctl(ctx, "set-property", Slice, "MemoryHigh=infinity", "MemoryMax=infinity", "CPUWeight=", "IOWeight="); err != nil {
		return err
	}
	_, err := h.Ctl(ctx, "revert", Slice)
	return err
}

// ensure gives this process's slice its ceiling: root's is the system's (one set by hand is
// kept), another user's follows the system's.
func (h Host) ensure(ctx context.Context) error {
	total := h.Total()
	if total == 0 {
		return errors.New("this computer's memory can't be read")
	}
	most, err := h.systemMax(ctx)
	if err != nil {
		return err
	}
	if h.UID == 0 {
		if ceilingHolds(most, total) {
			return nil
		}
		return h.Setup(ctx, log.Writer(), "")
	}
	if !ceilingHolds(most, total) {
		most = Budget(total)
	}
	_, err = h.Ctl(ctx, append([]string{"--user", "set-property", "--runtime", Slice}, limits(most, false)...)...)
	return err
}

// Keep protects this process, sets its slice's ceiling and follows the system slice's until ctx
// ends. What can't be done is logged: chats run as before.
func (h Host) Keep(ctx context.Context) {
	if s := h.ProtectSelf(); s == "" {
		log.Print("memory: this process's OOM score can't be read")
	}
	if !h.Supported() {
		return
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	last, said := time.Time{}, ""
	for first := true; ; first = false {
		var at time.Time
		if fi, err := os.Stat(Changed); err == nil {
			at = fi.ModTime()
		}
		if first || !at.Equal(last) || said != "" {
			err := h.ensure(ctx)
			if err != nil && ctx.Err() == nil && err.Error() != said {
				log.Printf("memory: the ceiling for chats couldn't be set (trying again each minute): %v", err)
			}
			last, said = at, ""
			if err != nil {
				said = err.Error()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
