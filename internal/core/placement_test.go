package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const gb = 1 << 30

// sample builds a usage sample: CPU busy (0..1), 1-minute load, cores, GB available of
// total, GB disk free of total.
func sample(busy, load float64, cores int, memAvail, memTotal, diskFree, diskTotal float64) *usageSample {
	return &usageSample{at: time.Now(), busy: busy, load: load / float64(cores), cores: cores,
		memAvail: uint64(memAvail * gb), memTotal: uint64(memTotal * gb),
		diskFree: uint64(diskFree * gb), diskTotal: uint64(diskTotal * gb), hasDisk: true}
}

func idle() *usageSample { return sample(0.05, 0.2, 8, 28, 32, 400, 500) }

func TestScoreCandidates(t *testing.T) {
	cand := func(id string, u *usageSample, f ...func(*placeCandidate)) placeCandidate {
		c := placeCandidate{ID: id, Name: id, Capacity: 4, Usage: u}
		for _, fn := range f {
			fn(&c)
		}
		return c
	}
	running := func(n int) func(*placeCandidate) { return func(c *placeCandidate) { c.Running = n } }
	image := func(c *placeCandidate) { c.Image, c.Repos = true, true }
	price := func(p float64) func(*placeCandidate) { return func(c *placeCandidate) { c.Price = p } }
	tests := []struct {
		name    string
		cs      []placeCandidate
		want    string
		warning bool
		reason  string // a part of the reason
	}{
		{"single machine", []placeCandidate{cand("a", nil)}, "a", false, "only machine"},
		{"idle beats loaded",
			[]placeCandidate{cand("busy", sample(0.9, 7, 8, 4, 32, 400, 500)), cand("idle", idle())}, "idle", false, "CPU"},
		{"load per core counts, not only the instant CPU",
			[]placeCandidate{cand("loaded", sample(0.1, 16, 8, 28, 32, 400, 500)), cand("calm", sample(0.2, 1, 8, 28, 32, 400, 500))}, "calm", false, ""},
		{"low disk is skipped",
			[]placeCandidate{cand("tight", sample(0, 0, 16, 60, 64, 3, 500)), cand("ok", sample(0.6, 5, 8, 10, 32, 100, 500))}, "ok", false, "low on disk"},
		{"low memory is skipped",
			[]placeCandidate{cand("tight", sample(0, 0, 16, 0.5, 64, 400, 500)), cand("ok", sample(0.6, 5, 8, 10, 32, 100, 500))}, "ok", false, "low on memory"},
		{"the image there wins a near tie",
			[]placeCandidate{cand("cold", idle()), cand("warm", sample(0.15, 1, 8, 26, 32, 380, 500), image)}, "warm", false, "image"},
		{"the image doesn't beat a busy machine",
			[]placeCandidate{cand("warm", sample(0.95, 8, 8, 4, 32, 300, 500), image), cand("cold", idle())}, "cold", false, ""},
		{"price breaks a tie",
			[]placeCandidate{cand("dear", idle(), price(0.9)), cand("cheap", idle(), price(0.2))}, "cheap", false, "cheaper"},
		{"price doesn't beat real headroom",
			[]placeCandidate{cand("cheap", sample(0.5, 4, 8, 16, 32, 300, 500), price(0.2)), cand("dear", idle(), price(0.9))}, "dear", false, ""},
		{"an unpriced machine costs nothing extra",
			[]placeCandidate{cand("dear", idle(), price(0.5)), cand("free", idle())}, "free", false, "nothing extra"},
		{"full machines come after ones with room",
			[]placeCandidate{cand("full", idle(), running(4)), cand("room", sample(0.7, 6, 8, 8, 32, 100, 500), running(1))}, "room", false, "full"},
		{"all full: the least full, no warning",
			[]placeCandidate{cand("a", idle(), running(6)), cand("b", idle(), running(4))}, "b", false, ""},
		{"chats count against capacity",
			[]placeCandidate{cand("a", idle(), running(3)), cand("b", idle(), running(1))}, "b", false, "1 of 4 chats"},
		{"all below a floor: the least bad, with a warning",
			[]placeCandidate{cand("worse", sample(0, 0, 8, 28, 32, 1, 500)), cand("bad", sample(0.5, 4, 8, 28, 32, 4, 500))}, "bad", true, ""},
		{"low memory beats low disk in a fallback",
			[]placeCandidate{cand("nodisk", sample(0, 0, 8, 28, 32, 1, 500)), cand("nomem", sample(0, 0, 8, 0.2, 32, 400, 500))}, "nomem", true, ""},
		{"no sample: neutral, never filtered",
			[]placeCandidate{cand("unknown", nil), cand("tight", sample(0, 0, 8, 28, 32, 2, 500))}, "unknown", false, ""},
		{"a tie goes to this machine",
			[]placeCandidate{cand("mc_x", idle()), cand(store.LocalMachine, idle())}, store.LocalMachine, false, "tied with mc_x"},
		{"a tie names who it tied with, and what beat the rest",
			[]placeCandidate{cand("a", idle()), cand("b", idle()), cand("busy", sample(0.9, 7, 8, 4, 32, 400, 500))}, "a", false, "(tied with b): CPU"},
		{"a tie otherwise goes to the first listed (the oldest)",
			[]placeCandidate{cand("mc_1", idle()), cand("mc_2", idle())}, "mc_1", false, ""},
		{"chats on their way lower the score, not below the memory floor",
			[]placeCandidate{cand("a", sample(0, 0, 8, 2, 32, 400, 500), func(c *placeCandidate) { c.Unsampled = 3 }),
				cand("b", sample(0.9, 7, 8, 1.5, 32, 400, 500))}, "a", false, ""},
		{"placements not sampled yet count as busy cores",
			[]placeCandidate{cand("small", sample(0, 0, 2, 6, 8, 400, 500), func(c *placeCandidate) { c.Unsampled = 2 }),
				cand("big", sample(0.2, 2, 16, 20, 32, 400, 500))}, "big", false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ranked := scoreCandidates(tc.cs)
			if got := ranked[0].c.ID; got != tc.want {
				t.Fatalf("picked %s, want %s; scores: %s", got, tc.want, describe(ranked))
			}
			if w := placementWarning(ranked[0]); (w != "") != tc.warning {
				t.Fatalf("warning %q, want one: %v", w, tc.warning)
			}
			if r := placementReason(ranked); !strings.Contains(r, tc.reason) {
				t.Fatalf("reason %q lacks %q", r, tc.reason)
			}
		})
	}
}

