package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A machine's live usage, for Settings → Machines: CPU, memory, the disks that matter,
// Docker and host facts. Read straight from /proc and statfs, on the machine itself (the
// "usage" command for machines in the pool). Read-only, and only fixed paths: the root, Docker's
// data root and Switchboard's own data directory; a caller chooses none of them.

// HostUsage is one snapshot of a machine.
type HostUsage struct {
	Taken    int64        `json:"taken"` // unix ms
	Hostname string       `json:"hostname"`
	OS       string       `json:"os"`     // e.g. "Arch Linux"
	Kernel   string       `json:"kernel"` // e.g. "6.12.1-arch1-1"
	Arch     string       `json:"arch"`
	UptimeS  int64        `json:"uptime_s"`
	CPU      CPUUsage     `json:"cpu"`
	Memory   MemUsage     `json:"memory"`
	Disks    []DiskUsage  `json:"disks"`
	Docker   *DockerUsage `json:"docker,omitempty"` // nil: Docker didn't answer
	// DockerHost is the Docker itself (version, where it came from, what Set up again would
	// change), from a reading of the last ten minutes; nil: Docker didn't answer
	DockerHost *DockerHost `json:"docker_host,omitempty"`
	// Pressure is how hard it is pressed (pressure.go)
	Pressure *Pressure `json:"pressure,omitempty"`
}

type CPUUsage struct {
	Cores   int        `json:"cores"`
	Percent float64    `json:"percent"` // busy, over a quarter of a second
	Load    [3]float64 `json:"load"`    // 1, 5 and 15 minutes
}

// MemUsage is in bytes; used is what isn't available (as free(1) counts it, near enough).
type MemUsage struct {
	Total     uint64 `json:"total"`
	Used      uint64 `json:"used"`
	Available uint64 `json:"available"`
	SwapTotal uint64 `json:"swap_total"`
	SwapUsed  uint64 `json:"swap_used"`
}

// DiskUsage is one filesystem, in bytes. Roles: what lives on it (system, docker, data).
type DiskUsage struct {
	Mount   string   `json:"mount"`
	FS      string   `json:"fs"`
	Roles   []string `json:"roles"`
	Total   uint64   `json:"total"`
	Used    uint64   `json:"used"`
	Free    uint64   `json:"free"`    // available to unprivileged users, as df shows it
	Percent float64  `json:"percent"` // used / (used + free), as df shows it
}

type DockerUsage struct {
	Chats       int    `json:"chats"`      // Switchboard chat containers running
	Containers  int    `json:"containers"` // all running containers
	Images      int    `json:"images"`
	ImagesBytes uint64 `json:"images_bytes"`
	CacheBytes  uint64 `json:"cache_bytes"` // the build cache
	Root        string `json:"root"`
}

// ErrUsageUnavailable marks usage that can't be read now: the machine is offline, restarting,
// out of date, or not Linux. (The API answers 503.)
var ErrUsageUnavailable = errors.New("usage unavailable")

type unavailable string

func (u unavailable) Error() string        { return string(u) }
func (u unavailable) Is(target error) bool { return target == ErrUsageUnavailable }

// usageFresh: a reading this recent is shared, however many ask (each one costs a quarter
// second of sampling and a couple of docker calls on the machine).
const usageFresh = 1500 * time.Millisecond

// usageRead is the latest reading of a machine, and the one under way.
type usageRead struct {
	mu   sync.Mutex
	u    *HostUsage
	err  error
	at   time.Time
	done chan struct{} // while a reading is under way
}

// MachineUsage is a live snapshot of a machine in the pool: read here for this computer, and
// by the machine itself for the others. One reading at a time per machine, shared by everyone
// who asks while it's under way or for a moment after.
func (e *Engine) MachineUsage(ctx context.Context, id string) (*HostUsage, error) {
	if _, err := e.st.Machine(id); err != nil {
		return nil, err
	}
	v, _ := e.usageReads.LoadOrStore(id, &usageRead{})
	r := v.(*usageRead)
	r.mu.Lock()
	if r.done == nil && time.Since(r.at) < usageFresh {
		defer r.mu.Unlock()
		return r.u, r.err
	}
	if r.done == nil {
		r.done = make(chan struct{})
		done := r.done
		if !e.goBG(func() { // not tied to this caller: the others may still want it
			u, err := e.readUsage(id)
			if err == nil && u != nil {
				if d, ok := placementDisk(u.Disks); ok {
					e.noteDisk(id, d.Free, d.Total)
				}
				u.Pressure = e.livePressure(id, u)
			}
			r.mu.Lock()
			r.u, r.err, r.at, r.done = u, err, time.Now(), nil
			r.mu.Unlock()
			close(done)
		}) {
			r.done = nil
			r.mu.Unlock()
			return nil, errors.New("switchboard is shutting down")
		}
	}
	done := r.done
	r.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.u, r.err
}

