package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Done: the user (or the agent that ran a job, once the user confirmed it was delivered)
// says a chat is finished. Its disk is freed at once rather than after finishedAfter, with
// its finished helpers: see cleanup.go for what stays. Nothing is freed while a workspace
// holds work its published branch doesn't (or while Switchboard can't tell), and a chat in
// the middle of a turn is freed only after that turn ends and its branch is published.
//
// Looking at a workspace is slow (seconds; minutes on a machine), and a chat can start a
// turn meanwhile without its start lock (a live runner takes mail itself). So a chat is
// freed only through freeIfUnchanged: read again after the check, it must still be
// archived and quiet, with no container start or turn since the check began.
//
// What's known of an archived chat's disk is its disk column: a Done request waiting for a
// turn to end ("done:<by>", or "discard:<by>" when the user chose to lose unsaved work),
// "kept" (unsaved work found: left alone until it changes) or "freed". It's forgotten when
// the chat is archived or brought back, and when its container starts.

// ErrMainChat: the project's orchestrator stays.
var ErrMainChat = errors.New("the project's main chat can't be marked done: it runs the project (mark its agents done instead)")

// DoneRefusal is why a chat can't be marked done now; Uncommitted lists unsaved work.
type DoneRefusal struct {
	Reason      string        `json:"error"`
	Uncommitted []Uncommitted `json:"uncommitted,omitempty"`
}

func (r *DoneRefusal) Error() string { return r.Reason }

// Uncommitted is work in one repository of a chat's workspace that would be lost. Repo is
// "" for entries in /work outside any repository.
type Uncommitted struct {
	Chat  string   `json:"chat"`
	Repo  string   `json:"repo"`
	Files []string `json:"files"` // git status lines ("M app.go", "?? notes.txt"), unpublished commits, stashes
}

// DoneResult: chats freed now, and chats freed once their current turn ends.
type DoneResult struct {
	Done  []string `json:"done"`
	Later []string `json:"later"`
}

type doneRequest struct {
	By      string
	Discard bool
}

const (
	diskKept  = "kept"
	diskFreed = "freed"
)

func (r doneRequest) disk() string {
	if r.Discard {
		return "discard:" + r.By
	}
	return "done:" + r.By
}

// closesQuestions: the user's own Done closes what the chats still ask; any other waits for the answer.
func (r doneRequest) closesQuestions() bool { return r.By == "user" || r.Discard }

func doneRequestOf(t *store.Thread) *doneRequest {
	if by, ok := strings.CutPrefix(t.Disk, "done:"); ok && by != "" {
		return &doneRequest{By: by}
	}
	if by, ok := strings.CutPrefix(t.Disk, "discard:"); ok && by != "" {
		return &doneRequest{By: by, Discard: true}
	}
	return nil
}

func (e *Engine) busy(id string) bool {
	rt := e.liveRuntime(id)
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.busy
}

func working(t *store.Thread) bool { return t.Status == "running" || t.Status == "starting" }

// quiet: archived, with nothing under way or about to start (no turn, no waiting message).
func (e *Engine) quiet(t *store.Thread) bool {
	if !t.Archived || working(t) || e.busy(t.ID) {
		return false
	}
	n, err := e.st.PendingMail(t.ID)
	return err == nil && n == 0 && !e.busy(t.ID) // (a runner takes mail itself: busy again after)
}

// turnMark changes whenever the chat's status does: its container starting, a turn.
func (e *Engine) turnMark(id string) int64 {
	evs, err := e.st.RecentEvents(id, []string{"status"}, 1)
	if err != nil || len(evs) == 0 {
		return 0
	}
	return evs[0].ID
}

// freeIfUnchanged frees a chat (under its start lock) whose workspace was checked since
// mark, if read again now nothing changed: still quiet and ok, and no container start or
// turn since the check began.
func (e *Engine) freeIfUnchanged(id string, mark int64, ok func(*store.Thread) bool) (*store.Thread, bool) {
	t, err := e.st.Thread(id)
	if err != nil || !e.quiet(t) || !ok(t) || e.turnMark(id) != mark {
		return nil, false
	}
	e.reclaim(t)
	return t, true
}

// setDisk records an archived chat's disk state and tells the apps (they show whether a
// chat may still hold unsaved work); false if it isn't archived (any more).
func (e *Engine) setDisk(id, disk string) bool {
	ok, _ := e.st.SetThreadDisk(id, disk)
	if ok {
		if t, err := e.st.Thread(id); err == nil {
			e.Emit(t.ProjectID, t.ID, "thread", t, false)
		}
	}
	return ok
}

