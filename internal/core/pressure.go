package core

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// How hard a machine is pressed, measured (never a count of its chats): for its agents
// (machine_status) and the apps' Machines page. It changes no placement and holds nothing back.

// Pressure is a machine's: the machine sends the measured numbers (Stalls, Chats), the server
// adds the rest, so the levels are one server's whatever its machines run.
type Pressure struct {
	Level           string  `json:"level"`  // ok | busy | high
	Reason          string  `json:"reason"` // what makes it so, to show as is ("" when ok)
	Taken           int64   `json:"taken"`  // unix ms
	CPUPercent      float64 `json:"cpu_percent"`
	Load            float64 `json:"load"` // 1 minute
	Cores           int     `json:"cores"`
	MemoryAvailable uint64  `json:"memory_available"`
	MemoryTotal     uint64  `json:"memory_total"`
	// CPU, Memory and IO: how much of the last 10 seconds work stood still for want of it
	// (the kernel's pressure figures; absent where it has none, and from an older machine)
	CPU    *Stall `json:"cpu,omitempty"`
	Memory *Stall `json:"memory,omitempty"`
	IO     *Stall `json:"io,omitempty"`
	// Chats is the memory all chats' work takes there, of the most it may (hostlimit)
	Chats *ChatMemory `json:"chats,omitempty"`
}

// Stall is in percent of the time: Some, at least one task waited; Full, all of them did.
type Stall struct {
	Some float64 `json:"some"`
	Full float64 `json:"full"`
}

type ChatMemory struct {
	Memory    uint64 `json:"memory"`
	MemoryMax uint64 `json:"memory_max"` // 0: no ceiling
}

const (
	pressureOK   = "ok"
	pressureBusy = "busy"
	pressureHigh = "high"

	// high: work is standing still, or about to be ended for want of memory
	highMemFull, highMemSome, highMemFree = 10, 20, 0.08
	highChatMem, highIOFull               = 0.92, 40
	// busy: another heavy run would slow everyone here
	busyMemSome, busyMemFree, busyChatMem = 5, 0.20, 0.75
	busyCPU, busyLoad, busyIOSome         = 85, 1.5, 30
)

// readPressure is this computer's measured part.
func readPressure() *Pressure {
	stall := func(what string) *Stall {
		b, err := os.ReadFile("/proc/pressure/" + what)
		if err != nil {
			return nil
		}
		return parseStall(string(b))
	}
	p := &Pressure{CPU: stall("cpu"), Memory: stall("memory"), IO: stall("io")}
	if u, ok := hostlimit.Here().Read(); ok {
		p.Chats = &ChatMemory{Memory: u.Memory, MemoryMax: u.Max}
	}
	return p
}

// parseStall reads a /proc/pressure file's 10 second averages:
// "some avg10=1.23 avg60=… total=…" and "full avg10=…".
func parseStall(s string) *Stall {
	var out Stall
	found := false
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimPrefix(f[1], "avg10="), 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "some":
			out.Some, found = v, true
		case "full":
			out.Full = v
		}
	}
	if !found {
		return nil
	}
	return &out
}

// tidy bounds what a machine with total bytes of memory sent.
func (p *Pressure) tidy(total uint64) {
	pct := func(v float64) float64 {
		if !(v > 0) {
			return 0
		}
		return min(v, 100)
	}
	for _, s := range []*Stall{p.CPU, p.Memory, p.IO} {
		if s != nil {
			s.Some, s.Full = pct(s.Some), pct(s.Full)
		}
	}
	if c := p.Chats; c != nil && total > 0 {
		c.Memory, c.MemoryMax = min(c.Memory, total), min(c.MemoryMax, total)
	}
}

// pressureOf is the pressure a reading shows. busy: its CPU, 0 to 1, smoothed.
func pressureOf(u *HostUsage, busy float64) *Pressure {
	p := &Pressure{Level: pressureOK, Taken: u.Taken, CPUPercent: math.Round(busy*1000) / 10, Load: u.CPU.Load[0], Cores: max(1, u.CPU.Cores),
		MemoryAvailable: u.Memory.Available, MemoryTotal: u.Memory.Total}
	if m := u.Pressure; m != nil {
		p.CPU, p.Memory, p.IO, p.Chats = m.CPU, m.Memory, m.IO, m.Chats
	}
	var mem, disk Stall
	if p.Memory != nil {
		mem = *p.Memory
	}
	if p.IO != nil {
		disk = *p.IO
	}
	free := 1.0
	if p.MemoryTotal > 0 {
		free = float64(p.MemoryAvailable) / float64(p.MemoryTotal)
	}
	chats := 0.0
	if p.Chats != nil && p.Chats.MemoryMax > 0 {
		chats = float64(p.Chats.Memory) / float64(p.Chats.MemoryMax)
	}
	freeText := ofGB(p.MemoryAvailable, p.MemoryTotal) + " memory available"
	chatText := ""
	if p.Chats != nil {
		chatText = "chats' memory at " + ofGB(p.Chats.Memory, p.Chats.MemoryMax)
	}
	for _, r := range []struct {
		when          bool
		level, reason string
	}{
		{mem.Full >= highMemFull || mem.Some >= highMemSome, pressureHigh, fmt.Sprintf("work waits for memory %.0f%% of the time", mem.Some)},
		{free < highMemFree, pressureHigh, freeText},
		{chats >= highChatMem, pressureHigh, chatText},
		{disk.Full >= highIOFull, pressureHigh, fmt.Sprintf("everything waits for the disk %.0f%% of the time", disk.Full)},
		{mem.Some >= busyMemSome, pressureBusy, fmt.Sprintf("work waits for memory %.0f%% of the time", mem.Some)},
		{free < busyMemFree, pressureBusy, freeText},
		{chats >= busyChatMem, pressureBusy, chatText},
		{p.CPUPercent >= busyCPU, pressureBusy, fmt.Sprintf("CPU %.0f%% busy", p.CPUPercent)},
		{p.Load/float64(p.Cores) >= busyLoad, pressureBusy, fmt.Sprintf("load %.1f on %s", p.Load, countWord(p.Cores, "core", "cores"))},
		{disk.Some >= busyIOSome, pressureBusy, fmt.Sprintf("work waits for the disk %.0f%% of the time", disk.Some)},
	} {
		if r.when {
			p.Level, p.Reason = r.level, r.reason
			break
		}
	}
	return p
}

