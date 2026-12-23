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
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// removedDir is where a removed repository's mirror is moved to. Nothing mounts it: containers
// see their repositories' mirrors (repos/) and, one per repository, the upstream copies
// (upstream/), and nothing else of the project's.
func (e *Engine) removedDir(projectID string) string {
	return filepath.Join(e.projectDir(projectID), "removed")
}

// repoSavedNow reports whether the repository is one of the project's repositories as it is
// saved now. Callers that hold a project snapshot from before a removal — a turn's refresh, a
// sweep that read the disk a moment ago — would otherwise keep, or make again, the removed
// repository's data.
func (e *Engine) repoSavedNow(projectID, name string) bool {
	p, err := e.st.Project(projectID)
	if err != nil {
		return false
	}
	for _, r := range ProjectRepos(p) {
		if r.Name == name {
			return true
		}
	}
	return false
}

// SweepRemovedRepos sweeps every project (the server does it once at start — leftovers of
// removals done before there was a sweep — and Reconcile does it every ten minutes, which is
// how a mirror held by a running chat is taken once the chat has stopped).
func (e *Engine) SweepRemovedRepos(ctx context.Context) {
	ps, err := e.st.Projects()
	if err != nil {
		log.Printf("the removed repositories' sweep couldn't read the projects: %v", err)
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
		e.removalTold.Delete(p.ID + "\x00" + r.Name) // (back in the project: a later removal is told again)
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
	names := make([]string, 0, len(gone))
	for name := range gone {
		names = append(names, name)
	}
	slices.Sort(names)

	// The upstream copies and staging go first: reproducible clones of the Git host (made
	// again when the repository comes back), and nothing guards them — chats mount each
	// repository's copy on its own, never the directories (runtime.go).
	deleted := []string{}
	for _, name := range names {
		if e.deleteRepoData(p, name) {
			deleted = append(deleted, name)
		}
	}

	// The mirrors are the guarded part: one a live container mounts is left where it is, until
	// the container stops (removing it from under a running chat would break that chat's git).
	mounted, listed := mountedMirrorSources(ctx)
	moved, held := []string{}, []string{}
	if ents, err := os.ReadDir(e.reposDir(p.ID)); err == nil {
		for _, en := range ents {
			name, ok := entryRepoName(en.Name())
			if !ok || have[name] {
				continue
			}
			if !listed || mirrorMounted(mounted, e.mirrorPath(p.ID, name)) {
				held = append(held, name) // (Docker couldn't be asked: no mirror is moved)
				continue
			}
			// A machine's branch being taken in (or a chat's own mirror work) runs under
			// this lock: wait for it rather than move the mirror from under it.
			l := e.lock("mirror:" + p.ID + "/" + name)
			l.Lock()
			if e.repoSavedNow(p.ID, name) { // (added back while this sweep read the disk: its data is the project's again)
				l.Unlock()
				continue
			}
			dest, err := e.setAside(p.ID, en.Name())
			l.Unlock()
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) { // (gone meanwhile: another sweep or ensureMirrors took it)
					log.Printf("project %s: moving the shared copy of %s aside: %v", p.ID, name, err)
				}
				continue
			}
			moved = append(moved, name)
			log.Printf("project %s: the removed repository %s's shared copy was moved to %s", p.ID, name, dest)
		}
	}

	// The notice: said once per removal (the head), with what this sweep did — copies deleted,
	// mirrors moved — and said again when a mirror a running chat held can finally move (then
	// without the head: the removal was told already). A sweep with nothing new stays quiet.
	heads, dels, moves, holds := []string{}, []string{}, []string{}, []string{}
	for _, name := range names {
		if e.repoSavedNow(p.ID, name) { // (added back while this sweep worked — PatchProject saves under its own project lock, but the startup and Reconcile sweeps don't hold it: nothing was touched, nothing to tell)
			continue
		}
		_, told := e.removalTold.Load(p.ID + "\x00" + name)
		isMoved, isHeld, isDel := slices.Contains(moved, name), slices.Contains(held, name), slices.Contains(deleted, name)
		switch {
		case !told:
			heads = append(heads, name)
			if isDel {
				dels = append(dels, name)
			}
			if isHeld {
				holds = append(holds, name)
			}
		case isMoved || isDel: // (told already; this sweep moved its mirror or finished a deletion)
			if isMoved {
				moves = append(moves, name)
			}
			if isDel {
				dels = append(dels, name)
			}
		}
	}
	if len(heads) == 0 && len(dels) == 0 && len(moves) == 0 && len(holds) == 0 {
		return
	}
	var b strings.Builder
	if len(heads) > 0 {
		b.WriteString("Repositories " + strings.Join(heads, ", ") + " left the project.")
	}
	if len(dels) > 0 {
		if len(heads) > 0 {
			b.WriteString(" Their upstream copies and push staging are deleted.")
		} else {
			b.WriteString(" Upstream copies and push staging of removed repositories were deleted.")
		}
	}
	if len(holds) > 0 {
		b.WriteString(" Shared copies of " + strings.Join(holds, ", ") + " that running chats still hold are kept until those chats stop.")
	}
	if len(moves) > 0 {
		b.WriteString(" Shared copies of " + strings.Join(moves, ", ") + " were moved to the project's removed folder. A copy there may hold branches agents published but never pushed; no chat can see it there. Delete the project to reclaim the space.")
	}
	e.warnLead(p, b.String())
	for _, name := range names {
		if slices.Contains(heads, name) || slices.Contains(moves, name) || slices.Contains(dels, name) {
			e.removalTold.Store(p.ID+"\x00"+name, true)
		}
	}
}

