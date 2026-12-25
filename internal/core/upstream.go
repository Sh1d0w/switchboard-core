package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Upstream: for every repository with a URL, Switchboard keeps a host-only bare copy of
// the real repository at projects/<id>/upstream/<name>.git. Agents never write to it (it is
// mounted read-only as the `upstream` remote), so the host can safely run git there with the
// user's credentials. Host git never touches the agent-writable mirror (/sb/repos): to push
// a chat's branch, a throwaway network-less container that sees only the project's repos
// exports the branch as a git bundle; the host imports it, with object checks, into a
// host-only staging repository that no container can see, and pushes from there.

var branchNameRe = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

func (e *Engine) upstreamDir(projectID string) string {
	return filepath.Join(e.projectDir(projectID), "upstream")
}

func (e *Engine) upstreamPath(projectID, name string) string {
	return filepath.Join(e.upstreamDir(projectID), name+".git")
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// ensureUpstream creates the host-only copy of a repository (cloned under the repository
// policy, with the connection's credentials if it has one). The policy is checked even when
// the copy exists: everything that reads the repository comes through here.
func (e *Engine) ensureUpstream(ctx context.Context, p *store.Project, r store.Repo) error {
	if !e.repoSavedNow(p.ID, r.Name) {
		return nil // (the repository left the project while the caller held its snapshot: nothing to keep)
	}
	if err := ValidateRepos([]store.Repo{r}); err != nil { // also covers rows saved before the check
		return err
	}
	cache := e.upstreamPath(p.ID, r.Name)
	if exists(filepath.Join(cache, "HEAD")) {
		_, err := e.checkRepo(ctx, r, checkLenient) // (a fetch resolves and pins; this only gates)
		return err
	}
	if err := mkdirChatReads(e.upstreamDir(p.ID)); err != nil { // (chats read it: chatuser.go)
		return err
	}
	g, err := e.remoteGit(ctx, r)
	if err != nil {
		return err
	}
	// --no-local: a local repository is read through git's transport, never hard-linked
	if _, err := g.run(ctx, e.upstreamDir(p.ID), "clone", "--bare", "--quiet", "--no-local", "--no-recurse-submodules", "--", g.url(), cache); err != nil {
		_ = os.RemoveAll(cache)
		return fmt.Errorf("could not clone %s (%s). %s: %s", r.Name, redactURL(r.URL), cloneHint(g), redactURL(gitReason(err)))
	}
	return nil
}

// cloneHint says how to reach a repository that wouldn't clone.
func cloneHint(g *remoteGit) string {
	if g.acc.scheme == "ssh" {
		return "SSH addresses are reached without this computer's SSH keys or agent: use the https:// address, or connect GitHub or GitLab in Settings → Git connections and pick the repository from there"
	}
	return "For private repositories, connect GitHub or GitLab in Settings → Git connections and pick the repository from there"
}

// remoteGit checks r against the repository policy now and prepares git to reach it, with
// the connection's credentials if it has one.
func (e *Engine) remoteGit(ctx context.Context, r store.Repo) (*remoteGit, error) {
	if _, err := e.checkRepo(ctx, r, checkStatic); err != nil {
		return nil, err // (before asking a connection for a token)
	}
	creds, err := e.gitCredentials(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("repository %s: %w", r.Name, err)
	}
	return e.remoteGitFor(ctx, r, creds)
}

var (
	upstreamFetched sync.Map // cache path -> time of last successful fetch
	upstreamFailed  sync.Map // cache path -> upstreamFailure: the last fetch failed
	upstreamWarned  sync.Map // cache path + "\x00" + chat id -> true: that chat was told, until a fetch succeeds
)

type upstreamFailure struct {
	at  time.Time
	msg string
}

// refreshUpstream fetches the latest commits of every upstream repository (at most once a
// minute each, after a success or a failure). Failures don't stop a chat from starting:
// they're a warning in the chat (threadID) that is starting or taking a turn, which may then
// work from older commits; once per chat until the remote answers again. The repositories
// are fetched at the same time (at most upstreamFetchers at once); chats starting together
// share one fetch of each, and one failure.
func (e *Engine) refreshUpstream(ctx context.Context, p *store.Project, threadID string) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, upstreamFetchers)
	for _, r := range ProjectRepos(p) {
		if r.URL == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			e.refreshOneUpstream(ctx, p, r, threadID)
		}()
	}
	wg.Wait()
}

