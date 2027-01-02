package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Disk space follows the chat. Everything a chat makes while it works (its container, its
// copy of the repositories, its home with tool caches and test output) lives in places tied
// to it, and goes when the chat is finished or deleted, wherever it ran:
//
//   - finished (archived; helpers are archived when done) and idle for a while: the
//     container, workspace and home go. The transcript, artifacts and committed branch stay,
//     so it can be reopened (it starts fresh from its branch). A workspace with unsaved work
//     (as Done checks it, below) is kept instead, and the chat says so once; a machine that
//     is offline is asked again next time. Machines keep a finished chat's copy until this
//     check freed it.
//   - marked done (done.go: the user's Done button, or switchboard_mark_done once the user
//     confirmed the job was delivered), with its helpers: the same, at once instead of after
//     a while. What goes: the container, the workspace (/work) and the home (tool caches,
//     test output, the agent session), wherever the chat ran. What stays: on the control
//     plane the transcript, artifacts, memory, attachments and todos; in its repositories
//     the committed and published branch (it may be in a pull request). It is refused while
//     a workspace holds anything the project's copies don't (changed or untracked files in
//     any worktree, commits on no branch of those copies, stashes, entries in /work outside
//     the repositories; files git ignores and the home aren't looked at) or can't be looked
//     at (its machine is offline), unless the user chose to discard it. A chat in a turn is
//     freed only once the turn ended and its branch was published. Nothing is freed that
//     changed while it was being looked at. A message brings it back like any archived chat.
//   - deleted (one chat, archived chats in bulk, or on their own after the retention
//     setting's days in the archive: retention.go): all of it, with its helpers: also the
//     branch, transcript, artifacts it made and the attachments and images (in messages,
//     media, artifacts, uploads) nothing else refers to. The retention setting only takes
//     archived chats whose disk was checked and freed, never one holding unsaved work or
//     committed work that isn't in the project base, its parent's branch or upstream yet.
//   - a deleted project: all its chats, repositories, memory, secrets, schedules, image and
//     build files, here and on every machine.
//
// Machines are told what they should still hold whenever they connect, so one that was
// offline catches up.

const finishedAfter = 10 * time.Minute // an archived chat keeps its workspace this long (a quick follow-up reuses it)

// reclaim frees a finished chat's disk wherever it ran.
func (e *Engine) reclaim(t *store.Thread) {
	e.StopContainer(t.ID)
	e.removeChatFiles(t.ID)
	if t.MachineID != "" && t.MachineID != store.LocalMachine {
		if _, err := e.st.Machine(t.MachineID); err == nil {
			_ = e.post(t.MachineID, "forget", map[string]string{"thread_id": t.ID})
		}
	}
	if t.SessionID != "" { // the agent session lived in the home that's gone
		_ = e.st.SetThreadField(t.ID, "session_id", "")
	}
	e.statsMu.Lock()
	delete(e.stats, t.ID)
	e.statsMu.Unlock()
}

// forgetChatMemos drops what the engine remembers about a deleted chat in memory (what it
// was asked or told once, checks it cached): nothing else clears these maps.
func (e *Engine) forgetChatMemos(id string) {
	for _, m := range []*sync.Map{&e.verifyAsked, &e.uncommittedAsked, &e.todoEndAsked, &e.verifyEndAsked, &e.questionEndAsked, &e.questionClosed, &e.verifyChecked,
		&e.readyBuildAsked, &e.textCallAsked, &e.leads.noted, &e.proofAsks,
		&e.toolDenialAsked, &e.videoAsked, &e.reviewAsks, &e.todoTold, &e.todoShown} {
		m.Delete(id)
	}
	e.acceptedChecks.Range(func(k, _ any) bool { // (by chat/repository)
		if strings.HasPrefix(k.(string), id+"/") {
			e.acceptedChecks.Delete(k)
		}
		return true
	})
	e.archive.forget(id)
	e.changesMemo.forget(id)
	forgetNotices(id)
	e.netlog.Forget(id)
	e.netBatches.Delete(id)
}

// removeChatFiles removes a chat's files on this computer (its Docker's disk too).
func (e *Engine) removeChatFiles(id string) {
	if e.vms != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := e.vms.Forget(ctx, id); err != nil {
			log.Printf("cleanup %s: docker: %v", id, err)
		}
		cancel()
	}
	if e.devs != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		if err := e.devs.Forget(ctx, id); err != nil {
			log.Printf("cleanup %s: android device: %v", id, err)
		}
		cancel()
	}
	if e.webs != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		if err := e.webs.Forget(ctx, id); err != nil {
			log.Printf("cleanup %s: browser: %v", id, err)
		}
		cancel()
	}
	for _, p := range []string{e.threadDir(id), e.sockDir(id), filepath.Join(e.cfg.RunDir, "s", id), filepath.Join(e.cfg.RunDir, "s", id+".env")} {
		if err := RemoveTree(p, e.images.BaseTag()); err != nil {
			log.Printf("cleanup %s: %v", p, err)
		}
	}
}

