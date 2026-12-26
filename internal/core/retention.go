package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Deleting archived chats in bulk (the user's "Delete archived…"), and on their own after a
// while (the retention setting). Deleting a chat takes everything it owned, as DeleteChat
// does: its helpers, container, workspace and home wherever it ran, branch, transcript,
// artifacts it made, and the attachments nothing else refers to. Pushed branches and pull
// requests on GitHub or GitLab, project memory and other chats' artifacts stay.

// ArchiveDeletion: what a bulk delete takes (with helpers) and what it leaves, and why.
type ArchiveDeletion struct {
	Deleted   []string        `json:"deleted"`
	Skipped   []SkippedDelete `json:"skipped"`
	roots     []string        // the chats deleted with their helpers
	projectID string
	discard   bool // what the chats still hold goes with them
}

// SkippedDelete is a chat a bulk delete left: why in words, and as one of the keep… codes.
type SkippedDelete struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	Code   string `json:"code"`
}

// PlanArchiveDelete decides which archived chats of a project go: the ones given, or (ids
// empty) all archived more than olderThan ago (0: all). One that holds unsaved work, or whose
// workspace wasn't checked, stays unless discard. DeleteArchived then deletes them, each
// looked at once more first (and its branch, which takes too long to wait for here).
func (e *Engine) PlanArchiveDelete(projectID string, ids []string, olderThan time.Duration, discard bool) (*ArchiveDeletion, error) {
	if _, err := e.st.Project(projectID); err != nil {
		return nil, err
	}
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return nil, err
	}
	byID := map[string]*store.Thread{}
	for i := range threads {
		byID[threads[i].ID] = &threads[i]
	}
	res := &ArchiveDeletion{Deleted: []string{}, Skipped: []SkippedDelete{}, projectID: projectID, discard: discard}
	if len(ids) == 0 {
		cut := time.Now().Add(-olderThan)
		for i := range threads {
			if threads[i].Archived && time.UnixMilli(threads[i].Updated).Before(cut) {
				ids = append(ids, threads[i].ID)
			}
		}
	}
	// parents first: a chat deleted with its parent counts as deleted
	depth := func(id string) int {
		d := 0
		for t := byID[id]; t != nil && t.ParentID != "" && d < 20; t, d = byID[t.ParentID], d+1 {
		}
		return d
	}
	slices.SortStableFunc(ids, func(a, b string) int { return depth(a) - depth(b) })
	taken := map[string]bool{}
	for _, id := range ids {
		if taken[id] {
			continue
		}
		t := byID[id]
		if t == nil {
			res.Skipped = append(res.Skipped, SkippedDelete{id, "not a chat of this project", keepGone})
			continue
		}
		all, err := e.subtree(t)
		if err != nil {
			return nil, err
		}
		if code, why := e.bulkGuard(all, discard); code != "" {
			res.Skipped = append(res.Skipped, SkippedDelete{id, why, code})
			continue
		}
		res.roots = append(res.roots, id)
		for _, c := range all {
			if !taken[c.ID] {
				taken[c.ID] = true
				res.Deleted = append(res.Deleted, c.ID)
			}
		}
	}
	return res, nil
}

// Why a bulk delete leaves a chat, for the apps.
const (
	keepMain        = "main"
	keepNotArchived = "not_archived"
	keepWorking     = "working"
	keepUnsaved     = "unsaved"  // files or commits only its workspace has
	keepUnmerged    = "unmerged" // commits only its branch has
	keepUnknown     = "unknown"  // whether it holds either can't be told
	keepChanged     = "changed"  // since it was checked
	keepGone        = "gone"
	keepFailed      = "failed"
)

