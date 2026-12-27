package chatdev

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Android devices for agents (docs/site/concepts/android-devices.md): each chat may run one
// Android emulator beside its container, as a transient systemd unit of its own (an empty
// network namespace, the VM user, a sandbox), started by the agent's switchboard_device_start
// and driven with adb from the chat's shell. This Manager runs a machine's devices: it
// prepares what they need (the pinned emulator and system images, a base device per API level
// and shape), starts each chat's device as a thin copy of its base, relays the chat's adb to
// it, serves its network through the chat's egress proxy, follows it, stops it (by request,
// by the idle rule, with its chat) and frees its disk.

// States, as the resource lists show them.
const (
	Preparing = "preparing"
	Starting  = "starting"
	Running   = "running"
	Stopping  = "stopping"
	Stopped   = "stopped"
	Failed    = "failed"
)

const (
	defaultIdle  = 20 * time.Minute // no adb use: stopped (a Gradle build between two installs often takes 5 to 15 min)
	agentGone    = 2 * time.Hour    // the launcher stops its device when no machine agent asked after it for this long
	bootTimeout  = 4 * time.Minute
	tickEvery    = 15 * time.Second
	stopEvery    = 300 * time.Millisecond
	stopWait     = 45 * time.Second
	maxSockConns = 64
	// MemoryMax: the guest's 3 GB and the emulator's own. Spike S6: 4.25 GB after boot,
	// growing about 30 to 40 MB a minute under a heavy test loop (the emulator's renderer;
	// 7.0 GB after 48 min); 5 GB was killed after 3 min. The idle rule ends most sessions
	// long before 8 GB; past it the device fails with the reason and the agent starts it again
	// (its apps and data kept).
	unitMemMB = 8 << 10
)

// Config is a Manager's.
type Config struct {
	Dir     string // where the devices' files go (0700, this process's)
	Program string // this program (swbctl: the launcher)
	Units   Units  // nil: systemd's
	// User and Group run the units (system units, as root; the chats' user)
	User, Group string
	IdleAfter   time.Duration // 0: 20 minutes
	Machine     string        // this machine's name, in the words agents see
	// Egress is the device's way out: the chat's network policy, refusals reported as the
	// device's (quiet hosts not at all). nil, or nil for a chat: no network.
	Egress func(thread string) http.Handler
	// Changed is told of every change of a device, Gone of one whose disk went, Shared of a
	// change in what the machine keeps (downloads, bases).
	Changed func(Status)
	Gone    func(thread string)
	Shared  func()
	// Note is a line for a chat's transcript (resource_note).
	Note func(thread, text string)
	// LibPath: a folder of the emulator's host libraries besides the system's (its
	// x86_64-linux-gnu layout; "": the system's only). The units must be able to read it
	// (so: not beneath Dir or a folder of Hide).
	LibPath string
	// Hide are folders a root install's units see empty, besides Dir: the data and runtime
	// folders of the server or agent (every chat's workspace, sockets and secrets are the
	// units' user's too).
	Hide []string
	// Rotation asks the chat's own adb server for its device's display rotation (0..3: the
	// manager checks; ParseRotation reads the answer). Asked at most every 2 s while someone
	// watches the screen, never otherwise. nil: frames as the emulator gives them.
	Rotation func(ctx context.Context, thread string) (int, error)
}

// Status is one chat's device as the resource lists show it.
type Status struct {
	Thread, Project     string
	State, Reason, By   string
	Progress            *Progress
	StartedAt, LastUsed time.Time
	StoppedAt           time.Time
	MemUsed, MemLimit   int64
	CPUs                int
	DiskOwn             int64
	API                 int
	Profile             string
	Width, Height       int
	Density             int
	BootMs              int64
	IdleAfter           time.Duration
	IdleAt              time.Time
}

// Serial is the device's name in the chat's `adb devices`.
const Serial = "emulator-5554"

// Progress is a preparation's step.
type Progress struct {
	Step, Text  string
	Done, Total int64
	Unit        string
	Steps       []string
	Took        map[string]int64
}

