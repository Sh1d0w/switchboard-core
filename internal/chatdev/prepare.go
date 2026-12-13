package chatdev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// What a machine keeps for its devices, under <dir>/shared (read-only to the units):
//
//	dl/                     downloads (resumed by range, checked before unpacking)
//	emulator/<version>/emulator/          the pinned emulator
//	platform-tools/<version>/platform-tools/   adb (published to the chats, pub/bin/adb)
//	images/<api>-r<rev>/x86_64/           a pinned system image
//	sdk/<combo>/            an SDK folder for the emulator: links to the two above
//	bases/<base>/           a base device: booted once, set up, shut down cleanly
//
// A preparation (Prepare) makes what a device of an API level and shape needs, once, shared
// by the chats that ask at the same time.

// Capability tiers.
// DocsURL is the how-to's page; DocsURL + "#what-a-machine-needs" says what a machine that
// can't run devices lacks (the capability's docs link).
const DocsURL = "https://github.com/Sh1d0w/switchboard-core/blob/main/docs/site/how-to/android-devices.md"

const (
	TierDevice = "device"
	TierNone   = "none"
)

// Capability is what the probe found: Tier device (Android devices run here) or none
// (Reason; Fix: "kvm", "packages", or "" when nothing the user can do).
type Capability struct {
	Tier, Reason, Fix string
	Packages          []string // the host packages missing (Fix "packages")
}

// HostPackages are the Debian/Ubuntu packages the emulator's QEMU needs (spike S1:
// measured one by one on Debian 13 with emulator 37.3.10; it starts with these and
// nothing else beyond a base system).
var HostPackages = []struct{ Lib, Package string }{
	{"libpulse.so.0", "libpulse0"},
	{"libdrm.so.2", "libdrm2"},
	{"libXi.so.6", "libxi6"},
	{"libxkbfile.so.1", "libxkbfile1"},
	{"libsndfile.so.1", "libsndfile1"},
	{"libasyncns.so.0", "libasyncns0"},
	{"libX11-xcb.so.1", "libx11-xcb1"},
}

// probeHook is swapped by tests while other goroutines may be probing (an agent's reports and
// its managers' loops outlive its Run), so it is guarded: a swap mustn't race a probe.
var (
	probeMu   sync.Mutex
	probeHook func() Capability
)

// SetProbeForTests makes the probe answer c.
func SetProbeForTests(c Capability) (restore func()) {
	probeMu.Lock()
	old := probeHook
	probeHook = func() Capability { return c }
	probeMu.Unlock()
	return func() {
		probeMu.Lock()
		probeHook = old
		probeMu.Unlock()
	}
}

// Capability is this machine's, probed at most once a minute (Recheck probes at once).
func (m *Manager) Capability() Capability {
	m.mu.Lock()
	if !m.capAt.IsZero() && time.Since(m.capAt) < time.Minute {
		c := m.cap
		m.mu.Unlock()
		return c
	}
	m.mu.Unlock()
	return m.Recheck()
}

// Recheck probes now.
func (m *Manager) Recheck() Capability {
	c := Probe(m.cfg.User, m.cfg.LibPath)
	m.mu.Lock()
	m.cap, m.capAt = c, time.Now()
	m.mu.Unlock()
	return c
}

