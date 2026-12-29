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
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Chat resources (docs/site/concepts/resources.md): what a chat holds on its machine beside
// its container, today its Docker (Docker for agents: a small VM of its own, internal/chatvm).
// The machine that runs them is their source of truth: this server's own chats' from its
// manager (e.vms), a machine's from its reports (/machine/v1/resources), kept here per
// machine. The apps read them through the lists below and follow them with events:
// resource (the whole object, on each change and every 10 s while one runs), resource_gone
// (its disk went), resource_shared (a machine-wide item: the VM image), and the stored
// resource_note (the transcript's system lines).

const KindDocker = "docker"

// resBook is what each machine reported last.
type resBook struct {
	mu sync.Mutex
	m  map[string]*machineRes
}

type machineRes struct {
	res    map[string]Resource // by id
	shared []SharedItem
	cap    Capability
	at     time.Time
}

func (b *resBook) get(machineID string) *machineRes {
	if b.m == nil {
		b.m = map[string]*machineRes{}
	}
	r := b.m[machineID]
	if r == nil {
		r = &machineRes{res: map[string]Resource{}}
		b.m[machineID] = r
	}
	return r
}

// ResourceID is a resource's id: its chat and kind.
func ResourceID(thread, kind string) string { return thread + "/" + kind }

// ---------- this server's own VMs ----------

// startVMs makes the manager of this server's own chats' VMs (Run starts it).
func (e *Engine) startVMs() {
	cfg, err := e.vmConfig()
	if err == nil {
		e.vms, err = chatvm.New(cfg)
	}
	if err != nil {
		log.Printf("docker for agents: %v", err)
	}
}

// vmConfig is the manager's configuration: this server's chats, their egress, the events.
func (e *Engine) vmConfig() (chatvm.Config, error) {
	exe, err := os.Executable()
	if err != nil {
		return chatvm.Config{}, err
	}
	cfg := chatvm.Config{
		Dir: filepath.Join(e.cfg.DataDir, "vm"), Program: exe, Machine: e.localMachineName(),
		Hide: []string{e.cfg.DataDir, e.cfg.RunDir}, // (the compose tier's engines: every chat's workspace, sockets and secrets are the same user's)
		Egress: func(t string) http.Handler { // (the chat's own: one transport, one refusal throttle)
			if rt := e.liveRuntime(t); rt != nil && rt.egress != nil {
				return rt.egress
			}
			return nil
		},
		Changed: func(s chatvm.Status) {
			e.resourceChanged(store.LocalMachine, e.vmResource(store.LocalMachine, e.localMachineName(), s))
		},
		Gone:  func(t string) { e.resourceGone(store.LocalMachine, ResourceID(t, KindDocker)) },
		Note:  e.resourceNote,
		Build: chatvm.DockerBuild,
	}
	if os.Geteuid() == 0 {
		cfg.User, cfg.Group = ChatUserName, ChatUserName
		cfg.SubUID, cfg.SubGID = chatvm.EnsureSubIDs(ChatUserName)
	}
	return cfg, nil
}

func (e *Engine) localMachineName() string {
	if m, err := e.st.Machine(store.LocalMachine); err == nil && m.Name != "" {
		return m.Name
	}
	return "this server"
}

// dockerOn: the project lets its agents run Docker.
func dockerOn(p *store.Project) bool { return p == nil || p.Docker != "off" }

// RunResources runs this server's VMs (their egress, the idle rule, adopting those a
// restart left running) and, every 10 minutes, the capability probe and the sweep of VMs of
// chats that are gone. It returns when ctx ends.
func (e *Engine) RunResources(ctx context.Context) {
	if e.vms == nil {
		return
	}
	go e.vms.Run(ctx)
	if m, err := e.st.Machine(store.LocalMachine); err == nil { // (the store's word)
		if m.DockerNoVM != e.vms.NoVM() {
			_, _ = e.vms.SetNoVM(ctx, m.DockerNoVM)
		}
		_ = e.vms.SetCacheMax(m.DockerCacheMax)
	}
	e.capabilityChanged(store.LocalMachine, toCapability(e.vms.Recheck()))
	e.sweepFeed() // what aged out of the feeds (feed.go)
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		e.capabilityChanged(store.LocalMachine, toCapability(e.vms.Recheck()))
		e.sweepVMs(ctx)
		e.sweepFeed()
	}
}

// sweepVMs frees the VMs of this server's chats that are gone or freed (a chat's disk
// follows its workspace: reclaim and delete free it too; this catches what a crash left).
func (e *Engine) sweepVMs(ctx context.Context) {
	if e.vms == nil {
		return
	}
	freed := e.vms.Sweep(ctx, func(t string) bool {
		th, err := e.st.Thread(t)
		if err != nil {
			return !errors.Is(err, store.ErrNotFound) // (a read error: kept, asked again next time)
		}
		return e.liveRuntime(t) != nil || (th.Disk != diskFreed && !th.Archived) || (th.Archived && !finished(th))
	})
	if len(freed) > 0 {
		log.Printf("docker for agents: freed the disks of %d chats that are gone", len(freed))
	}
}

// fixCommandRe is what a machine may report as its capability's command: the KVM setup, for
// some swbctl of its own (a path of plain characters) and a plain user name, nothing else to
// copy.
var fixCommandRe = regexp.MustCompile(`^sudo /[A-Za-z0-9._/+-]{1,200} machine setup --kvm( --user [A-Za-z0-9_][A-Za-z0-9._-]{0,31})?$`)

// tidyCapability bounds what a machine says it can run: the apps show its reason and offer
// its command to copy and its link to open.
func tidyCapability(c Capability) Capability {
	d := *c.Docker
	switch d.Tier {
	case chatvm.TierVM, chatvm.TierCompose, chatvm.TierNone:
	default:
		d.Tier = chatvm.TierNone
	}
	d.Reason = clip(d.Reason, 300)
	if d.Fix != "kvm" && d.Fix != "packages" {
		d.Fix = ""
	}
	if !strings.HasPrefix(d.Docs, chatvm.DocsURL+"#") || len(d.Docs) > len(chatvm.DocsURL)+80 || strings.ContainsAny(d.Docs, " \"<>") {
		d.Docs = ""
	}
	if !fixCommandRe.MatchString(d.Command) {
		d.Command = ""
	}
	if d.Offer != chatvm.TierCompose || d.Tier != chatvm.TierNone {
		d.Offer = ""
	}
	return Capability{Docker: &d}
}

// tidyAndroidCapability bounds what a machine reports of its Android capability: a known tier
// and fix, its reason clipped, and only package names (a few) to install.
func tidyAndroidCapability(a AndroidCapability) *AndroidCapability {
	if a.Tier != chatdev.TierDevice {
		a.Tier = chatdev.TierNone
	}
	a.Reason = clip(a.Reason, 300)
	if a.Fix != "kvm" && a.Fix != "packages" {
		a.Fix = ""
	}
	var pk []string
	for _, p := range a.Packages[:min(len(a.Packages), 20)] {
		if debPackageRe.MatchString(p) {
			pk = append(pk, p)
		}
	}
	a.Packages, a.Limit = pk, max(a.Limit, 0)
	return androidDocs(&a)
}

var debPackageRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]{0,62}$`)

var (
	resStates   = []string{ResPreparing, ResStarting, ResRunning, ResStopping, ResStopped, ResFailed}
	resBys      = []string{"", ByIdle, ByChat, ByUser, ByAgent, ByMachine, ByError}
	sharedIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,79}$`)
	sharedState = []string{"preparing", "ready", "failed"}
)

func atLeast0(n int64) int64 { return max(n, 0) }

// tidyProgress bounds a reported preparation's step.
func tidyProgress(p *ResProgress) {
	if p == nil {
		return
	}
	p.Step, p.Text, p.Done, p.Total = clip(p.Step, 40), clip(p.Text, 300), atLeast0(p.Done), atLeast0(p.Total)
	if p.Unit != "steps" && p.Unit != "bytes" {
		p.Unit = ""
	}
	p.Steps = slices.Clone(p.Steps[:min(len(p.Steps), 16)])
	for i := range p.Steps {
		p.Steps[i] = clip(p.Steps[i], 40)
	}
	took := map[string]int64{}
	for _, s := range p.Steps { // (only its own steps' times)
		if ms, ok := p.Took[s]; ok {
			took[s] = atLeast0(ms)
		}
	}
	if p.Took = took; len(took) == 0 {
		p.Took = nil
	}
}