func (e *Engine) readUsage(id string) (*HostUsage, error) {
	if id == store.LocalMachine {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return CollectHostUsage(ctx, e.cfg.DataDir, e.hostLabel())
	}
	return e.askUsage(id, "usage")
}

// readLoad reads a machine's CPU, load, memory and disks only (CollectHostLoad), for
// placement. A machine that doesn't know the light reading gives its full one.
func (e *Engine) readLoad(ctx context.Context, id string) (*HostUsage, error) {
	if id == store.LocalMachine {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return CollectHostLoad(ctx, e.cfg.DataDir)
	}
	u, err := e.askUsage(id, "load")
	if err != nil && strings.Contains(err.Error(), `unknown command "load"`) {
		return e.MachineUsage(ctx, id)
	}
	return u, err
}

// noteDockerHost keeps a machine's Docker from a reading of its usage or load.
func (e *Engine) noteDockerHost(id string, u *HostUsage) {
	if u != nil && u.DockerHost != nil {
		e.noteDocker(id, u.DockerHost, nil)
	}
}

// noteDocker keeps a machine's Docker as it last said it (with every poll, and in its usage),
// and tells the apps when it changed: a notice Set up again fixed goes away within a poll.
// was is what the machine said at hello, for its first reading since.
func (e *Engine) noteDocker(id string, h, was *DockerHost) {
	if h == nil {
		return
	}
	if v, ok := e.dockerSeen.Load(id); ok {
		was = v.(*DockerHost)
	}
	e.dockerSeen.Store(id, h)
	if !reflect.DeepEqual(was, h) {
		e.machinesChanged()
	}
}

// noteLocalDocker tells the apps when the server's own computer's Docker changed (it has no
// poll: the machines list reads it each time).
func (e *Engine) noteLocalDocker() {
	h := ReadDockerHost()
	if h == nil {
		return
	}
	v, ok := e.dockerSeen.Swap(store.LocalMachine, h)
	if ok && !reflect.DeepEqual(v.(*DockerHost), h) {
		e.machinesChanged()
	}
}

// machineDocker is a machine's Docker: its last reading, or what it said at hello.
func (e *Engine) machineDocker(m *store.Machine) *DockerHost {
	if m.ID == store.LocalMachine {
		return ReadDockerHost()
	}
	if v, ok := e.dockerSeen.Load(m.ID); ok {
		return v.(*DockerHost)
	}
	return m.Info.Docker
}

// askUsage asks another machine for its usage ("usage") or its load ("load").
func (e *Engine) askUsage(id, typ string) (*HostUsage, error) {
	if !e.machineOnline(id) {
		return nil, unavailable(e.offlineWhy(id))
	}
	// an online machine answers within a second; one that just went away isn't noticed as
	// offline for up to a minute
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := e.commandData(ctx, id, typ, struct{}{})
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return nil, unavailable("the machine is offline or busy: it didn't answer within 5 seconds")
	case typ == "usage" && strings.Contains(err.Error(), `unknown command "usage"`):
		return nil, unavailable("update this machine to see its usage: it runs an older Switchboard")
	default: // it went offline or restarted meanwhile, or couldn't read its own usage
		return nil, unavailable(err.Error())
	}
	var u HostUsage
	if err := json.Unmarshal(data, &u); err != nil {
		return nil, fmt.Errorf("the machine sent an unreadable answer")
	}
	u.tidy()
	e.noteDockerHost(id, &u)
	return &u, nil
}

