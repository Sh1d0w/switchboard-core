package chatweb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// StartOpts is what the agent asked for.
type StartOpts struct {
	Fresh         bool // start from an empty profile: sign-ins, site data and downloads go
	Width, Height int  // the viewport (0: DefaultWidth × DefaultHeight)
	Limit         int  // browsers at once on this machine (0: no limit)
	// MemCap and DiskCap are this start's caps (0: the defaults, 2 GiB each); WebGL turns
	// software WebGL on (D15: --enable-unsafe-swiftshader, the project's switch)
	MemCap, DiskCap int64
	WebGL           bool
}

// The default viewport: a laptop's page.
const (
	DefaultWidth  = 1280
	DefaultHeight = 800
)

// ErrLimit: the machine runs as many browsers as it may.
type ErrLimit struct{ Machine, Holders string }

func (e ErrLimit) Error() string {
	return fmt.Sprintf("%s runs as many browsers as it may (%s): stop one first", e.Machine, e.Holders)
}

// ErrOther: the chat's browser runs with another viewport.
var ErrOther = errors.New("this chat's browser runs with another viewport: stop it first")

// startTimeout bounds a start, its preparation included (the root's first build and Chrome's
// 200 MB download on a slow line).
const startTimeout = time.Hour

// Start starts a chat's browser (preparing the machine's root first if it must) and waits
// until Chrome runs with its sandbox active, or says why not. It is the agent's start (or
// the user's): it ends the hold of the user's Stop (lazy.go).
func (m *Manager) Start(ctx context.Context, thread, project string, o StartOpts) (Status, error) {
	return m.startFor(ctx, thread, project, o, false)
}