// keepWork keeps a finished chat's workspace (unsaved work in it, found by a check that
// began at mark) and says why, once: on the chat, its parent (when parent: a Done it may
// have asked for; the finished-chat sweep's housekeeping stays in the chat's own transcript),
// and the agent that asked for Done. Nothing happens if the chat changed since.
func (e *Engine) keepWork(t *store.Thread, mark int64, why string, parent bool, also ...string) bool {
	if e.turnMark(t.ID) != mark {
		return false
	}
	if !e.setDisk(t.ID, diskKept) {
		return false // brought back meanwhile
	}
	e.goBG(func() { e.freeChatResources(t.ID) }) // (the workspace is kept, not its Docker's disk: resources.go)
	e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": why}, false)
	shown := map[string]bool{t.ID: true}
	tell := also
	if parent {
		tell = append([]string{t.ParentID}, also...)
	}
	for _, id := range tell {
		if id == "" || id == "user" || shown[id] {
			continue
		}
		shown[id] = true
		if x, err := e.st.Thread(id); err == nil {
			e.Emit(x.ProjectID, x.ID, "error", map[string]string{"message": e.agentLabel(t.ID) + ": " + why}, false)
		}
	}
	return true
}

// MarkDone marks a chat and its helpers done. by is "user" or the id of the agent's chat
// (itself, or an ancestor: the tool checks), or "merged". discard (the user's choice) frees
// workspaces even with unsaved work in them. Only the user's Done closes open questions.
func (e *Engine) MarkDone(ctx context.Context, id, by string, discard bool) (*DoneResult, error) {
	defer e.recallForgetChat(id) // (harmless if it isn't done after all: it's given passages again)
	t, err := e.st.Thread(id)
	if err != nil {
		return nil, err
	}
	if isMainChat(t) {
		return nil, ErrMainChat
	}
	if isConsult(t) { // a consult agent marked done ends (it has no disk of its own: consult.go)
		if openConsult(t) {
			e.endConsult(t.ID, outcomeCancelled, "it was marked done")
		}
		return &DoneResult{Done: []string{t.ID}, Later: []string{}}, nil
	}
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
	var now, later, consults []*store.Thread
	for _, c := range all {
		if isConsult(c) { // its consult agents end, once nothing refuses it (consult.go)
			if openConsult(c) {
				consults = append(consults, c)
			}
			continue
		}
		if c.DoneBy != "" {
			continue // already done
		}
		if working(c) && !(c == t && (by == "user" || by == t.ID)) {
			return nil, &DoneRefusal{Reason: fmt.Sprintf("%s is still working: wait for it to finish (or stop it) first", e.agentLabel(c.ID))}
		}
		if e.busy(c.ID) { // in a turn: its branch is published when the turn ends
			if discard && c != t { // its last turn's work isn't something the user saw
				return nil, &DoneRefusal{Reason: fmt.Sprintf("%s is finishing a turn: try again in a moment", e.agentLabel(c.ID))}
			}
			later = append(later, c)
		} else {
			now = append(now, c)
		}
	}
	if !(doneRequest{By: by, Discard: discard}).closesQuestions() {
		if err := e.questionsHoldDone(all); err != nil {
			return nil, err
		}
	}
	endConsults := func() {
		for _, c := range consults {
			e.endConsult(c.ID, outcomeCancelled, whyAskerDone)
		}
	}
	if len(now)+len(later) == 0 {
		endConsults()
		return &DoneResult{Done: []string{}, Later: []string{}}, nil
	}
	for _, c := range now {
		e.starts.giveUp(c.ID) // (a start under way would hold this up: done means nothing more to start)
	}
	unlock := e.lockStarts(now) // nothing starts them (and no sweep looks) meanwhile
	defer func() {
		unlock()
		for _, c := range now { // a message that came meanwhile found them locked
			if n, _ := e.st.PendingMail(c.ID); n > 0 && !e.checks.beingDeleted(c.ID) { // (a start would hold up the delete)
				e.wake(c.ID)
			}
		}
	}()
	now = slices.DeleteFunc(slices.Clone(now), func(c *store.Thread) bool { // (another Done finished it before this one had the locks)
		cur, err := e.st.Thread(c.ID)
		return err == nil && cur.DoneBy != ""
	})
	nowIDs := make([]string, len(now))
	for i, c := range now {
		nowIDs[i] = c.ID
	}
	ctx, endChecks := e.checks.begin(ctx, nowIDs...) // a delete of any of them gives up all its checks (it waits for every lock)
	defer endChecks()
	check := now
	if by == t.ID && e.busy(t.ID) { // an agent marking itself has just published: tell it now
		check = append(append([]*store.Thread{}, now...), t)
	}
	marks := map[string]int64{}
	var work []Uncommitted
	for _, c := range check {
		marks[c.ID] = e.turnMark(c.ID) // before looking: what changes during the look shows
		if discard {
			continue
		}
		w, err := e.unsaved(ctx, c)
		if err != nil {
			return nil, &DoneRefusal{Reason: fmt.Sprintf("Can't check %s for unsaved work: %v", e.agentLabel(c.ID), err)}
		}
		work = append(work, w...)
	}
	if len(work) > 0 {
		return nil, &DoneRefusal{Reason: unsavedReason(work), Uncommitted: work}
	}
	req := doneRequest{By: by, Discard: discard}
	res := &DoneResult{Done: []string{}, Later: []string{}}
	marked := append(later, now...)
	if err := func() error {
		defer e.lockAsks(all)()
		if !req.closesQuestions() { // (the check took a while: one may have asked meanwhile)
			if err := e.questionsHoldDone(all); err != nil {
				return err
			}
		}
		for _, c := range marked {
			if err := e.SetArchived(c.ID, true); err != nil {
				return err
			}
			e.setDisk(c.ID, req.disk())
		}
		return nil
	}(); err != nil {
		return nil, err
	}
	endConsults()
	for _, c := range later { // freed by finishDone when the turn ends (run_finished)
		res.Later = append(res.Later, c.ID)
		if c == t && by == "user" && working(c) {
			if rt := e.liveRuntime(c.ID); rt != nil {
				rt.push(Command{Type: "cancel"}) // not Stop: the runner still publishes, and mail stays
			}
		}
	}
	for _, c := range now {
		freed := e.completeDone(ctx, c.ID, marks[c.ID])
		if !freed && !e.busy(c.ID) { // it changed since its check, but no turn is running: again
			freed = e.completeDone(ctx, c.ID, checkNow)
		}
		if freed {
			res.Done = append(res.Done, c.ID)
		} else {
			res.Later = append(res.Later, c.ID)
		}
	}
	res.Later = slices.DeleteFunc(res.Later, func(id string) bool { // (brought back meanwhile: it asks the user something, or got more work)
		c, err := e.st.Thread(id)
		return err == nil && !c.Archived
	})
	return res, nil
}