// ofGB: "5.1 of 32.0 GB".
func ofGB(n, total uint64) string { return strings.TrimSuffix(opGB(n), " GB") + " of " + opGB(total) }

func countWord(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// livePressure is a reading's pressure, its CPU smoothed with the machine's last sample.
func (e *Engine) livePressure(id string, u *HostUsage) *Pressure {
	busy := clamp01(u.CPU.Percent / 100)
	e.place.mu.Lock()
	defer e.place.mu.Unlock()
	if s := e.place.samples[id]; s != nil && time.Since(s.at) < sampleStale && s.taken != u.Taken {
		busy = (s.busy + busy) / 2
	}
	return pressureOf(u, busy)
}

// machinePressure is an online machine's from its last sample, nil without a recent one.
func (e *Engine) machinePressure(id string) *Pressure {
	if !e.machineOnline(id) {
		return nil
	}
	e.place.mu.Lock()
	defer e.place.mu.Unlock()
	if s := e.place.samples[id]; s != nil && time.Since(s.at) < sampleStale {
		return s.pressure
	}
	return nil
}

var machineStatusTool = ToolDef{"machine_status", "How busy the machine you run on is right now: a measured level (ok, busy, high) with its reason, its CPU and memory, and how long work there stood still for want of them. Other chats share that machine: look before a heavy build, a full test run or a big stack.", obj(map[string]any{})}

// statusFresh: a sample this recent answers machine_status.
const statusFresh = 10 * time.Second

// machineStatus answers machine_status: a reading of the chat's machine, or its last sample
// when that is recent or the machine doesn't answer.
func (e *Engine) machineStatus(ctx context.Context, rt *threadRT, t *store.Thread) (string, error) {
	id := t.MachineID
	if rt != nil && rt.machine != "" {
		id = rt.machine
	}
	p := e.machinePressure(id)
	if p == nil || time.Since(time.UnixMilli(p.Taken)) > statusFresh {
		// (the light reading: no Docker counts on a machine that may be pressed already)
		if u, err := e.readMachineUsage(ctx, id); err == nil && u != nil {
			p = e.livePressure(id, u)
		} else if p == nil {
			return "", fmt.Errorf("this machine's load can't be read now: %v", err)
		}
	}
	chats, leads := e.machineLoad(id)
	return pressureText(p, chats+leads), nil
}

// line is its level with the reason: "busy (CPU 91% busy)".
func (p *Pressure) line() string {
	if p.Reason == "" {
		return p.Level
	}
	return p.Level + " (" + p.Reason + ")"
}

func pressureText(p *Pressure, chats int) string {
	var b strings.Builder
	b.WriteString("Pressure: " + p.line())
	fmt.Fprintf(&b, "\nCPU: %.0f%% busy, load %.1f on %s", p.CPUPercent, p.Load, countWord(p.Cores, "core", "cores"))
	fmt.Fprintf(&b, "\nMemory: %s of %s available", opGB(p.MemoryAvailable), opGB(p.MemoryTotal))
	if c := p.Chats; c != nil && c.MemoryMax > 0 {
		fmt.Fprintf(&b, "\nAll chats' memory: %s of at most %s (past that, the kernel ends the biggest process among them)", opGB(c.Memory), opGB(c.MemoryMax))
	}
	var waits []string
	for _, s := range []struct {
		name string
		s    *Stall
	}{{"CPU", p.CPU}, {"memory", p.Memory}, {"disk", p.IO}} {
		if s.s != nil {
			waits = append(waits, fmt.Sprintf("%s %.0f%%", s.name, s.s.Some))
		}
	}
	if len(waits) > 0 {
		fmt.Fprintf(&b, "\nTime some work waited, last 10 s: %s", strings.Join(waits, ", "))
	}
	fmt.Fprintf(&b, "\nRunning here: %s, yours included", countWord(chats, "chat", "chats"))
	switch p.Level {
	case pressureHigh:
		b.WriteString("\nDon't start another heavy build or full test run right now: do lighter work, or run a part of it, and look again in a few minutes. It's advice, not a lock: don't hold your task up for it for long.")
	case pressureBusy:
		b.WriteString("\nA heavy run will be slow and slow others: prefer the part you need (one package, fewer workers).")
	}
	return b.String()
}