// RemoveTree removes a directory a chat used. Docker may have made some of it as root (the
// mount points of older chats): what this user can't remove goes with a one-shot container
// that sees only that directory, with no network and only the right to delete.
func RemoveTree(dir, image string) error {
	err := os.RemoveAll(dir)
	if err == nil || image == "" {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, derr := docker(ctx, "run", "--rm", "--pull=never", "--network", "none", "--user", "0:0",
		"--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--security-opt", "no-new-privileges",
		"--label", "switchboard=1", "-v", dir+":/x", image, "sh", "-c", "rm -rf /x/* /x/.[!.]* /x/..?*"); derr != nil {
		return fmt.Errorf("%w (nor could a container: %v)", err, derr)
	}
	return os.RemoveAll(dir)
}

// sweepBudget bounds one sweep (checks can take minutes on machines); what's left waits
// for the next one, which starts there.
var sweepBudget = 3 * time.Minute

// retentionBudget bounds one retention pass of a sweep (the patch comparison scans each
// branch's and base's whole history in containers); what's left waits for the next sweep,
// which starts there, with the checks it ran cached.
var retentionBudget = 15 * time.Minute

// sweepFinished frees finished chats' disk here and on machines, each checked first, in the
// background (one sweep at a time).
func (e *Engine) sweepFinished() {
	if !e.sweeping.CompareAndSwap(false, true) {
		return
	}
	if !e.goBG(func() {
		defer e.sweeping.Store(false)
		e.sweep()
	}) {
		e.sweeping.Store(false)
	}
}

func (e *Engine) sweep() {
	threads, err := e.st.Threads("")
	if err != nil {
		return
	}
	end := time.Now().Add(sweepBudget)
	n := len(threads)
	start := 0
	if n > 0 {
		start = e.sweepFrom % n
	}
	for k := 0; k < n; k++ {
		i := (start + k) % n
		if k > 0 && time.Now().After(end) {
			e.sweepFrom = i // the rest next time, from here: no chat waits forever
			break
		}
		if finished(&threads[i]) {
			e.reclaimIfFinished(threads[i].ID)
		}
	}
	e.applyRetention()           // archived chats past the retention setting
	e.freeStoppedDisks("", true) // (diskfree.go: idle chats' disks stopped a day)
	e.removeOrphanChatDirs()
	if err := e.tidyUsage(time.Now()); err != nil {
		log.Printf("tidying usage: %v", err)
	}
}

// reclaimIfFinished frees a finished chat's disk if, under its start lock, it's still
// finished and quiet, and its workspace holds nothing unsaved. With unsaved work the
// workspace is kept and the chat says so once; when it can't be checked (its machine is
// offline) it waits for the next sweep.
func (e *Engine) reclaimIfFinished(id string) {
	l := e.lock("start:" + id)
	if !l.TryLock() { // starting: not finished after all (and the sweep doesn't wait)
		return
	}
	defer func() { // after the unlock: a message that came during the reclaim (or the check that
		// gave it up) found the chat locked and woke nothing, so start it now
		if n, _ := e.st.PendingMail(id); n > 0 && !e.checks.beingDeleted(id) { // (a start would hold up the delete)
			e.wake(id)
		}
	}()
	defer l.Unlock()
	t, err := e.st.Thread(id)
	if err != nil || !finished(t) || !e.quiet(t) || t.Disk == diskKept {
		return
	}
	if len(e.hostedConsults(id)) > 0 { // (an archived chat's consults work on in its container: freed when they've ended)
		return
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, 3*time.Minute)
	defer cancel()
	if doneRequestOf(t) != nil { // marked done but never freed (its turn didn't end well)
		e.completeDone(ctx, id, checkNow)
		return
	}
	home := e.homeMachine(t)
	remote := home != "" && home != store.LocalMachine && t.Disk != diskFreed
	if !exists(e.threadDir(id)) && e.liveRuntime(id) == nil && !remote {
		if t.Disk == "" { // nothing left to free (it never ran, or was freed before disk states)
			e.setDisk(t.ID, diskFreed)
		}
		return
	}
	mark := e.turnMark(id)
	work, err := e.unsaved(ctx, t)
	if errors.Is(err, errChatDeleted) {
		return
	}
	if err != nil { // e.g. its machine is offline: next time
		log.Printf("chat %s: not freed yet, can't check its workspace: %v", id, err)
		return
	}
	if len(work) > 0 {
		e.keepWork(t, mark, "Switchboard kept this chat's workspace instead of freeing it: "+unsavedReason(work)+
			" It stays until the chat works again, or is marked done with its work discarded.", false) // (housekeeping: not news in its coordinator's chat)
		return
	}
	disk := t.Disk
	if _, ok := e.freeIfUnchanged(id, mark, func(x *store.Thread) bool { return finished(x) && x.Disk == disk }); ok {
		e.setDisk(id, diskFreed)
	}
}

// finished: archived (helpers are when done) and left alone a while, or marked done.
func finished(t *store.Thread) bool {
	return t.Archived && t.Status != "running" && t.Status != "starting" && (t.DoneBy != "" || time.Since(time.UnixMilli(t.Updated)) > finishedAfter)
}

// DeleteChat deletes a chat and its helpers, with everything they made.
// The project's main chat goes only with its project.
func (e *Engine) DeleteChat(id string) error {
	if t, err := e.st.Thread(id); err == nil && isMainChat(t) {
		return ErrDeleteMain
	}
	_, _, err := e.deleteTree(id, nil)
	return err
}

// ErrDeleteMain: deleting a project's main chat on its own.
var ErrDeleteMain = errors.New("the project's main chat can't be deleted on its own: delete the project instead")

// subtree is a chat and all its helpers (theirs too), the chat first.
func (e *Engine) subtree(t *store.Thread) ([]*store.Thread, error) {
	all := []*store.Thread{t}
	for i := 0; i < len(all); i++ {
		kids, err := e.st.Children(all[i].ID)
		if err != nil {
			return nil, err
		}
		for k := range kids {
			all = append(all, &kids[k])
		}
	}
	return all, nil
}

// deleteTree deletes a chat and its helpers, and returns their ids. guard, when given, looks
// at all of them once more, read again under their start locks just before anything goes
// (what was decided earlier may no longer hold): a reason not to skips the deletion.
func (e *Engine) deleteTree(id string, guard func(all []*store.Thread) string) (deleted []string, skipped string, err error) {
	t, err := e.st.Thread(id)
	if err != nil {
		return nil, "", err
	}
	all, err := e.subtree(t)
	if err != nil {
		return nil, "", err
	}
	ids, late, skipped, err := e.deleteLocked(id, all, guard)
	if err != nil || skipped != "" {
		return nil, skipped, err
	}
	// helpers started while this was under way (their parent row is gone now) go too, once
	// the locks above are released (taking theirs while holding those could deadlock)
	for _, k := range late {
		more, _, err := e.deleteTree(k, nil)
		if err != nil {
			log.Printf("deleting chat %s: %v", k, err)
		}
		ids = append(ids, more...)
	}
	return ids, "", nil
}

// deleteLocked is deleteTree's work under the chats' start locks. The rows go first: if
// that fails, nothing else has gone (no chat is left without its branch or workspace).
func (e *Engine) deleteLocked(id string, all []*store.Thread, guard func(all []*store.Thread) string) (ids, late []string, skipped string, err error) {
	unlock := e.lockForDelete(all) // nothing starts them again meanwhile
	defer func() {
		unlock()
		if skipped != "" { // not deleted after all: a message that came meanwhile found them locked
			for _, c := range all {
				if n, _ := e.st.PendingMail(c.ID); n > 0 {
					e.wake(c.ID)
				}
			}
		}
	}()
	if guard != nil {
		fresh := make([]*store.Thread, 0, len(all))
		for _, c := range all {
			if x, err := e.st.Thread(c.ID); err == nil {
				fresh = append(fresh, x)
			}
		}
		if len(fresh) == 0 || fresh[0].ID != id {
			return nil, nil, "it's gone", nil
		}
		if why := guard(fresh); why != "" {
			return nil, nil, why, nil
		}
		all = fresh
	}
	for _, c := range all {
		_ = e.Stop(c.ID, false)
		e.denyPermissions(c.ID)
		ids = append(ids, c.ID)
	}
	blobs, err := e.st.DeleteThreads(ids)
	if err != nil {
		return nil, nil, "", err
	}
	e.sweepParts(false) // (their unfinished uploads' files)
	for _, c := range all {
		e.reclaim(c)
	}
	if p, err := e.st.Project(all[0].ProjectID); err == nil {
		e.deleteBranches(p, all)
	}
	e.removeBlobs(blobs)
	for _, c := range all {
		if kids, err := e.st.Children(c.ID); err == nil {
			for _, k := range kids {
				late = append(late, k.ID)
			}
		}
	}
	e.mu.Lock()
	for _, c := range all {
		delete(e.queued, c.ID)
	}
	e.mu.Unlock()
	for _, c := range all {
		e.locks.Delete("consultreq:" + c.ID)
		e.locks.Delete("ask:" + c.ID)
		e.locks.Delete("fallback:" + c.ID) // (start: and run: stay: lockStarts holds them through the deletion)
		e.forgetChatMemos(c.ID)
		_ = e.st.DeleteSettings(userStoppedKey(c.ID))
		stages := e.lock("stages:" + c.ID) // (kept: a reader may be waiting on it)
		stages.Lock()
		_ = e.st.DeleteSettings(stagesKey(c.ID))
		stages.Unlock()
		_ = e.st.DeleteSettings(consultKey(c.ID))                                       // (a consult agent's record: consult.go. An end still being confirmed goes on: retryEnds)
		e.Emit(c.ProjectID, "", "thread_deleted", map[string]string{"id": c.ID}, false) // (stored: an app that reconnects hears it in the replay)
	}
	return ids, late, "", nil
}

// DeleteChatLogged and DeleteProjectLogged delete in the background, logging failures.
// DeleteChatLogged is the user's delete (an app's): the chat's coordinator is told.
func (e *Engine) DeleteChatLogged(id string) {
	var c userChange
	tell := false
	if t, err := e.st.Thread(id); err == nil {
		c, tell = e.changeOf(t, changeDeleted, false)
	}
	if err := e.DeleteChat(id); err != nil {
		log.Printf("deleting chat %s: %v", id, err)
		if t, terr := e.st.Thread(id); terr == nil { // (the apps were told it's on its way: say it isn't)
			e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": "Deleting this chat failed: " + err.Error()}, false)
		}
		return
	}
	if tell {
		e.noteLead(c)
	}
}

func (e *Engine) DeleteProjectLogged(id string) {
	start := time.Now()
	if err := e.DeleteProject(id); err != nil {
		log.Printf("deleting project %s: %v", id, err)
		if p, perr := e.st.Project(id); perr == nil {
			e.Emit(p.ID, "", "error", map[string]string{"message": "Deleting this project failed: " + err.Error()}, false)
		}
		return
	}
	log.Printf("deleted project %s (%s)", id, time.Since(start).Round(time.Millisecond))
}

// DeleteProject deletes a project with everything in it, here and on every machine.
func (e *Engine) DeleteProject(id string) error {
	l := e.lock("main:" + id) // no main chat is made for it meanwhile
	l.Lock()
	defer l.Unlock()
	p, err := e.st.Project(id)
	if err != nil {
		return err
	}
	threads, err := e.st.Threads(id)
	if err != nil {
		return err
	}
	ids := make([]string, len(threads))
	all := make([]*store.Thread, len(threads))
	for i := range threads {
		all[i] = &threads[i]
	}
	unlock := e.lockForDelete(all) // nothing starts them again meanwhile
	defer unlock()
	for i := range threads {
		_ = e.Stop(threads[i].ID, false)
		e.reclaim(&threads[i])
		e.denyPermissions(threads[i].ID)
		e.forgetChatMemos(threads[i].ID)
		ids[i] = threads[i].ID
	}
	blobs, err := e.st.DeleteThreads(ids)
	if err != nil {
		return err
	}
	e.sweepParts(false) // (their unfinished uploads' files)

	if late, err := e.st.Threads(id); err == nil { // started meanwhile: their files go too
		for i := range late {
			_ = e.Stop(late[i].ID, false)
			e.reclaim(&late[i])
		}
	}
	ownMcp := e.projectOwnMcp(id)          // its own connected-tool servers go with it
	ops, naming := e.opProjectDeleting(id) // (its Operator conversations' turns end first: the delete takes them)
	more, err := e.st.DeleteProject(id)
	if err != nil {
		return err
	}
	e.opProjectDeleted(ops, naming)
	e.forgotProjectMcp(ownMcp) // (their sign-ins revoked once they're gone)
	e.removeBlobs(append(blobs, more...))
	for _, dir := range []string{e.projectDir(id), filepath.Join(e.cfg.DataDir, "build", id)} {
		if err := RemoveTree(dir, e.images.BaseTag()); err != nil {
			log.Printf("cleanup %s: %v", dir, err)
		}
	}
	e.RegistryLoginsChanged(id) // (its registry logins leave the machines' image caches)
	e.masks.forget(id)          // (its secrets leave the masks' memory)
	e.memIndexed.Delete(id)
	e.forgetMirrors(id + "/")
	e.forgetProject(id)
	go pruneImages("switchboard/p-"+id, "", e.hostLabel()) // all of its images this server built
	// machines drop their copies
	e.machineConns.Range(func(k, _ any) bool {
		if mid := k.(string); e.machineOnline(mid) && mid != store.LocalMachine {
			e.machineGC(mid)
		}
		return true
	})
	e.Emit("", "", "project_deleted", map[string]string{"id": p.ID}, false) // (stored, as thread_deleted)
	return nil
}

// lockStarts holds the start locks of chats being deleted (in id order).
func (e *Engine) lockStarts(chats []*store.Thread) func() { return e.lockChats("start:", chats) }

// lockChats takes a lock of each chat, in id order: two callers can't wait for each other.
func (e *Engine) lockChats(kind string, chats []*store.Thread) func() {
	ids := make([]string, len(chats))
	for i, c := range chats {
		ids[i] = c.ID
	}
	slices.Sort(ids)
	held := make([]*sync.Mutex, len(ids)) // (not looked up again: a delete takes ask locks off the map)
	for i, id := range ids {
		held[i] = e.lock(kind + id)
		held[i].Lock()
	}
	return func() {
		for _, l := range held {
			l.Unlock()
		}
	}
}

// lockForDelete is lockStarts for a delete: the chats' workspace checks, which hold their
// start locks for minutes, are given up first (done.go).
func (e *Engine) lockForDelete(chats []*store.Thread) func() {
	ids := make([]string, len(chats))
	for i, c := range chats {
		ids[i] = c.ID
	}
	over := e.checks.deleteBegins(ids)
	overStarts := e.starts.deleteBegins(ids) // (a start under way gives up: it holds the start lock)
	unlock := e.lockStarts(chats)
	return func() {
		over() // (first: a check that takes a lock just released isn't given up for nothing)
		overStarts()
		unlock()
	}
}

// deleteBranches removes deleted chats' branches from the project's shared repositories
// (agent-writable, so with git in a network-less container).
func (e *Engine) deleteBranches(p *store.Project, chats []*store.Thread) {
	refs := ownBranchRefs(chats)
	if len(refs) == 0 || !exists(e.reposDir(p.ID)) {
		return
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, 5*time.Minute)
	defer cancel()
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return
	}
	tmp, err := os.MkdirTemp(e.spoolDir(), "refs-")
	if err != nil {
		return
	}
	defer os.RemoveAll(tmp)
	if err := chatOwns(projectOwner(e.reposDir(p.ID)), tmp); err != nil { // (mounted where git runs as the chat's user)
		return
	}
	for _, r := range ProjectRepos(p) {
		if _, err := GitContainer(ctx, image, e.reposDir(p.ID), true, tmp, "/in:ro", deleteRefsScript, append([]string{r.Name}, refs...)...); err != nil {
			log.Printf("project %s: removing chat branches from %s: %v", p.ID, r.Name, err)
		}
	}
}