// Probe checks this machine for Android devices: an x86-64 Linux, the KVM device (usable by
// this process when it isn't root), systemd, and the emulator's host libraries.
func Probe(unitUser, libPath string) Capability {
	probeMu.Lock()
	hook := probeHook
	probeMu.Unlock()
	if hook != nil {
		return hook()
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return Capability{Tier: TierNone, Reason: "Android devices need an x86-64 Linux machine"}
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return Capability{Tier: TierNone, Reason: "no /dev/kvm (this machine has no hardware virtualisation, or it is off)"}
	}
	if os.Geteuid() != 0 && unix.Access("/dev/kvm", unix.R_OK|unix.W_OK) != nil {
		return Capability{Tier: TierNone, Reason: "Switchboard's user can't open /dev/kvm (add it to the kvm group)", Fix: "kvm"}
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return Capability{Tier: TierNone, Reason: "this machine has no systemd"}
	}
	if os.Geteuid() == 0 && unitUser != "" {
		if _, err := user.Lookup(unitUser); err != nil {
			return Capability{Tier: TierNone, Reason: "the chats' user " + unitUser + " is missing"}
		}
	}
	if missing := missingPackages(libPath); len(missing) > 0 {
		return Capability{Tier: TierNone, Reason: "the Android emulator needs " + strings.Join(missing, ", "), Fix: "packages", Packages: missing}
	}
	return Capability{Tier: TierDevice}
}

// missingPackages are the host packages whose libraries no library folder holds.
func missingPackages(libPath string) []string {
	dirs := []string{"/usr/lib/x86_64-linux-gnu", "/lib/x86_64-linux-gnu", "/usr/lib64", "/lib64", "/usr/lib", "/usr/local/lib"}
	if libPath != "" {
		dirs = append(dirs, libPath)
	}
	var out []string
	for _, p := range HostPackages {
		found := false
		for _, d := range dirs {
			if _, err := os.Stat(filepath.Join(d, p.Lib)); err == nil {
				found = true
				break
			}
		}
		if !found {
			out = append(out, p.Package)
		}
	}
	return out
}

// ---------- where things go ----------

func (m *Manager) shared(p ...string) string {
	return filepath.Join(append([]string{m.cfg.Dir, "shared"}, p...)...)
}

func emulatorID() string { return pins.Emulator.Version }
func toolsID() string    { return pins.PlatformTools.Version }
func comboID(im SystemImage) string {
	return "e" + emulatorID() + "-" + im.ImageID()
}

// BaseID names a base device: what it was made from, so a moved pin makes a new one.
func BaseID(im SystemImage, profile string) string { return comboID(im) + "-" + profile }

func (m *Manager) emulatorDir() string { return m.shared("emulator", emulatorID(), "emulator") }
func (m *Manager) toolsDir() string    { return m.shared("platform-tools", toolsID(), "platform-tools") }
func (m *Manager) imageDir(im SystemImage) string {
	return m.shared("images", im.ImageID(), "x86_64")
}
func (m *Manager) sdkDir(im SystemImage) string { return m.shared("sdk", comboID(im)) }
func (m *Manager) baseDir(id string) string     { return m.shared("bases", id) }

// PubDir is the folder chat containers mount read-only at /sb/android (bin/adb).
func (m *Manager) PubDir() string { return filepath.Join(m.cfg.Dir, "pub") }

// imageSysdir is the image's folder relative to the SDK folder (config.ini's image.sysdir).
func imageSysdir(api int) string {
	return "system-images/android-" + strconv.Itoa(api) + "/google_apis/x86_64/"
}

// unitView is a host path as the unit sees it (system units bind shared/ and the device's
// folder at fixed short paths: the folder above stays out of reach, and socket paths stay
// short).
const (
	viewShared = "/sbdev/shared"
	viewDev    = "/sbdev/dev"
	viewNet    = "/sbdev/net"
	viewProg   = "/sbdev/swbctl"
)

func (m *Manager) viewOfShared(host string) string {
	if !m.system {
		return host
	}
	rel, err := filepath.Rel(m.shared(), host)
	if err != nil || strings.HasPrefix(rel, "..") {
		return host
	}
	return filepath.Join(viewShared, rel)
}

// ---------- what's there ----------

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (m *Manager) emulatorReady() bool { return exists(filepath.Join(m.emulatorDir(), "emulator")) }
func (m *Manager) toolsReady() bool    { return exists(filepath.Join(m.toolsDir(), "adb")) }
func (m *Manager) imageReady(im SystemImage) bool {
	return exists(filepath.Join(m.imageDir(im), "system.img"))
}
func (m *Manager) baseReady(id string) bool {
	return exists(filepath.Join(m.baseDir(id), "ready"))
}