// upstreamFetchers bounds a project's fetches at once (a first fetch unpacks a whole history).
const upstreamFetchers = 4

// refreshOneUpstream fetches one repository's upstream copy, unless that was done (or failed)
// within the minute; true when the copy is fresh: fetched now or within the minute. It waits
// for another fetch of the same copy only while ctx lasts.
func (e *Engine) refreshOneUpstream(ctx context.Context, p *store.Project, r store.Repo, threadID string) bool {
	if !e.repoSavedNow(p.ID, r.Name) {
		return false // (the repository left the project while the turn held its snapshot: nothing to refresh)
	}
	cache := e.upstreamPath(p.ID, r.Name)
	// settled: fetched or failed within the minute (a failure is told to this chat instead)
	settled := func() (done, fresh bool) {
		if t, ok := upstreamFetched.Load(cache); ok && time.Since(t.(time.Time)) < time.Minute {
			return true, true
		}
		if f, ok := upstreamFailed.Load(cache); ok && time.Since(f.(upstreamFailure).at) < time.Minute {
			e.warnUpstream(p.ID, threadID, cache, f.(upstreamFailure).msg) // (no new attempt yet)
			return true, false
		}
		return false, false
	}
	if done, fresh := settled(); done {
		return fresh
	}
	l := e.lock("upstream:" + cache)
	for !l.TryLock() { // (another fetch of it under way: a chat's first clone can take minutes)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer l.Unlock()                    // (the result is recorded before a waiting chat looks)
	if done, fresh := settled(); done { // (another chat fetched it, or failed to, while this one waited)
		return fresh
	}
	start := time.Now()
	if err := e.fetchUpstream(ctx, p, r); err != nil {
		if ctx.Err() != nil { // the chat stopped or its request ended: not the remote's doing
			return false
		}
		msg := "Couldn't update " + r.Name + " from " + redactURL(r.URL) + ": " + redactURL(gitReason(err))
		upstreamFailed.Store(cache, upstreamFailure{time.Now(), msg})
		e.warnUpstream(p.ID, threadID, cache, msg)
		return false
	}
	if d := time.Since(start); d > 2*time.Second {
		log.Printf("project %s: fetching %s took %v", p.ID, r.Name, d.Round(10*time.Millisecond))
	}
	upstreamFetched.Store(cache, time.Now())
	upstreamFailed.Delete(cache)
	upstreamWarned.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), cache+"\x00") {
			upstreamWarned.Delete(k)
		}
		return true
	})
	return true
}

func (e *Engine) warnUpstream(projectID, threadID, cache, msg string) {
	if _, told := upstreamWarned.LoadOrStore(cache+"\x00"+threadID, true); !told {
		e.Emit(projectID, threadID, "warning", map[string]string{"message": msg}, false)
	}
}

// gitReason is what git said, without the command line gitEnvCtx puts first (which names
// the server's own paths).
func gitReason(err error) string {
	s := err.Error()
	if strings.HasPrefix(s, "git ") {
		if i := strings.Index(s, ": exit status "); i >= 0 {
			if j := strings.Index(s[i+2:], ": "); j >= 0 {
				return s[i+2+j+2:]
			}
		}
	}
	return s
}

func (e *Engine) fetchUpstream(ctx context.Context, p *store.Project, r store.Repo) error {
	if err := e.ensureUpstream(ctx, p, r); err != nil {
		return err
	}
	cache := e.upstreamPath(p.ID, r.Name)
	g, err := e.remoteGit(ctx, r)
	if err != nil {
		return err
	}
	if _, err := git(cache, "remote", "set-url", "origin", g.url()); err != nil {
		return err
	}
	// the remote's default branch, asked while the fetch runs (two round trips at once)
	var head string
	var headErr error
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		head, headErr = g.run(ctx, cache, "ls-remote", "--symref", "origin", "HEAD")
	}()
	_, err = g.run(ctx, cache, "fetch", "--quiet", "--prune", "--no-recurse-submodules", "origin", "+refs/heads/*:refs/heads/*")
	<-asked
	if err != nil {
		return err
	}
	// Follow the remote's default branch if it changed.
	if out, err := head, headErr; err == nil {
		for _, line := range strings.Split(out, "\n") {
			if rest, ok := strings.CutPrefix(line, "ref: "); ok {
				if ref, _, ok := strings.Cut(rest, "\t"); ok && strings.HasPrefix(ref, "refs/heads/") {
					_, _ = git(cache, "symbolic-ref", "HEAD", ref)
				}
			}
		}
	}
	return nil
}

