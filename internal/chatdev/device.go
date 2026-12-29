package chatdev

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// noMemoryCap is why a device (or a base's first boot) isn't run where its unit's memory
// limit isn't applied.
const noMemoryCap = "this machine's systemd doesn't apply the device's memory limit to Switchboard's units (the memory controller isn't delegated to its user): the device wasn't started"

// ---------- the chat's socket ----------

// Attach serves adb.sock in a chat's socket folder (sockDir, which its container mounts at
// /sb/sock): the chat's runner listens on 127.0.0.1:5555 and connects each connection
// through it, so the chat's own adb server finds the device as emulator-5554. While the
// device doesn't run, a connection is closed at once. owner: who the chat runs as.
func (m *Manager) Attach(thread, project, sockDir string, owner Owner) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	path := filepath.Join(sockDir, adbSock)
	// One step under the lock, so two attaches of a chat can't cross: a listener's close
	// removes its path by name, which crossed would be the other's new file. (A socket still
	// served goes first for the same reason.)
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.devs[thread]; d != nil && d.ln != nil {
		d.ln.Close()
		d.ln = nil
	}
	_ = os.Remove(path)
	ln, err := listenUnix(path)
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
	d := m.devLocked(thread)
	d.ln, d.sockDir, d.project, d.owner = ln, sockDir, project, owner
	go m.accept(d, ln)
	return nil
}

func (m *Manager) accept(d *device, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		m.mu.Lock()
		ok := d.state == Running && d.conns < maxSockConns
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
			m.relayADB(d, c)
		}()
	}
}

// relayADB connects one of the chat's adb connections to its device's adbd (through the
// launcher, which counts the bytes as use).
func (m *Manager) relayADB(d *device, c net.Conn) {
	defer c.Close()
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	up, err := m.dialRun(dctx, d.thread, adbSock)
	cancel()
	if err != nil {
		return
	}
	defer up.Close()
	// (the device's last use is the launcher's to say, which knows the manager's own rotation
	// questions from the chat's use: a connection isn't stamped here, or a viewer whose first
	// question starts the chat's adb server would count as the chat using its device)
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, c)
		closeWrite(up)
		close(done)
	}()
	_, _ = io.Copy(c, up)
	closeWrite(c)
	<-done
}

// Release stops serving a chat's socket and leaves its device to the idle rule: the chat's
// container is being made again (a restart on a new image or runner), and Attach serves the
// new one's socket.
func (m *Manager) Release(thread string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.devs[thread]; d != nil && d.ln != nil {
		d.ln.Close()
		d.ln = nil
	}
}

// Serves says whether the chat's adb.sock is served (Attach, until a Release or Detach).
func (m *Manager) Serves(thread string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.devs[thread]
	return d != nil && d.ln != nil
}

// Detach stops serving a chat's socket and stops its device (the chat stopped; its disk is
// kept).
func (m *Manager) Detach(ctx context.Context, thread, by string) {
	m.DetachWhy(ctx, thread, by, "")
}

// DetachWhy is Detach with the reason told ("": the one by gives): the project turned its
// devices off (SwitchedOffReason).
func (m *Manager) DetachWhy(ctx context.Context, thread, by, why string) {
	m.Release(thread)
	_ = m.StopWhy(ctx, thread, by, why)
}

// SwitchedOffReason is why a device stopped when its project's Android devices switch was
// turned off (by: user, as the switch is the user's; the reason tells it from the user's own
// Stop, "you stopped it").
const SwitchedOffReason = "Android devices were turned off for this project"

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

// ---------- the device's network ----------

// serveEgress serves the device's egress socket (net/egress.sock, in a folder of this
// process's that the unit has read-only): the chat's network policy, through cfg.Egress. A
// chat without network gets no socket: the relay then refuses everything.
func (m *Manager) serveEgress(d *device) error {
	m.stopEgress(d)
	if m.cfg.Egress == nil {
		return nil
	}
	h := m.cfg.Egress(d.thread)
	if h == nil {
		return nil
	}
	dir := m.netDir(d.thread)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o755)
	path := filepath.Join(dir, egressSock)
	_ = os.Remove(path)
	ln, err := listenUnix(path)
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