// Ready: a device of this API level and shape starts without preparing.
func (m *Manager) Ready(api int, profile string) bool {
	im, ok := pins.Image(api)
	if !ok {
		return false
	}
	return m.emulatorReady() && m.toolsReady() && m.imageReady(im) && m.baseReady(BaseID(im, profile))
}

// SharedItem is one thing a machine keeps for its devices.
type SharedItem struct {
	ID       string // android-emulator | android-<api>
	API      int
	State    string // ready | preparing | failed
	Reason   string
	Progress *Progress
	Disk     int64
	UsedBy   int
	Profiles []string // base devices made (android-<api>)
	LastUsed time.Time
	Disks    int // chats' device disks that build on it (android-<api>: none may be removed under them)
}

// Shared lists what this machine keeps: the emulator (with adb), and per API level its
// image and base devices; preparations under way show with their progress.
func (m *Manager) Shared() []SharedItem {
	var out []SharedItem
	m.mu.Lock()
	jobs := map[string]*prepJob{}
	for k, j := range m.jobs {
		jobs[k] = j
	}
	used, disks := map[int]int{}, map[int]int{}
	for _, d := range m.devs {
		if d.state == Running || d.state == Starting {
			used[d.api]++
		}
		if d.api != 0 {
			disks[d.api]++
		}
	}
	lastUse := map[string]time.Time{}
	for k, v := range m.lastUse {
		lastUse[k] = v
	}
	m.mu.Unlock()
	running := 0
	for _, n := range used {
		running += n
	}
	if m.emulatorReady() {
		out = append(out, SharedItem{ID: "android-emulator", State: "ready", UsedBy: running,
			Disk: dirSize(m.shared("emulator")) + dirSize(m.shared("platform-tools")), LastUsed: lastUse["android-emulator"]})
	}
	for _, im := range pins.Images {
		id := "android-" + strconv.Itoa(im.API)
		// (its last start: the stamp each leaves, kept across restarts; else when it was made)
		it := SharedItem{ID: id, API: im.API, UsedBy: used[im.API], LastUsed: m.usedStamp(im), Disks: disks[im.API]}
		for _, p := range Profiles {
			if m.baseReady(BaseID(im, p.ID)) {
				it.Profiles = append(it.Profiles, p.ID)
				it.Disk += dirSize(m.baseDir(BaseID(im, p.ID)))
			}
		}
		if m.imageReady(im) {
			it.State = "ready"
			it.Disk += dirSize(m.shared("images", im.ImageID()))
		}
		for _, j := range jobs {
			if j.api == im.API {
				if p := j.progress(); p != nil {
					it.State, it.Progress = "preparing", p
				} else if j.failed() != nil {
					it.State, it.Reason = "failed", j.failed().Error()
				}
			}
		}
		if it.State == "" && it.Disk == 0 {
			continue
		}
		if it.State == "" {
			it.State = "ready"
		}
		out = append(out, it)
	}
	return out
}

// ---------- preparing ----------

type prepJob struct {
	api     int
	profile string
	mu      sync.Mutex
	p       *Progress
	err     error
	done    chan struct{}
	ended   time.Time
}

func (j *prepJob) set(step, text string, done, total int64, unit string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	took := map[string]int64{}
	if j.p != nil {
		took = j.p.Took
	}
	j.p = &Progress{Step: step, Text: text, Done: done, Total: total, Unit: unit, Steps: []string{"emulator", "image", "base"}, Took: took}
}

func (j *prepJob) took(step string, d time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.p != nil {
		j.p.Took[step] = d.Milliseconds()
	}
}

func (j *prepJob) progress() *Progress {
	j.mu.Lock()
	defer j.mu.Unlock()
	select {
	case <-j.done:
		return nil
	default:
	}
	if j.p == nil {
		return &Progress{Step: "emulator", Text: "Starting", Unit: "steps", Steps: []string{"emulator", "image", "base"}}
	}
	p := *j.p
	return &p
}

