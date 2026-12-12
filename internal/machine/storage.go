package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// What Switchboard takes on this machine's disk (core/storage.go), and the clean-ups the app
// asks for. A clean-up is the control plane's choice, checked there against its chats; here it
// is checked again with what only this agent knows (a start or a command under way), under
// the same locks gc takes, and only ever touches this agent's own images and files.

// storageOpts: this agent's images are those pulled through its proxy (under its port now and
// before), those built here with its label, and the base images.
func (a *Agent) storageOpts() core.StorageOpts {
	o := core.StorageOpts{DataDir: a.DataDir, BaseTag: a.images.BaseTag(), Host: a.hostLabel(), Registry: map[string]bool{},
		Pulled: map[string]string{}, Other: []string{"assets", "tmp"}, Budget: 40 * time.Second}
	if a.reg != nil {
		o.Registry = a.ownRegistryHosts()
		a.reg.mu.Lock()
		for k, v := range a.reg.pulled {
			o.Pulled[k] = v
		}
		a.reg.mu.Unlock()
	}
	return o
}

// storage is the "storage" command: the scan, with what's under way here.
func (a *Agent) storage(ctx context.Context) (*core.StorageScan, error) {
	s, err := core.CollectStorage(ctx, a.storageOpts())
	if err != nil {
		return nil, err
	}
	s.Busy = a.busyIDs()
	return s, nil
}

