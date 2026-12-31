package chatvm

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/vsock"
)

// Docker for agents: each chat that runs `docker` gets a small VM of its own (no network
// device; its pulls and its containers' traffic go through the chat's egress proxy over
// vsock), started by its first Docker call and stopped when idle or with its chat. The
// Manager runs them on one machine: the server's own chats or a machine agent's.
//
// On the host, per chat: <Dir>/chats/<thread>/ (this process's, with the launch spec and the
// seed; the disk file and run/ in it are the chat's user's) and <Dir>/state/<thread>.json (this process's: the VM's vsock id and token); the
// chat's socket folder gets docker.sock. Machine-wide: <Dir>/images/<id>/ (the guest image)
// and <Dir>/pub/ (mounted read-only in every chat container at /sb/docker: the Docker
// command, and the shims that get Docker ready on first use).

// Resource states (as core.Resource's).
const (
	Preparing = "preparing"
	Starting  = "starting"
	Running   = "running"
	Stopping  = "stopping"
	Stopped   = "stopped"
	Failed    = "failed"
)

// Who stopped a VM.
const (
	ByIdle    = "idle"
	ByChat    = "chat"
	ByUser    = "user"
	ByAgent   = "agent"
	ByMachine = "machine"
	ByError   = "error"
)

const (
	agentPort       = 1024 // the guest agent's vsock port
	diskSize        = 256 << 30
	maxPorts        = 64               // published ports a VM's status lists
	maxConns        = 128              // connections at once on one chat's docker.sock
	maxEgress       = 512              // connections at once from one VM to its chat's egress proxy
	maxMirror       = 64               // and to the registry cache
	maxReason       = 200              // characters of a guest's own words in a reason
	tickParallel    = 8                // guests asked for their stats at once
	prepareWait     = 10 * time.Minute // a Docker call waits this long for a preparation, then says to run it again
	bootTimeout     = 90 * time.Second
	failPause       = 10 * time.Second // a failed start stands this long before a call starts it again
	statsEvery      = 10 * time.Second
	stopGrace       = 10 * time.Second
	defaultIdle     = 10 * time.Minute
	defaultUnserved = 30 * time.Minute
	defaultMemMB    = 20 << 10
	minMemMB        = 4 << 10
)

// BuildSpec is one build of the guest image: its definition's folder (Context), the stage to
// build (Target: "" the VM's), the folder that gets guest.tar (Out), and whether none of the build cache is used (NoCache: a build
// from the cache gave a damaged image, or the last build failed).
type BuildSpec struct {
	Context, Target, Out string
	NoCache              bool
}

// Owner is who a chat's files and VM run as.
type Owner struct{ UID, GID int }

// Config is a Manager's.
type Config struct {
	Dir     string // where the VMs' files go (0700, this process's)
	Program string // this program (the launcher and the guest agent: swbctl)
	Units   Units  // nil: systemd's
	// User and Group name the chats' user for the units (system units, as root); SubUID and
	// SubGID start its 65535 subordinate ids (0: guest users other than root can't own files
	// in /work).
	User, Group    string
	SubUID, SubGID int
	MemMB, CPUs    int           // each VM's (0: the defaults, within the machine's)
	IdleAfter      time.Duration // 0: 10 minutes
	// UnservedAfter is how long a VM with containers running outlives its chat's socket (0: 30
	// minutes, as long as a chat's restart may take: its new container serves it again)
	UnservedAfter time.Duration
	Machine       string // this machine's name, in the words agents see
	// Egress is a chat's egress proxy (the one its container uses): the VM's only way out.
	Egress func(thread string) http.Handler
	// Changed is told of every change of a VM (its status), and Gone of one whose disk went.
	Changed func(Status)
	Gone    func(thread string)
	// Note is a line for a chat's transcript (resource_note).
	Note func(thread, text string)
	// Build builds the guest image (Docker's build, on this machine) as spec says (Target
	// "sbvm-engine" is the compose tier's). Lines of its output go to progress.
	Build func(ctx context.Context, spec BuildSpec, progress func(line string)) error
	// Hide are folders the compose tier's engines don't see (the data folder of the server or
	// machine agent: other chats' workspaces, which are the same user's); Dir is always hidden.
	Hide []string
	// Dial reaches a guest's agent (nil: over vsock; tests give their fake guests')
	Dial func(ctx context.Context, cid, port uint32) (net.Conn, error)
	// Memory measures a control group (nil: really).
	Memory func(cgroup string) int64
}

// Status is one chat's VM as the resource lists show it.
type Status struct {
	Thread, Project     string
	Tier                string // TierVM or TierCompose
	State, Reason, By   string
	Progress            *Progress
	StartedAt, LastUsed time.Time
	StoppedAt           time.Time
	MemUsed, MemLimit   int64
	CPUs                int
	DiskOwn             int64
	Containers          int
	Ports               []uint16
	IdleAfter           time.Duration
	IdleAt              time.Time // when the idle rule stops it (zero: not while something runs)
}

// Progress is a preparation's step.
type Progress struct {
	Step, Text  string
	Done, Total int64
	Unit        string
	Steps       []string
	Took        map[string]int64
}

type vm struct {
	thread, project, work string
	owner                 Owner
	sock                  string // the chat's docker.sock ("" while no chat serves it)
	ln                    net.Listener
	state, reason, by     string
	progress              *Progress
	cid                   uint32
	token                 string
	started, used, ended  time.Time
	conns                 int
	called                time.Time // its last Docker call (used also counts its containers running)
	turnEnd               time.Time // when its chat's turn ended (zero: mid-turn, or not told: SetTurn)
	stats                 GuestStats
	statsAt               time.Time
	cgroup                string
	tier                  string         // what it runs as: TierVM, or TierCompose (an engine unit)
	lns                   []net.Listener // a compose engine's egress and registry cache sockets
	disk                  int64          // a compose engine's data folder (DiskOwn), measured at diskAt
	diskAt                time.Time
	boot                  chan struct{}      // closed when a start in progress ends
	cancelStart           context.CancelFunc // ends the start in progress (a Stop while it prepares)
	stopBy                string             // who stopped the start in progress
	stopWhy               string             // and why, when told ("": the reason stopBy gives)
	bootErr               error
	startFailed           time.Time // when its last start failed (a crash after a start isn't one)
}

// Manager runs the chats' VMs on this machine.
type Manager struct {
	cfg      Config
	units    Units
	unitPre  string // its units' names: sb-vm-<its folder's tag>-<thread>
	mu       sync.Mutex
	vms      map[string]*vm
	egressLn *vsock.Listener
	egress   uint32
	// the registry cache (mirror.go) and its vsock port
	mirror     *mirror
	mirrorLn   *vsock.Listener
	mirrorPort uint32
	prep       *prepJob
	scratch    bool // (the last build failed: the next one is built from scratch)
	cap        Capability
	capAt      time.Time
	compose    atomic.Bool // the capability says compose: images and starts are the engine's
	closed     chan struct{}
	adoptOnce  sync.Once   // (adopt runs before the first start: a start stops what its unit name still runs)
	egressConn connLimiter // connections at once per VM on the egress port, and on the cache's
	mirrorConn connLimiter
	// dial reaches a guest's agent (vsock; tests: their fake guests)
	dial func(ctx context.Context, cid, port uint32) (net.Conn, error)
}

