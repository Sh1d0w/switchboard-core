package core

import (
	"context"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The project's base: with a lean orchestrator there's no coordinator's branch to build on,
// so each repository's mirror keeps a branch, sb/main, that the orchestrator's helpers start
// from. It's made from the default branch's head when first needed, and only ever moves
// forward: the orchestrator accepts a helper's verified work (accept), which fast-forwards it.
//
// The mirrors are agent-writable, so what counts is kept where agents can't reach: the
// settings hold sb/main's tip per repository ("base:<project>/<repo>", written only here) and
// each chat's last published tip ("tip:<chat>/<repo>", reported by its runner after a publish;
// "pin:<chat>/<repo>" is the one its report was made at). guardRefs puts back a sb/main that
// differs, or a chat's branch that no longer contains its last published tip. Git runs in
// throwaway containers, as for every other change to the mirrors.

const mainBranch = "sb/main"

var commitIDRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// leanNow: a lean chat that runs lean already. An orchestrator from before still has its
// checkout until its container is next started (goLean), and works the old way until then.
func (e *Engine) leanNow(t *store.Thread) bool {
	return leanChat(t) && (t.Branch == "" || e.st.Setting("lean:"+t.ID) == "1")
}

// passOn is the permission a lean coordinator passes on to a helper it starts or messages:
// the user's push and PR, for the turn the user's message gave it. A helper still uses it
// only for its own branch (gitAction).
func (e *Engine) passOn(from *store.Thread) store.Grant {
	if !leanChat(from) {
		return store.Grant{}
	}
	g := e.st.Grant(from.ID)
	return store.Grant{Push: g.Push, PR: g.PR}
}

// baseScript works on one repository's mirror. Modes:
//
//	ensure <def> [<want>]  sb/main made from the default head if missing (def: upstream's default
//	                       branch, from the read-only upstream copy; "": the mirror's HEAD):
//	                       BASE <sha>, or NONE (a repository with no commits). With want (that
//	                       branch's commit in the upstream copy, as the host read it), sb/main
//	                       is set to the commit fetched from upstream, whatever it was:
//	                       BASE <want>, or NOT_UPSTREAM <fetched> when that isn't want
//	check <sha> [<ref>]    how sb/main would move to sha (which must be in <ref> when given):
//	                       FF|SAME|BEHIND|NOT_FF <old> <sha in full>, NO_COMMIT, NOT_IN_BRANCH
//	set <new> <old>        sb/main from old to new ("" old: it must not exist; "" new: remove)
//	adopt <ref>            sb/main to <ref> when that fast-forwards it or there's none:
//	                       MOVED|SAME <sha>, KEPT, NO_BRANCH
//	guard {<ref> <sha> exact|forward|syncing}  put back a ref that isn't sha (exact) or doesn't
//	                       contain it (forward; syncing: and skip a sha not here yet):
//	                       RESTORED <ref> <was>, or LOST <ref>
const baseScript = `set -e
repo="$1"; mode="$2"; shift 2
cd "/sb/repos/$repo.git"
G="` + gitSafe + `"
` + gitFetch + `
at() { $G rev-parse -q --verify "$1^{commit}" 2>/dev/null || true; }
main=$(at refs/heads/sb/main)
case "$mode" in
ensure)
  want="$2"
  [ -n "$main" ] && { [ -z "$want" ] || [ "$main" = "$want" ]; } && { echo "BASE $main"; exit 0; }
  start=""
  if [ -n "$1" ] && [ -d "/up/$repo.git" ] && fetch "/up/$repo.git" "refs/heads/$1:refs/up" 2>/dev/null; then
    start=$(fetched refs/up)
  elif [ -z "$want" ]; then # (no upstream, or it has no such branch yet)
    start=$(at HEAD)
  fi
  if [ -n "$want" ]; then
    [ "$start" = "$want" ] || { echo "NOT_UPSTREAM ${start:--}"; exit 0; }
    $G update-ref refs/heads/sb/main "$start"
    echo "BASE $start"; exit 0
  fi
  [ -n "$start" ] || { echo NONE; exit 0; }
  $G update-ref refs/heads/sb/main "$start" "" 2>/dev/null || true
  echo "BASE $(at refs/heads/sb/main)" ;;
check)
  new=$(at "$1"); [ -n "$new" ] || { echo NO_COMMIT; exit 0; }
  if [ -n "$2" ] && ! $G merge-base --is-ancestor "$new" "$2" 2>/dev/null; then echo NOT_IN_BRANCH; exit 0; fi
  if [ -z "$main" ] || $G merge-base --is-ancestor "$main" "$new"; then
    [ "$new" = "$main" ] && r=SAME || r=FF
  elif $G merge-base --is-ancestor "$new" "$main"; then r=BEHIND
  else r=NOT_FF; fi
  echo "$r ${main:--} $new" ;;
set)
  if [ -n "$1" ]; then $G update-ref refs/heads/sb/main "$1" "$2"; else $G update-ref -d refs/heads/sb/main "$2"; fi
  echo MOVED ;;
adopt)
  new=$(at "$1"); [ -n "$new" ] || { echo NO_BRANCH; exit 0; }
  [ "$new" = "$main" ] && { echo "SAME $new"; exit 0; }
  if [ -n "$main" ] && ! $G merge-base --is-ancestor "$main" "$new"; then echo KEPT; exit 0; fi
  $G update-ref refs/heads/sb/main "$new" "$main"
  echo "MOVED $new" ;;
guard)
  while [ $# -ge 3 ]; do
    ref="$1"; want="$2"; how="$3"; shift 3
    cur=$(at "$ref")
    [ "$cur" = "$want" ] && continue
    if [ "$how" != exact ] && [ -n "$cur" ] && $G merge-base --is-ancestor "$want" "$cur" 2>/dev/null; then continue; fi
    [ "$how" = syncing ] && [ -z "$(at "$want")" ] && continue # (on its way from a machine)
    if [ -n "$(at "$want")" ] && $G update-ref "$ref" "$want"; then echo "RESTORED $ref ${cur:-none}"; else echo "LOST $ref"; fi
  done ;;
esac`

// onBase runs baseScript on one repository's mirror (as the user, no network).
func (e *Engine) onBase(ctx context.Context, p *store.Project, repo string, args ...string) (string, error) {
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(e.upstreamDir(p.ID), 0o700); err != nil { // (mounted: Docker would make it as root)
		return "", err
	}
	out, err := GitContainer(ctx, image, e.cfg.UID, e.cfg.GID, e.reposDir(p.ID), true, e.upstreamDir(p.ID), "/up:ro",
		baseScript, append([]string{repo}, args...)...)
	return strings.TrimSpace(out), err
}

func baseKey(p *store.Project, repo string) string { return "base:" + p.ID + "/" + repo }

// ensureBase makes sure every repository has sb/main (helpers of the orchestrator start from
// it), and that its tip is recorded. Called with the mirrors made and upstream fetched.
func (e *Engine) ensureBase(ctx context.Context, p *store.Project) error {
	l := e.lock("base:" + p.ID)
	l.Lock()
	defer l.Unlock()
	for _, r := range ProjectRepos(p) {
		recorded := e.st.Setting(baseKey(p, r.Name))
		def := r.Branch
		if r.URL != "" && def == "" {
			def = defaultBranch(e.upstreamPath(p.ID, r.Name))
		}
		if !branchNameRe.MatchString(def) || strings.Contains(def, "..") {
			def = "" // (unknown: the mirror's HEAD)
		}
		// With an upstream copy, the base starts at its default branch's commit: what the
		// mirror has (agent-written) is taken only when it's that commit.
		want := ""
		if r.URL != "" && def != "" {
			if sha, err := git(e.upstreamPath(p.ID, r.Name), "rev-parse", "-q", "--verify", "refs/heads/"+def+"^{commit}"); err == nil && ValidSHA(sha) {
				want = sha
			}
		}
		if sha := ReadRefs(e.mirrorPath(p.ID, r.Name))["refs/heads/"+mainBranch]; recorded != "" || (sha != "" && (want == "" || sha == want)) {
			if recorded == "" { // (made before tips were recorded)
				_ = e.st.SetSetting(baseKey(p, r.Name), sha)
			}
			continue // (guardRefs checks it against the record, and puts back one that went)
		}
		out, err := e.onBase(ctx, p, r.Name, "ensure", def, want)
		if err != nil {
			return fmt.Errorf("%s: making the project's base: %v", r.Name, err)
		}
		sha, ok := strings.CutPrefix(out, "BASE ")
		if want != "" && sha != want {
			return fmt.Errorf("%s: making the project's base: it isn't upstream's %s (%s)", r.Name, def, out)
		}
		if ok && ValidSHA(sha) {
			_ = e.st.SetSetting(baseKey(p, r.Name), sha)
		}
	}
	return nil
}

// guardRefs puts back what an agent changed in the project's mirrors behind Switchboard's
// back: sb/main that isn't its recorded tip, and a chat's branch that no longer contains the
// tip its runner last published. The user is told in the orchestrator's chat.
func (e *Engine) guardRefs(ctx context.Context, p *store.Project) {
	l := e.lock("base:" + p.ID)
	l.Lock()
	defer l.Unlock()
	e.guardRefsLocked(ctx, p)
}

func (e *Engine) guardRefsLocked(ctx context.Context, p *store.Project) {
	if !exists(e.reposDir(p.ID)) {
		return
	}
	threads, _ := e.st.Threads(p.ID)
	for _, r := range ProjectRepos(p) {
		refs := ReadRefs(e.mirrorPath(p.ID, r.Name))
		var check []string // (only what the ref files don't already show as recorded)
		if want := e.st.Setting(baseKey(p, r.Name)); ValidSHA(want) && refs["refs/heads/"+mainBranch] != want {
			check = append(check, "refs/heads/"+mainBranch, want, "exact")
		}
		for _, t := range threads {
			want, ref := e.st.Setting("tip:"+t.ID+"/"+r.Name), "refs/heads/"+t.Branch
			if ValidSHA(want) && t.Branch != mainBranch && ValidRef(ref) && refs[ref] != want {
				check = append(check, ref, want, e.tipCheck(&t))
			}
		}
		if len(check) == 0 {
			continue
		}
		out, err := e.onBase(ctx, p, r.Name, append([]string{"guard"}, check...)...)
		if err != nil {
			log.Printf("project %s: checking %s's branches: %v", p.ID, r.Name, err)
			continue
		}
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) >= 2 {
				e.tampered(p, threads, r.Name, strings.TrimPrefix(f[1], "refs/heads/"), f[0] == "RESTORED")
			}
		}
	}
}