// defaultBranch is the remote's default branch as last seen ("" if unknown).
func defaultBranch(cache string) string {
	b, _ := git(cache, "symbolic-ref", "--short", "HEAD")
	return b
}

func findRepo(p *store.Project, name string) (store.Repo, error) {
	repos := ProjectRepos(p)
	if name == "" && len(repos) == 1 {
		return repos[0], nil
	}
	var names []string
	for _, r := range repos {
		if r.Name == name {
			return r, nil
		}
		names = append(names, r.Name)
	}
	if name == "" {
		return store.Repo{}, fmt.Errorf("say which repository with repo: this project has %s", strings.Join(names, ", "))
	}
	return store.Repo{}, fmt.Errorf("unknown repository %q; this project has: %s", name, strings.Join(names, ", "))
}

// PushResult describes a branch now on the Git host.
type PushResult struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Commit string `json:"commit"`
	URL    string `json:"url"` // the branch on the web
}

func (e *Engine) stagePath(projectID, name string) string {
	return filepath.Join(e.projectDir(projectID), "stage", name+".git")
}

// ensureStage creates the host-only staging repository. It borrows objects from the
// upstream copy (also host-only), so staged bundles only add the chat's new commits.
func (e *Engine) ensureStage(p *store.Project, r store.Repo) (string, error) {
	if !e.repoSavedNow(p.ID, r.Name) {
		return "", fmt.Errorf("repository %s is no longer in the project", r.Name)
	}
	st := e.stagePath(p.ID, r.Name)
	if exists(filepath.Join(st, "HEAD")) {
		return st, nil
	}
	if err := os.MkdirAll(filepath.Dir(st), 0o700); err != nil {
		return "", err
	}
	if _, err := git(filepath.Dir(st), "init", "--bare", "-q", st); err != nil {
		return "", err
	}
	alt := filepath.Join(e.upstreamPath(p.ID, r.Name), "objects") + "\n"
	return st, os.WriteFile(filepath.Join(st, "objects", "info", "alternates"), []byte(alt), 0o600)
}