func (j *prepJob) failed() error {
	select {
	case <-j.done:
		return j.err
	default:
		return nil
	}
}

// Prepare makes what a device of this API level and shape needs (one job per pair, shared:
// a second caller waits for the first's), and reports progress through p.
func (m *Manager) Prepare(ctx context.Context, api int, profile string, p func(Progress)) error {
	im, ok := pins.Image(api)
	if !ok {
		return fmt.Errorf("API level %d isn't offered (offered: %v)", api, pins.APIs())
	}
	if _, ok := ProfileByID(profile); !ok {
		return fmt.Errorf("unknown device shape %q", profile)
	}
	if m.Ready(api, profile) {
		m.publishADB()
		return nil
	}
	if c := m.Capability(); c.Tier != TierDevice {
		return errors.New(c.Reason)
	}
	key := strconv.Itoa(api) + "/" + profile
	m.mu.Lock()
	j := m.jobs[key]
	if j == nil || (j.failed() != nil && time.Since(j.ended) > 30*time.Second) || (j.failed() == nil && isClosed(j.done)) {
		j = &prepJob{api: api, profile: profile, done: make(chan struct{})}
		m.jobs[key] = j
		go m.runPrep(j, im)
	} else if err := j.failed(); err != nil { // (a failed one stands 30 s: not retried in a loop)
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-j.done:
			return j.err
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if p != nil {
				if pr := j.progress(); pr != nil {
					p(*pr)
				}
			}
		}
	}
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// Preparing is the preparations under way.
func (m *Manager) Preparing() []SharedItem {
	var out []SharedItem
	for _, s := range m.Shared() {
		if s.State == "preparing" {
			out = append(out, s)
		}
	}
	return out
}

func (m *Manager) runPrep(j *prepJob, im SystemImage) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	err := m.prepare(ctx, j, im)
	m.mu.Lock()
	j.err, j.ended = err, time.Now()
	close(j.done)
	m.mu.Unlock()
	if err != nil {
		log.Printf("android devices: preparing API %d (%s): %v", im.API, j.profile, err)
	}
	if m.cfg.Shared != nil {
		m.cfg.Shared()
	}
}

func (m *Manager) prepare(ctx context.Context, j *prepJob, im SystemImage) error {
	dl := m.shared("dl")
	t0 := time.Now()
	if !m.emulatorReady() || !m.toolsReady() {
		a := pins.Emulator.Archive
		zp := filepath.Join(dl, filepath.Base(a.URL))
		if !m.emulatorReady() {
			if err := fetch(ctx, a, zp, func(d, t int64) { j.set("emulator", "Downloading the Android emulator", d, t, "bytes") }); err != nil {
				return fmt.Errorf("the emulator's download: %w", err)
			}
			j.set("emulator", "Unpacking the Android emulator", 0, 0, "steps")
			if err := unpack(zp, filepath.Dir(m.emulatorDir())); err != nil {
				return fmt.Errorf("the emulator's unpacking: %w", err)
			}
			_ = os.Remove(zp)
		}
		if !m.toolsReady() {
			pt := pins.PlatformTools.Archive
			zp := filepath.Join(dl, filepath.Base(pt.URL))
			if err := fetch(ctx, pt, zp, func(d, t int64) { j.set("emulator", "Downloading adb", d, t, "bytes") }); err != nil {
				return fmt.Errorf("adb's download: %w", err)
			}
			if err := unpack(zp, filepath.Dir(m.toolsDir())); err != nil {
				return fmt.Errorf("adb's unpacking: %w", err)
			}
			_ = os.Remove(zp)
		}
		j.took("emulator", time.Since(t0))
	}
	m.publishADB()
	t1 := time.Now()
	if !m.imageReady(im) {
		zp := filepath.Join(dl, filepath.Base(im.URL))
		if err := fetch(ctx, im.Archive, zp, func(d, t int64) {
			j.set("image", fmt.Sprintf("Downloading %s (API %d)", im.Name, im.API), d, t, "bytes")
		}); err != nil {
			return fmt.Errorf("the system image's download: %w", err)
		}
		j.set("image", fmt.Sprintf("Unpacking %s", im.Name), 0, 0, "steps")
		if err := unpack(zp, filepath.Dir(m.imageDir(im))); err != nil {
			return fmt.Errorf("the system image's unpacking: %w", err)
		}
		_ = os.Remove(zp)
		j.took("image", time.Since(t1))
	}
	if err := m.writeSDK(im); err != nil {
		return err
	}
	for _, d := range []string{m.shared(), m.shared("emulator"), m.shared("platform-tools"), m.shared("images"), m.shared("sdk")} {
		_ = readableTree(d)
	}
	id := BaseID(im, j.profile)
	if !m.baseReady(id) {
		t2 := time.Now()
		j.set("base", "Setting up a fresh device (its first boot, once)", 0, 0, "steps")
		if err := m.buildBase(ctx, im, j.profile, id); err != nil {
			return err
		}
		j.took("base", time.Since(t2))
	}
	return nil
}

