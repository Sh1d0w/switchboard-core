package core

// A repository's branch (store.Repo.Branch): the branch the project works on when it isn't
// the remote's default one, a `develop` say. Empty: the default branch. Agents start from it
// (top-level chats, and an agent whose work goes out as a pull request), sb/main is made from
// it, a pull request goes into it unless the agent names another base, and the changes view
// compares with it.
//
// Changing it moves sb/main to the new branch only while sb/main holds nothing agents' work
// added (its tip is on the old branch upstream): accepted work isn't dropped, and the
// coordinator is told instead.

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// RepoBranchOK: a branch name a repository may be set to. sb/ is Switchboard's own (the chats'
// branches, sb/main).
func RepoBranchOK(b string) bool {
	return b != "" && branchNameRe.MatchString(b) && ValidRef("refs/heads/"+b) && !strings.HasPrefix(b, "sb/")
}

// pinnedBranch is the repository's branch as set for the project; "" for the default branch.
func pinnedBranch(r store.Repo) string {
	if RepoBranchOK(r.Branch) {
		return r.Branch
	}
	return ""
}

// CleanRepos trims what the apps send around a branch name.
func CleanRepos(repos []store.Repo) {
	for i := range repos {
		repos[i].Branch = strings.TrimSpace(repos[i].Branch)
	}
}

func repoBefore(before []store.Repo, r store.Repo) (store.Repo, bool) {
	for _, o := range before {
		if o.Name == r.Name && o.URL == r.URL {
			return o, true
		}
	}
	return store.Repo{}, false
}

// CheckRepoBranches refuses a branch that a repository's remote doesn't have, where that can
// be told: its upstream copy is there (fetched again first, at most once a minute). A
// repository added now has no copy yet: its chats say so when they start (warnMissingBranch).
// A remote that doesn't answer doesn't stop the save.
func (e *Engine) CheckRepoBranches(ctx context.Context, p *store.Project, before []store.Repo) error {
	for _, r := range p.Repos {
		b := pinnedBranch(r)
		if b == "" || r.URL == "" || p.ID == "" {
			continue
		}
		if o, ok := repoBefore(before, r); ok && o.Branch == r.Branch {
			continue
		}
		up := e.upstreamPath(p.ID, r.Name)
		if _, err := os.Stat(filepath.Join(up, "HEAD")); err != nil {
			continue
		}
		if !hasBranch(up, b) && e.refreshOneUpstream(ctx, p, r, "") && !hasBranch(up, b) {
			return fmt.Errorf("repository %q has no branch %q", r.Name, b)
		}
	}
	return nil
}

func hasBranch(repo, b string) bool {
	_, err := git(repo, "rev-parse", "-q", "--verify", "refs/heads/"+b+"^{commit}")
	return err == nil
}

// warnMissingBranch tells a chat that is starting that a repository's branch isn't on its
// remote (deleted there since, say): it starts from the default branch instead.
func (e *Engine) warnMissingBranch(p *store.Project, threadID string) {
	for _, r := range ProjectRepos(p) {
		b := pinnedBranch(r)
		if b == "" || r.URL == "" {
			continue
		}
		up := e.upstreamPath(p.ID, r.Name)
		if _, err := os.Stat(filepath.Join(up, "HEAD")); err != nil || hasBranch(up, b) {
			continue
		}
		e.warnUpstream(p.ID, threadID, up+"\x00branch", fmt.Sprintf("%s has no branch %s on its remote: this chat starts from %s's default branch instead. Set the repository's branch in the project's settings.", r.Name, b, r.Name))
	}
}

// RepoBranchesChanged moves sb/main to a repository's new branch where it holds no accepted
// work (in the background: it runs git in a container). before is the project's repositories
// as they were.
func (e *Engine) RepoBranchesChanged(p *store.Project, before []store.Repo) {
	for _, r := range p.Repos {
		o, ok := repoBefore(before, r)
		if !ok || o.Branch == r.Branch || r.URL == "" {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if err := e.moveBase(ctx, p, r, o.Branch); err != nil {
				log.Printf("project %s: moving sb/main of %s to its new branch: %v", p.ID, r.Name, err)
			}
		}()
	}
}

