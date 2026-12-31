package chatvm

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
)

// The compose tier, the host's side (the engine itself: engine_linux.go). A machine without
// KVM runs it when its owner turns on "Docker without a VM" (SetNoVM): each chat's Docker is
// a rootless Docker of its own in a sandboxed system unit as the chats' user, inside
// RootlessKit's namespaces. The chat's folder is root's (0711): engine.json (its settings)
// and sock/ (root's, the egress proxy's and the registry cache's sockets, each its user's,
// 0600) are this process's; run/ (the engine's own: its agent's socket, logs) and data/
// (Docker's) are the chats' user's.

// noVMFile, in Dir, is the owner's "Docker without a VM" (kept across restarts: a machine
// agent knows it before the control plane says it again).
const noVMFile = "docker-no-vm"

// NoVM: the owner turned on Docker without a VM for this machine.
func (m *Manager) NoVM() bool {
	_, err := os.Lstat(filepath.Join(m.cfg.Dir, noVMFile))
	return err == nil
}

// SetNoVM turns Docker without a VM on or off, and probes again. Off, the chats' engines
// stop (their data is kept until their chat goes, or a VM starts for it); it returns how
// many stopped. On changes nothing that runs.
func (m *Manager) SetNoVM(ctx context.Context, on bool) (int, error) {
	p := filepath.Join(m.cfg.Dir, noVMFile)
	var err error
	if on {
		err = writeAtomic(p, []byte("on\n"), 0o600)
	} else if err = os.Remove(p); errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return 0, err
	}
	m.Recheck()
	if on { // (said again at every connection of a machine: a running engine stays, whatever a probe says now)
		return 0, nil
	}
	return m.stopEngines(ctx, "Docker without a VM was turned off for "+m.machine()), nil
}

// stopEngines stops the running compose engines (the tier went: the setting is off), with a
// line in each chat.
func (m *Manager) stopEngines(ctx context.Context, why string) int {
	// (the engines an earlier run left are taken over first: a machine told "off" as it
	// connects, before Run got to them, would leave them running with the setting off)
	m.adoptOnce.Do(func() { m.adopt(context.WithoutCancel(ctx)) })
	m.mu.Lock()
	var ts []string
	for t, v := range m.vms {
		if v.tier == TierCompose && v.state != Stopped && v.state != Failed {
			ts = append(ts, t)
		}
	}
	m.mu.Unlock()
	for _, t := range ts {
		_ = m.Stop(ctx, t, ByMachine)
		if m.cfg.Note != nil {
			m.cfg.Note(t, "Docker was stopped: "+why)
		}
	}
	return len(ts)
}

func tierOf(saved string) string {
	if saved == TierCompose {
		return TierCompose
	}
	return TierVM
}

// what the chat's Docker runs in, in the words of its errors.
func (v *vm) what() string {
	if v.tier == TierCompose {
		return "Docker's engine"
	}
	return "the VM"
}

func (m *Manager) imageWord() string {
	if m.compose.Load() {
		return "Docker's engine"
	}
	return "the VM image"
}