// finishDone frees a chat whose done request waited for its turn to end.
func (e *Engine) finishDone(id string) {
	if t, err := e.st.Thread(id); err != nil || doneRequestOf(t) == nil {
		return
	}
	l := e.lock("start:" + id)
	l.Lock()
	freed := false
	defer func() {
		if n, _ := e.st.PendingMail(id); freed && n > 0 && !e.checks.beingDeleted(id) {
			e.wake(id)
		}
	}()
	defer l.Unlock()
	ctx, cancel := context.WithTimeout(e.bgCtx, 3*time.Minute)
	defer cancel()
	freed = e.completeDone(ctx, id, checkNow)
}

const checkNow = -1

// completeDone frees a chat with a done request, under its start lock. mark is when
// MarkDone's check of it began; checkNow: check now. With unsaved work (or when it can't be
// checked) the request is dropped and the chat stays archived with its workspace (kept).
func (e *Engine) completeDone(ctx context.Context, id string, mark int64) bool {
	t, err := e.st.Thread(id)
	if err != nil {
		return false
	}
	req := doneRequestOf(t)
	if req == nil || !e.quiet(t) {
		return false // brought back, or a turn under way: its run_finished comes back here
	}
	if mark == checkNow {
		mark = e.turnMark(id)
		if !req.Discard {
			work, err := e.unsaved(ctx, t)
			if errors.Is(err, errChatDeleted) {
				return false // (nothing to say: it goes)
			}
			if err != nil { // (its machine is offline): the request goes, the sweep looks again later
				if e.turnMark(id) == mark && e.setDisk(id, "") {
					e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": "Not marked done: Switchboard can't check its workspace for unsaved work (" +
						err.Error() + "). The chat is archived with its workspace kept."}, false)
				}
				return false
			}
			if len(work) > 0 {
				e.keepWork(t, mark, "Not marked done: "+unsavedReason(work)+" The chat is archived with its workspace kept.", true, req.By)
				return false
			}
		}
	}
	same := func(x *store.Thread) bool { r := doneRequestOf(x); return r != nil && *r == *req }
	defer e.lockAsks([]*store.Thread{t})() // (no question comes between this look and done)
	if !req.closesQuestions() && len(e.stoppableQuestions(id)) > 0 {
		e.takeBackDone(t, req)
		return false
	}
	t, ok := e.freeIfUnchanged(id, mark, same)
	if !ok {
		return false
	}
	if ok, _ := e.st.SetThreadDone(id, req.By); !ok {
		return false // brought back as it was freed: it starts fresh from its branch
	}
	t.DoneBy, t.Disk = req.By, diskFreed
	e.closeOpenQuestions(t.ID, closedByDone) // the user's own Done (askclose.go: another waits for the answer)
	e.dropApprovals(t)                       // nothing more goes out from it
	if !working(t) {
		e.setStatus(t, "done")
	}
	e.Emit(t.ProjectID, t.ID, "thread", t, false)
	payload := map[string]string{"chat": t.ID, "by": req.By}
	e.Emit(t.ProjectID, t.ID, "chat_done", payload, false)
	if t.ParentID != "" {
		e.Emit(t.ProjectID, t.ParentID, "chat_done", payload, false)
		e.tickMerged(t.ParentID) // (the item it was linked to: todocheck.go)
	}
	return true
}

// dropApprovals closes a done chat's push and pull-request approvals still waiting for the
// user, as declined (the user's rule: a chat marked done sends nothing more out). Its staged
// commits go; it isn't told. Its proposals to save a skill, an automation or a setup script
// stay: they're the user's to keep.
func (e *Engine) dropApprovals(t *store.Thread) {
	for _, action := range []string{"push_branch", "open_pull_request"} {
		ids, _ := e.st.PendingInboxItems(t.ID, action)
		for _, id := range ids {
			it, err := e.st.AnswerInbox(id, "deny")
			if err != nil { // (answered meanwhile)
				continue
			}
			if a, err := approvalFields(it.Body); err == nil {
				e.dropStage(it.ProjectID, a["repo"], a["key"])
			}
			e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": false, "action": action,
				"outcome": "done", "message": "The chat was marked done"}, false)
		}
	}
}

