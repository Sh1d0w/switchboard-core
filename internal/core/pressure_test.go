package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestParseStall(t *testing.T) {
	s := parseStall("some avg10=12.50 avg60=3.00 avg300=1.00 total=99\nfull avg10=4.25 avg60=0.00 avg300=0.00 total=9\n")
	if s == nil || *s != (Stall{Some: 12.5, Full: 4.25}) {
		t.Fatalf("%+v", s)
	}
	for _, in := range []string{"", "nonsense\n", "some avg10=x\n"} {
		if s := parseStall(in); s != nil {
			t.Errorf("%q: %+v", in, s)
		}
	}
}

func TestPressureLevels(t *testing.T) {
	for _, c := range []struct {
		name   string
		busy   float64
		avail  float64
		set    func(p *Pressure, u *HostUsage)
		level  string
		reason string
	}{
		{"idle", 0.1, 28, nil, "ok", ""},
		{"no figures from an older machine", 0.1, 28, func(_ *Pressure, u *HostUsage) { u.Pressure = nil }, "ok", ""},
		{"CPU", 0.9, 28, nil, "busy", "CPU 90% busy"},
		{"load", 0.5, 28, func(_ *Pressure, u *HostUsage) { u.CPU.Load[0] = 12.4 }, "busy", "load 12.4 on 8 cores"},
		{"little memory", 0.1, 6, nil, "busy", "6.0 of 32.0 GB memory available"},
		{"no memory", 0.1, 2, nil, "high", "2.0 of 32.0 GB memory available"},
		{"memory waits", 0.1, 28, func(p *Pressure, _ *HostUsage) { p.Memory = &Stall{Some: 6} }, "busy", "work waits for memory 6% of the time"},
		{"memory waits long", 0.1, 28, func(p *Pressure, _ *HostUsage) { p.Memory = &Stall{Some: 14, Full: 10} }, "high", "work waits for memory 14% of the time"},
		{"disk", 0.1, 28, func(p *Pressure, _ *HostUsage) { p.IO = &Stall{Some: 31, Full: 9} }, "busy", "work waits for the disk 31% of the time"},
		{"disk stops everything", 0.1, 28, func(p *Pressure, _ *HostUsage) { p.IO = &Stall{Some: 70, Full: 45} }, "high", "everything waits for the disk 45% of the time"},
		{"chats near their ceiling", 0.1, 28, func(p *Pressure, _ *HostUsage) { p.Chats = &ChatMemory{Memory: 26 << 30, MemoryMax: 28 << 30} }, "high", "chats' memory at 26.0 of 28.0 GB"},
		{"chats without a ceiling", 0.1, 28, func(p *Pressure, _ *HostUsage) { p.Chats = &ChatMemory{Memory: 26 << 30} }, "ok", ""},
		// (some work nearly always waits for a CPU on a machine in use)
		{"CPU waits", 0.5, 28, func(p *Pressure, _ *HostUsage) { p.CPU = &Stall{Some: 80} }, "ok", ""},
	} {
		u := hostUsage(c.busy, 8, c.avail, 300)
		u.Pressure = &Pressure{Level: "made up", Reason: "by the machine"}
		if c.set != nil {
			c.set(u.Pressure, u)
		}
		if p := pressureOf(u, c.busy); p.Level != c.level || p.Reason != c.reason {
			t.Errorf("%s: %s %q, want %s %q", c.name, p.Level, p.Reason, c.level, c.reason)
		}
	}
}