// bulkGuard: why an archived chat (with its helpers) can't go now: what it is, and unless
// discard the unsaved work its workspaces hold, by what the sweep of finished chats found.
func (e *Engine) bulkGuard(all []*store.Thread, discard bool) (code, why string) {
	t := all[0]
	switch {
	case isMainChat(t):
		return keepMain, "the project's main chat"
	case !t.Archived:
		return keepNotArchived, "not archived"
	}
	for _, c := range all {
		if working(c) || e.busy(c.ID) {
			return keepWorking, e.agentLabel(c.ID) + " is working"
		}
		if !c.Archived { // (a helper brought back works on)
			return keepNotArchived, e.agentLabel(c.ID) + " isn't archived"
		}
	}
	switch unsaved, unknown := diskHolds(all); {
	case discard:
	case unsaved:
		return keepUnsaved, "it holds unsaved work"
	case unknown:
		return keepUnknown, "its workspace hasn't been checked for unsaved work yet"
	}
	return "", ""
}

// DeleteArchived deletes what PlanArchiveDelete decided, checking each chat again first, its
// branch included. What it couldn't delete after all, and why, the apps hear as archive_deleted.
func (e *Engine) DeleteArchived(plan *ArchiveDeletion) {
	left := []SkippedDelete{}
	n := 0
	for _, id := range plan.roots {
		var c userChange
		tell := false
		if t, err := e.st.Thread(id); err == nil {
			c, tell = e.changeOf(t, changeDeleted, true) // (archived chats: news for its coordinator's next turn)
		}
		deleted, skip, err := e.deleteArchivedTree(id, plan.discard)
		if err == nil && skip == nil && tell {
			e.noteLead(c)
		}
		switch {
		case err != nil:
			log.Printf("deleting archived chat %s: %v", id, err)
			left = append(left, SkippedDelete{id, "failed: " + err.Error(), keepFailed})
		case skip != nil && skip.Code == keepGone: // (another delete took it: nothing stayed)
		case skip != nil:
			log.Printf("archived chat %s not deleted after all: %s", id, skip.Reason)
			left = append(left, *skip)
		default:
			n += len(deleted)
			log.Printf("deleted archived chat %s (with %d agents)", id, len(deleted)-1)
		}
	}
	e.Emit(plan.projectID, "", "archive_deleted", map[string]any{"deleted": n, "skipped": left}, true)
}