// readableTree makes a shared folder readable to the units' user (files 0644 or 0755,
// folders 0755), never through a link.
func readableTree(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		mode := fi.Mode().Perm() | 0o444
		if d.IsDir() || fi.Mode().Perm()&0o100 != 0 {
			mode |= 0o111
		}
		mode &^= 0o022
		if mode != fi.Mode().Perm() {
			_ = os.Chmod(p, mode)
		}
		return nil
	})
}

// writeSDK makes the SDK folder the emulator wants (ANDROID_SDK_ROOT): relative links to the
// emulator and the image, so they resolve in the unit too.
func (m *Manager) writeSDK(im SystemImage) error {
	sdk := m.sdkDir(im)
	if exists(filepath.Join(sdk, "ok")) {
		return nil
	}
	_ = os.RemoveAll(sdk)
	for _, d := range []string{"platforms", "platform-tools", filepath.Dir(filepath.Join(sdk, imageSysdir(im.API)))} {
		if err := os.MkdirAll(filepath.Join(sdk, strings.TrimPrefix(d, sdk)), 0o755); err != nil {
			return err
		}
	}
	if err := os.Symlink(filepath.Join("..", "..", "emulator", emulatorID(), "emulator"), filepath.Join(sdk, "emulator")); err != nil {
		return err
	}
	img := filepath.Join(sdk, strings.TrimSuffix(imageSysdir(im.API), "/"))
	rel, err := filepath.Rel(filepath.Dir(img), m.imageDir(im))
	if err != nil {
		return err
	}
	if err := os.Symlink(rel, img); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sdk, "ok"), nil, 0o644)
}

// publishADB puts the pinned adb where the chats find it (pub/bin/adb, mounted at
// /sb/android).
func (m *Manager) publishADB() {
	if !m.toolsReady() {
		return
	}
	bin := filepath.Join(m.PubDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return
	}
	_ = os.Chmod(m.PubDir(), 0o755)
	src := filepath.Join(m.toolsDir(), "adb")
	dst := filepath.Join(bin, "adb")
	if a, err := os.Stat(src); err == nil {
		if b, err := os.Stat(dst); err == nil && a.Size() == b.Size() && !b.ModTime().Before(a.ModTime()) {
			return
		}
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return
	}
	_ = writeFileAtomic(dst, b, 0o755)
}

