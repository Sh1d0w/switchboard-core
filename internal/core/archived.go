package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The archived chats of every project, each with what deleting it would lose: files only its
// workspace has, commits only its branch has. The first is known (the sweep of finished chats
// checked the workspace); the second takes git seconds a chat, so the list answers at once and
// a check in the background fills in the rest (archived_holds events).

// What an archived chat holds.
const (
	holdsClear    = "clear"    // nothing to save or merge
	holdsWork     = "holds"    // unsaved or unmerged work
	holdsChecking = "checking" // its branch is being compared
	holdsUnknown  = "unknown"  // can't tell: reason
)

const (
	archiveCheckFor   = 10 * time.Minute // one chat's branches, compared
	archiveRetryAfter = time.Minute      // a check that failed, tried again when the list is read
	archiveTellEvery  = time.Second
	archiveGiveUp     = 3 // checks failed in a row (no Docker, say): the rest aren't tried
)

// Holds is what a chat and its agents hold that nothing else has.
type Holds struct {
	State    string   `json:"state"`
	Unsaved  bool     `json:"unsaved"`
	Unmerged []string `json:"unmerged"` // repositories
	Reason   string   `json:"reason,omitempty"`
}

// ArchivedView is what GET /archived answers, the longest archived first.
type ArchivedView struct {
	Chats    []ArchivedChat `json:"chats"`
	Checking int            `json:"checking"` // chats still to be compared
	Now      int64          `json:"now"`
}

// ArchivedChat is an archived chat with the agents deleted along with it.
type ArchivedChat struct {
	ID         string         `json:"id"`
	ProjectID  string         `json:"project_id"`
	ParentID   string         `json:"parent_id,omitempty"`
	Kind       string         `json:"kind"`
	Role       string         `json:"role,omitempty"`
	Consult    string         `json:"consult,omitempty"`
	Title      string         `json:"title"`
	Automation string         `json:"automation,omitempty"`
	Updated    int64          `json:"updated"` // archived or last active, whichever is later
	Agents     int            `json:"agents"`
	Artifacts  int            `json:"artifacts"`
	Pulls      []ArchivedPull `json:"pulls"`
	Holds      Holds          `json:"holds"`
}

type ArchivedPull struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url"`
	State  string `json:"state"`
}

func hasOwnBranch(t *store.Thread) bool {
	return t.Branch != "" && !isConsult(t) && ValidRef("refs/heads/"+t.Branch)
}

// diskHolds: whether a chat or a helper of it holds unsaved work, or wasn't checked. A consult
// agent has no workspace of its own (consult.go).
func diskHolds(all []*store.Thread) (unsaved, unknown bool) {
	for _, c := range all {
		if isConsult(c) {
			continue
		}
		unsaved = unsaved || c.Disk == diskKept
		unknown = unknown || c.Disk != diskKept && c.Disk != diskFreed
	}
	return unsaved, unknown
}

// refReader reads the refs of projects' repositories, each once.
type refReader struct {
	e *Engine
	m map[string][]repoRefs
}

type repoRefs struct {
	name   string
	mirror map[string]string
	whole  bool            // every ref of the mirror could be read
	up     map[string]bool // the upstream copy's branch and tag tips
	upSum  string
}

func (e *Engine) newRefReader() *refReader { return &refReader{e, map[string][]repoRefs{}} }