func describe(ranked []placeScore) string {
	var b strings.Builder
	for _, s := range ranked {
		fmt.Fprintf(&b, "%s=%.3f(tier %d cpu %.2f mem %.2f disk %.2f slots %.2f) ", s.c.ID, s.Score, s.tier(), s.CPU, s.Mem, s.Disk, s.Slots)
	}
	return b.String()
}

func TestPlacementDisk(t *testing.T) {
	ds := []DiskUsage{{Mount: "/", Roles: []string{"system"}}, {Mount: "/data", Roles: []string{"data"}}, {Mount: "/var/lib/docker", Roles: []string{"docker"}}}
	if d, _ := placementDisk(ds); d.Mount != "/var/lib/docker" {
		t.Fatalf("got %s, want Docker's", d.Mount)
	}
	if d, _ := placementDisk(ds[:2]); d.Mount != "/data" {
		t.Fatalf("got %s, want the data disk", d.Mount)
	}
	if _, ok := placementDisk(nil); ok {
		t.Fatal("no disks: none")
	}
}

// ---------- the engine, with fake machines ----------

type fakePool struct {
	e     *Engine
	calls atomic.Int64
	mu    sync.Mutex
	usage map[string]*HostUsage
}

func hostUsage(busy float64, cores int, memAvailGB, diskFreeGB float64) *HostUsage {
	return &HostUsage{Taken: time.Now().UnixNano(),
		CPU:    CPUUsage{Cores: cores, Percent: busy * 100, Load: [3]float64{busy * float64(cores)}},
		Memory: MemUsage{Total: 32 * gb, Available: uint64(memAvailGB * gb)},
		Disks:  []DiskUsage{{Mount: "/var/lib/docker", Roles: []string{"docker"}, Total: 500 * gb, Free: uint64(diskFreeGB * gb)}}}
}

// newPool makes an engine whose machines are online and report the given usage; "local"
// is this machine, the others are added.
func newPool(t *testing.T, machines map[string]*HostUsage, labels map[string][]string) (*fakePool, map[string]string) {
	t.Helper()
	e := newTestEngine(t)
	f := &fakePool{e: e, usage: map[string]*HostUsage{}}
	ids := map[string]string{"local": store.LocalMachine}
	for name := range machines {
		if name == "local" {
			continue
		}
		m, _, err := e.st.CreateMachine(name, labels[name], 4)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = m.ID
		c := e.conn(m.ID)
		c.mu.Lock()
		c.lastPoll = time.Now().Add(time.Hour) // online for the test
		c.mu.Unlock()
	}
	if _, ok := machines["local"]; !ok {
		lm, _ := e.st.Machine(store.LocalMachine)
		lm.State = "draining"
		if err := e.st.UpdateMachine(lm); err != nil {
			t.Fatal(err)
		}
	}
	for name, u := range machines {
		f.usage[ids[name]] = u
	}
	e.place.usage = func(ctx context.Context, id string) (*HostUsage, error) {
		f.calls.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		if u := f.usage[id]; u != nil {
			c := *u
			return &c, nil
		}
		return nil, ErrUsageUnavailable
	}
	return f, ids
}