// ownSocket: only the units' user (and this process) may connect.
func (m *Manager) ownSocket(path string) error {
	if !m.system {
		return os.Chmod(path, 0o600)
	}
	uid, gid, err := lookupUser(m.cfg.User)
	if err != nil {
		return err
	}
	if err := os.Lchown(path, uid, gid); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func (m *Manager) stopEgress(d *device) {
	m.mu.Lock()
	srv := d.egress
	d.egress = nil
	m.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// ---------- starting ----------

// StartOpts is what the agent asked for.
type StartOpts struct {
	API     int
	Profile string
	Fresh   bool // start from the base again: this chat's apps and data go
	// OrAPI and OrProfile are for a start that names no API or Profile: those of the chat's
	// device while it runs (kept by Keep, stopped too), else these.
	OrAPI     int
	OrProfile string
	Keep      bool // never drop the device's apps and data: ErrKeep instead (a consult's start of its host's)
	Limit     int  // devices at once on this machine (0: no limit)
	// Holder names a chat for a refusal ("Fix login"); nil: its id.
	Holder func(thread string) string
}

// ErrLimit: the machine runs as many devices as it may.
type ErrLimit struct{ Machine, Holders string }

func (e ErrLimit) Error() string {
	return fmt.Sprintf("%s runs as many Android devices as it may already (%s); try later or ask the user", e.Machine, e.Holders)
}

// ErrOther: the chat's device runs with another version or shape.
var ErrOther = errors.New("this chat's device runs with another API level or shape: stop it first (switchboard_device_stop)")

// ErrKeep: a start that must keep the apps and data there would have made the device afresh.
var ErrKeep = errors.New("this would start the device afresh, dropping its apps and data (they belong to the chat you share it with): " +
	"start it without naming a version or shape; if that is refused too, ask that chat to start it (switchboard_send_message)")

// Start starts the chat's device (or answers at once if it runs as asked), preparing what
// it needs first. The chat must be attached (its socket served).
func (m *Manager) Start(ctx context.Context, thread, project string, o StartOpts) (Status, error) {
	if !validThread(thread) {
		return Status{}, errors.New("bad chat id")
	}
	// (what is named; the rest is looked at once it is known: a running device's own needs none)
	if _, _, err := (StartOpts{API: o.API, Profile: o.Profile}).resolve(0, ""); err != nil {
		return Status{}, err
	}
	if c := m.Capability(); c.Tier != TierDevice {
		return Status{}, errors.New("Android devices can't run on " + m.machine() + ": " + c.Reason)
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
		d := m.devLocked(thread)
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
			named := (o.API == 0 || o.API == d.api) && (o.Profile == "" || o.Profile == d.profile)
			same := named && !o.Fresh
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
				if o.Fresh && named {
					return Status{}, errors.New("the device runs: stop it first to start it fresh")
				}
				return Status{}, ErrOther
			}
			s, _ := m.Get(thread)
			return s, nil
		}
		if o.Limit > 0 {
			var holders []string
			for t, x := range m.devs {
				if t != thread && (x.state == Running || x.state == Starting || x.state == Preparing || x.state == Stopping) {
					holders = append(holders, t)
				}
			}
			if len(holders) >= o.Limit {
				m.mu.Unlock()
				sort.Strings(holders)
				for i, h := range holders {
					if o.Holder != nil {
						holders[i] = o.Holder(h)
					}
				}
				return Status{}, ErrLimit{Machine: m.machine(), Holders: strings.Join(holders, ", ")}
			}
		}
		api, profile := 0, ""
		there := exists(m.devDir(thread))
		if o.Keep && there {
			api, profile = d.api, d.profile
		}
		im, prof, err := o.resolve(api, profile)
		if err == nil && o.Keep && there && (o.Fresh || d.base != BaseID(im, prof.ID)) {
			err = ErrKeep
		}
		if err != nil {
			m.mu.Unlock()
			return Status{}, err
		}
		// The start runs on its own clock: a caller that stops waiting (the agent's tool
		// answers "still preparing" after a few minutes) leaves it going, and a second call
		// waits for it. A stop, the chat's end or the device being forgotten cancel it.
		boot := make(chan struct{})
		bctx, cancel := context.WithTimeout(context.Background(), startTimeout)
		d.boot, d.bootErr, d.cancelBoot, d.stopBy, d.stopWhy = boot, nil, cancel, "", ""
		d.gen++
		d.state, d.reason, d.by, d.progress = Preparing, "", "", nil
		m.mu.Unlock()
		go func() {
			err := m.start(bctx, d, im, prof, o.Fresh)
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
		err = d.bootErr
		m.mu.Unlock()
		if err != nil {
			return Status{}, err
		}
		s, _ := m.Get(thread)
		return s, nil
	}
}

// resolve is the version and shape to start: the ones named, else the given device's (0 and
// "": none), else the caller's defaults, else the server's.
func (o StartOpts) resolve(api int, profile string) (SystemImage, Profile, error) {
	api = cmp.Or(o.API, api, o.OrAPI, pins.DefaultAPI)
	im, ok := pins.Image(api)
	if !ok {
		return im, Profile{}, fmt.Errorf("API level %d isn't offered here (offered: %s)", api, sortedAPIs())
	}
	profile = cmp.Or(o.Profile, profile, o.OrProfile, DefaultProfile)
	prof, ok := ProfileByID(profile)
	if !ok {
		return im, prof, fmt.Errorf("unknown shape %q (phone, phone_hd, tablet)", profile)
	}
	return im, prof, nil
}

// startTimeout bounds a start, its preparation included (a first download of 2 GB or more
// on a slow line, the base device, the boot).
const startTimeout = 2 * time.Hour

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func (m *Manager) start(ctx context.Context, d *device, im SystemImage, prof Profile, fresh bool) error {
	m.changed(d)
	id := BaseID(im, prof.ID)
	if !m.Ready(im.API, prof.ID) {
		err := m.Prepare(ctx, im.API, prof.ID, func(p Progress) {
			m.mu.Lock()
			d.progress = &p
			m.mu.Unlock()
			m.changed(d)
		})
		if err != nil {
			return err
		}
	}
	m.stampUsed(im)
	m.mu.Lock()
	m.lastUse["android-emulator"], m.lastUse[fmt.Sprintf("android-%d", im.API)] = time.Now(), time.Now()
	d.state, d.progress = Starting, nil
	m.mu.Unlock()
	m.changed(d)
	t0 := time.Now()
	dir := m.chatDir(d.thread)
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o711)
	unit := m.UnitName(d.thread)
	// (a failed one's leftovers; before the folder is touched: nothing of the units' user
	// runs on it while it is remade and handed over)
	_ = m.units.Stop(ctx, unit)
	var saved savedDev
	if b, err := os.ReadFile(m.statePath(d.thread)); err == nil {
		_ = json.Unmarshal(b, &saved)
	}
	dev := m.devDir(d.thread)
	note := ""
	if exists(dev) && (fresh || saved.Base != id) {
		if !fresh {
			note = "The Android device was made fresh: its Android version, shape or system image changed; the apps and data on the old one are gone."
		}
		if err := os.RemoveAll(dev); err != nil {
			return err
		}
	}
	if !exists(dev) {
		view := dev
		if m.system {
			view = viewDev
		}
		base := m.baseDir(id)
		if err := thinCopy(base, m.viewOfShared(base), dev, view, im.API, prof); err != nil {
			_ = os.RemoveAll(dev)
			return fmt.Errorf("the device's disk: %w", err)
		}
		if err := m.ownDevice(dev); err != nil {
			return err
		}
	}
	m.mu.Lock()
	d.api, d.profile, d.base, d.started, d.used = im.API, prof.ID, id, time.Now(), time.Now()
	m.mu.Unlock()
	if err := m.save(d); err != nil {
		return err
	}
	if err := m.serveEgress(d); err != nil {
		return fmt.Errorf("the device's network: %w", err)
	}
	netDir := ""
	if exists(filepath.Join(m.netDir(d.thread), egressSock)) {
		netDir = m.netDir(d.thread)
	}
	spec := LaunchSpec{Mode: "device", API: im.API, Profile: prof.ID, BootS: int(bootTimeout.Seconds())}
	us, err := m.unitFor(&spec, unit, dev, netDir, im)
	if err != nil {
		return err
	}
	_ = removeBeneath(m.chatDir(d.thread), stateFile, "dev", "run")
	if err := m.units.Start(ctx, unit, us); err != nil {
		// (a start cut short, by a stop or the chat's end, may have made the unit all the same)
		_ = m.units.Stop(context.Background(), unit)
		m.stopEgress(d)
		return err
	}
	cg := m.units.Cgroup(ctx, unit)
	if !memoryCapped(cg, us.MemoryMax) {
		// (a user manager without the memory controller takes MemoryMax and applies nothing:
		// no device runs without its cap)
		_ = m.units.Stop(context.Background(), unit)
		m.stopEgress(d)
		return errors.New(noMemoryCap)
	}
	m.mu.Lock()
	d.cgroup = cg
	m.mu.Unlock()
	if err := m.waitBoot(ctx, d, unit); err != nil {
		_ = m.units.Stop(context.Background(), unit)
		m.stopEgress(d)
		return err
	}
	m.mu.Lock()
	d.state, d.bootMs, d.used = Running, time.Since(t0).Milliseconds(), time.Now()
	m.mu.Unlock()
	if note != "" && m.cfg.Note != nil {
		m.cfg.Note(d.thread, note)
	}
	return nil
}