// tipCheck is how guard checks a chat's branch: it must contain the tip its runner last
// published ("forward"). A chat working on another machine publishes there, and its commits
// reach this copy only when its turn ends (machinesync.go): until then a tip this copy
// doesn't have yet is on its way, not lost ("syncing").
func (e *Engine) tipCheck(t *store.Thread) string {
	if rt := e.liveRuntime(t.ID); rt != nil && rt.machine != store.LocalMachine && (t.Status == "running" || t.Status == "starting") {
		return "syncing"
	}
	return "forward"
}

// tampered tells the user, in the orchestrator's chat, that a branch was changed outside
// Switchboard, naming the chat that ran last (likely, not certainly, the one that did it).
func (e *Engine) tampered(p *store.Project, threads []store.Thread, repo, branch string, restored bool) {
	lead, last := "", ""
	var lastAt int64
	for _, t := range threads {
		if leanChat(&t) {
			lead = t.ID
		} else if t.Updated > lastAt {
			lastAt, last = t.Updated, fmt.Sprintf("%s (%s)", t.Title, t.ID)
		}
	}
	what := "was put back"
	if !restored {
		what = "couldn't be put back (its commits are gone)"
	}
	msg := fmt.Sprintf("Branch %s in %s was changed outside Switchboard and %s. The last chat to run in this project: %s.", branch, repo, what, last)
	log.Printf("project %s: %s", p.ID, msg)
	e.Emit(p.ID, lead, "error", map[string]string{"message": msg}, false)
}