// buildBase boots a fresh device once in a unit (no network: it needs none), sets it up,
// lets it settle and shuts it down cleanly; its files are then read-only.
func (m *Manager) buildBase(ctx context.Context, im SystemImage, profile, id string) error {
	p, _ := ProfileByID(profile)
	dir := m.baseDir(id)
	build := dir + ".build"
	_ = os.RemoveAll(build)
	if err := os.MkdirAll(build, 0o755); err != nil {
		return err
	}
	devView := build
	if m.system {
		devView = viewDev
	}
	if err := writeAVD(build, devView, im.API, p); err != nil {
		return err
	}
	if err := m.ownDevice(build); err != nil {
		return err
	}
	unit := m.unitPre + "base-" + strconv.Itoa(im.API) + "-" + profile
	_ = m.units.Stop(ctx, unit)
	spec := LaunchSpec{Mode: "base", API: im.API, Profile: profile, BootS: 600}
	us, err := m.unitFor(&spec, unit, build, "", im)
	if err != nil {
		return err
	}
	// (also when the start fails: one cut short may have made the unit all the same)
	defer func() { _ = m.units.Stop(context.Background(), unit) }()
	if err := m.units.Start(ctx, unit, us); err != nil {
		return err
	}
	if !memoryCapped(m.units.Cgroup(ctx, unit), us.MemoryMax) {
		// (as for a device: a user manager without the memory controller applies no cap, and
		// the base's emulator runs a full first boot)
		return errors.New(noMemoryCap)
	}
	deadline := time.Now().Add(20 * time.Minute)
	for {
		if ok, _ := m.units.Active(ctx, unit); !ok {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the base device took over 20 minutes")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	var st launchState
	if f, err := openFileBeneath(build, "run", stateFile); err == nil {
		_ = json.NewDecoder(io64k(f)).Decode(&st)
		f.Close()
	}
	if st.State != "stopped" {
		r := st.Reason
		if r == "" {
			r = "the base device's unit ended without a word" + consoleHint(build, "run", consoleLog)
		}
		return errors.New(r)
	}
	// read-only from here: owned by this process, the overlays write-protected
	_ = os.RemoveAll(filepath.Join(build, "run"))
	_ = filepath.WalkDir(build, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if os.Geteuid() == 0 {
			_ = os.Lchown(p, 0, 0)
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o444)
		}
		return nil
	})
	if err := os.WriteFile(filepath.Join(build, "ready"), []byte(time.Now().UTC().Format(time.RFC3339)), 0o444); err != nil {
		return err
	}
	_ = os.RemoveAll(dir)
	return os.Rename(build, dir)
}

// consoleHint is the end of a console log (root/rel…, no link followed below root), for a
// failure.
func consoleHint(root string, rel ...string) string {
	f, err := openFileBeneath(root, rel...)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, _ := f.Stat()
	if fi != nil && fi.Size() > 4096 {
		_, _ = f.Seek(-4096, 2)
	}
	b := make([]byte, 4096)
	n, _ := f.Read(b)
	lines := strings.Split(strings.TrimSpace(string(b[:n])), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); strings.Contains(s, "ERROR") || strings.Contains(s, "FATAL") {
			if len(s) > 200 {
				s = s[:200]
			}
			return ": " + s
		}
	}
	return ""
}

// ownDevice gives a device folder to the units' user (system units).
func (m *Manager) ownDevice(dir string) error {
	if !m.system {
		return nil
	}
	u, err := user.Lookup(m.cfg.User)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}

