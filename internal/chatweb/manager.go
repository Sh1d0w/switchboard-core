package chatweb

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The manager runs a machine's browsers: one per chat, started on request, followed on a
// 15-second tick, stopped by request, by the launcher's own clock or with the chat, and its
// files freed when the chat is done. Its layout, under Dir (browser-sidecar plan §2.5):
//
//	shared/images/<ImageID>/root/  the read-only root (image.go)
//	shared/downloads/              the pinned Chrome's zip
//	shared/specs/<unit>.json       launch specs
//	state/<chat>.json              what a restarted manager adopts
//	chats/<chat>/profile/          --user-data-dir (kept across stops)
//	chats/<chat>/cache/            --disk-cache-dir (emptied at every stop)
//	chats/<chat>/share/            downloads/ and uploads/ (the chat's too: next phase)
//	chats/<chat>/run/              ctl.sock, cdp.sock, state.json, chrome.log (the unit's)
//	chats/<chat>/net/              egress.sock, loop.sock (the manager's; the unit's read-only)

const (
	// defaultIdle: no CDP use for this long, the browser stops (plan §7.1: 5 minutes while
	// the chat isn't working; the turn-aware 20 minutes comes with the control plane's side)
	defaultIdle = 5 * time.Minute
	agentGone   = 2 * time.Hour // the launcher stops its browser when no machine agent asked after it for this long
	startWait   = 90 * time.Second
	tickEvery   = 15 * time.Second
	stopWait    = 20 * time.Second
	// unitMem: 1.24 GB with ten real tabs, 1.84 GB with twenty (spike S5, the unit's
	// memory.current); past it Chrome fails with the reason and the agent starts it again
	unitMem = 2 << 30
	// DefaultDiskCap: what a chat's profile and shared folder may hold (plan §2.5, D4)
	DefaultDiskCap = 2 << 30
	maxSockConns   = 64
	// chainUID is Chrome's user inside the chain (any plain uid: it maps to the launcher's)
	chainUID = 1000
)

// Config is a Manager's.
type Config struct {
	Dir     string // where the browsers' files go (0700, this process's)
	Program string // this program (swbctl: the launcher), bound into the units
	Units   Units  // nil: systemd's, as this machine runs browsers (units.go), or Boxes
	// Boxes: this process is in a container itself (a Mac's helper), and so are the browsers
	Boxes *sidecar.Boxes
	// User and Group run the units (system units, as root; the chats' user)
	User, Group string
	IdleAfter   time.Duration // 0: 5 minutes
	DiskCap     int64         // 0: DefaultDiskCap
	Machine     string        // this machine's name, in the words agents see
	// Egress is the browser's way out: the chat's network policy. nil, or nil for a chat: no
	// network (the launcher's proxy refuses every request).
	Egress func(thread string) http.Handler
	// Changed is told of every change of a browser, Gone of one whose files went.
	Changed func(Status)
	Gone    func(thread string)
	// Note is a line for a chat's transcript.
	Note func(thread, text string)
	// LazyStart is asked when a debugging request finds a chat's browser stopped (D7,
	// lazy.go): the options to start it with, or why it may not start (the project's
	// browser is off, the machine runs as many as it may). nil: no lazy start, such a
	// request is answered 503 and the agent starts it with its tool.
	LazyStart func(ctx context.Context, thread string) (StartOpts, error)
	// Refused is told of the hosts a chat's browser was refused, coalesced (refusals.go):
	// the control plane's event, and for an askable one the network question's record.
	Refused func(thread string, r Refusal)
	// Build builds the root's folder tree from images/browser (Docker's build: DockerBuild).
	Build func(ctx context.Context, spec BuildSpec, progress func(line string)) error
	// Facts says how this machine is (nil: it is read, capability.go).
	Facts func() hostFacts
	// Size and Memory measure a folder beneath a chat's and a control group (nil: really).
	Size   func(root, rel string) int64
	Memory func(cgroup string) int64
}

// Units runs the browsers' units.
type Units = sidecar.Units

// UnitSpec is a browser's unit.
type UnitSpec = sidecar.UnitSpec

// Status is one chat's browser as the resource lists show it.
type Status struct {
	Thread, Project     string
	State, Reason, By   string
	Progress            *Progress
	StartedAt, LastUsed time.Time
	StoppedAt           time.Time
	MemUsed, MemLimit   int64
	DiskOwn             int64
	Width, Height       int
	StartMs             int64
	Version             string // Chrome's
	// Held: the user stopped it (no debugging request starts it again: lazy.go); WebGL: its
	// last start's switch
	Held, WebGL bool
	IdleAfter   time.Duration
	IdleAt      time.Time
}

// Progress is a preparation's step (the root's build, Chrome's download).
type Progress struct {
	Step, Text  string
	Done, Total int64
	Unit        string
}