// New makes a Manager; Run starts its loops.
func New(cfg Config) (*Manager, error) {
	if cfg.IdleAfter == 0 {
		cfg.IdleAfter = defaultIdle
	}
	if cfg.UnservedAfter == 0 {
		cfg.UnservedAfter = max(defaultUnserved, cfg.IdleAfter)
	}
	cfg.MemMB, cfg.CPUs = vmSize(cfg.MemMB, cfg.CPUs)
	if cfg.Units == nil {
		cfg.Units = systemdUnits{user: os.Geteuid() != 0}
	}
	for _, d := range []string{cfg.Dir, filepath.Join(cfg.Dir, "chats"), filepath.Join(cfg.Dir, "state"), filepath.Join(cfg.Dir, "images")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	sum := sha256.Sum256([]byte(filepath.Clean(cfg.Dir)))
	m := &Manager{cfg: cfg, units: cfg.Units, vms: map[string]*vm{}, closed: make(chan struct{}), dial: cfg.Dial,
		unitPre: unitPrefix + hex.EncodeToString(sum[:3]) + "-"}
	m.egressConn, m.mirrorConn = connLimiter{max: maxEgress}, connLimiter{max: maxMirror}
	m.mirror = newMirror(m)
	// (a build a crash or a kill left half done: nothing builds before New returns)
	if ents, err := os.ReadDir(filepath.Join(cfg.Dir, "images")); err == nil {
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".build-") {
				_ = os.RemoveAll(filepath.Join(cfg.Dir, "images", e.Name()))
			}
		}
	}
	if m.dial == nil {
		m.dial = func(ctx context.Context, cid, port uint32) (net.Conn, error) { return vsock.Dial(ctx, cid, port) }
	}
	if err := m.writePub(); err != nil {
		return nil, err
	}
	return m, nil
}

// PubDir is the folder chat containers mount read-only at /sb/docker.
func (m *Manager) PubDir() string { return filepath.Join(m.cfg.Dir, "pub") }

// IdleAfter is the idle rule's time.
func (m *Manager) IdleAfter() time.Duration { return m.cfg.IdleAfter }

// vmSize: 20 GB and 6 CPUs, or what a smaller machine allows (at least 4 GB).
func vmSize(memMB, cpus int) (int, int) {
	if memMB <= 0 {
		memMB = defaultMemMB
		if total := hostMemMB(); total > 0 && total*3/4 < memMB {
			memMB = total * 3 / 4
		}
	}
	memMB = max(memMB, minMemMB)
	if cpus <= 0 {
		cpus = min(6, numCPU())
	}
	return memMB, cpus
}

// Run serves the VMs' egress and stops idle ones, until ctx ends. It adopts the VMs a
// previous run left running (their state files), and stops units nothing knows.
func (m *Manager) Run(ctx context.Context) {
	if err := m.listenEgress(); err != nil {
		log.Printf("docker for agents: egress: %v", err)
	}
	m.mirror.start() // (before it serves: a part a fetch writes isn't an earlier run's)
	if err := m.listenMirror(); err != nil {
		log.Printf("docker for agents: registry cache: %v", err)
	}
	go m.mirror.loop(ctx)
	m.adoptOnce.Do(func() { m.adopt(ctx) })
	t := time.NewTicker(statsEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			close(m.closed)
			if m.mirrorLn != nil {
				m.mirrorLn.Close()
			}
			if m.egressLn != nil {
				m.egressLn.Close()
			}
			return
		case <-t.C:
			m.tick(ctx)
		}
	}
}

// ---------- state files ----------

type savedVM struct {
	Thread, Project, Work string
	UID, GID              int
	CID                   uint32
	Token                 string
	Started               time.Time
	Tier                  string `json:",omitempty"` // "": TierVM
}

var threadRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validThread(t string) bool { return threadRe.MatchString(t) }

func (m *Manager) chatDir(t string) string   { return filepath.Join(m.cfg.Dir, "chats", t) }
func (m *Manager) statePath(t string) string { return filepath.Join(m.cfg.Dir, "state", t+".json") }

// stopPath marks when a chat's resource stopped: its state file's time is its start's, and
// a restart reads the stop from here (a later start's state file outdates it).
func (m *Manager) stopPath(t string) string { return filepath.Join(m.cfg.Dir, "state", t+".stopped") }

func (m *Manager) markStopped(t string) {
	j, err := os.Stat(m.statePath(t))
	if err != nil {
		return
	}
	if s, err := os.Stat(m.stopPath(t)); err == nil && !s.ModTime().Before(j.ModTime()) {
		return // (stopped since its start already: the first stop counts)
	}
	_ = os.WriteFile(m.stopPath(t), nil, 0o600)
}

// stoppedAt: when an adopted stopped resource stopped; now when nothing saw it stop.
func (m *Manager) stoppedAt(t string) time.Time {
	j, jerr := os.Stat(m.statePath(t))
	s, serr := os.Stat(m.stopPath(t))
	if jerr == nil && serr == nil && !s.ModTime().Before(j.ModTime()) {
		return s.ModTime()
	}
	return time.Now()
}

// UnitName is the unit of a chat's VM. Its prefix names this manager's folder: servers and
// machine agents sharing one computer's systemd (a test server beside a machine agent) each
// keep to their own units.
func (m *Manager) UnitName(t string) string { return m.unitPre + t }

func (m *Manager) save(v *vm) error {
	b, _ := json.Marshal(savedVM{Thread: v.thread, Project: v.project, Work: v.work, UID: v.owner.UID, GID: v.owner.GID, CID: v.cid, Token: v.token, Started: v.started, Tier: v.tier})
	tmp := m.statePath(v.thread) + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath(v.thread))
}

// adopt takes over the VMs still running from before (an agent restart or update), and
// stops units of chats this machine has no state for.
func (m *Manager) adopt(ctx context.Context) {
	names, err := m.units.List(ctx)
	if err != nil {
		log.Printf("docker for agents: units: %v", err)
	}
	for _, n := range names {
		t, mine := strings.CutPrefix(n, m.unitPre)
		if !mine { // (another server's or agent's on this computer)
			continue
		}
		b, err := os.ReadFile(m.statePath(t))
		var s savedVM
		if err != nil || json.Unmarshal(b, &s) != nil || s.Thread != t {
			log.Printf("docker for agents: stopping %s (no chat of it here)", n)
			_ = m.units.Stop(ctx, n)
			continue
		}
		if ok, _ := m.units.Active(ctx, n); !ok {
			continue
		}
		cg := unitCgroup(ctx, m.units, n)
		m.mu.Lock()
		v := m.vmLocked(t)
		if v.boot != nil || v.state != Stopped { // (started since: it is this run's)
			m.mu.Unlock()
			continue
		}
		v.cid, v.token, v.started, v.used, v.cgroup = s.CID, s.Token, s.Started, time.Now(), cg
		if v.ln == nil { // (a chat attached already keeps what it said)
			v.project, v.work, v.owner = s.Project, s.Work, Owner{s.UID, s.GID}
		}
		v.state, v.tier = Running, tierOf(s.Tier)
		m.mu.Unlock()
		if v.tier == TierCompose { // (its egress and registry cache sockets, again: they were this process's)
			if err := m.relisten(v); err != nil {
				log.Printf("docker for agents: %s: %v", n, err)
			}
		}
		m.changed(v)
	}
	// the stopped ones with a disk: listed as stopped
	ents, _ := os.ReadDir(filepath.Join(m.cfg.Dir, "state"))
	for _, e := range ents {
		t, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validThread(t) {
			continue
		}
		m.mu.Lock()
		if _, there := m.vms[t]; !there {
			var s savedVM
			if b, err := os.ReadFile(m.statePath(t)); err == nil && json.Unmarshal(b, &s) == nil {
				v := m.vmLocked(t)
				v.project, v.work, v.owner, v.cid, v.token = s.Project, s.Work, Owner{s.UID, s.GID}, s.CID, s.Token
				v.state, v.by, v.progress, v.tier = Stopped, ByMachine, nil, tierOf(s.Tier)
				v.ended = m.stoppedAt(t)
			}
		}
		m.mu.Unlock()
	}
}

func (m *Manager) vmLocked(t string) *vm {
	v := m.vms[t]
	if v == nil {
		v = &vm{thread: t, state: Stopped}
		m.vms[t] = v
	}
	return v
}