// bootEngine starts the chat's engine unit and waits for its agent.
func (m *Manager) bootEngine(ctx context.Context, v *vm, img string) (err error) {
	if os.Geteuid() != 0 || m.cfg.User == "" {
		return errors.New("Docker without a VM needs Switchboard installed as root")
	}
	dir := m.chatDir(v.thread)
	run, data, sock := filepath.Join(dir, "run"), filepath.Join(dir, "data"), filepath.Join(dir, "sock")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Lchown(dir, 0, 0); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o711); err != nil { // (its user goes through to run/ and data/)
		return err
	}
	// (a VM's leftovers, from when this machine ran VMs: its disk is of no use to an engine)
	for _, p := range []string{"disk.qcow2", "seed.img", "spec.json"} {
		if err := os.Remove(filepath.Join(dir, p)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, d := range []string{run, data} {
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if fi, err := os.Lstat(d); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s isn't a folder", d)
		}
		if err := os.Lchown(d, v.owner.UID, v.owner.GID); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(sock); err != nil {
		return err
	}
	if err := os.Mkdir(sock, 0o711); err != nil {
		return err
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	m.mu.Lock()
	v.token, v.tier, v.cid = fmt.Sprintf("%x", token), TierCompose, 0
	m.mu.Unlock()
	if err := m.relisten(v); err != nil {
		return err
	}
	unit := m.UnitName(v.thread)
	defer func() {
		if err != nil {
			_ = m.units.Stop(context.WithoutCancel(ctx), unit)
			m.closeLns(v)
		}
	}()
	spec := EngineSpec{Token: v.token, Bin: "/sbvm/engine", Program: "/sbvm/swbctl", Chat: "/sbvm/chat",
		Egress: "/sbvm/chat/sock/egress.sock", Mirror: "/sbvm/chat/sock/mirror.sock"}
	b, _ := json.Marshal(spec)
	if err := writeAtomic(filepath.Join(dir, "engine.json"), b, 0o644); err != nil {
		return err
	}
	if err := m.save(v); err != nil {
		return err
	}
	us := m.engineUnit(v, img)
	if err := checkEngineUnit(us); err != nil {
		return err
	}
	_ = m.units.Stop(ctx, unit) // (a failed one's leftovers)
	if err := m.units.Start(ctx, unit, us); err != nil {
		return err
	}
	if err := m.waitGuest(ctx, v, unit); err != nil {
		return err
	}
	m.mu.Lock()
	v.cgroup = unitCgroup(ctx, m.units, unit)
	m.mu.Unlock()
	m.measureDisk(v)
	return nil
}

// engineUnit is the engine's unit: as the chats' user, its memory and CPUs a VM's, the
// engine's programs and swbctl read-only, its chat's folder and workspace, and the data
// folders (every chat's) hidden.
func (m *Manager) engineUnit(v *vm, img string) UnitSpec {
	binds := [][2]string{{m.chatDir(v.thread), "/sbvm/chat"}, {v.work, "/work"}}
	var hide []string // (each folder once: none inside another, none a bound one: the binding hides what was there)
	for _, h := range append(append(hostFolders(), m.cfg.Hide...), m.cfg.Dir) {
		h = filepath.Clean(h)
		if slices.ContainsFunc(binds, func(b [2]string) bool { return b[1] == h }) {
			continue
		}
		if !slices.ContainsFunc(hide, func(o string) bool { return o == h || strings.HasPrefix(h, o+"/") }) {
			hide = slices.DeleteFunc(hide, func(o string) bool { return strings.HasPrefix(o, h+"/") })
			hide = append(hide, h)
		}
	}
	return UnitSpec{
		Engine: true,
		Argv:   []string{"/sbvm/swbctl", "vm", "engine", "/sbvm/chat/engine.json"},
		User:   m.cfg.User, Group: m.cfg.Group,
		MemoryMax: int64(m.cfg.MemMB) << 20, CPUQuotaPct: 100 * m.cfg.CPUs,
		ROBinds: [][2]string{{filepath.Join(img, "engine"), "/sbvm/engine"}, {m.cfg.Program, "/sbvm/swbctl"}},
		Binds:   binds,
		Hide:    hide,
	}
}

// engineKeeps are the machine's top folders an engine's unit keeps in sight: the system's
// programs and settings (read-only: RootlessKit, newuidmap, ip and iptables are the
// machine's, with /etc's users, subordinate ids and certificates), and the ones the unit
// gives it its own of (/dev, /proc, /sys, /run, /tmp) or takes away by itself (the home
// folders). Every other top folder (/var, /srv, /opt, /mnt, /media, /boot, a /data of the
// owner's…) is hidden: what the machine's users may read there is none of a chat's business.
var engineKeeps = []string{"bin", "sbin", "lib", "lib32", "lib64", "libx32", "usr", "etc", "nix", "gnu",
	"dev", "proc", "sys", "run", "tmp", "home", "root"}

// rootFolders lists the machine's top folders (tests: their own).
var rootFolders = func() []string {
	ents, _ := os.ReadDir("/")
	var out []string
	for _, e := range ents {
		if e.IsDir() { // (a link, as /bin on most systems, is its target's folder: kept or hidden there)
			out = append(out, e.Name())
		}
	}
	return out
}

// hostFolders are the machine's top folders an engine doesn't see (engineKeeps has the rest).
func hostFolders() []string {
	var out []string
	for _, n := range rootFolders() {
		if !slices.Contains(engineKeeps, n) {
			out = append(out, "/"+n)
		}
	}
	return out
}

// unitPathRe: a path systemd-run takes as it is in a unit's property (no space, colon,
// quote or backslash to read as something else).
var unitPathRe = regexp.MustCompile(`^/[A-Za-z0-9._+@=,/-]*$`)

// checkEngineUnit refuses a unit whose folders can't be said to systemd as they are: one that
// would be hidden, or bound, under another name isn't started.
func checkEngineUnit(s UnitSpec) error {
	paths := slices.Clone(s.Hide)
	for _, b := range append(slices.Clone(s.Binds), s.ROBinds...) {
		paths = append(paths, b[0], b[1])
	}
	for _, p := range paths {
		if !unitPathRe.MatchString(p) {
			return fmt.Errorf("Docker without a VM can't run here: the folder %q has a character its unit can't name (a space, a colon, a quote…)", p)
		}
	}
	return nil
}

// relisten listens on the chat's egress and registry cache sockets (sock/), for its engine:
// whatever connects there is that chat's.
func (m *Manager) relisten(v *vm) error {
	m.closeLns(v)
	dir := filepath.Join(m.chatDir(v.thread), "sock")
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("the chat's socket folder isn't there")
	}
	var lns []net.Listener
	for _, s := range []struct {
		name string
		h    http.Handler
		max  int
	}{{"egress.sock", m.egressHandler(), maxEgress}, {"mirror.sock", m.mirror, maxMirror}} {
		p := filepath.Join(dir, s.name)
		_ = os.Remove(p)
		ln, err := net.Listen("unix", p)
		if err != nil {
			for _, l := range lns {
				l.Close()
			}
			return err
		}
		lns = append(lns, ln)
		err = os.Chmod(p, 0o600)
		if err == nil && os.Geteuid() == 0 {
			err = os.Lchown(p, v.owner.UID, v.owner.GID)
		}
		if err != nil {
			for _, l := range lns {
				l.Close()
			}
			return err
		}
		thread := v.thread
		srv := &http.Server{Handler: s.h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute,
			ConnContext: func(ctx context.Context, _ net.Conn) context.Context { return context.WithValue(ctx, ctxKey{}, thread) },
			ErrorLog:    log.New(io.Discard, "", 0)}
		go func() { _ = srv.Serve(limitListener{ln, make(chan struct{}, s.max)}) }()
	}
	m.mu.Lock()
	v.lns = lns
	m.mu.Unlock()
	return nil
}

func (m *Manager) closeLns(v *vm) {
	m.mu.Lock()
	lns := v.lns
	v.lns = nil
	m.mu.Unlock()
	for _, l := range lns {
		l.Close()
	}
}

// dialEngine reaches the chat's engine agent (run/agent.sock). run/ is the chats' user's, so
// the socket there could be a link to anything: what answers must be that user's process in
// this chat's unit, or nothing is written to it (the token included).
func (m *Manager) dialEngine(ctx context.Context, v *vm) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(m.chatDir(v.thread), "run", "agent.sock"))
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	uid := v.owner.UID
	m.mu.Unlock()
	if err := enginePeerCheck(c, uid, m.UnitName(v.thread)); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// enginePeerCheck: the peer is uid's, in the unit's control group (tests: their own).