// unitFor fills a launch spec's paths and makes its unit (name): the device folder dev (host
// path), the egress socket's folder ("": none), the image. The spec goes to shared/specs,
// readable by the unit (it holds paths only).
func (m *Manager) unitFor(spec *LaunchSpec, name, dev, netDir string, im SystemImage) (UnitSpec, error) {
	us := UnitSpec{MemoryMax: int64(unitMemMB) << 20, CPUQuotaPct: 100 * guestCPUs}
	if m.cfg.LibPath != "" {
		spec.LibPath = m.cfg.LibPath + ":" + filepath.Join(m.cfg.LibPath, "pulseaudio")
	}
	prog := m.cfg.Program
	spec.IdleS, spec.AgentS = int(m.cfg.IdleAfter.Seconds()), int(agentGone.Seconds())
	if spec.Mode == "base" {
		spec.IdleS, spec.AgentS = 0, 0
	}
	if m.system {
		spec.Dev, spec.Emulator, spec.SDK = viewDev, m.viewOfShared(m.emulatorDir()), m.viewOfShared(m.sdkDir(im))
		spec.Image = m.viewOfShared(m.imageDir(im))
		us.User, us.Group = m.cfg.User, m.cfg.Group
		us.Groups = kvmGroups()
		us.Hide = append([]string{m.cfg.Dir}, m.cfg.Hide...)
		us.ROBinds = [][2]string{{m.shared(), viewShared}, {prog, viewProg}}
		us.Binds = [][2]string{{dev, viewDev}}
		if netDir != "" {
			us.ROBinds = append(us.ROBinds, [2]string{netDir, viewNet})
			spec.Net = viewNet
		}
		us.Sysctl = sysctlPath()
		prog = viewProg
	} else {
		spec.Dev, spec.Emulator, spec.SDK, spec.Image, spec.Net = dev, m.emulatorDir(), m.sdkDir(im), m.imageDir(im), netDir
		spec.OwnNS = true
	}
	b, _ := json.Marshal(spec)
	if err := os.MkdirAll(m.shared("specs"), 0o755); err != nil {
		return us, err
	}
	specPath := m.shared("specs", name+".json")
	if err := writeFileAtomic(specPath, b, 0o644); err != nil {
		return us, err
	}
	viewSpec := m.viewOfShared(specPath)
	us.Argv = []string{prog, "device", "launch", viewSpec}
	return us, nil
}

// kvmGroups: the group that owns /dev/kvm (the unit's user joins it).
func kvmGroups() []string {
	fi, err := os.Stat("/dev/kvm")
	if err != nil {
		return nil
	}
	gid := statGid(fi)
	if gid <= 0 {
		return nil
	}
	g, err := user.LookupGroupId(strconv.Itoa(gid))
	if err != nil {
		return nil
	}
	return []string{g.Name}
}

func sysctlPath() string {
	for _, p := range []string{"/usr/sbin/sysctl", "/sbin/sysctl", "/usr/bin/sysctl"} {
		if exists(p) {
			return p
		}
	}
	return ""
}

// ---------- removing ----------

// RemoveVersion removes what an API level holds here (its image and base devices), refused
// while a device of it runs. Stopped devices on it are freed with it (their disks build on
// its base). The emulator goes when no version is left.
func (m *Manager) RemoveVersion(ctx context.Context, api int) error {
	im, ok := pins.Image(api)
	if !ok {
		return fmt.Errorf("API level %d isn't offered", api)
	}
	m.mu.Lock()
	var stopped []string
	for t, d := range m.devs {
		if d.api != api {
			continue
		}
		if d.state != Stopped && d.state != Failed {
			m.mu.Unlock()
			return ErrRunning
		}
		stopped = append(stopped, t)
	}
	for _, j := range m.jobs {
		if j.api == api && !isClosed(j.done) {
			m.mu.Unlock()
			return errors.New("it's being prepared")
		}
	}
	m.mu.Unlock()
	for _, t := range stopped {
		_ = m.Free(t)
	}
	for _, p := range Profiles {
		_ = os.RemoveAll(m.baseDir(BaseID(im, p.ID)))
	}
	_ = os.RemoveAll(m.shared("images", im.ImageID()))
	_ = os.RemoveAll(m.sdkDir(im))
	any := false
	for _, x := range pins.Images {
		if m.imageReady(x) {
			any = true
		}
	}
	if !any {
		_ = os.RemoveAll(m.shared("emulator"))
	}
	if m.cfg.Shared != nil {
		m.cfg.Shared()
	}
	return nil
}

// usedStampName marks, by its time, a version's last device start (kept across restarts).
const usedStampName = ".last-used"

func (m *Manager) stampUsed(im SystemImage) {
	p := filepath.Join(m.imageDir(im), usedStampName)
	now := time.Now()
	if err := os.Chtimes(p, now, now); err != nil {
		_ = os.WriteFile(p, nil, 0o644)
	}
}