// waitBoot waits for the launcher to say the device booted (or why it didn't).
func (m *Manager) waitBoot(ctx context.Context, d *device, unit string) error {
	deadline := time.Now().Add(bootTimeout + 30*time.Second)
	for time.Now().Before(deadline) {
		if st, err := m.launcherStatus(ctx, d.thread); err == nil && st.Booted && st.State == "running" {
			return nil
		}
		if ok, _ := m.units.Active(ctx, unit); !ok {
			ls := m.lastState(d.thread)
			if ls.Reason != "" {
				return errors.New(clip(ls.Reason, 400))
			}
			return errors.New("the device's unit ended while it started" + consoleHint(m.chatDir(d.thread), "dev", "run", consoleLog))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("the device didn't boot in %s", bootTimeout)
}

// ---------- stopping and freeing ----------

// Stop stops a chat's device (its disk is kept): the launcher powers the guest off cleanly,
// then the unit goes.
func (m *Manager) Stop(ctx context.Context, thread, by string) error {
	return m.StopWhy(ctx, thread, by, "")
}

// StopWhy is Stop with the reason told ("": the one by gives).
func (m *Manager) StopWhy(ctx context.Context, thread, by, why string) error {
	m.mu.Lock()
	d := m.devs[thread]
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
		req, _ := http.NewRequestWithContext(rctx, http.MethodPost, "http://device/stop?by="+url.QueryEscape(by)+"&reason="+url.QueryEscape(reason), nil)
		if resp, err := m.ctlClient(thread).Do(req); err == nil {
			resp.Body.Close()
			for end := time.Now().Add(stopWait); time.Now().Before(end); {
				if ok, _ := m.units.Active(ctx, unit); !ok {
					break
				}
				time.Sleep(m.stopPoll)
			}
		}
		cancel()
	}
	err := m.units.Stop(ctx, unit)
	m.stopEgress(d)
	m.mu.Lock()
	d.state, d.by, d.ended, d.cgroup, d.progress = Stopped, by, time.Now(), "", nil
	d.reason = reason
	m.mu.Unlock()
	m.changed(d)
	if m.cfg.Note != nil && by != ByAgent && by != ByChat && by != ByMachine {
		m.cfg.Note(thread, "The Android device was stopped: "+d.reason)
	}
	return err
}

// Free removes a stopped device's disk.
func (m *Manager) Free(thread string) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	m.mu.Lock()
	d := m.devs[thread]
	if d != nil && (d.boot != nil || d.state != Stopped && d.state != Failed) {
		m.mu.Unlock()
		return ErrRunning
	}
	if d != nil && d.ln == nil {
		delete(m.devs, thread)
	} else if d != nil {
		d.api, d.profile, d.base = 0, "", ""
	}
	done := m.freeingLocked(thread)
	m.mu.Unlock()
	err := m.remove(thread)
	done()
	if err != nil {
		return err
	}
	if m.cfg.Gone != nil {
		m.cfg.Gone(thread)
	}
	return nil
}