// tidyResource bounds what a machine says of a chat's resource, as tidyCapability does its
// capability: the apps show its words as they are, the events carry all of it to every
// client, and the totals add its numbers up. false: it isn't a resource at all (an unknown
// state).
func tidyResource(r *Resource) bool {
	if !slices.Contains(resStates, r.State) {
		return false
	}
	if !slices.Contains(resBys, r.By) {
		r.By = ""
	}
	r.Reason, r.Stale, r.Now = clip(r.Reason, 500), false, 0
	tidyProgress(r.Progress)
	r.StartedAt, r.LastUsedAt, r.StoppedAt = atLeast0(r.StartedAt), atLeast0(r.LastUsedAt), atLeast0(r.StoppedAt)
	if r.Memory != nil {
		r.Memory.Used, r.Memory.Limit = atLeast0(r.Memory.Used), atLeast0(r.Memory.Limit)
	}
	r.CPUs = min(max(r.CPUs, 0), 4096)
	r.Disk.Own, r.Disk.Shared, r.Disk.SharedID = atLeast0(r.Disk.Own), atLeast0(r.Disk.Shared), clip(r.Disk.SharedID, 120)
	if r.Stops != nil {
		r.Stops.Rule, r.Stops.Text = clip(r.Stops.Rule, 20), clip(r.Stops.Text, 200)
		r.Stops.AfterS, r.Stops.At = max(r.Stops.AfterS, 0), atLeast0(r.Stops.At)
	}
	if d := r.Detail; d != nil {
		if d.Tier != chatvm.TierVM && d.Tier != chatvm.TierCompose {
			d.Tier = ""
		}
		d.Containers = min(max(d.Containers, 0), 1<<20)
		d.Ports = slices.Clone(d.Ports[:min(len(d.Ports), 64)])
		if d.Ports == nil {
			d.Ports = []uint16{}
		}
	}
	return true
}

// tidyShared keeps the shared items a machine may report (plain ids and kinds, a known
// state), bounded.
func tidyShared(in []SharedItem, m *store.Machine) []SharedItem {
	out := make([]SharedItem, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		if !sharedIDRe.MatchString(s.ID) || !sharedIDRe.MatchString(s.Kind) || !slices.Contains(sharedState, s.State) || seen[s.ID] {
			continue
		}
		seen[s.ID] = true
		s.MachineID, s.Machine, s.Stale = m.ID, m.Name, false
		s.ProjectID, s.Reason = clip(s.ProjectID, 80), clip(s.Reason, 500)
		s.Disk, s.UsedBy, s.PreparedAt = atLeast0(s.Disk), max(s.UsedBy, 0), atLeast0(s.PreparedAt)
		if !chromeVersionOK(s.Chrome) {
			s.Chrome = ""
		}
		tidyProgress(s.Progress)
		out = append(out, s)
	}
	return out
}

// ToCapability is a machine's capability as the API and machine reports carry it (one
// conversion for this server's own and the machine agents').
func ToCapability(c chatvm.Capability) Capability { return toCapability(c) }

func toCapability(c chatvm.Capability) Capability {
	return Capability{Docker: &DockerCapability{Tier: c.Tier, Reason: c.Reason, Fix: c.Fix, Docs: c.Docs, Command: c.Command, Offer: c.Offer,
		RegistryLogins: true}} // (this build's image cache takes them: registrylogins.go)
}

// vmResource is a VM's status as a resource of the chat on machineID.
func (e *Engine) vmResource(machineID, machineName string, s chatvm.Status) Resource {
	return VMResource(machineID, machineName, s)
}