var enginePeerCheck = func(c net.Conn, uid int, unit string) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) { cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if int(cred.Uid) != uid {
		return fmt.Errorf("the engine's socket answers as uid %d, not the chat's", cred.Uid)
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(int(cred.Pid)) + "/cgroup")
	if err != nil || !inUnit(string(b), unit) {
		return errors.New("the engine's socket answers from outside the chat's unit")
	}
	return nil
}

// inUnit: a process whose /proc/<pid>/cgroup reads so runs in the unit (a system unit: its
// control group is the chats' slice's, or system.slice's when an older build started it). The path starts with the unit's group: an engine names
// the groups below its own, and one named as another chat's unit there isn't that unit.
func inUnit(procCgroup, unit string) bool {
	for _, l := range strings.Split(procCgroup, "\n") {
		if p, ok := strings.CutPrefix(l, "0::"); ok {
			for _, slice := range []string{hostlimit.Slice, "system.slice"} {
				own := "/" + slice + "/" + unit + ".service"
				if p == own || strings.HasPrefix(p, own+"/") {
					return true
				}
			}
			return false
		}
	}
	return false
}

// measureDisk measures a compose engine's data folder (its DiskOwn): its files' blocks, each
// file once (image layers share theirs through hard links).
func (m *Manager) measureDisk(v *vm) {
	m.mu.Lock()
	compose := v.tier == TierCompose
	m.mu.Unlock()
	if !compose {
		return
	}
	n := dirUsage(filepath.Join(m.chatDir(v.thread), "data"), time.Now().Add(diskWalkMax))
	m.mu.Lock()
	v.disk, v.diskAt = n, time.Now()
	m.mu.Unlock()
}

// diskWalkMax is how long one measuring of an engine's data may take: the folder is the
// chat's to fill (a million small files), and a walk without end would hold up whoever waits
// for it. Cut short, the figure is what was counted by then.
const diskWalkMax = 10 * time.Second

func dirUsage(root string, until time.Time) int64 {
	var n int64
	var files int
	seen := map[[2]uint64]bool{}
	_ = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if files++; files%1024 == 0 && time.Now().After(until) {
			return filepath.SkipAll
		}
		if err != nil {
			return nil
		}
		fi, err := e.Info()
		if err != nil {
			return nil
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if st.Nlink > 1 && !e.IsDir() {
			k := [2]uint64{st.Dev, st.Ino}
			if seen[k] {
				return nil
			}
			seen[k] = true
		}
		n += st.Blocks * 512
		return nil
	})
	return n
}

// limitListener drops connections past max at once (as a VM's are: an engine can't hold this
// process's descriptors and goroutines without end).
type limitListener struct {
	net.Listener
	sem chan struct{}
}

func (l limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.sem <- struct{}{}:
			return &limitConn{Conn: c, release: func() { <-l.sem }}, nil
		default:
			c.Close()
		}
	}
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	c.once.Do(c.release)
	return c.Conn.Close()
}