func (r *refReader) repos(projectID string) ([]repoRefs, error) {
	if out, ok := r.m[projectID]; ok {
		return out, nil
	}
	p, err := r.e.st.Project(projectID)
	if err != nil {
		return nil, err
	}
	out := []repoRefs{}
	for _, repo := range ProjectRepos(p) {
		upPath := r.e.upstreamPath(p.ID, repo.Name)
		x := repoRefs{name: repo.Name, up: map[string]bool{}}
		x.mirror, x.whole = readRefs(r.e.mirrorPath(p.ID, repo.Name))
		var up []string
		for _, sha := range ReadRefs(upPath) {
			up = append(up, sha)
		}
		up = append(up, ReadTagTips(upPath)...) // (the script's fast path counts tags, too)
		for _, sha := range up {
			x.up[sha] = true
		}
		slices.Sort(up)
		// (the upstream copy's default branch the patch comparison falls back to: a fetch can
		// move HEAD without any ref's id moving, so its target is part of the fingerprint)
		head, _ := readSmall(filepath.Join(upPath, "HEAD"), 200)
		sum := sha256.Sum256([]byte(strings.Join(up, ",") + " " + string(head)))
		x.upSum = hex.EncodeToString(sum[:])
		out = append(out, x)
	}
	r.m[projectID] = out
	return out, nil
}

// treeTips changes when a chat or a helper of it comes, goes or commits.
func (e *Engine) treeTips(all []*store.Thread, refs *refReader) (string, error) {
	repos, err := refs.repos(all[0].ProjectID)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, c := range all {
		s := c.ID
		if hasOwnBranch(c) {
			for _, r := range repos {
				s += " " + r.name + ":" + r.mirror["refs/heads/"+c.Branch]
			}
		}
		parts = append(parts, s)
	}
	slices.Sort(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:]), nil
}

// checkTree: the repositories where a chat or a helper of it has work that's nowhere else.
// errChatDeleted when it's deleted meanwhile. The list shows what this found.
func (e *Engine) checkTree(ctx context.Context, all []*store.Thread) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, archiveCheckFor)
	defer cancel()
	ids := make([]string, len(all))
	for i, c := range all {
		ids[i] = c.ID
	}
	ctx, over := e.checks.begin(ctx, ids...)
	defer over()
	refs := e.newRefReader()
	tips, err := e.treeTips(all, refs)
	if err != nil {
		return nil, err
	}
	print, err := e.treePrint(all, refs)
	if err != nil {
		return nil, err
	}
	check := e.unaccepted
	if e.archive.check != nil {
		check = e.archive.check
	}
	var out []string
	for _, c := range all {
		repos, err := check(ctx, c)
		if errors.Is(context.Cause(ctx), errChatDeleted) || errors.Is(err, store.ErrNotFound) {
			return nil, errChatDeleted
		}
		if err != nil {
			e.archive.keep(all[0].ID, archiveMemo{tips: tips, failed: time.Now()})
			return nil, err
		}
		for _, r := range repos {
			if !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	slices.Sort(out)
	e.archive.keep(all[0].ID, archiveMemo{tips: tips, print: print, unmerged: out})
	return out, nil
}

// treePrint changes with anything the comparison of a tree's branches reads.
func (e *Engine) treePrint(all []*store.Thread, refs *refReader) (string, error) {
	var s strings.Builder
	for _, c := range all {
		checks, err := e.branchChecks(c, refs)
		if err != nil {
			return "", err
		}
		for _, x := range checks {
			s.WriteString(x.key + " " + cmp.Or(x.fp, x.tip) + "\n")
		}
	}
	return s.String(), nil
}

// archiveMemo is what a tree's check found. Work that was merged stays so for the list while
// the branches don't move; work that wasn't is compared again once anything did.
type archiveMemo struct {
	tips, print string
	unmerged    []string
	failed      time.Time
}

type archiveChecks struct {
	mu      sync.Mutex
	queue   []string
	queued  map[string]bool // in the queue, or being compared
	running bool
	memos   map[string]archiveMemo
	check   func(context.Context, *store.Thread) ([]string, error) // tests: instead of unaccepted
}

func (a *archiveChecks) keep(root string, m archiveMemo) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.memos == nil {
		a.memos = map[string]archiveMemo{}
	}
	a.memos[root] = m
}

func (a *archiveChecks) forget(root string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.memos, root)
}