// tidy bounds what another machine sent before the app shows it.
func (u *HostUsage) tidy() {
	u.Hostname, u.OS, u.Kernel, u.Arch = clip(u.Hostname, 100), clip(u.OS, 100), clip(u.Kernel, 100), clip(u.Arch, 20)
	u.UptimeS = max(0, u.UptimeS)
	u.CPU.Cores = min(max(0, u.CPU.Cores), 65536)
	u.CPU.Percent = min(max(0, u.CPU.Percent), 100)
	for i := range u.CPU.Load {
		u.CPU.Load[i] = min(max(0, u.CPU.Load[i]), 1e6)
	}
	m := &u.Memory
	m.Used, m.Available = min(m.Used, m.Total), min(m.Available, m.Total)
	m.SwapUsed = min(m.SwapUsed, m.SwapTotal)
	u.Disks = u.Disks[:min(len(u.Disks), 8)]
	for i := range u.Disks {
		d := &u.Disks[i]
		d.Mount, d.FS = clip(d.Mount, 300), clip(d.FS, 40)
		d.Roles = slices.DeleteFunc(d.Roles, func(r string) bool { return r != "system" && r != "docker" && r != "data" })
		d.Roles = d.Roles[:min(len(d.Roles), 3)]
		d.Used, d.Free = min(d.Used, d.Total), min(d.Free, d.Total)
		d.Percent = min(max(0, d.Percent), 100)
	}
	u.DockerHost = tidyDockerHost(u.DockerHost)
	if u.Pressure != nil {
		u.Pressure.tidy(u.Memory.Total)
	}
	if u.Docker != nil {
		dk := u.Docker
		dk.Root = clip(dk.Root, 300)
		dk.Chats, dk.Containers, dk.Images = max(0, dk.Chats), max(0, dk.Containers), max(0, dk.Images)
	}
}

// CollectHostUsage reads this computer's usage. dataDir is Switchboard's state; hostLabel
// marks the chat containers it runs.
func CollectHostUsage(ctx context.Context, dataDir, hostLabel string) (*HostUsage, error) {
	u, err := collectCPUMem(ctx)
	if err != nil {
		return nil, err
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		u.UptimeS = parseUptime(string(b))
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		u.Kernel = strings.TrimSpace(string(b))
	}
	for _, f := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		if b, err := os.ReadFile(f); err == nil {
			u.OS = parseOSRelease(string(b))
			break
		}
	}
	u.Docker = dockerUsage(ctx, dataDir, hostLabel)
	root := ""
	if u.Docker != nil {
		root = u.Docker.Root
		dockerRootCache.set(root)
	}
	u.Disks = hostDisks(dataDir, root)
	u.DockerHost = ReadDockerHost()
	return u, nil
}

// CollectHostLoad is the light reading placement samples every 30 s: CPU, load, memory and
// the disks. No Docker counts or sizes; Docker's data root is asked at most every 10 minutes.
func CollectHostLoad(ctx context.Context, dataDir string) (*HostUsage, error) {
	u, err := collectCPUMem(ctx)
	if err != nil {
		return nil, err
	}
	u.Disks = hostDisks(dataDir, dockerRootCache.get(ctx))
	u.DockerHost = ReadDockerHost()
	return u, nil
}

// hostDisks measures the root, Docker's data root (when known) and Switchboard's data.
func hostDisks(dataDir, dockerRoot string) []DiskUsage {
	paths := []diskPath{{"/", "system"}}
	if dockerRoot != "" {
		paths = append(paths, diskPath{dockerRoot, "docker"})
	}
	paths = append(paths, diskPath{dataDir, "data"})
	mounts, _ := os.ReadFile("/proc/self/mountinfo")
	return disks(parseMountinfo(string(mounts)), paths, statfs)
}

// dockerRootCache is Docker's data root as last asked (it moves only with a daemon restart).
type rootCache struct {
	sync.Mutex
	root string
	at   time.Time
}

var dockerRootCache rootCache

func (c *rootCache) get(ctx context.Context) string {
	c.Lock()
	defer c.Unlock()
	if c.at.IsZero() || time.Since(c.at) > 10*time.Minute {
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if out, err := docker(dctx, "info", "--format", "{{.DockerRootDir}}"); err == nil {
			c.root = strings.TrimSpace(out)
		}
		c.at = time.Now() // (not answering: asked again later, the last root kept)
	}
	return c.root
}

func (c *rootCache) set(root string) {
	c.Lock()
	defer c.Unlock()
	c.root, c.at = root, time.Now()
}