// busyIDs: the chats and projects with a start under way or a command waiting here.
func (a *Agent) busyIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []string{}
	for id, n := range a.starting {
		if n > 0 {
			out = append(out, id)
		}
	}
	for key, q := range a.queues {
		if _, id, ok := strings.Cut(key, ":"); ok && len(q) > 0 {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func refuse(why string) error { return errors.New(core.CleanRefusedPrefix + why) }

// cleanReq is the "clean" command: kind and id as the API takes them; a tidy carries the
// control plane's keep lists (a gc's).
type cleanReq struct {
	Kind     string   `json:"kind"`
	ID       string   `json:"id"`
	Threads  []string `json:"threads"`
	Projects []string `json:"projects"`
}

// clean runs one; arrived is when the command got here (a tidy's keep list is that old).
func (a *Agent) clean(ctx context.Context, raw json.RawMessage, arrived time.Time) (*core.CleanResult, error) {
	var p cleanReq
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	cleaner := a.images.BaseTag()
	switch p.Kind {
	case "image":
		return a.cleanImage(ctx, p.ID)
	case "project":
		if !validID(p.ID) {
			return nil, fmt.Errorf("bad project id")
		}
		l := a.lock("project:" + p.ID)
		l.Lock()
		defer l.Unlock()
		if a.inUse(p.ID) {
			return nil, refuse("a chat of it is running or starting here")
		}
		// images first, right after the check: a start takes its image before it waits for
		// this lock (to sync), so the files' long removal mustn't widen that gap
		before := a.projectImageIDs(ctx, p.ID)
		core.PruneImages("switchboard/p-"+p.ID, "", a.hostLabel()) // built here
		a.removePulledRepo(ctx, "sb/p-"+p.ID)
		var gone []string
		for _, id := range before {
			if _, err := core.Docker(ctx, "image", "inspect", "--format", "{{.Id}}", id); err != nil && ctx.Err() == nil {
				gone = append(gone, id)
			}
		}
		if a.inUse(p.ID) { // (a start came meanwhile: it syncs the files after this, so they stay)
			return &core.CleanResult{Done: "removed the project's images; its files stay: a chat of it is starting", RemovedImages: gone}, nil
		}
		var freed int64
		for _, dir := range []string{filepath.Join(a.DataDir, "projects", p.ID), filepath.Join(a.DataDir, "build", p.ID)} {
			n, err := core.RemoveTreeSized(dir, cleaner)
			if err != nil {
				return nil, err
			}
			freed += n
		}
		for _, m := range []*sync.Map{&a.cpTips, &a.seeded} { // (its copies are gone: the next sync fetches all)
			m.Range(func(k, _ any) bool {
				if strings.HasPrefix(k.(string), p.ID+"/") {
					m.Delete(k)
				}
				return true
			})
		}
		return &core.CleanResult{Freed: freed, Done: "removed the project's copy and images", RemovedImages: gone}, nil
	case "project_cache":
		if !validID(p.ID) {
			return nil, fmt.Errorf("bad project id")
		}
		l := a.lock("cache:" + p.ID)
		l.Lock()
		defer l.Unlock()
		n, err := core.EmptyProjectCache(filepath.Join(a.DataDir, "projects", p.ID, "cache"), cleaner)
		if err != nil {
			return nil, err
		}
		return &core.CleanResult{Freed: n, Done: "emptied the project's package cache"}, nil
	case "chat_cache":
		if !validID(p.ID) {
			return nil, fmt.Errorf("bad chat id")
		}
		l := a.lock("chat:" + p.ID)
		l.Lock()
		defer l.Unlock()
		if a.inUse(p.ID) {
			return nil, refuse("the chat is running or starting here")
		}
		n, err := core.CleanChatScratch(a.paths(p.ID, "").Work, cleaner)
		if err != nil {
			return nil, err
		}
		return &core.CleanResult{Freed: n, Done: "cleared the chat's motion and recording caches"}, nil
	case "build_cache":
		n, err := core.PruneSwitchboardBuildCache(ctx)
		if err != nil {
			return nil, err
		}
		return &core.CleanResult{Freed: n, Done: "cleared Switchboard's build cache"}, nil
	case "tidy":
		if p.Threads == nil || p.Projects == nil { // (without them gc would take everything that isn't running)
			return nil, fmt.Errorf("a tidy needs the control plane's lists of what to keep")
		}
		root := core.DockerRoot(ctx)
		before := core.FreeBytes(a.DataDir, root)
		a.mu.Lock()
		a.prunedCache = time.Time{} // (now, not at most hourly)
		a.mu.Unlock()
		removed, freed := a.gc(p.Threads, p.Projects, arrived)
		if after := core.FreeBytes(a.DataDir, root); after > before { // (images too, where the filesystem says so at once)
			freed = max(freed, int64(after-before))
		}
		done := "tidied: earlier images, the build cache, oversized package caches"
		if len(removed) > 0 {
			done += "; " + strings.Join(removed[:min(len(removed), 5)], "; ")
			if len(removed) > 5 {
				done += fmt.Sprintf(" and %d more", len(removed)-5)
			}
		}
		return &core.CleanResult{Freed: freed, Done: done}, nil
	}
	return nil, fmt.Errorf("unknown clean-up %q", p.Kind)
}

// cleanImage removes one of this agent's images that no container uses: a project's under its
// project's lock (not while a chat of it starts or runs here), a pulled one under its pulls'
// lock, forgetting it was pulled.
func (a *Agent) cleanImage(ctx context.Context, id string) (*core.CleanResult, error) {
	im, err := core.FindImage(ctx, id, a.storageOpts())
	if err != nil {
		return nil, err
	}
	if why := core.ImageCleanRefusal(im, false); why != "" {
		return nil, refuse(why)
	}
	repo := "sb/base"
	if im.Kind == "project" {
		repo = "sb/p-" + im.Project
		l := a.lock("project:" + im.Project)
		l.Lock()
		defer l.Unlock()
		if a.inUse(im.Project) {
			return nil, refuse("a chat of this project is running or starting here")
		}
	}
	il := a.lock("image:" + repo)
	il.Lock()
	defer il.Unlock()
	removed, err := core.RemoveImage(ctx, im)
	if err != nil {
		return nil, err
	}
	if im.Pulled && a.reg != nil {
		a.reg.mu.Lock()
		cur := a.reg.pulled[repo]
		a.reg.mu.Unlock()
		for _, n := range im.Names {
			if _, d, ok := strings.Cut(n, "@"); ok && d == cur {
				a.forgetPulled(repo)
			}
		}
	}
	return &core.CleanResult{Done: "removed the image " + firstOf(removed, im.ID), RemovedImages: []string{im.ID}}, nil
}

// projectImageIDs: the ids of a project's images here, built here or pulled through this
// agent's proxy.
func (a *Agent) projectImageIDs(ctx context.Context, pid string) []string {
	out, err := core.Docker(ctx, "images", "-a", "--no-trunc", "--format", "{{.ID}}|{{.Repository}}")
	if err != nil {
		return nil
	}
	own := map[string]bool{}
	if a.reg != nil {
		own = a.ownRegistryHosts()
	}
	var ids []string
	for _, line := range strings.Fields(out) {
		id, repo, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		host, r, _ := strings.Cut(repo, "/")
		if repo == "switchboard/p-"+pid || (own[host] && r == "sb/p-"+pid) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// removePulledRepo removes every image this agent pulled into one repository (under its
// pulls' lock) and forgets it pulled one.
func (a *Agent) removePulledRepo(ctx context.Context, repo string) {
	if a.reg == nil {
		return
	}
	l := a.lock("image:" + repo)
	l.Lock()
	defer l.Unlock()
	a.forgetPulled(repo)
	out, err := core.Docker(ctx, "images", "-a", "--digests", "--format", "{{.Repository}}|{{.Tag}}|{{.Digest}}")
	if err != nil {
		return
	}
	own := a.ownRegistryHosts()
	for _, line := range strings.Fields(out) {
		f := strings.Split(line, "|")
		if len(f) != 3 {
			continue
		}
		host, r, _ := strings.Cut(f[0], "/")
		if !own[host] || r != repo {
			continue
		}
		if core.ValidDigest(f[2]) {
			_, _ = core.Docker(ctx, "rmi", f[0]+"@"+f[2])
		}
		if f[1] != "" && f[1] != "<none>" {
			_, _ = core.Docker(ctx, "rmi", f[0]+":"+f[1])
		}
	}
}

func firstOf(xs []string, or string) string {
	if len(xs) > 0 {
		return xs[0]
	}
	return or
}
