package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// This machine's copies of a project's repositories, checked before a chat starts from them
// and repaired as the control plane's are (core/mirrorheal.go), except that nothing here is the
// only record: a branch whose commits are gone is dropped and comes back from the control
// plane, and a running chat publishes its own again from its workspace.

// healCopies checks the copies that changed since they were found sound (deep: all of them,
// every object read) and repairs the damaged ones. A repository with no copy yet gets one from
// the sync.
func (a *Agent) healCopies(ctx context.Context, pid string, repos []string, deep bool) error {
	l := a.lock("project:" + pid)
	l.Lock()
	defer l.Unlock()
	mirror := a.paths("", pid).Repos
	at := func(repo string) string { return filepath.Join(mirror, repo+".git") }
	prints := map[string]string{}
	var names []string
	for _, repo := range repos {
		if !validName(repo) {
			return fmt.Errorf("bad repository name %q", repo)
		}
		if _, err := os.Lstat(at(repo)); err != nil {
			continue
		}
		print := core.MirrorPrint(at(repo))
		if v, ok := a.sound.Load(pid + "/" + repo); ok && print != "" && v == print && !deep {
			continue
		}
		prints[repo] = print
		names = append(names, repo)
	}
	if len(names) == 0 {
		return nil
	}
	image, err := a.syncImage(ctx)
	if err != nil {
		return err
	}
	bad, err := core.CheckMirrors(ctx, image, mirror, deep, names)
	if err != nil {
		if deep {
			return err
		}
		log.Printf("project %s: looking at its repositories' copies: %v", pid, err) // (a chat that then can't clone doesn't start either)
		return nil
	}
	for _, repo := range names {
		if bad[repo] == "" {
			a.sound.Store(pid+"/"+repo, prints[repo])
			continue
		}
		log.Printf("project %s: this machine's copy of %s is damaged: %s", pid, repo, bad[repo])
		if err := a.healCopy(ctx, image, pid, repo, mirror); err != nil {
			return fmt.Errorf("this machine's copy of %s is damaged (%s): %w", repo, bad[repo], err)
		}
		a.sound.Store(pid+"/"+repo, core.MirrorPrint(at(repo)))
		log.Printf("project %s: this machine's copy of %s was repaired", pid, repo)
	}
	return nil
}

// healCopy repairs one copy in place, or, beyond repair and with no chat using it, has the
// control plane send it anew. Called with the project's lock.
func (a *Agent) healCopy(ctx context.Context, image, pid, repo, mirror string) error {
	a.seeded.Delete(pid + "/" + repo)
	up := filepath.Join(a.paths("", pid).Upstream, repo+".git")
	if _, err := os.Stat(up); err == nil {
		if _, err := core.Git(ctx, up, "rev-list", "--objects", "--all", "--quiet"); err != nil && ctx.Err() == nil {
			if err := os.RemoveAll(up); err != nil { // (this machine's own, and the sync brings it back)
				return err
			}
		}
	}
	if err := a.syncUpstream(ctx, pid, repo, nil); err != nil {
		log.Printf("project %s: %s upstream: %v", pid, repo, err)
	}
	lost, bad, err := core.RepairMirror(ctx, image, mirror, up, repo, "", nil)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	skip := a.liveBranches(pid)
	if err == nil && len(lost) > 0 {
		var refs []string
		for _, l := range lost {
			refs = append(refs, l.Ref)
		}
		if err = core.DropMirrorRefs(ctx, image, mirror, repo, refs); err == nil {
			skip = slices.DeleteFunc(skip, func(ref string) bool { return slices.Contains(refs, ref) })
			var still map[string]string
			if still, err = core.CheckMirrors(ctx, image, mirror, true, []string{repo}); err == nil {
				bad = still[repo]
			}
		}
	}
	if err == nil && bad == "" {
		return a.syncCopy(ctx, pid, repo, mirror, skip, false, nil)
	}
	log.Printf("project %s: this machine's copy of %s couldn't be repaired in place: %v %s", pid, repo, err, bad)
	m := filepath.Join(mirror, repo+".git")
	if err := core.MirrorFree(ctx, m); err != nil {
		return err
	}
	removed := filepath.Join(filepath.Dir(mirror), "removed")
	if err := os.MkdirAll(removed, 0o700); err != nil {
		return err
	}
	if err := os.Rename(m, filepath.Join(removed, fmt.Sprintf("%s.git.%d", repo, time.Now().Unix()))); err != nil {
		return err
	}
	return a.syncCopy(ctx, pid, repo, mirror, nil, false, nil)
}

// resync is the control plane's Resync of a repository, for this machine's copy: nothing when
// the machine has none.
func (a *Agent) resync(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		ProjectID string `json:"project_id"`
		Repo      string `json:"repo"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return err
	}
	if !validID(p.ProjectID) || !validName(p.Repo) {
		return errors.New("bad project or repository")
	}
	return a.healCopies(ctx, p.ProjectID, []string{p.Repo}, true)
}