// unsavedReason explains unsaved work to the user and to agents: names are quoted and cut
// short (they're the agent's, and this text reaches agents).
func unsavedReason(work []Uncommitted) string {
	var parts []string
	for _, w := range work {
		files := w.Files
		if len(files) > 10 {
			files = append(files[:10:10], fmt.Sprintf("and %d more", len(w.Files)-10))
		}
		q := make([]string, len(files))
		for i, f := range files {
			q[i] = strconv.Quote(cut(f, 120))
		}
		where := "in " + strconv.Quote(cut(w.Repo, 60))
		if w.Repo == "" {
			where = "in /work, outside the repositories"
		}
		parts = append(parts, fmt.Sprintf("%s %s: %s", w.Chat, where, strings.Join(q, ", ")))
	}
	return "There is work that isn't committed and published (" + strings.Join(parts, "; ") + "). Commit it in a project repository " +
		"(and end the turn so it's published) first. Files git ignores and the chat's home aren't checked, and go with it."
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// isDescendant: t is under ancestor (not ancestor itself).
func (e *Engine) isDescendant(t *store.Thread, ancestor string) bool {
	for cur, d := t, 0; cur.ParentID != "" && d < 20; d++ {
		if cur.ParentID == ancestor {
			return true
		}
		p, err := e.st.Thread(cur.ParentID)
		if err != nil {
			return false
		}
		cur = p
	}
	return false
}

// markDoneTool is switchboard_mark_done: an agent marks itself (helpers only) or one of
// its own descendants done.
func (e *Engine) markDoneTool(ctx context.Context, t *store.Thread, chat string) (string, error) {
	target := t
	if chat != "" && chat != t.ID {
		c, err := e.st.Thread(chat)
		if err != nil || !e.isDescendant(c, t.ID) {
			return "", fmt.Errorf("you can mark only yourself or the agents you started (and theirs) done; %q isn't one of them", cut(chat, 40))
		}
		target = c
	} else if t.Kind != "sub" {
		return "", fmt.Errorf("only an agent another chat started can mark itself done; give the id of one of the agents you started as chat")
	}
	res, err := e.MarkDone(ctx, target.ID, t.ID, false)
	if err != nil {
		return "", err
	}
	if target == t {
		return "Marked done. Your workspace is freed once this turn ends (if all your work is committed and published by then). End your turn now.", nil
	}
	out := "Marked done."
	if len(res.Done) > 0 {
		out += " Freed: " + strings.Join(res.Done, ", ") + "."
	}
	if len(res.Later) > 0 {
		out += " Freed when their current turn ends: " + strings.Join(res.Later, ", ") + "."
	}
	return out, nil
}

// unsaved lists what a chat's workspace holds that Switchboard's copies don't: changed and
// untracked files (in every worktree), commits (on HEAD, local branches, tags, worktrees)
// that no branch or tag of the project's repository copies or upstream copies has (so a failed
// publish, here or from a machine, counts), stashes, and anything in /work outside a
// repository but the scratch directory and files the chat keeps already (keptAlready).
func (e *Engine) unsaved(ctx context.Context, t *store.Thread) ([]Uncommitted, error) {
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return nil, err
	}
	tips, ours := map[string][]string{}, map[string]bool{}
	for _, r := range ProjectRepos(p) {
		ours[r.Name] = true
		for _, dir := range []string{e.mirrorPath(p.ID, r.Name), e.upstreamPath(p.ID, r.Name)} {
			for _, sha := range ReadRefs(dir) {
				tips[r.Name] = append(tips[r.Name], sha)
			}
			// and their tags: a clone has the upstream's tags, and one on a commit no branch
			// has (an old release tag) is published all the same
			tips[r.Name] = append(tips[r.Name], ReadTagTips(dir)...)
		}
		slices.Sort(tips[r.Name]) // (the mirror and the upstream copy share most of them)
		tips[r.Name] = slices.Compact(tips[r.Name])
	}
	check := e.checkWorkspace
	if check == nil {
		check = e.workspaceStatus
	}
	ctx, end := e.checks.begin(ctx, t.ID)
	defer end()
	if errors.Is(context.Cause(ctx), errChatDeleted) {
		return nil, errChatDeleted // (not begun at all: the delete waits for this lock)
	}
	repos, err := check(ctx, t, tips)
	if errors.Is(context.Cause(ctx), errChatDeleted) {
		return nil, errChatDeleted
	}
	if err != nil {
		return nil, err
	}
	var out []Uncommitted
	var others []string
	for _, r := range repos {
		if r.NotRepo {
			if !e.keptAlready(t.ID, r) {
				others = append(others, r.Repo)
			}
			continue
		}
		why := append([]string{}, r.Files...)
		if r.Commits > 0 {
			s := fmt.Sprintf("%d commit(s) not published", r.Commits)
			if !ours[r.Repo] {
				s += " (not one of the project's repositories, and not on its own remote)"
			}
			why = append(why, s)
		}
		if r.Stashes > 0 {
			why = append(why, fmt.Sprintf("%d stash(es)", r.Stashes))
		}
		if len(why) > 0 {
			out = append(out, Uncommitted{Chat: t.ID, Repo: r.Repo, Files: why})
		}
	}
	if len(others) > 0 {
		out = append(out, Uncommitted{Chat: t.ID, Repo: "", Files: others})
	}
	return out, nil
}