// stageBranch takes a chat's committed branch into the staging repository as
// refs/stage/<key> and returns its commit. The export runs in a container with no network
// that sees only this project's repositories, so whatever an agent did to the mirror
// (symlinks, alternates, hooks) can't reach anything else on the host.
func (e *Engine) stageBranch(ctx context.Context, p *store.Project, r store.Repo, branch, key string) (string, error) {
	if !branchNameRe.MatchString(branch) || strings.Contains(branch, "..") {
		return "", fmt.Errorf("invalid branch %q", branch)
	}
	l := e.lock("upstream:" + e.upstreamPath(p.ID, r.Name)) // (as refreshUpstream, which may clone it too)
	l.Lock()
	err := e.ensureUpstream(ctx, p, r)
	l.Unlock()
	if err != nil {
		return "", err
	}
	stage, err := e.ensureStage(p, r)
	if err != nil {
		return "", err
	}
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(e.cfg.RunDir, "bundle"), 0o700); err != nil {
		return "", err
	}
	out, err := os.MkdirTemp(filepath.Join(e.cfg.RunDir, "bundle"), "x")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(out)
	if err := chatOwns(projectOwner(e.reposDir(p.ID)), out); err != nil { // (git writes it as the chat's user: chatuser.go)
		return "", err
	}
	// Commits the remote already has are left out of the bundle (when the mirror has them).
	// The chat's own remote branch is not one of them: it may be what we're updating.
	upstream := e.upstreamPath(p.ID, r.Name)
	knownOut, _ := git(upstream, "for-each-ref", "--count=500", "--format=%(objectname) %(refname)", "refs/heads")
	var known []string
	for _, line := range strings.Split(knownOut, "\n") {
		if sha, ref, ok := strings.Cut(line, " "); ok && ref != "refs/heads/"+branch {
			known = append(known, sha)
		}
	}
	// gitSafe: a hostile mirror config (e.g. a promisor remote) can't make git run anything
	// or reach anywhere while exporting. Only a branch that is a plain commit id in the
	// mirror's files is taken, the same one Changes shows (plainRef).
	script := `set -e
repo="$1"; ref="$2"; shift 2
cd "/sb/repos/$repo.git"
echo "MOUNT $(stat -c %d:%i .)"
G="` + gitSafe + `"
` + plainRef + `
tip=$(plain . "$ref")
case "$tip" in NOT_PLAIN) echo "NOT_PLAIN" >&2; exit 3 ;; "") echo "NO_BRANCH" >&2; exit 3 ;; esac
[ "$($G rev-parse -q --verify "$ref^{commit}")" = "$tip" ] || { echo "NOT_PLAIN" >&2; exit 3; }
: > /tmp/revs
for s in "$@"; do $G cat-file -e "$s^{commit}" 2>/dev/null && echo "^$s" >> /tmp/revs || true; done
echo "$ref" >> /tmp/revs
if ! $G bundle create /out/branch.bundle --stdin < /tmp/revs 2>/tmp/err; then
  grep -q "empty bundle" /tmp/err && { echo "UPTODATE $tip"; exit 0; }
  cat /tmp/err >&2; exit 1
fi`
	// The mirror is mounted on its own (a link in its place is refused here, never followed),
	// and the container says which directory it got.
	want, err := dirID(e.mirrorPath(p.ID, r.Name))
	if err != nil {
		return "", fmt.Errorf("nothing committed on %s in %s yet; commit first", branch, r.Name)
	}
	args := []string{"run", "--rm", "--pull=never", "--network", "none", "--user", projectOwner(e.reposDir(p.ID)).RunAs(),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "256", "--memory", "1g",
		"--label", "switchboard=1", "-e", "HOME=/tmp", "-e", "GIT_ALLOW_PROTOCOL=", "-e", "GIT_NO_LAZY_FETCH=1",
		"-v", e.mirrorPath(p.ID, r.Name) + ":/sb/repos/" + r.Name + ".git:ro", "-v", out + ":/out", // (only this mirror: its alternates can't reach another's)
		image, "sh", "-c", script, "sh", r.Name, "refs/heads/" + branch}
	args = append(args, known...)
	res, err := docker(ctx, args...)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "NOT_PLAIN"):
			return "", fmt.Errorf("%s in %s isn't a plain commit (a symbolic ref or a link); Switchboard won't show or push it", branch, r.Name)
		case strings.Contains(err.Error(), "NO_BRANCH"):
			return "", fmt.Errorf("nothing committed on %s in %s yet; commit first", branch, r.Name)
		case strings.Contains(err.Error(), "empty bundle"):
			return "", fmt.Errorf("%s in %s has no commits the remote doesn't already have", branch, r.Name)
		}
		return "", fmt.Errorf("couldn't export %s from %s: %v", branch, r.Name, err)
	}
	mount, res, _ := strings.Cut(res, "\n")
	if mount != "MOUNT "+want {
		return "", fmt.Errorf("couldn't export %s from %s: the export saw another directory than the mirror", branch, r.Name)
	}
	ref := "refs/stage/" + key
	if tip, ok := strings.CutPrefix(strings.TrimSpace(res), "UPTODATE "); ok {
		// Nothing the remote lacks: the branch tip is already there (e.g. pushed last turn).
		if !shaRe.MatchString(tip) {
			return "", fmt.Errorf("couldn't export %s from %s", branch, r.Name)
		}
		if _, err := git(upstream, "cat-file", "-e", tip+"^{commit}"); err != nil {
			return "", fmt.Errorf("%s in %s has no commits the remote doesn't already have", branch, r.Name)
		}
		if _, err := git(stage, "update-ref", ref, tip); err != nil {
			return "", err
		}
		return tip, nil
	}
	// Only a regular file written by the export is accepted: never a symlink or directory
	// that would point host git somewhere else.
	bundle := filepath.Join(out, "branch.bundle")
	if fi, err := os.Lstat(bundle); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("the export of %s produced no bundle", branch)
	}
	if _, err := git(stage, "bundle", "verify", "-q", bundle); err != nil {
		return "", fmt.Errorf("the exported branch failed verification: %v", err)
	}
	// The export container has exited, so the checked file can no longer be swapped.
	if _, err := git(stage, "-c", "transfer.fsckObjects=true", "-c", "core.hooksPath=/dev/null",
		"fetch", "--quiet", "--no-tags", "--", bundle, "+refs/heads/"+branch+":"+ref); err != nil {
		return "", fmt.Errorf("the exported branch failed verification: %v", err)
	}
	return git(stage, "rev-parse", ref)
}