// startFor is Start; lazy is a debugging request's start (lazy.go): it takes the browser that
// runs whatever its viewport, and starts none while the user's Stop holds.
func (m *Manager) startFor(ctx context.Context, thread, project string, o StartOpts, lazy bool) (Status, error) {
	if !validThread(thread) {
		return Status{}, errors.New("bad chat id")
	}
	o.Width, o.Height = cmp.Or(o.Width, DefaultWidth), cmp.Or(o.Height, DefaultHeight)
	if o.Width < minSide || o.Width > maxSide || o.Height < minSide || o.Height > maxSide {
		return Status{}, fmt.Errorf("a viewport of %d × %d: each side is %d to %d", o.Width, o.Height, minSide, maxSide)
	}
	if c := m.Capability(); !c.Runs {
		return Status{}, errors.New("agents' browser can't run on " + m.machine() + ": " + c.Reason)
	}
	if o.MemCap < 0 || o.DiskCap < 0 {
		return Status{}, errors.New("a cap below zero")
	}
	if !o.Fresh {
		if n, c := m.diskOwn(thread), cmp.Or(o.DiskCap, m.cfg.DiskCap); n > c {
			return Status{}, errors.New(diskFull(n, c))
		}
	}
	for {
		m.mu.Lock()
		if f := m.freeing[thread]; f != nil { // (its files are going: start once they're gone)
			m.mu.Unlock()
			select {
			case <-f.gone:
				continue
			case <-ctx.Done():
				return Status{}, ctx.Err()
			}
		}
		d := m.webLocked(thread)
		if project != "" {
			d.project = project
		}
		if b := d.boot; b != nil { // (a start under way: wait for it, then look again)
			m.mu.Unlock()
			select {
			case <-b:
				continue
			case <-ctx.Done():
				return Status{}, ctx.Err()
			}
		}
		if d.state == Running || d.state == Stopping {
			same := lazy || d.width == o.Width && d.height == o.Height && !o.Fresh
			state := d.state
			m.mu.Unlock()
			if state == Stopping {
				select {
				case <-time.After(time.Second):
					continue
				case <-ctx.Done():
					return Status{}, ctx.Err()
				}
			}
			if !same {
				if o.Fresh {
					return Status{}, errors.New("the browser runs: stop it first to start it fresh")
				}
				return Status{}, ErrOther
			}
			s, _ := m.Get(thread)
			return s, nil
		}
		if o.Limit > 0 {
			var holders []string
			for t, x := range m.webs {
				if t != thread && x.state != Stopped && x.state != Failed {
					holders = append(holders, t)
				}
			}
			if len(holders) >= o.Limit {
				m.mu.Unlock()
				sort.Strings(holders)
				return Status{}, ErrLimit{Machine: m.machine(), Holders: strings.Join(holders, ", ")}
			}
		}
		if lazy && d.held {
			m.mu.Unlock()
			return Status{}, ErrHeld
		}
		// The agent's start ends the user's hold, and says so in the state file before
		// anything can fail: one written only by the start's own save (after the root and
		// the folders) would keep the hold where the start failed first, and the next run of
		// this machine's agent would read it back.
		unheld := d.held
		d.held = false
		if unheld {
			m.mu.Unlock()
			if _, err := os.Stat(m.statePath(thread)); err == nil {
				if err := m.save(d); err != nil {
					return Status{}, err
				}
			}
			continue // (looked at again: anything may have changed meanwhile)
		}
		// The start runs on its own clock: a caller that stops waiting leaves it going, and a
		// second call waits for it. A stop or the chat's end cancel it.
		boot := make(chan struct{})
		bctx, cancel := context.WithTimeout(context.Background(), startTimeout)
		d.boot, d.bootErr, d.cancelBoot, d.stopBy, d.stopWhy = boot, nil, cancel, "", ""
		d.gen++
		d.state, d.reason, d.by, d.progress = Preparing, "", "", nil
		m.mu.Unlock()
		go func() {
			err := m.start(bctx, d, o)
			m.mu.Lock()
			cancelled := bctx.Err() != nil && d.stopBy != ""
			d.bootErr = err
			switch {
			case err != nil && cancelled: // (stopped while it started: Stop records who)
				d.state, d.by, d.reason, d.progress, d.ended = Stopped, d.stopBy, cmp.Or(d.stopWhy, stopReason(d.stopBy, m.cfg.IdleAfter)), nil, time.Now()
			case err != nil:
				d.state, d.by, d.reason, d.progress, d.ended = Failed, ByError, clip(err.Error(), 400), nil, time.Now()
			}
			m.mu.Unlock()
			m.changed(d) // (before anyone waiting goes on: a stop's changes come after it)
			m.mu.Lock()
			d.boot, d.cancelBoot = nil, nil
			close(boot)
			m.mu.Unlock()
			cancel()
		}()
		select {
		case <-boot:
		case <-ctx.Done():
			return Status{}, ctx.Err()
		}
		m.mu.Lock()
		err := d.bootErr
		m.mu.Unlock()
		if err != nil {
			return Status{}, err
		}
		s, _ := m.Get(thread)
		return s, nil
	}
}

// noMemoryCap: a user manager without the memory controller takes MemoryMax= and applies
// nothing; no browser runs without its cap.
const noMemoryCap = "this machine's systemd doesn't apply the browser's memory limit to Switchboard's units (the memory controller isn't delegated to its user): the browser wasn't started"