// errChatDeleted: a workspace check given up because its chat is being deleted.
var errChatDeleted = errors.New("the chat is being deleted")

// errStartGivenUp: the user stopped the chat, or marked it done, while it was starting.
var errStartGivenUp = errors.New("the user stopped the chat while it was starting")

// workspaceChecks: the workspace checks under way on each chat, and the chats being deleted.
// A check runs under the chat's start lock (Done, the finished-chat sweep), which a delete
// takes too, and takes seconds, minutes on a machine, or until its timeout when the
// machine doesn't answer: so a delete cancels them rather than wait (and a chat it waits
// for starts none). A machine's check is given up at once (the machine finishes it on its
// own); one here in Docker still waits for its container's create and removal, a second or
// two (more on a busy Docker): what checkContainer needs to leave nothing behind.
type workspaceChecks struct {
	mu       sync.Mutex
	n        uint64
	running  map[string]map[uint64]context.CancelCauseFunc
	deleting map[string]int
}

// begin: a context for checks made under the start locks of chats ids (a check of one, or
// Done's checks of a tree, which holds all their locks throughout), cancelled when a delete
// of any of them begins (or began already), and the function to call when it's over.
func (w *workspaceChecks) begin(ctx context.Context, ids ...string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range ids {
		if w.deleting[id] > 0 {
			cancel(errChatDeleted)
			return ctx, func() {}
		}
	}
	if w.running == nil {
		w.running = map[string]map[uint64]context.CancelCauseFunc{}
	}
	w.n++
	n := w.n
	for _, id := range ids {
		if w.running[id] == nil {
			w.running[id] = map[uint64]context.CancelCauseFunc{}
		}
		w.running[id][n] = cancel
	}
	return ctx, func() {
		w.mu.Lock()
		for _, id := range ids {
			delete(w.running[id], n)
			if len(w.running[id]) == 0 {
				delete(w.running, id)
			}
		}
		w.mu.Unlock()
		cancel(nil)
	}
}

// beingDeleted: a delete of the chat is under way (waiting for its start lock, or holding it).
func (w *workspaceChecks) beingDeleted(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deleting[id] > 0
}

// giveUp cancels what's under way for a chat (a start: e.starts) with errStartGivenUp.
func (w *workspaceChecks) giveUp(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, cancel := range w.running[id] {
		cancel(errStartGivenUp)
	}
}

// deleteBegins cancels the chats' checks under way, and those that begin until the delete is
// over (the function it returns).
func (w *workspaceChecks) deleteBegins(ids []string) func() {
	w.mu.Lock()
	if w.deleting == nil {
		w.deleting = map[string]int{}
	}
	for _, id := range ids {
		w.deleting[id]++
		for _, cancel := range w.running[id] {
			cancel(errChatDeleted)
		}
	}
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		for _, id := range ids {
			if w.deleting[id]--; w.deleting[id] <= 0 {
				delete(w.deleting, id)
			}
		}
		w.mu.Unlock()
	}
}

// keptAlready: the contents of every non-empty file of an entry outside the repositories
// are a file the chat keeps itself (its agent attached it, or the user sent it), so freeing
// the entry loses nothing but its names and empty files. An entry the check couldn't hash
// completely, or one from a machine too old to hash, isn't.
func (e *Engine) keptAlready(threadID string, r RepoStatus) bool {
	if !r.Hashed {
		return false
	}
	if len(r.Sums) == 0 {
		return true
	}
	kept, err := e.st.ThreadBlobs(threadID)
	if err != nil {
		return false
	}
	for _, sha := range r.Sums {
		b, err := e.st.Blob(sha)
		if err != nil || !kept[sha] {
			return false
		}
		if fi, err := os.Stat(e.BlobPath(sha)); err != nil || !fi.Mode().IsRegular() || fi.Size() != b.Size {
			return false
		}
	}
	return true
}

type workspaceCheck func(ctx context.Context, t *store.Thread, tips map[string][]string) ([]RepoStatus, error)

// workspaceStatus reads a chat's workspace where it is: here, or on its machine. A machine
// that's offline can't be read, so the answer is an error, never a guess.
func (e *Engine) workspaceStatus(ctx context.Context, t *store.Thread, tips map[string][]string) ([]RepoStatus, error) {
	switch m := e.homeMachine(t); m {
	case "":
		return nil, nil // never started: no workspace anywhere
	case store.LocalMachine:
		work := e.threadDir(t.ID) + "/work"
		if _, err := os.Lstat(work); errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		image, _, err := e.EnsureBaseImage(ctx, func(string) {})
		if err != nil {
			return nil, err
		}
		return WorkspaceStatus(ctx, image, work, tips)
	default:
		if _, err := e.st.Machine(m); errors.Is(err, store.ErrNotFound) {
			return nil, nil // the machine was removed, and its copies with it
		}
		if !e.machineReady(ctx, m) { // (restarting: back within seconds)
			return nil, fmt.Errorf("its machine is offline")
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		data, err := e.commandData(ctx, m, "workspace", map[string]any{"thread_id": t.ID, "tips": tips})
		if err != nil {
			return nil, err
		}
		var out []RepoStatus
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, fmt.Errorf("its machine answered with something unexpected (update it?)")
		}
		return out, nil
	}
}