// The machines list has each online machine's pressure, a draining one's too, and the apps
// hear when a level changes, not at every sample.
func TestMachinesPressure(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"local": hostUsage(0.1, 8, 28, 300), "a": hostUsage(0.1, 8, 28, 300)}, nil)
	m, _ := f.e.st.Machine(ids["a"])
	m.State = "draining"
	if err := f.e.st.UpdateMachine(m); err != nil {
		t.Fatal(err)
	}
	sub := f.e.hub.Subscribe("")
	defer f.e.hub.Unsubscribe(sub)
	events := func() int {
		n := 0
		for {
			select {
			case ev := <-sub.C:
				if ev.Type == "machines" {
					n++
				}
			default:
				return n
			}
		}
	}
	round := func(u *HostUsage) map[string]*Pressure {
		f.mu.Lock()
		f.usage[ids["a"]] = u
		f.mu.Unlock()
		f.e.sampleMachines(context.Background())
		vs, err := f.e.Machines()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*Pressure{}
		for _, v := range vs {
			out[v.ID] = v.Pressure
		}
		return out
	}
	if vs, _ := f.e.Machines(); vs[0].Pressure != nil {
		t.Fatal("pressure before a sample")
	}
	events()
	ps := round(hostUsage(0.1, 8, 28, 300))
	if ps[store.LocalMachine] == nil || ps[ids["a"]] == nil || ps[ids["a"]].Level != pressureOK || events() == 0 {
		t.Fatalf("%+v", ps)
	}
	if round(hostUsage(0.1, 8, 27, 300)); events() != 0 {
		t.Error("the same level told the apps")
	}
	if ps := round(hostUsage(0.1, 8, 1, 300)); ps[ids["a"]].Level != pressureHigh || events() != 1 {
		t.Errorf("%+v", ps[ids["a"]])
	}
	// back after a while at the same level: the apps, which had none meanwhile, hear
	f.e.place.mu.Lock()
	f.e.place.samples[ids["a"]].at = time.Now().Add(-2 * sampleStale)
	f.e.place.mu.Unlock()
	if round(hostUsage(0.1, 8, 1, 300)); events() != 1 {
		t.Error("a level back after a gap told nobody")
	}
	c := f.e.conn(ids["a"])
	c.mu.Lock()
	c.lastPoll = c.lastPoll.AddDate(-1, 0, 0) // offline
	c.mu.Unlock()
	if p := f.e.machinePressure(ids["a"]); p != nil {
		t.Errorf("an offline machine's: %+v", p)
	}
}

// What another machine sent is bounded.
func TestPressureTidy(t *testing.T) {
	var u HostUsage
	if err := json.Unmarshal([]byte(`{"memory":{"total":1000,"available":900},"pressure":{"level":"x","memory":{"some":900,"full":-3},"chats":{"memory":5000,"memory_max":9000}}}`), &u); err != nil {
		t.Fatal(err)
	}
	u.tidy()
	if *u.Pressure.Memory != (Stall{Some: 100}) {
		t.Fatalf("%+v", u.Pressure.Memory)
	}
	if *u.Pressure.Chats != (ChatMemory{Memory: 1000, MemoryMax: 1000}) {
		t.Fatalf("%+v", u.Pressure.Chats)
	}
	if p := pressureOf(&u, 0); p.Level != pressureHigh {
		t.Fatalf("%+v", p)
	}
}

