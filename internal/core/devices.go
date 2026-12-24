package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Android devices for agents (docs/site/concepts/android-devices.md): a chat's Android
// emulator, a resource of kind "android" beside Docker's (resources.go). This server's own
// chats' devices run under e.devs (internal/chatdev); a machine's under its agent, which
// reports them like its VMs. The agent drives its device with three tools and plain adb.

const KindAndroid = "android"

// DeviceDetail is the android kind's detail.
type DeviceDetail struct {
	API     int    `json:"api"`
	Name    string `json:"name,omitempty"` // "Android 15"
	Profile string `json:"profile"`        // phone | phone_hd | tablet
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Density int    `json:"density"`
	Serial  string `json:"serial"`
	BootMs  int64  `json:"boot_ms,omitempty"`
	Viewers int    `json:"viewers"` // watching its screen now
}

// AndroidCapability: Tier device (devices run here) or none (Reason; Fix "kvm", "packages":
// Packages names them). Limit: devices at once (0: no limit).
type AndroidCapability struct {
	Tier     string   `json:"tier"`
	Reason   string   `json:"reason,omitempty"`
	Fix      string   `json:"fix,omitempty"`
	Packages []string `json:"packages,omitempty"`
	Limit    int      `json:"limit"`
	// Docs: the how-to's "What a machine needs", where the tier is none (the server's own link:
	// a machine's isn't taken)
	Docs string `json:"docs,omitempty"`
}

// androidDocs links a capability that can't run devices to what a machine needs.
func androidDocs(a *AndroidCapability) *AndroidCapability {
	a.Docs = ""
	if a.Tier == chatdev.TierNone {
		a.Docs = chatdev.DocsURL + "#what-a-machine-needs"
	}
	return a
}

// androidOn: the project lets its agents start an Android device.
func androidOn(p *store.Project) bool { return p != nil && p.Android == "on" }

// androidFor: the chat gets the device tools (a working chat with a shell, in a project with
// devices on, whose container started with them; a consult by its host's: consultshare.go).
func (e *Engine) androidFor(t *store.Thread) bool {
	host := e.resourceChat(t)
	if host == nil {
		return false
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil || !androidOn(p) {
		return false
	}
	if v, ok := e.androidChats.Load(host.ID); ok && !v.(bool) {
		return false
	}
	return true
}

// ---------- this server's own devices ----------

func (e *Engine) startDevices() {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("android devices: %v", err)
		return
	}
	cfg := chatdev.Config{
		Dir: filepath.Join(e.cfg.DataDir, "android"), Program: exe, Machine: e.localMachineName(),
		Hide:   []string{e.cfg.DataDir, e.cfg.RunDir}, // (as the compose tier's engines: every chat's workspace, sockets and secrets are the same user's)
		Egress: func(t string) http.Handler { return e.deviceEgress(t) },
		Changed: func(s chatdev.Status) {
			e.resourceChanged(store.LocalMachine, DeviceResource(store.LocalMachine, e.localMachineName(), s, e.viewers(s.Thread)))
		},
		Gone:     func(t string) { e.resourceGone(store.LocalMachine, ResourceID(t, KindAndroid)) },
		Shared:   func() { e.sharedChanged(store.LocalMachine) },
		Note:     e.deviceNote,
		Rotation: func(ctx context.Context, t string) (int, error) { return DeviceRotation(ctx, e.hostLabel(), t) },
	}
	if os.Geteuid() == 0 {
		cfg.User, cfg.Group = ChatUserName, ChatUserName
	}
	if e.devs, err = chatdev.New(cfg); err != nil {
		log.Printf("android devices: %v", err)
	}
}

// rotationAdb is the chat's adb (its container's path; tests: a stand-in).
var rotationAdb = "/sb/android/bin/adb"

// rotationCmd is what runs in the chat's container for its device's display rotation: its
// adb, for one line of `dumpsys window displays` (the device's shell filters it), which
// chatdev.ParseRotation reads. It ends itself after chatdev.RotationBound (killed): a killed `docker exec`
// leaves its process running in the container (measured), and a hung or forged adb mustn't
// pile up there. Plain sh, sleep and kill: any chat image has them.
func rotationCmd() []string {
	// (the killer's output goes nowhere and it takes its sleep with it: docker exec waits for
	// every holder of its output, and a sleep left holding it kept each question 2 s long,
	// measured, holding the chat's own adb back meanwhile)
	return []string{"sh", "-c", `"$@" & p=$!; ( trap 'kill $w 2>/dev/null; exit' TERM; sleep ` + strconv.Itoa(int(chatdev.RotationBound/time.Second)) +
		` & w=$!; wait $w; kill -9 $p ) >/dev/null 2>&1 & k=$!; wait $p; r=$?; kill $k 2>/dev/null; exit $r`, "sh",
		rotationAdb, "-e", "shell", "dumpsys window displays | grep -m1 mCurrentRotation"}
}

// DeviceRotation asks a chat's own adb server, in its container on this host (docker exec as
// the container's user, with its environment), for its Android device's display rotation
// (0..3): the live screen's frames are turned upright by it. The chat's adb already holds the
// device's one adb connection, so the question goes the way the agent's own adb does. What
// comes back is the chat's to forge: only 4 KB of it is read, and only a rotation counts.
func DeviceRotation(ctx context.Context, host, thread string) (int, error) {
	if !validThreadID(thread) {
		return 0, errors.New("not a chat")
	}
	id, err := docker(ctx, "ps", "-q", "--filter", "label=switchboard.thread="+thread, "--filter", "label=switchboard.host="+host)
	if id, _, _ = strings.Cut(id, "\n"); err != nil || id == "" {
		return 0, fmt.Errorf("the chat's container isn't running: %v", err)
	}
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", id}, rotationCmd()...)...)
	cmd.WaitDelay = time.Second
	out := &capBuf{max: 4 << 10}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		return 0, err
	}
	r, ok := chatdev.ParseRotation(out.String())
	if !ok {
		return 0, errors.New("no rotation in adb's answer")
	}
	return r, nil
}

// capBuf keeps the first max bytes written to it and takes (drops) the rest.
type capBuf struct {
	strings.Builder
	max int
}

func (b *capBuf) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		b.Builder.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// deviceEgress is a device's way out on this server: its chat's network policy as it is at
// each request — its project's with the grants the user gave the chat (read from the store:
// right after a restart too) — refusals reported as the device's (the platform's own
// background hosts not at all).
func (e *Engine) deviceEgress(threadID string) http.Handler {
	return NewEgressProxy(func() (NetPolicy, error) {
		t, err := e.st.Thread(threadID)
		if err != nil {
			return NetPolicy{}, err
		}
		p, err := e.st.Project(t.ProjectID)
		if err != nil {
			return NetPolicy{}, err
		}
		return e.policyFor(t, p), nil
	}, func(host, reason string) {
		if !chatdev.Quiet(host) {
			e.egressBlockedVia(threadID, host, reason, "device")
		}
	})
}

