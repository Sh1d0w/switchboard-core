package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The control plane's side of a machine's storage (storage.go): it asks the machine for its
// scan (or makes its own), adds what only it knows (project names, chat titles and states,
// which chats still hold a workspace there) and decides which clean-ups each item offers and
// why not. A clean-up is checked again here against the store as it is now, then where it
// runs (the machine takes the same locks and in-use checks as its gc).

// StorageReport is GET /api/v1/machines/{id}/storage.
type StorageReport struct {
	Taken         string            `json:"taken"`
	Partial       bool              `json:"partial"`
	Disk          StorageDisk       `json:"disk"`
	Totals        StorageTotals     `json:"totals"`
	Images        []StorageImage    `json:"images"`
	BuildCache    StorageBuildCache `json:"build_cache"`
	Projects      []StorageProject  `json:"projects"`
	Chats         []StorageChat     `json:"chats"`
	Other         []StorageOther    `json:"other"`
	ForeignImages []StorageForeign  `json:"foreign_images"`
	// Resources (additive): Docker for agents' disks here, from the resource lists
	// (resources.go): each chat's (clean-up kind resource_disk) and the VM image
	// (resource_shared)
	Resources []StorageResource `json:"resources"`
}

type StorageTotals struct {
	Images     int64 `json:"images"`
	BuildCache int64 `json:"build_cache"`
	Projects   int64 `json:"projects"`
	Chats      int64 `json:"chats"`
	Other      int64 `json:"other"`
	// Reclaimable: what the offered clean-ups free together, but for what chats start from
	// (current images, package caches); Tidy (additive): what Tidy now frees, about
	Reclaimable int64 `json:"reclaimable"`
	Tidy        int64 `json:"tidy"`
	Resources   int64 `json:"resources"` // (additive: also in none of the others)
}

// CleanOption is whether an item's clean-up is offered: what it means (note), or why not.
type CleanOption struct {
	OK     bool   `json:"ok"`
	Note   string `json:"note,omitempty"`
	WhyNot string `json:"why_not,omitempty"`
}

func cleanOK(note string) CleanOption  { return CleanOption{OK: true, Note: note} }
func cleanNo(why string) CleanOption   { return CleanOption{WhyNot: why} }
func (c CleanOption) ok() bool         { return c.OK }
func (c *CleanOption) refusal() string { return firstNonEmpty(c.WhyNot, "not offered") }

type StorageImage struct {
	ID          string   `json:"id"`
	Names       []string `json:"names"`
	Project     string   `json:"project"`
	ProjectName string   `json:"project_name"`
	Kind        string   `json:"kind"`
	Current     bool     `json:"current"`
	// CurrentUnknown (additive): whether it's current can't be told now (shown as unknown, not
	// "earlier"; no clean-up)
	CurrentUnknown bool `json:"current_unknown,omitempty"`
	// Pulled (additive): pulled from the control plane's registry, not built here
	Pulled  bool        `json:"pulled"`
	InUse   bool        `json:"in_use"`
	Size    int64       `json:"size"`
	Unique  int64       `json:"unique"`
	Created string      `json:"created"`
	Clean   CleanOption `json:"clean"`
}

type ChatsHere struct {
	Running int `json:"running"`
	Held    int `json:"held"`  // finished or not, still holding a workspace here
	Freed   int `json:"freed"` // finished and freed: nothing of theirs needs to stay
}

type StorageProject struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Size       int64        `json:"size"`
	Parts      ProjectParts `json:"parts"`
	ChatsHere  ChatsHere    `json:"chats_here"`
	LastActive string       `json:"last_active"` // "" when no chat of it ran here
	Clean      CleanOption  `json:"clean"`
	CleanCache CleanOption  `json:"clean_cache"`
	Partial    bool         `json:"partial,omitempty"`
}

type StorageChat struct {
	ID         string      `json:"id"`
	Title      string      `json:"title"`
	Project    string      `json:"project"`
	State      string      `json:"state"` // running | idle | done | archived | deleted (additive: the chat is gone) | unknown
	Size       int64       `json:"size"`
	Parts      ChatParts   `json:"parts"`
	CleanCache CleanOption `json:"clean_cache"`
	Partial    bool        `json:"partial,omitempty"`
}