// RepoStatus is one top-level entry of a workspace: a repository, as git there sees it, or
// (NotRepo) anything else, with the SHA-256 of each of its non-empty files when Hashed (all
// of them were: no links or special files, within the check's size limits).
type RepoStatus struct {
	Repo    string   `json:"repo"`
	NotRepo bool     `json:"not_repo,omitempty"`
	Sums    []string `json:"sums,omitempty"`
	Hashed  bool     `json:"hashed,omitempty"`
	Commits int      `json:"commits"` // on HEAD, local branches, tags or worktrees, and on no known tip
	Stashes int      `json:"stashes"`
	Files   []string `json:"files"` // changed and untracked (not ignored) files, as git status shows them
}

// WorkspaceStatus reads a workspace (work) with git in a throwaway container with no
// network that sees only that workspace, read-only, at /work (where worktrees expect it):
// the workspace is agent-written, so host git never runs in it, and filters its config
// names are switched off. tips: per repository, the commits known to be kept (branch tips
// of the project's copies). Used here and by machines.
func WorkspaceStatus(ctx context.Context, image string, work string, tips map[string][]string) ([]RepoStatus, error) {
	if fi, err := os.Lstat(work); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("the workspace isn't a directory")
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	sep, name := "SB-"+hex.EncodeToString(b), "sb-check-"+hex.EncodeToString(b[:8])
	var in strings.Builder
	in.WriteString(sep + "\n")
	for repo, shas := range tips {
		for _, sha := range shas {
			if ValidSHA(sha) && !strings.ContainsAny(repo, " \n") {
				in.WriteString(repo + " " + sha + "\n")
			}
		}
	}
	out, err := checkContainer(ctx, 90*time.Second, name, in.String(), 8<<20, "--user", threadOwner(work).RunAs(), // (as the chat: chatuser.go)

		"--cpus", "1", "--read-only", "--tmpfs", "/tmp:rw,size=32m,mode=1777", "-v", work+":/work:ro",
		image, "timeout", "80", "sh", "-c", workspaceScript, "sh")
	if err != nil {
		return nil, fmt.Errorf("checking the workspace: %w", err)
	}
	return parseWorkspace(out, sep)
}

// checkContainer runs a throwaway check container (no network, no capabilities; args are the
// rest of its docker create command, ending with the image and its command) with stdin as its
// input, and returns its output (at most max bytes, or an error). Created first, and not cut
// short with the check: a "docker run" killed while Docker is still creating its container
// leaves one that appears only after the removal has looked for it (a busy Docker takes
// seconds to create one). It's removed however the check ends.
func checkContainer(ctx context.Context, timeout time.Duration, name, stdin string, max int, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer func() { // a check cut short leaves no container behind
		rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rcancel()
		_ = exec.CommandContext(rctx, "docker", "rm", "-f", name).Run()
	}()
	cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Minute)
	_, err := docker(cctx, append([]string{"create", "--rm", "-i", "--name", name, "--pull=never", "--network", "none",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "128", "--memory", "512m",
		"--label", "switchboard=1", "--label", "switchboard.check=" + checkTag, "-e", "HOME=/tmp",
		"-e", "GIT_ALLOW_PROTOCOL=", "-e", "GIT_NO_LAZY_FETCH=1"}, args...)...)
	ccancel()
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dockerFresh([]string{"start"})
	cmd := exec.CommandContext(ctx, "docker", "start", "-a", "-i", name)
	cmd.Stdin = strings.NewReader(stdin)
	out := &capped{max: max}
	errs := &capped{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = out, errs
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(errs.b.String()))
	}
	if out.over {
		return "", fmt.Errorf("too much output")
	}
	return out.b.String(), nil
}

// checkTag labels check containers (tests find their own by it).
var checkTag = "1"

// capped keeps at most max bytes of output and notes whether there was more.
type capped struct {
	b    bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > c.max {
		c.over = true
		return len(p), nil
	}
	return c.b.Write(p)
}