// egressBlockedVia tells a chat its network policy refused a host its device asked for. A
// device's allowlist refusal is a block record like the chat's own: askable (netask.go).
func (e *Engine) egressBlockedVia(threadID, host, reason, via string) {
	if strings.Contains(reason, netAllowlistWord) {
		e.recordNetBlock(threadID, host)
	}
	if t, err := e.st.Thread(threadID); err == nil {
		e.Emit(t.ProjectID, t.ID, "egress_blocked", map[string]string{"host": host, "reason": reason, "via": via}, false)
	}
}

// deviceNote is a system line about a chat's device in its transcript (stored).
func (e *Engine) deviceNote(thread, text string) {
	t, err := e.st.Thread(thread)
	if err != nil {
		return
	}
	e.Emit(t.ProjectID, t.ID, "resource_note", map[string]string{"kind": KindAndroid, "text": clip(text, 500)}, false)
	if why, ok := strings.CutPrefix(text, chatdev.FailedNote); ok { // (it failed by itself: the agent hears it with its next tool result)
		e.tellAgent(t.ID, "[Switchboard] Your Android device failed: "+clip(why, 300)+". Its apps and data are kept: start it again (switchboard_device_start) if you still need it.")
	}
}

// RunDevices runs this server's devices, and every 10 minutes the sweep of those of chats
// that are gone, the tidy (every machine's versions unused for 14 days) and the auth
// housekeeping (spent confirmations and tokens, the audit's retention, machine rotations'
// expired sealed tokens). It returns when ctx ends.
func (e *Engine) RunDevices(ctx context.Context) {
	go e.runQuietIdle(ctx) // (every machine's devices: devicequiet.go)
	if e.devs != nil {
		go e.devs.Run(ctx)
		e.androidCapabilityChanged(store.LocalMachine, e.localAndroidCapability(true))
	}
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if e.devs != nil {
			e.androidCapabilityChanged(store.LocalMachine, e.localAndroidCapability(true))
			freed := e.devs.Sweep(ctx, e.keepChatResources)
			if len(freed) > 0 {
				log.Printf("android devices: freed the disks of %d chats that are gone", len(freed))
			}
		}
		e.tidyAndroidVersionsAll()
		e.authHousekeeping()
	}
}

// authHousekeeping is the auth tables' periodic sweep (RunDevices, every 10 minutes). They
// grow with every claim attempt and confirmation: without it a burst of refused claims pushes
// the real events out of the audit's view. And a machine rotation's sealed token whose window
// passed unused is blanked, so a working token sits in the database (and its backups) for the
// window and one sweep at most, not until that machine's next rotation.
func (e *Engine) authHousekeeping() {
	e.st.PruneAuthConfirmations()
	e.st.PruneAuthAudit()
	e.st.BlankExpiredMachineTokens()
}

// androidUnusedFor: a version that isn't kept ready (Settings) is removed from a machine
// this long after a device of it last started there, once no chat's disk builds on it.
const androidUnusedFor = 14 * 24 * time.Hour

func (e *Engine) tidyAndroidVersionsAll() {
	e.tidyAndroidVersions(store.LocalMachine)
	ms, _ := e.st.Machines()
	for _, m := range ms {
		e.tidyAndroidVersions(m.ID)
	}
}

// androidAPIsWithChats: the versions of the projects with devices on that have a chat (not
// archived, not done) on this machine: those stay whatever their last use.
func (e *Engine) androidAPIsWithChats(machineID string) map[int]bool {
	out := map[int]bool{}
	ps, _ := e.st.Projects()
	for i := range ps {
		p := &ps[i]
		if !androidOn(p) {
			continue
		}
		api, _ := projectAndroid(p)
		if out[api] {
			continue
		}
		ts, _ := e.st.Threads(p.ID)
		for j := range ts {
			// (a chat not placed yet counts for this server's own machine)
			if t := &ts[j]; !t.Archived && t.Status != "done" && (t.MachineID == machineID || t.MachineID == "" && machineID == store.LocalMachine) {
				out[api] = true
				break
			}
		}
	}
	return out
}

// tidyAndroidVersions removes from a machine the Android versions nobody keeps ready, no
// project with devices on has a chat for here, no device runs or keeps a disk on, and none
// started from for androidUnusedFor (the regular
// tidy, and at once when the machine is low on disk). Never a kept one, never under a disk.
func (e *Engine) tidyAndroidVersions(machineID string) []string {
	if machineID != store.LocalMachine && !e.machineOnline(machineID) {
		return nil
	}
	inUse := e.androidAPIsWithChats(machineID)
	var removed []string
	for _, s := range e.sharedOf(machineID) {
		if s.Kind != "android-system" || s.MachineID != machineID || s.Kept || s.Stale || s.State != "ready" || inUse[s.API] ||
			s.UsedBy > 0 || s.Disks > 0 || s.LastUsedAt == 0 || time.Since(time.UnixMilli(s.LastUsedAt)) < androidUnusedFor {
			continue
		}
		if err := e.removeAndroidShared(machineID, s.ID); err != nil {
			log.Printf("android: tidying %s on %s: %v", s.ID, machineID, err)
			continue
		}
		log.Printf("android: removed %s from %s: not kept ready, unused for 14 days", s.ID, machineID)
		removed = append(removed, s.ID)
	}
	return removed
}

// keepChatResources: a chat whose resources' disks are kept (it lives, or its workspace is
// kept, or it is archived and not finished: the archive's grace).
func (e *Engine) keepChatResources(t string) bool {
	th, err := e.st.Thread(t)
	if err != nil {
		return !errors.Is(err, store.ErrNotFound) // (a read error: kept, asked again next time)
	}
	return e.liveRuntime(t) != nil || (th.Disk != diskFreed && !th.Archived) || (th.Archived && !finished(th))
}

// androidKnown is what a machine said of Android devices (nil: a pool machine that hasn't
// said yet, which isn't counted out).
func (e *Engine) androidKnown(machineID string) *AndroidCapability {
	if machineID == store.LocalMachine {
		return e.localAndroidCapability(false)
	}
	e.res.mu.Lock()
	defer e.res.mu.Unlock()
	if mr := e.res.m[machineID]; mr != nil && mr.cap.Android != nil {
		a := *mr.cap.Android
		return &a
	}
	return nil
}