type browser struct {
	thread, project   string
	owner             Owner
	ln                net.Listener // the chat's cdp.sock
	egress            *http.Server
	state, reason, by string
	progress          *Progress
	width, height     int
	version           string
	started, used     time.Time
	ended             time.Time
	startMs           int64
	cgroup            string
	boot              chan struct{} // closed when a start in progress ends
	bootErr           error
	cancelBoot        context.CancelFunc
	stopBy, stopWhy   string // who stopped it while it started, and why
	conns             int
	gen               int // its starts, counted: which run of it a tick looked at
	// the way to the chat's loopback (webrelay.go): the chat's web.sock and the runner's
	// parked connections to it, the unit's loop.sock
	web    net.Listener
	parked chan net.Conn
	loop   net.Listener
	// held: the user stopped it; no request starts it again until the agent does (lazy.go)
	held bool
	// its last start's caps and WebGL switch (StartOpts)
	memCap, diskCap int64
	webgl           bool
	// refusals: its pages' refused hosts, coalesced (refusals.go)
	refusals *refusals
}

// Owner is who a chat runs as (its cdp.sock's owner).
type Owner struct{ UID, GID int }

// Manager runs a machine's browsers.
type Manager struct {
	cfg     Config
	units   Units
	unitPre string
	// plan: how browsers run here; planErr why they can't ("": they can), planFix what fixes
	// that. Read through planNow: Recheck may change them (pmu).
	pmu     sync.RWMutex
	plan    plan
	planErr string
	planFix string
	ownUnit *unitsBox // the units planFor chose (nil: Config's own, kept)
	system  bool
	mu      sync.Mutex
	saveMu  sync.Mutex // state files: read and written in one step (save)
	webs    map[string]*browser
	prep    *prepJob
	freeing map[string]*freeMark
	uidOnce sync.Once
	uid     int
}