// ErrMachineOutdated: the machine runs a Switchboard from before storage reports (the API
// answers 409: update it).
var ErrMachineOutdated = errors.New("update this machine to see its storage: it runs an older Switchboard")

// CleanRefused is a clean-up refused, with why (the API answers 409).
type CleanRefused struct{ Why string }

func (c *CleanRefused) Error() string { return c.Why }

// CleanRefusedPrefix marks a machine's refusal of a clean-up (as opposed to a failure) in its
// answer.
const CleanRefusedPrefix = "refused: "

// ---------- reading ----------

// storageFresh: a scan this recent is shared (a scan walks every file Switchboard keeps there).
const storageFresh = 60 * time.Second

type storageRead struct {
	mu    sync.Mutex
	s     *StorageScan
	err   error
	at    time.Time
	done  chan struct{}
	stale bool // forgotten while a scan was under way: the next asks again
}

// MachineStorage is a machine's storage report (one scan at a time per machine, kept a
// minute unless refresh; the chats' and projects' states are read now).
func (e *Engine) MachineStorage(ctx context.Context, id string, refresh bool) (*StorageReport, error) {
	if _, err := e.st.Machine(id); err != nil {
		return nil, err
	}
	if refresh {
		e.forgetStorage(id)
	}
	s, err := e.storageScan(ctx, id)
	if err != nil {
		return nil, err
	}
	rep := e.storageReport(id, s)
	rep.Resources = e.storageResources(id)
	for _, r := range rep.Resources {
		rep.Totals.Resources += r.Size
	}
	now := time.Now()
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.MachineID == id }) {
		if r.State == ResStopped || r.State == ResFailed { // (each offered: Free disk)
			rep.Totals.Reclaimable += r.Disk.Own
		}
		if ok, _ := e.diskTidyable(r, now, false); ok {
			rep.Totals.Tidy += r.Disk.Own
		}
	}
	return rep, nil
}