// VMResource is a VM's status as a resource (machines report them so).
func VMResource(machineID, machineName string, s chatvm.Status) Resource {
	r := Resource{ID: ResourceID(s.Thread, KindDocker), Kind: KindDocker, ThreadID: s.Thread, ProjectID: s.Project,
		MachineID: machineID, Machine: machineName, State: s.State, Reason: s.Reason, By: s.By,
		StartedAt: ms(s.StartedAt), LastUsedAt: ms(s.LastUsed), StoppedAt: ms(s.StoppedAt), CPUs: s.CPUs,
		Disk:   ResDisk{Own: s.DiskOwn},
		Detail: &DockerDetail{Tier: s.Tier, Containers: s.Containers, Ports: slices.Clone(s.Ports)}}
	if r.Detail.Tier != chatvm.TierCompose {
		r.Detail.Tier = chatvm.TierVM
	}
	if r.Detail.Ports == nil {
		r.Detail.Ports = []uint16{}
	}
	if s.Progress != nil {
		r.Progress = &ResProgress{Step: s.Progress.Step, Text: s.Progress.Text, Done: s.Progress.Done, Total: s.Progress.Total, Unit: s.Progress.Unit, Steps: s.Progress.Steps, Took: s.Progress.Took}
	}
	if s.State == ResRunning || s.State == ResStarting || s.State == ResStopping {
		r.Memory = &ResMemory{Used: s.MemUsed, Limit: s.MemLimit}
		mins := int(s.IdleAfter.Minutes())
		r.Stops = &ResStops{Rule: "idle", AfterS: int(s.IdleAfter.Seconds()), At: ms(s.IdleAt),
			Text: fmt.Sprintf("after %d min without Docker use, or with its chat", mins)}
	}
	if r.CPUs == 0 || r.State == ResStopped || r.State == ResFailed {
		r.CPUs = 0
	}
	return r
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// ---------- the book: what each machine holds ----------

// resourceChanged records a resource and tells the apps (its chat's and project's streams).
func (e *Engine) resourceChanged(machineID string, r Resource) {
	e.res.mu.Lock()
	mr := e.res.get(machineID)
	prev, had := mr.res[r.ID]
	mr.res[r.ID] = r
	e.res.mu.Unlock()
	r.Now = time.Now().UnixMilli()
	e.Emit(r.ProjectID, r.ThreadID, "resource", r, true)
	if !had || prev.State != r.State {
		e.resourceStateChanged(machineID, prev, r, had)
		e.summaryChanged(r.ThreadID)
		if r.Kind == KindAndroid && had && prev.State == ResRunning {
			e.deviceStoppedNoteDrop(r.ThreadID) // (a reminder that it runs, not read yet: no longer true)
		}
		if r.Kind == KindBrowser && had && prev.State == ResRunning {
			_ = e.st.DropSystemMail(r.ThreadID, browserRunningNote)
		}
	}
}

// summaryChanged sends a chat's thread event: its resources summary (which rides on it)
// changed. (Emit fills the summary in.)
func (e *Engine) summaryChanged(thread string) {
	if thread == "" {
		return
	}
	if t, err := e.st.Thread(thread); err == nil {
		e.Emit(t.ProjectID, t.ID, "thread", t, false)
	}
}

// resourceStateChanged: a start that worked takes back the machine's notice of a cause it
// fixed (a capability notice leaves when the capability comes back).
func (e *Engine) resourceStateChanged(machineID string, prev, r Resource, had bool) {
	if r.State == ResRunning {
		e.clearResourceNotices(machineID, r.Kind, "")
	}
}

// resourceGone drops a resource whose disk went.
func (e *Engine) resourceGone(machineID, id string) {
	e.res.mu.Lock()
	mr := e.res.get(machineID)
	r, had := mr.res[id]
	delete(mr.res, id)
	e.res.mu.Unlock()
	thread, kind, _ := strings.Cut(id, "/")
	project := r.ProjectID
	if !had {
		if t, err := e.st.Thread(thread); err == nil {
			project = t.ProjectID
		}
	}
	e.Emit(project, thread, "resource_gone", map[string]string{"id": id, "kind": kind, "thread_id": thread, "machine_id": machineID}, true)
	if had && r.State != ResStopped {
		e.summaryChanged(thread)
	}
}

// resourceNote is a system line in a chat's transcript about its resources (stored).
func (e *Engine) resourceNote(thread, text string) {
	t, err := e.st.Thread(thread)
	if err != nil {
		return
	}
	e.Emit(t.ProjectID, t.ID, "resource_note", map[string]string{"kind": KindDocker, "text": clip(text, 500)}, false)
}

// resourcesOf is every resource the book holds, this server's own from its manager.
func (e *Engine) resourcesOf(match func(Resource) bool) []Resource {
	var out []Resource
	if e.vms != nil {
		name := e.localMachineName()
		for _, s := range e.vms.List() {
			if r := e.vmResource(store.LocalMachine, name, s); match(r) {
				out = append(out, r)
			}
		}
	}
	if e.devs != nil {
		name := e.localMachineName()
		for _, s := range e.devs.List() {
			if r := DeviceResource(store.LocalMachine, name, s, e.viewers(s.Thread)); match(r) {
				out = append(out, r)
			}
		}
	}
	if e.webs != nil {
		name := e.localMachineName()
		for _, s := range e.webs.List() {
			if r := e.browserResource(store.LocalMachine, name, s); match(r) {
				out = append(out, r)
			}
		}
	}
	e.res.mu.Lock()
	for mid, mr := range e.res.m {
		if mid == store.LocalMachine {
			continue
		}
		stale := time.Since(mr.at) > 3*time.Minute
		for _, r := range mr.res {
			r.Stale = stale
			if match(r) {
				out = append(out, r)
			}
		}
	}
	e.res.mu.Unlock()
	now := time.Now().UnixMilli()
	for i := range out {
		out[i].Now = now
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ThreadID != out[j].ThreadID {
			return out[i].ThreadID < out[j].ThreadID
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// sharedOf is the machine-wide items (the VM image) of machineID ("": every machine's).
func (e *Engine) sharedOf(machineID string) []SharedItem {
	var out []SharedItem
	if (machineID == "" || machineID == store.LocalMachine) && e.vms != nil {
		out = append(out, e.localShared()...)
	}
	if (machineID == "" || machineID == store.LocalMachine) && e.devs != nil {
		out = append(out, DeviceShared(e.devs, store.LocalMachine, e.localMachineName())...)
	}
	if (machineID == "" || machineID == store.LocalMachine) && e.webs != nil {
		out = append(out, BrowserShared(e.webs, store.LocalMachine, e.localMachineName())...)
	}
	e.res.mu.Lock()
	for mid, mr := range e.res.m {
		if mid == store.LocalMachine || (machineID != "" && mid != machineID) {
			continue
		}
		for _, s := range mr.shared {
			s.Stale = time.Since(mr.at) > 3*time.Minute
			out = append(out, s)
		}
	}
	e.res.mu.Unlock()
	keep := e.androidKeep()
	for i := range out { // (Settings keeps these versions ready)
		out[i].Kept = out[i].Kind == "android-system" && slices.Contains(keep, out[i].API)
	}
	return out
}

var _ chatvm.UpstreamDialer = (*egressProxy)(nil) // (the registry cache's fetches go out under the chat's policy)

// localShared is this server's VM image and registry cache, as shared items.
func (e *Engine) localShared() []SharedItem {
	return VMShared(e.vms, store.LocalMachine, e.localMachineName())
}

// VMShared is a manager's machine-wide items: its VM image (none while not built nor
// building) and its registry cache (none while empty).
func VMShared(m *chatvm.Manager, machineID, machineName string) []SharedItem {
	var running int
	for _, s := range m.List() {
		if s.State == ResRunning || s.State == ResStarting {
			running++
		}
	}
	out := []SharedItem{}
	it := SharedItem{ID: "docker-image", Kind: "docker-image", MachineID: machineID, Machine: machineName, UsedBy: running}
	switch p := m.Preparing(); {
	case p != nil:
		it.State, it.Progress = "preparing", &ResProgress{Step: "image", Text: p.Text, Done: p.Done, Unit: "steps"}
		out = append(out, it)
	case m.ImageReady():
		it.State, it.Disk = "ready", m.ImageSize()
		out = append(out, it)
	default:
		if why := m.PrepareFailed(); why != "" { // (Set up again / Prepare now tries again)
			it.State, it.Reason = "failed", why
			out = append(out, it)
		}
	}
	if n := m.CacheSize(); n > 0 {
		out = append(out, SharedItem{ID: "docker-cache", Kind: "docker-cache", MachineID: machineID, Machine: machineName, State: "ready", Disk: n, UsedBy: running})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (e *Engine) capabilityOf(machineID string) Capability {
	c := e.dockerCapabilityOf(machineID)
	c.Browser = e.browserCapabilityFor(machineID)
	if machineID == store.LocalMachine {
		c.Android = e.localAndroidCapability(false)
		return c
	}
	e.res.mu.Lock()
	if mr := e.res.m[machineID]; mr != nil && mr.cap.Android != nil {
		a := *mr.cap.Android
		c.Android = &a
	}
	e.res.mu.Unlock()
	if c.Android == nil {
		c.Android = androidDocs(&AndroidCapability{Tier: chatdev.TierNone, Reason: "this machine hasn't said whether it can run Android devices yet"})
	}
	c.Android.Limit = e.androidLimit(machineID)
	return c
}

func (e *Engine) dockerCapabilityOf(machineID string) Capability {
	if machineID == store.LocalMachine {
		if e.vms == nil {
			return Capability{Docker: &DockerCapability{Tier: chatvm.TierNone, Reason: "Docker for agents couldn't start on this server", RegistryLogins: true}}
		}
		return toCapability(e.vms.Capability())
	}
	e.res.mu.Lock()
	defer e.res.mu.Unlock()
	if mr := e.res.m[machineID]; mr != nil && mr.cap.Docker != nil {
		return Capability{Docker: mr.cap.Docker}
	}
	return Capability{Docker: &DockerCapability{Tier: chatvm.TierNone, Reason: "this machine runs an older Switchboard: update it to run Docker for agents"}}
}

// resourceKinds: the kinds a chat can hold, in the order its row lists them.
var resourceKinds = []string{KindDocker, KindAndroid, KindBrowser}

// ResourceSummary is a chat's resources that aren't stopped, for its row. It is asked for
// every row of GET /threads and with every thread event, so it reads states only: this
// server's from its manager, the machines' by id from what they reported (no list made, no
// disk or control group read).
func (e *Engine) ResourceSummary(thread string) []store.ResourceSummary {
	var out []store.ResourceSummary
	for _, kind := range resourceKinds {
		if kind == KindDocker && e.vms != nil {
			if st, ok := e.vms.State(thread); ok && st != ResStopped {
				out = append(out, store.ResourceSummary{Kind: kind, State: st})
				continue
			}
		}
		if kind == KindAndroid && e.devs != nil {
			if st, ok := e.devs.State(thread); ok && st != ResStopped {
				out = append(out, store.ResourceSummary{Kind: kind, State: st})
				continue
			}
		}
		if kind == KindBrowser && e.webs != nil {
			if s, ok := e.webs.Get(thread); ok && s.State != ResStopped {
				out = append(out, store.ResourceSummary{Kind: kind, State: s.State})
				continue
			}
		}
		id := ResourceID(thread, kind)
		e.res.mu.Lock()
		for mid, mr := range e.res.m {
			if r, ok := mr.res[id]; ok && mid != store.LocalMachine && r.State != ResStopped {
				out = append(out, store.ResourceSummary{Kind: kind, State: r.State})
				break
			}
		}
		e.res.mu.Unlock()
	}
	return out
}

// ThreadResources is a chat's resources (tree: its agents' too).
func (e *Engine) ThreadResources(thread string, tree bool) ([]Resource, error) {
	t, err := e.st.Thread(thread)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{t.ID: true}
	if tree {
		all, err := e.subtree(t)
		if err != nil {
			return nil, err
		}
		for _, x := range all {
			ids[x.ID] = true
		}
	}
	return nonNilRes(e.resourcesOf(func(r Resource) bool { return ids[r.ThreadID] })), nil
}

func nonNilRes(r []Resource) []Resource {
	if r == nil {
		return []Resource{}
	}
	return r
}

func nonNilShared(s []SharedItem) []SharedItem {
	if s == nil {
		return []SharedItem{}
	}
	return s
}

// MachineReadiness is one machine's line in a project's readiness list.
type MachineReadiness struct {
	MachineID  string     `json:"machine_id"`
	Machine    string     `json:"machine"`
	Online     bool       `json:"online"`
	Capability Capability `json:"capability"`
	// Prepared per kind: ready (nothing to download), preparing, failed, missing (the first
	// use prepares it); absent: it can't run there
	Prepared map[string]string `json:"prepared"`
}

// ProjectResourceList is GET /projects/{id}/resources.
type ProjectResourceList struct {
	Resources []Resource         `json:"resources"`
	Shared    []SharedItem       `json:"shared"`
	Totals    ResTotals          `json:"totals"`
	Machines  []MachineReadiness `json:"machines"`
}

// ProjectResources is a project's resources, the shared items they read, and its machines'
// readiness.
func (e *Engine) ProjectResources(projectID string) (*ProjectResourceList, error) {
	if _, err := e.st.Project(projectID); err != nil {
		return nil, err
	}
	rs := e.resourcesOf(func(r Resource) bool { return r.ProjectID == projectID })
	machines := e.projectMachines(projectID)
	var sh []SharedItem
	for _, m := range machines {
		sh = append(sh, e.sharedOf(m.MachineID)...)
	}
	return &ProjectResourceList{Resources: nonNilRes(rs), Shared: nonNilShared(sh), Totals: Totals(rs, sh), Machines: machines}, nil
}

// projectMachines: the machines the project's chats may run on (its labels), online or
// not, this server first.
func (e *Engine) projectMachines(projectID string) []MachineReadiness {
	p, _ := e.st.Project(projectID)
	ms, _ := e.st.Machines()
	var out []MachineReadiness
	for _, m := range ms {
		if p != nil && !hasLabels(m.Labels, p.MachineLabels) {
			continue
		}
		online := m.ID == store.LocalMachine || e.machineOnline(m.ID)
		c := e.capabilityOf(m.ID)
		mr := MachineReadiness{MachineID: m.ID, Machine: m.Name, Online: online, Capability: c, Prepared: map[string]string{}}
		if c.Docker != nil && chatvm.Runs(c.Docker.Tier) {
			mr.Prepared[KindDocker] = "missing"
			for _, s := range e.sharedOf(m.ID) {
				if s.Kind == "docker-image" {
					mr.Prepared[KindDocker] = imageState(s.State)
				}
			}
		}
		if p != nil && browserOn(p) && c.Browser != nil && c.Browser.Tier == TierBrowser {
			mr.Prepared[KindBrowser] = "missing"
			for _, s := range e.sharedOf(m.ID) {
				if s.Kind == "browser-root" {
					mr.Prepared[KindBrowser] = imageState(s.State)
				}
			}
		}
		if p != nil && androidOn(p) && c.Android != nil && c.Android.Tier == chatdev.TierDevice {
			api, profile := projectAndroid(p)
			mr.Prepared[KindAndroid] = "missing"
			for _, s := range e.sharedOf(m.ID) {
				if s.Kind == "android-system" && s.API == api {
					st := imageState(s.State)
					if st == "ready" && !slices.Contains(s.Profiles, profile) {
						st = "missing"
					}
					mr.Prepared[KindAndroid] = st
				}
			}
		}
		out = append(out, mr)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].MachineID == store.LocalMachine && out[j].MachineID != store.LocalMachine
	})
	return out
}

// imageState is a machine's readiness from its VM image's state: ready, preparing, failed
// (a preparation failed: Set up again), or missing (the first use prepares it).
func imageState(s string) string {
	switch s {
	case "ready", "preparing", "failed":
		return s
	}
	return "missing"
}

func hasLabels(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// MachineResourceList is GET /machines/{id}/resources.
type MachineResourceList struct {
	Resources  []Resource   `json:"resources"`
	Shared     []SharedItem `json:"shared"`
	Totals     ResTotals    `json:"totals"`
	Capability Capability   `json:"capability"`
}

// MachineResources is what runs and is kept on one machine.
func (e *Engine) MachineResources(machineID string) (*MachineResourceList, error) {
	if _, err := e.st.Machine(machineID); err != nil {
		return nil, err
	}
	rs := e.resourcesOf(func(r Resource) bool { return r.MachineID == machineID })
	sh := e.sharedOf(machineID)
	return &MachineResourceList{Resources: nonNilRes(rs), Shared: nonNilShared(sh), Totals: Totals(rs, sh), Capability: e.capabilityOf(machineID)}, nil
}

// AllResources is GET /resources: every machine's.
func (e *Engine) AllResources() map[string]any {
	rs := e.resourcesOf(func(Resource) bool { return true })
	sh := e.sharedOf("")
	return map[string]any{"resources": nonNilRes(rs), "shared": nonNilShared(sh), "totals": Totals(rs, sh)}
}

// ---------- actions ----------

// resErr is an error the API answers with its own status (Is: store.ErrNotFound → 404,
// store.ErrConflict → 409).
type resErr struct {
	msg string
	is  error
}

func (e resErr) Error() string        { return e.msg }
func (e resErr) Is(target error) bool { return target == e.is }

// ErrNoResource: the chat has no such resource.
var ErrNoResource error = resErr{"this chat has no such resource", store.ErrNotFound}

// resourceOf finds a chat's resource of a kind.
func (e *Engine) resourceOf(thread, kind string) (Resource, error) {
	if !slices.Contains(resourceKinds, kind) {
		return Resource{}, fmt.Errorf("unknown kind %q", kind)
	}
	rs := e.resourcesOf(func(r Resource) bool { return r.ThreadID == thread && r.Kind == kind })
	if len(rs) == 0 {
		return Resource{}, ErrNoResource
	}
	return rs[0], nil
}

// StopResource stops a chat's resource (its disk is kept). by: user or agent. A user's stop
// is told to the agent with its next tool result.
func (e *Engine) StopResource(ctx context.Context, thread, kind, by string) error {
	return e.stopResource(ctx, thread, kind, by, stoppedNoteOf(kind), "")
}

// stopResource is StopResource; note is what a user's stop tells the agent, why names the
// resource's own stop reason ("": the one by gives; chatdev.WhySwitchedOff: its project's
// switch was turned off, so its row doesn't read "you stopped it". A machine gets the name,
// never the words; one older than the name stops it with by's reason).
func (e *Engine) stopResource(ctx context.Context, thread, kind, by, note, why string) error {
	r, err := e.resourceOf(thread, kind)
	if err != nil {
		return err
	}
	if r.MachineID == store.LocalMachine {
		err = e.localStop(ctx, thread, kind, by, why)
	} else {
		cmd := map[string]string{"thread_id": thread, "kind": kind, "action": "stop", "by": by}
		if why != "" {
			cmd["why"] = why
		}
		err = e.command(ctx, r.MachineID, "resource", cmd)
	}
	if err == nil && by == ByUser {
		e.tellAgent(thread, note)
	}
	return err
}

const (
	stoppedNote = "[Switchboard] The user stopped your Docker (its images and volumes are kept). Start it again, with your next docker command, only if you still need it."
	// (Docker for agents turned off: nothing starts it again, so it isn't told to)
	offNote        = "[Switchboard] Docker for agents was turned off for this project: your Docker was stopped (the images and volumes on its disk are kept) and docker commands no longer work in this chat."
	androidStopped = "[Switchboard] The user stopped your Android device (its apps and data are kept). Start it again (switchboard_device_start) only if you still need it."
	androidOffNote = "[Switchboard] Android devices were turned off for this project: your Android device was stopped (its apps and data are kept) and the device tools are gone from this chat."
)

// stoppedNoteOf is what an agent is told when the user stops its resource of a kind.
func stoppedNoteOf(kind string) string {
	if kind == KindAndroid {
		return androidStopped
	}
	if kind == KindBrowser {
		return browserStoppedNote
	}
	return stoppedNote
}

// tellAgent tells a chat's agent, and the consults that share its container, what became of
// its resources, with their next tool result (or next turn).
func (e *Engine) tellAgent(thread, note string) {
	t, err := e.st.Thread(thread)
	if err != nil {
		return
	}
	// (a note: it starts no turn; the runner hands it over with the next tool result)
	_ = e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: store.NoteMail,
		Body: note})
	e.tellGuests(t.ID, "", note+sharedNote)
}

// ErrResourceRunning: a running resource's disk can't be freed.
var ErrResourceRunning error = resErr{"it runs: stop it first", store.ErrConflict}

// FreeResource frees a stopped resource's disk.
func (e *Engine) FreeResource(ctx context.Context, thread, kind string) error {
	r, err := e.resourceOf(thread, kind)
	if err != nil {
		return err
	}
	if r.State != ResStopped && r.State != ResFailed {
		return ErrResourceRunning
	}
	if r.MachineID == store.LocalMachine {
		if err := e.localFree(thread, kind); errors.Is(err, chatvm.ErrRunning) || errors.Is(err, chatdev.ErrRunning) || errors.Is(err, chatweb.ErrRunning) {
			return ErrResourceRunning
		} else if err != nil {
			return err
		}
		return nil
	}
	return e.command(ctx, r.MachineID, "resource", map[string]string{"thread_id": thread, "kind": kind, "action": "free"})
}

// StopAllResources stops every resource of a project, or of a machine, disks kept. It
// returns how many it stopped.
func (e *Engine) StopAllResources(ctx context.Context, projectID, machineID string) (int, error) {
	return e.stopAll(ctx, projectID, machineID, "", "", "", nil)
}

// stopAll is StopAllResources for one kind ("": every kind), each agent told note ("": the
// kind's stopped note), each resource stopped for why (stopResource); told (nil: none) gets
// each chat told.
func (e *Engine) stopAll(ctx context.Context, projectID, machineID, kind, note, why string, told func(thread string)) (int, error) {
	rs := e.resourcesOf(func(r Resource) bool {
		return (projectID == "" || r.ProjectID == projectID) && (machineID == "" || r.MachineID == machineID) &&
			(kind == "" || r.Kind == kind) && r.State != ResStopped && r.State != ResFailed
	})
	n := 0
	var first error
	for _, r := range rs {
		say := note
		if say == "" {
			say = stoppedNoteOf(r.Kind)
		}
		if err := e.stopResource(ctx, r.ThreadID, r.Kind, ByUser, say, why); err != nil && first == nil {
			first = err
		} else if err == nil {
			n++
			if told != nil {
				told(r.ThreadID)
			}
		}
	}
	return n, first
}

// switchedOff tracks a project's switch turned off for one kind: the chats whose resource ran
// before it are told note once, whether their detach stopped it (a live chat's) or stopAll did.
type switchedOff struct {
	had      map[string]bool // chats whose resource ran
	detached sync.Map        // chats whose detach went through
	told     sync.Map
}

func (e *Engine) newSwitchedOff(projectID, kind string) *switchedOff {
	o := &switchedOff{had: map[string]bool{}}
	for _, r := range e.resourcesOf(func(r Resource) bool {
		return r.ProjectID == projectID && r.Kind == kind && r.State != ResStopped && r.State != ResFailed
	}) {
		o.had[r.ThreadID] = true
	}
	return o
}

func (o *switchedOff) tell(thread string) { o.told.Store(thread, true) }

// finish tells the detached chats whose resource ran and that stopAll didn't tell.
func (e *Engine) finishSwitchedOff(o *switchedOff, note string) {
	o.detached.Range(func(k, _ any) bool {
		id := k.(string)
		if _, done := o.told.Load(id); o.had[id] && !done {
			e.tellAgent(id, note)
		}
		return true
	})
}

// PrepareProject prepares Docker on the project's machines (or those named) that can run
// it: the VM image (the project's warm disk comes with the image cache). Progress comes as
// resource_shared events; it returns at once.
func (e *Engine) PrepareProject(projectID, kind string, machines []string) ([]string, error) {
	if kind == KindAndroid {
		return e.prepareProjectAndroid(projectID, machines)
	}
	if kind == KindBrowser {
		return e.prepareProjectBrowser(projectID, machines)
	}
	if kind != KindDocker {
		return nil, fmt.Errorf("unknown kind %q", kind)
	}
	if _, err := e.st.Project(projectID); err != nil {
		return nil, err
	}
	var started []string
	for _, m := range e.projectMachines(projectID) {
		if len(machines) > 0 && !slices.Contains(machines, m.MachineID) {
			continue
		}
		if !m.Online || m.Capability.Docker == nil || !chatvm.Runs(m.Capability.Docker.Tier) {
			continue
		}
		if err := e.prepareOn(m.MachineID, kind); err == nil {
			started = append(started, m.MachineID)
		}
	}
	if started == nil {
		started = []string{}
	}
	return started, nil
}

// prepareOn starts a preparation on one machine (a no-op where it's ready or under way).
func (e *Engine) prepareOn(machineID, kind string) error {
	if machineID == store.LocalMachine {
		if e.vms == nil {
			return errors.New("Docker for agents isn't running on this server")
		}
		e.goBG(func() {
			ctx, cancel := context.WithTimeout(e.bgCtx, time.Hour)
			defer cancel()
			done := make(chan struct{})
			go func() { // (progress as resource_shared events while it builds)
				t := time.NewTicker(2 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-done:
						return
					case <-t.C:
						e.sharedChanged(store.LocalMachine)
					}
				}
			}()
			e.vms.RetryPrepare() // (asked for: a failed build is tried again now)
			err := e.vms.Prepare(ctx)
			close(done)
			e.sharedChanged(store.LocalMachine)
			if err != nil {
				log.Printf("docker for agents: preparing: %v", err)
				e.preparationFailed(store.LocalMachine, err)
			} else { // (three in a row make the notice: a success starts the count over)
				e.prepFails.Delete("resfail:" + store.LocalMachine)
			}
		})
		return nil
	}
	return e.post(machineID, "resource", map[string]string{"kind": kind, "action": "prepare"})
}

// sharedChanged sends a machine's shared items (resource_shared).
func (e *Engine) sharedChanged(machineID string) {
	for _, s := range e.sharedOf(machineID) {
		e.Emit("", "", "resource_shared", s, true)
	}
}

// SetupMachine is Set up again: probe the machine at once, and prepare the kind there.
func (e *Engine) SetupMachine(machineID, kind string) (Capability, error) {
	if kind == KindAndroid {
		return e.setupMachineAndroid(machineID)
	}
	if kind == KindBrowser {
		return e.setupMachineBrowser(machineID)
	}
	if kind != KindDocker {
		return Capability{}, fmt.Errorf("unknown kind %q", kind)
	}
	if _, err := e.st.Machine(machineID); err != nil {
		return Capability{}, err
	}
	if machineID == store.LocalMachine {
		if e.vms == nil {
			return e.capabilityOf(machineID), nil
		}
		c := toCapability(e.vms.Recheck())
		e.capabilityChanged(machineID, c)
		if chatvm.Runs(c.Docker.Tier) {
			_ = e.prepareOn(machineID, kind)
		}
		return c, nil
	}
	if !e.machineOnline(machineID) {
		return e.capabilityOf(machineID), errors.New("the machine is offline")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.command(ctx, machineID, "resource", map[string]string{"kind": kind, "action": "setup"}); err != nil {
		return e.capabilityOf(machineID), err
	}
	return e.capabilityOf(machineID), nil
}

// RemoveShared removes a machine's shared item (the VM image; refused while a VM runs).
func (e *Engine) RemoveShared(machineID, item string) error {
	if strings.HasPrefix(item, "android-") {
		return e.removeAndroidShared(machineID, item)
	}
	if item == "browser-root" {
		return e.removeBrowserShared(machineID)
	}
	if item != "docker-image" && item != "docker-cache" {
		return fmt.Errorf("unknown item %q", item)
	}
	if _, err := e.st.Machine(machineID); err != nil {
		return err
	}
	if machineID == store.LocalMachine {
		if e.vms == nil {
			return nil
		}
		var err error
		if item == "docker-cache" { // (the VMs' own images stay on their disks)
			err = e.vms.RemoveCache()
		} else {
			err = e.vms.RemoveImage()
		}
		if errors.Is(err, chatvm.ErrRunning) {
			return ErrResourceRunning
		} else if err != nil {
			return err
		}
		e.Emit("", "", "resource_shared", SharedItem{ID: item, Kind: item, MachineID: machineID, Machine: e.localMachineName(), State: "removed"}, true)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	action := "remove_image"
	if item == "docker-cache" {
		action = "remove_cache"
	}
	return e.command(ctx, machineID, "resource", map[string]string{"kind": KindDocker, "action": action})
}

// ---------- set up ahead (Settings → Docker & devices) ----------

const dockerKeepKey = "resources_docker_keep"

// ResourceSettings are the keep lists: Docker's "new machines set it up".
type ResourceSettings struct {
	DockerKeep bool `json:"docker_keep"`
	// AndroidKeep: the Android API levels kept ready on every machine that can run devices
	AndroidKeep []int `json:"android_keep"`
	// AndroidIdleQuietMin: a device stops after this long without adb use while its chat
	// isn't working (0: only the 20-minute rule)
	AndroidIdleQuietMin int `json:"android_idle_quiet_min"`
	// the browser's (browser.go): Browser for agents (every project's default), memory and
	// disk per browser in GB, its quiet rule's minutes (0: only the 20-minute rule)
	BrowserOn           bool `json:"browser_on"`
	BrowserMemoryGB     int  `json:"browser_memory_gb"`
	BrowserDiskGB       int  `json:"browser_disk_gb"`
	BrowserIdleQuietMin int  `json:"browser_idle_quiet_min"`
}

func (e *Engine) ResourceSettings() ResourceSettings {
	return ResourceSettings{DockerKeep: e.st.Setting(dockerKeepKey) == "1", AndroidKeep: nonNilInts(e.androidKeep()), AndroidIdleQuietMin: e.androidQuietMin(),
		BrowserOn: e.browserDefaultOn(), BrowserMemoryGB: e.browserMemGB(), BrowserDiskGB: e.browserDiskGB(), BrowserIdleQuietMin: e.browserQuietMin()}
}

func (e *Engine) SetResourceSettings(s ResourceSettings) error {
	v := ""
	if s.DockerKeep {
		v = "1"
	}
	if err := checkBrowserSettings(s.BrowserMemoryGB, s.BrowserDiskGB, s.BrowserIdleQuietMin); err != nil { // (before anything is saved)
		return err
	}
	if err := e.setAndroidQuietMin(s.AndroidIdleQuietMin); err != nil {
		return err
	}
	if err := e.setAndroidKeep(s.AndroidKeep); err != nil {
		return err
	}
	if err := e.setBrowserSettings(s.BrowserOn, s.BrowserMemoryGB, s.BrowserDiskGB, s.BrowserIdleQuietMin); err != nil {
		return err
	}
	return e.st.SetSetting(dockerKeepKey, v)
}

// SetupMachineLine is a machine's row in Settings → Docker & devices.
type SetupMachineLine struct {
	MachineID  string       `json:"machine_id"`
	Machine    string       `json:"machine"`
	Online     bool         `json:"online"`
	Capability Capability   `json:"capability"` // ({docker: {…}}, as everywhere)
	State      string       `json:"state"`      // ready | preparing | failed | missing | cant
	Bytes      int64        `json:"bytes"`
	Items      []SharedItem `json:"items"`
}

// ResourceSetup is GET /resources/setup: per kind, the keep setting and each machine's
// state.
func (e *Engine) ResourceSetup() map[string]any {
	ms, _ := e.st.Machines()
	var lines []SetupMachineLine
	for _, m := range ms {
		c := e.capabilityOf(m.ID)
		l := SetupMachineLine{MachineID: m.ID, Machine: m.Name, Online: m.ID == store.LocalMachine || e.machineOnline(m.ID), Capability: c, State: "cant", Items: []SharedItem{}}
		if chatvm.Runs(c.Docker.Tier) {
			l.State = "missing"
			for _, s := range e.sharedOf(m.ID) {
				l.Items = append(l.Items, s)
				l.Bytes += s.Disk
				if s.Kind == "docker-image" {
					l.State = imageState(s.State)
				}
			}
		}
		lines = append(lines, l)
	}
	sort.SliceStable(lines, func(i, j int) bool {
		return lines[i].MachineID == store.LocalMachine && lines[j].MachineID != store.LocalMachine
	})
	if lines == nil {
		lines = []SetupMachineLine{}
	}
	return map[string]any{"docker": map[string]any{"keep": e.ResourceSettings().DockerKeep, "machines": lines}, "android": e.androidSetup(),
		"browser": e.browserSetup()}
}

// SetupAhead sets the kind up on every machine that can run it (or those named).
func (e *Engine) SetupAhead(kind string, machines []string) ([]string, error) {
	if kind == KindAndroid {
		return e.setupAheadAndroid(machines, nil)
	}
	if kind == KindBrowser {
		return e.setupAheadBrowser(machines)
	}
	if kind != KindDocker {
		return nil, fmt.Errorf("unknown kind %q", kind)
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
		if c := e.capabilityOf(m.ID); c.Docker == nil || !chatvm.Runs(c.Docker.Tier) {
			continue
		}
		if err := e.prepareOn(m.ID, kind); err == nil {
			started = append(started, m.ID)
		}
	}
	return started, nil
}

// ---------- notices ----------

// capabilityChanged records a machine's capability; a lost one makes an inbox notice when
// it's something the user can fix (once per machine and cause), a regained one takes it
// back.
func (e *Engine) capabilityChanged(machineID string, c Capability) {
	e.res.mu.Lock()
	mr := e.res.get(machineID)
	prev := mr.cap
	mr.cap.Docker = c.Docker
	e.res.mu.Unlock()
	if c.Docker == nil {
		return
	}
	if prev.Docker != nil && prev.Docker.Tier != c.Docker.Tier { // (the agents' Docker line names it; a first word after a restart is no change)
		e.reloadMachineAgents(machineID, dockerOn)
	}
	if machineID == store.LocalMachine && (prev.Docker == nil || prev.Docker.Tier != c.Docker.Tier) {
		// (this server's image cache holds registry logins only while its chats' Docker runs in VMs: registrylogins.go)
		e.goBG(func() { e.syncRegistryLogins(store.LocalMachine) })
	}
	if chatvm.Runs(c.Docker.Tier) {
		e.clearResourceNotices(machineID, KindDocker, "")
		return
	}
	if c.Docker.Fix != "" && (prev.Docker == nil || prev.Docker.Reason != c.Docker.Reason) {
		e.resourceNotice(machineID, KindDocker, "capability", "Docker for agents can't run on "+cmp.Or(e.machineName(machineID), machineID), c.Docker.Reason)
	}
}

// preparationFailed: a preparation that failed three times in a row makes a notice.
func (e *Engine) preparationFailed(machineID string, err error) {
	key := "resfail:" + machineID
	n, _ := e.prepFails.LoadOrStore(key, new(atomic.Int32))
	if p := n.(*atomic.Int32); p.Add(1) >= 3 { // (reports and preparations count from their own goroutines)
		p.Store(0)
		e.resourceNotice(machineID, KindDocker, "prepare", "Docker for agents couldn't be prepared on "+cmp.Or(e.machineName(machineID), machineID), clip(err.Error(), 300))
	}
}

func noticeKey(machineID, kind, cause string) string {
	return "resnotice:" + machineID + ":" + kind + ":" + cause
}

// resourceNotice puts one notice per machine, kind and cause in the inbox (kind
// "resource", no chat).
func (e *Engine) resourceNotice(machineID, kind, cause, title, text string) {
	key := noticeKey(machineID, kind, cause)
	if id := e.st.Setting(key); id != "" {
		if it, err := e.st.InboxItem(id); err == nil && it.Answered == 0 {
			return
		}
	}
	body, _ := json.Marshal(map[string]string{"action": "resource_notice", "machine_id": machineID, "kind": kind, "cause": cause, "title": title, "text": text})
	it := &store.InboxItem{Kind: "resource", Body: string(body)}
	if e.st.PutInbox(it) != nil {
		return
	}
	_ = e.st.SetSetting(key, it.ID)
	e.Emit("", "", "resource_notice", map[string]string{"id": it.ID, "machine_id": machineID, "kind": kind, "cause": cause, "title": title, "text": text}, false)
}

// clearResourceNotices takes a machine's notices of a kind (cause "": all of them) out of
// the inbox: the cause went.
func (e *Engine) clearResourceNotices(machineID, kind, cause string) {
	causes := []string{cause}
	if cause == "" {
		causes = []string{"capability", "prepare"}
	}
	for _, c := range causes {
		key := noticeKey(machineID, kind, c)
		id := e.st.Setting(key)
		if id == "" {
			continue
		}
		_ = e.st.SetSetting(key, "")
		if it, err := e.st.InboxItem(id); err == nil && it.Answered == 0 {
			if _, err := e.st.AnswerInbox(id, "resolved"); err == nil {
				e.Emit("", "", "inbox_resolved", map[string]string{"id": id}, true)
			}
		}
	}
}

// ---------- machines' reports ----------

// MachineResourceReport is what a machine reports (POST /machine/v1/resources): every
// resource it holds, its shared items and capability, and transcript notes since the last.
type MachineResourceReport struct {
	Resources  []Resource     `json:"resources"`
	Shared     []SharedItem   `json:"shared"`
	Capability Capability     `json:"capability"`
	Gone       []string       `json:"gone,omitempty"` // ids whose disk went
	Notes      []ResourceNote `json:"notes,omitempty"`
	Failed     []string       `json:"failed,omitempty"` // preparations that failed (their reasons)
	// FailedAndroid: the Android preparations that failed
	FailedAndroid []string `json:"failed_android,omitempty"`
	// FailedBrowser: the browser root's preparations that failed
	FailedBrowser []string `json:"failed_browser,omitempty"`
	Full          bool     `json:"full"` // the whole list (not only changes)
}

// ResourceNote is a transcript line a machine asks for.
type ResourceNote struct {
	ThreadID string `json:"thread_id"`
	Text     string `json:"text"`
	Kind     string `json:"kind,omitempty"` // "" docker
}

// machineResourceReport takes a machine's report: only its chats' resources are kept.
func (e *Engine) machineResourceReport(m *store.Machine, rep MachineResourceReport) {
	known := map[string]bool{}
	for _, r := range rep.Resources {
		t, err := e.st.Thread(r.ThreadID)
		if err != nil || !slices.Contains(resourceKinds, r.Kind) || r.ID != ResourceID(r.ThreadID, r.Kind) || e.homeMachine(t) != m.ID {
			continue // (only its own chats': a chat that moved away is forgotten there)
		}
		if !tidyResource(&r) {
			continue
		}
		if r.Kind != KindBrowser {
			r.Browser = nil
		}
		if r.Kind == KindBrowser {
			r.Detail, r.Device = nil, nil
			tidyBrowserDetail(&r, e.viewersOf(r.ThreadID, KindBrowser), e.browserControlOf(r.ThreadID))
			e.browserStops(&r)
		} else if r.Kind == KindAndroid {
			r.Detail = nil
			if r.Device != nil { // (who watches is known here, not there)
				d := *r.Device
				d.Name, d.Profile, d.Serial, d.Viewers = clip(d.Name, 40), clip(d.Profile, 20), clip(d.Serial, 40), e.viewers(r.ThreadID)
				d.API, d.Width, d.Height, d.Density = min(max(d.API, 0), 1000), min(max(d.Width, 0), 16384), min(max(d.Height, 0), 16384), min(max(d.Density, 0), 2000)
				d.BootMs = min(max(d.BootMs, 0), int64(time.Hour/time.Millisecond))
				r.Device = &d
			}
		} else {
			r.Device = nil
		}
		r.MachineID, r.Machine, r.ProjectID = m.ID, m.Name, t.ProjectID
		known[r.ID] = true
		e.androidStillOff(m.ID, r)
		e.browserStillOff(m.ID, r)
		e.res.mu.Lock()
		prev, had := e.res.get(m.ID).res[r.ID]
		e.res.mu.Unlock()
		if !had || !sameRes(prev, r) {
			e.resourceChanged(m.ID, r)
		} else {
			e.res.mu.Lock()
			e.res.get(m.ID).res[r.ID] = r
			e.res.mu.Unlock()
		}
	}
	var gone []string
	e.res.mu.Lock()
	mr := e.res.get(m.ID)
	mr.at = time.Now()
	if rep.Full {
		for id := range mr.res {
			if !known[id] {
				gone = append(gone, id)
			}
		}
	}
	for _, id := range rep.Gone { // (only what this machine had: it can't speak for other chats)
		if _, had := mr.res[id]; had && !slices.Contains(gone, id) {
			gone = append(gone, id)
		}
	}
	rep.Shared = tidyShared(rep.Shared, m)
	for i := range rep.Shared { // (the android kinds' fields)
		if len(rep.Shared[i].Profiles) > 8 {
			rep.Shared[i].Profiles = rep.Shared[i].Profiles[:8]
		}
		for j, p := range rep.Shared[i].Profiles {
			rep.Shared[i].Profiles[j] = clip(p, 20)
		}
	}
	for _, s := range rep.Shared {
		if s.Kind == "docker-image" && s.State == "ready" { // (prepared: its failures in a row start over)
			e.prepFails.Delete("resfail:" + m.ID)
		}
	}
	sharedChanged := !slices.EqualFunc(mr.shared, rep.Shared, func(a, b SharedItem) bool {
		return a.ID == b.ID && a.State == b.State && a.Disk == b.Disk && (a.Progress == nil) == (b.Progress == nil) && (a.Progress == nil || a.Progress.Text == b.Progress.Text)
	})
	var removed []SharedItem // (gone from its list: the apps drop them)
	for _, old := range mr.shared {
		if !slices.ContainsFunc(rep.Shared, func(s SharedItem) bool { return s.ID == old.ID }) {
			old.State, old.Progress = "removed", nil
			removed = append(removed, old)
		}
	}
	mr.shared = rep.Shared
	e.res.mu.Unlock()
	for _, s := range removed {
		e.Emit("", "", "resource_shared", s, true)
	}
	for _, id := range gone {
		e.resourceGone(m.ID, id)
	}
	if sharedChanged {
		for _, s := range rep.Shared {
			e.Emit("", "", "resource_shared", s, true)
		}
	}
	if rep.Capability.Docker != nil {
		e.capabilityChanged(m.ID, tidyCapability(rep.Capability))
	}
	if a := rep.Capability.Android; a != nil {
		e.androidCapabilityChanged(m.ID, tidyAndroidCapability(*a))
	}
	if b := rep.Capability.Browser; b != nil {
		e.browserCapabilityChanged(m.ID, tidyBrowserCapability(*b))
	}
	for _, n := range rep.Notes {
		if t, err := e.st.Thread(n.ThreadID); err == nil && e.homeMachine(t) == m.ID {
			if n.Kind == KindAndroid {
				e.deviceNote(n.ThreadID, clip(n.Text, 500))
			} else if n.Kind == KindBrowser {
				e.browserNote(n.ThreadID, clip(n.Text, 500))
			} else {
				e.resourceNote(n.ThreadID, n.Text)
			}
		}
	}
	for _, f := range rep.Failed {
		e.preparationFailed(m.ID, errors.New(f))
	}
	for _, f := range rep.FailedAndroid {
		e.preparationFailedKind(m.ID, KindAndroid, errors.New(clip(f, 300)))
	}
	for _, f := range rep.FailedBrowser {
		e.browserPrepareFailed(m.ID, errors.New(clip(f, 300)))
	}
}

func sameRes(a, b Resource) bool {
	a.Now, b.Now, a.Stale, b.Stale = 0, 0, false, false
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// machineGoneResources drops what a removed machine reported.
func (e *Engine) machineGoneResources(machineID string) {
	e.res.mu.Lock()
	mr := e.res.m[machineID]
	delete(e.res.m, machineID)
	e.res.mu.Unlock()
	if mr == nil {
		return
	}
	for id := range mr.res {
		thread, kind, _ := strings.Cut(id, "/")
		e.Emit(mr.res[id].ProjectID, thread, "resource_gone", map[string]string{"id": id, "kind": kind, "thread_id": thread, "machine_id": machineID}, true)
		if mr.res[id].State != ResStopped {
			e.summaryChanged(thread)
		}
	}
}

// stopChatResources stops a chat's resources wherever they run (its disks kept).
func (e *Engine) stopChatResources(thread, by string) {
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
	defer cancel()
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.ThreadID == thread && r.State != ResStopped && r.State != ResFailed }) {
		var err error
		if r.MachineID == store.LocalMachine {
			err = e.localStop(ctx, thread, r.Kind, by, "")
		} else {
			err = e.command(ctx, r.MachineID, "resource", map[string]string{"thread_id": thread, "kind": r.Kind, "action": "stop", "by": by})
		}
		if err != nil {
			log.Printf("chat %s: stopping its %s: %v", thread, r.Kind, err)
		}
	}
}

// freeChatResources frees a chat's resources' disks wherever they are (a workspace kept for
// its unsaved work doesn't keep them: they hold nothing the repositories need).
func (e *Engine) freeChatResources(thread string) {
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
	defer cancel()
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.ThreadID == thread }) {
		var err error
		if r.MachineID == store.LocalMachine {
			err = e.localForget(ctx, thread, r.Kind)
		} else {
			err = e.command(ctx, r.MachineID, "resource", map[string]string{"thread_id": thread, "kind": r.Kind, "action": "forget"})
		}
		if err != nil {
			log.Printf("chat %s: freeing its %s: %v", thread, r.Kind, err)
		}
	}
}

// ---------- the storage view ----------

// StorageResource is a resource's disk, or a shared item, in a machine's storage report.
type StorageResource struct {
	ID       string      `json:"id"`        // resource_disk: <chat>/<kind>; resource_shared: the item's id
	Clean    string      `json:"clean"`     // its clean-up kind: resource_disk | resource_shared
	Kind     string      `json:"kind"`      // docker | docker-image | docker-cache
	ThreadID string      `json:"thread_id"` // (resource_disk)
	Title    string      `json:"title"`
	Project  string      `json:"project"`
	State    string      `json:"state"` // a chat's: running | stopped | done | archived | unknown; an item's: ready | preparing
	Size     int64       `json:"size"`
	Option   CleanOption `json:"clean_option"`
}

func (e *Engine) storageResources(mid string) []StorageResource {
	out := []StorageResource{}
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.MachineID == mid }) {
		it := StorageResource{ID: r.ID, Clean: "resource_disk", Kind: r.Kind, ThreadID: r.ThreadID, Project: r.ProjectID, Size: r.Disk.Own, State: "unknown"}
		if t, err := e.st.Thread(r.ThreadID); err == nil {
			it.Title, it.State = t.Title, "stopped"
			switch {
			case t.DoneBy != "":
				it.State = "done"
			case t.Archived:
				it.State = "archived"
			}
		}
		switch {
		case r.State != ResStopped && r.State != ResFailed && r.Kind == KindBrowser:
			it.State, it.Option = "running", cleanNo("its browser runs: stop it first")
		case r.State != ResStopped && r.State != ResFailed && r.Kind == KindAndroid:
			it.State, it.Option = "running", cleanNo("its Android device runs: stop it first")
		case r.State != ResStopped && r.State != ResFailed:
			it.State, it.Option = "running", cleanNo("its Docker runs: stop it first")
		case r.Kind == KindBrowser:
			it.Option = cleanOK("Free? Its browser's profile (sign-ins, site data), downloads and uploads go")
		case r.Kind == KindAndroid:
			it.Option = cleanOK("Free? The apps and data on its Android device go")
		default:
			it.Option = cleanOK("Free? Its images, containers and volumes go")
		}
		out = append(out, it)
	}
	for _, s := range e.sharedOf(mid) {
		it := StorageResource{ID: s.ID, Clean: "resource_shared", Kind: s.Kind, Title: "Docker for agents' VM image", State: s.State, Size: s.Disk}
		switch {
		case s.Kind == "browser-root":
			it.Title = "Agents' browser (Chrome " + s.Chrome + ")"
			if s.UsedBy > 0 || s.State == "preparing" {
				it.Option = cleanNo("a browser runs from it")
			} else {
				it.Option = cleanOK("Remove? Built again on next use (minutes)")
			}
		case s.Kind == "android-emulator":
			it.Title = "The Android emulator"
			if s.UsedBy > 0 || s.State == "preparing" {
				it.Option = cleanNo("an Android device runs")
			} else {
				it.Option = cleanOK("Remove? Downloaded again on next use, with the Android versions")
			}
		case s.Kind == "android-system":
			it.Title = androidVersionTitle(s.API)
			if s.UsedBy > 0 || s.State == "preparing" {
				it.Option = cleanNo("an Android device runs from it")
			} else {
				it.Option = cleanOK("Remove? Downloaded and set up again on next use (minutes); stopped devices on it are freed")
			}
		case s.Kind == "docker-cache": // (removable while VMs run: their images are on their own disks)
			it.Title, it.Option = "Docker for agents' registry cache", cleanOK("Empty it? Images are pulled from their registries again when next needed")
		case s.UsedBy > 0 || s.State == "preparing":
			it.Option = cleanNo("a chat's Docker runs from it")
		default:
			it.Option = cleanOK("Remove? Built again on next use (minutes)")
		}
		out = append(out, it)
	}
	return out
}