// ---------- the chat's socket ----------

// Attach serves docker.sock in a chat's socket folder (sockDir, which its container mounts
// at /sb/sock): its first Docker call starts the chat's VM. work is the chat's workspace
// (shared with the VM at the same path the chat sees it: /work), owner who the chat runs as.
// ErrRootChat: a chat that runs as root gets no Docker VM (Attach).
var ErrRootChat = errors.New("the chat runs as root: no Docker for it")

// runningAsRoot: this program runs as root (tests pretend).
var runningAsRoot = func() bool { return os.Geteuid() == 0 }

func (m *Manager) Attach(thread, project, sockDir, work string, owner Owner) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	if runningAsRoot() && owner.UID == 0 {
		// a chat that still runs as root (its project's older chats do: the hand-over to the
		// chats' user waits for them): its /work is root's, which a VM never gets to write as
		if m.cfg.Note != nil {
			m.cfg.Note(thread, "This chat runs as root because its project's older chats still do, so it has no Docker. Chats of the project started once those stop have it.")
		}
		return ErrRootChat
	}
	path := filepath.Join(sockDir, "docker.sock")
	// One step under the lock, so two attaches of a chat can't cross: a listener's close
	// removes its path by name, which crossed would be the other's new file. (A socket still
	// served goes first for the same reason.)
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.vms[thread]; v != nil && v.ln != nil {
		v.ln.Close()
		v.ln = nil
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Lchown(path, owner.UID, owner.GID); err != nil {
			ln.Close()
			return err
		}
	}
	v := m.vmLocked(thread)
	v.ln, v.sock, v.project, v.work, v.owner = ln, path, project, work, owner
	go m.accept(v, ln)
	return nil
}

// Release stops serving a chat's socket and leaves its VM to the idle rule: the chat's
// container is being made again (a restart on a new image or runner), and Attach serves the
// new one's socket.
func (m *Manager) Release(thread string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.vms[thread]; v != nil && v.ln != nil {
		v.ln.Close()
		v.ln = nil
		v.used = time.Now() // (its time without a chat from here: tickOne)
	}
}

// Serves says whether the chat's docker.sock is served (Attach, until a Release or Detach).
func (m *Manager) Serves(thread string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.vms[thread]
	return v != nil && v.ln != nil
}

// Detach stops serving a chat's socket and stops its VM (the chat stopped; its disk is
// kept).
func (m *Manager) Detach(ctx context.Context, thread, by string) {
	m.DetachWhy(ctx, thread, by, "")
}

// DetachWhy is Detach with the reason told ("": the one by gives): the project turned its
// Docker off (SwitchedOffReason).
func (m *Manager) DetachWhy(ctx context.Context, thread, by, why string) {
	m.mu.Lock()
	v := m.vms[thread]
	if v != nil && v.ln != nil {
		v.ln.Close()
		v.ln = nil
	}
	m.mu.Unlock()
	if v != nil {
		_ = m.StopWhy(ctx, thread, by, why)
	}
}

// SwitchedOffReason is why a chat's Docker stopped when its project's Docker for agents switch
// was turned off (by: user, as the switch is the user's; the reason tells it from the user's
// own Stop, "you stopped it").
const SwitchedOffReason = "Docker for agents was turned off for this project"

// WhySwitchedOff is SwitchedOffReason's name in a machine's "resource" command (`why`): a
// machine takes the reason's name, never its words, from the control plane.
const WhySwitchedOff = "switch_off"

// StopReasonOf is the reason a named why stands for ("": none, the one `by` gives).
func StopReasonOf(why string) string {
	if why == WhySwitchedOff {
		return SwitchedOffReason
	}
	return ""
}

// Unserve stops serving a chat's socket, at once (its container went by itself);
// StopUnserved then stops its VM unless a chat serves it again by then: a chat started anew
// in between keeps the socket and the VM it was just given.
func (m *Manager) Unserve(thread string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.vms[thread]; v != nil && v.ln != nil {
		v.ln.Close()
		v.ln = nil
	}
}

// StopUnserved: see Unserve.
func (m *Manager) StopUnserved(ctx context.Context, thread, by string) error {
	return m.stop(ctx, thread, by, "", func(v *vm) bool { return v.ln == nil })
}

func (m *Manager) accept(v *vm, ln net.Listener) {
	sem := make(chan struct{}, maxConns) // (a chat can't hold this process's resources without end)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = c.SetWriteDeadline(time.Now().Add(time.Second))
			httpError(c, http.StatusServiceUnavailable, fmt.Sprintf("too many Docker connections at once (%d): end some, then run the command again", maxConns))
			c.Close()
			continue
		}
		go func() {
			defer func() { <-sem }()
			m.serveConn(v, c)
		}()
	}
}

// maxOwnRequest bounds a request to Switchboard's own calls on a chat's socket.
const maxOwnRequest = 64 << 10

// headLimit reads at most left bytes until lifted, then without limit.
type headLimit struct {
	r      io.Reader
	left   int64
	lifted bool
}

func (h *headLimit) lift() { h.lifted = true }

func (h *headLimit) Read(b []byte) (int, error) {
	if h.lifted {
		return h.r.Read(b)
	}
	if h.left <= 0 {
		return 0, errors.New("request too long")
	}
	if int64(len(b)) > h.left {
		b = b[:h.left]
	}
	n, err := h.r.Read(b)
	h.left -= int64(n)
	return n, err
}

// httpError answers a Docker client with Docker's error shape, which it prints as it is.
func httpError(c net.Conn, code int, msg string) {
	b, _ := json.Marshal(map[string]string{"message": msg})
	fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", code, http.StatusText(code), len(b), b)
}

// prepPath is the shims' call: get Docker ready, with its steps as lines of text.
const prepPath = "/_switchboard/prepare"

// The runner's calls (runner/dockerports.ts): the ports the VM's containers publish (it
// listens on each in the chat's container), and a connection to one.
const (
	portsPath = "/_switchboard/ports" // GET ?known=<ports, comma-separated>: answers when they differ (or after portsWait)
	portPath  = "/_switchboard/port/" // CONNECT <port>: then the connection itself
	portsWait = 50 * time.Second
)

// livePorts is the ports v's containers publish now (no VM running: none), from its stats
// at most a couple of seconds old.
func (m *Manager) livePorts(v *vm) []uint16 {
	m.mu.Lock()
	running, fresh := v.state == Running, time.Since(v.statsAt) < 2*time.Second
	ports := slices.Clone(v.stats.Ports)
	m.mu.Unlock()
	if !running {
		return []uint16{}
	}
	if !fresh {
		if st, err := m.guestStats(v); err == nil {
			m.mu.Lock()
			v.stats, v.statsAt = st, time.Now()
			m.mu.Unlock()
			ports = slices.Clone(st.Ports)
		}
	}
	slices.Sort(ports)
	if ports == nil {
		ports = []uint16{}
	}
	return ports
}

func (m *Manager) servePorts(v *vm, c net.Conn, br *bufio.Reader, head *headLimit) {
	req, err := http.ReadRequest(br)
	head.lift()
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		return
	}
	var known []uint16
	for _, f := range strings.Split(req.URL.Query().Get("known"), ",") {
		if n, err := strconv.ParseUint(f, 10, 16); err == nil {
			known = append(known, uint16(n))
		}
	}
	slices.Sort(known)
	gone := make(chan struct{}) // (the runner hung up: stop asking)
	go func() {
		_, _ = br.ReadByte()
		close(gone)
	}()
	ports := m.livePorts(v)
	for end := time.Now().Add(portsWait); slices.Equal(ports, known) && time.Now().Before(end); ports = m.livePorts(v) {
		select {
		case <-gone:
			return
		case <-m.closed:
			return
		case <-time.After(2 * time.Second):
		}
	}
	b, _ := json.Marshal(map[string][]uint16{"ports": ports})
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(b), b)
}