func (e *Engine) localAndroidCapability(recheck bool) *AndroidCapability {
	if e.devs == nil {
		return androidDocs(&AndroidCapability{Tier: chatdev.TierNone, Reason: "Android devices couldn't start on this server"})
	}
	c := e.devs.Capability()
	if recheck {
		c = e.devs.Recheck()
	}
	return androidDocs(&AndroidCapability{Tier: c.Tier, Reason: c.Reason, Fix: c.Fix, Packages: c.Packages, Limit: e.androidLimit(store.LocalMachine)})
}

// DeviceResource is a device's status as a resource (machines report them so).
func DeviceResource(machineID, machineName string, s chatdev.Status, viewers int) Resource {
	r := Resource{ID: ResourceID(s.Thread, KindAndroid), Kind: KindAndroid, ThreadID: s.Thread, ProjectID: s.Project,
		MachineID: machineID, Machine: machineName, State: s.State, Reason: s.Reason, By: s.By,
		StartedAt: ms(s.StartedAt), LastUsedAt: ms(s.LastUsed), StoppedAt: ms(s.StoppedAt), CPUs: s.CPUs,
		Disk: ResDisk{Own: s.DiskOwn, SharedID: "android-" + strconv.Itoa(s.API)},
		Device: &DeviceDetail{API: s.API, Profile: s.Profile, Width: s.Width, Height: s.Height, Density: s.Density,
			Serial: chatdev.Serial, BootMs: s.BootMs, Viewers: viewers}}
	if im, ok := chatdev.Pins().Image(s.API); ok {
		r.Device.Name = im.Name
	}
	if s.API == 0 {
		r.Disk.SharedID = ""
	}
	if s.Progress != nil {
		r.Progress = &ResProgress{Step: s.Progress.Step, Text: s.Progress.Text, Done: s.Progress.Done, Total: s.Progress.Total, Unit: s.Progress.Unit, Steps: s.Progress.Steps, Took: s.Progress.Took}
	}
	if s.State == ResRunning || s.State == ResStarting || s.State == ResStopping {
		r.Memory = &ResMemory{Used: s.MemUsed, Limit: s.MemLimit}
		r.Stops = &ResStops{Rule: "idle", AfterS: int(s.IdleAfter.Seconds()), At: ms(s.IdleAt),
			Text: fmt.Sprintf("after %d min without adb use, or with its chat", int(s.IdleAfter.Minutes()))}
	}
	if r.State == ResStopped || r.State == ResFailed {
		r.CPUs = 0
	}
	return r
}

// DeviceShared is a device manager's machine-wide items.
func DeviceShared(m *chatdev.Manager, machineID, machineName string) []SharedItem {
	var out []SharedItem
	for _, s := range m.Shared() {
		it := SharedItem{ID: s.ID, Kind: "android-system", MachineID: machineID, Machine: machineName, State: s.State,
			Reason: s.Reason, Disk: s.Disk, UsedBy: s.UsedBy, API: s.API, Profiles: s.Profiles, LastUsedAt: ms(s.LastUsed), Disks: s.Disks}
		if s.ID == "android-emulator" {
			it.Kind = "android-emulator"
		}
		if p := s.Progress; p != nil {
			it.Progress = &ResProgress{Step: p.Step, Text: p.Text, Done: p.Done, Total: p.Total, Unit: p.Unit, Steps: p.Steps, Took: p.Took}
		}
		out = append(out, it)
	}
	return out
}

// ---------- the limit (a machine setting) ----------

func androidLimitKey(machineID string) string { return "android_limit:" + machineID }

// androidLimit is how many devices a machine runs at once (0: no limit, the default).
func (e *Engine) androidLimit(machineID string) int {
	n, _ := strconv.Atoi(e.st.Setting(androidLimitKey(machineID)))
	return max(n, 0)
}

// SetAndroidLimit sets a machine's device limit (0: none).
func (e *Engine) SetAndroidLimit(machineID string, n int) error {
	if n < 0 || n > 64 {
		return errors.New("android devices at once: 0 (no limit) to 64")
	}
	if _, err := e.st.Machine(machineID); err != nil {
		return err
	}
	v := ""
	if n > 0 {
		v = strconv.Itoa(n)
	}
	return e.st.SetSetting(androidLimitKey(machineID), v)
}

// ---------- the agent's tools ----------

var deviceTools = []ToolDef{
	{"device_start", "Start your Android emulator (or answer at once when it runs) and wait until it has booted; then use plain adb from your shell: it shows as emulator-5554 in `adb devices` (no adb connect). " +
		"Load the skill \"android-device\" first (switchboard_skill android-device): it has the recipes. The device runs beside your container, on your machine, and reaches the network only as you do. " +
		"Its apps and data are kept when it stops (fresh: start from a clean device again). Stop it with switchboard_device_stop as soon as you're done testing, and before you report or hand over: it holds up to 8 GB of the machine's memory.",
		obj(map[string]any{
			"api":     map[string]any{"type": "integer", "description": "Optional: the Android API level (the project's by default; offered: " + apiList() + ")"},
			"profile": map[string]any{"type": "string", "enum": []string{"phone", "phone_hd", "tablet"}, "description": "Optional: the device's shape (the project's by default): phone 720x1600, phone_hd 1080x2400, tablet 1200x1920"},
			"fresh":   map[string]any{"type": "boolean", "description": "Optional: start from a clean device: your apps and data on it go"}})},
	{"device_status", "Your Android emulator's state (running, stopped, preparing…), what stops it, and what this machine has ready.", obj(map[string]any{})},
	{"device_stop", "Stop your Android emulator. Call it as soon as you're done testing on the device, and before you report, hand over or finish your work: don't leave it running for the idle rule (it holds up to 8 GB of the machine's memory). Its apps and data are kept for the next start (wipe: freed too).",
		obj(map[string]any{"wipe": map[string]any{"type": "boolean", "description": "Optional: also free its disk (its apps and data)"}})},
}

func apiList() string {
	var s []string
	for _, im := range chatdev.Pins().Images {
		s = append(s, fmt.Sprintf("%d (%s)", im.API, im.Name))
	}
	return strings.Join(s, ", ")
}

func init() { allTools = append(allTools, deviceTools...) }

// DeviceRequest is a device tool's call as a machine gets it (the "device" command).
type DeviceRequest struct {
	ThreadID  string `json:"thread_id"`
	ProjectID string `json:"project_id"`
	Action    string `json:"action"` // start | status | stop
	API       int    `json:"api,omitempty"`
	Profile   string `json:"profile,omitempty"`
	Fresh     bool   `json:"fresh,omitempty"`
	Wipe      bool   `json:"wipe,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	// QuietMin: the quiet rule's minutes, for the answer's words (devicequiet.go)
	QuietMin int `json:"quiet_min,omitempty"`
	// Holders names the chats a refusal at the limit names (their titles)
	Holders map[string]string `json:"holders,omitempty"`
}

// DeviceAnswer is what a device tool answers.
type DeviceAnswer struct {
	State    string         `json:"state"`
	Serial   string         `json:"serial,omitempty"`
	API      int            `json:"api,omitempty"`
	Profile  string         `json:"profile,omitempty"`
	Width    int            `json:"width,omitempty"`
	Height   int            `json:"height,omitempty"`
	Density  int            `json:"density,omitempty"`
	BootS    float64        `json:"boot_s,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	Stops    string         `json:"stops,omitempty"`
	Uptime   string         `json:"uptime,omitempty"`
	Ready    []ReadyVersion `json:"ready,omitempty"`
	Note     string         `json:"note,omitempty"`
	Error    string         `json:"error,omitempty"`
	Progress string         `json:"progress,omitempty"`
}