func (m *Manager) start(ctx context.Context, d *browser, o StartOpts) error {
	m.changed(d)
	if !m.RootReady() {
		err := m.Prepare(ctx, func(p Progress) {
			m.mu.Lock()
			d.progress = &p
			m.mu.Unlock()
			m.changed(d)
		})
		if err != nil {
			return err
		}
	}
	m.mu.Lock()
	d.state, d.progress = Starting, nil
	m.mu.Unlock()
	m.changed(d)
	t0 := time.Now()
	unit := m.UnitName(d.thread)
	// (a failed one's leftovers; before the folder is touched: nothing of the units' user
	// runs on it while it is made ready)
	_ = m.units.Stop(ctx, unit)
	if err := m.chatFolders(d.thread, o.Fresh); err != nil {
		return fmt.Errorf("the browser's folders: %w", err)
	}
	m.mu.Lock()
	d.width, d.height, d.started, d.used, d.version = o.Width, o.Height, time.Now(), time.Now(), ""
	d.memCap, d.diskCap, d.webgl = cmp.Or(o.MemCap, unitMem), cmp.Or(o.DiskCap, m.cfg.DiskCap), o.WebGL
	memCap := d.memCap
	m.mu.Unlock()
	if err := m.save(d); err != nil {
		return err
	}
	if err := m.serveNet(d); err != nil {
		return fmt.Errorf("the browser's network: %w", err)
	}
	p, _, _ := m.planNow()
	spec := LaunchSpec{Mode: p.mode.String(), OwnPIDs: p.ownPIDs, PIDsUnit: p.pidsUnit,
		Chrome: Pins().Chrome.Version, Width: o.Width, Height: o.Height, WebGL: o.WebGL,
		IdleS: int(m.cfg.IdleAfter.Seconds()), AgentS: int(agentGone.Seconds()), StartS: 60}
	us, err := m.unitFor(d.thread, spec, memCap)
	if err != nil {
		m.stopNet(d)
		return err
	}
	_ = sidecar.RemoveBeneath(m.chatDir(d.thread), stateFile, "run")
	if err := m.units.Start(ctx, unit, us); err != nil {
		// (a start cut short, by a stop or the chat's end, may have made the unit all the same)
		_ = m.units.Stop(context.Background(), unit)
		m.stopNet(d)
		return err
	}
	cg := m.units.Cgroup(ctx, unit)
	if !sidecar.MemoryCapped(cg, us.MemoryMax) {
		_ = m.units.Stop(context.Background(), unit)
		m.stopNet(d)
		return errors.New(noMemoryCap)
	}
	m.mu.Lock()
	d.cgroup = cg
	m.mu.Unlock()
	st, err := m.waitStart(ctx, d, unit)
	if err != nil {
		_ = m.units.Stop(context.Background(), unit)
		m.stopNet(d)
		return err
	}
	m.mu.Lock()
	d.state, d.startMs, d.used, d.version = Running, time.Since(t0).Milliseconds(), time.Now(), unitVersion(st.Version)
	m.mu.Unlock()
	if note := unitWords(st.Note, ""); note != "" && m.cfg.Note != nil {
		m.cfg.Note(d.thread, note)
	}
	return nil
}

// chatFolders makes a chat's folders ready for its unit: the unit's own (profile, cache,
// share, run) its user's and no one else's, net this process's (the unit has it read-only).
// fresh empties the profile and the shared folder first.
func (m *Manager) chatFolders(t string, fresh bool) error {
	dir := m.chatDir(t)
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o711)
	if fresh {
		// (RemoveAll follows no link: the folders are the unit's to write)
		if err := os.RemoveAll(filepath.Join(dir, "profile")); err != nil {
			return err
		}
		if err := emptyShare(dir); err != nil {
			return err
		}
	}
	if err := m.ownFolders(dir, "profile", "cache", "share", "share/downloads", "share/uploads", "run"); err != nil {
		return err
	}
	net := filepath.Join(dir, "net")
	if err := os.MkdirAll(net, 0o755); err != nil {
		return err
	}
	return os.Chmod(net, 0o755)
}