// servePort connects the chat to a port the VM's containers publish (only those, and only
// while the VM runs: a connection doesn't start it). It counts as use while it lasts.
func (m *Manager) servePort(v *vm, c net.Conn, br *bufio.Reader, head *headLimit) {
	req, err := http.ReadRequest(br)
	head.lift()
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		return
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(req.RequestURI, portPath), 10, 16)
	m.mu.Lock()
	ok := err == nil && v.state == Running && slices.Contains(v.stats.Ports, uint16(n))
	m.mu.Unlock()
	if !ok && err == nil { // (a VM adopted after a restart has no stats yet, an old list lacks a new port: asked again)
		ok = slices.Contains(m.livePorts(v), uint16(n))
	}
	if !ok {
		fmt.Fprintf(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	m.use(v, +1)
	defer m.use(v, -1)
	g, err := m.dialGuest(v, "dial "+strconv.FormatUint(n, 10))
	if err != nil {
		fmt.Fprintf(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		g.Close()
		return
	}
	splice(c, g, br, nil)
}

func (m *Manager) serveConn(v *vm, c net.Conn) {
	defer c.Close()
	// (Switchboard's own calls are read here, by this process: their request is bounded. The
	// chat writes it, and a request's lines have no limit of their own.)
	head := &headLimit{r: c, left: maxOwnRequest}
	br := bufio.NewReaderSize(head, 4096)
	_ = c.SetReadDeadline(time.Now().Add(time.Minute))
	first, err := br.Peek(len("GET " + prepPath))
	if err != nil {
		return
	}
	switch {
	case string(first) == "GET "+prepPath:
		m.servePrepare(v, c, br, head) // (its request read under the deadline above)
		return
	case strings.HasPrefix(string(first), "GET "+portsPath):
		m.servePorts(v, c, br, head)
		return
	case strings.HasPrefix("CONNECT "+portPath, string(first)): // (the peek is shorter than the path)
		m.servePort(v, c, br, head)
		return
	}
	head.lift() // (Docker's own stream from here: relayed, never held)
	_ = c.SetReadDeadline(time.Time{})
	m.use(v, +1)
	defer m.use(v, -1)
	ctx, cancel := context.WithTimeout(context.Background(), prepareWait)
	err = m.ensure(ctx, v)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) { // (the preparation goes on)
		err = fmt.Errorf("Docker is still being prepared on %s (its VM image is built once per machine): run the command again to keep waiting", m.machine())
	}
	if err != nil {
		code := http.StatusServiceUnavailable
		httpError(c, code, err.Error())
		return
	}
	g, err := m.dialGuest(v, "docker")
	if err != nil {
		httpError(c, http.StatusServiceUnavailable, "Docker's VM doesn't answer: "+err.Error())
		return
	}
	splice(c, g, br, nil)
}

// servePrepare answers the shims' first call: the steps as they happen, then "ready" or
// "failed: <why>" (or, after prepareWait, "waiting").
func (m *Manager) servePrepare(v *vm, c net.Conn, br *bufio.Reader, head *headLimit) {
	_, err := http.ReadRequest(br)
	head.lift()
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		return
	}
	fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\n")
	m.use(v, +1)
	defer m.use(v, -1)
	ctx, cancel := context.WithTimeout(context.Background(), prepareWait)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.ensure(ctx, v) }()
	last := ""
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			switch {
			case err == nil:
				fmt.Fprintln(c, "ready")
			case errors.Is(err, context.DeadlineExceeded):
				fmt.Fprintln(c, "waiting: Docker is still being prepared on "+m.machine()+"; run the command again to keep waiting")
			default:
				fmt.Fprintln(c, "failed: "+err.Error())
			}
			return
		case <-tick.C:
			if line := m.stepLine(v); line != "" && line != last {
				last = line
				if _, err := fmt.Fprintln(c, line); err != nil {
					return
				}
			}
		}
	}
}

func (m *Manager) machine() string {
	if m.cfg.Machine != "" {
		return m.cfg.Machine
	}
	return "this machine"
}

func (m *Manager) stepLine(v *vm) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v.progress == nil {
		return ""
	}
	return v.progress.Text
}

func (m *Manager) use(v *vm, d int) {
	m.mu.Lock()
	v.conns += d
	v.used, v.called = time.Now(), time.Now()
	m.mu.Unlock()
}

// SetTurn tells whether the chat is mid-turn (its runner's calls say): a VM whose chat's
// turn ended IdleAfter ago, with no Docker call since, stops though containers run in it (a
// stack left up between turns holds the machine's memory for nothing).
func (m *Manager) SetTurn(thread string, busy bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.vms[thread]
	switch {
	case v == nil:
	case busy:
		v.turnEnd = time.Time{}
	case v.turnEnd.IsZero(): // (between turns the runner asks again every 25 s: the first says when)
		v.turnEnd = time.Now()
	}
}

// ---------- start and stop ----------

// ensure starts the chat's VM, or waits for its start in progress.
func (m *Manager) ensure(ctx context.Context, v *vm) error {
	// (what an earlier run left running is taken over first: a start stops whatever still
	// runs under its unit's name, with the chat's containers in it)
	m.adoptOnce.Do(func() { m.adopt(context.WithoutCancel(ctx)) })
	for {
		c := m.Capability() // (before the lock: it takes it)
		m.mu.Lock()
		switch {
		case v.state == Running:
			m.mu.Unlock()
			return nil
		case v.boot != nil:
			ch := v.boot
			m.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return ctx.Err()
			}
			m.mu.Lock()
			err := v.bootErr
			m.mu.Unlock()
			if err != nil {
				return err
			}
			continue
		case v.state == Stopping:
			m.mu.Unlock()
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		if !Runs(c.Tier) {
			m.mu.Unlock()
			return fmt.Errorf("Docker can't run on %s: %s", m.machine(), c.Reason)
		}
		if v.state == Failed && v.by == ByError && v.ended.Equal(v.startFailed) && time.Since(v.ended) < failPause {
			// (a start that failed a moment ago isn't tried again at once: a client that
			// retries, as Docker's does, would start it over and over)
			why := v.reason
			m.mu.Unlock()
			return errors.New(why)
		}
		if v.work == "" || v.ln == nil {
			m.mu.Unlock()
			return errors.New("the chat isn't running here")
		}
		// (the start goes on if the call that asked for it gives up: the next one finds it;
		// a Stop ends it)
		sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		v.boot, v.bootErr, v.cancelStart, v.stopBy, v.stopWhy = make(chan struct{}), nil, cancel, "", ""
		ch := v.boot
		m.mu.Unlock()
		go func() {
			err := m.start(sctx, v)
			cancel()
			m.mu.Lock()
			by, why := v.stopBy, v.stopWhy
			v.boot, v.bootErr, v.cancelStart = nil, err, nil
			switch {
			case err != nil && by != "": // stopped while it started: stopped, not failed
				v.bootErr = errors.New("Docker was stopped while it started")
				v.state, v.by, v.reason, v.progress, v.ended = Stopped, by, cmp.Or(why, stopReason(by, m.cfg.IdleAfter)), nil, time.Now()
			case err != nil:
				v.state, v.reason, v.by, v.progress, v.ended = Failed, err.Error(), ByError, nil, time.Now()
				v.startFailed = v.ended
			}
			m.mu.Unlock()
			close(ch)
			m.changed(v)
			if err != nil && by == "" && m.cfg.Note != nil {
				m.cfg.Note(v.thread, "Docker couldn't start on "+m.machine()+": "+err.Error())
			}
		}()
	}
}

func (m *Manager) setState(v *vm, state string, p *Progress) {
	m.mu.Lock()
	v.state, v.progress = state, p
	if state == Starting || state == Preparing {
		v.reason, v.by = "", ""
	}
	m.mu.Unlock()
	m.changed(v)
}