func (m *Manager) usedStamp(im SystemImage) time.Time {
	if fi, err := os.Stat(filepath.Join(m.imageDir(im), usedStampName)); err == nil {
		return fi.ModTime()
	}
	if fi, err := os.Stat(m.imageDir(im)); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// Tidy removes what no device needs: bases and images of pins that moved (no chat's disk
// builds on them), the downloads' leftovers, emulators of other versions.
func (m *Manager) Tidy() {
	inUse := map[string]bool{}
	m.mu.Lock()
	for _, d := range m.devs {
		if d.base != "" {
			inUse[d.base] = true
		}
	}
	busy := false
	for _, j := range m.jobs {
		if !isClosed(j.done) {
			busy = true
		}
	}
	m.mu.Unlock()
	if busy {
		return
	}
	current := map[string]bool{}
	images := map[string]bool{}
	combos := map[string]bool{}
	for _, im := range pins.Images {
		images[im.ImageID()] = true
		combos[comboID(im)] = true
		for _, p := range Profiles {
			current[BaseID(im, p.ID)] = true
		}
	}
	ents, _ := os.ReadDir(m.shared("bases"))
	for _, e := range ents {
		n := e.Name()
		if strings.HasSuffix(n, ".build") || (!current[n] && !inUse[n]) {
			_ = os.RemoveAll(m.shared("bases", n))
		}
	}
	keepImage := map[string]bool{}
	for b := range inUse { // (an old base still in use keeps its image and emulator)
		for id := range imagesOf(b) {
			keepImage[id] = true
		}
	}
	ents, _ = os.ReadDir(m.shared("images"))
	for _, e := range ents {
		if !images[e.Name()] && !keepImage[e.Name()] {
			_ = os.RemoveAll(m.shared("images", e.Name()))
		}
	}
	ents, _ = os.ReadDir(m.shared("sdk"))
	for _, e := range ents {
		if !combos[e.Name()] && !inUseCombo(inUse, e.Name()) {
			_ = os.RemoveAll(m.shared("sdk", e.Name()))
		}
	}
	ents, _ = os.ReadDir(m.shared("emulator"))
	for _, e := range ents {
		if e.Name() != emulatorID() && !inUseCombo(inUse, "e"+e.Name()) {
			_ = os.RemoveAll(m.shared("emulator", e.Name()))
		}
	}
	ents, _ = os.ReadDir(m.shared("platform-tools"))
	for _, e := range ents {
		if e.Name() != toolsID() {
			_ = os.RemoveAll(m.shared("platform-tools", e.Name()))
		}
	}
	ents, _ = os.ReadDir(m.shared("dl"))
	for _, e := range ents { // (a half download older than a day)
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
			_ = os.Remove(m.shared("dl", e.Name()))
		}
	}
	ents, _ = os.ReadDir(m.shared("specs"))
	for _, e := range ents {
		t, mine := strings.CutPrefix(strings.TrimSuffix(e.Name(), ".json"), m.unitPre)
		if mine && !strings.HasPrefix(t, "base-") && !exists(m.chatDir(t)) {
			_ = os.Remove(m.shared("specs", e.Name()))
		}
	}
}

// imagesOf: the image id a base id names (e<emu>-<api>-r<rev>-<profile>).
func imagesOf(base string) map[string]bool {
	f := strings.Split(base, "-")
	if len(f) < 4 {
		return nil
	}
	return map[string]bool{f[1] + "-" + f[2]: true}
}

func inUseCombo(inUse map[string]bool, prefix string) bool {
	for b := range inUse {
		if strings.HasPrefix(b, prefix) {
			return true
		}
	}
	return false
}

// sortedAPIs, for messages.
func sortedAPIs() string {
	a := pins.APIs()
	sort.Ints(a)
	var s []string
	for _, x := range a {
		s = append(s, strconv.Itoa(x))
	}
	return strings.Join(s, ", ")
}