// ownBranchRefs: the branches of their own the chats had. Never the base, nor a consult
// agent's (it works on the branch of the chat that asked it, which keeps it: consult.go).
func ownBranchRefs(chats []*store.Thread) []string {
	var refs []string
	for _, c := range chats {
		if c.Branch != "" && c.Branch != mainBranch && !isConsult(c) && ValidRef("refs/heads/"+c.Branch) {
			refs = append(refs, "refs/heads/"+c.Branch)
		}
	}
	return refs
}

const deleteRefsScript = `repo="$1"; shift
cd "/sb/repos/$repo.git" 2>/dev/null || exit 0
for ref in "$@"; do ` + gitSafe + ` update-ref -d "$ref" 2>/dev/null || true; done`

// removeBlobs removes files whose rows went, unless the same bytes were stored again
// meanwhile (an upload holds blobMu while its rows and file settle).
func (e *Engine) removeBlobs(shas []string) {
	if len(shas) == 0 {
		return
	}
	// their rows' deletion on disk first: a power cut that undid it would leave rows whose
	// files are gone (nothing removes a file later), where now it leaves only a file to spare
	if err := e.st.Durable(); err != nil {
		log.Printf("blobs: not removing %d files: the database's commit isn't on disk: %v", len(shas), err)
		return
	}
	e.blobMu.Lock()
	defer e.blobMu.Unlock()
	for _, sha := range shas {
		if _, err := e.st.Blob(sha); store.ValidBlobSHA(sha) && errors.Is(err, store.ErrNotFound) {
			_ = os.Remove(e.BlobPath(sha))
		}
	}
}