type device struct {
	thread, project   string
	owner             Owner
	sockDir           string // the chat's socket folder ("" while no chat serves it)
	ln                net.Listener
	egress            *http.Server
	state, reason, by string
	progress          *Progress
	api               int
	profile           string
	base              string
	started, used     time.Time
	ended             time.Time
	bootMs            int64
	cgroup            string
	boot              chan struct{} // closed when a start in progress ends
	bootErr           error
	cancelBoot        context.CancelFunc // cancels the start in progress
	stopBy            string             // who stopped it while it started
	stopWhy           string             // and why, when told ("": the reason stopBy gives)
	conns             int
	gen               int // its starts, counted: which run of it a tick looked at
}

// Owner is who a chat runs as (its adb socket's owner).
type Owner struct{ UID, GID int }

// Manager runs a machine's devices.
type Manager struct {
	cfg      Config
	units    Units
	unitPre  string
	system   bool // system units (as root): paths bound into the unit
	mu       sync.Mutex
	devs     map[string]*device
	jobs     map[string]*prepJob
	lastUse  map[string]time.Time // shared item → its last use (tidy)
	cap      Capability
	capAt    time.Time
	closed   chan struct{}
	watch    map[string]*rotationPoll // chat → its device's rotation poll, while watched
	rotEvery time.Duration            // how often it asks (rotationEvery; tests: less)
	stopPoll time.Duration            // how often a stop looks whether the unit is gone (stopEvery; tests: less)
	freeing  map[string]*freeMark     // chat → its device's files going (Free, Forget)
	uidOnce  sync.Once
	uid      int // the units' user (unitUID)
}

// rotationPoll asks for a watched device's rotation; it runs while n streams are open.
type rotationPoll struct {
	n      int
	cancel context.CancelFunc
	done   chan struct{}
}

// New makes a Manager; Run starts its loops.
func New(cfg Config) (*Manager, error) {
	if cfg.IdleAfter == 0 {
		cfg.IdleAfter = defaultIdle
	}
	system := os.Geteuid() == 0
	if cfg.Units == nil {
		cfg.Units = systemdUnits{user: !system, systemd: sidecar.SystemdVersion()}
	}
	for _, d := range []string{cfg.Dir, filepath.Join(cfg.Dir, "chats"), filepath.Join(cfg.Dir, "state"), filepath.Join(cfg.Dir, "shared")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// (the units' user goes through the data folder to the shared files and its device's)
	for _, d := range []string{cfg.Dir, filepath.Join(cfg.Dir, "chats")} {
		_ = os.Chmod(d, 0o711)
	}
	_ = os.Chmod(filepath.Join(cfg.Dir, "shared"), 0o755)
	m := &Manager{cfg: cfg, units: cfg.Units, system: system, devs: map[string]*device{}, jobs: map[string]*prepJob{},
		lastUse: map[string]time.Time{}, closed: make(chan struct{}), rotEvery: rotationEvery, stopPoll: stopEvery, unitPre: sidecar.UnitPrefix(unitPrefix, cfg.Dir)}
	return m, nil
}

// IdleAfter is the idle rule's time.
func (m *Manager) IdleAfter() time.Duration { return m.cfg.IdleAfter }

// Run follows the devices (the idle rule is the launcher's; this reads their state, keeps
// their launchers told the agent is here, and notices the ones that ended), until ctx ends.
// It adopts the devices a previous run left running, and stops units nothing knows.
func (m *Manager) Run(ctx context.Context) {
	m.adopt(ctx)
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			close(m.closed)
			m.mu.Lock()
			for _, d := range m.devs {
				if d.ln != nil {
					d.ln.Close()
				}
			}
			m.mu.Unlock()
			return
		case <-t.C:
			m.tick(ctx)
		}
	}
}

var threadRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validThread(t string) bool { return threadRe.MatchString(t) }

func (m *Manager) chatDir(t string) string   { return filepath.Join(m.cfg.Dir, "chats", t) }
func (m *Manager) devDir(t string) string    { return filepath.Join(m.chatDir(t), "dev") }
func (m *Manager) netDir(t string) string    { return filepath.Join(m.chatDir(t), "net") }
func (m *Manager) statePath(t string) string { return filepath.Join(m.cfg.Dir, "state", t+".json") }
func (m *Manager) runDir(t string) string    { return filepath.Join(m.devDir(t), "run") }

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

