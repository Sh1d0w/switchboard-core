package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// What the regular sweep, Tidy and a low disk free beyond finished chats: the stopped disks
// (Docker VM, browser profile, Android device) of chats that are done or archived, or that
// sat stopped idleDiskAfter; and the control plane's folders of chats that are gone. Never a
// machine-wide item (sharedOf: the VM image, the registry cache, the browser root, the
// emulator and its systems), a project's image or package cache: chats start from those.

// idleDiskAfter: an idle chat's stopped resource keeps its disk this long (its workspace stays).
const idleDiskAfter = 24 * time.Hour

// orphanAfter: a chat folder with no chat is left this long (a delete in progress removes it).
const orphanAfter = time.Hour

// diskTidyable: whether r's disk goes at Tidy or a low disk (now), or at the regular sweep
// (a done or archived chat once finished: an archived one's quick follow-up keeps it), and
// whether only because its chat sat idle (the agent is told then).
func (e *Engine) diskTidyable(r Resource, now time.Time, sweep bool) (ok, idle bool) {
	if r.State != ResStopped && r.State != ResFailed || r.Stale {
		return false, false
	}
	t, err := e.st.Thread(r.ThreadID)
	if err != nil || t.Status == "starting" || e.inTurn(t) || len(e.hostedConsults(t.ID)) > 0 {
		return false, false // (an archived chat's consults work on in its container)
	}
	if t.Archived || t.DoneBy != "" || t.Status == "done" {
		return !sweep || finished(t), false
	}
	at := r.StoppedAt
	if at == 0 {
		at = max(r.LastUsedAt, r.StartedAt)
	}
	if at == 0 || now.Sub(time.UnixMilli(at)) < idleDiskAfter {
		return false, false
	}
	return true, true
}

// freeStoppedDisks frees the tidyable disks on machineID ("": every machine), returning
// those freed (sweep: diskTidyable's).
func (e *Engine) freeStoppedDisks(machineID string, sweep bool) []Resource {
	now := time.Now()
	var freed []Resource
	for _, r := range e.resourcesOf(func(r Resource) bool { return machineID == "" || r.MachineID == machineID }) {
		ok, idle := e.diskTidyable(r, now, sweep)
		if !ok {
			continue
		}
		l := e.lock("start:" + r.ThreadID)
		if !l.TryLock() { // (starting: it may be about to use it)
			continue
		}
		if fr, err := e.resourceOf(r.ThreadID, r.Kind); err != nil {
			l.Unlock()
			continue
		} else if ok, idle = e.diskTidyable(fr, time.Now(), sweep); !ok { // (started or woken meanwhile)
			l.Unlock()
			continue
		}
		ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
		err := e.FreeResource(ctx, r.ThreadID, r.Kind)
		cancel()
		l.Unlock()
		if errors.Is(err, ErrNoResource) { // (freed meanwhile: a finished chat's reclaim)
			continue
		}
		if err != nil {
			log.Printf("chat %s: freeing its stopped %s: %v", r.ThreadID, r.Kind, err)
			continue
		}
		if idle {
			e.tellAgent(r.ThreadID, idleFreedNote(r.Kind))
		}
		freed = append(freed, r)
	}
	if len(freed) > 0 {
		log.Printf("freed the stopped disks of %d done, archived or idle chats", len(freed))
	}
	return freed
}

func idleFreedNote(kind string) string {
	switch kind {
	case KindBrowser:
		return "Switchboard freed your browser's stopped profile after a day unused (sign-ins, site data, downloads and uploads): the next browser starts fresh. Your workspace is unchanged."
	case KindAndroid:
		return "Switchboard freed your stopped Android device's disk after a day unused (its apps and data): the next start is a fresh device. Your workspace is unchanged."
	}
	return "Switchboard freed your stopped Docker VM's disk after a day unused (its images, containers and volumes): the next `docker` command starts a fresh one. Your workspace is unchanged."
}

// orphanChatDirs: the control plane's chat folders whose chat is gone (a delete whose files
// couldn't all be removed), left orphanAfter.
func (e *Engine) orphanChatDirs(now time.Time) []string {
	ents, err := os.ReadDir(filepath.Join(e.cfg.DataDir, "threads"))
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range ents {
		id := d.Name()
		if !d.IsDir() || !storageIDRe.MatchString(id) {
			continue
		}
		if fi, err := d.Info(); err != nil || now.Sub(fi.ModTime()) < orphanAfter {
			continue
		}
		if _, err := e.st.Thread(id); err == nil || !errors.Is(err, store.ErrNotFound) || e.liveRuntime(id) != nil || e.checks.beingDeleted(id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

// removeOrphanChatDirs removes them (each sweep tries again what failed), returning the
// space they took.
func (e *Engine) removeOrphanChatDirs() int64 {
	var freed int64
	for _, id := range e.orphanChatDirs(time.Now()) {
		l := e.lock("start:" + id)
		if !l.TryLock() {
			continue
		}
		dir := e.threadDir(id)
		n := cacheSize(dir)
		err := RemoveTree(dir, e.images.BaseTag())
		l.Unlock()
		if err != nil {
			log.Printf("removing the folder of deleted chat %s: %v", id, err)
			continue
		}
		freed += n
		log.Printf("removed the folder of deleted chat %s (%s)", id, HumanBytes(n))
	}
	return freed
}

func ownOf(rs []Resource) int64 {
	var n int64
	for _, r := range rs {
		n += r.Disk.Own
	}
	return n
}

// disksDone is a Tidy result's words for the disks it freed.
func disksDone(rs []Resource) string {
	if len(rs) == 0 {
		return "no stopped chat disks to free"
	}
	return fmt.Sprintf("the stopped disks of %d done, archived or idle chats (%s)", len(rs), HumanBytes(ownOf(rs)))
}