// emptyShare empties a chat's shared folder but keeps the folder itself: the chat's
// container has it bound at /sb/browser, and a folder made again would not be the one it
// sees.
func emptyShare(dir string) error {
	ents, err := os.ReadDir(filepath.Join(dir, "share"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range ents {
		if err := os.RemoveAll(filepath.Join(dir, "share", e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// ShareDir makes a chat's shared folder ready (its downloads/ and uploads/) and gives its
// path: the chat's container binds it read-write at /sb/browser, as the unit does (plan
// §3.5). It is the units' user's, which must be the user the chat's container runs as
// (owner): a chat of another user (a project's older one) gets none.
func (m *Manager) ShareDir(thread string, owner Owner) (string, error) {
	if !validThread(thread) {
		return "", errors.New("bad chat id")
	}
	uid := os.Getuid()
	if m.system {
		var err error
		if uid, _, err = sidecar.LookupUser(m.cfg.User); err != nil {
			return "", err
		}
	}
	if owner.UID != uid {
		return "", fmt.Errorf("the chat runs as user %d and its browser as %d: no shared folder", owner.UID, uid)
	}
	dir := m.chatDir(thread)
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o711)
	if err := m.ownFolders(dir, "share", "share/downloads", "share/uploads"); err != nil {
		return "", err
	}
	return filepath.Join(dir, "share"), nil
}

// ownFolders makes each of subs under dir a folder of the units' user (0700), never through a
// link the unit left there.
func (m *Manager) ownFolders(dir string, subs ...string) error {
	uid, gid := -1, -1
	if m.system {
		var err error
		if uid, gid, err = sidecar.LookupUser(m.cfg.User); err != nil {
			return err
		}
	}
	for _, sub := range subs {
		p := filepath.Join(dir, sub)
		if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !fi.IsDir() { // (a link the unit left: never followed)
			return fmt.Errorf("%s isn't a folder", sub)
		}
		if uid >= 0 {
			if err := os.Lchown(p, uid, gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// unitFor writes a browser's launch spec and gives its unit.
func (m *Manager) unitFor(t string, spec LaunchSpec, memCap int64) (UnitSpec, error) {
	unit, chat := m.UnitName(t), m.chatDir(t)
	us := UnitSpec{MemoryMax: cmp.Or(memCap, unitMem), CPUQuotaPct: unitCPUPct, User: m.cfg.User, Group: m.cfg.Group, AppArmor: AppArmorName}
	specPath := m.specPath(unit)
	if p, _, _ := m.planNow(); p.mode == modeChain {
		// (the launcher reads it on the host, as this process's user, before it moves into
		// the root it builds)
		spec.Root, spec.Chat, spec.UID = m.rootDir(), chat, chainUID
		b, _ := json.Marshal(spec)
		mode, program := os.FileMode(0o600), m.cfg.Program
		if m.cfg.Boxes != nil { // (the same paths in the container, whose user isn't this process's)
			mode, program = 0o644, sidecar.BoxProgram
			us.Binds = [][2]string{{chat, chat}}
			us.ROBinds = [][2]string{{spec.Root, spec.Root}, {filepath.Join(chat, "net"), filepath.Join(chat, "net")}, {specPath, specPath}}
		}
		if err := writeFileAtomic(specPath, b, mode); err != nil {
			return us, err
		}
		us.Argv = []string{program, "browser", "launch", specPath}
		return us, nil
	}
	b, _ := json.Marshal(spec)
	// (read by the unit's user, through its bind: nothing secret in it)
	if err := writeFileAtomic(specPath, b, 0o644); err != nil {
		return us, err
	}
	us.Root, us.Env = m.rootDir(), unitEnv
	us.Argv = []string{viewProg, "browser", "launch", viewSpec}
	for _, b := range chatBinds(chat) {
		if b[1] == viewNet {
			us.ROBinds = append(us.ROBinds, b)
		} else {
			us.Binds = append(us.Binds, b)
		}
	}
	us.ROBinds = append(us.ROBinds, [2]string{specPath, viewSpec}, [2]string{m.cfg.Program, viewProg})
	return us, nil
}

// waitStart waits for the launcher to say Chrome runs (or why it doesn't).
func (m *Manager) waitStart(ctx context.Context, d *browser, unit string) (launchState, error) {
	deadline := time.Now().Add(startWait)
	for time.Now().Before(deadline) {
		if st, err := m.launcherStatus(ctx, d.thread); err == nil && st.State == "running" {
			return st, nil
		}
		if ok, _ := m.units.Active(ctx, unit); !ok {
			if ls := m.lastState(d.thread); ls.Reason != "" {
				return ls, errors.New(unitWords(ls.Reason, "the browser's unit ended while it started"))
			}
			return launchState{}, errors.New("the browser's unit ended while it started")
		}
		select {
		case <-ctx.Done():
			return launchState{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return launchState{}, fmt.Errorf("the browser didn't start in %s", startWait)
}