// deleteArchivedTree deletes one archived chat with its helpers; skip says why it stayed. The
// branches are compared before the start locks are taken (that takes seconds a chat), and
// under them only that they're still the ones compared.
func (e *Engine) deleteArchivedTree(id string, discard bool) (deleted []string, skip *SkippedDelete, err error) {
	var tips string
	if !discard {
		t, err := e.st.Thread(id)
		if errors.Is(err, store.ErrNotFound) {
			return nil, &SkippedDelete{id, "it's gone", keepGone}, nil
		} else if err != nil {
			return nil, nil, err
		}
		all, err := e.subtree(t)
		if err != nil {
			return nil, nil, err
		}
		if code, why := e.bulkGuard(all, false); code != "" {
			return nil, &SkippedDelete{id, why, code}, nil
		}
		if tips, err = e.treeTips(all, e.newRefReader()); err != nil {
			return nil, nil, err
		}
		repos, err := e.checkTree(e.bgCtx, all)
		switch {
		case errors.Is(err, errChatDeleted):
			return nil, &SkippedDelete{id, "it's gone", keepGone}, nil
		case err != nil:
			log.Printf("archived chat %s kept, can't check its branch: %v", id, err)
			return nil, &SkippedDelete{id, "can't check whether its work is merged", keepUnknown}, nil
		case len(repos) > 0:
			return nil, &SkippedDelete{id, "its work isn't merged yet in " + strings.Join(repos, ", "), keepUnmerged}, nil
		}
	}
	code := ""
	deleted, why, err := e.deleteTree(id, func(all []*store.Thread) (why string) {
		if code, why = e.bulkGuard(all, discard); code != "" || discard {
			return why
		}
		if now, err := e.treeTips(all, e.newRefReader()); err != nil || now != tips {
			code = keepChanged
			return "it changed meanwhile"
		}
		return ""
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, &SkippedDelete{id, "it's gone", keepGone}, nil
	case err != nil:
		return nil, nil, err
	case why != "":
		return nil, &SkippedDelete{id, why, cmp.Or(code, keepGone)}, nil
	}
	return deleted, nil, nil
}

// ---- retention ----

const retentionKey = "retention_days"

// RetentionDays: archived chats are deleted this many days after they were archived or last
// active (whichever is later); 0: never.
func (e *Engine) RetentionDays() int {
	n, _ := strconv.Atoi(e.st.Setting(retentionKey))
	return max(0, n)
}

func (e *Engine) SetRetentionDays(days int) error {
	if days < 0 || days > 365 {
		return fmt.Errorf("between 1 and 365 days, or 0 for never")
	}
	return e.st.SetSetting(retentionKey, strconv.Itoa(days))
}

// applyRetention deletes archived chats that have been left alone longer than the
// retention setting allows (a sweep runs it). Only chats whose disk was checked and freed
// go: one with unsaved work kept stays and says so once; one not yet checked waits for the
// sweep. Never the main chat, one that isn't archived, or one that's working; a chat goes
// with its helpers only if they may all go.
func (e *Engine) applyRetention() {
	days := e.RetentionDays()
	if days == 0 {
		return
	}
	cut := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	threads, err := e.st.Threads("")
	if err != nil {
		return
	}
	byID := map[string]*store.Thread{}
	for i := range threads {
		byID[threads[i].ID] = &threads[i]
	}
	depth := func(t *store.Thread) int {
		d := 0
		for ; t != nil && t.ParentID != "" && d < 20; t, d = byID[t.ParentID], d+1 {
		}
		return d
	}
	old := func(t *store.Thread) bool { return t.Archived && time.UnixMilli(t.Updated).Before(cut) }
	var due []*store.Thread
	for i := range threads {
		if t := &threads[i]; old(t) && !isMainChat(t) {
			due = append(due, t)
		}
	}
	slices.SortStableFunc(due, func(a, b *store.Thread) int { return depth(a) - depth(b) })
	gone := map[string]bool{}
	guard := func(all []*store.Thread) string {
		for _, c := range all {
			switch {
			case isMainChat(c):
				return "the project's main chat"
			case !old(c) || !e.quiet(c):
				return "not left alone long enough"
			case c.Disk != diskFreed:
				return "its workspace isn't known to be free of unsaved work"
			}
		}
		return ""
	}
	// One budget for the whole retention pass: the patch comparison scans each branch's and
	// base's whole history in a container (seconds per chat on a real repository; the first
	// chat also builds the base image). A pass that runs out of time keeps everything it
	// hasn't checked and tries again next sweep — the checks it ran stay cached.
	ctx, cancel := context.WithTimeout(context.Background(), retentionBudget)
	defer cancel()
	for _, t := range due {
		if gone[t.ID] {
			continue
		}
		if t.Disk == diskKept {
			e.retentionNotice(t, "retention-unsaved", fmt.Sprintf("Not deleted after %d days in the archive: its workspace holds unsaved work. Bring the chat back to save it, or delete it yourself.", days))
			continue
		}
		all, err := e.subtree(t)
		if err != nil || guard(all) != "" {
			continue // (looked at without locks first: a chat starting holds its lock a while)
		}
		if e.holdsUnaccepted(ctx, all, days) {
			continue
		}
		deleted, skipped, err := e.deleteTree(t.ID, guard)
		if err != nil || skipped != "" {
			continue
		}
		for _, id := range deleted {
			gone[id] = true
		}
		log.Printf("retention: deleted chat %s %q (archived over %d days) with %d agents", t.ID, t.Title, days, len(deleted)-1)
	}
}

// holdsUnaccepted: a chat (or one of its helpers) committed work that isn't in the project's
// base, its parent's branch or upstream yet; deleting it would lose that work, so retention
// keeps it (saying so once). A user's own delete doesn't ask. Work counts as in one of them
// by patch, not by commit id: a squash or rebase merge, or a rebuilt history, gives the same
// changes new ids (acceptedScript). ctx bounds the whole pass (applyRetention's budget).
func (e *Engine) holdsUnaccepted(ctx context.Context, all []*store.Thread, days int) bool {
	for _, c := range all {
		repos, err := e.unaccepted(ctx, c)
		if err != nil {
			log.Printf("retention: chat %s kept, can't check its branch: %v", c.ID, err)
			if errors.Is(err, errBranchUnclear) { // (anything else may do next time)
				e.retentionNotice(c, "retention-unclear", fmt.Sprintf("Not deleted after %d days in the archive: the server's copy of its branch is missing or damaged, so what it holds can't be told. Delete the chat yourself if you don't need its work.", days))
			}
			return true
		}
		if len(repos) > 0 {
			e.retentionNotice(c, "retention-unaccepted", fmt.Sprintf("Not deleted after %d days in the archive: its work isn't in the project base or upstream yet (%s). Accept or merge it, or delete the chat yourself.", days, strings.Join(repos, ", ")))
			return true
		}
	}
	return false
}

// unaccepted lists the repositories where a chat's committed branch has work that neither
// the project's base (sb/main), its parent's branch nor any upstream branch or tag holds —
// by commit id or by patch (a squash or rebase merge, or a rebuilt history, gives the same
// changes new ids). Results are remembered while none of those refs, the branch tip or the
// upstream copy's default branch moves.
func (e *Engine) unaccepted(ctx context.Context, t *store.Thread) ([]string, error) {
	checks, err := e.branchChecks(t, e.newRefReader())
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range checks {
		in := c.in
		if !c.known {
			if in, err = e.compareBranch(ctx, t.ProjectID, c); err != nil {
				return nil, err
			}
			e.acceptedChecks.Store(c.key, acceptedCheck{c.fp, in})
		}
		if !in {
			out = append(out, c.repo)
		}
	}
	return out, nil
}

// branchCheck is one repository a chat committed something in. known: whether its work is in
// (accepted) is clear from the refs, or was found while they were the same.
type branchCheck struct {
	repo, tip string
	ancestors []string
	key, fp   string
	known, in bool
}

// errBranchUnclear: the mirror doesn't have a chat's branch as the chat last published it, or
// can't be read, so what it holds can't be told.
var errBranchUnclear = errors.New("the server's copy of its branch is missing or damaged")

// branchChecks is what of unaccepted needs no git: reading refs.
func (e *Engine) branchChecks(t *store.Thread, refs *refReader) ([]branchCheck, error) {
	if !hasOwnBranch(t) {
		return nil, nil // it never had a branch (a consult agent works on its asker's: consult.go)
	}
	repos, err := refs.repos(t.ProjectID)
	if err != nil {
		return nil, err
	}
	parent := e.parentBranch(t)
	var out []branchCheck
	for _, r := range repos {
		tip := r.mirror["refs/heads/"+t.Branch]
		published, err := e.st.SettingErr("tip:" + t.ID + "/" + r.name)
		switch {
		case err != nil:
			return nil, err
		case published != "" && published != tip, published == "" && !r.whole:
			return nil, fmt.Errorf("%s: %w", r.name, errBranchUnclear)
		case tip == "":
			continue // nothing committed here
		}
		c := branchCheck{repo: r.name, tip: tip, key: t.ID + "/" + r.name}
		for _, b := range []string{mainBranch, parent} {
			// (a lean or tidy parent's branch is the base's: one scan, not two)
			if sha := r.mirror["refs/heads/"+b]; b != "" && sha != "" && !slices.Contains(c.ancestors, sha) {
				c.ancestors = append(c.ancestors, sha)
			}
		}
		if slices.Contains(c.ancestors, tip) || r.up[tip] {
			c.known, c.in = true, true
		} else {
			sum := sha256.Sum256([]byte(tip + " " + strings.Join(c.ancestors, ",") + " " + r.upSum))
			c.fp = hex.EncodeToString(sum[:])
			if v, ok := e.acceptedChecks.Load(c.key); ok && v.(acceptedCheck).fp == c.fp {
				c.known, c.in = true, v.(acceptedCheck).in
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// compareBranch asks git, in a container, whether a branch's work is in (acceptedScript).
func (e *Engine) compareBranch(ctx context.Context, projectID string, c branchCheck) (bool, error) {
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return false, err
	}
	if err := mkdirChatReads(e.upstreamDir(projectID)); err != nil { // (mounted: Docker would make it as root)
		return false, err
	}
	res, err := GitContainer(ctx, image, e.reposDir(projectID), false, e.upstreamDir(projectID), "/up:ro",
		acceptedScript, append([]string{c.repo, c.tip}, c.ancestors...)...)
	return strings.TrimSpace(res) == "IN", err
}

type acceptedCheck struct {
	fp string
	in bool
}

// acceptedScript: IN when tip is in one of the given commits (in the mirror) or in a branch
// or tag of the upstream copy, or when the branch's work is there by patch: a squash or
// rebase merge, or a rebuilt history, gives the same changes new commit ids, so the check
// compares patches (git patch-id, the equivalence git cherry uses), not ids — a branch whose
// commits were merged that way is accepted, one with commits nowhere is not. The upstream
// copy is named by GIT_DIR, not entered: it is this process's, and git, which runs as the
// chats' user, refuses to find a repository of another user's by itself (a root install:
// chatuser.go), which answered OUT for everything merged upstream. A branch the mirror has
// but the upstream copy doesn't is compared against the upstream copy's default branch with
// the mirror's objects as an alternate (the chat's branch need never have been pushed).
const acceptedScript = `repo="$1"; tip="$2"; shift 2
G="` + gitSafe + `"
hex() { case "$1" in ""|*[!0-9a-f]*) return 1 ;; esac; [ ${#1} -eq 40 ] || [ ${#1} -eq 64 ]; }
T=/tmp/accepted.$$
trap 'rm -f $T.raw $T.b $T.a $T.ids $T.pj $T.nd $T.c $T.res $T.del $T.r' EXIT
# pids <file> <rev>…: the patch ids of a rev's or range's non-merge commits (what git cherry
# counts as a commit's work), sorted, one per line. Every stage is checked: a check that can't
# run holds the chat, it doesn't free it. (patch-id ignores whitespace inside changed lines —
# git cherry's own semantics — so a commit that only re-spaces a line can match another's.)
pids() { o=$1; shift
  $G log -p --no-ext-diff --no-textconv --no-renames --no-merges "$@" > $T.raw 2>/dev/null || return 1
  $G patch-id --stable < $T.raw > $T.ids 2>/dev/null || return 1
  awk '{print $1}' $T.ids > $T.pj || return 1
  sort -u $T.pj > $o || return 1
}
# resOK <base> <range…>: what a merge added that no parent had — a conflict resolution — is
# checked by content, not by patch (git cherry skips merges; a rebuilt history doesn't keep
# merge structure): every merge in the ranges whose resolution differs from both its parents
# must have each resolved file's blob reachable from <base>, the resolution's content in
# <base>'s history; a file the resolution deleted must be absent from <base> too, or the
# deletion went nowhere. A merge whose resolution isn't there fails the check, as does git
# that can't run, or a path git had to escape (a quote or control characters in the name).
# (--cc hides files whose result equals a parent's — taking a parent's side wholesale is that
# parent's content, already covered.)
resOK() {
  b=$1; shift
  : > $T.res; : > $T.del
  $G -c core.quotePath=false log --cc --merges --raw --no-renames --no-abbrev --format="COMMIT %H" "$@" 2>/dev/null > $T.raw || return 1
  awk -F'\t' -v resout=$T.res -v delout=$T.del '/^::/{n=split($1,a," "); o=a[n-1]
    if (o ~ /^0+$/) { if (length($2) == 0 || substr($2,1,1) == "\"") exit 1; print $2 > delout; next }
    if ((length(o) != 40 && length(o) != 64) || o !~ /^[0-9a-f]+$/) exit 1
    print o > resout}' $T.raw || return 1
  sort -u $T.res -o $T.res || return 1
  if [ -s $T.res ]; then
    $G rev-list --objects "$b" 2>/dev/null | awk '{print $1}' | sort -u > $T.r || return 1
    comm -23 $T.res $T.r > $T.c || return 1
    [ ! -s $T.c ] || return 1
  fi
  if [ -s $T.del ]; then
    $G rev-parse -q --verify "$b^{commit}" >/dev/null 2>&1 || return 1
    while IFS= read -r p; do
      $G cat-file -e "$b:$p" 2>/dev/null && return 1 # (the base still has the file: the resolution's deletion went nowhere)
    done < $T.del
  fi
  return 0
}
# accepted <base>: the branch's work is in <base> by patch. The branch's whole net change is
# one commit <base> gained (a squash merge), or every commit since their fork has an
# equivalent patch in <base>'s history (a rebase merge, cherry-picks, a rebuilt history with
# no shared commit at all), and every merge's resolution is content <base> has (resOK). Runs
# in whichever repository the caller set up (the mirror, or the upstream copy with the
# mirror's objects).
accepted() {
  hex "$1" || return 1
  mb=$($G merge-base "$tip" "$1" 2>/dev/null)
  if [ -n "$mb" ]; then
    $G diff --no-ext-diff --no-textconv --no-renames "$mb" "$tip" > $T.nd 2>/dev/null || return 1
    $G patch-id --stable < $T.nd > $T.ids 2>/dev/null || return 1
    p=$(awk '{print $1}' $T.ids)
    if [ -n "$p" ] && pids $T.a -n 20000 "$mb..$1" && awk -v p="$p" '$1 == p { found = 1 } END { exit !found }' $T.a; then return 0; fi
    br="$mb..$tip"
  else
    br="$tip"
  fi
  n=$($G rev-list --count --no-merges $br 2>/dev/null)
  case "$n" in ''|*[!0-9]*) return 1 ;; esac
  if [ "$n" -gt 0 ]; then
    pids $T.b $br || return 1
    [ -s $T.b ] || return 1 # (commits with no patch to compare — all empty: held, as the id check held them)
    pids $T.a -n 20000 "$1" || return 1
    comm -23 $T.b $T.a > $T.c || return 1
    [ ! -s $T.c ] || return 1
  fi
  resOK "$1" $br
}
if cd "/sb/repos/$repo.git" 2>/dev/null; then
  for anc in "$@"; do
    if $G merge-base --is-ancestor "$tip" "$anc" 2>/dev/null || accepted "$anc"; then echo IN; exit 0; fi
  done
fi
up="/up/$repo.git"
if [ -d "$up" ]; then
  if GIT_DIR="$up" $G cat-file -e "$tip^{commit}" 2>/dev/null; then
    if [ -n "$(GIT_DIR="$up" $G for-each-ref --contains "$tip" --count=1 --format=x refs/heads refs/tags 2>/dev/null)" ]; then echo IN; exit 0; fi
  fi
  for r in $(GIT_DIR="$up" $G symbolic-ref -q HEAD 2>/dev/null) refs/heads/main refs/heads/master; do
    dsha=$(GIT_DIR="$up" $G rev-parse -q --verify "$r^{commit}" 2>/dev/null)
    hex "$dsha" && break
    dsha=""
  done
  if hex "$dsha" && (export GIT_DIR="$up" GIT_ALTERNATE_OBJECT_DIRECTORIES="/sb/repos/$repo.git/objects"; accepted "$dsha"); then
    echo IN; exit 0
  fi
fi
echo OUT`

// retentionNotice says once (until the chat changes) why retention kept a chat.
func (e *Engine) retentionNotice(t *store.Thread, kind, why string) {
	evs, _ := e.st.RecentEvents(t.ID, []string{"error"}, 20)
	for _, ev := range evs {
		var p map[string]string
		if json.Unmarshal(ev.Payload, &p) == nil && p["kind"] == kind && ev.TS >= t.Updated {
			return
		}
	}
	e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": why, "kind": kind}, false)
	if t.ParentID != "" {
		if p, err := e.st.Thread(t.ParentID); err == nil {
			e.Emit(p.ProjectID, p.ID, "error", map[string]string{"message": e.agentLabel(t.ID) + ": " + why, "kind": kind}, false)
		}
	}
}