// collectCPUMem reads CPU (over a quarter of a second), load and memory.
func collectCPUMem(ctx context.Context) (*HostUsage, error) {
	if runtime.GOOS != "linux" {
		return nil, unavailable("Usage can't be read on " + runtime.GOOS + " yet: only Linux machines report it")
	}
	// the CPU first, alone: asking Docker meanwhile would show up as load on a small machine
	first, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil, err
	}
	select {
	case <-time.After(250 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	second, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil, err
	}
	u := &HostUsage{Taken: time.Now().UnixMilli(), Arch: runtime.GOARCH}
	u.Hostname, _ = os.Hostname()
	u.CPU.Percent, u.CPU.Cores = cpuPercent(string(first), string(second))
	if u.CPU.Cores == 0 {
		u.CPU.Cores = runtime.NumCPU()
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		u.CPU.Load = parseLoadavg(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		u.Memory = parseMeminfo(string(b))
	}
	u.Pressure = readPressure()
	return u, nil
}

// ---------- CPU, memory, host ----------

// cpuPercent is how busy the CPUs were between two /proc/stat readings (idle and iowait
// count as idle), and how many CPUs the second lists.
func cpuPercent(before, after string) (float64, int) {
	busy0, total0 := cpuTimes(before)
	busy1, total1 := cpuTimes(after)
	cores := 0
	for _, line := range strings.Split(after, "\n") {
		if len(line) > 3 && strings.HasPrefix(line, "cpu") && line[3] >= '0' && line[3] <= '9' {
			cores++
		}
	}
	if total0 == 0 || total1 <= total0 || busy1 < busy0 {
		return 0, cores
	}
	p := float64(busy1-busy0) / float64(total1-total0) * 100
	return min(100, max(0, p)), cores
}

// cpuTimes adds up the aggregate "cpu" line: user nice system idle iowait irq softirq steal
// (guest time is already in user).
func cpuTimes(stat string) (busy, total uint64) {
	line, _, _ := strings.Cut(stat, "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0
	}
	for i, s := range f[1:min(len(f), 9)] {
		v, _ := strconv.ParseUint(s, 10, 64)
		total += v
		if i != 3 && i != 4 { // idle, iowait
			busy += v
		}
	}
	return busy, total
}

func parseLoadavg(s string) (out [3]float64) {
	f := strings.Fields(s)
	for i := 0; i < 3 && i < len(f); i++ {
		out[i], _ = strconv.ParseFloat(f[i], 64)
	}
	return out
}

func parseMeminfo(s string) MemUsage {
	kb := map[string]uint64{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
		kb[k] = n * 1024
	}
	avail, ok := kb["MemAvailable"]
	if !ok { // kernels before 3.14
		avail = kb["MemFree"] + kb["Buffers"] + kb["Cached"]
	}
	m := MemUsage{Total: kb["MemTotal"], Available: min(avail, kb["MemTotal"]), SwapTotal: kb["SwapTotal"]}
	m.Used = m.Total - m.Available
	if kb["SwapFree"] <= m.SwapTotal {
		m.SwapUsed = m.SwapTotal - kb["SwapFree"]
	}
	return m
}

func parseUptime(s string) int64 {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

// parseOSRelease gives the system's name from os-release: PRETTY_NAME, else NAME.
func parseOSRelease(s string) string {
	vals := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			if uq, err := strconv.Unquote(v); err == nil {
				v = uq
			} else {
				v = strings.Trim(v, `"'`)
			}
			vals[k] = v
		}
	}
	return firstNonEmpty(vals["PRETTY_NAME"], vals["NAME"])
}

// ---------- disks ----------

type mount struct {
	dev    string // major:minor; btrfs subvolumes of one filesystem share it
	point  string
	fstype string
}

type diskPath struct{ path, role string }

// parseMountinfo reads /proc/self/mountinfo: "id parent major:minor root point opts... - type
// source superopts".
func parseMountinfo(s string) []mount {
	var out []mount
	for _, line := range strings.Split(s, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		f, g := strings.Fields(pre), strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 1 {
			continue
		}
		out = append(out, mount{dev: f[2], point: unescapeMount(f[4]), fstype: g[0]})
	}
	return out
}

// unescapeMount undoes the kernel's octal escapes in mount paths (\040 is a space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// mountOf is the mount a path lives on: the longest mount point it's under (the last one
// mounted, if several are stacked there).
func mountOf(mounts []mount, path string) (mount, bool) {
	var best mount
	found := false
	for _, m := range mounts {
		under := path == m.point || m.point == "/" || strings.HasPrefix(path, m.point+"/")
		if under && (!found || len(m.point) >= len(best.point)) {
			best, found = m, true
		}
	}
	return best, found
}

type fsStat struct{ total, free, avail uint64 } // bytes; free counts root's reserve, avail doesn't