// New makes a Manager; Run starts its loop.
func New(cfg Config) (*Manager, error) {
	if cfg.IdleAfter == 0 {
		cfg.IdleAfter = defaultIdle
	}
	if cfg.DiskCap == 0 {
		cfg.DiskCap = DefaultDiskCap
	}
	if cfg.Facts == nil {
		cfg.Facts = readFacts
	}
	system := os.Geteuid() == 0
	if cfg.Boxes != nil {
		read := cfg.Facts
		cfg.Facts = func() hostFacts { h := read(); h.boxes = true; return h }
		if cfg.Units == nil {
			cfg.Units = boxUnits(*cfg.Boxes)
		}
	}
	p, why, fix := planFor(cfg.Facts())
	var box *unitsBox
	if cfg.Units == nil {
		box = &unitsBox{}
		box.set(webUnits(p))
		cfg.Units = box
	}
	for _, d := range []string{cfg.Dir, filepath.Join(cfg.Dir, "chats"), filepath.Join(cfg.Dir, "state"),
		filepath.Join(cfg.Dir, "shared", "specs"), filepath.Join(cfg.Dir, "shared", "images"), filepath.Join(cfg.Dir, "shared", "downloads")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// (the units' user goes through the data folder to the root, its spec and its chat's)
	for _, d := range []string{cfg.Dir, filepath.Join(cfg.Dir, "chats")} {
		_ = os.Chmod(d, 0o711)
	}
	for _, d := range []string{"shared", "shared/specs", "shared/images"} {
		_ = os.Chmod(filepath.Join(cfg.Dir, d), 0o755)
	}
	return &Manager{cfg: cfg, units: cfg.Units, unitPre: sidecar.UnitPrefix(unitPrefix, cfg.Dir), plan: p, planErr: why, planFix: fix,
		ownUnit: box, system: system, webs: map[string]*browser{}}, nil
}

// planNow is how browsers run here now, or why they can't (and the fix).
func (m *Manager) planNow() (plan, string, string) {
	m.pmu.RLock()
	defer m.pmu.RUnlock()
	return m.plan, m.planErr, m.planFix
}

// Recheck reads the machine's facts again (after Set up loaded the AppArmor profile, an
// administrator turned user namespaces on): a machine that couldn't run browsers may now.
// One that could keeps its plan: browsers may be running under it.
func (m *Manager) Recheck() Capability {
	m.pmu.Lock()
	if m.planErr != "" {
		p, why, fix := planFor(m.cfg.Facts())
		m.plan, m.planErr, m.planFix = p, why, fix
		if why == "" && m.ownUnit != nil {
			m.ownUnit.set(webUnits(p))
		}
	}
	m.pmu.Unlock()
	return m.Capability()
}

// unitsBox is the units planFor chose, swapped by Recheck.
type unitsBox struct{ v atomic.Value }

type unitsVal struct{ u Units }

func (b *unitsBox) set(u Units) { b.v.Store(unitsVal{u}) }
func (b *unitsBox) get() Units  { return b.v.Load().(unitsVal).u }
func (b *unitsBox) Start(ctx context.Context, name string, s UnitSpec) error {
	return b.get().Start(ctx, name, s)
}
func (b *unitsBox) Stop(ctx context.Context, name string) error { return b.get().Stop(ctx, name) }
func (b *unitsBox) Active(ctx context.Context, name string) (bool, error) {
	return b.get().Active(ctx, name)
}
func (b *unitsBox) List(ctx context.Context) ([]string, error) { return b.get().List(ctx) }
func (b *unitsBox) Cgroup(ctx context.Context, name string) string {
	return b.get().Cgroup(ctx, name)
}

// IdleAfter is the idle rule's time.
func (m *Manager) IdleAfter() time.Duration { return m.cfg.IdleAfter }

// Run follows the browsers until ctx ends: it adopts the ones a previous run left running and
// stops units nothing knows.
func (m *Manager) Run(ctx context.Context) {
	m.adopt(ctx)
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.mu.Lock()
			for _, d := range m.webs {
				if d.ln != nil { // (this process ends: the next one takes the socket again, and the chat waits for it)
					_ = sidecar.CloseKeep(d.ln)
				}
				d.closeWebLocked()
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
func (m *Manager) specPath(unit string) string {
	return filepath.Join(m.cfg.Dir, "shared", "specs", unit+".json")
}

// UnitName is the unit of a chat's browser. Its prefix names this manager's folder: servers
// and machine agents sharing one computer's systemd each keep to their own units.
func (m *Manager) UnitName(t string) string { return m.unitPre + t }

// savedWeb is a browser's state file: what a restarted manager needs to adopt it.
type savedWeb struct {
	Thread, Project string
	Width, Height   int
	Started         time.Time
	Held            bool  `json:",omitempty"` // the user stopped it (lazy.go)
	MemCap, DiskCap int64 `json:",omitempty"`
	WebGL           bool  `json:",omitempty"`
}

// save writes a browser's state file. The state is read and written in one step (saveMu):
// two saves of one browser can't land in the other order than they read it, so the file ends
// with the browser's latest state (a hold the user's Stop set, the agent's start cleared).
func (m *Manager) save(d *browser) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	s := savedWeb{Thread: d.thread, Project: d.project, Width: d.width, Height: d.height, Started: d.started, Held: d.held,
		MemCap: d.memCap, DiskCap: d.diskCap, WebGL: d.webgl}
	m.mu.Unlock()
	b, _ := json.Marshal(s)
	return writeFileAtomic(m.statePath(d.thread), b, 0o600)
}

func (m *Manager) webLocked(t string) *browser {
	d := m.webs[t]
	if d == nil {
		d = &browser{thread: t, state: Stopped}
		m.webs[t] = d
	}
	return d
}

// adopt takes over the browsers still running from before (an agent restart or update), and
// stops units of chats this machine has no state for.
func (m *Manager) adopt(ctx context.Context) {
	names, err := m.units.List(ctx)
	if err != nil {
		log.Printf("browsers: units: %v", err)
	}
	for _, n := range names {
		t, mine := strings.CutPrefix(n, m.unitPre)
		if !mine {
			continue
		}
		var s savedWeb
		b, err := os.ReadFile(m.statePath(t))
		if !validThread(t) || err != nil || json.Unmarshal(b, &s) != nil || s.Thread != t {
			log.Printf("browsers: stopping %s (no chat of it here)", n)
			_ = m.units.Stop(ctx, n)
			continue
		}
		if ok, _ := m.units.Active(ctx, n); !ok {
			_ = m.units.Stop(ctx, n) // (a failed one's leftovers)
			continue
		}
		cg := m.units.Cgroup(ctx, n)
		m.mu.Lock()
		d := m.webLocked(t)
		d.project, d.width, d.height, d.started, d.used = s.Project, s.Width, s.Height, s.Started, time.Now()
		d.state, d.cgroup, d.held = Running, cg, s.Held
		d.memCap, d.diskCap, d.webgl = s.MemCap, s.DiskCap, s.WebGL
		m.mu.Unlock()
		if err := m.serveNet(d); err != nil {
			log.Printf("browsers: %s: its network: %v", t, err)
		}
		m.changed(d)
		if m.cfg.Note != nil {
			m.cfg.Note(t, RestartedNote)
		}
	}
	ents, _ := os.ReadDir(filepath.Join(m.cfg.Dir, "state"))
	for _, e := range ents {
		t, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validThread(t) {
			continue
		}
		var s savedWeb
		if b, err := os.ReadFile(m.statePath(t)); err != nil || json.Unmarshal(b, &s) != nil {
			continue
		}
		m.mu.Lock()
		if _, there := m.webs[t]; !there {
			d := m.webLocked(t)
			d.project, d.width, d.height, d.held = s.Project, s.Width, s.Height, s.Held
			d.memCap, d.diskCap, d.webgl = s.MemCap, s.DiskCap, s.WebGL
			d.state, d.by = Stopped, ByMachine
			d.ended = m.stoppedAt(t)
		}
		m.mu.Unlock()
	}
}

// ---------- following them ----------

// dialRun connects to a socket in a browser's run folder, which is its unit's to write: no
// link below the chat's own folder is followed, and only a socket of the units' user's is
// taken (sidecar.DialBeneath).
func (m *Manager) dialRun(ctx context.Context, t, name string) (net.Conn, error) {
	return sidecar.DialBeneath(ctx, m.chatDir(t), m.unitUID(), "run", name)
}

// unitUID is the user the units run as (-1: unknown, not checked).
func (m *Manager) unitUID() int {
	if !m.system {
		return os.Getuid()
	}
	m.uidOnce.Do(func() {
		m.uid = -1
		if uid, _, err := sidecar.LookupUser(m.cfg.User); err == nil {
			m.uid = uid
		}
	})
	return m.uid
}

func (m *Manager) ctlClient(t string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return m.dialRun(ctx, t, ctlSock) },
		DisableKeepAlives: true,
	}}
}