// ReadyVersion is a version and shape this machine has ready.
type ReadyVersion struct {
	API     int    `json:"api"`
	Profile string `json:"profile"`
	Ready   bool   `json:"ready"`
}

// deviceStartWait: a start answers within this (a first preparation takes longer: the agent
// is told to call again).
const deviceStartWait = 4 * time.Minute

// RunDeviceRequest runs a device tool's call on a device manager (this server's, or a
// machine's for its "device" command).
func RunDeviceRequest(ctx context.Context, m *chatdev.Manager, req DeviceRequest) DeviceAnswer {
	switch req.Action {
	case "start":
		sctx, cancel := context.WithTimeout(ctx, deviceStartWait)
		defer cancel()
		s, err := m.Start(sctx, req.ThreadID, req.ProjectID, chatdev.StartOpts{API: req.API, Profile: req.Profile, Fresh: req.Fresh, Limit: req.Limit,
			Holder: func(t string) string { return cmp.Or(req.Holders[t], t) }})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				a := DeviceAnswer{State: "preparing", Note: "Still preparing it (a first time on this machine downloads Android and boots a fresh device once: minutes). Call switchboard_device_start again: it waits for it."}
				for _, it := range m.Preparing() {
					if it.Progress != nil {
						a.Progress = progressText(it.Progress.Text, it.Progress.Done, it.Progress.Total, it.Progress.Unit)
					}
				}
				return a
			}
			return DeviceAnswer{State: "failed", Error: err.Error()}
		}
		return deviceAnswer(s, m, req.QuietMin)
	case "status":
		s, ok := m.Get(req.ThreadID)
		if !ok {
			s = chatdev.Status{State: "stopped"}
		}
		a := deviceAnswer(s, m, req.QuietMin)
		for _, im := range chatdev.Pins().Images {
			for _, p := range chatdev.Profiles {
				if r := m.Ready(im.API, p.ID); r || (p.ID == chatdev.DefaultProfile) {
					a.Ready = append(a.Ready, ReadyVersion{API: im.API, Profile: p.ID, Ready: r})
				}
			}
		}
		return a
	case "stop":
		if err := m.Stop(ctx, req.ThreadID, ByAgent); err != nil {
			return DeviceAnswer{State: "failed", Error: err.Error()}
		}
		a := DeviceAnswer{State: "stopped", Note: "Stopped; its apps and data are kept."}
		if req.Wipe {
			if err := m.Free(req.ThreadID); err != nil {
				return DeviceAnswer{State: "stopped", Error: err.Error()}
			}
			a.Note = "Stopped and wiped: the next start is a clean device."
		}
		return a
	}
	return DeviceAnswer{Error: "unknown action " + req.Action}
}

func progressText(text string, done, total int64, unit string) string {
	if unit == "bytes" && total > 0 {
		return fmt.Sprintf("%s: %s of %s", text, HumanBytes(done), HumanBytes(total))
	}
	return text
}

func deviceAnswer(s chatdev.Status, m *chatdev.Manager, quietMin int) DeviceAnswer {
	a := DeviceAnswer{State: s.State, Reason: s.Reason, API: s.API, Profile: s.Profile}
	if s.State == chatdev.Running {
		a.Serial, a.Width, a.Height, a.Density = chatdev.Serial, s.Width, s.Height, s.Density
		a.BootS = float64(s.BootMs/100) / 10
		a.Uptime = time.Since(s.StartedAt).Round(time.Second).String()
		a.Stops = fmt.Sprintf("after %d min without adb use, or with your chat", int(m.IdleAfter().Minutes()))
		if quietMin > 0 {
			a.Stops = fmt.Sprintf("after %d min without adb use during your turn (%d min while you aren't working), or with your chat", int(m.IdleAfter().Minutes()), quietMin)
		}
		a.Note = "Use adb from your shell (adb devices shows emulator-5554). Stop it with switchboard_device_stop as soon as you're done testing."
	}
	if s.State == chatdev.Failed {
		a.Note = "It failed by itself (reason). Start it again with switchboard_device_start: its apps and data are kept."
	}
	return a
}