// cleanResource is the storage view's clean-up of a resource's disk or a shared item.
func (e *Engine) cleanResource(ctx context.Context, mid, kind, id string) (*CleanResult, error) {
	for _, it := range e.storageResources(mid) {
		if it.Clean != kind || it.ID != id {
			continue
		}
		if !it.Option.ok() {
			return nil, &CleanRefused{it.Option.refusal()}
		}
		var err error
		if kind == "resource_disk" {
			thread, rkind, _ := strings.Cut(id, "/")
			err = e.FreeResource(ctx, thread, rkind)
		} else {
			err = e.RemoveShared(mid, id)
		}
		if errors.Is(err, ErrResourceRunning) {
			return nil, &CleanRefused{"it runs: stop it first"}
		}
		if err != nil {
			return nil, err
		}
		return &CleanResult{Freed: it.Size, Done: "freed " + HumanBytes(it.Size)}, nil
	}
	return nil, &CleanRefused{"it isn't on this machine any more"}
}

// dockerPreamble is the agent's line about Docker for agents ("" when it has none: its
// project has it off, or its container started without it and hasn't started again).
func (e *Engine) dockerPreamble(p *store.Project, t *store.Thread) string {
	host := e.resourceChat(t)
	if !dockerOn(p) || host == nil {
		return ""
	}
	if v, ok := e.dockerChats.Load(host.ID); ok && !v.(bool) {
		return ""
	}
	if c := e.dockerKnown(e.chatMachine(host)); c != nil {
		switch {
		case c.Tier == chatvm.TierCompose:
			return composePreamble
		case !chatvm.Runs(c.Tier): // (the docker command says the same, with the same reason: chatvm's ensure)
			return "- Docker: none on this machine (" + oneLine(c.Reason, 200) + "): the `docker` command only says so. " +
				"Don't install Docker or start a daemon of your own; if a task needs Docker, tell the user" + dockerOffer(c) + ".\n"
		}
	}
	cpu := ""
	if e.machineArch(e.chatMachine(host)) == "arm64" {
		cpu = "It is arm64: an image made only for x86-64 fails with \"exec format error\"; use one that has arm64 too. "
	}
	return "- Docker: `docker`, `docker compose` and `docker buildx` work, in a small VM of your own (started by your first " +
		"docker command: seconds, or a few minutes the first time on a machine; stopped 10 minutes after your turn ends with no docker command, running containers included: start them again when you need them; its images and volumes kept, and freed after a day stopped). " +
		"`/work` is shared with it at the same path, so `-v /work/...` binds work. Its containers reach the network only as you do " +
		"(the proxy is set in them). Ports they publish (`-p 8080:80`) are reachable from your shell at `localhost:<port>` while they run. " +
		cpu + cachePreamble + "\n"
}