// checkoutGit is for scripts that look at agent-written checkouts: G is git with nothing
// their config names running (no system or user config; hooks, fsmonitor, signatures and
// every protocol off, by the environment, which a checkout's own protocol.<name>.allow can't
// turn back on, and no lazy fetch from a promisor remote) and its output going nowhere but its
// own stdout (descriptor 3 closed), and neutralize switches off the filters the current
// worktree's config names (they'd run during status). Both need a writable /tmp.
const checkoutGit = `export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_OPTIONAL_LOCKS=0 GIT_TERMINAL_PROMPT=0 GIT_ALLOW_PROTOCOL= GIT_NO_LAZY_FETCH=1
G() {
  git --no-optional-locks -c core.fsmonitor=false -c core.hooksPath=/dev/null -c core.quotePath=false \
    -c core.untrackedCache=false -c core.attributesFile=/dev/null -c protocol.allow=never -c 'safe.directory=*' \
    -c log.showSignature=false -c gpg.program=false "$@" 3>&-
}
# submodules: the checked-out submodules (git would run status in each, under its own config,
# filters and all, which neutralize doesn't reach: they're left out of status, and named)
submodules() {
  G ls-files -s 2>/dev/null | awk '$1 == "160000" { sub(/^[^\t]*\t/, ""); print }' | while IFS= read -r x; do
    if [ -e "$x/.git" ]; then echo "$x"; fi
  done
}
neutralize() {
  export GIT_CONFIG_COUNT=0
  n=0
  G config --name-only --get-regexp '^filter\.' > /tmp/f 2>/dev/null || :
  while IFS= read -r k; do
    f=${k#filter.}; f=${f%.*}
    for v in clean smudge process; do export "GIT_CONFIG_KEY_$n=filter.$f.$v" "GIT_CONFIG_VALUE_$n="; n=$((n+1)); done
    export "GIT_CONFIG_KEY_$n=filter.$f.required" "GIT_CONFIG_VALUE_$n=false"; n=$((n+1))
  done < /tmp/f
  export GIT_CONFIG_COUNT=$n
}`

// Every line the script prints starts with the separator (read from stdin, unknown to the
// agent), then a kind: "repo NAME" opens a repository, followed by "commits N",
// "stashes N" and "file LINE" (git status lines, other worktrees' prefixed with their
// path); "other NAME" is an entry in /work outside any repository, followed by "sum SHA256"
// for each of its non-empty files and "hashed" when that's all of it; "end" closes the output.
// Any failure fails the whole check.
//
// What runs here reads agent-written repositories, so nothing a repository names may decide
// the answer: results go only to descriptor 3 (the container's output), which no program
// git starts inherits, and their own output goes to /dev/null or a file that is read back
// as "file" lines; filters the repository's or a worktree's config names are switched off
// for each worktree before git looks at it; signatures, hooks and the fsmonitor are off;
// stashes are counted from the reflog; a detached worktree HEAD must be a commit id.
// standInNames are the stand-ins' mount points in /work, as a shell case pattern. On the host
// each is Switchboard's empty file or directory, which the check passes over; one with
// something in it was there before the stand-in covered it (an older chat), and is listed
// like any other entry. (TestStandInNames keeps it in step with shadowMounts.)
//
// scratchName (/work/.scratch) is where agents are told to put throwaway output (logs,
// screenshots, recordings): the check passes over it, worktrees in it included, so it goes
// with the workspace. So do a log or pid file at the top of /work (a server started there
// with "> app.log &"), and in a repository that isn't the project's, commits its own
// remotes have: those kept finished chats' workspaces for nothing.
// (Repository names can't start with a dot, so it's never a repository.)
const standInNames = `AGENTS.md|CLAUDE.md|CONTEXT.md|opencode.json|opencode.jsonc|.opencode`

const scratchName = ".scratch"