// deviceTool runs the agent's device_start, device_status and device_stop.
func (e *Engine) deviceTool(ctx context.Context, rt *threadRT, t *store.Thread, name string, raw json.RawMessage) (string, error) {
	host := e.resourceChat(t)
	if host == nil || !e.androidFor(t) {
		return "", errors.New("Android devices are off for this project (the user turns them on in Project settings → Docker & devices)")
	}
	var args struct {
		API     int    `json:"api"`
		Profile string `json:"profile"`
		Fresh   bool   `json:"fresh"`
		Wipe    bool   `json:"wipe"`
	}
	_ = json.Unmarshal(raw, &args)
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return "", err
	}
	api, profile := p.AndroidAPI, p.AndroidProfile
	cur, err := e.resourceOf(host.ID, KindAndroid)
	have, live := err == nil, err == nil && resLive(cur)
	if have && cur.Device != nil && (live || isConsult(t)) { // (what isn't asked for is as the device that's there)
		api, profile = cmp.Or(cur.Device.API, api), cmp.Or(cur.Device.Profile, profile)
	}
	req := DeviceRequest{ThreadID: host.ID, ProjectID: t.ProjectID, Action: strings.TrimPrefix(name, "device_"), QuietMin: e.androidQuietMin(),
		API: cmp.Or(args.API, api), Profile: cmp.Or(args.Profile, profile), Fresh: args.Fresh, Wipe: args.Wipe}
	if isConsult(t) && have && (req.Action == "stop" && req.Wipe || req.Action == "start" && (req.Fresh ||
		!live && cur.Device != nil && cur.Device.API != 0 && (req.API != cur.Device.API || req.Profile != cur.Device.Profile))) { // (another version or shape starts afresh)
		return "", errSharedData
	}
	machine := store.LocalMachine
	if rt != nil && rt.machine != "" {
		machine = rt.machine
	}
	if req.Action == "start" {
		if !e.androidLicenseAccepted() {
			return "", errors.New("Android devices aren't set up on this server yet: the user sets them up (accepting the Android SDK licence) in Settings → Docker & devices. Tell the user")
		}
		if c := e.capabilityOf(machine).Android; c == nil || c.Tier != chatdev.TierDevice {
			reason := "this machine can't run them"
			if c != nil && c.Reason != "" {
				reason = c.Reason
			}
			return "", fmt.Errorf("Android devices can't run on %s: %s. Tell the user", cmp.Or(e.machineName(machine), "this machine"), reason)
		}
		req.Limit = e.androidLimit(machine)
		req.Holders = map[string]string{}
		for _, r := range e.resourcesOf(func(r Resource) bool {
			return r.MachineID == machine && r.Kind == KindAndroid && r.State != ResStopped && r.State != ResFailed
		}) {
			// (a title is its chat's words: the agent hears those of its own project's chats only)
			if th, err := e.st.Thread(r.ThreadID); err == nil && th.ProjectID == t.ProjectID {
				req.Holders[r.ThreadID] = cmp.Or(th.Title, th.ID)
			} else {
				req.Holders[r.ThreadID] = "a chat of another project"
			}
		}
	}
	var a DeviceAnswer
	if machine == store.LocalMachine {
		if e.devs == nil {
			return "", errors.New("Android devices couldn't start on this server")
		}
		a = RunDeviceRequest(ctx, e.devs, req)
	} else {
		// (the chat's own machine: a restart is waited for, an offline machine says so at once
		// rather than queueing the command until it expires)
		if !e.machineReady(ctx, machine) {
			return "", fmt.Errorf("%s is offline: %s. Try again when it's back", cmp.Or(e.machineName(machine), "the chat's machine"), strings.TrimPrefix(e.offlineWhy(machine), "the machine is offline: "))
		}
		cctx, cancel := context.WithTimeout(ctx, deviceStartWait+30*time.Second)
		defer cancel()
		b, err := e.commandData(cctx, machine, "device", req)
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(b, &a); err != nil {
			return "", fmt.Errorf("the machine's answer: %w", err)
		}
	}
	if a.Error != "" {
		if a.State == "failed" && req.Action == "start" {
			e.deviceRefused(machine, a.Error)
		}
		return "", errors.New(a.Error)
	}
	switch {
	case req.Action == "start" && isConsult(t) && live && a.State == chatdev.Running:
		a.Note = "Use adb from your shell (adb devices shows emulator-5554)." + sharedReuseNote
	case req.Action == "status" && isConsult(t) && a.State == chatdev.Running:
		a.Note = "Use adb from your shell (adb devices shows emulator-5554). It is shared with the chat you work for: stop it only if you started it."
	case req.Action == "stop" && live:
		e.sharedStopped(host, t, KindAndroid, req.Wipe, false)
	}
	out, _ := json.Marshal(a)
	return string(out), nil
}

// deviceRefused: a start refused at the machine's limit three times in an hour makes a
// notice (the user may raise the limit or stop one).
func (e *Engine) deviceRefused(machineID, why string) {
	if !strings.Contains(why, "as many Android devices as it may") {
		return
	}
	key := "devlimit:" + machineID
	now := time.Now()
	limitRefusedMu.Lock() // (two chats' tools at once)
	defer limitRefusedMu.Unlock()
	v, _ := e.prepFails.LoadOrStore(key, &[]time.Time{})
	ts := v.(*[]time.Time)
	kept := (*ts)[:0]
	for _, t := range *ts {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	*ts = append(kept, now)
	if len(*ts) >= 3 {
		*ts = (*ts)[:0]
		e.resourceNotice(machineID, KindAndroid, "limit", "Agents wait for an Android device on "+cmp.Or(e.machineName(machineID), machineID),
			why+". Raise the machine's limit (Settings → Machines) or stop a device.")
	}
}

// androidPreamble is the agent's line about its Android device ("" when it has none).
func (e *Engine) androidPreamble(p *store.Project, t *store.Thread) string {
	host := e.resourceChat(t)
	if !androidOn(p) || host == nil {
		return ""
	}
	if v, ok := e.androidChats.Load(host.ID); ok && !v.(bool) {
		return ""
	}
	if c := e.androidKnown(e.chatMachine(host)); c != nil && c.Tier != chatdev.TierDevice { // (device_start refuses with the same reason)
		return "- Android: no emulator on this machine (" + cmp.Or(oneLine(c.Reason, 200), "this machine can't run them") + "). " +
			"Don't install or download one; if a task needs an Android device, tell the user.\n"
	}
	return "- Android: an Android emulator is available to you: switchboard_device_start, then `adb` from your shell (see the android-device skill). " +
		"It reaches the network only as you do. Stop it (switchboard_device_stop) as soon as you're done testing on it: it holds up to 8 GB of the machine's memory.\n"
}

// AndroidSwitched follows a project's Android devices switch. Off: its chats' sockets go and
// their devices stop (disks kept until the chats are done; by the user, for
// chatdev.SwitchedOffReason: not "you stopped it", the user's own Stop), the tools go at the
// next turn.
// On: each chat gets them at its container's next start.
func (e *Engine) AndroidSwitched(p *store.Project) {
	if androidOn(p) {
		e.androidOffDone.Range(func(k, v any) bool { // (a later switch-off starts over)
			if v.(string) == p.ID {
				e.androidOffDone.Delete(k)
			}
			return true
		})
		e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID })
		return
	}
	e.androidSwitching.Store(p.ID, true)
	e.goBG(func() {
		defer e.androidSwitching.Delete(p.ID)
		ctx, cancel := context.WithTimeout(e.bgCtx, 2*time.Minute)
		defer cancel()
		e.mu.Lock()
		live := map[string]string{}
		for id, rt := range e.rts {
			live[id] = rt.machine
		}
		e.mu.Unlock()
		off := e.newSwitchedOff(p.ID, KindAndroid)
		for id, machine := range live {
			t, err := e.st.Thread(id)
			if err != nil || t.ProjectID != p.ID {
				continue
			}
			e.androidChats.Store(id, false)
			if machine == store.LocalMachine {
				if e.devs != nil {
					e.devs.DetachWhy(ctx, id, ByUser, chatdev.SwitchedOffReason)
					off.detached.Store(id, true)
				}
			} else if err := e.command(ctx, machine, "resource", map[string]string{"thread_id": id, "kind": KindAndroid, "action": "detach", "why": chatdev.WhySwitchedOff}); err != nil {
				log.Printf("chat %s: turning its Android device off: %v", id, err)
			} else {
				off.detached.Store(id, true)
			}
		}
		if _, err := e.stopAll(ctx, p.ID, "", KindAndroid, androidOffNote, chatdev.WhySwitchedOff, off.tell); err != nil {
			log.Printf("project %s: stopping its Android devices: %v", p.ID, err)
		}
		e.finishSwitchedOff(off, androidOffNote)
		for id := range off.had { // (told: a machine's report of it running later asks nothing)
			_, told := off.told.Load(id)
			_, detached := off.detached.Load(id)
			if told || detached {
				e.androidOffDone.Store(id, p.ID)
			}
		}
		e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID })
	})
}