// chatMachine is the machine a chat runs on: its container's while it has one, else where it
// last ran (this server's computer for a chat that never ran).
func (e *Engine) chatMachine(t *store.Thread) string {
	if rt := e.liveRuntime(t.ID); rt != nil && rt.machine != "" {
		return rt.machine
	}
	return cmp.Or(t.MachineID, store.LocalMachine)
}

// reloadMachineAgents rewrites the instructions of the agents running on a machine whose
// tier for Docker or Android devices changed (their lines say what it runs, or why not), in
// the projects that have that switch on (on: dockerOn or androidOn).
func (e *Engine) reloadMachineAgents(machineID string, on func(*store.Project) bool) {
	e.goBG(func() {
		e.ReloadAgents(func(t *store.Thread) bool {
			rt := e.liveRuntime(t.ID)
			if rt == nil || cmp.Or(rt.machine, store.LocalMachine) != machineID {
				return false
			}
			p, err := e.st.Project(t.ProjectID)
			return err == nil && on(p)
		})
	})
}

// dockerKnown is what a machine said of Docker for agents (nil: a pool machine that hasn't
// said yet, which isn't counted out: the agent's line changes at its next turn once it has).
func (e *Engine) dockerKnown(machineID string) *DockerCapability {
	if machineID != store.LocalMachine {
		e.res.mu.Lock()
		mr := e.res.m[machineID]
		known := mr != nil && mr.cap.Docker != nil
		e.res.mu.Unlock()
		if !known {
			return nil
		}
	}
	return e.dockerCapabilityOf(machineID).Docker
}