// launcherStatus asks a running launcher how its browser is.
func (m *Manager) launcherStatus(ctx context.Context, t string) (launchState, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://browser/status", nil)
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

// UsedAfter asks a running browser's launcher when the agent last used it (the manager's
// own record moves at its tick only) and says whether that was after t: an idle stop
// decided on an older record holds off (core's idle rule). A browser that doesn't run, or
// doesn't answer, wasn't.
func (m *Manager) UsedAfter(ctx context.Context, thread string, t time.Time) bool {
	m.mu.Lock()
	b := m.webs[thread]
	running := b != nil && b.state == Running
	m.mu.Unlock()
	if !running {
		return false
	}
	st, err := m.launcherStatus(ctx, thread)
	if err != nil || st.State != "running" {
		return false
	}
	m.mu.Lock()
	used := b.used
	if u := time.UnixMilli(st.LastUse); st.LastUse > 0 && u.After(used) && !u.After(time.Now()) {
		b.used, used = u, u
	}
	m.mu.Unlock()
	return used.After(t)
}

// lastState is what the launcher wrote last (why it stopped).
func (m *Manager) lastState(t string) launchState {
	var st launchState
	f, err := sidecar.OpenFileBeneath(m.chatDir(t), "run", stateFile)
	if err != nil {
		return st
	}
	defer f.Close()
	_ = json.NewDecoder(io64k(f)).Decode(&st)
	return st
}

// diskOwn is what a chat's profile and shared folder take (the cap's measure), walked
// without following any link: both folders are the unit's to write.
func (m *Manager) diskOwn(t string) int64 {
	size := m.cfg.Size
	if size == nil {
		size = func(root, rel string) int64 { return sidecar.SizeBeneath(root, rel) }
	}
	return size(m.chatDir(t), "profile") + size(m.chatDir(t), "share")
}

func (m *Manager) tick(ctx context.Context) {
	m.mu.Lock()
	var run []*browser
	gens := map[*browser]int{}
	for _, d := range m.webs {
		if d.state == Running {
			run = append(run, d)
			gens[d] = d.gen
		}
	}
	m.mu.Unlock()
	for _, d := range run {
		if n, c := m.diskOwn(d.thread), m.diskCapOf(d); n > c {
			_ = m.stopFailed(ctx, d.thread, ByDisk, diskFull(n, c))
			continue
		}
		st, err := m.launcherStatus(ctx, d.thread)
		if err == nil && st.State == "running" {
			m.mu.Lock()
			if st.LastUse > 0 {
				if u := time.UnixMilli(st.LastUse); u.After(d.used) {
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

// diskFull is the reason a browser over its disk cap c fails with (n: what it holds).
func diskFull(n, c int64) string {
	if n >= sidecar.SizeTooDeep {
		return "the browser's folders are nested too deep to measure: free its files or start it fresh"
	}
	return fmt.Sprintf("the browser's files (%s) passed its %s: free them or start it fresh", gb(n), gb(c))
}

// diskCapOf is a browser's disk cap: its start's, else the manager's.
func (m *Manager) diskCapOf(d *browser) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cmp.Or(d.diskCap, m.cfg.DiskCap)
}

func gb(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// ended records a browser whose unit is gone by itself (its launcher's clock, a crash): the
// run the tick looked at (gen). One stopped and started again since is another run, whose
// unit and network aren't this one's to take down; the state is taken (Stopping) before
// anything is, so no start of the chat begins under the cleaning up.
func (m *Manager) ended(ctx context.Context, d *browser, gen int) {
	m.mu.Lock()
	if d.state != Running || d.gen != gen {
		m.mu.Unlock()
		return
	}
	d.state = Stopping
	m.mu.Unlock()
	ls := m.lastState(d.thread)
	_ = m.units.Stop(ctx, m.UnitName(d.thread)) // (a failed unit's leftovers)
	m.stopNet(d)
	m.dropCache(d.thread)
	m.mu.Lock()
	if d.state != Stopping { // (a stop asked for meanwhile has said how it ended)
		m.mu.Unlock()
		return
	}
	d.ended, d.cgroup = time.Now(), ""
	// (the last word is a file in the unit's own folder: only a known `by`, the reason clipped)
	switch {
	case ls.State == "stopped" && knownBy(ls.By):
		d.state, d.by, d.reason = Stopped, ls.By, unitWords(ls.Reason, stopReason(ls.By, m.cfg.IdleAfter))
	case ls.State == "failed":
		d.state, d.by, d.reason = Failed, ByError, unitWords(ls.Reason, "the browser stopped by itself")
	default:
		d.state, d.by, d.reason = Failed, ByError, "the browser stopped by itself"
	}
	state, reason := d.state, d.reason
	m.mu.Unlock()
	m.changed(d)
	if m.cfg.Note != nil {
		if state == Failed {
			m.cfg.Note(d.thread, FailedNote+reason)
		} else {
			m.cfg.Note(d.thread, "The browser was stopped: "+reason)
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

// FailedNote starts the transcript's line for a browser that failed by itself.
const FailedNote = "The browser failed: "

// RestartedNote is the transcript's line for a browser that kept running while Switchboard
// (this process: it relays cdp.sock) restarted. The agent's connections to it ran through the
// old process and were closed; new ones work at once (the runner's relay waits for the socket).
const RestartedNote = "Switchboard restarted: the browser kept running with its pages; the agent's connections to it were closed"

func stopReason(by string, idle time.Duration) string {
	switch by {
	case ByUser:
		return "you stopped it"
	case ByAgent:
		return "the agent stopped it"
	case ByIdle:
		return fmt.Sprintf("no use for %d min", int(idle.Minutes()))
	case ByChat:
		return "the chat stopped"
	case ByDisk:
		return "its files passed the disk cap"
	}
	return "the machine stopped it"
}

func (m *Manager) statusOf(d *browser) Status {
	s := Status{Thread: d.thread, Project: d.project, State: d.state, Reason: d.reason, By: d.by, Progress: d.progress,
		Width: d.width, Height: d.height, StartMs: d.startMs, Version: d.version, IdleAfter: m.cfg.IdleAfter,
		Held: d.held, WebGL: d.webgl}
	if d.state == Running || d.state == Stopping {
		s.StartedAt, s.LastUsed = d.started, d.used
		s.IdleAt = d.used.Add(m.cfg.IdleAfter)
		s.MemLimit = cmp.Or(d.memCap, unitMem)
		if d.cgroup != "" {
			memory := m.cfg.Memory
			if memory == nil {
				memory = sidecar.CgroupMemory
			}
			s.MemUsed = memory(d.cgroup)
		}
	}
	if d.state == Stopped || d.state == Failed {
		s.StoppedAt = d.ended
	}
	return s
}

// List is every browser this manager knows, by chat.
func (m *Manager) List() []Status {
	m.mu.Lock()
	var all []Status
	for _, d := range m.webs {
		all = append(all, m.statusOf(d))
	}
	m.mu.Unlock()
	out := all[:0]
	for _, s := range all {
		if s.State == Stopped {
			if _, err := os.Lstat(filepath.Join(m.chatDir(s.Thread), "profile")); err != nil {
				continue // (an attached chat's that never started, or was freed: nothing to list)
			}
		}
		s.DiskOwn = m.diskOwn(s.Thread)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Thread < out[j].Thread })
	return out
}

// Get is a chat's browser.
func (m *Manager) Get(thread string) (Status, bool) {
	m.mu.Lock()
	d := m.webs[thread]
	if d == nil {
		m.mu.Unlock()
		return Status{}, false
	}
	s := m.statusOf(d)
	m.mu.Unlock()
	s.DiskOwn = m.diskOwn(thread)
	return s, true
}

// State is the state of a chat's browser, without measuring its disk or memory (for the chat
// rows, asked for each).
func (m *Manager) State(thread string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.webs[thread]; d != nil {
		return d.state, true
	}
	return "", false
}

// usesRoot: a browser in this state counts as a user of the machine's root (one that's
// stopping doesn't any more).
func usesRoot(state string) bool { return state == Running || state == Starting }

// UsersOf counts the root's users in a list already made; Users, without making one.
func UsersOf(l []Status) (n int) {
	for _, s := range l {
		if usesRoot(s.State) {
			n++
		}
	}
	return n
}

func (m *Manager) Users() (n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.webs {
		if usesRoot(d.state) {
			n++
		}
	}
	return n
}

// Running is the chats whose browser runs (or starts).
func (m *Manager) Running() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for t, d := range m.webs {
		if d.state != Stopped && d.state != Failed {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func (m *Manager) changed(d *browser) {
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
	s.DiskOwn = m.diskOwn(d.thread) // (as List and Get: a change without it would read as an empty disk)
	m.cfg.Changed(s)
}

func (m *Manager) machine() string { return cmp.Or(m.cfg.Machine, "this machine") }

// ErrRunning: the chat's browser runs.
var ErrRunning = errors.New("the browser runs for this chat: stop it first")

// ---------- the chat's socket ----------

// Attach serves cdp.sock and web.sock in a chat's socket folder (sockDir, which its container
// mounts). Each connection to cdp.sock is relayed to Chrome's debugging port through the
// launcher, which counts what the chat sends as use; while the browser doesn't run, its first
// debugging request starts it (lazy.go). web.sock takes the runner's parked connections, the
// browser's way to the chat's localhost (webrelay.go).
func (m *Manager) Attach(thread, project, sockDir string, owner Owner) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	path := filepath.Join(sockDir, cdpSock)
	// (one step under the lock: two attaches of a chat can't cross; see chatdev's Attach)
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.webs[thread]; d != nil {
		if d.ln != nil {
			d.ln.Close()
			d.ln = nil
		}
		d.closeWebLocked()
	}
	_ = os.Remove(path)
	ln, err := sidecar.ListenUnix(path)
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
	d := m.webLocked(thread)
	if err := m.serveWebLocked(d, sockDir, owner); err != nil {
		ln.Close()
		return err
	}
	d.ln, d.owner = ln, owner
	if project != "" {
		d.project = project
	}
	go m.accept(d, ln)
	return nil
}

func (m *Manager) accept(d *browser, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		m.mu.Lock()
		ok := d.conns < maxSockConns
		if ok {
			d.conns++
		}
		m.mu.Unlock()
		if !ok {
			c.Close()
			continue
		}
		go func() {
			defer func() {
				m.mu.Lock()
				d.conns--
				m.mu.Unlock()
			}()
			m.serveChat(d, c)
		}()
	}
}

// relay joins a connection of the chat's to Chrome's debugging port, through the launcher.
func (m *Manager) relay(d *browser, c net.Conn) {
	defer c.Close()
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	up, err := m.dialRun(dctx, d.thread, cdpSock)
	cancel()
	if err != nil {
		return
	}
	defer up.Close()
	fromAgent, fromChrome := m.navTaps(d.thread)
	done := make(chan struct{})
	go func() {
		tapCopy(up, c, fromAgent)
		sidecar.CloseWrite(up)
		close(done)
	}()
	tapCopy(c, up, fromChrome)
	sidecar.CloseWrite(c)
	<-done
}

// navTaps read a relayed debugging connection for the agent's own navigations (Page.navigate,
// Target.createTarget, PUT /json/new?<url>): their hosts are marked (Navigated) before the
// command goes on to Chrome, so the refusal its request may meet is askable (refusals.go).
// Only the agent's commands mark a host, never a navigation of a page's own (a page can go
// anywhere by itself, and must not line up an "allow" card).
func (m *Manager) navTaps(thread string) (fromAgent, fromChrome *wsTap) {
	up := &atomic.Int32{}
	mark := func(raw string) {
		if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" {
			m.Navigated(thread, u.Hostname())
		}
	}
	fromAgent = &wsTap{client: true, max: 64 << 10, up: up,
		onHead: func(h []byte) {
			req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(h)))
			if err == nil && req.URL.Path == "/json/new" && req.URL.RawQuery != "" {
				if u, err := url.QueryUnescape(req.URL.RawQuery); err == nil {
					mark(u)
				}
			}
		},
		onMsg: func(op byte, p []byte) {
			if op != opText || !bytes.Contains(p, []byte(`"Page.navigate"`)) && !bytes.Contains(p, []byte(`"Target.createTarget"`)) {
				return
			}
			var cmd struct {
				Method string `json:"method"`
				Params struct {
					URL string `json:"url"`
				} `json:"params"`
			}
			if json.Unmarshal(p, &cmd) == nil && (cmd.Method == "Page.navigate" || cmd.Method == "Target.createTarget") {
				mark(cmd.Params.URL)
			}
		}}
	// (Chrome's side is read only for its answer to the upgrade: no message is kept)
	fromChrome = &wsTap{up: up}
	return fromAgent, fromChrome
}

// Release stops serving a chat's socket and leaves its browser to the idle rule (the chat's
// container is being made again; Attach serves the new one's).
func (m *Manager) Release(thread string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.webs[thread]; d != nil {
		if d.ln != nil {
			d.ln.Close()
			d.ln = nil
		}
		d.closeWebLocked()
	}
}

// Serves says whether the chat's cdp.sock is served (Attach, until a Release or Detach).
func (m *Manager) Serves(thread string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.webs[thread]
	return d != nil && d.ln != nil
}

// Detach stops serving a chat's socket and stops its browser (the chat stopped; its files
// are kept).
func (m *Manager) Detach(ctx context.Context, thread, by string) {
	m.DetachWhy(ctx, thread, by, "")
}

// DetachWhy is Detach with the stop's reason told (SwitchedOffReason: the project's browser
// was turned off).
func (m *Manager) DetachWhy(ctx context.Context, thread, by, why string) {
	m.Release(thread)
	_ = m.StopWhy(ctx, thread, by, why)
}

// SwitchedOffReason is why a browser stopped when its project's browser switch was turned off
// (by: user, as the switch is the user's; the reason tells it from the user's own Stop).
const SwitchedOffReason = "the browser was turned off for this project"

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

// ---------- its network ----------

// serveEgress serves the browser's egress socket (net/egress.sock, in a folder of this
// process's that the unit has read-only): the chat's network policy, through cfg.Egress. A
// chat without network gets no socket, and the launcher's proxy then refuses everything.
func (m *Manager) serveEgress(d *browser) error {
	m.stopEgress(d)
	if m.cfg.Egress == nil {
		return nil
	}
	h := m.cfg.Egress(d.thread)
	if h == nil {
		return nil
	}
	dir := filepath.Join(m.chatDir(d.thread), "net")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o755)
	path := filepath.Join(dir, egressSock)
	_ = os.Remove(path)
	ln, err := sidecar.ListenUnix(path)
	if err != nil {
		return err
	}
	if err := m.ownSocket(path); err != nil {
		ln.Close()
		return err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	m.mu.Lock()
	d.egress = srv
	m.mu.Unlock()
	// (the unit's side is not trusted with this process's descriptors)
	go func() { _ = srv.Serve(sidecar.LimitListener(ln, sidecar.MaxProxyConns)) }()
	return nil
}

// serveNet serves a browser's two ways out: its egress and the chat's loopback (a chat without
// network still reaches its own localhost).
func (m *Manager) serveNet(d *browser) error {
	if err := m.serveEgress(d); err != nil {
		return err
	}
	if err := m.serveLoop(d); err != nil {
		m.stopEgress(d)
		return err
	}
	return nil
}

func (m *Manager) stopNet(d *browser) {
	m.stopEgress(d)
	m.stopLoop(d)
}

// ownSocket: only the units' user (and this process) may connect.
func (m *Manager) ownSocket(path string) error {
	if m.system {
		uid, gid, err := sidecar.LookupUser(m.cfg.User)
		if err != nil {
			return err
		}
		if err := os.Lchown(path, uid, gid); err != nil {
			return err
		}
	}
	return os.Chmod(path, 0o600)
}

func (m *Manager) stopEgress(d *browser) {
	m.mu.Lock()
	srv := d.egress
	d.egress = nil
	m.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// ---------- stopping and freeing ----------

// Stop stops a chat's browser (its profile is kept): the launcher ends Chrome, then the
// unit goes.
func (m *Manager) Stop(ctx context.Context, thread, by string) error {
	return m.StopWhy(ctx, thread, by, "")
}

// StopWhy is Stop with the reason told ("": the one by gives).
func (m *Manager) StopWhy(ctx context.Context, thread, by, why string) error {
	return m.stop(ctx, thread, by, why, Stopped)
}

// stopFailed stops a browser that broke a limit: it ends failed, with the reason.
func (m *Manager) stopFailed(ctx context.Context, thread, by, why string) error {
	return m.stop(ctx, thread, by, why, Failed)
}

func (m *Manager) stop(ctx context.Context, thread, by, why, end string) error {
	m.mu.Lock()
	d := m.webs[thread]
	// The user's Stop holds whatever it finds: a browser that runs, one that starts (an
	// hour's preparation included), one already stopped. No request starts it again until
	// the agent does (lazy.go); the hold outlives a restart of this machine's agent. A stop
	// with its own reason (the project's switch turned off) is the user's too, but holds
	// nothing: the chat loses its socket instead, and gets it back when the switch is on.
	if d != nil && by == ByUser && why == "" && !d.held {
		d.held = true
		// (saved where the browser has a state: a chat that never had one gets none from it)
		if _, err := os.Stat(m.statePath(thread)); err == nil || d.boot != nil {
			defer func() { _ = m.save(d) }()
		}
	}
	if d == nil || (d.state == Stopped || d.state == Failed) && d.boot == nil {
		m.mu.Unlock()
		return nil
	}
	boot := d.boot
	if boot != nil && d.cancelBoot != nil { // (a start in progress is cancelled: it ends stopped, by this)
		d.stopBy, d.stopWhy = by, why
		d.cancelBoot()
	}
	m.mu.Unlock()
	if boot != nil {
		select {
		case <-boot:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	was := d.state
	if was == Stopped || was == Failed {
		m.mu.Unlock()
		return nil
	}
	d.state = Stopping
	m.mu.Unlock()
	m.changed(d)
	unit := m.UnitName(thread)
	reason := cmp.Or(why, stopReason(by, m.cfg.IdleAfter))
	if was == Running {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		req, _ := http.NewRequestWithContext(rctx, http.MethodPost, "http://browser/stop?by="+url.QueryEscape(by)+"&reason="+url.QueryEscape(reason), nil)
		if resp, err := m.ctlClient(thread).Do(req); err == nil {
			resp.Body.Close()
			for end := time.Now().Add(stopWait); time.Now().Before(end); {
				if ok, _ := m.units.Active(ctx, unit); !ok {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
		}
		cancel()
	}
	err := m.units.Stop(ctx, unit)
	m.stopNet(d)
	m.dropCache(thread)
	m.mu.Lock()
	d.state, d.by, d.ended, d.cgroup, d.progress, d.reason = end, by, time.Now(), "", nil, reason
	m.mu.Unlock()
	m.changed(d)
	if m.cfg.Note != nil {
		switch {
		case end == Failed:
			m.cfg.Note(thread, FailedNote+reason)
		case by != ByAgent && by != ByChat && by != ByMachine:
			m.cfg.Note(thread, "The browser was stopped: "+reason)
		}
	}
	return err
}

// dropCache removes a stopped browser's cache folder (the next start makes it again): Chrome's
// cache and its crash dumps, which hold page memory. The launcher empties it when it stops
// Chrome itself; one that was killed (the unit's stop timeout, its memory) leaves it.
func (m *Manager) dropCache(t string) {
	// (RemoveAll follows no link: the folder is the unit's to write)
	_ = os.RemoveAll(filepath.Join(m.chatDir(t), "cache"))
}

// StopAll stops every browser (the machine agent's uninstall, a server's end of service).
func (m *Manager) StopAll(ctx context.Context, by string) {
	for _, t := range m.Running() {
		_ = m.Stop(ctx, t, by)
	}
}

// Free removes a stopped browser's files (profile, downloads, everything of the chat's).
func (m *Manager) Free(thread string) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	m.mu.Lock()
	d := m.webs[thread]
	if d != nil && (d.boot != nil || d.state != Stopped && d.state != Failed) {
		m.mu.Unlock()
		return ErrRunning
	}
	if d != nil && d.ln == nil {
		delete(m.webs, thread)
	}
	done := m.freeingLocked(thread)
	m.mu.Unlock()
	err := m.removeKeepShare(thread)
	done()
	if err != nil {
		return err
	}
	if m.cfg.Gone != nil {
		m.cfg.Gone(thread)
	}
	return nil
}

// freeingLocked marks a chat's files as going (m.mu held): a Start waits until every
// returned func has said they're gone.
func (m *Manager) freeingLocked(thread string) func() {
	if m.freeing == nil {
		m.freeing = map[string]*freeMark{}
	}
	f := m.freeing[thread]
	if f == nil {
		f = &freeMark{gone: make(chan struct{})}
		m.freeing[thread] = f
	}
	f.n++
	return func() {
		m.mu.Lock()
		if f.n--; f.n == 0 {
			delete(m.freeing, thread)
			close(f.gone)
		}
		m.mu.Unlock()
	}
}

type freeMark struct {
	n    int
	gone chan struct{}
}

// removeKeepShare is remove for a chat that lives on (Free): its shared folder is emptied, not
// removed, since its container has that folder bound at /sb/browser.
func (m *Manager) removeKeepShare(thread string) error {
	dir := m.chatDir(thread)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return m.remove(thread)
	}
	if err != nil {
		return err
	}
	keep := false
	for _, e := range ents {
		if e.Name() == "share" && e.IsDir() && e.Type()&os.ModeSymlink == 0 {
			keep = true
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	if !keep {
		return m.remove(thread)
	}
	if err := emptyShare(dir); err != nil {
		return err
	}
	_ = os.Remove(m.specPath(m.UnitName(thread)))
	_ = os.Remove(m.stopPath(thread))
	if err := os.Remove(m.statePath(thread)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (m *Manager) remove(thread string) error {
	// (RemoveAll follows no link: the unit's own folders below may hold anything)
	if err := os.RemoveAll(m.chatDir(thread)); err != nil {
		return err
	}
	_ = os.Remove(m.specPath(m.UnitName(thread)))
	_ = os.Remove(m.stopPath(thread))
	if err := os.Remove(m.statePath(thread)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Forget stops a chat's browser and frees its files: the chat is done, archived, deleted or
// moved away.
func (m *Manager) Forget(ctx context.Context, thread string) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	m.mu.Lock()
	d := m.webs[thread]
	if d != nil {
		if d.ln != nil {
			d.ln.Close()
			d.ln = nil
		}
		d.closeWebLocked()
	}
	done := m.freeingLocked(thread)
	defer done()
	m.mu.Unlock()
	_, dirErr := os.Stat(m.chatDir(thread))
	_, stateErr := os.Stat(m.statePath(thread))
	if d != nil {
		_ = m.Stop(ctx, thread, ByChat)
	}
	if d != nil || dirErr == nil || stateErr == nil {
		_ = m.units.Stop(ctx, m.UnitName(thread)) // (whatever the state says: no unit stays on a folder that goes)
	}
	m.mu.Lock()
	delete(m.webs, thread)
	m.mu.Unlock()
	if err := m.remove(thread); err != nil {
		return err
	}
	if (dirErr == nil || stateErr == nil || d != nil) && m.cfg.Gone != nil {
		m.cfg.Gone(thread)
	}
	return nil
}

// Sweep stops the browsers and frees the files of chats keep doesn't hold (the server's list
// of chats this machine serves and keeps). It returns what it freed.
func (m *Manager) Sweep(ctx context.Context, keep func(thread string) bool) []string {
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
	for t := range m.webs {
		seen[t] = true
	}
	m.mu.Unlock()
	var freed []string
	for t := range seen {
		if !validThread(t) || keep(t) {
			continue
		}
		if err := m.Forget(ctx, t); err == nil {
			freed = append(freed, t)
		}
	}
	sort.Strings(freed)
	return freed
}

// StopUnitsOf stops the browser units of the manager whose folder is dir, of every kind
// (an uninstall, which may run as root for another user's install).
func StopUnitsOf(ctx context.Context, dir string, kinds ...Units) int {
	return sidecar.StopUnitsOf(ctx, unitPrefix, dir, kinds...)
}