func (f *fakePool) chat(t *testing.T, p *store.Project) *store.Thread {
	t.Helper()
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Status: "idle"}
	if err := f.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return th
}

func (f *fakePool) orchestrator(t *testing.T, p *store.Project) *store.Thread {
	t.Helper()
	th := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "idle"}
	if err := f.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return th
}

func (f *fakePool) project(t *testing.T, labels ...string) *store.Project {
	t.Helper()
	p := &store.Project{Name: "p", MachineLabels: labels}
	if err := f.e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fakePool) place(t *testing.T, th *store.Thread, p *store.Project) string {
	t.Helper()
	id, _, err := f.e.pickMachine(context.Background(), th, p)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func placedEvent(t *testing.T, e *Engine, threadID string) map[string]any {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"placed"}, 1)
	if err != nil || len(evs) != 1 {
		t.Fatalf("no placed event: %v", err)
	}
	var m map[string]any
	_ = json.Unmarshal(evs[0].Payload, &m)
	return m
}

func TestPlaceSingleMachine(t *testing.T) {
	f, _ := newPool(t, map[string]*HostUsage{"local": hostUsage(0.99, 2, 0.1, 1)}, nil)
	p := f.project(t)
	th := f.chat(t, p)
	if got := f.place(t, th, p); got != store.LocalMachine {
		t.Fatalf("placed on %s", got)
	}
	if n := f.calls.Load(); n != 0 {
		t.Fatalf("a placement with no choice read usage %d times", n)
	}
	if ev := placedEvent(t, f.e, th.ID); ev["warning"] != nil || ev["reason"] != "the only machine available" {
		t.Fatalf("event %v", ev)
	}
	// it is sampled all the same: its disk is tidied when low, and its pressure shown
	f.e.sampleMachines(context.Background())
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("read %d times in a round", n)
	}
	if p := f.e.machinePressure(store.LocalMachine); p == nil || p.Level != pressureHigh {
		t.Fatalf("pressure %+v", p)
	}
}

func TestPlaceIdleOverLoaded(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"local": hostUsage(0.9, 8, 3, 300), "idle": hostUsage(0.05, 8, 28, 300)}, nil)
	f.e.sampleMachines(context.Background())
	if f.calls.Load() != 2 {
		t.Fatalf("sampled %d machines", f.calls.Load())
	}
	p := f.project(t)
	th := f.chat(t, p)
	if got := f.place(t, th, p); got != ids["idle"] {
		t.Fatalf("placed on %s", got)
	}
	ev := placedEvent(t, f.e, th.ID)
	if r, _ := ev["reason"].(string); !strings.Contains(r, "CPU") {
		t.Fatalf("reason %q", r)
	}
	if pl := f.e.Placement(th.ID); pl["machine"] != ids["idle"] || pl["reason"] == "" {
		t.Fatalf("placement %v", pl)
	}
}

func TestPlaceBurstSpreads(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"a": hostUsage(0.05, 8, 28, 300), "b": hostUsage(0.05, 8, 28, 300)}, nil)
	f.e.sampleMachines(context.Background())
	p := f.project(t)
	var wg sync.WaitGroup
	got := make([]string, 6)
	for i := range got { // at once, before any of them is running
		th := f.chat(t, p)
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _, _ = f.e.pickMachine(context.Background(), th, p)
		}()
	}
	wg.Wait()
	n := map[string]int{}
	for _, id := range got {
		n[id]++
	}
	if n[ids["a"]] != 3 || n[ids["b"]] != 3 {
		t.Fatalf("burst landed %v", n)
	}
}

func TestPlaceAllLowFallsBackWithWarning(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"a": hostUsage(0.05, 8, 28, 1), "b": hostUsage(0.5, 8, 28, 3)}, nil)
	f.e.sampleMachines(context.Background())
	p := f.project(t)
	th := f.chat(t, p)
	if got := f.place(t, th, p); got != ids["b"] {
		t.Fatalf("placed on %s", got)
	}
	ev := placedEvent(t, f.e, th.ID)
	if w, _ := ev["warning"].(string); !strings.Contains(w, "low on disk") {
		t.Fatalf("warning %q", w)
	}
}