// deleteRepoData deletes one removed repository's upstream copy and staging repository (both
// rebuilt from the Git host when the repository comes back) and forgets what was recorded for
// it. The mirror is not touched here: it is moved aside by the sweep, guarded. It reports
// whether an upstream or staging copy was actually deleted (a sweep that finds only a mirror a
// running chat holds has nothing new to report).
func (e *Engine) deleteRepoData(p *store.Project, name string) (deleted bool) {
	if e.repoSavedNow(p.ID, name) {
		return false // (added back while the sweep read the disk: its data is the project's again)
	}
	up := e.upstreamPath(p.ID, name)
	l := e.lock("upstream:" + up) // (as ensureUpstream and stageBranch: one git at a time here)
	l.Lock()
	if e.repoSavedNow(p.ID, name) { // (re-checked under the lock: the clone or fetch waiting here would make the copy again)
		l.Unlock()
		return false
	}
	if exists(up) {
		if err := os.RemoveAll(up); err != nil {
			log.Printf("project %s: deleting the removed repository %s's upstream copy: %v", p.ID, name, err)
		} else {
			deleted = true
		}
	}
	st := e.stagePath(p.ID, name)
	if exists(st) {
		if err := os.RemoveAll(st); err != nil {
			log.Printf("project %s: deleting the removed repository %s's staging: %v", p.ID, name, err)
		} else {
			deleted = true
		}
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
	for _, m := range []*sync.Map{&e.mirrorPrints, &e.mirrorSuspect, &e.mirrorStates} {
		m.Delete(mirrorKey(p.ID, name))
	}
	// The recorded tips and the base tip: dead once the repository is gone, and stale ones
	// would cry "tampered" at a fresh copy if the repository comes back. Scoped to this
	// project's chats: another project can have the same repository name. The settings go by
	// GLOB pattern, so only a plain repository name (ValidateRepos' rule — a leftover on disk
	// is never a saved repository's) may drive the pattern.
	if !repoNameRe.MatchString(name) {
		return deleted
	}
	forget := func(glob string) {
		if err := e.st.DeleteSettings(glob); err != nil {
			log.Printf("project %s: forgetting the removed repository %s's settings: %v", p.ID, name, err)
		}
	}
	forget("base:" + p.ID + "/" + name)
	if threads, err := e.st.Threads(p.ID); err == nil {
		for _, t := range threads {
			forget("tip:" + t.ID + "/" + name)
			forget("pin:" + t.ID + "/" + name)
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
		dest = filepath.Join(dir, fmt.Sprintf("%s.%d", entry, time.Now().UnixNano()))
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
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second) // (a hung Docker must not hold the sweep — and the save it runs under — indefinitely)
	defer cancel()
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

// mirrorMounted reports whether any live container's mount covers the mirror: a container
// that mounted the repositories directory itself (the host's git helpers do: machinesync.go)
// sees every mirror under it, so its exact path is not in the list.
func mirrorMounted(mounted map[string]bool, mirror string) bool {
	for src := range mounted {
		if mountCovers(src, mirror) {
			return true
		}
	}
	return false
}

// mountCovers reports whether src covers dst: dst is src, or inside it. Both are made absolute
// and cleaned first, so a recorded source with a trailing slash or a "." still matches, and a
// relative data directory matches what Docker recorded (it resolves sources against the same
// working directory).
func mountCovers(src, dst string) bool {
	a, err1 := filepath.Abs(src)
	b, err2 := filepath.Abs(dst)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(a, b)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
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