// dockerOffer is what the user can do about a machine without Docker for agents, in the
// agent's line ("" when nothing on the machine fixes it).
func dockerOffer(c *DockerCapability) string {
	switch {
	case c.Offer == chatvm.TierCompose:
		return " (they can turn on Docker without a VM for this machine in Settings → Machines)"
	case c.Fix == "kvm" || c.Fix == "packages":
		return " (Settings → Machines shows the command that fixes it)"
	}
	return ""
}

// cachePreamble is the Docker line's part on the registry cache, for runtimes inside the
// containers (registryconfig.go writes the files it names).
const cachePreamble = "Pulls go through this machine's image cache; k3d, kind or BuildKit in a container use it when told " +
	"(`$SB_REGISTRY_MIRROR`; ready-made settings and commands in `/sb/docker/registry/README.md`)."

// composePreamble is the Docker line of an agent whose chat runs on a machine in the compose
// tier (no KVM; its owner turned on Docker without a VM), with that tier's limits.
const composePreamble = "- Docker: `docker`, `docker compose` and `docker buildx` work, in a Docker engine of your own on this machine " +
	"without a VM (it has no KVM; its owner turned on Docker without a VM: weaker isolation than a VM). It starts with your first " +
	"docker command (seconds, or a minute or two the first time on a machine) and stops 10 minutes after your turn ends with no docker command, running containers included (start them again when you need them); its images and volumes are kept, and freed after a day stopped. " +
	"`/work` is shared with it at the same path, so `-v /work/...` binds work. Its containers reach the network only as you do " +
	"(the proxy is set in them). Ports they publish (`-p 8080:80`) are reachable from your shell at `localhost:<port>` while they run. " +
	"Its limits: a container's own memory limit (`-m`, `mem_limit`) isn't applied (the engine's memory as a whole is limited); " +
	"no AppArmor profile; `--privileged` and `--network host` stay inside the engine's user namespace (no root on the machine); " +
	"no disk quota, so remove images and volumes you no longer need. " + cachePreamble + "\n"

