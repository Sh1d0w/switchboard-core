package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// errNotGitApproval: the inbox item isn't a push or pull request approval.
var errNotGitApproval = errors.New("not a push or pull request approval")

// stagedGone is what an approval's diff says once its staged commit is no longer kept (the
// approval was answered, and the staged ref dropped).
const stagedGone = "The staged commit is gone: this approval was answered."

// ApprovalDiff is what approving a push or pull request would publish: the staged commit's
// own changes (its commits, files and patch), compared with the branch it goes into: the
// pull request's base when the agent named one, else the repository's branch (the project's, else the remote's default), from their
// merge-base, as Changes compares a chat's branch. Everything comes from the inbox item and
// is read on the host from the host-only stage repository, which only a bundle the host
// verified and indexed itself filled when the agent asked (stageBranch), and the host-only
// upstream copy it borrows from: nothing the agent can still change, unlike its mirror.
func (e *Engine) ApprovalDiff(ctx context.Context, itemID string) (*RepoChanges, error) {
	it, err := e.st.InboxItem(itemID)
	if err != nil {
		return nil, err
	}
	var a map[string]string
	if it.Kind != "approval" || json.Unmarshal([]byte(it.Body), &a) != nil ||
		(a["action"] != "push_branch" && a["action"] != "open_pull_request") || a["key"] == "" {
		return nil, errNotGitApproval
	}
	p, err := e.st.Project(it.ProjectID)
	if err != nil {
		return nil, err
	}
	r, err := findRepo(p, a["repo"])
	if err != nil {
		return nil, err
	}
	rc := &RepoChanges{Repo: r.Name, Branch: a["chat_branch"], Commits: []string{}, Files: []FileChange{}}
	if !threadIDRe.MatchString(a["key"]) || !shaRe.MatchString(a["commit"]) { // (a key is a chat or approval id)
		rc.Error = stagedGone
		return rc, nil
	}
	stage, up := e.stagePath(p.ID, r.Name), e.upstreamPath(p.ID, r.Name)
	l := e.lock("stage:" + p.ID + "/" + r.Name) // (an answer drops the staged ref meanwhile)
	l.Lock()
	defer l.Unlock()
	if it.Answered != 0 || !exists(stage) {
		rc.Error = stagedGone
		return rc, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	g := func(max int, args ...string) (string, error) { return stageGit(ctx, stage, max, args...) }
	tip, err := g(1<<10, "rev-parse", "-q", "--verify", "refs/stage/"+a["key"]+"^{commit}")
	if tip = strings.TrimSpace(tip); err != nil || tip != a["commit"] {
		rc.Error = stagedGone
		return rc, nil
	}
	rc.Head = tip
	base := a["base"]
	if base == "" || a["action"] != "open_pull_request" {
		base = firstNonEmpty(pinnedBranch(r), defaultBranch(up)) // (the repository's branch: the project's, else the default)
	}
	if !branchNameRe.MatchString(base) || strings.Contains(base, "..") {
		base = ""
	}
	rc.Base = base
	from := ""
	if base != "" {
		if sha, err := git(up, "rev-parse", "-q", "--verify", "refs/heads/"+base+"^{commit}"); err == nil && shaRe.MatchString(sha) {
			if mb, err := g(1<<10, "merge-base", tip, sha); err == nil && shaRe.MatchString(strings.TrimSpace(mb)) {
				from = strings.TrimSpace(mb)
			}
		}
	}
	if from == "" { // (no common history: everything is new)
		if from, err = g(1<<10, "hash-object", "-t", "tree", "/dev/null"); err != nil {
			return nil, err
		}
		from = strings.TrimSpace(from)
	}
	// The same sections Changes reads (parseChanges), from the same commands.
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	sep := "SB-" + hex.EncodeToString(b)
	diff := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color", "--src-prefix=a/", "--dst-prefix=b/"}
	var out strings.Builder
	out.WriteString(sep + "\n" + tip + "\n" + sep + "\n")
	log, err := g(64<<10, "log", "--no-show-signature", "--format=%h %s", "-n", "50", from+".."+tip)
	if err != nil {
		log, err = g(64<<10, "log", "--no-show-signature", "--format=%h %s", "-n", "50", tip)
	}
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(strings.TrimRight(log, "\n"), "\n") {
		out.WriteString(cut(l, 200) + "\n")
	}
	numstat, err := g(1<<20, append(diff, "--numstat", from, tip)...)
	if err != nil {
		return nil, err
	}
	if lines := strings.Split(strings.TrimRight(numstat, "\n"), "\n"); len(lines) > 2000 {
		numstat = strings.Join(lines[:2000], "\n")
	}
	out.WriteString(sep + "\n" + strings.TrimRight(numstat, "\n") + "\n" + sep + "\n")
	patch, err := g(maxPatch, append(diff, from, tip)...)
	if err != nil && !errors.Is(err, errTooMuch) {
		return nil, err
	}
	out.WriteString(patch + "\n" + sep + "\n")
	parseChanges(out.String(), sep, rc)
	rc.Truncated = rc.Truncated || errors.Is(err, errTooMuch)
	return rc, nil
}

// errTooMuch: stageGit's output was cut at its limit.
var errTooMuch = errors.New("output cut short")

// stageGit runs host git in a host-only repository with nothing from this computer's git
// config (deterministic output: no pager, colours, prefixes or drivers of the user's) and
// returns at most max bytes of its stdout (errTooMuch when there was more).
func stageGit(ctx context.Context, dir string, max int, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=false",
		"-c", "core.fsmonitor=false", "-c", "log.showSignature=false", "-c", "diff.external=", "-c", "core.attributesFile=/dev/null"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0", "GIT_PAGER=cat", "PAGER=cat")
	cmd.WaitDelay = 5 * time.Second
	out := &prefix{max: max}
	errs := &prefix{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = out, errs
	if err := cmd.Run(); err != nil && !out.over {
		return "", fmt.Errorf("stage %s: %v: %s", args[0], err, strings.TrimSpace(errs.b.String()))
	}
	if out.over {
		return out.b.String(), errTooMuch
	}
	return out.b.String(), nil
}

// prefix keeps the first max bytes written to it, and notes whether there were more.
type prefix struct {
	b    strings.Builder
	max  int
	over bool
}

func (p *prefix) Write(b []byte) (int, error) {
	if room := p.max - p.b.Len(); len(b) > room {
		p.b.Write(b[:max(room, 0)])
		p.over = true
	} else {
		p.b.Write(b)
	}
	return len(b), nil
}