// UnitName is the unit of a chat's device. Its prefix names this manager's folder: servers
// and machine agents sharing one computer's systemd each keep to their own units.
func (m *Manager) UnitName(t string) string { return m.unitPre + t }

// savedDev is a device's state file: what a restarted agent needs to adopt it.
type savedDev struct {
	Thread, Project string
	API             int
	Profile, Base   string
	Started         time.Time
}

func (m *Manager) save(d *device) error {
	b, _ := json.Marshal(savedDev{Thread: d.thread, Project: d.project, API: d.api, Profile: d.profile, Base: d.base, Started: d.started})
	return writeFileAtomic(m.statePath(d.thread), b, 0o600)
}

func (m *Manager) devLocked(t string) *device {
	d := m.devs[t]
	if d == nil {
		d = &device{thread: t, state: Stopped}
		m.devs[t] = d
	}
	return d
}

// adopt takes over the devices still running from before (an agent restart or update), and
// stops units of chats this machine has no state for.
func (m *Manager) adopt(ctx context.Context) {
	names, err := m.units.List(ctx)
	if err != nil {
		log.Printf("android devices: units: %v", err)
	}
	for _, n := range names {
		t, mine := strings.CutPrefix(n, m.unitPre)
		if !mine {
			continue
		}
		var s savedDev
		b, err := os.ReadFile(m.statePath(t))
		if err != nil || json.Unmarshal(b, &s) != nil || s.Thread != t {
			log.Printf("android devices: stopping %s (no chat of it here)", n)
			_ = m.units.Stop(ctx, n)
			continue
		}
		if ok, _ := m.units.Active(ctx, n); !ok {
			_ = m.units.Stop(ctx, n) // (a failed one's leftovers)
			continue
		}
		m.mu.Lock()
		d := m.devLocked(t)
		d.project, d.api, d.profile, d.base, d.started, d.used = s.Project, s.API, s.Profile, s.Base, s.Started, time.Now()
		d.state = Running
		m.mu.Unlock()
		cg := m.units.Cgroup(ctx, n)
		m.mu.Lock()
		d.cgroup = cg
		m.mu.Unlock()
		if err := m.serveEgress(d); err != nil {
			log.Printf("android devices: %s: its network: %v", t, err)
		}
		m.changed(d)
	}
	ents, _ := os.ReadDir(filepath.Join(m.cfg.Dir, "state"))
	for _, e := range ents {
		t, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validThread(t) {
			continue
		}
		var s savedDev
		if b, err := os.ReadFile(m.statePath(t)); err != nil || json.Unmarshal(b, &s) != nil {
			continue
		}
		m.mu.Lock()
		if _, there := m.devs[t]; !there {
			d := m.devLocked(t)
			d.project, d.api, d.profile, d.base = s.Project, s.API, s.Profile, s.Base
			d.state, d.by = Stopped, ByMachine
			d.ended = m.stoppedAt(t)
		}
		m.mu.Unlock()
	}
}

// ---------- following them ----------

// dialRun connects to a socket in a device's runtime folder (ctl.sock, adb.sock). The folder
// is its unit's to write: the socket is reached without following any link below the chat's
// own folder (which only this process writes), and only if it is a socket of the units'
// user's (beneath_linux.go).
func (m *Manager) dialRun(ctx context.Context, t, name string) (net.Conn, error) {
	return dialBeneath(ctx, m.chatDir(t), m.unitUID(), "dev", "run", name)
}

// unitUID is the user the units run as (-1: unknown, not checked).
func (m *Manager) unitUID() int {
	if !m.system {
		return os.Getuid()
	}
	m.uidOnce.Do(func() {
		m.uid = -1
		if uid, _, err := lookupUser(m.cfg.User); err == nil {
			m.uid = uid
		}
	})
	return m.uid
}