var shaRe = lazyRegexp(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// dropStage removes a staged ref once it's no longer needed.
func (e *Engine) dropStage(projectID, repo, key string) {
	_, _ = git(e.stagePath(projectID, repo), "update-ref", "-d", "refs/stage/"+key)
}

// pushStaged pushes refs/stage/<key> to the real remote's branch target. Only the chat's
// own branch is ever force-updated; any other branch only fast-forwards.
func (e *Engine) pushStaged(ctx context.Context, t *store.Thread, p *store.Project, r store.Repo, key, target string) (*PushResult, error) {
	if !branchNameRe.MatchString(target) || strings.Contains(target, "..") {
		return nil, fmt.Errorf("invalid branch name %q", target)
	}
	stage, err := e.ensureStage(p, r)
	if err != nil {
		return nil, err
	}
	sha, err := git(stage, "rev-parse", "--verify", "refs/stage/"+key)
	if err != nil {
		return nil, errors.New("the staged commit is gone; ask the agent to push again")
	}
	g, err := e.remoteGit(ctx, r)
	if err != nil {
		return nil, err
	}
	refspec := "refs/stage/" + key + ":refs/heads/" + target
	if target == t.Branch {
		refspec = "+" + refspec
	}
	if _, err := g.run(ctx, stage, "push", "--quiet", "--recurse-submodules=no", "--", g.url(), refspec); err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "non-fast-forward") || strings.Contains(msg, "fetch first"):
			return nil, fmt.Errorf("%s on %s has commits this branch doesn't; merge upstream/%s first", target, r.Name, target)
		case githubWorkflowsRefusal(msg):
			return nil, e.workflowPushRefused(r, target, msg)
		case strings.Contains(msg, "remote rejected") || strings.Contains(msg, "protected"):
			return nil, fmt.Errorf("the remote refused to update %s (it may be a protected branch): %s", target, redactURL(msg))
		case strings.Contains(msg, "403") || strings.Contains(msg, "denied") || strings.Contains(msg, "not allowed"):
			return nil, fmt.Errorf("the remote refused the push. If this connection was set up read-only, reconnect it in Settings → Git with write access")
		}
		return nil, fmt.Errorf("push to %s failed: %s", redactURL(r.URL), msg)
	}
	upstreamFetched.Delete(e.upstreamPath(p.ID, r.Name)) // the remote changed
	res := &PushResult{Repo: r.Name, Branch: target, Commit: sha, URL: webBranchURL(r.URL, target)}
	e.Emit(p.ID, t.ID, "pushed", res, false)
	return res, nil
}

// workflowPushRefused: which workflow GitHub refused a push for, and where to allow it.
func (e *Engine) workflowPushRefused(r store.Repo, target, msg string) error {
	file, hint := "", ""
	if m := githubWorkflowFile.get().FindStringSubmatch(msg); m != nil {
		file = " (" + m[1] + ")"
	}
	if c, err := e.repoConnection(r); err == nil {
		hint = workflowsRefused(c)
	}
	return fmt.Errorf("GitHub refused to update %s: it changes a GitHub Actions workflow%s, which needs the Workflows permission%s", target, file, hint)
}