func TestPlaceLabelsAndLocality(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{
		"local": hostUsage(0.05, 8, 28, 300), // no gpu label
		"gpu1":  hostUsage(0.1, 8, 26, 300),
		"gpu2":  hostUsage(0.05, 8, 28, 300),
	}, map[string][]string{"gpu1": {"gpu"}, "gpu2": {"gpu"}})
	f.e.sampleMachines(context.Background())
	p := f.project(t, "gpu")
	th := f.chat(t, p)
	if got := f.place(t, th, p); got != ids["gpu2"] {
		t.Fatalf("placed on %s, want the idler gpu machine", got)
	}
	f.e.markWarm(ids["gpu1"], p) // its image and repositories are on gpu1
	f.e.place.mu.Lock()
	f.e.place.reserved = nil
	f.e.place.mu.Unlock()
	th2 := f.chat(t, p)
	if got := f.place(t, th2, p); got != ids["gpu1"] {
		t.Fatalf("placed on %s, want where the image is", got)
	}
	// a new bootstrap: the image there is stale, the repositories aren't
	p.Bootstrap = "apt-get install -y jq"
	if err := f.e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	f.e.place.mu.Lock()
	f.e.place.reserved = nil
	f.e.place.mu.Unlock()
	th3 := f.chat(t, p)
	f.place(t, th3, p)
	ev := placedEvent(t, f.e, th3.ID)
	for _, s := range ev["scores"].([]any) {
		if s := s.(map[string]any); s["machine"] == ids["gpu1"] && s["image"] != false {
			t.Fatalf("a stale image counted: %v", s)
		}
	}
}

// A machine that says it can never run what the project turned on gets none of its chats: another
// does, or the chat fails at once with the reason. One that says nothing counts as before, and so
// does a chat that doesn't use it or lives there already.
func TestPlaceSkipsMachinesThatCantRunIt(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"mac": hostUsage(0.05, 8, 28, 300), "box": hostUsage(0.9, 8, 8, 100)}, nil)
	f.e.sampleMachines(context.Background())
	info := store.MachineInfo{OS: "darwin", Arch: "arm64", Cant: map[string]string{KindAndroid: "there is no Android emulator for it"}}
	if err := f.e.st.MachineSeen(ids["mac"], info); err != nil {
		t.Fatal(err)
	}
	plain := f.project(t)
	if got := f.place(t, f.chat(t, plain), plain); got != ids["mac"] {
		t.Fatalf("a chat without Android was placed on %s, want the idler Mac", got)
	}
	p := f.project(t)
	p.Android = "on"
	if got := f.place(t, f.chat(t, p), p); got != ids["box"] {
		t.Fatalf("placed on %s, want the machine that can run Android", got)
	}
	settled := f.chat(t, p)
	settled.MachineID = ids["mac"]
	if got := f.place(t, settled, p); got != ids["mac"] {
		t.Fatalf("a chat left its home machine for %s", got)
	}
	box, _ := f.e.st.Machine(ids["box"])
	box.State = "draining"
	if err := f.e.st.UpdateMachine(box); err != nil {
		t.Fatal(err)
	}
	_, waiting, err := f.e.pickMachine(context.Background(), f.chat(t, p), p)
	if err == nil || waiting || !strings.Contains(err.Error(), "mac: there is no Android emulator for it") {
		t.Fatalf("with the Mac alone: %v (waits: %v), want its reason at once", err, waiting)
	}
	if got := f.place(t, f.orchestrator(t, p), p); got != ids["mac"] {
		t.Fatalf("the orchestrator, which has no device, was placed on %q", got)
	}
}

func TestPlaceHomeMachineStays(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"local": hostUsage(0.05, 8, 28, 300), "busy": hostUsage(0.99, 8, 1, 2)}, nil)
	f.e.sampleMachines(context.Background())
	p := f.project(t)
	th := f.chat(t, p)
	th.MachineID = ids["busy"]
	if got := f.place(t, th, p); got != ids["busy"] {
		t.Fatalf("a chat left its home machine for %s", got)
	}
	if evs, _ := f.e.st.RecentEvents(th.ID, []string{"placed"}, 1); len(evs) != 0 {
		t.Fatal("staying home isn't a placement")
	}
}