// ctlClient talks to a launcher's ctl.sock.
func (m *Manager) ctlClient(t string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return m.dialRun(ctx, t, ctlSock) },
		DisableKeepAlives: true,
	}}
}

// launcherStatus asks a running launcher how its device is.
func (m *Manager) launcherStatus(ctx context.Context, t string) (launchState, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://device/status", nil)
	resp, err := m.ctlClient(t).Do(req)
	if err != nil {
		return launchState{}, err
	}
	defer resp.Body.Close()
	var st launchState
	if err := json.NewDecoder(io64k(resp.Body)).Decode(&st); err != nil {
		return launchState{}, err
	}
	return st, nil
}

// lastState is what the launcher wrote last (why it stopped).
func (m *Manager) lastState(t string) launchState {
	var st launchState
	f, err := openFileBeneath(m.chatDir(t), "dev", "run", stateFile)
	if err != nil {
		return st
	}
	defer f.Close()
	_ = json.NewDecoder(io64k(f)).Decode(&st)
	return st
}

func (m *Manager) tick(ctx context.Context) {
	m.mu.Lock()
	var run []*device
	gens := map[*device]int{}
	for _, d := range m.devs {
		if d.state == Running {
			run = append(run, d)
			gens[d] = d.gen
		}
	}
	m.mu.Unlock()
	for _, d := range run {
		st, err := m.launcherStatus(ctx, d.thread)
		if err == nil && st.State == "running" {
			m.mu.Lock()
			if st.LastADB > 0 {
				if u := time.UnixMilli(st.LastADB); u.After(d.used) {
					d.used = u
				}
			}
			m.mu.Unlock()
			m.changed(d)
			continue
		}
		if ok, _ := m.units.Active(ctx, m.UnitName(d.thread)); ok {
			continue // (stopping, or the launcher didn't answer this once: the next tick sees)
		}
		m.ended(ctx, d, gens[d])
	}
}

// ended records a device whose unit is gone by itself (its launcher's idle rule or agent
// rule, a crash): the run the tick looked at (gen). One stopped and started again since is
// another run, whose unit and network aren't this one's to take down; the state is taken
// (Stopping) before anything is, so no start of the chat begins under the cleaning up.
func (m *Manager) ended(ctx context.Context, d *device, gen int) {
	m.mu.Lock()
	if d.state != Running || d.gen != gen {
		m.mu.Unlock()
		return
	}
	d.state = Stopping
	m.mu.Unlock()
	ls := m.lastState(d.thread)
	_ = m.units.Stop(ctx, m.UnitName(d.thread)) // (a failed unit's leftovers)
	m.stopEgress(d)
	m.mu.Lock()
	if d.state != Stopping { // (a stop asked for meanwhile has said how it ended)
		m.mu.Unlock()
		return
	}
	d.ended, d.cgroup = time.Now(), ""
	// (the last word is a file in the unit's own folder: only a known `by`, the reason clipped)
	ls.Reason = clip(ls.Reason, 400)
	switch {
	case ls.State == "stopped" && knownBy(ls.By):
		d.state, d.by, d.reason = Stopped, ls.By, ls.Reason
		if d.reason == "" {
			d.reason = stopReason(d.by, m.cfg.IdleAfter)
		}
	case ls.State == "failed":
		d.state, d.by, d.reason = Failed, ByError, cmp.Or(ls.Reason, "the device stopped by itself")
	default:
		d.state, d.by, d.reason = Failed, ByError, "the device stopped by itself"
	}
	state, reason := d.state, d.reason
	m.mu.Unlock()
	m.changed(d)
	if m.cfg.Note != nil {
		if state == Failed {
			m.cfg.Note(d.thread, FailedNote+reason)
		} else {
			m.cfg.Note(d.thread, "The Android device was stopped: "+reason)
		}
	}
}

// knownBy: by is one of a stop's (not error's, which is a failure's).
func knownBy(by string) bool {
	switch by {
	case ByIdle, ByUser, ByAgent, ByChat, ByMachine:
		return true
	}
	return false
}

// FailedNote starts the transcript's line for a device that failed by itself (a crash, out of
// memory): the control plane tells the agent too.
const FailedNote = "The Android device failed: "