// Push stages the chat's branch now and publishes it to target (default: the chat's own
// branch name).
func (e *Engine) Push(ctx context.Context, t *store.Thread, repoName, target string) (*PushResult, error) {
	p, r, err := e.gitRepo(t, repoName)
	if err != nil {
		return nil, err
	}
	if target == "" {
		target = t.Branch
	}
	l := e.lock("stage:" + p.ID + "/" + r.Name)
	l.Lock()
	defer l.Unlock()
	if _, err := e.stageBranch(ctx, p, r, t.Branch, t.ID); err != nil {
		return nil, err
	}
	return e.pushStaged(ctx, t, p, r, t.ID, target)
}

func (e *Engine) gitRepo(t *store.Thread, repoName string) (*store.Project, store.Repo, error) {
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return nil, store.Repo{}, err
	}
	r, err := findRepo(p, repoName)
	if err != nil {
		return nil, store.Repo{}, err
	}
	if r.URL == "" {
		return nil, store.Repo{}, fmt.Errorf("%s has no remote repository; add one in project settings first", r.Name)
	}
	return p, r, nil
}

// webBranchURL turns a clone URL into the branch's page on GitHub/GitLab (best effort).
func webBranchURL(cloneURL, branch string) string {
	u, err := url.Parse(cloneURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	u.User = nil
	path := strings.TrimSuffix(u.Path, ".git")
	if u.Host == "github.com" {
		return "https://github.com" + path + "/tree/" + branch
	}
	return u.Scheme + "://" + u.Host + path + "/-/tree/" + branch
}

// PRResult describes an opened (or already open) pull/merge request.
type PRResult struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Kind   string `json:"kind"` // pull_request | merge_request
	Base   string `json:"base"`
	Branch string `json:"branch"`
	Exists bool   `json:"exists,omitempty"`
	Draft  bool   `json:"draft,omitempty"`
}

// OpenPR publishes the chat's branch (staged now, or the commit staged under key when an
// approval was requested) and opens a pull request (GitHub) or merge request (GitLab) into
// base (default: the repository's branch as the project sets it, else the remote's default branch).
func (e *Engine) OpenPR(ctx context.Context, t *store.Thread, repoName, title, body, base, key string, draft bool) (*PRResult, error) {
	p, r, err := e.gitRepo(t, repoName)
	if err != nil {
		return nil, err
	}
	if r.Conn == "" {
		return nil, fmt.Errorf("opening a pull request needs %s to come from a GitHub or GitLab connection (Settings → Git)", r.Name)
	}
	if strings.TrimSpace(title) == "" {
		return nil, errors.New("a title is required")
	}
	if base != "" && (!branchNameRe.MatchString(base) || strings.Contains(base, "..")) {
		return nil, fmt.Errorf("invalid base branch %q", base) // checked before anything is pushed
	}
	l := e.lock("stage:" + p.ID + "/" + r.Name)
	l.Lock()
	defer l.Unlock()
	if key == "" {
		key = t.ID
		if _, err := e.stageBranch(ctx, p, r, t.Branch, key); err != nil {
			return nil, err
		}
	}
	pushed, err := e.pushStaged(ctx, t, p, r, key, t.Branch)
	if err != nil {
		return nil, err
	}
	if base == "" {
		base = r.Branch // (the branch the project pins, else the default branch)
	}
	if base == "" {
		base = defaultBranch(e.upstreamPath(p.ID, r.Name))
	}
	if base == "" || !branchNameRe.MatchString(base) {
		return nil, fmt.Errorf("don't know which branch to target; pass base explicitly")
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return nil, err
	}
	var res *PRResult
	switch c.Kind {
	case "github":
		res, err = githubPR(ctx, r.URL, token, pushed.Branch, base, title, body, draft)
	case "gitlab":
		res, err = gitlabMR(ctx, c.BaseURL, r.URL, token, pushed.Branch, base, title, body, draft)
	default:
		err = fmt.Errorf("unsupported connection %q", c.Kind)
	}
	if err != nil {
		return nil, err
	}
	res.Repo, res.Base, res.Branch = r.Name, base, pushed.Branch
	// tracked from now on: the watcher follows it until it's merged or closed (pulls.go)
	if err := e.st.PutPullRequest(&store.PullRequest{ThreadID: t.ID, Repo: r.Name, ProjectID: p.ID, Kind: res.Kind, Number: res.Number,
		URL: res.URL, Title: res.Title, Branch: res.Branch, Base: base, Draft: res.Draft}); err != nil {
		log.Printf("recording %s's pull request: %v", t.ID, err)
	}
	e.Emit(p.ID, t.ID, "pull_request", res, false)
	if t.ParentID != "" { // the coordinator's chat lists its helpers' requests too
		e.Emit(p.ID, t.ParentID, "pull_request", map[string]any{"repo": res.Repo, "number": res.Number, "title": res.Title, "url": res.URL,
			"kind": res.Kind, "base": res.Base, "branch": res.Branch, "exists": res.Exists, "draft": res.Draft, "from": t.ID}, false)
	}
	e.emitPulls(p.ID)
	return res, nil
}