// Archived lists a project's archived chats ("" every project's).
func (e *Engine) Archived(projectID string) (*ArchivedView, error) {
	if projectID != "" {
		if _, err := e.st.Project(projectID); err != nil {
			return nil, err
		}
	}
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return nil, err
	}
	pulls, err := e.st.PullRequests(projectID, "")
	if err != nil {
		return nil, err
	}
	artifacts, err := e.st.ArtifactCounts(projectID)
	if err != nil {
		return nil, err
	}
	byID, kids, requests := map[string]*store.Thread{}, map[string][]*store.Thread{}, map[string][]ArchivedPull{}
	for i := range threads {
		t := &threads[i]
		byID[t.ID] = t
		if t.ParentID != "" {
			kids[t.ParentID] = append(kids[t.ParentID], t)
		}
	}
	for _, p := range pulls {
		requests[p.ThreadID] = append(requests[p.ThreadID], ArchivedPull{p.Repo, p.Number, p.URL, p.State})
	}
	v := &ArchivedView{Chats: []ArchivedChat{}, Now: time.Now().UnixMilli()}
	refs := e.newRefReader()
	var due []string
	for i := range threads {
		t := &threads[i]
		if up := byID[t.ParentID]; !t.Archived || isMainChat(t) || up != nil && up.Archived && !isMainChat(up) {
			continue
		}
		all := []*store.Thread{t}
		for i := 0; i < len(all); i++ {
			all = append(all, kids[all[i].ID]...)
		}
		c := ArchivedChat{ID: t.ID, ProjectID: t.ProjectID, ParentID: t.ParentID, Kind: t.Kind, Role: t.Role, Consult: t.Consult, Title: t.Title,
			Automation: t.Automation, Updated: t.Updated, Agents: len(all) - 1, Pulls: []ArchivedPull{}}
		for _, x := range all {
			c.Artifacts += artifacts[x.ID]
			c.Pulls = append(c.Pulls, requests[x.ID]...)
		}
		var check bool
		if c.Holds, check, err = e.treeHolds(all, refs); errors.Is(err, store.ErrNotFound) {
			continue // (its project went meanwhile)
		} else if err != nil {
			return nil, err
		}
		if check {
			due = append(due, t.ID)
		}
		v.Chats = append(v.Chats, c)
	}
	slices.SortStableFunc(v.Chats, func(a, b ArchivedChat) int {
		return cmp.Or(cmp.Compare(a.Updated, b.Updated), strings.Compare(a.ID, b.ID))
	})
	v.Checking = len(due)
	e.checkArchived(due)
	return v, nil
}

// treeHolds is what's known at once of what a chat and its helpers hold; check: their branches
// are yet to be compared.
func (e *Engine) treeHolds(all []*store.Thread, refs *refReader) (h Holds, check bool, err error) {
	h = Holds{State: holdsClear, Unmerged: []string{}}
	var unknown bool
	if h.Unsaved, unknown = diskHolds(all); h.Unsaved {
		h.State = holdsWork
	} else if unknown {
		h.State, h.Reason = holdsUnknown, "Its workspace hasn't been checked for unsaved work yet"
		return h, false, nil
	}
	open := false
	for _, c := range all {
		if !c.Archived {
			h.State, h.Reason = holdsUnknown, "One of its agents isn't archived"
			return h, false, nil
		}
		checks, err := e.branchChecks(c, refs)
		if errors.Is(err, errBranchUnclear) {
			if h.State == holdsClear {
				h.State, h.Reason = holdsUnknown, "The server's copy of its branch is missing or damaged"
			}
			return h, false, nil
		} else if err != nil {
			return h, false, err
		}
		for _, x := range checks {
			switch {
			case !x.known:
				open = true
			case !x.in && !slices.Contains(h.Unmerged, x.repo):
				h.Unmerged = append(h.Unmerged, x.repo)
			}
		}
	}
	if open {
		tips, err := e.treeTips(all, refs)
		if err != nil {
			return h, false, err
		}
		print, err := e.treePrint(all, refs)
		if err != nil {
			return h, false, err
		}
		e.archive.mu.Lock()
		m, ok := e.archive.memos[all[0].ID]
		e.archive.mu.Unlock()
		switch {
		case !ok || m.tips != tips:
			check = true
		case !m.failed.IsZero():
			check = time.Since(m.failed) > archiveRetryAfter
			if !check && h.State == holdsClear {
				h.State, h.Reason = holdsUnknown, "Couldn't check whether its work is merged"
				return h, false, nil
			}
		default:
			for _, r := range m.unmerged {
				if !slices.Contains(h.Unmerged, r) {
					h.Unmerged = append(h.Unmerged, r)
				}
			}
			check = len(m.unmerged) > 0 && m.print != print
		}
	}
	slices.Sort(h.Unmerged)
	if len(h.Unmerged) > 0 {
		h.State = holdsWork
	}
	if check && h.State == holdsClear {
		h.State = holdsChecking
	}
	return h, check, nil
}