// androidStillOff: a machine reports a running Android device for a chat whose project has
// Android devices off: the machine was away when the switch went off (the stop and detach
// sent then were lost). Its device is detached now as the switch-off does it (stopped, for
// switch_off) and its agent told once. A switch-off under way, or one that reached the chat,
// is left to itself; a machine that reports no Android device (an older one) is never asked.
func (e *Engine) androidStillOff(machineID string, r Resource) {
	if r.Kind != KindAndroid || r.State == ResStopped || r.State == ResFailed {
		return
	}
	t, err := e.st.Thread(r.ThreadID)
	if err != nil {
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil || androidOn(p) {
		return
	}
	if _, busy := e.androidSwitching.Load(p.ID); busy {
		return
	}
	if _, done := e.androidOffDone.LoadOrStore(r.ThreadID, p.ID); done {
		return
	}
	e.androidChats.Store(r.ThreadID, false)
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
		defer cancel()
		if err := e.command(ctx, machineID, "resource", map[string]string{"thread_id": r.ThreadID, "kind": KindAndroid, "action": "detach", "why": chatdev.WhySwitchedOff}); err != nil {
			e.androidOffDone.Delete(r.ThreadID) // (asked again with its next report)
			log.Printf("chat %s: its Android device, still running after the switch-off: %v", r.ThreadID, err)
			return
		}
		e.tellAgent(r.ThreadID, androidOffNote)
	})
}

// ---------- capability notices ----------

// androidCapabilityChanged records a machine's Android capability; a lost one the user can
// fix makes an inbox notice, a regained one takes it back.
func (e *Engine) androidCapabilityChanged(machineID string, c *AndroidCapability) {
	if c == nil {
		return
	}
	e.res.mu.Lock()
	mr := e.res.get(machineID)
	prev := mr.cap.Android
	mr.cap.Android = c
	e.res.mu.Unlock()
	if prev != nil && prev.Tier != c.Tier { // (the agents' Android line says it; a first word after a restart is no change)
		e.reloadMachineAgents(machineID, androidOn)
	}
	if c.Tier == chatdev.TierDevice {
		e.clearResourceNotices(machineID, KindAndroid, "capability")
		return
	}
	if c.Fix != "" && (prev == nil || prev.Reason != c.Reason) && e.anyAndroidProject(machineID) {
		e.resourceNotice(machineID, KindAndroid, "capability", "Android devices can't run on "+cmp.Or(e.machineName(machineID), machineID), c.Reason)
	}
}

// anyAndroidProject: a project with devices on may run chats on the machine (its notice
// matters only then).
func (e *Engine) anyAndroidProject(machineID string) bool {
	ps, _ := e.st.Projects()
	m, err := e.st.Machine(machineID)
	if err != nil {
		return false
	}
	for _, p := range ps {
		if androidOn(&p) && hasLabels(m.Labels, p.MachineLabels) {
			return true
		}
	}
	return false
}

// ---------- set up ahead: the Android versions kept ready ----------

const androidKeepKey = "resources_android_keep" // the API levels kept ready, "34,35"
const androidLicenseKey = "resources_android_license"