func githubPR(ctx context.Context, cloneURL, token, head, base, title, body string, draft bool) (*PRResult, error) {
	owner, repo, ok := githubOwnerRepo(cloneURL)
	if !ok {
		return nil, fmt.Errorf("not a GitHub repository URL: %s", cloneURL)
	}
	h := ghHeaders(token, "token")
	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		Title   string `json:"title"`
	}
	err := httpJSON(ctx, "POST", fmt.Sprintf("%s/repos/%s/%s/pulls", githubAPI, owner, repo), h,
		map[string]any{"title": title, "head": head, "base": base, "body": body, "draft": draft}, &pr)
	if statusOf(err) == 422 && strings.Contains(err.Error(), "already exists") {
		var list []struct {
			Number  int    `json:"number"`
			HTMLURL string `json:"html_url"`
			Title   string `json:"title"`
			Draft   bool   `json:"draft"`
		}
		q := url.Values{"head": {owner + ":" + head}, "state": {"open"}}
		if err2 := httpJSON(ctx, "GET", fmt.Sprintf("%s/repos/%s/%s/pulls?%s", githubAPI, owner, repo, q.Encode()), h, nil, &list); err2 == nil && len(list) > 0 {
			return &PRResult{Number: list[0].Number, URL: list[0].HTMLURL, Title: list[0].Title, Kind: "pull_request", Exists: true, Draft: list[0].Draft}, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("GitHub didn't open the pull request: %w", err)
	}
	return &PRResult{Number: pr.Number, URL: pr.HTMLURL, Title: pr.Title, Kind: "pull_request", Draft: draft}, nil
}

func gitlabProjectPath(baseURL, cloneURL string) (string, error) {
	u, err := url.Parse(cloneURL)
	if err != nil {
		return "", err
	}
	bu, err := url.Parse(baseURL)
	if err != nil || bu.Host != u.Host {
		return "", fmt.Errorf("%s is not on %s", cloneURL, baseURL)
	}
	path := strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/")
	if prefix := strings.Trim(bu.Path, "/"); prefix != "" { // GitLab served under a path
		if !strings.HasPrefix(path, prefix+"/") {
			return "", fmt.Errorf("%s is not under %s", cloneURL, baseURL)
		}
		path = strings.TrimPrefix(path, prefix+"/")
	}
	if path == "" {
		return "", fmt.Errorf("no project path in %s", cloneURL)
	}
	return path, nil
}