// DockerSwitched follows a project's Docker for agents switch. Off: its chats' sockets go and
// their VMs stop (disks kept until the chats are done), and the agents' instructions lose the
// line at their next turn. On: each chat gets it at its container's next start.
func (e *Engine) DockerSwitched(p *store.Project) {
	if !dockerOn(p) {
		e.goBG(func() { e.dockerOff(p) })
	}
	e.goBG(e.syncAllRegistryLogins) // (the project's registry logins go where its chats have Docker, and only there)
}

func (e *Engine) dockerOff(p *store.Project) {
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
	defer cancel()
	e.mu.Lock()
	live := map[string]string{} // chat -> machine
	for id, rt := range e.rts {
		live[id] = rt.machine
	}
	e.mu.Unlock()
	// (machines in parallel, after this server's own: one that doesn't answer waits out the
	// minute without holding up the rest)
	off := e.newSwitchedOff(p.ID, KindDocker)
	remote := map[string][]string{} // machine -> its running chats
	for id, machine := range live {
		t, err := e.st.Thread(id)
		if err != nil || t.ProjectID != p.ID {
			continue
		}
		e.dockerChats.Store(id, false)
		if machine != store.LocalMachine {
			remote[machine] = append(remote[machine], id)
		} else if e.vms != nil {
			e.vms.DetachWhy(ctx, id, ByUser, chatvm.SwitchedOffReason)
			off.detached.Store(id, true)
		}
	}
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.ProjectID == p.ID && r.MachineID != store.LocalMachine }) {
		if _, ok := remote[r.MachineID]; !ok {
			remote[r.MachineID] = nil
		}
	}
	if _, err := e.stopAll(ctx, p.ID, store.LocalMachine, KindDocker, offNote, chatvm.WhySwitchedOff, off.tell); err != nil { // (chats not running: their VMs too)
		log.Printf("project %s: stopping its Docker: %v", p.ID, err)
	}
	var wg sync.WaitGroup
	for machine, ids := range remote {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, id := range ids {
				if err := e.command(ctx, machine, "resource", map[string]string{"thread_id": id, "kind": KindDocker, "action": "detach", "why": chatvm.WhySwitchedOff}); err != nil {
					log.Printf("chat %s: turning its Docker off: %v", id, err)
					return // (its other chats would wait the same; the machine's next reconnect detaches them)
				}
				off.detached.Store(id, true)
			}
			if _, err := e.stopAll(ctx, p.ID, machine, KindDocker, offNote, chatvm.WhySwitchedOff, off.tell); err != nil {
				log.Printf("project %s: stopping its Docker on %s: %v", p.ID, machine, err)
			}
		}()
	}
	e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID })
	wg.Wait()
	e.finishSwitchedOff(off, offNote)
}