// sweepBases guards every project's mirrors (Reconcile, every few minutes).
func (e *Engine) sweepBases() {
	ps, err := e.st.Projects()
	if err != nil {
		return
	}
	for i := range ps {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		e.guardRefs(ctx, &ps[i])
		cancel()
	}
}

// published records the tips a chat's runner just published (its branch only moves forward).
func (e *Engine) published(t *store.Thread, tips map[string]string) {
	e.changesMemo.published(t.ID) // (its branch moved: Changes reads it again)
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return
	}
	for _, r := range ProjectRepos(p) {
		if sha := tips[r.Name]; ValidSHA(sha) {
			_ = e.st.SetSetting("tip:"+t.ID+"/"+r.Name, sha)
		}
	}
}

// pinReport keeps the tips a helper's report was made at: what accept takes.
func (e *Engine) pinReport(t *store.Thread) {
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return
	}
	for _, r := range ProjectRepos(p) {
		_ = e.st.SetSetting("pin:"+t.ID+"/"+r.Name, e.st.Setting("tip:"+t.ID+"/"+r.Name))
	}
}

// Accept makes one of the orchestrator's helpers' work the project's base: sb/main
// fast-forwards to the commits the helper's report was made at (or to commit, which must be
// on its branch), in every repository where there's something new. All of them move, or none.
func (e *Engine) Accept(ctx context.Context, lead *store.Thread, chatID, commit string) (string, error) {
	h, err := e.st.Thread(chatID)
	if err != nil || h.ParentID != lead.ID || h.Kind != "sub" {
		return "", fmt.Errorf("%q isn't one of your agents", chatID)
	}
	if commit != "" && !commitIDRe.MatchString(commit) {
		return "", fmt.Errorf("commit must be a commit id")
	}
	p, err := e.st.Project(lead.ProjectID)
	if err != nil {
		return "", err
	}
	if err := e.ensureMirrors(p); err != nil {
		return "", err
	}
	if err := e.ensureBase(ctx, p); err != nil {
		return "", err
	}
	l := e.lock("base:" + p.ID)
	l.Lock()
	defer l.Unlock()
	e.guardRefsLocked(ctx, p) // (what an agent changed meanwhile goes back first)
	type move struct{ repo, sha, old string }
	var moves []move
	var notFF, notIn []string
	published, found := false, false
	var viaPR []string
	for _, r := range ProjectRepos(p) {
		if e.prBased(h, r) { // (its work there lands by its pull request being merged, not here)
			viaPR = append(viaPR, r.Name)
			continue
		}
		want, in := e.st.Setting("pin:"+h.ID+"/"+r.Name), ""
		published = published || e.st.Setting("tip:"+h.ID+"/"+r.Name) != ""
		if commit != "" {
			want, in = commit, "refs/heads/"+h.Branch
		}
		if want == "" {
			continue
		}
		out, err := e.onBase(ctx, p, r.Name, append([]string{"check", want}, in)...)
		if err != nil {
			return "", fmt.Errorf("%s: %v", r.Name, err)
		}
		f := append(strings.Fields(out), "", "", "")
		res, old, sha := f[0], strings.TrimPrefix(f[1], "-"), f[2]
		switch res {
		case "NO_COMMIT":
			if commit == "" {
				return "", fmt.Errorf("%s: the commit %s's report was made at is gone from its branch", r.Name, h.ID)
			}
			continue // (the commit is another repository's)
		case "NOT_IN_BRANCH":
			notIn = append(notIn, r.Name)
		case "NOT_FF":
			notFF = append(notFF, r.Name)
		case "FF":
			moves = append(moves, move{r.Name, sha, old})
		}
		found = true
	}
	switch {
	case !found && len(viaPR) > 0 && len(viaPR) == len(ProjectRepos(p)):
		return "", fmt.Errorf("work in %s lands through pull requests: there's nothing to accept. Its agent's request is merged by the user, "+
			"and new agents start from the default branch's latest commit", strings.Join(viaPR, ", "))
	case !found && commit != "":
		return "", fmt.Errorf("commit %s isn't in any of the project's repositories", commit)
	case !found && published:
		return "", fmt.Errorf("%s hasn't reported yet: accept its work after its report, or name the commit to accept", h.ID)
	case !found:
		return "", fmt.Errorf("%s hasn't published a branch", h.ID)
	case len(notIn) > 0:
		return "", fmt.Errorf("commit %s isn't on %s's branch (%s) in %s", commit, h.ID, h.Branch, strings.Join(notIn, ", "))
	case len(notFF) > 0:
		return "", fmt.Errorf("%s's work doesn't contain the current base (%s) in %s, so accepting it would drop accepted work. Have an integrator agent (it starts from %s) merge %s, verify, and accept the integrator instead",
			h.ID, mainBranch, strings.Join(notFF, ", "), mainBranch, h.Branch)
	case len(moves) == 0:
		return fmt.Sprintf("Nothing to accept: the base (%s) already has %s's work.", mainBranch, h.ID), nil
	}
	for i, m := range moves {
		if out, err2 := e.onBase(ctx, p, m.repo, "set", m.sha, m.old); err2 != nil || out != "MOVED" {
			err = fmt.Errorf("%s: %s %v", m.repo, out, err2)
		}
		if err != nil {
			for _, done := range moves[:i] { // all or none
				if _, rerr := e.onBase(ctx, p, done.repo, "set", done.old, done.sha); rerr != nil {
					log.Printf("project %s: putting %s back in %s: %v", p.ID, mainBranch, done.repo, rerr)
				}
			}
			return "", fmt.Errorf("the base couldn't be moved, nothing was accepted (%v); try again", err)
		}
	}
	var repos []string
	for _, m := range moves {
		_ = e.st.SetSetting(baseKey(p, m.repo), m.sha)
		repos = append(repos, m.repo)
	}
	return fmt.Sprintf("Accepted %s's work: it's now the project's base (%s) in %s. New agents start from it.", h.ID, mainBranch, strings.Join(repos, ", ")), nil
}