func gitlabMR(ctx context.Context, baseURL, cloneURL, token, source, target, title, body string, draft bool) (*PRResult, error) {
	if draft && !gitlabDraftTitle.MatchString(title) { // GitLab's draft mark: the title's prefix
		title = "Draft: " + title
	}
	path, err := gitlabProjectPath(baseURL, cloneURL)
	if err != nil {
		return nil, err
	}
	api := strings.TrimRight(baseURL, "/") + "/api/v4/projects/" + url.PathEscape(path) + "/merge_requests"
	h := map[string]string{"PRIVATE-TOKEN": token}
	var mr struct {
		IID    int    `json:"iid"`
		WebURL string `json:"web_url"`
		Title  string `json:"title"`
	}
	err = httpJSON(ctx, "POST", api, h, map[string]any{"source_branch": source, "target_branch": target, "title": title, "description": body}, &mr)
	if statusOf(err) == 409 {
		var list []struct {
			IID    int    `json:"iid"`
			WebURL string `json:"web_url"`
			Title  string `json:"title"`
		}
		q := url.Values{"source_branch": {source}, "state": {"opened"}}
		if err2 := httpJSON(ctx, "GET", api+"?"+q.Encode(), h, nil, &list); err2 == nil && len(list) > 0 {
			return &PRResult{Number: list[0].IID, URL: list[0].WebURL, Title: list[0].Title, Kind: "merge_request", Exists: true,
				Draft: gitlabDraftTitle.MatchString(list[0].Title)}, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("GitLab didn't open the merge request: %w", err)
	}
	return &PRResult{Number: mr.IID, URL: mr.WebURL, Title: mr.Title, Kind: "merge_request", Draft: draft}, nil
}

// gitlabDraftTitle: a merge request GitLab treats as a draft ("Draft:", "[Draft]", "(Draft)").
var gitlabDraftTitle = lazyRegexp(`(?i)^\s*(draft:|\[draft\]|\(draft\))`)

// repoConnection returns the connection that serves a repository.
func (e *Engine) repoConnection(r store.Repo) (*store.Connection, error) {
	u, err := url.Parse(r.URL)
	if err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("repositories from a connection must use an https:// URL")
	}
	c, err := e.st.Connection(r.Conn)
	if err != nil {
		if c, err = e.connectionForHost(u.Host); err != nil {
			return nil, err
		}
	}
	if !connectionServes(c, u.Host) {
		return nil, fmt.Errorf("%s is not served by the %s connection", u.Host, c.Kind)
	}
	return c, nil
}

// hostToken returns the connection and an API token for a repository.
func (e *Engine) hostToken(ctx context.Context, r store.Repo) (*store.Connection, string, error) {
	c, err := e.repoConnection(r)
	if err != nil {
		return nil, "", err
	}
	switch c.Kind {
	case "github":
		var sec githubSecret
		if err := json.Unmarshal(c.Secret, &sec); err != nil {
			return nil, "", err
		}
		if sec.isPAT() {
			if sec.Expires != 0 && sec.Expires <= time.Now().Unix() {
				name := c.Name
				if name == "" {
					name = DefaultConnName(c.Kind)
				}
				return nil, "", fmt.Errorf("the GitHub token of the %q connection has expired: replace it in Settings → Git connections", name)
			}
			return c, sec.Token, nil
		}
		owner, repo, ok := githubOwnerRepo(r.URL)
		if !ok {
			return nil, "", fmt.Errorf("not a GitHub URL: %s", r.URL)
		}
		key := fmt.Sprintf("%s:%d:%s/%s", c.ID, sec.AppID, strings.ToLower(owner), strings.ToLower(repo))
		conns.mu.Lock()
		known, ok := conns.repoInsts[key]
		gen := conns.gen
		conns.mu.Unlock()
		if ok && time.Since(known.fetched) < repoInstTTL {
			tok, err := e.installationToken(ctx, c.ID, sec, known.id)
			if err == nil {
				return c, tok, nil
			}
			if ctx.Err() != nil { // (given up, not moved)
				return nil, "", err
			}
			conns.mu.Lock() // (moved or removed: ask GitHub again)
			delete(conns.repoInsts, key)
			conns.mu.Unlock()
		}
		jwt, err := githubAppJWT(sec)
		if err != nil {
			return nil, "", err
		}
		var inst struct {
			ID int64 `json:"id"`
		}
		if err := httpJSON(ctx, "GET", fmt.Sprintf("%s/repos/%s/%s/installation", githubAPI, owner, repo), ghHeaders(jwt, "Bearer"), nil, &inst); err != nil {
			return nil, "", fmt.Errorf("the Switchboard GitHub App is not installed on %s/%s", owner, repo)
		}
		tok, err := e.installationToken(ctx, c.ID, sec, inst.ID)
		if err == nil {
			conns.mu.Lock()
			if conns.gen == gen { // (not when it was forgotten meanwhile: maybe stale)
				conns.repoInsts[key] = cachedRepoInst{inst.ID, time.Now()}
			}
			conns.mu.Unlock()
		}
		return c, tok, err
	case "gitlab":
		var sec gitlabSecret
		if err := json.Unmarshal(c.Secret, &sec); err != nil {
			return nil, "", err
		}
		return c, sec.Token, nil
	}
	return nil, "", fmt.Errorf("unknown connection kind %q", c.Kind)
}