// machineGC tells a machine which chats and projects it should still hold (gcKeep); it
// removes the rest of its copies (deleted, finished, or moved while it was away) and the
// images and copies of projects none of whose chats needs them there any more.
func (e *Engine) machineGC(machineID string) {
	threads, projects := e.gcKeepLists(machineID) // (the others' warm marks go: their images and copies go there)
	if threads == nil {
		return
	}
	_ = e.post(machineID, "gc", map[string]any{"threads": threads, "projects": projects})
}

// machineKeeps: a chat's machine keeps its copy (until the sweep checked it for unsaved
// work and freed it).
func (e *Engine) machineKeeps(t *store.Thread) bool {
	return !finished(t) || e.liveRuntime(t.ID) != nil || t.Disk != diskFreed
}

// removeStrayContainers removes this control plane's chat containers that belong to no
// chat (deleted while it was down). Only its own containers (hostChats: labelled as its own,
// or from before with its workspace of the chat): another instance on the same Docker keeps
// its chats.
func (e *Engine) removeStrayContainers() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	boxes, err := hostChats(ctx, e.hostLabel(), e.cfg.DataDir, true)
	if err != nil {
		return
	}
	for _, b := range boxes {
		if _, err := e.st.Thread(b.Thread); errors.Is(err, store.ErrNotFound) {
			_, _ = docker(ctx, "rm", "-f", b.ID) // (by its id: the name may be another server's)
			e.removeChatFiles(b.Thread)
			log.Printf("removed the container of a deleted chat (%s)", b.Thread)
		}
	}
}