// goLean runs once, when an orchestrator first starts lean. One from before had a branch with
// its merged work: that becomes the project's base when it can (it fast-forwards sb/main, or
// there's none yet), and the orchestrator is told, once, how things work now.
func (e *Engine) goLean(ctx context.Context, t *store.Thread, p *store.Project) {
	if e.st.Setting("lean:"+t.ID) == "1" {
		return
	}
	failed := false // (then it's tried again on the next start)
	defer func() {
		if !failed {
			_ = e.st.SetSetting("lean:"+t.ID, "1")
		}
	}()
	if t.Branch == "" || !ValidRef("refs/heads/"+t.Branch) || !exists(e.reposDir(p.ID)) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	l := e.lock("base:" + p.ID)
	l.Lock()
	defer l.Unlock()
	var based, kept []string
	for _, r := range ProjectRepos(p) {
		out, err := e.onBase(ctx, p, r.Name, "adopt", "refs/heads/"+t.Branch)
		res, sha, _ := strings.Cut(out, " ")
		switch {
		case err != nil:
			log.Printf("chat %s: making its branch the project's base in %s: %v", t.ID, r.Name, err)
			failed = true
		case res == "MOVED" || res == "SAME":
			if ValidSHA(sha) {
				_ = e.st.SetSetting(baseKey(p, r.Name), sha)
			}
			based = append(based, r.Name)
		case res == "KEPT":
			kept = append(kept, r.Name)
		}
	}
	if failed || len(based)+len(kept) == 0 { // (the note comes once, with the hand-over done)
		return
	}
	note := "[Switchboard] This chat no longer has a checkout or a branch of its own: you coordinate, and agents do all the code work, integration included."
	if len(based) > 0 {
		note += fmt.Sprintf(" Your earlier committed work (branch `%s`) is now the project's base, `%s`, in %s: new agents start from it.", t.Branch, mainBranch, strings.Join(based, ", "))
	}
	if len(kept) > 0 {
		note += fmt.Sprintf(" In %s your earlier work stays on branch `%s` (it would need a merge to become the base): name that branch in an agent's task to build on it, or have an integrator merge it and accept the result.", strings.Join(kept, ", "), t.Branch)
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: store.NoteMail, Body: note}) // (with the user's next message)
}