const workspaceScript = `set -e
IFS= read -r sep
cat > /tmp/tips
exec 3>&1 >/dev/null
out() { printf '%s %s\n' "$sep" "$*" >&3; }
` + checkoutGit + `
hex() { v=$1; case "$v" in *[!0-9a-f]*) return 1 ;; esac; [ ${#v} -eq 40 ] || [ ${#v} -eq 64 ]; }
shown() { printf %s "$1" | tr '\n\r' '??'; }
files() {
  nf=0
  while IFS= read -r x; do nf=$((nf+1)); if [ $nf -le 200 ]; then out file "$1$x"; fi; done
  if [ $nf -gt 200 ]; then out file "$1and $((nf-200)) more"; fi
}
status() {
  G status --porcelain --untracked-files=all --ignore-submodules=all > /tmp/s || return 1
  submodules | while IFS= read -r x; do echo "$x: a submodule, not checked"; done >> /tmp/s
  files "$1" < /tmp/s
}
# sums: an entry outside the repositories, as the SHA-256 of each non-empty file, then
# "hashed" when that's all of it. Links, special files, anything unreadable, more than 200
# files or more bytes than the budget left (for every entry together, so the check stays
# quick; apparent sizes, so a sparse or compressed file can't slip past) and it's left at
# its name: listed as unsaved.
budget=268435456 # bytes
sums() {
  [ ! -L "$1" ] || return 0
  if ! find "$1" ! -type d ! -type f -print -quit > /tmp/odd 2>&1 || [ -s /tmp/odd ]; then return 0; fi
  find "$1" -type f -printf '%s\n' > /tmp/sizes 2>/dev/null || return 0
  [ "$(wc -l < /tmp/sizes)" -le 200 ] || return 0
  n=0
  while read -r z; do
    case "$z" in ''|*[!0-9]*) return 0 ;; esac
    n=$((n+z))
    [ "$n" -le "$budget" ] || return 0
  done < /tmp/sizes
  budget=$((budget-n))
  find "$1" -type f -size +0c -exec sh -c 'for f; do sha256sum < "$f" || exit 1; done' sh {} + > /tmp/sums 2>/dev/null || return 0
  while read -r s _; do out sum "$s"; done < /tmp/sums
  out hashed
}
for d in /work/* /work/.[!.]* /work/..?*; do
  [ -e "$d" ] || [ -L "$d" ] || continue
  name=${d#/work/}
  case "$name" in
    ` + scratchName + `|.sb-cloning) # throwaway output (the prompts say so), and the runner's unfinished clones: nothing to keep
      if [ -d "$d" ] && [ ! -L "$d" ]; then continue; fi ;;
    # a process's log or pid file (a server started with "> app.log &"): output, not work
    *.log|*.pid|nohup.out)
      if [ -f "$d" ] && [ ! -L "$d" ]; then continue; fi ;;
    # Switchboard's stand-ins' mount points (shadow.go): nothing to keep while empty
    ` + standInNames + `)
      if [ ! -L "$d" ] && { { [ -f "$d" ] && [ ! -s "$d" ]; } || { [ -d "$d" ] && [ -z "$(ls -A "$d" 2>/dev/null || echo unreadable)" ]; }; }; then continue; fi ;;
  esac
  if [ -L "$d" ] || [ ! -d "$d" ] || [ ! -e "$d/.git" ]; then out other "$(shown "$name")"; sums "$d"; continue; fi
  cd "$d"
  neutralize
  out repo "$name"
  : > /tmp/revs
  while read -r r s; do if [ "$r" = "$name" ]; then echo "^$s" >> /tmp/revs; fi; done < /tmp/tips
  # not one of the project's repositories (no copy of Switchboard's to compare with): what
  # its own remotes have is published there (a clone's history), the rest is the agent's
  if [ ! -s /tmp/revs ]; then G for-each-ref --format='^%(objectname)' refs/remotes >> /tmp/revs; fi
  if h=$(G rev-parse -q --verify 'HEAD^{commit}'); then hex "$h"; echo "$h" >> /tmp/revs; fi
  common=$(G rev-parse --git-common-dir)
  case "$common" in /*) ;; *) common="$d/$common" ;; esac
  for w in "$common"/worktrees/*/; do
    [ -d "$w" ] || continue
    raw=$(cat "$w/HEAD")
    case "$raw" in
      "ref: "*) wh=$(G --git-dir="$w" rev-parse -q --verify 'HEAD^{commit}' 2>/dev/null) || wh= ;;
      *) wh=$raw ;;
    esac
    if [ -n "$wh" ]; then hex "$wh"; echo "$wh" >> /tmp/revs; fi
    gd=$(cat "$w/gitdir")
    p=${gd%/.git}
    case "$p" in
      /work/` + scratchName + `/*) ;; # a throwaway worktree: its changes go with it (its commits are counted above)
      /work/*) # (one that's gone has nothing left to lose but its commits, counted above)
        if [ -d "$p" ]; then (cd "$p" && neutralize && status "worktree $(shown "$p"): ") || out file "worktree $(shown "$p"): can't be read"; fi ;;
      *) out file "worktree $(shown "$p"): outside /work, not checked" ;;
    esac
  done
  c=$(G rev-list --count --ignore-missing --branches --tags --stdin < /tmp/revs)
  out commits "$c"
  st=0
  if G rev-parse -q --verify refs/stash > /dev/null; then st=$(G rev-list --walk-reflogs --count refs/stash); fi
  out stashes "$st"
  status ""
done
out end`

func parseWorkspace(out, sep string) ([]RepoStatus, error) {
	bad := fmt.Errorf("couldn't read the workspace")
	var repos []RepoStatus
	var cur *RepoStatus
	counts, ended := 0, false // a repository must report both of its counts
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		rest, ok := strings.CutPrefix(l, sep+" ")
		if !ok {
			continue // not ours (a warning git printed)
		}
		if ended {
			return nil, bad
		}
		kind, val, _ := strings.Cut(rest, " ")
		val = strings.ToValidUTF8(cut(val, 300), "�")
		if (kind == "end" || kind == "repo" || kind == "other") && cur != nil && !cur.NotRepo && counts != 2 {
			return nil, bad
		}
		var err error
		switch {
		case kind == "sum" || kind == "hashed":
			if cur == nil || !cur.NotRepo || cur.Hashed || (kind == "sum" && (len(val) != 64 || !ValidSHA(val))) {
				return nil, bad
			}
			if kind == "hashed" {
				cur.Hashed = true
			} else {
				cur.Sums = append(cur.Sums, val)
			}
		case kind == "end":
			ended = true
		case kind == "repo" || kind == "other":
			repos = append(repos, RepoStatus{Repo: val, NotRepo: kind == "other", Files: []string{}})
			cur, counts = &repos[len(repos)-1], 0
		case cur == nil || cur.NotRepo:
			return nil, bad
		case kind == "commits":
			cur.Commits, err = strconv.Atoi(strings.TrimSpace(val))
			counts++
		case kind == "stashes":
			cur.Stashes, err = strconv.Atoi(strings.TrimSpace(val))
			counts++
		case kind == "file":
			if v := strings.TrimSpace(val); v != "" {
				cur.Files = append(cur.Files, v)
			}
		default:
			return nil, bad
		}
		if err != nil {
			return nil, bad
		}
	}
	if !ended {
		return nil, bad
	}
	return repos, nil
}