// start prepares what's missing and boots the VM.
func (m *Manager) start(ctx context.Context, v *vm) error {
	t0 := time.Now()
	img, err := m.image()
	if err != nil {
		return err
	}
	// the steps of this start, each one's time once done (the first-use card shows them)
	steps, took := []string{"start"}, map[string]int64{}
	if img == "" { // first use on this machine: the guest image is built (shared with Prepare)
		steps = []string{"image", "start"}
		m.setState(v, Preparing, &Progress{Step: "image", Text: m.buildText(), Unit: "steps", Steps: steps, Took: map[string]int64{}})
		job := m.prepare()
		for done := false; !done; {
			select {
			case <-job.done:
				done = true
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
				p := job.progress()
				m.mu.Lock()
				if v.progress != nil {
					cp := *v.progress
					cp.Text, cp.Done, cp.Total = p.Text, p.Done, p.Total // (the image's own steps while it builds)
					v.progress = &cp
				}
				m.mu.Unlock()
				m.changed(v)
			}
		}
		if job.err != nil {
			return job.err // ("… build failed: …")
		}
		if img, err = m.image(); err != nil || img == "" {
			return fmt.Errorf("%s isn't there after its build", m.imageWord())
		}
		took["image"] = time.Since(t0).Milliseconds()
	}
	t1 := time.Now()
	startText := "Starting the VM on " + m.machine()
	if m.compose.Load() {
		startText = "Starting Docker on " + m.machine()
	}
	m.setState(v, Starting, &Progress{Step: "start", Text: startText, Unit: "steps", Steps: steps, Took: maps.Clone(took),
		Done: int64(len(steps) - 1), Total: int64(len(steps))})
	if err := m.boot(ctx, v, img); err != nil {
		return err
	}
	took["start"] = time.Since(t1).Milliseconds()
	m.mu.Lock()
	// (running, its start's steps stay with their times until its next change of state)
	v.state, v.started, v.used = Running, time.Now(), time.Now()
	v.progress = &Progress{Step: "start", Text: "Started", Unit: "steps", Steps: steps, Took: took, Done: int64(len(steps)), Total: int64(len(steps))}
	m.mu.Unlock()
	if took := time.Since(t0); took > 10*time.Second && m.cfg.Note != nil {
		m.cfg.Note(v.thread, fmt.Sprintf("Docker was prepared on %s in %s; this happens once", m.machine(), took.Round(time.Second)))
	}
	return nil
}

// boot starts the chat's VM unit (or, in the compose tier, its engine's) and waits for its
// guest agent.
func (m *Manager) boot(ctx context.Context, v *vm, img string) error {
	if m.compose.Load() {
		return m.bootEngine(ctx, v, img)
	}
	m.closeLns(v)
	m.mu.Lock()
	v.tier = TierVM
	m.mu.Unlock()
	dir := m.chatDir(v.thread)
	run := filepath.Join(dir, "run")
	// (an engine's leftovers, from when this machine ran the compose tier: Docker's data of
	// another kind than the VM's disk)
	for _, p := range []string{"data", "sock", "engine.json"} {
		if err := os.RemoveAll(filepath.Join(dir, p)); err != nil {
			return err
		}
	}
	// The chat's folder stays this process's (root's), so what it writes there (the spec, the
	// seed) can't be swapped for a link by the VM's user; only run/ (the console, sockets,
	// the root disk's snapshot) and the disk file are that user's.
	if err := os.MkdirAll(run, 0o700); err != nil {
		return err
	}
	disk := filepath.Join(dir, "disk.qcow2")
	if _, err := os.Lstat(disk); errors.Is(err, os.ErrNotExist) {
		if err := CreateQcow2(disk, diskSize, "", ""); err != nil {
			return err
		}
	}
	token := make([]byte, 32)
	_, _ = rand.Read(token)
	m.mu.Lock()
	v.token = hex.EncodeToString(token)
	m.mu.Unlock()
	seed := filepath.Join(dir, "seed.img")
	if err := WriteSeed(seed, m.cfg.Program, Seed{Token: v.token, Work: "/work", EgressPort: m.egress, MirrorPort: m.mirrorPort, AgentPort: agentPort}); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Lchown(dir, 0, 0); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o711); err != nil { // (its user goes through to its files)
			return err
		}
		if err := os.Lchown(seed, 0, v.owner.GID); err != nil {
			return err
		}
		if err := os.Chmod(seed, 0o640); err != nil {
			return err
		}
		for _, p := range []string{run, disk} {
			if err := os.Lchown(p, v.owner.UID, v.owner.GID); err != nil {
				return err
			}
		}
	}
	unit := m.UnitName(v.thread)
	_ = m.units.Stop(ctx, unit) // (a failed one's leftovers)
	var lastErr error
	for range 3 { // (a vsock id another VM of this computer holds: another one)
		cid := randomCID()
		m.mu.Lock()
		v.cid = cid
		m.mu.Unlock()
		if err := m.save(v); err != nil {
			return err
		}
		spec, us := m.launchSpec(v, img, cid)
		b, _ := json.Marshal(spec)
		if err := writeAtomic(filepath.Join(dir, "spec.json"), b, 0o644); err != nil {
			return err
		}
		if err := m.units.Start(ctx, unit, us); err != nil {
			return err
		}
		if lastErr = m.waitGuest(ctx, v, unit); lastErr == nil {
			m.mu.Lock()
			v.cgroup = unitCgroup(ctx, m.units, unit)
			m.mu.Unlock()
			return nil
		}
		_ = m.units.Stop(ctx, unit)
		if !strings.Contains(lastErr.Error(), "exited") {
			break
		}
	}
	return lastErr
}

func randomCID() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return 10000 + binary.BigEndian.Uint32(b[:])%(1<<30)
}

// launchSpec is the VM's launch spec and unit, with the paths the unit sees.
func (m *Manager) launchSpec(v *vm, img string, cid uint32) (LaunchSpec, UnitSpec) {
	dir := m.chatDir(v.thread)
	s := LaunchSpec{CID: cid, MemMB: m.cfg.MemMB, CPUs: m.cfg.CPUs, UID: v.owner.UID, GID: v.owner.GID, SubUID: m.cfg.SubUID, SubGID: m.cfg.SubGID}
	us := UnitSpec{MemoryMax: int64(m.cfg.MemMB+768) << 20, CPUQuotaPct: 100 * m.cfg.CPUs}
	prog := m.cfg.Program
	if os.Geteuid() == 0 {
		// a system unit as the chat's user: the folders it needs bound in at fixed paths (the
		// data folder above them is this process's alone)
		s.Kernel, s.Initrd, s.Root = "/sbvm/image/vmlinuz", "/sbvm/image/initrd.img", "/sbvm/image/root.img"
		s.Data, s.Seed, s.Run, s.Work = "/sbvm/chat/disk.qcow2", "/sbvm/chat/seed.img", "/sbvm/chat/run", "/sbvm/work"
		us.User, us.Group = m.cfg.User, m.cfg.Group
		us.Groups = kvmGroups()
		us.ROBinds = [][2]string{{img, "/sbvm/image"}, {prog, "/sbvm/swbctl"}}
		us.Binds = [][2]string{{dir, "/sbvm/chat"}, {v.work, "/sbvm/work"}}
		prog = "/sbvm/swbctl"
	} else {
		s.Kernel, s.Initrd, s.Root = filepath.Join(img, "vmlinuz"), filepath.Join(img, "initrd.img"), filepath.Join(img, "root.img")
		s.Data, s.Seed, s.Run, s.Work = filepath.Join(dir, "disk.qcow2"), filepath.Join(dir, "seed.img"), filepath.Join(dir, "run"), v.work
	}
	us.Argv = []string{prog, "vm", "launch", filepath.Join(filepath.Dir(s.Run), "spec.json")}
	return s, us
}