func statfs(path string) (fsStat, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return fsStat{}, err
	}
	bs := uint64(st.Bsize) // (the fields' types differ by architecture)
	return fsStat{total: uint64(st.Blocks) * bs, free: uint64(st.Bfree) * bs, avail: uint64(st.Bavail) * bs}, nil
}

// disks measures the filesystems the paths are on, once each, listing what each holds.
func disks(mounts []mount, paths []diskPath, stat func(string) (fsStat, error)) []DiskUsage {
	out := []DiskUsage{}
	byDev := map[string]int{}
	for _, p := range paths {
		path := filepath.Clean(p.path)
		if real, err := filepath.EvalSymlinks(path); err == nil {
			path = real
		}
		m, ok := mountOf(mounts, path)
		if !ok { // (mountinfo unreadable: measured, but its path isn't shown)
			m = mount{dev: "?" + path}
		}
		if i, seen := byDev[m.dev]; seen {
			if !slices.Contains(out[i].Roles, p.role) {
				out[i].Roles = append(out[i].Roles, p.role)
			}
			continue
		}
		st, err := stat(path)
		if err != nil || st.total == 0 {
			continue
		}
		d := DiskUsage{Mount: m.point, FS: m.fstype, Roles: []string{p.role}, Total: st.total, Free: st.avail}
		if st.total > st.free {
			d.Used = st.total - st.free
		}
		if d.Used+d.Free > 0 {
			d.Percent = float64(d.Used) / float64(d.Used+d.Free) * 100
		}
		byDev[m.dev] = len(out)
		out = append(out, d)
	}
	return out
}

// ---------- Docker ----------

var dfCache struct {
	sync.Mutex
	at            time.Time
	busy          bool
	images, cache uint64
}

// dockerDisk is what Docker's images and build cache take, as last measured. Working that out
// can take seconds and real work on a busy host, so it's measured in the background, at most
// every five minutes (the first answers have no sizes yet).
func dockerDisk() (images, cache uint64) {
	dfCache.Lock()
	defer dfCache.Unlock()
	if !dfCache.busy && (dfCache.at.IsZero() || time.Since(dfCache.at) > 5*time.Minute) {
		dfCache.busy = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			out, err := docker(ctx, "system", "df", "--format", "{{.Type}}\t{{.Size}}")
			dfCache.Lock()
			defer dfCache.Unlock()
			if err == nil {
				dfCache.images, dfCache.cache = parseDockerDF(out)
			}
			dfCache.at, dfCache.busy = time.Now(), false
		}()
	}
	return dfCache.images, dfCache.cache
}

// dockerUsage asks Docker what runs and what its images take; nil if it doesn't answer.
func dockerUsage(ctx context.Context, dataDir, hostLabel string) *DockerUsage {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := docker(ctx, "info", "--format", "{{.DockerRootDir}}\t{{.ContainersRunning}}\t{{.Images}}")
	if err != nil {
		return nil
	}
	d := parseDockerInfo(out)
	if d == nil {
		return nil
	}
	if chats, err := runningChats(ctx, hostLabel, dataDir); err == nil {
		d.Chats = len(chats)
	}
	d.ImagesBytes, d.CacheBytes = dockerDisk()
	return d
}

// parseDockerInfo reads `docker info --format '{{.DockerRootDir}}\t{{.ContainersRunning}}\t{{.Images}}'`;
// nil when the daemon's side is missing (the client prints empty fields without it).
func parseDockerInfo(s string) *DockerUsage {
	f := strings.Split(strings.TrimSpace(s), "\t")
	if len(f) != 3 || f[0] == "" {
		return nil
	}
	running, err1 := strconv.Atoi(f[1])
	images, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil {
		return nil
	}
	return &DockerUsage{Root: f[0], Containers: running, Images: images}
}

// parseDockerDF reads `docker system df --format '{{.Type}}\t{{.Size}}'`.
func parseDockerDF(s string) (images, cache uint64) {
	for _, line := range strings.Split(s, "\n") {
		typ, size, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		switch typ {
		case "Images":
			images = parseDockerSize(size)
		case "Build Cache":
			cache = parseDockerSize(size)
		}
	}
	return images, cache
}

// parseDockerSize reads Docker's human sizes ("7.243GB", "512kB", "0B"): decimal units.
func parseDockerSize(s string) uint64 {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		mult   float64
	}{{"PB", 1e15}, {"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"kB", 1e3}, {"KB", 1e3}, {"B", 1}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
			if err != nil || v < 0 {
				return 0
			}
			return uint64(v * u.mult)
		}
	}
	return 0
}