// moveBase drops sb/main when its recorded tip is on the repository's old branch upstream, so
// it's made again from the new one when next needed; otherwise (agents' work accepted into it,
// or the old branch unknown) it stays and the coordinator is told.
func (e *Engine) moveBase(ctx context.Context, p *store.Project, r store.Repo, oldBranch string) error {
	up := e.upstreamPath(p.ID, r.Name)
	e.refreshOneUpstream(ctx, p, r, "")
	l := e.lock("base:" + p.ID)
	l.Lock()
	moved, kept, err := func() (bool, bool, error) {
		defer l.Unlock()
		key := baseKey(p, r.Name)
		recorded := e.st.Setting(key)
		if !ValidSHA(recorded) {
			return false, false, nil // (none yet: made from the new branch when needed)
		}
		prev := pinnedBranch(store.Repo{Branch: oldBranch})
		if prev == "" {
			prev = defaultBranch(up)
		}
		if !RepoBranchOK(prev) {
			return false, true, nil
		}
		if _, err := git(up, "merge-base", "--is-ancestor", recorded, "refs/heads/"+prev); err != nil {
			return false, true, nil // (work upstream doesn't have: accepted from agents)
		}
		if _, err := e.onBase(ctx, p, r.Name, "set", "", recorded); err != nil {
			return false, false, err
		}
		return true, false, e.st.SetSetting(key, "")
	}()
	if err != nil {
		return err
	}
	if kept {
		e.baseKept(p, r)
	}
	if moved {
		return e.ensureBase(ctx, p)
	}
	return nil
}

// baseKept tells the project's coordinator that sb/main stayed where it was.
func (e *Engine) baseKept(p *store.Project, r store.Repo) {
	to, ref := "its default branch", "upstream/HEAD"
	if b := pinnedBranch(r); b != "" {
		to, ref = b, "upstream/"+b
	}
	e.warnLead(p, fmt.Sprintf("%s now works on %s, but sb/main stays where it was: it holds work accepted from agents. Agents whose work goes out as a pull request start from %s already; to bring sb/main over, have an agent merge %s into its branch and accept it.", r.Name, to, to, ref))
}

// warnLead logs msg and shows it to the project's coordinator, when it has one.
func (e *Engine) warnLead(p *store.Project, msg string) {
	log.Printf("project %s: %s", p.ID, msg)
	threads, _ := e.st.Threads(p.ID)
	for _, t := range threads {
		if leanChat(&t) {
			e.Emit(p.ID, t.ID, "warning", map[string]string{"message": msg}, false)
			return
		}
	}
}

// followBase keeps sb/main on its repository's branch as the team moves it on: at a chat's
// start, after refreshUpstream, sb/main goes to the branch's newest commit when it holds
// nothing the branch lacks, so a chat started from sb/main starts from today's branch. Work
// accepted from agents that isn't upstream yet keeps it where it is (moving it would drop that
// work for the next chat), and the coordinator is told once for that base.
func (e *Engine) followBase(ctx context.Context, p *store.Project) {
	for _, r := range ProjectRepos(p) {
		if r.URL == "" {
			continue
		}
		up := e.upstreamPath(p.ID, r.Name)
		def := pinnedBranch(r)
		if def == "" {
			def = defaultBranch(up)
		}
		if !RepoBranchOK(def) {
			continue
		}
		tip, err := git(up, "rev-parse", "-q", "--verify", "refs/heads/"+def+"^{commit}")
		if err != nil || !ValidSHA(tip) {
			continue
		}
		if err := e.followOne(ctx, p, r, def, tip); err != nil {
			log.Printf("project %s: %s: sb/main didn't follow %s: %v", p.ID, r.Name, def, err)
		}
	}
}

var baseAhead sync.Map // project id/repo -> the base the coordinator was told holds work upstream lacks

func (e *Engine) followOne(ctx context.Context, p *store.Project, r store.Repo, def, tip string) error {
	l := e.lock("base:" + p.ID)
	l.Lock()
	defer l.Unlock()
	key := baseKey(p, r.Name)
	recorded := e.st.Setting(key)
	if !ValidSHA(recorded) || recorded == tip {
		return nil // (none yet: ensureBase makes it from the branch's newest commit)
	}
	if _, err := git(e.upstreamPath(p.ID, r.Name), "merge-base", "--is-ancestor", recorded, tip); err != nil {
		// work the branch doesn't have (accepted from agents, not pushed yet)
		if was, ok := baseAhead.Swap(p.ID+"/"+r.Name, recorded); !ok || was != recorded {
			e.warnLead(p, fmt.Sprintf("sb/main in %s isn't following %s: it holds work accepted from agents that %s doesn't have yet. Chats that start from sb/main start without %s's newest commits until that work is pushed, or an agent merges upstream/%s into its branch and is accepted.", r.Name, def, def, def, def))
		}
		return nil
	}
	out, err := e.onBase(ctx, p, r.Name, "ensure", def, tip)
	if err != nil {
		return err
	}
	if out != "BASE "+tip {
		return fmt.Errorf("%s", out)
	}
	return e.st.SetSetting(key, tip)
}