func TestSampleSmoothsAndSkipsRepeats(t *testing.T) {
	e := newTestEngine(t)
	now := time.Now()
	u := hostUsage(1, 4, 8, 100)
	e.recordSample("m", u, now)
	e.recordSample("m", u, now.Add(time.Second)) // the same (cached) reading
	if s := e.place.samples["m"]; s.busy != 1 {
		t.Fatalf("busy %v", s.busy)
	}
	u2 := hostUsage(0, 4, 8, 100)
	u2.Taken++
	e.recordSample("m", u2, now.Add(30*time.Second))
	if s := e.place.samples["m"]; s.busy != 0.5 {
		t.Fatalf("busy %v, want smoothed 0.5", s.busy)
	}
	e.recordSample("m", hostUsage(0, 4, 8, 100), now.Add(10*time.Minute)) // after a gap: not smoothed
	if s := e.place.samples["m"]; s.busy != 0 {
		t.Fatalf("busy %v after a gap", s.busy)
	}
}

func TestMachinePrice(t *testing.T) {
	e := newTestEngine(t)
	m, _ := e.st.Machine(store.LocalMachine)
	m.Price = 0.42
	if err := e.UpdateMachine(m); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.Machine(store.LocalMachine); got.Price != 0.42 {
		t.Fatalf("price %v", got.Price)
	}
	for _, bad := range []float64{-1, maxPrice + 1, math.NaN()} {
		m.Price = bad
		if e.UpdateMachine(m) == nil {
			t.Fatalf("price %v accepted", bad)
		}
	}
}

func TestReservationsFollowTheStart(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"a": hostUsage(0.05, 8, 28, 300), "b": hostUsage(0.05, 8, 28, 300)}, nil)
	e := f.e
	p := f.project(t)
	slow, failed := f.chat(t, p), f.chat(t, p)
	long := time.Now().Add(-5 * time.Minute) // past reserveFor
	e.place.mu.Lock()
	e.place.reserved = map[string]reservation{slow.ID: {ids["a"], long}, failed.ID: {ids["a"], time.Now()}}
	e.place.mu.Unlock()
	e.setStatus(slow, "starting") // building its image
	e.setStatus(failed, "error")
	now := time.Now()
	if !e.place.reserved[slow.ID].pending(e, slow.ID, now) {
		t.Fatal("a chat still starting after 5 minutes isn't pending")
	}
	if e.place.reserved[failed.ID].pending(e, failed.ID, now) {
		t.Fatal("a failed start still counts")
	}
	e.setStatus(slow, "error")
	e.place.mu.Lock()
	e.pruneReservations(now)
	n := len(e.place.reserved)
	e.place.mu.Unlock()
	if n != 1 { // the failed one is fresh: kept, but not pending
		t.Fatalf("%d reservations left", n)
	}
}

func TestWarmMarksGoWithTheirMachineAndProject(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"a": hostUsage(0.05, 8, 28, 300), "b": hostUsage(0.05, 8, 28, 300)}, nil)
	e := f.e
	p1, p2 := f.project(t), f.project(t)
	for _, m := range []string{ids["a"], ids["b"]} {
		e.markWarm(m, p1)
		e.markWarm(m, p2)
	}
	e.sampleMachines(context.Background())
	e.reserve("t1", ids["a"])
	warm := func(m string, p *store.Project) bool { return e.st.Setting("warm:"+m+":"+p.ID) != "" }

	e.coldExcept(ids["b"], map[string]bool{p2.ID: true}) // a gc drops p1 there
	if warm(ids["b"], p1) || !warm(ids["b"], p2) || !warm(ids["a"], p1) {
		t.Fatal("a gc's cold marks are wrong")
	}
	e.forgetProject(p2.ID)
	if warm(ids["a"], p2) || warm(ids["b"], p2) || !warm(ids["a"], p1) {
		t.Fatal("a deleted project's marks stayed")
	}
	e.forgetMachine(ids["a"])
	if warm(ids["a"], p1) {
		t.Fatal("a removed machine's marks stayed")
	}
	e.place.mu.Lock()
	_, sampled := e.place.samples[ids["a"]]
	_, reserved := e.place.reserved["t1"]
	_, other := e.place.samples[ids["b"]]
	e.place.mu.Unlock()
	if sampled || reserved || !other {
		t.Fatalf("after removal: sampled %v reserved %v, other machine sampled %v", sampled, reserved, other)
	}
}

func TestCollectHostLoadIsLight(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	u, err := CollectHostLoad(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if u.Docker != nil || u.CPU.Cores == 0 || u.Memory.Total == 0 || len(u.Disks) == 0 {
		t.Fatalf("reading %+v", u)
	}
	if _, ok := placementDisk(u.Disks); !ok {
		t.Fatal("no disk for placement")
	}
}