// androidKeep is the API levels Settings → Docker & devices keeps ready.
func (e *Engine) androidKeep() []int {
	var out []int
	for _, s := range strings.Split(e.st.Setting(androidKeepKey), ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			if _, ok := chatdev.Pins().Image(n); ok && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out
}

func (e *Engine) setAndroidKeep(apis []int) error {
	var s []string
	for _, a := range apis {
		if _, ok := chatdev.Pins().Image(a); !ok {
			return fmt.Errorf("API level %d isn't offered", a)
		}
		s = append(s, strconv.Itoa(a))
	}
	return e.st.SetSetting(androidKeepKey, strings.Join(s, ","))
}

// androidLicenseAccepted: someone accepted the Android SDK licence for this server: only Set
// up in Settings → Docker & devices does (POST /resources/setup with accept_license); turning a
// project's switch on doesn't (the project's section links to Settings until it's accepted).
func (e *Engine) androidLicenseAccepted() bool { return e.st.Setting(androidLicenseKey) != "" }

// AcceptAndroidLicense records the acceptance (when, for the record).
func (e *Engine) AcceptAndroidLicense() error {
	if e.androidLicenseAccepted() {
		return nil
	}
	return e.st.SetSetting(androidLicenseKey, time.Now().UTC().Format(time.RFC3339))
}

// AndroidLicense is the licence's words and link, shown where it is accepted.
var AndroidLicense = map[string]string{
	"text": "Setting up Android devices downloads Google's Android emulator and Google APIs system images to your machines. " +
		"Doing so accepts the Android Software Development Kit License Agreement for this server.",
	"url": "https://developer.android.com/studio/terms",
}

// prepareAndroidOn starts preparing an API level (and shape) on one machine.
func (e *Engine) prepareAndroidOn(machineID string, api int, profile string) error {
	if machineID == store.LocalMachine {
		if e.devs == nil {
			return errors.New("Android devices couldn't start on this server")
		}
		e.goBG(func() {
			ctx, cancel := context.WithTimeout(e.bgCtx, 2*time.Hour)
			defer cancel()
			last := time.Time{}
			err := e.devs.Prepare(ctx, api, profile, func(chatdev.Progress) {
				if time.Since(last) > 2*time.Second {
					last = time.Now()
					e.sharedChanged(store.LocalMachine)
				}
			})
			e.sharedChanged(store.LocalMachine)
			if err != nil {
				log.Printf("android devices: preparing API %d: %v", api, err)
				e.preparationFailedKind(store.LocalMachine, KindAndroid, err)
			}
		})
		return nil
	}
	return e.post(machineID, "resource", map[string]string{"kind": KindAndroid, "action": "prepare", "api": strconv.Itoa(api), "profile": profile})
}

// preparationFailedKind: three failed preparations in a row make a notice.
func (e *Engine) preparationFailedKind(machineID, kind string, err error) {
	if kind == KindDocker {
		e.preparationFailed(machineID, err)
		return
	}
	key := "resfail:" + kind + ":" + machineID
	n, _ := e.prepFails.LoadOrStore(key, new(atomic.Int32)) // (machines report at once: atomic)
	if n.(*atomic.Int32).Add(1)%3 == 0 {
		e.resourceNotice(machineID, kind, "prepare", "Android devices couldn't be prepared on "+cmp.Or(e.machineName(machineID), machineID), clip(err.Error(), 300))
	}
}

// ---------- the live screen ----------

// viewers is how many watch a chat's device now.
func (e *Engine) viewers(thread string) int { return e.viewersOf(thread, KindAndroid) }

// viewersOf is how many watch a chat's resource of a kind now (a device's and a browser's
// viewers are counted apart: each has its own four).
func (e *Engine) viewersOf(thread, kind string) int {
	if v, ok := e.screenViewers.Load(viewerKey(thread, kind)); ok {
		return int(v.(*viewerCount).n.Load())
	}
	return 0
}

// viewerKey is a resource's key among the counts (a device's is its chat's, as before).
func viewerKey(thread, kind string) string {
	if kind == KindAndroid {
		return thread
	}
	return ResourceID(thread, kind)
}

// resourceJSON is Resource's wire shape: its detail by kind.
type resourceJSON struct {
	resourceAlias
	Detail json.RawMessage `json:"detail,omitempty"`
}

type resourceAlias Resource

func (r Resource) MarshalJSON() ([]byte, error) {
	out := resourceJSON{resourceAlias: resourceAlias(r)}
	var err error
	switch {
	case r.Kind == KindAndroid && r.Device != nil:
		out.Detail, err = json.Marshal(r.Device)
	case r.Kind == KindBrowser && r.Browser != nil:
		out.Detail, err = json.Marshal(r.Browser)
	case r.Detail != nil:
		out.Detail, err = json.Marshal(r.Detail)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (r *Resource) UnmarshalJSON(b []byte) error {
	var in resourceJSON
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	*r = Resource(in.resourceAlias)
	if len(in.Detail) == 0 || string(in.Detail) == "null" {
		return nil
	}
	if r.Kind == KindAndroid {
		r.Device = &DeviceDetail{}
		return json.Unmarshal(in.Detail, r.Device)
	}
	if r.Kind == KindBrowser {
		r.Browser = &BrowserDetail{}
		return json.Unmarshal(in.Detail, r.Browser)
	}
	r.Detail = &DockerDetail{}
	return json.Unmarshal(in.Detail, r.Detail)
}

// ---------- this server's resources, by kind ----------

// localStop stops a chat's resource on this server (why: stopResource; a device's only).
func (e *Engine) localStop(ctx context.Context, thread, kind, by, why string) error {
	if kind == KindBrowser {
		if e.webs == nil {
			return nil
		}
		return e.webs.StopWhy(ctx, thread, by, chatweb.StopReasonOf(why))
	}
	if kind == KindAndroid {
		if e.devs == nil {
			return nil
		}
		return e.devs.StopWhy(ctx, thread, by, chatdev.StopReasonOf(why))
	}
	if e.vms == nil {
		return nil
	}
	return e.vms.StopWhy(ctx, thread, by, chatvm.StopReasonOf(why))
}

func (e *Engine) localFree(thread, kind string) error {
	if kind == KindBrowser {
		if e.webs == nil {
			return nil
		}
		return e.webs.Free(thread)
	}
	if kind == KindAndroid {
		if e.devs == nil {
			return nil
		}
		return e.devs.Free(thread)
	}
	if e.vms == nil {
		return nil
	}
	return e.vms.Free(thread)
}

func (e *Engine) localForget(ctx context.Context, thread, kind string) error {
	if kind == KindBrowser {
		if e.webs == nil {
			return nil
		}
		return e.webs.Forget(ctx, thread)
	}
	if kind == KindAndroid {
		if e.devs == nil {
			return nil
		}
		return e.devs.Forget(ctx, thread)
	}
	if e.vms == nil {
		return nil
	}
	return e.vms.Forget(ctx, thread)
}

func androidVersionTitle(api int) string {
	if im, ok := chatdev.Pins().Image(api); ok {
		return fmt.Sprintf("%s (API %d)", im.Name, api)
	}
	return fmt.Sprintf("Android API %d", api)
}

// ---------- preparing, setting up, removing ----------

// projectAndroid is the version and shape a project's devices get.
func projectAndroid(p *store.Project) (int, string) {
	return cmp.Or(p.AndroidAPI, chatdev.Pins().DefaultAPI), cmp.Or(p.AndroidProfile, chatdev.DefaultProfile)
}

// prepareProjectAndroid is Prepare now for a project's devices: its version and shape on its
// machines that can run them (or those named).
func (e *Engine) prepareProjectAndroid(projectID string, machines []string) ([]string, error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return nil, err
	}
	if !e.androidLicenseAccepted() {
		return nil, ErrAndroidLicense
	}
	api, profile := projectAndroid(p)
	started := []string{}
	for _, m := range e.projectMachines(projectID) {
		if len(machines) > 0 && !slices.Contains(machines, m.MachineID) {
			continue
		}
		if !m.Online || m.Capability.Android == nil || m.Capability.Android.Tier != chatdev.TierDevice {
			continue
		}
		if err := e.prepareAndroidOn(m.MachineID, api, profile); err == nil {
			started = append(started, m.MachineID)
		}
	}
	return started, nil
}

// ErrAndroidLicense: nothing of Android is downloaded until someone accepts the Android SDK
// licence for this server (Settings → Docker & devices: Set up).
var ErrAndroidLicense error = resErr{"the Android SDK licence isn't accepted on this server yet: set Android devices up in Settings → Docker & devices", store.ErrConflict}

// setupMachineAndroid is Set up again for Android devices: probe at once, and prepare the
// versions kept ready there.
func (e *Engine) setupMachineAndroid(machineID string) (Capability, error) {
	if _, err := e.st.Machine(machineID); err != nil {
		return Capability{}, err
	}
	if machineID == store.LocalMachine {
		c := e.localAndroidCapability(true)
		e.androidCapabilityChanged(machineID, c)
		if c.Tier == chatdev.TierDevice && e.androidLicenseAccepted() {
			for _, api := range e.androidKeep() {
				_ = e.prepareAndroidOn(machineID, api, chatdev.DefaultProfile)
			}
		}
		return e.capabilityOf(machineID), nil
	}
	if !e.machineOnline(machineID) {
		return e.capabilityOf(machineID), errors.New("the machine is offline")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.command(ctx, machineID, "resource", map[string]string{"kind": KindAndroid, "action": "setup"}); err != nil {
		return e.capabilityOf(machineID), err
	}
	if c := e.capabilityOf(machineID); c.Android != nil && c.Android.Tier == chatdev.TierDevice && e.androidLicenseAccepted() {
		for _, api := range e.androidKeep() {
			_ = e.prepareAndroidOn(machineID, api, chatdev.DefaultProfile)
		}
	}
	return e.capabilityOf(machineID), nil
}

// setupAheadAndroid sets the kept versions (or apis) up on every machine that can run
// devices (or those named).
func (e *Engine) setupAheadAndroid(machines []string, apis []int) ([]string, error) {
	if !e.androidLicenseAccepted() { // (first: whatever else the request lacks, nothing is set up before it)
		return nil, ErrAndroidLicense
	}
	if apis == nil {
		apis = e.androidKeep()
	}
	if len(apis) == 0 {
		return nil, errors.New("no Android version is kept ready: tick one first")
	}
	ms, _ := e.st.Machines()
	started := []string{}
	for _, m := range ms {
		if len(machines) > 0 && !slices.Contains(machines, m.ID) {
			continue
		}
		if m.ID != store.LocalMachine && !e.machineOnline(m.ID) {
			continue
		}
		if c := e.capabilityOf(m.ID); c.Android == nil || c.Android.Tier != chatdev.TierDevice {
			continue
		}
		ok := false
		for _, api := range apis {
			if err := e.prepareAndroidOn(m.ID, api, chatdev.DefaultProfile); err == nil {
				ok = true
			}
		}
		if ok {
			started = append(started, m.ID)
		}
	}
	return started, nil
}

// removeAndroidShared removes an Android version from a machine (refused while a device of
// it runs), or the emulator with every version.
func (e *Engine) removeAndroidShared(machineID, item string) error {
	if _, err := e.st.Machine(machineID); err != nil {
		return err
	}
	var apis []int
	switch {
	case item == "android-emulator":
		apis = chatdev.Pins().APIs()
	default:
		n, err := strconv.Atoi(strings.TrimPrefix(item, "android-"))
		if err != nil {
			return fmt.Errorf("unknown item %q", item)
		}
		if _, ok := chatdev.Pins().Image(n); !ok {
			return fmt.Errorf("unknown item %q", item)
		}
		apis = []int{n}
	}
	if machineID == store.LocalMachine {
		if e.devs == nil {
			return nil
		}
		for _, api := range apis {
			if err := e.devs.RemoveVersion(context.Background(), api); errors.Is(err, chatdev.ErrRunning) {
				return ErrResourceRunning
			} else if err != nil {
				return err
			}
		}
		e.Emit("", "", "resource_shared", SharedItem{ID: item, Kind: "android-system", MachineID: machineID, Machine: e.localMachineName(), State: "removed"}, true)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, api := range apis {
		if err := e.command(ctx, machineID, "resource", map[string]string{"kind": KindAndroid, "action": "remove_version", "api": strconv.Itoa(api)}); err != nil {
			return err
		}
	}
	return nil
}

// AndroidSetupLine is a machine's row in Settings → Docker & devices' Android card.
type AndroidSetupLine struct {
	MachineID  string       `json:"machine_id"`
	Machine    string       `json:"machine"`
	Online     bool         `json:"online"`
	Capability Capability   `json:"capability"` // (nested, the same shape everywhere: {docker?, android?})
	Bytes      int64        `json:"bytes"`
	Items      []SharedItem `json:"items"`
	// Versions: each offered API level's state here: ready, preparing, failed, missing, cant
	Versions map[string]string `json:"versions"`
}

// AndroidVersion is an offered version.
type AndroidVersion struct {
	API      int    `json:"api"`
	Name     string `json:"name"`
	Download int64  `json:"download"` // its system image's download, bytes
	Default  bool   `json:"default,omitempty"`
}

// androidSetup is the Android card of GET /resources/setup.
func (e *Engine) androidSetup() map[string]any {
	var versions []AndroidVersion
	for _, im := range chatdev.Pins().Images {
		versions = append(versions, AndroidVersion{API: im.API, Name: im.Name, Download: im.Size, Default: im.API == chatdev.Pins().DefaultAPI})
	}
	ms, _ := e.st.Machines()
	lines := []AndroidSetupLine{}
	for _, m := range ms {
		c := e.capabilityOf(m.ID)
		l := AndroidSetupLine{MachineID: m.ID, Machine: m.Name, Online: m.ID == store.LocalMachine || e.machineOnline(m.ID), Items: []SharedItem{}, Versions: map[string]string{}}
		l.Capability = Capability{Android: c.Android}
		for _, v := range versions {
			l.Versions[strconv.Itoa(v.API)] = "cant"
		}
		if c.Android != nil && c.Android.Tier == chatdev.TierDevice {
			for _, v := range versions {
				l.Versions[strconv.Itoa(v.API)] = "missing"
			}
			for _, s := range e.sharedOf(m.ID) {
				if !strings.HasPrefix(s.Kind, "android-") {
					continue
				}
				l.Items = append(l.Items, s)
				l.Bytes += s.Disk
				if s.Kind == "android-system" {
					st := imageState(s.State)
					if st == "ready" && len(s.Profiles) == 0 {
						st = "missing" // (downloaded, its device not set up yet)
					}
					l.Versions[strconv.Itoa(s.API)] = st
				}
			}
		}
		lines = append(lines, l)
	}
	slices.SortStableFunc(lines, func(a, b AndroidSetupLine) int {
		return cmp.Compare(btoi(a.MachineID != store.LocalMachine), btoi(b.MachineID != store.LocalMachine))
	})
	return map[string]any{"keep": nonNilInts(e.androidKeep()), "versions": versions, "machines": lines,
		"license": AndroidLicense, "license_accepted": e.androidLicenseAccepted(),
		"profiles": chatdev.Profiles}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nonNilInts(s []int) []int {
	if s == nil {
		return []int{}
	}
	return s
}

// SetupAheadAndroid sets these Android versions up on every capable machine (or those named).
func (e *Engine) SetupAheadAndroid(machines []string, apis []int) ([]string, error) {
	for _, a := range apis {
		if _, ok := chatdev.Pins().Image(a); !ok {
			return nil, fmt.Errorf("API level %d isn't offered", a)
		}
	}
	return e.setupAheadAndroid(machines, apis)
}

// androidHello: a machine that says hello sets the kept Android versions up (a no-op where
// they're there), once it has said what it can run.
func (e *Engine) androidHello(machineID string) {
	if len(e.androidKeep()) == 0 || !e.androidLicenseAccepted() {
		return
	}
	e.goBG(func() {
		time.Sleep(5 * time.Second)
		if c := e.capabilityOf(machineID); c.Android != nil && c.Android.Tier == chatdev.TierDevice && e.machineOnline(machineID) {
			for _, api := range e.androidKeep() {
				_ = e.prepareAndroidOn(machineID, api, chatdev.DefaultProfile)
			}
		}
	})
}

// UseDevicesForTests replaces this server's device manager (tests in other packages).
func (e *Engine) UseDevicesForTests(m *chatdev.Manager) { e.devs = m }

// SockDir is a chat's socket folder on this server (tests in other packages).
func (e *Engine) SockDir(thread string) string { return e.sockDir(thread) }
