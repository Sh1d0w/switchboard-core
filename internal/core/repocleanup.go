package core

// What happens to a repository's data when it leaves a project: its mirror is moved aside
// (projects/<id>/removed — out of every container's reach, but kept, because a mirror can hold
// the only copy of work a chat published and never pushed, and a chat's workspace is freed
// when the chat is deleted); its upstream copy and push staging are deleted (clones of the Git
// host, rebuilt on demand — backups leave both out for that reason); the settings recorded for
// it go with them. A mirror a live container still mounts waits for that container: the sweep
// runs again after every save, at startup, and on Reconcile's slow slot.
//
// What is NOT touched: a running chat's own /work checkout of a removed repository. It stays
// until the chat is deleted or moved (its workspace is kept by design).

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// removedDir is where a removed repository's mirror is moved to. Nothing mounts it: containers
// see their repositories' mirrors (repos/) and the upstream directory (upstream/) and nothing
// else of the project's.
func (e *Engine) removedDir(projectID string) string {
	return filepath.Join(e.projectDir(projectID), "removed")
}

// SweepRemovedRepos sweeps every project (the server does it once at start — leftovers of
// removals done before there was a sweep — and Reconcile does it every ten minutes, which is
// how a mirror held by a running chat is taken once the chat has stopped).
func (e *Engine) SweepRemovedRepos(ctx context.Context) {
	ps, err := e.st.Projects()
	if err != nil {
		return
	}
	for i := range ps {
		e.sweepRemovedRepos(ctx, &ps[i])
	}
}

// sweepRemovedRepos cleans what belongs to repositories the project no longer has. Errors are
// logged, never fatal: the save that shrank the list is already done, and the next sweep tries
// again.
func (e *Engine) sweepRemovedRepos(ctx context.Context, p *store.Project) {
	have := map[string]bool{}
	for _, r := range ProjectRepos(p) {
		have[r.Name] = true
	}
	gone := map[string]bool{} // repository names on disk the project no longer has
	for _, dir := range []string{e.reposDir(p.ID), e.upstreamDir(p.ID), filepath.Join(e.projectDir(p.ID), "stage")} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue // (no repositories directory: nothing to clean)
		}
		for _, en := range ents {
			if name, ok := entryRepoName(en.Name()); ok && !have[name] {
				gone[name] = true
			}
		}
	}
	if len(gone) == 0 {
		return
	}
	// A mirror a live container mounts is left where it is: removing it from under a running
	// chat would break that chat's git. (Upstream copies and staging are not mounted whole
	// per repository — the upstream directory is, read-only, and a repository leaving it is
	// the point — so those go at once.)
	mounted, listed := mountedMirrorSources(ctx)

	var moved []string
	if listed {
		ents, err := os.ReadDir(e.reposDir(p.ID))
		if err == nil {
			for _, en := range ents {
				name, ok := entryRepoName(en.Name())
				if !ok || have[name] || mounted[e.mirrorPath(p.ID, name)] {
					continue
				}
				// A machine's branch being taken in (or a chat's own mirror work) runs under
				// this lock: wait for it rather than move the mirror from under it.
				l := e.lock("mirror:" + p.ID + "/" + name)
				l.Lock()
				dest, err := e.setAside(p.ID, en.Name())
				l.Unlock()
				if err != nil {
					log.Printf("project %s: moving the shared copy of %s aside: %v", p.ID, name, err)
					continue
				}
				moved = append(moved, name)
				log.Printf("project %s: the removed repository %s's shared copy was moved to %s", p.ID, name, dest)
			}
		}
	}
	names := make([]string, 0, len(gone))
	deleted := false
	for name := range gone {
		names = append(names, name)
		if e.deleteRepoData(p, name) {
			deleted = true
		}
	}
	slices.Sort(names)
	// Warn only when this sweep did new work: moved a mirror, or deleted an upstream/staging
	// copy that was still there. A mirror a running chat still holds is reported once, at the
	// removal (PatchProject sweeps right after it saves); the sweeps that follow while it is
	// held have nothing new to say and stay quiet, and the move is reported when the chat
	// stops and the mirror can finally go.
	if len(moved) == 0 && !deleted {
		return
	}
	msg := fmt.Sprintf("Repositories %s left the project: their upstream copies and push staging are deleted.", strings.Join(names, ", "))
	switch {
	case len(moved) == len(gone):
		msg += " Their shared copies were moved to the project's removed folder. A copy there may hold branches agents published but never pushed; no chat can see it there. Delete the project's data to reclaim the space."
	case len(moved) > 0:
		msg += " Shared copies running chats still hold are kept until those chats stop; the rest were moved to the project's removed folder, where a copy may hold branches agents published but never pushed (no chat can see it there). Delete the project's data to reclaim the space."
	default:
		msg += " Shared copies running chats still hold are kept until those chats stop."
	}
	e.warnLead(p, msg)
}