// kvmGroups: the groups that own /dev/kvm and /dev/vhost-vsock (the unit's user joins them).
func kvmGroups() []string {
	var out []string
	for _, d := range []string{"/dev/kvm", "/dev/vhost-vsock"} {
		if fi, err := os.Stat(d); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Gid != 0 {
				if name := groupName(int(st.Gid)); name != "" && !containsStr(out, name) {
					out = append(out, name)
				}
			}
		}
	}
	return out
}

func containsStr(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func (m *Manager) waitGuest(ctx context.Context, v *vm, unit string) error {
	deadline := time.Now().Add(bootTimeout)
	for time.Now().Before(deadline) {
		if ok, err := m.units.Active(ctx, unit); !ok && err == nil { // (an error: systemd didn't say)
			return fmt.Errorf("%s exited while starting%s", v.what(), m.consoleTail(v))
		}
		if st, err := m.guestStats(v); err == nil {
			m.mu.Lock()
			v.stats = st
			m.mu.Unlock()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("Docker didn't start in %s%s", bootTimeout, m.consoleTail(v))
}

// consoleTail is the end of the VM's console, for a failed start's reason.
func (m *Manager) consoleTail(v *vm) string {
	f, err := os.OpenFile(filepath.Join(m.chatDir(v.thread), "run", "console.log"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil { // (run/ is the VM's user's: no link followed, no fifo waited on)
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return ""
	} else if st.Size() > 64<<10 {
		_, _ = f.Seek(st.Size()-64<<10, io.SeekStart)
	}
	b, _ := io.ReadAll(io.LimitReader(f, 64<<10))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-20; i-- {
		if strings.Contains(lines[i], "sb-guest:") {
			return " (" + guestWords(lines[i][strings.Index(lines[i], "sb-guest:"):]) + ")"
		}
	}
	return ""
}

// guestWords is a line the guest wrote, fit to show: the guest is the chat's own, and what it
// writes on its console is whatever runs in it, so it is kept short and to printable text.
func guestWords(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == 0xfffd || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > maxReason {
		s = string(r[:maxReason]) + "…"
	}
	return s
}

func (m *Manager) dialGuest(v *vm, op string) (net.Conn, error) {
	m.mu.Lock()
	cid, token, tier := v.cid, v.token, v.tier
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var c net.Conn
	var err error
	if tier == TierCompose {
		c, err = m.dialEngine(ctx, v)
	} else {
		c, err = m.dial(ctx, cid, agentPort)
	}
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(c, "%s %s\n", token, op); err != nil {
		c.Close()
		return nil, err
	}
	if op == "stats" {
		return c, nil
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(c)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return nil, err
	}
	if line != "OK" {
		c.Close()
		return nil, errors.New(strings.TrimPrefix(line, "ERR "))
	}
	return c, nil
}

// readLine reads one line byte by byte (nothing past it: the rest is the stream's).
func readLine(r io.Reader) (string, error) {
	var b []byte
	one := make([]byte, 1)
	for len(b) < 4096 {
		if _, err := io.ReadFull(r, one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return string(b), nil
		}
		b = append(b, one[0])
	}
	return "", errors.New("line too long")
}

func (m *Manager) guestStats(v *vm) (GuestStats, error) {
	var st GuestStats
	c, err := m.dialGuest(v, "stats")
	if err != nil {
		return st, err
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	err = json.NewDecoder(io.LimitReader(c, 1<<20)).Decode(&st)
	if len(st.Ports) > maxPorts { // (the guest's say: bounded before it goes in events and reports)
		st.Ports = st.Ports[:maxPorts]
	}
	st.Containers = min(max(st.Containers, 0), 1<<20)
	return st, err
}

// Stop stops a chat's VM (its disk is kept): the guest powers off, then the unit goes.
func (m *Manager) Stop(ctx context.Context, thread, by string) error {
	return m.stop(ctx, thread, by, "", nil)
}

// StopWhy is Stop with the reason told ("": the one by gives).
func (m *Manager) StopWhy(ctx context.Context, thread, by, why string) error {
	return m.stop(ctx, thread, by, why, nil)
}

// stop is Stop; with only, it stops the VM only if only still holds once nothing else can
// change it (the idle rule: a call that came since the tick's look keeps it).
func (m *Manager) stop(ctx context.Context, thread, by, why string, only func(*vm) bool) error {
	m.mu.Lock()
	v := m.vms[thread]
	if v == nil || v.state == Stopped || v.state == Failed && v.boot == nil {
		m.mu.Unlock()
		return nil
	}
	if only != nil && !only(v) {
		m.mu.Unlock()
		return nil
	}
	if boot := v.boot; boot != nil {
		if v.cancelStart != nil { // a start in progress ends now (the shared image build goes on)
			v.stopBy, v.stopWhy = by, why
			v.cancelStart()
		}
		m.mu.Unlock()
		select { // (it ends promptly: then whatever it left is stopped)
		case <-boot:
		case <-ctx.Done():
			return ctx.Err()
		}
		m.mu.Lock()
		if only != nil && !only(v) { // (it changed while its start ended)
			m.mu.Unlock()
			return nil
		}
	}
	was := v.state
	v.state, v.progress = Stopping, nil
	m.mu.Unlock()
	m.changed(v)
	if was == Running {
		if c, err := m.dialGuest(v, "shutdown"); err == nil {
			c.Close()
			unit := m.UnitName(thread)
			for end := time.Now().Add(stopGrace); time.Now().Before(end); {
				if ok, _ := m.units.Active(ctx, unit); !ok {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
		}
	}
	// (the unit goes whatever became of the caller's wait: a VM left running as "stopped"
	// would run on unseen)
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	err := m.units.Stop(sctx, m.UnitName(thread))
	cancel()
	m.closeLns(v)
	m.measureDisk(v)
	m.mu.Lock()
	v.state, v.by, v.ended, v.stats, v.cgroup, v.progress = Stopped, by, time.Now(), GuestStats{}, "", nil
	v.reason = cmp.Or(why, stopReason(by, m.cfg.IdleAfter))
	m.mu.Unlock()
	m.changed(v)
	if m.cfg.Note != nil && by != ByAgent && by != ByChat && by != ByMachine {
		m.cfg.Note(thread, "Docker was stopped: "+v.reason)
	}
	return err
}

func stopReason(by string, idle time.Duration) string {
	switch by {
	case ByIdle:
		return fmt.Sprintf("no Docker use for %d min", int(idle.Minutes()))
	case ByUser:
		return "you stopped it"
	case ByAgent:
		return "the agent stopped it"
	case ByChat:
		return "the chat stopped"
	case ByMachine:
		return "the machine stopped it"
	}
	return ""
}

// ErrRunning: a running VM's disk can't be freed.
var ErrRunning = errors.New("Docker runs for this chat: stop it first")

// Free removes a stopped VM's disk.
func (m *Manager) Free(thread string) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	m.mu.Lock()
	v := m.vms[thread]
	if v != nil && v.state != Stopped && v.state != Failed {
		m.mu.Unlock()
		return ErrRunning
	}
	if v != nil && v.boot != nil {
		m.mu.Unlock()
		return ErrRunning
	}
	attached := v != nil && v.ln != nil
	if v != nil && !attached {
		delete(m.vms, thread)
	} else if attached { // (a Docker call that comes now waits: it mustn't boot from the folder going)
		v.state, v.progress = Stopping, nil
	}
	m.mu.Unlock()
	if v != nil {
		m.closeLns(v) // (a failed engine's sockets: their folder goes)
	}
	err := m.remove(thread)
	if attached {
		m.mu.Lock()
		v.state = Stopped
		m.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if m.cfg.Gone != nil {
		m.cfg.Gone(thread)
	}
	return nil
}

func (m *Manager) remove(thread string) error {
	if err := os.RemoveAll(m.chatDir(thread)); err != nil {
		return err
	}
	_ = os.Remove(m.stopPath(thread))
	if err := os.Remove(m.statePath(thread)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Forget stops a chat's VM and frees its disk: the chat is done, deleted or moved away.
func (m *Manager) Forget(ctx context.Context, thread string) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	m.mu.Lock()
	v := m.vms[thread]
	m.mu.Unlock()
	if v != nil {
		m.mu.Lock()
		if v.ln != nil {
			v.ln.Close()
			v.ln = nil
		}
		m.mu.Unlock()
		_ = m.Stop(ctx, thread, ByChat)
		m.closeLns(v) // (a failed engine's sockets: Stop had nothing to stop)
	} else {
		_ = m.units.Stop(ctx, m.UnitName(thread)) // (a unit nothing tracks: stopped all the same)
	}
	_, statErr := os.Stat(m.chatDir(thread))
	_, stateErr := os.Stat(m.statePath(thread))
	m.mu.Lock()
	delete(m.vms, thread)
	m.mu.Unlock()
	if err := m.remove(thread); err != nil {
		return err
	}
	if (statErr == nil || stateErr == nil || v != nil) && m.cfg.Gone != nil {
		m.cfg.Gone(thread)
	}
	return nil
}

// Sweep stops the VMs and frees the disks of chats keep doesn't hold (the server's list of
// chats this machine serves, and the chats it keeps: the regular sweep). It returns what it
// freed.
func (m *Manager) Sweep(ctx context.Context, keep func(thread string) bool) []string {
	var out []string
	seen := map[string]bool{}
	names, _ := m.units.List(ctx)
	for _, n := range names {
		if t, mine := strings.CutPrefix(n, m.unitPre); mine {
			seen[t] = true
		}
	}
	for _, sub := range []string{"chats", "state"} {
		ents, _ := os.ReadDir(filepath.Join(m.cfg.Dir, sub))
		for _, e := range ents {
			seen[strings.TrimSuffix(e.Name(), ".json")] = true
		}
	}
	m.mu.Lock()
	for t := range m.vms {
		seen[t] = true
	}
	m.mu.Unlock()
	for t := range seen {
		if !validThread(t) || keep(t) {
			continue
		}
		if err := m.Forget(ctx, t); err == nil {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// StopAll stops every VM (project "": all of them), disks kept.
func (m *Manager) StopAll(ctx context.Context, project, by string) int {
	m.mu.Lock()
	var ts []string
	for t, v := range m.vms {
		if (project == "" || v.project == project) && v.state != Stopped && v.state != Failed {
			ts = append(ts, t)
		}
	}
	m.mu.Unlock()
	for _, t := range ts {
		_ = m.Stop(ctx, t, by)
	}
	return len(ts)
}

// tick: memory and containers of running VMs, and the idle rule.
func (m *Manager) tick(ctx context.Context) {
	m.mu.Lock()
	var run []*vm
	for _, v := range m.vms {
		if v.state == Running {
			run = append(run, v)
		}
	}
	m.mu.Unlock()
	// (a few at once: one guest slow to answer doesn't hold the others' rules back)
	var wg sync.WaitGroup
	sem := make(chan struct{}, tickParallel)
	for _, v := range run {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			m.tickOne(ctx, v)
		}()
	}
	wg.Wait()
}

func (m *Manager) tickOne(ctx context.Context, v *vm) {
	st, err := m.guestStats(v)
	if err != nil {
		// (only when systemd says the unit is gone: a question it didn't answer isn't a crash)
		if ok, aerr := m.units.Active(ctx, m.UnitName(v.thread)); !ok && aerr == nil {
			tail := m.consoleTail(v) // (a file read: not under the lock)
			m.mu.Lock()
			if v.state != Running || m.vms[v.thread] != v { // (stopped or started again meanwhile)
				m.mu.Unlock()
				return
			}
			v.state, v.by, v.ended, v.progress = Failed, ByError, time.Now(), nil
			reason := v.what() + " stopped by itself" + tail
			if memoryKilled(v.cgroup) {
				reason = fmt.Sprintf("it ran out of its %d GB of memory", m.cfg.MemMB>>10)
			}
			v.reason, v.stats, v.cgroup = reason, GuestStats{}, ""
			m.mu.Unlock()
			m.closeLns(v) // (an engine's egress and registry cache sockets: nothing is left to use them)
			m.changed(v)
			if m.cfg.Note != nil {
				m.cfg.Note(v.thread, "Docker stopped: "+reason)
			}
		}
		return
	}
	m.mu.Lock()
	compose, measured := v.tier == TierCompose, v.diskAt
	m.mu.Unlock()
	if compose && time.Since(measured) >= time.Minute {
		// (not in the tick's way: the walk is of a folder the chat fills, and the tick waits
		// for every chat's part before the next one's rules are looked at)
		m.mu.Lock()
		v.diskAt = time.Now()
		m.mu.Unlock()
		go func() {
			m.measureDisk(v)
			m.mu.Lock()
			here := m.vms[v.thread] == v
			m.mu.Unlock()
			if here {
				m.changed(v)
			}
		}()
	}
	m.mu.Lock()
	v.stats, v.statsAt = st, time.Now()
	// Containers keep a VM running only while a chat serves its socket: one no chat serves
	// (its chat's container went without a word, or a restart of it never came back; a VM an
	// earlier run left whose chat doesn't run any more) stops once that has lasted
	// UnservedAfter (a restart that builds an image takes a while, and gets its VM back).
	if st.Containers > 0 && v.ln != nil {
		v.used = time.Now()
	}
	idle, by := m.idleLocked(v)
	m.mu.Unlock()
	if idle {
		_ = m.stop(ctx, v.thread, by, "", func(v *vm) bool { ok, _ := m.idleLocked(v); return ok && v.state == Running })
		return
	}
	m.changed(v)
}

// idleLocked: the idle rule stops v now, and as whom (m.mu held): no call and no container
// for the rule's time; or containers, but its chat's turn ended and no call came for the
// rule's time; or containers but no chat serving it for UnservedAfter (by its chat, then).
func (m *Manager) idleLocked(v *vm) (bool, string) {
	if v.conns != 0 {
		return false, ""
	}
	if v.stats.Containers == 0 {
		return time.Since(v.used) >= m.cfg.IdleAfter, ByIdle
	}
	if v.ln != nil {
		return m.turnIdleLocked(v), ByIdle
	}
	return time.Since(v.used) >= m.cfg.UnservedAfter, ByChat
}

func (m *Manager) turnIdleLocked(v *vm) bool {
	return !v.turnEnd.IsZero() && time.Since(v.turnEnd) >= m.cfg.IdleAfter && time.Since(v.called) >= m.cfg.IdleAfter
}

// ---------- lists ----------

func (m *Manager) statusOf(v *vm) Status {
	s := Status{Thread: v.thread, Project: v.project, Tier: tierOf(v.tier), State: v.state, Reason: v.reason, By: v.by,
		StartedAt: v.started, LastUsed: v.used, StoppedAt: v.ended, CPUs: m.cfg.CPUs,
		Containers: v.stats.Containers, Ports: v.stats.Ports, IdleAfter: m.cfg.IdleAfter}
	if v.progress != nil {
		p := *v.progress
		s.Progress = &p
	}
	if v.state == Running || v.state == Starting || v.state == Stopping {
		s.MemLimit = int64(m.cfg.MemMB) << 20
		memory := m.cfg.Memory
		if memory == nil {
			memory = cgroupMemory
		}
		s.MemUsed = memory(v.cgroup)
		switch {
		case v.state != Running || v.conns != 0:
		case v.statsAt.IsZero(): // (its containers not read yet, just started or adopted: which rule is unknown)
		case v.stats.Containers == 0:
			s.IdleAt = v.used.Add(m.cfg.IdleAfter)
		case v.ln == nil:
			s.IdleAt = v.used.Add(m.cfg.UnservedAfter)
		case !v.turnEnd.IsZero():
			s.IdleAt = latest(v.turnEnd, v.called).Add(m.cfg.IdleAfter)
		}
	} else {
		s.StartedAt = time.Time{}
	}
	s.DiskOwn = allocated(filepath.Join(m.chatDir(v.thread), "disk.qcow2"))
	if v.tier == TierCompose {
		s.DiskOwn = v.disk
	}
	return s
}

// List is every chat's VM this machine knows (running, or stopped with its disk).
func (m *Manager) List() []Status {
	m.mu.Lock()
	vs := make([]*vm, 0, len(m.vms))
	for _, v := range m.vms {
		vs = append(vs, v)
	}
	m.mu.Unlock()
	var out []Status
	for _, v := range vs {
		m.mu.Lock()
		has := v.state != Stopped || v.ln != nil
		m.mu.Unlock()
		if !has { // stopped without a disk: nothing to list
			if _, err := os.Stat(m.chatDir(v.thread)); err != nil {
				continue
			}
		}
		m.mu.Lock()
		s := m.statusOf(v)
		m.mu.Unlock()
		if s.State == Stopped && s.DiskOwn == 0 {
			if _, err := os.Stat(m.chatDir(v.thread)); err != nil {
				continue
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Thread < out[j].Thread })
	return out
}

// Get is one chat's VM (false: none, or stopped with no disk: nothing to list).
func (m *Manager) Get(thread string) (Status, bool) {
	m.mu.Lock()
	v := m.vms[thread]
	if v == nil {
		m.mu.Unlock()
		return Status{}, false
	}
	s := m.statusOf(v)
	m.mu.Unlock()
	if s.State == Stopped {
		if _, err := os.Stat(m.chatDir(thread)); err != nil {
			return Status{}, false
		}
	}
	return s, true
}

// State is one chat's VM's state alone (false: none): what the chats' rows show, asked for
// every row of a list and with every chat's event, so nothing is read from disk for it.
func (m *Manager) State(thread string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.vms[thread]
	if v == nil {
		return "", false
	}
	return v.state, true
}

// usesImage: a VM in this state counts as a user of the machine's image (one that's stopping
// doesn't any more).
func usesImage(state string) bool { return state == Running || state == Starting }

// UsersOf counts the image's users in a list already made; Users, without making one.
func UsersOf(l []Status) (n int) {
	for _, s := range l {
		if usesImage(s.State) {
			n++
		}
	}
	return n
}

func (m *Manager) Users() (n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.vms {
		if usesImage(v.state) {
			n++
		}
	}
	return n
}

func (m *Manager) changed(v *vm) {
	m.mu.Lock()
	stopped := v.state == Stopped || v.state == Failed
	m.mu.Unlock()
	if stopped {
		m.markStopped(v.thread)
	}
	if m.cfg.Changed == nil {
		return
	}
	m.mu.Lock()
	s := m.statusOf(v)
	m.mu.Unlock()
	m.cfg.Changed(s)
}

// allocated is what a file takes on disk (its blocks, not its length: the disk is sparse).
func allocated(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return fi.Size()
}

// unitCgroup is the unit's control group folder (for its memory).
func unitCgroup(ctx context.Context, u Units, unit string) string {
	su, ok := u.(systemdUnits)
	if !ok {
		return ""
	}
	out, err := su.ctl(ctx, "show", "-p", "ControlGroup", "--value", unit+".service")
	if err != nil || !strings.HasPrefix(out, "/") {
		return ""
	}
	return filepath.Join("/sys/fs/cgroup", out)
}

func cgroupMemory(cg string) int64 {
	if cg == "" {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(cg, "memory.current"))
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func memoryKilled(cg string) bool {
	if cg == "" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(cg, "memory.events"))
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "oom_kill" && f[1] != "0" {
			return true
		}
	}
	return false
}

// ---------- egress ----------

type ctxKey struct{}

// listenEgress serves the VMs' egress on one vsock port: a connection's peer is a VM, and its
// vsock id says whose chat it is; a connection from any other id is refused.
func (m *Manager) listenEgress() error {
	ln, port, err := listenPort(filepath.Join(m.cfg.Dir, "egress-port"))
	if err != nil {
		return err
	}
	m.egressLn, m.egress = ln, port
	srv := &http.Server{
		Handler:           m.egressHandler(),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, ctxKey{}, m.threadOfConn(c))
		},
	}
	go func() { _ = srv.Serve(egressListener{ln, m, &m.egressConn}) }()
	return nil
}

// egressHandler is the chats' egress: the proxy of the chat its connection's context names.
func (m *Manager) egressHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t, _ := r.Context().Value(ctxKey{}).(string)
		var h http.Handler
		if m.cfg.Egress != nil && t != "" {
			h = m.cfg.Egress(t)
		}
		if h == nil {
			http.Error(w, "no network for this chat", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// listenPort listens on a vsock port of this machine's, the one portFile names when it's free
// (the VMs that outlived a restart know it), another one otherwise.
func listenPort(portFile string) (*vsock.Listener, uint32, error) {
	var port uint32
	if b, err := os.ReadFile(portFile); err == nil {
		if n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 32); err == nil {
			port = uint32(n)
		}
	}
	var ln *vsock.Listener
	var err error
	for try := 0; try < 20; try++ {
		if port == 0 || try > 0 {
			var b [2]byte
			_, _ = rand.Read(b[:])
			port = 20000 + uint32(binary.BigEndian.Uint16(b[:]))%20000
		}
		if ln, err = vsock.Listen(vsock.CIDAny, port); err == nil {
			break
		}
	}
	if err != nil {
		return nil, 0, err
	}
	_ = os.WriteFile(portFile, []byte(strconv.FormatUint(uint64(port), 10)), 0o600)
	return ln, port, nil
}

func (m *Manager) threadOfConn(c net.Conn) string {
	switch vc := c.(type) {
	case *vsock.Conn:
		return m.threadOfCID(vc.Peer().CID)
	case *vmConn:
		return m.threadOfCID(vc.Peer().CID)
	}
	return ""
}

func (m *Manager) threadOfCID(cid uint32) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for t, v := range m.vms {
		if v.cid == cid && (v.state == Running || v.state == Starting) {
			return t
		}
	}
	return ""
}

// egressListener drops connections from vsock ids that aren't a running VM of this manager
// (another program's VM on this computer), and those past a VM's share (lim): a guest can't
// hold this process's descriptors and goroutines without end.
type egressListener struct {
	ln  *vsock.Listener
	m   *Manager
	lim *connLimiter
}

func (l egressListener) Accept() (net.Conn, error) {
	for {
		c, err := l.ln.AcceptVsock()
		if err != nil {
			return nil, err
		}
		cid := c.Peer().CID
		if l.m.threadOfCID(cid) == "" || !l.lim.take(cid) {
			c.Close()
			continue
		}
		return &vmConn{Conn: c, done: func() { l.lim.give(cid) }}, nil
	}
}

// vmConn is a VM's connection that gives its place back when it closes.
type vmConn struct {
	*vsock.Conn
	once sync.Once
	done func()
}

func (c *vmConn) Close() error {
	c.once.Do(c.done)
	return c.Conn.Close()
}

// connLimiter counts connections per vsock id, max at once each.
type connLimiter struct {
	max int
	mu  sync.Mutex
	n   map[uint32]int
}

func (l *connLimiter) take(cid uint32) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == nil {
		l.n = map[uint32]int{}
	}
	if l.n[cid] >= l.max {
		return false
	}
	l.n[cid]++
	return true
}

func (l *connLimiter) give(cid uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n[cid] <= 1 {
		delete(l.n, cid)
	} else {
		l.n[cid]--
	}
}
func (l egressListener) Close() error   { return l.ln.Close() }
func (l egressListener) Addr() net.Addr { return l.ln.Addr() }

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