func TestPressureText(t *testing.T) {
	p := &Pressure{Level: "high", Reason: "2.0 of 32.0 GB memory available", CPUPercent: 71.4, Load: 9.2, Cores: 8, MemoryAvailable: 2 << 30, MemoryTotal: 32 << 30,
		Memory: &Stall{Some: 6.1}, Chats: &ChatMemory{Memory: 21 << 30, MemoryMax: 28 << 30}}
	got := pressureText(p, 3)
	for _, want := range []string{"Pressure: high (2.0 of 32.0 GB memory available)", "CPU: 71% busy, load 9.2 on 8 cores", "21.0 GB of at most 28.0 GB",
		"last 10 s: memory 6%", "3 chats, yours included", "Don't start another heavy build"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if got := pressureText(&Pressure{Level: "ok", Cores: 1}, 1); strings.Contains(got, "heavy") || strings.Contains(got, "waited") || !strings.Contains(got, "1 core\n") {
		t.Error(got)
	}
}

func TestSliceFor(t *testing.T) {
	for in, want := range map[[2]string]string{{"systemd", "2"}: "switchboard.slice", {"systemd", "1"}: "", {"cgroupfs", "2"}: "", {"", ""}: ""} {
		if got := sliceFor(in[0], in[1]); got != want {
			t.Errorf("%v: %q", in, got)
		}
	}
}

// Every chat's container has its swap and OOM score set, and joins the slice where there is one.
func TestContainerLimits(t *testing.T) {
	has := func(args []string, flag, v string) bool {
		i := slices.Index(args, flag)
		return i >= 0 && args[i+1] == v
	}
	args := containerArgs(&ChatSpec{ThreadID: "t1"}, ChatPaths{Slice: "switchboard.slice"}, "host", "img", 1, 1)
	for _, w := range [][2]string{{"--memory", "8g"}, {"--memory-swap", "10g"}, {"--oom-score-adj", "500"}, {"--cgroup-parent", "switchboard.slice"}} {
		if !has(args, w[0], w[1]) {
			t.Errorf("no %v in %q", w, args)
		}
	}
	if args := containerArgs(&ChatSpec{ThreadID: "t1"}, ChatPaths{}, "host", "img", 1, 1); slices.Contains(args, "--cgroup-parent") {
		t.Errorf("a parent without a slice: %q", args)
	}
}

// A chat with a shell can ask, a consult too; a lean coordinator and the advisor's guest can't.
func TestMachineStatusTool(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	has := func(th *store.Thread) bool {
		return slices.ContainsFunc(e.toolsFor(th), func(d ToolDef) bool { return d.Name == "machine_status" })
	}
	lead, _ := e.st.Thread(a.lead.ID)
	h, _ := e.st.Thread(a.helper.ID)
	consult := &store.Thread{ProjectID: h.ProjectID, ParentID: h.ID, Kind: "sub", Role: "consult", Consult: consultWorking}
	if err := e.st.CreateThread(consult); err != nil {
		t.Fatal(err)
	}
	guest := &store.Thread{ProjectID: h.ProjectID, ParentID: h.ID, Kind: "sub", Role: "consult", Consult: consultWorking}
	if err := e.st.CreateThread(guest); err != nil {
		t.Fatal(err)
	}
	e.updateConsult(guest.ID, func(r *consultRecord) { r.Initiator = advisorInitiator })
	if has(lead) || !has(h) || !has(consult) || has(guest) {
		t.Errorf("coordinator %v, agent %v, consult %v, advisor's guest %v", has(lead), has(h), has(consult), has(guest))
	}

	var u *HostUsage
	reads := 0
	e.place.usage = func(context.Context, string) (*HostUsage, error) {
		if reads++; u == nil {
			return nil, errors.New("not now")
		}
		return u, nil
	}
	status := func() (string, error) {
		return e.callTool(context.Background(), nil, h, "machine_status", json.RawMessage(`{}`))
	}
	h.MachineID = store.LocalMachine
	if out, err := status(); err == nil {
		t.Fatalf("no reading and no sample: %q", out)
	}
	u = hostUsage(0.2, 8, 2, 300)
	u.Taken = time.Now().Add(time.Hour).UnixMilli() // (fresh however slow the test runs)
	const high = "Pressure: high (2.0 of 32.0 GB memory available)\n"
	if out, err := status(); err != nil || !strings.HasPrefix(out, high) {
		t.Fatalf("%q %v", out, err)
	}
	// a sample just taken answers, and an old one when the machine doesn't
	e.recordSample(store.LocalMachine, u, time.Now())
	u, reads = nil, 0
	if out, err := status(); err != nil || !strings.HasPrefix(out, high) || reads != 0 {
		t.Fatalf("%q %v, %d readings", out, err, reads)
	}
	e.place.mu.Lock()
	e.place.samples[store.LocalMachine].pressure.Taken = 1
	e.place.mu.Unlock()
	if out, err := status(); err != nil || !strings.HasPrefix(out, high) || reads != 1 {
		t.Fatalf("%q %v, %d readings", out, err, reads)
	}
}

// Starts while Docker is down ask it once, not one after the other.
func TestChatSliceDockerDown(t *testing.T) {
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	script := func(end string) {
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho x >> "+log+"\n"+end+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	calls := func() int { b, _ := os.ReadFile(log); return strings.Count(string(b), "x") }
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	marks := dockerChangeMarks
	dockerChangeMarks = nil
	c := &chatSliceCache
	set := func(slice string, at, failed time.Time) {
		c.Lock()
		c.slice, c.at, c.failed = slice, at, failed
		c.Unlock()
	}
	set("", time.Time{}, time.Time{})
	t.Cleanup(func() { set("", time.Time{}, time.Time{}); dockerChangeMarks = marks })

	script("exit 1")
	if s := ChatSlice(context.Background()); s != "" || c.failed.IsZero() {
		t.Fatalf("%q, failed %v", s, c.failed)
	}
	set("", time.Time{}, time.Now().Add(time.Hour)) // (just now, however slow the test runs)
	if s, n := ChatSlice(context.Background()), calls(); s != "" || n != 1 {
		t.Errorf("%q, asked a Docker that is down %d times", s, n)
	}
	set("", time.Time{}, time.Now().Add(-time.Minute))
	script(`printf 'systemd\t2\n'`)
	if s := ChatSlice(context.Background()); s != "switchboard.slice" {
		t.Errorf("Docker is back: %q", s)
	}
}