// checkArchived compares the branches of archived chats in the background, one chat at a time.
func (e *Engine) checkArchived(ids []string) {
	a := &e.archive
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.queued == nil {
		a.queued = map[string]bool{}
	}
	for _, id := range ids {
		if !a.queued[id] {
			a.queued[id] = true
			a.queue = append(a.queue, id)
		}
	}
	if len(a.queue) > 0 && !a.running {
		a.running = e.goBG(e.runArchiveChecks)
	}
}

// HoldsNews is what a check found, in an archived_holds event.
type HoldsNews struct {
	ID    string `json:"id"`
	Holds Holds  `json:"holds"`
}

func (e *Engine) runArchiveChecks() {
	a := &e.archive
	news, told := []HoldsNews{}, time.Now()
	failed := 0
	for {
		a.mu.Lock()
		if e.bgCtx.Err() != nil {
			a.queue = nil
		}
		left := len(a.queue)
		if left == 0 {
			a.running, a.queued = false, nil
		}
		var id string
		if left > 0 {
			id, a.queue = a.queue[0], a.queue[1:]
		}
		a.mu.Unlock()
		if left == 0 || len(news) > 0 && time.Since(told) >= archiveTellEvery {
			e.Emit("", "", "archived_holds", map[string]any{"items": news, "checking": left}, true)
			news, told = []HoldsNews{}, time.Now()
		}
		if left == 0 {
			return
		}
		h, ok, err := e.checkArchivedChat(id, failed < archiveGiveUp)
		a.mu.Lock()
		delete(a.queued, id)
		a.mu.Unlock()
		switch {
		case err == nil:
			news = append(news, HoldsNews{id, h})
			if failed++; ok {
				failed = 0
			}
		case !errors.Is(err, errChatDeleted) && !errors.Is(err, store.ErrNotFound):
			log.Printf("archived chat %s: what it holds: %v", id, err)
		}
	}
}

// checkArchivedChat compares a chat's branches (compare false: gives up on it) and says what it
// holds; ok: they could be compared.
func (e *Engine) checkArchivedChat(id string, compare bool) (h Holds, ok bool, err error) {
	t, err := e.st.Thread(id)
	if err != nil {
		return h, false, err
	}
	all, err := e.subtree(t)
	if err != nil {
		return h, false, err
	}
	if compare {
		_, err = e.checkTree(e.bgCtx, all)
		if errors.Is(err, errChatDeleted) {
			return h, false, err
		} else if err != nil {
			log.Printf("archived chat %s: can't check its branch: %v", id, err)
		}
		ok = err == nil
	} else {
		tips, err := e.treeTips(all, e.newRefReader())
		if err != nil {
			return h, false, err
		}
		e.archive.keep(id, archiveMemo{tips: tips, failed: time.Now()})
	}
	h, _, err = e.treeHolds(all, e.newRefReader())
	return h, ok, err
}