func stopReason(by string, idle time.Duration) string {
	switch by {
	case ByIdle:
		return fmt.Sprintf("no adb use for %d min", int(idle.Minutes()))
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

// ---------- lists ----------

func (m *Manager) statusOf(d *device) Status {
	p, _ := ProfileByID(d.profile)
	s := Status{Thread: d.thread, Project: d.project, State: d.state, Reason: d.reason, By: d.by,
		StartedAt: d.started, LastUsed: d.used, StoppedAt: d.ended, API: d.api, Profile: d.profile,
		Width: p.Width, Height: p.Height, Density: p.Density, BootMs: d.bootMs, IdleAfter: m.cfg.IdleAfter}
	if d.progress != nil {
		pc := *d.progress
		s.Progress = &pc
	}
	if d.state == Running || d.state == Starting || d.state == Stopping {
		s.CPUs = guestCPUs
		s.MemLimit = int64(unitMemMB) << 20
		s.MemUsed = cgroupMemory(d.cgroup)
		if d.state == Running {
			s.IdleAt = d.used.Add(m.cfg.IdleAfter)
		}
	} else {
		s.StartedAt = time.Time{}
	}
	return s
}

// List is every chat's device this machine knows (running, or stopped with its disk).
func (m *Manager) List() []Status {
	m.mu.Lock()
	ds := make([]*device, 0, len(m.devs))
	for _, d := range m.devs {
		ds = append(ds, d)
	}
	m.mu.Unlock()
	var out []Status
	for _, d := range ds {
		m.mu.Lock()
		s := m.statusOf(d)
		attached := d.ln != nil
		m.mu.Unlock()
		if s.State == Stopped {
			if _, err := os.Stat(m.devDir(d.thread)); err != nil {
				if !attached || s.API == 0 {
					continue // (nothing on disk, never started: nothing to list)
				}
			}
		}
		s.DiskOwn = dirSize(m.devDir(d.thread))
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Thread < out[j].Thread })
	return out
}

// Get is one chat's device (false: none).
func (m *Manager) Get(thread string) (Status, bool) {
	m.mu.Lock()
	d := m.devs[thread]
	if d == nil {
		m.mu.Unlock()
		return Status{}, false
	}
	s := m.statusOf(d)
	attached := d.ln != nil
	m.mu.Unlock()
	if s.State == Stopped {
		if _, err := os.Stat(m.devDir(thread)); err != nil && (!attached || s.API == 0) {
			return Status{}, false // (as List: nothing on disk, never started)
		}
	}
	s.DiskOwn = dirSize(m.devDir(thread))
	return s, true
}

// State is a chat's device's state alone (no disk read): for the chats' rows.
func (m *Manager) State(thread string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.devs[thread]; d != nil {
		return d.state, true
	}
	return "", false
}

// Running counts the devices that run or start (the machine's limit counts them), with
// their chats.
func (m *Manager) Running() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for t, d := range m.devs {
		if d.state == Running || d.state == Starting || d.state == Preparing || d.state == Stopping {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func (m *Manager) changed(d *device) {
	m.mu.Lock()
	stopped := d.state == Stopped || d.state == Failed
	m.mu.Unlock()
	if stopped {
		m.markStopped(d.thread)
	}
	if m.cfg.Changed == nil {
		return
	}
	m.mu.Lock()
	s := m.statusOf(d)
	m.mu.Unlock()
	s.DiskOwn = dirSize(m.devDir(d.thread))
	m.cfg.Changed(s)
}

func (m *Manager) setState(d *device, state string, p *Progress) {
	m.mu.Lock()
	d.state, d.progress = state, p
	if state != Stopped && state != Failed {
		d.reason, d.by = "", ""
	}
	m.mu.Unlock()
	m.changed(d)
}

func (m *Manager) machine() string {
	if m.cfg.Machine != "" {
		return m.cfg.Machine
	}
	return "this machine"
}

// ErrRunning: a running device's disk can't be freed.
var ErrRunning = errors.New("the Android device runs for this chat: stop it first")