// freeingLocked marks a chat's device files as going (m.mu held): a Start waits until every
// returned func has said they're gone, so it never boots from a folder being removed.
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

// freeMark: n frees of a chat's device files under way; gone closes when the last ends.
type freeMark struct {
	n    int
	gone chan struct{}
}

func (m *Manager) remove(thread string) error {
	if err := os.RemoveAll(m.chatDir(thread)); err != nil {
		return err
	}
	_ = os.Remove(m.shared("specs", m.UnitName(thread)+".json"))
	_ = os.Remove(m.stopPath(thread))
	if err := os.Remove(m.statePath(thread)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Forget stops a chat's device and frees its disk: the chat is done, deleted or moved away.
func (m *Manager) Forget(ctx context.Context, thread string) error {
	if !validThread(thread) {
		return errors.New("bad chat id")
	}
	m.mu.Lock()
	d := m.devs[thread]
	if d != nil && d.ln != nil {
		d.ln.Close()
		d.ln = nil
	}
	// (marked before its stop: a start that comes between the stop and the removal waits too;
	// one already under way is ended by the stop)
	done := m.freeingLocked(thread)
	defer done()
	m.mu.Unlock()
	_, dirErr := os.Stat(m.chatDir(thread))
	_, stateErr := os.Stat(m.statePath(thread))
	if d != nil {
		_ = m.Stop(ctx, thread, ByChat)
	}
	if d != nil || dirErr == nil || stateErr == nil {
		// (whatever the device's state says: its folder goes next, and no unit may be left on it;
		// one nothing tracks is stopped all the same, and the sweep finds others)
		_ = m.units.Stop(ctx, m.UnitName(thread))
	}
	m.mu.Lock()
	delete(m.devs, thread)
	m.mu.Unlock()
	if err := m.remove(thread); err != nil {
		return err
	}
	if (dirErr == nil || stateErr == nil || d != nil) && m.cfg.Gone != nil {
		m.cfg.Gone(thread)
	}
	return nil
}

// Sweep stops the devices and frees the disks of chats keep doesn't hold (the server's list
// of chats this machine serves and keeps). It returns what it freed.
func (m *Manager) Sweep(ctx context.Context, keep func(thread string) bool) []string {
	seen, units := map[string]bool{}, map[string]bool{}
	names, _ := m.units.List(ctx)
	for _, n := range names {
		if t, mine := strings.CutPrefix(n, m.unitPre); mine && !strings.HasPrefix(t, "base-") {
			seen[t], units[t] = true, true
		}
	}
	for _, sub := range []string{"chats", "state"} {
		ents, _ := os.ReadDir(filepath.Join(m.cfg.Dir, sub))
		for _, e := range ents {
			seen[strings.TrimSuffix(e.Name(), ".json")] = true
		}
	}
	m.mu.Lock()
	for t := range m.devs {
		seen[t] = true
	}
	m.mu.Unlock()
	var out []string
	for t := range seen {
		if !validThread(t) || keep(t) {
			continue
		}
		err := m.Forget(ctx, t)
		if units[t] { // (a unit with nothing of it left here: Forget doesn't know it)
			_ = m.units.Stop(ctx, m.UnitName(t))
		}
		if err == nil {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	m.Tidy()
	return out
}

// StopAll stops every device (project "": all of them), disks kept.
func (m *Manager) StopAll(ctx context.Context, project, by string) int {
	m.mu.Lock()
	var ts []string
	for t, d := range m.devs {
		if (project == "" || d.project == project) && d.state != Stopped && d.state != Failed {
			ts = append(ts, t)
		}
	}
	m.mu.Unlock()
	for _, t := range ts {
		_ = m.Stop(ctx, t, by)
	}
	return len(ts)
}

// RemoveAll stops every device and base build and removes everything this manager holds
// (the machine left the pool).
func (m *Manager) RemoveAll(ctx context.Context) {
	m.Sweep(ctx, func(string) bool { return false })
	names, _ := m.units.List(ctx)
	for _, n := range names {
		if strings.HasPrefix(n, m.unitPre) {
			_ = m.units.Stop(ctx, n)
		}
	}
	if err := os.RemoveAll(m.cfg.Dir); err != nil {
		log.Printf("android devices: removing %s: %v", m.cfg.Dir, err)
	}
}

// ---------- the screen ----------

// ErrNotRunning: the chat's device doesn't run.
var ErrNotRunning = errors.New("the device isn't running")

// Screen streams the device's screen records to w (flush after each) until ctx ends or the
// stream does. Nothing from the caller reaches the launcher but the request itself.
func (m *Manager) Screen(ctx context.Context, thread string, w io.Writer, flush func()) error {
	m.mu.Lock()
	d := m.devs[thread]
	running := d != nil && d.state == Running
	m.mu.Unlock()
	if !running {
		return ErrNotRunning
	}
	m.watchStarted(thread)
	defer m.watchEnded(thread)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://device/screen", nil)
	c := m.ctlClient(thread)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ErrNotRunning
	}
	for {
		typ, p, err := ReadRecord(resp.Body)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// (the launcher's stream ended without its end record: the viewer still gets one)
			_ = WriteRecord(w, recEnd, StreamCutEnd)
			if flush != nil {
				flush()
			}
			return nil
		}
		if err := WriteRecord(w, typ, p); err != nil {
			return err
		}
		if flush != nil {
			flush()
		}
		if typ == recEnd {
			return nil
		}
	}
}

// rotationEvery: how often a watched device's rotation is asked for (Manager.rotEvery).
const rotationEvery = 2 * time.Second

// RotationBound is how long a rotation question may run in the chat before it ends itself
// (Config.Rotation's own bound). Measured: about 0.1 s alone, 2.2 s when it meets the agent's
// own adb at the device. So a turn shows within rotationEvery, or up to rotationEvery +
// RotationBound (about 6 s) while the agent's adb is busy: the contract says both
// (client-contract.md, "The live screen").
const RotationBound = 4 * time.Second

// watchStarted counts a stream of a chat's screen; the first starts its rotation poll.
func (m *Manager) watchStarted(thread string) {
	if m.cfg.Rotation == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.watch == nil {
		m.watch = map[string]*rotationPoll{}
	}
	p := m.watch[thread]
	if p == nil {
		ctx, cancel := context.WithCancel(context.Background())
		p = &rotationPoll{cancel: cancel, done: make(chan struct{})}
		m.watch[thread] = p
		go m.pollRotation(ctx, thread, p.done)
	}
	p.n++
}

// watchEnded: the last stream's end stops the poll.
func (m *Manager) watchEnded(thread string) {
	if m.cfg.Rotation == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.watch[thread]; p != nil {
		if p.n--; p.n <= 0 {
			p.cancel()
			delete(m.watch, thread)
		}
	}
}

// pollRotation asks the chat's adb for its device's rotation every m.rotEvery and tells
// the launcher. Its answer is the chat's (untrusted): only 0..3 counts, and a
// failed or slow question keeps the last good value. The frames never wait for it (the
// launcher's capture runs on its own). The question goes through the device's adb relay, so
// the launcher is told when it starts and ends: watching isn't the chat's use (adbUse).
func (m *Manager) pollRotation(ctx context.Context, thread string, done chan struct{}) {
	defer close(done)
	every := m.rotEvery
	post := func(q string) { // (not ctx's: a question's end goes also when the last viewer has)
		pctx, pcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer pcancel()
		req, _ := http.NewRequestWithContext(pctx, http.MethodPost, "http://device/rotation?"+q, nil)
		if resp, err := m.ctlClient(thread).Do(req); err == nil {
			resp.Body.Close()
		}
	}
	for {
		if ctx.Err() != nil { // (the wait below may have ended with the viewer's going)
			return
		}
		t0 := time.Now()
		post("ask=1")
		// (past the RotationBound the question ends itself in, in the chat: so none of its adb
		// use comes after its end)
		qctx, cancel := context.WithTimeout(ctx, RotationBound+time.Second)
		r, err := m.cfg.Rotation(qctx, thread)
		cancel()
		if ctx.Err() != nil {
			post("") // (the question ends: its adb use handed back)
			return
		}
		if err == nil && r >= 0 && r <= 3 {
			post("r=" + strconv.Itoa(r)) // (every time: the launcher takes one it has as nothing new)
		} else {
			post("")
		}
		// (questions start every `every`, not `every` after the last ended: a turn shows within
		// about every + a question's time)
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(every-time.Since(t0), 10*time.Millisecond)):
		}
	}
}