// deleteRepoData deletes one removed repository's upstream copy and staging repository (both
// rebuilt from the Git host when the repository comes back) and forgets what was recorded for
// it. The mirror is not touched here: it is moved aside by the sweep, guarded. It reports
// whether an upstream or staging copy was actually there to delete (a sweep that finds only a
// mirror a running chat holds has nothing new to report).
func (e *Engine) deleteRepoData(p *store.Project, name string) (deleted bool) {
	up := e.upstreamPath(p.ID, name)
	l := e.lock("upstream:" + up) // (as ensureUpstream and stageBranch: one git at a time here)
	l.Lock()
	if exists(up) {
		deleted = true
	}
	if err := os.RemoveAll(up); err != nil {
		log.Printf("project %s: deleting the removed repository %s's upstream copy: %v", p.ID, name, err)
	}
	if exists(e.stagePath(p.ID, name)) {
		deleted = true
	}
	if err := os.RemoveAll(e.stagePath(p.ID, name)); err != nil {
		log.Printf("project %s: deleting the removed repository %s's staging: %v", p.ID, name, err)
	}
	l.Unlock()
	upstreamFetched.Delete(up)
	upstreamFailed.Delete(up)
	upstreamWarned.Range(func(k, _ any) bool { // (keys are the cache path + "\x00" + chat id)
		if strings.HasPrefix(k.(string), up+"\x00") {
			upstreamWarned.Delete(k)
		}
		return true
	})
	baseAhead.Delete(p.ID + "/" + name)
	// The recorded tips and the base tip: dead once the repository is gone, and stale ones
	// would cry "tampered" at a fresh copy if the repository comes back. Scoped to this
	// project's chats: another project can have the same repository name.
	_ = e.st.DeleteSettings("base:" + p.ID + "/" + name)
	if threads, err := e.st.Threads(p.ID); err == nil {
		for _, t := range threads {
			_ = e.st.DeleteSettings("tip:" + t.ID + "/" + name)
			_ = e.st.DeleteSettings("pin:" + t.ID + "/" + name)
		}
	}
	return deleted
}

// setAside moves one of the project's mirror entries (a shared copy, or one of its damaged
// copies) to the project's removed folder, keeping its name; if that name is taken (the
// repository was removed, came back, and went again) the move gets a timestamp.
func (e *Engine) setAside(projectID, entry string) (string, error) {
	dir := e.removedDir(projectID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, entry)
	if _, err := os.Lstat(dest); err == nil {
		dest = filepath.Join(dir, fmt.Sprintf("%s.%d", entry, time.Now().Unix()))
	}
	if err := os.Rename(filepath.Join(e.reposDir(projectID), entry), dest); err != nil {
		return "", err
	}
	return dest, nil
}

// mountedMirrorSources lists the bind-mount sources of every live container labelled for a
// chat, on any host: a twin control plane on this Docker can mount the same data directory,
// and a machine agent's containers mount their own copies but are labelled differently.
// Running and created alike — a create between the listing and a move would fail the chat's
// start, not corrupt it; only exited and dead containers are passed over. The second answer
// says whether Docker could be asked at all: when it couldn't, no mirror is moved.
func mountedMirrorSources(ctx context.Context) (map[string]bool, bool) {
	mounted := map[string]bool{}
	out, err := docker(ctx, "ps", "-a", "--filter", "label=switchboard=1", "--format", "{{.ID}}|{{.State}}")
	if err != nil {
		log.Printf("the removed repositories' mirrors wait: Docker couldn't list the containers (%v)", err)
		return mounted, false
	}
	for _, line := range strings.Split(out, "\n") {
		id, state, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok || id == "" || state == "exited" || state == "dead" {
			continue
		}
		mj, err := docker(ctx, "container", "inspect", "-f", "{{json .Mounts}}", id)
		if err != nil {
			log.Printf("the removed repositories' mirrors wait: a container couldn't be inspected (%v)", err)
			return mounted, false
		}
		var mounts []struct{ Source, Destination string }
		if err := json.Unmarshal([]byte(mj), &mounts); err != nil {
			log.Printf("the removed repositories' mirrors wait: a container's mounts couldn't be read (%v)", err)
			return mounted, false
		}
		for _, m := range mounts {
			mounted[m.Source] = true
		}
	}
	return mounted, true
}

// entryRepoName is a repository's name from an entry of a project's repositories, upstream or
// staging directory: "<name>.git", or "<name>.git.damaged-<unix>" for a damaged copy set aside.
func entryRepoName(entry string) (string, bool) {
	if i := strings.Index(entry, ".git.damaged-"); i > 0 && isDigits(entry[i+len(".git.damaged-"):]) {
		return entry[:i], true
	}
	if name, ok := strings.CutSuffix(entry, ".git"); ok && name != "" {
		return name, true
	}
	return "", false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}