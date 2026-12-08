package core

import (
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestCPUPercent(t *testing.T) {
	before := "cpu  100 0 100 700 100 0 0 0 50 0\ncpu0 50 0 50 350 50 0 0 0 25 0\ncpu1 50 0 50 350 50 0 0 0 25 0\nintr 1\n"
	// +100 busy (user 60, system 30, softirq 10), +300 idle/iowait: 25% busy; guest isn't counted twice
	after := "cpu  160 0 130 950 150 0 10 0 90 0\ncpu0 80 0 65 475 75 0 5 0 45 0\ncpu1 80 0 65 475 75 0 5 0 45 0\nintr 2\n"
	p, cores := cpuPercent(before, after)
	if math.Abs(p-25) > 1e-9 || cores != 2 {
		t.Fatalf("got %v%% on %d cores, want 25%% on 2", p, cores)
	}
	if p, _ := cpuPercent(after, after); p != 0 { // no time passed
		t.Fatalf("no change: %v%%", p)
	}
	if p, _ := cpuPercent("garbage", after); p != 0 {
		t.Fatalf("unreadable: %v%%", p)
	}
}

func TestParseMeminfo(t *testing.T) {
	m := parseMeminfo(`MemTotal:       32000000 kB
MemFree:         1000000 kB
MemAvailable:   24000000 kB
Buffers:          500000 kB
Cached:         10000000 kB
SwapTotal:       8000000 kB
SwapFree:        6000000 kB
`)
	want := MemUsage{Total: 32000000 * 1024, Available: 24000000 * 1024, Used: 8000000 * 1024, SwapTotal: 8000000 * 1024, SwapUsed: 2000000 * 1024}
	if m != want {
		t.Fatalf("got %+v, want %+v", m, want)
	}
	old := parseMeminfo("MemTotal: 1000 kB\nMemFree: 100 kB\nBuffers: 50 kB\nCached: 250 kB\n") // no MemAvailable
	if old.Available != 400*1024 || old.Used != 600*1024 || old.SwapUsed != 0 {
		t.Fatalf("without MemAvailable: %+v", old)
	}
}

func TestParseHostFiles(t *testing.T) {
	if got := parseLoadavg("1.25 0.98 0.50 2/1234 5678\n"); got != [3]float64{1.25, 0.98, 0.5} {
		t.Fatalf("loadavg: %v", got)
	}
	if got := parseUptime("356213.42 2765432.10\n"); got != 356213 {
		t.Fatalf("uptime: %v", got)
	}
	osr := "NAME=\"Arch Linux\"\nPRETTY_NAME=\"Arch Linux\"\nID=arch\n"
	if got := parseOSRelease(osr); got != "Arch Linux" {
		t.Fatalf("os-release: %q", got)
	}
	if got := parseOSRelease("NAME='Debian GNU/Linux'\nID=debian\n"); got != "Debian GNU/Linux" {
		t.Fatalf("os-release without PRETTY_NAME: %q", got)
	}
}

const mountinfoFixture = `26 32 0:24 / /proc rw,nosuid,nodev,noexec,relatime shared:5 - proc proc rw
29 32 0:26 / /run rw,nosuid,nodev,relatime shared:12 - tmpfs run rw,mode=755
32 2 0:29 /@ / rw,relatime shared:1 - btrfs /dev/mapper/root rw,compress=zstd:3,subvol=/@
57 32 0:29 /@home /home rw,relatime shared:157 - btrfs /dev/mapper/root rw,subvol=/@home
72 32 259:1 / /boot rw,relatime shared:167 - vfat /dev/nvme0n1p1 rw
80 32 259:3 / /srv/big\040disk rw,relatime shared:170 - ext4 /dev/sdb1 rw
`

func TestParseMountinfo(t *testing.T) {
	ms := parseMountinfo(mountinfoFixture)
	if len(ms) != 6 {
		t.Fatalf("got %d mounts", len(ms))
	}
	if ms[5] != (mount{dev: "259:3", point: "/srv/big disk", fstype: "ext4"}) {
		t.Fatalf("escaped mount: %+v", ms[5])
	}
	for path, want := range map[string]string{"/": "/", "/var/lib/docker": "/", "/home/me/.local/share/switchboard": "/home",
		"/srv/big disk/docker": "/srv/big disk", "/bootstrap": "/", "/boot": "/boot"} {
		if m, ok := mountOf(ms, path); !ok || m.point != want {
			t.Errorf("%s: on %q, want %q", path, m.point, want)
		}
	}
	if got := unescapeMount(`a\134b\011c\`); got != "a\\b\tc\\" {
		t.Errorf("unescape: %q", got)
	}
}

func TestDisks(t *testing.T) {
	ms := parseMountinfo(mountinfoFixture)
	stats := map[string]fsStat{
		"/":                  {total: 1000, free: 400, avail: 300}, // 100 reserved for root
		"/home/me/sb":        {total: 1000, free: 400, avail: 300},
		"/srv/big disk/dock": {total: 2000, free: 2000, avail: 2000},
	}
	stat := func(p string) (fsStat, error) {
		if s, ok := stats[p]; ok {
			return s, nil
		}
		return fsStat{}, errors.New("no such file")
	}
	// / and /home are subvolumes of one btrfs filesystem: shown once, with both roles (once
	// each); a path that can't be measured is left out
	got := disks(ms, []diskPath{{"/", "system"}, {"/srv/big disk/dock", "docker"}, {"/home/me/sb", "data"},
		{"/home/me/other", "data"}, {"/boot/gone", "boot"}}, stat)
	used, avail := 600.0, 300.0
	want := []DiskUsage{
		{Mount: "/", FS: "btrfs", Roles: []string{"system", "data"}, Total: 1000, Used: 600, Free: 300, Percent: used / (used + avail) * 100},
		{Mount: "/srv/big disk", FS: "ext4", Roles: []string{"docker"}, Total: 2000, Used: 0, Free: 2000, Percent: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestParseDockerDF(t *testing.T) {
	images, cache := parseDockerDF("Images\t7.243GB\nContainers\t0B\nLocal Volumes\t0B\nBuild Cache\t481.7MB\n")
	if images != 7243000000 || cache != 481700000 {
		t.Fatalf("got %d, %d", images, cache)
	}
	for in, want := range map[string]uint64{"0B": 0, "512kB": 512000, "1.5TB": 1.5e12, "junk": 0, "-1GB": 0} {
		if got := parseDockerSize(in); got != want {
			t.Errorf("%s: %d, want %d", in, got, want)
		}
	}
}

// The real thing, on this computer (Docker may be absent: that part is optional).
func TestCollectHostUsage(t *testing.T) {
	u, err := CollectHostUsage(t.Context(), t.TempDir(), "test@none")
	if err != nil {
		t.Fatal(err)
	}
	if u.CPU.Cores < 1 || u.CPU.Percent < 0 || u.CPU.Percent > 100 || u.Memory.Total == 0 || u.Memory.Used > u.Memory.Total || u.Kernel == "" {
		t.Fatalf("implausible: %+v", u)
	}
	if len(u.Disks) == 0 || u.Disks[0].Mount != "/" || u.Disks[0].Roles[0] != "system" || u.Disks[0].Total == 0 {
		t.Fatalf("disks: %+v", u.Disks)
	}
}

func TestHostUsageTidy(t *testing.T) {
	u := HostUsage{Disks: make([]DiskUsage, 20), UptimeS: -5,
		CPU:    CPUUsage{Cores: -2, Percent: 250, Load: [3]float64{-1, 2, 1e9}},
		Memory: MemUsage{Total: 100, Used: 500, Available: 900, SwapTotal: 10, SwapUsed: 50},
		Docker: &DockerUsage{Chats: -1, Containers: -3, Images: 4}}
	u.Disks[0] = DiskUsage{Roles: []string{"system", "<b>evil</b>", "data", "docker", "system"}, Total: 10, Used: 30, Free: 40, Percent: -7}
	u.tidy()
	if len(u.Disks) != 8 || !reflect.DeepEqual(u.Disks[0].Roles, []string{"system", "data", "docker"}) {
		t.Fatalf("not bounded: %d disks, roles %v", len(u.Disks), u.Disks[0].Roles)
	}
	d := u.Disks[0]
	if u.UptimeS != 0 || u.CPU.Cores != 0 || u.CPU.Percent != 100 || u.CPU.Load != [3]float64{0, 2, 1e6} ||
		u.Memory.Used != 100 || u.Memory.Available != 100 || u.Memory.SwapUsed != 10 ||
		d.Used != 10 || d.Free != 10 || d.Percent != 0 || *u.Docker != (DockerUsage{Images: 4}) {
		t.Fatalf("not clamped: %+v %+v", u, *u.Docker)
	}
}

func TestParseDockerInfo(t *testing.T) {
	if d := parseDockerInfo("/var/lib/docker\t3\t12\n"); d == nil || *d != (DockerUsage{Root: "/var/lib/docker", Containers: 3, Images: 12}) {
		t.Fatalf("got %+v", d)
	}
	for _, s := range []string{"\t\t\n", "", "/x\t\t", "/x\t1"} { // the daemon didn't answer
		if d := parseDockerInfo(s); d != nil {
			t.Errorf("%q: %+v", s, d)
		}
	}
}

// Without mountinfo a disk is still measured, but no path is shown.
func TestDisksWithoutMountinfo(t *testing.T) {
	got := disks(nil, []diskPath{{"/srv/secret/state", "data"}}, func(string) (fsStat, error) { return fsStat{total: 10, free: 5, avail: 5}, nil })
	if len(got) != 1 || got[0].Mount != "" || got[0].Total != 10 {
		t.Fatalf("got %+v", got)
	}
}

// Many asking at once share one reading, and a reading is reused for a moment after.
func TestMachineUsageShared(t *testing.T) {
	e := newTestEngine(t)
	got := make(chan *HostUsage, 5)
	for range 5 {
		go func() {
			u, err := e.MachineUsage(t.Context(), store.LocalMachine)
			if err != nil {
				t.Error(err)
			}
			got <- u
		}()
	}
	first := <-got
	for range 4 {
		if u := <-got; u != first {
			t.Fatal("concurrent requests read the machine separately")
		}
	}
	if u, _ := e.MachineUsage(t.Context(), store.LocalMachine); u != first {
		t.Fatal("a fresh reading wasn't reused")
	}
	if _, err := e.MachineUsage(t.Context(), "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown machine: %v", err)
	}
	m, _, err := e.CreateMachine("away", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.MachineUsage(t.Context(), m.ID); !errors.Is(err, ErrUsageUnavailable) {
		t.Fatalf("offline machine: %v", err)
	}
}