func (e *Engine) storageScan(ctx context.Context, id string) (*StorageScan, error) {
	v, _ := e.storageReads.LoadOrStore(id, &storageRead{})
	r := v.(*storageRead)
	r.mu.Lock()
	fresh := storageFresh
	if r.err != nil {
		fresh = 5 * time.Second
	}
	if r.done == nil && !r.at.IsZero() && time.Since(r.at) < fresh {
		defer r.mu.Unlock()
		return r.s, r.err
	}
	if r.done == nil {
		r.done, r.stale = make(chan struct{}), false
		done := r.done
		if !e.goBG(func() {
			s, err := e.readStorage(id)
			r.mu.Lock()
			r.s, r.err, r.at, r.done = s, err, time.Now(), nil
			if r.stale {
				r.at = time.Time{}
			}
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
	return r.s, r.err
}

// forgetStorage drops a machine's kept scan (a clean-up changed it).
func (e *Engine) forgetStorage(id string) {
	if v, ok := e.storageReads.Load(id); ok {
		r := v.(*storageRead)
		r.mu.Lock()
		r.at = time.Time{}
		if r.done != nil {
			r.stale = true
		}
		r.mu.Unlock()
	}
}

func (e *Engine) readStorage(id string) (*StorageScan, error) {
	if id == store.LocalMachine {
		ctx, cancel := context.WithTimeout(e.bgCtx, 2*time.Minute)
		defer cancel()
		s, err := CollectStorage(ctx, e.localStorageOpts(ctx))
		if err != nil {
			return nil, unavailable(err.Error())
		}
		e.noteDisk(id, s.Disk.Free, s.Disk.Total)
		return s, nil
	}
	if !e.machineOnline(id) {
		return nil, unavailable(e.offlineWhy(id))
	}
	// (the machine's walk has a 40 s budget, Docker's sizes up to a minute)
	ctx, cancel := context.WithTimeout(e.bgCtx, 2*time.Minute)
	defer cancel()
	data, err := e.commandData(ctx, id, "storage", struct{}{})
	switch {
	case err == nil:
	case strings.Contains(err.Error(), `unknown command "storage"`):
		return nil, ErrMachineOutdated
	case ctx.Err() != nil:
		return nil, unavailable("the machine is offline or busy: it didn't answer within two minutes")
	default:
		return nil, unavailable(err.Error())
	}
	var s StorageScan
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("the machine sent an unreadable answer")
	}
	s.tidy()
	e.noteDisk(id, s.Disk.Free, s.Disk.Total)
	return &s, nil
}

// localStorageOpts: the control plane's own storage, its projects' current images and the
// files only it keeps (the registry, attachments).
func (e *Engine) localStorageOpts(ctx context.Context) StorageOpts {
	o := StorageOpts{DataDir: e.cfg.DataDir, BaseTag: e.images.BaseTag(), Host: e.hostLabel(), Current: map[string]string{}, ControlPlane: true,
		Other: []string{"assets", "registry", "blobs", "tmp", "update"}, Budget: 40 * time.Second}
	baseID := imageID(ctx, o.BaseTag)
	o.CurrentUnknown = baseID == "" // (each project's current tag hashes the base's id: without it, unknown, not "earlier")
	if ps, err := e.st.Projects(); err == nil && baseID != "" {
		for i := range ps {
			if tag, ok := e.projectImageTag(&ps[i], baseID); ok && tag != "" {
				o.Current[ps[i].ID] = tag
			}
		}
	}
	return o
}

// tidy bounds what a machine sent before it's shown or acted on.
func (s *StorageScan) tidy() {
	s.Images = s.Images[:min(len(s.Images), 500)]
	s.Images = slices.DeleteFunc(s.Images, func(im ScanImage) bool {
		return !imageIDRe.MatchString(im.ID) || (im.Kind != "base" && im.Kind != "project") ||
			(im.Kind == "project" && !storageIDRe.MatchString(im.Project))
	})
	for i := range s.Images {
		im := &s.Images[i]
		im.Names = im.Names[:min(len(im.Names), 20)]
		for j := range im.Names {
			im.Names[j] = clip(im.Names[j], 300)
		}
		im.Size, im.Unique, im.Containers = max(0, im.Size), max(0, min(im.Unique, max(0, im.Size))), max(0, im.Containers)
		im.Created = clip(im.Created, 40)
	}
	s.Projects = slices.DeleteFunc(s.Projects[:min(len(s.Projects), 2000)], func(p ScanProject) bool { return !storageIDRe.MatchString(p.ID) })
	s.Chats = slices.DeleteFunc(s.Chats[:min(len(s.Chats), 5000)], func(c ScanChat) bool { return !storageIDRe.MatchString(c.ID) })
	s.Other = s.Other[:min(len(s.Other), 20)]
	for i := range s.Other {
		s.Other[i].Name = clip(s.Other[i].Name, 40)
	}
	s.Foreign = s.Foreign[:min(len(s.Foreign), 500)]
	for i := range s.Foreign {
		f := &s.Foreign[i]
		f.Names = f.Names[:min(len(f.Names), 10)]
		for j := range f.Names {
			f.Names[j] = clip(f.Names[j], 300)
		}
	}
	s.Running = slices.DeleteFunc(s.Running[:min(len(s.Running), 5000)], func(id string) bool { return !storageIDRe.MatchString(id) })
	s.Busy = slices.DeleteFunc(s.Busy[:min(len(s.Busy), 5000)], func(id string) bool { return !storageIDRe.MatchString(id) })
	s.Disk.Path = clip(s.Disk.Path, 300)
	s.Disk.Used, s.Disk.Free = min(s.Disk.Used, s.Disk.Total), min(s.Disk.Free, s.Disk.Total)
}

// ---------- the report ----------

// storageReport joins a scan with the store as it is now.
func (e *Engine) storageReport(mid string, s *StorageScan) *StorageReport {
	local := mid == store.LocalMachine
	threads, _ := e.st.Threads("")
	projects, _ := e.st.Projects()
	names := map[string]string{}
	for _, p := range projects {
		names[p.ID] = p.Name
	}
	byID := map[string]*store.Thread{}
	for i := range threads {
		byID[threads[i].ID] = &threads[i]
	}
	running := map[string]bool{}
	for _, id := range s.Running {
		running[id] = true
	}
	busy := map[string]bool{}
	for _, id := range s.Busy {
		busy[id] = true
	}
	isRunning := func(t *store.Thread) bool {
		if running[t.ID] {
			return true
		}
		if rt := e.liveRuntime(t.ID); rt != nil && rt.machine == mid {
			return true
		}
		return false
	}
	pending := e.pendingOn(mid)
	keepThreads, keepProjects := gcKeep(mid, threads, e.machineKeeps, pending, time.Now()) // (what a remote Tidy keeps)
	gcKept := map[string]bool{}
	for _, id := range keepThreads {
		gcKept[id] = true
	}
	stats := map[string]*ChatsHere{}
	last := map[string]int64{}
	starting := map[string]bool{} // projects with a chat on its way here
	for i := range threads {
		t := &threads[i]
		if pending[t.ID] || (t.Status == "starting" && (t.MachineID == mid || local && t.MachineID == "")) {
			starting[t.ProjectID] = true
		}
		if t.MachineID != mid && !(local && t.MachineID == "") {
			continue
		}
		st := stats[t.ProjectID]
		if st == nil {
			st = &ChatsHere{}
			stats[t.ProjectID] = st
		}
		switch {
		case isRunning(t):
			st.Running++
		case e.machineKeeps(t):
			st.Held++
		default:
			st.Freed++
		}
		last[t.ProjectID] = max(last[t.ProjectID], t.Updated)
	}
	r := &StorageReport{Taken: time.UnixMilli(s.Taken).UTC().Format(time.RFC3339), Partial: s.Partial, Disk: s.Disk,
		Images: []StorageImage{}, Projects: []StorageProject{}, Chats: []StorageChat{}, Other: s.Other, ForeignImages: s.Foreign}
	if r.Other == nil {
		r.Other = []StorageOther{}
	}
	if r.ForeignImages == nil {
		r.ForeignImages = []StorageForeign{}
	}
	var shared int64
	projImages := map[string]bool{}
	for _, im := range s.Images {
		out := StorageImage{ID: im.ID, Names: im.Names, Project: im.Project, ProjectName: names[im.Project], Kind: im.Kind,
			Current: im.Current, CurrentUnknown: im.CurrentUnknown, Pulled: im.Pulled, InUse: im.Containers > 0, Size: im.Size, Unique: im.Unique, Created: im.Created}
		if out.Names == nil {
			out.Names = []string{}
		}
		if im.Project != "" && im.Own {
			projImages[im.Project] = true
		}
		why := ImageCleanRefusal(&im, local)
		if why == "" && im.Kind == "project" {
			if st := stats[im.Project]; st != nil && st.Running > 0 {
				why = "a chat of this project is running here"
			} else if starting[im.Project] || busy[im.Project] {
				why = "a chat of this project is starting here"
			}
		}
		switch {
		case why != "":
			out.Clean = cleanNo(why)
		case im.Kind == "base":
			out.Clean = cleanOK("an earlier version's base image: nothing here starts from it")
		case !im.Current:
			out.Clean = cleanOK("an earlier build: no chat starts from it now")
		case local:
			out.Clean = cleanOK("rebuilt next time a chat of it starts, here or on a machine (takes minutes)")
		case im.Pulled: // (pulled before machines built their own: the next start builds it here)
			out.Clean = cleanOK("built here next time a chat of it starts (takes minutes)")
		default:
			out.Clean = cleanOK("rebuilt next time a chat of it starts here (takes minutes)")
		}
		r.Images = append(r.Images, out)
		r.Totals.Images += im.Unique
		shared = max(shared, im.Size-im.Unique)
		// (not what chats start from here; a current image goes too where Tidy takes it: no
		// chat of its project runs here or is kept here)
		unused := im.Kind == "project" && (local && !e.projectRunsHere(im.Project) || !local && !keepProjects[im.Project])
		if out.Clean.OK && (!im.Current || unused) {
			r.Totals.Reclaimable += im.Unique
			r.Totals.Tidy += im.Unique
		}
	}
	r.Totals.Images += shared // (the layers they share, once: near enough)
	r.BuildCache = s.BuildCache
	bc := cleanNo("nothing to clear")
	switch {
	case s.BuildCache.Reclaimable > 0:
		bc = cleanOK("Switchboard's build steps only: images stay")
		r.Totals.Reclaimable += s.BuildCache.Reclaimable
		r.Totals.Tidy += s.BuildCache.Stale // (Tidy prunes what went unused a day)
	case s.BuildCache.Size > 0:
		bc = cleanNo("a build under way uses it")
	}
	r.BuildCache.Clean = &bc
	r.Totals.BuildCache = s.BuildCache.Size
	for _, p := range s.Projects {
		st := stats[p.ID]
		if st == nil {
			st = &ChatsHere{}
		}
		out := StorageProject{ID: p.ID, Name: names[p.ID], Size: p.Parts.total(), Parts: p.Parts, ChatsHere: *st, Partial: p.Partial}
		if l := last[p.ID]; l > 0 {
			out.LastActive = time.UnixMilli(l).UTC().Format(time.RFC3339)
		}
		switch {
		case local:
			out.Clean = cleanNo("the server's own copy: it holds the project's repositories and memory")
		case st.Running > 0:
			out.Clean = cleanNo("a chat of it is running here")
		case starting[p.ID] || busy[p.ID]:
			out.Clean = cleanNo("a chat of it is starting here")
		case st.Held == 1:
			out.Clean = cleanNo("a chat of it keeps its workspace here")
		case st.Held > 1:
			out.Clean = cleanNo(fmt.Sprintf("%d chats of it keep their workspaces here", st.Held))
		case projImages[p.ID]:
			out.Clean = cleanOK("its copy and image here go; both come back from the control plane when a chat of it next starts here")
		default:
			out.Clean = cleanOK("its copy here goes; it comes back from the control plane when a chat of it next starts here")
		}
		if p.Parts.Cache > 0 {
			out.CleanCache = cleanOK("package downloads come back as its chats need them")
		} else {
			out.CleanCache = cleanNo("the cache is empty")
		}
		if out.Clean.OK { // (its package cache isn't counted: its chats start from it)
			r.Totals.Reclaimable += out.Size - p.Parts.Cache
			if !keepProjects[p.ID] {
				r.Totals.Tidy += out.Size
			}
		}
		r.Totals.Projects += out.Size
		r.Projects = append(r.Projects, out)
	}
	orphan := map[string]bool{} // (a deleted chat's folder Tidy removes now: left orphanAfter)
	if local {
		for _, id := range e.orphanChatDirs(time.Now()) {
			orphan[id] = true
		}
	}
	for _, c := range s.Chats {
		out := StorageChat{ID: c.ID, Size: c.Parts.total(), Parts: c.Parts, Partial: c.Partial, State: "unknown"}
		t := byID[c.ID]
		if t != nil {
			out.Title, out.Project = clip(t.Title, 200), t.ProjectID
		}
		switch {
		case t != nil && isRunning(t):
			out.State = "running"
		case running[c.ID]:
			out.State = "running" // (a container the control plane doesn't know of)
		case t == nil:
			out.State = "deleted"
		case t.DoneBy != "" || t.Status == "done":
			out.State = "done"
		case t.Archived:
			out.State = "archived"
		default:
			out.State = "idle"
		}
		switch {
		case out.State == "running":
			out.CleanCache = cleanNo("the chat is running")
		case busy[c.ID] || pending[c.ID] || t != nil && t.Status == "starting":
			out.CleanCache = cleanNo("the chat is starting")
		case c.Parts.ScratchCache == 0:
			out.CleanCache = cleanNo("nothing to clear")
		default:
			out.CleanCache = cleanOK("motion and recording caches and stills: made again when needed; videos and recordings stay")
			r.Totals.Reclaimable += c.Parts.ScratchCache
		}
		if orphan[c.ID] || !local && out.State != "running" && !gcKept[c.ID] && !busy[c.ID] && !pending[c.ID] {
			r.Totals.Tidy += out.Size // (a copy no chat needs: Tidy removes it; diskfree.go, the machine's gc)
			if out.State == "deleted" {
				r.Totals.Reclaimable += out.Size - min(out.Size, c.Parts.ScratchCache)
			}
		}
		r.Totals.Chats += out.Size
		r.Chats = append(r.Chats, out)
	}
	for _, o := range r.Other {
		r.Totals.Other += o.Size
	}
	for _, p := range r.Projects {
		r.Partial = r.Partial || p.Partial
	}
	for _, c := range r.Chats {
		r.Partial = r.Partial || c.Partial
	}
	slices.SortStableFunc(r.Projects, func(a, b StorageProject) int { return int(b.Size>>10) - int(a.Size>>10) })
	slices.SortStableFunc(r.Chats, func(a, b StorageChat) int { return int(b.Size>>10) - int(a.Size>>10) })
	return r
}

// pendingOn: the chats just placed on a machine, still on their way there.
func (e *Engine) pendingOn(mid string) map[string]bool {
	out := map[string]bool{}
	e.place.mu.Lock()
	defer e.place.mu.Unlock()
	now := time.Now()
	for tid, r := range e.place.reserved {
		if r.machine == mid && r.pending(e, tid, now) {
			out[tid] = true
		}
	}
	return out
}

// ---------- clean-ups ----------

// CleanStorage runs one of the clean-ups a machine's storage report offers: kind is image (id:
// the image's id), project or project_cache (id: the project), chat_cache (id: the chat),
// build_cache or tidy (no id). It's checked against the report as it is now, then again
// where it runs.
func (e *Engine) CleanStorage(ctx context.Context, mid, kind, id string) (*CleanResult, error) {
	if _, err := e.st.Machine(mid); err != nil {
		return nil, err
	}
	switch kind {
	case "tidy", "build_cache": // (need no report: they work when a scan is slow or failing)
		return e.runClean(ctx, mid, kind, id)
	case "resource_disk", "resource_shared": // (resources.go: from the lists, not the scan)
		return e.cleanResource(ctx, mid, kind, id)
	case "image", "project", "project_cache", "chat_cache":
	default:
		return nil, fmt.Errorf("unknown clean-up %q", kind)
	}
	rep, err := e.MachineStorage(ctx, mid, false)
	if err != nil {
		return nil, err
	}
	var opt *CleanOption
	unique := map[string]int64{} // what an image frees: Docker frees its layers lazily, so it's the report's
	for _, im := range rep.Images {
		unique[im.ID] = im.Unique
	}
	project := ""
	switch kind {
	case "image":
		for i := range rep.Images {
			if im := &rep.Images[i]; im.ID == id {
				opt, project = &im.Clean, im.Project
			}
		}
	case "project", "project_cache":
		for i := range rep.Projects {
			if p := &rep.Projects[i]; p.ID == id {
				opt, project = &p.Clean, p.ID
				if kind == "project_cache" {
					opt = &p.CleanCache
				}
			}
		}
	case "chat_cache":
		for i := range rep.Chats {
			if c := &rep.Chats[i]; c.ID == id {
				opt = &c.CleanCache
			}
		}
	}
	if opt == nil {
		return nil, &CleanRefused{"it isn't on this machine any more"}
	}
	if !opt.ok() {
		return nil, &CleanRefused{opt.refusal()}
	}
	res, err := e.runClean(ctx, mid, kind, id)
	if err != nil {
		return nil, err
	}
	if len(res.RemovedImages) > 0 && project != "" { // placement: its image isn't there now
		_ = e.st.DeleteSettings("warm:" + mid + ":" + project)
	}
	var images int64 // (only the images it did remove)
	for _, rid := range res.RemovedImages {
		images += unique[rid]
	}
	res.Freed += images
	if kind == "image" && images > 0 {
		res.Done = fmt.Sprintf("%s (%s)", res.Done, HumanBytes(images))
	}
	return res, nil
}

// runClean runs a clean-up where the files are; the next read measures again.
func (e *Engine) runClean(ctx context.Context, mid, kind, id string) (*CleanResult, error) {
	defer e.forgetStorage(mid)
	var res *CleanResult
	var err error
	if mid == store.LocalMachine {
		res, err = e.cleanLocal(ctx, kind, id)
	} else {
		res, err = e.cleanRemote(ctx, mid, kind, id)
	}
	if err != nil {
		return nil, err
	}
	log.Printf("machine %s storage: %s", mid, res.Done)
	return res, nil
}

func (e *Engine) cleanRemote(ctx context.Context, mid, kind, id string) (*CleanResult, error) {
	payload := map[string]any{"kind": kind, "id": id}
	timeout := 3 * time.Minute
	if kind == "tidy" {
		threads, projects := e.gcKeepLists(mid)
		payload["threads"], payload["projects"] = threads, projects
		timeout = 10 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	data, err := e.commandData(cctx, mid, "clean", payload)
	switch {
	case err == nil:
	case errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil: // (it goes on there: the next read shows what it freed)
		return &CleanResult{Done: "still running on the machine: measure again in a few minutes to see what it freed"}, nil
	case strings.Contains(err.Error(), `unknown command "clean"`):
		return nil, ErrMachineOutdated
	case strings.HasPrefix(err.Error(), CleanRefusedPrefix):
		return nil, &CleanRefused{strings.TrimPrefix(err.Error(), CleanRefusedPrefix)}
	default:
		return nil, err
	}
	var res CleanResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("the machine sent an unreadable answer")
	}
	res.Freed = max(0, res.Freed)
	if kind == "tidy" { // (the machine's resource lists are the control plane's to act on: diskfree.go)
		disks := e.freeStoppedDisks(mid, false)
		res.Freed += ownOf(disks)
		if len(disks) > 0 {
			res.Done += "; " + disksDone(disks)
		}
	}
	res.Done = clip(res.Done, 500)
	return &res, nil
}

// cleanLocal runs a clean-up on the control plane's own storage.
func (e *Engine) cleanLocal(ctx context.Context, kind, id string) (*CleanResult, error) {
	cleaner := e.images.BaseTag()
	switch kind {
	case "image":
		im, err := FindImage(ctx, id, e.localStorageOpts(ctx))
		if err != nil {
			return nil, err
		}
		if why := ImageCleanRefusal(im, true); why != "" {
			return nil, &CleanRefused{why}
		}
		if im.Kind == "project" { // (not while it's being built, or a chat of it is on its way)
			l := e.images.lock("p:" + im.Project)
			l.Lock()
			defer l.Unlock()
			if threads, err := e.st.Threads(im.Project); err == nil {
				for _, t := range threads {
					if t.Status == "starting" {
						return nil, &CleanRefused{"a chat of this project is starting"}
					}
				}
			}
		}
		removed, err := RemoveImage(ctx, im)
		for _, n := range im.Names {
			e.forgetImageID(n)
		}
		if err != nil {
			return nil, err
		}
		return &CleanResult{Done: "removed the image " + firstNonEmpty(append(removed, im.ID)...), RemovedImages: []string{im.ID}}, nil
	case "project":
		return nil, &CleanRefused{"the server's own copy: it holds the project's repositories and memory"}
	case "project_cache":
		if _, err := e.st.Project(id); err != nil {
			return nil, err
		}
		n := cacheSize(filepath.Join(e.projectDir(id), "cache"))
		if err := e.ClearProjectCache(id); err != nil {
			return nil, err
		}
		return &CleanResult{Freed: n, Done: "emptied the project's package cache"}, nil
	case "chat_cache":
		if !storageIDRe.MatchString(id) {
			return nil, fmt.Errorf("bad chat id")
		}
		l := e.lock("start:" + id)
		if !l.TryLock() {
			return nil, &CleanRefused{"the chat is starting"}
		}
		defer l.Unlock()
		if e.liveRuntime(id) != nil || chatRunning(ctx, id, e.hostLabel(), filepath.Join(e.threadDir(id), "work")) {
			return nil, &CleanRefused{"the chat is running"}
		}
		n, err := CleanChatScratch(filepath.Join(e.threadDir(id), "work"), cleaner)
		if err != nil {
			return nil, err
		}
		return &CleanResult{Freed: n, Done: "cleared the chat's motion and recording caches"}, nil
	case "build_cache":
		n, err := PruneSwitchboardBuildCache(ctx)
		if err != nil {
			return nil, err
		}
		return &CleanResult{Freed: n, Done: "cleared Switchboard's build cache"}, nil
	case "tidy":
		root := DockerRoot(ctx)
		before := FreeBytes(e.cfg.DataDir, root)
		e.sweepImagesNow(ctx) // older images, the registry, the build cache, untagged leftovers
		e.sweepCaches()
		e.removeStrayContainers()
		disks := e.freeStoppedDisks(store.LocalMachine, false) // (diskfree.go)
		e.removeOrphanChatDirs()
		after := FreeBytes(e.cfg.DataDir, root)
		freed := int64(0)
		if after > before {
			freed = int64(after - before)
		}
		freed = max(freed, ownOf(disks)) // (a VM's disk may be on another filesystem)
		done := "tidied: earlier images, the build cache, oversized package caches"
		if len(disks) > 0 {
			done += "; " + disksDone(disks)
		}
		return &CleanResult{Freed: freed, Done: done}, nil
	}
	return nil, fmt.Errorf("unknown clean-up %q", kind)
}

// ---------- what a machine keeps ----------

// keepGrace: a project whose last chat on a machine was active this recently keeps its image
// and copy there, though none of its chats holds a workspace (its next chat there tomorrow
// doesn't fetch a 5 GB image again).
const keepGrace = 3 * 24 * time.Hour

// gcKeep is what a machine should still hold: the chats that keep their copy there
// (keeps: machineKeeps, which counts running ones), those on their way there (pending), and
// their projects; and the projects whose last chat there was active within keepGrace. A
// project whose chats there were all finished and freed longer ago than that loses its image
// and copy at the machine's next gc.
func gcKeep(mid string, threads []store.Thread, keeps func(*store.Thread) bool, pending map[string]bool, now time.Time) ([]string, map[string]bool) {
	keepThreads, keepProjects := []string{}, map[string]bool{}
	for i := range threads {
		t := &threads[i]
		switch {
		case pending[t.ID]:
			keepThreads = append(keepThreads, t.ID)
			keepProjects[t.ProjectID] = true
		case t.MachineID != mid:
		case keeps(t):
			keepThreads = append(keepThreads, t.ID)
			keepProjects[t.ProjectID] = true
		case now.Sub(time.UnixMilli(t.Updated)) < keepGrace:
			keepProjects[t.ProjectID] = true
		}
	}
	return keepThreads, keepProjects
}

// gcKeepLists is gcKeep for a machine now, as its gc is told; the warm marks of the projects
// it drops go (coldExcept).
func (e *Engine) gcKeepLists(mid string) ([]string, []string) {
	threads, err := e.st.Threads("")
	if err != nil {
		return nil, nil // (nil: nothing is told)
	}
	keepThreads, keepProjects := gcKeep(mid, threads, e.machineKeeps, e.pendingOn(mid), time.Now())
	projects := make([]string, 0, len(keepProjects))
	for p := range keepProjects {
		projects = append(projects, p)
	}
	slices.Sort(projects)
	e.coldExcept(mid, keepProjects)
	return keepThreads, projects
}

// ---------- low disk ----------

// diskSeen is a machine's disk (the one images and chats go on) at a reading.
type diskSeen struct {
	free, total uint64
	at          time.Time
}

// MachineDisk is what the machines list shows of a machine's disk.
type MachineDisk struct {
	Free  uint64 `json:"free"`
	Total uint64 `json:"total"`
	Low   bool   `json:"low"` // below the floor: it is tidied at once and placement avoids it
}

// machineDisk is a machine's disk from a reading in the last half hour (placement reads
// every machine of a pool every 30 s, a lone one every 5 minutes), or nil.
func (e *Engine) machineDisk(mid string) *MachineDisk {
	v, ok := e.diskSeen.Load(mid)
	if !ok {
		return nil
	}
	d := v.(diskSeen)
	if time.Since(d.at) > 30*time.Minute {
		return nil
	}
	return &MachineDisk{Free: d.free, Total: d.total, Low: lowDisk(d.free, d.total)}
}

// noteDisk: a machine low on disk (below placement's floor) is tidied at once, not only
// ranked lower: the control plane sweeps its images and caches, another machine gets its gc.
// At most every ten minutes a machine. Every reading is kept for the machines list.
func (e *Engine) noteDisk(mid string, free, total uint64) {
	if total == 0 {
		return
	}
	now := time.Now()
	e.diskSeen.Store(mid, diskSeen{free: free, total: total, at: now})
	if !lowDisk(free, total) {
		return
	}
	if v, ok := e.lowDiskAt.Load(mid); ok && now.Sub(v.(time.Time)) < 10*time.Minute {
		return
	}
	e.lowDiskAt.Store(mid, now)
	log.Printf("machine %s is low on disk (%s free): tidying it now", mid, HumanBytes(int64(free)))
	e.goBG(func() { // (done or archived chats' stopped disks, idle ones' stopped a day: diskfree.go; then Android versions not kept and unused for 14 days)
		e.freeStoppedDisks(mid, false)
		e.tidyAndroidVersions(mid)
	})
	if mid == store.LocalMachine {
		e.sweepImages()
		e.goBG(e.sweepCaches)
		return
	}
	if e.machineOnline(mid) {
		e.goBG(func() { e.machineGC(mid) })
	}
}
