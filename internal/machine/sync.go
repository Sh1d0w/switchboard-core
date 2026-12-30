package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// The control plane's copies of a project's repositories are the source of truth. This
// machine fetches what it lacks before a chat's turn and sends a chat's branch back after,
// always with git in a network-less container (agents write these repositories too); branch
// tips are read from the ref files. The upstream copies are host-only (agents only read
// them), so plain git is fine there.

// liveBranches are the branches of the project's chats running here, which those chats own
// while they run: a sync never moves them.
func (a *Agent) liveBranches(pid string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, ch := range a.chats {
		if ch.saved.ProjectID == pid {
			out = append(out, "refs/heads/"+ch.saved.Branch)
		}
	}
	return out
}

// syncProject brings this machine's copies of a project's repositories (and the upstream
// copies) up to the control plane's, except the branches of chats running here. The
// repositories sync at the same time, at most syncers at once.
//
// prog, for a chat's start: the repositories being copied show in its workspace step.
func (a *Agent) syncProject(ctx context.Context, pid string, repos []string, prog *startProgress) error {
	l := a.lock("project:" + pid)
	l.Lock()
	defer l.Unlock()
	mirror := a.paths("", pid).Repos
	if err := os.MkdirAll(mirror, 0o700); err != nil {
		return err
	}
	if err := core.ChatOwns(core.ProjectOwner(mirror), mirror); err != nil { // (git makes the copies in it as the chats' user)
		return err
	}
	skip := a.liveBranches(pid)
	for _, repo := range repos {
		if !validName(repo) {
			return fmt.Errorf("bad repository name %q", repo)
		}
	}
	// A repository the control plane refuses doesn't stop the others; the control plane not
	// answering at all (a transport error) stops them at once: they'd each wait out the same.
	parent := ctx
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	errs := make([]error, len(repos))
	count := newSyncCount(prog, len(repos))
	slots := make(chan struct{}, syncers)
	var wg sync.WaitGroup
	for i, repo := range repos { // (started in the project's order, syncers at a time)
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			errs[i] = fmt.Errorf("%s: %w", repo, context.Cause(ctx))
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer count.repoDone()
			// The upstream copy first: the copy then takes the history the two share from it,
			// here, and the control plane sends only the rest (it came over twice before,
			// once for each copy: gigabytes for a large repository).
			var ue *url.Error
			what, err := repo, a.syncUpstream(ctx, pid, repo, count) // (the control plane gone: named by the repository)
			// (the control plane not answering: the copy would wait out the same)
			if up := err; !errors.As(up, &ue) {
				what, err = repo, a.syncCopy(ctx, pid, repo, mirror, skip, up == nil, count)
				if err == nil && up != nil {
					what, err = repo+" upstream", up
				}
			}
			if err == nil {
				return
			}
			errs[i] = fmt.Errorf("%s: %w", what, err)
			if errors.As(err, &ue) && ctx.Err() == nil && parent.Err() == nil {
				stop(errs[i])
			}
		}()
	}
	wg.Wait()
	if count.shown() { // (the copying is over: the rest of the workspace)
		count.prog.report(core.PhaseWorkspace, 0, 0)
	}
	cause := context.Cause(ctx) // (the error that stopped the others, if one did)
	for _, err := range errs {  // the first in the project's order, but not one stopped by another's
		if err != nil && (parent.Err() != nil || cause == nil || !errors.Is(err, context.Canceled) && !errors.Is(err, cause)) {
			return err
		}
	}
	if cause != nil && parent.Err() == nil {
		return cause
	}
	return nil
}

// syncers bounds a project's repositories syncing at once.
const syncers = 4

// syncCopy is syncRepo, done again for everything when the copy turned out to lack history it
// was thought to have.
func (a *Agent) syncCopy(ctx context.Context, pid, repo, mirror string, skip []string, seed bool, count *syncCount) error {
	skipped, err := a.syncRepo(ctx, pid, repo, mirror, skip, seed, false, count)
	if err != nil || len(skipped) == 0 {
		return err
	}
	log.Printf("project %s: %s: its copy lacks the commits of %s: taking everything again", pid, repo, strings.Join(skipped, ", "))
	a.sound.Delete(pid + "/" + repo)
	if skipped, err = a.syncRepo(ctx, pid, repo, mirror, skip, false, true, count); err != nil || len(skipped) == 0 {
		return err
	}
	return fmt.Errorf("the server's copy lacks the commits of %s", strings.Join(skipped, ", "))
}

// syncRepo brings the copy of a repository up to the control plane's; seed: the upstream
// copy is up to date, so the copy can take the history they share from it first; whole: the
// control plane sends everything, whatever the copy has. skipped are the branches that
// couldn't move: their commits didn't come.
func (a *Agent) syncRepo(ctx context.Context, pid, repo, mirror string, skip []string, seed, whole bool, count *syncCount) (skipped []string, err error) {
	in, err := os.MkdirTemp(a.spool(), "sync-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(in)
	if err := core.ChatOwns(core.ProjectOwner(mirror), in); err != nil { // (git reads it as the chats' user: core/chatuser.go)
		return nil, err
	}
	local := core.ReadRefs(filepath.Join(mirror, repo+".git"))
	haves := maps.Clone(local)
	if whole {
		clear(haves)
	}
	if seed {
		have, sig := a.seed(ctx, pid, repo, mirror, local)
		for i, sha := range have {
			haves["upstream/"+strconv.Itoa(i)] = sha // (only the ids are sent)
		}
		if sig != "" { // (kept once the copy synced: a sync that failed seeds again)
			defer func() {
				if err == nil {
					a.seeded.Store(pid+"/"+repo, sig)
				}
			}()
		}
	}
	refs, def, err := a.fetchBundle(ctx, "/machine/v1/p/"+pid+"/repos/"+repo+"/bundle", haves, filepath.Join(in, "x.bundle"), count)
	if err != nil {
		return nil, err
	}
	// The copy's HEAD follows the control plane's: a new copy's is git's default (master), and
	// a checkout of HEAD (a chat with no base branch) failed where the default branch is main.
	head := ""
	if def != "" && core.ValidRef("refs/heads/"+def) {
		head = "refs/heads/" + def
	}
	tips := make([]string, 0, len(refs))
	var lines []string
	moved := false
	for ref, sha := range refs {
		tips = append(tips, sha)
		lines = append(lines, sha+" "+ref)
		moved = moved || (local[ref] != sha && !contains(skip, ref))
	}
	defer a.cpTips.Store(pid+"/"+repo, tips)
	if !moved && (head == "" || core.ReadHead(filepath.Join(mirror, repo+".git")) == head) {
		return nil, nil
	}
	image, err := a.syncImage(ctx)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(in, "refs"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(in, "skip"), []byte(strings.Join(skip, "\n")+"\n"), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(in, "head"), []byte(head), 0o644); err != nil {
		return nil, err
	}
	out, err := core.GitContainer(ctx, image, mirror, true, in, "/in:ro", core.MachineImportScript, repo)
	for line := range strings.SplitSeq(out, "\n") {
		if ref, ok := strings.CutPrefix(line, "SKIPPED "); ok {
			skipped = append(skipped, strings.TrimPrefix(ref, "refs/heads/"))
		}
	}
	return skipped, err
}

// syncImage is the image the sync's git runs in (repositories syncing together: one pull or
// build of it).
func (a *Agent) syncImage(ctx context.Context) (string, error) {
	bl := a.lock("base-image")
	bl.Lock()
	defer bl.Unlock()
	return a.baseImage(ctx)
}

// seed gives the copy of a repository (made if new) the commits of its upstream copy, from
// that copy on this machine: git runs in a container over both (the copy is agent-written;
// the upstream copy, mounted read-only, is this machine's own). It returns the upstream tips
// the copy now has, which the control plane then leaves out of the copy's bundle, and what to
// keep once the copy synced (so the same upstream isn't seeded again). Nothing when the copy's
// branches already hold every upstream tip, when the upstream copy hasn't moved since the last
// seed (what's new comes in the bundle, as before), or when the seed failed (the bundle then
// carries everything).
func (a *Agent) seed(ctx context.Context, pid, repo, mirror string, local map[string]string) (have []string, sig string) {
	up := filepath.Join(a.paths("", pid).Upstream, repo+".git")
	tips := slices.Compact(slices.Sorted(maps.Values(core.ReadRefs(up))))
	has := map[string]bool{}
	for _, sha := range local {
		has[sha] = true
	}
	if !slices.ContainsFunc(tips, func(sha string) bool { return !has[sha] }) {
		return nil, "" // (none, or every one a branch of the copy: they're sent as haves already)
	}
	sig = strings.Join(tips, " ")
	if v, ok := a.seeded.Load(pid + "/" + repo); ok && v == sig {
		return nil, ""
	}
	image, err := a.syncImage(ctx)
	if err != nil {
		return nil, ""
	}
	out, err := core.GitContainerMounts(ctx, image, mirror, true, []string{up + ":/up:ro"}, core.MachineSeedScript, repo)
	if err != nil {
		log.Printf("project %s: %s: taking its upstream copy's history: %v", pid, repo, err)
		return nil, ""
	}
	for _, sha := range strings.Fields(out) {
		if core.ValidSHA(sha) {
			have = append(have, sha)
		}
	}
	return have, sig
}

// syncUpstream refreshes the host-only upstream copy.
func (a *Agent) syncUpstream(ctx context.Context, pid, repo string, count *syncCount) error {
	dir := filepath.Join(a.paths("", pid).Upstream, repo+".git")
	tmp, err := os.MkdirTemp(a.spool(), "up-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "x.bundle")
	refs, def, err := a.fetchBundle(ctx, "/machine/v1/p/"+pid+"/repos/"+repo+"/upstream", core.ReadRefs(dir), file, count)
	if err != nil || len(refs) == 0 {
		return err // or no upstream (a local-only repository)
	}
	if _, err := os.Stat(dir); err != nil {
		if out, err := core.Git(ctx, "", "init", "-q", "--bare", dir); err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
	}
	if fi, err := os.Stat(file); err == nil && fi.Size() > 0 {
		if out, err := core.Git(ctx, dir, "-c", "transfer.fsckObjects=true", "fetch", "-q", "--no-tags", "--no-write-fetch-head", file, "+refs/heads/*:refs/heads/*"); err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
	}
	for ref, sha := range refs {
		_, _ = core.Git(ctx, dir, "update-ref", ref, sha)
	}
	if def != "" && core.ValidRef("refs/heads/"+def) {
		_, _ = core.Git(ctx, dir, "symbolic-ref", "HEAD", "refs/heads/"+def)
	}
	return nil
}

// bundleMax is how long the control plane may take to begin sending a bundle: it gives itself 10
// minutes to make one (core's serveBundle).
const bundleMax = 15 * time.Minute

// fetchBundle asks the control plane for what this copy (haves: its refs) lacks: the
// branch tips (only well-formed ones are kept), the default branch, and a bundle in file.
func (a *Agent) fetchBundle(ctx context.Context, path string, haves map[string]string, file string, count *syncCount) (map[string]string, string, error) {
	q := url.Values{}
	seen := map[string]bool{}
	for _, h := range haves {
		if !seen[h] {
			seen[h] = true
			q.Add("have", h)
		}
	}
	req, err := http.NewRequestWithContext(ctx, "GET", a.Server+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	resp, err := release.Do(a.client, req, bundleMax)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var raw map[string]string
	if err := json.Unmarshal([]byte(resp.Header.Get("X-Sb-Refs")), &raw); err != nil {
		return nil, "", fmt.Errorf("bad branch list")
	}
	refs := map[string]string{}
	for ref, sha := range raw {
		if core.ValidRef(ref) && core.ValidSHA(sha) {
			refs[ref] = sha
		}
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) // (git reads it as the chat's user)
	if err != nil {
		return nil, "", err
	}
	_, err = io.Copy(f, countingReader{resp.Body, count})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return refs, resp.Header.Get("X-Sb-Default"), err
}

// copyShown: the bytes a start's sync receives before it shows as copying (a few new commits
// come in a moment and stay "Preparing workspace": the card would only flash). A variable
// for the tests.
var copyShown int64 = 16 << 20

// syncCount follows a start's sync of the project's repositories, for its progress: the
// repositories done and the bytes received. It shows once copyShown bytes have arrived.
// Nil-safe: only a start has one.
type syncCount struct {
	prog  *startProgress
	total int
	done  atomic.Int32
	bytes atomic.Int64
	last  atomic.Int64 // when the progress was last given (Unix ns)
}

func newSyncCount(p *startProgress, total int) *syncCount {
	if p == nil {
		return nil
	}
	return &syncCount{prog: p, total: total}
}

func (c *syncCount) add(n int) {
	if c == nil || n <= 0 {
		return
	}
	c.bytes.Add(int64(n))
	now := time.Now().UnixNano()
	if l := c.last.Load(); now-l >= int64(250*time.Millisecond) && c.last.CompareAndSwap(l, now) {
		c.show()
	}
}

func (c *syncCount) repoDone() {
	if c == nil {
		return
	}
	c.done.Add(1)
	c.show()
}

func (c *syncCount) shown() bool { return c != nil && c.bytes.Load() >= copyShown }

func (c *syncCount) show() {
	if c.shown() {
		c.prog.reportRepos(int(c.done.Load()), c.total, c.bytes.Load())
	}
}

// countingReader counts what's read through it.
type countingReader struct {
	r io.Reader
	c *syncCount
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.c.add(n)
	return n, err
}

// pushBranch sends a chat's branch to the control plane, in each repository where it moved
// since it was last sent.
func (a *Agent) pushBranch(ctx context.Context, s savedChat) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	mirror := a.paths("", s.ProjectID).Repos
	ref := "refs/heads/" + s.Branch
	for _, repo := range s.Repos {
		key := s.ThreadID + "/" + repo
		tip := core.ReadRefs(filepath.Join(mirror, repo+".git"))[ref]
		if last, ok := a.pushed.Load(key); tip == "" || (ok && last == tip) {
			continue // nothing (new) committed
		}
		out, err := os.MkdirTemp(a.spool(), "push-")
		if err != nil {
			return err
		}
		if err := core.ChatOwns(core.ProjectOwner(mirror), out); err != nil { // (git writes it as the chats' user)
			os.RemoveAll(out)
			return err
		}
		tip, err = a.exportBranch(ctx, s.ProjectID, repo, ref, out)
		if err == nil && tip != "" {
			err = a.upload(ctx, "/machine/v1/t/"+s.ThreadID+"/repos/"+repo+"/branch", tip, filepath.Join(out, "x.bundle"))
		}
		os.RemoveAll(out)
		if err != nil {
			return err
		}
		if tip != "" {
			a.pushed.Store(key, tip)
		}
	}
	return nil
}

// exportBranch bundles a chat's branch minus what the control plane has; "" when absent.
func (a *Agent) exportBranch(ctx context.Context, pid, repo, ref, out string) (string, error) {
	image, err := a.baseImage(ctx)
	if err != nil {
		return "", err
	}
	var not []string
	if v, ok := a.cpTips.Load(pid + "/" + repo); ok {
		for _, sha := range v.([]string) {
			not = append(not, "^"+sha)
		}
	}
	if err := os.WriteFile(filepath.Join(out, "not"), []byte(strings.Join(not, "\n")+"\n"), 0o644); err != nil {
		return "", err
	}
	l := a.lock("project:" + pid) // not while a sync rewrites the copy
	l.Lock()
	res, err := core.GitContainer(ctx, image, a.paths("", pid).Repos, false, out, "/out", core.MachineExportScript, repo, ref)
	l.Unlock()
	if err != nil {
		if strings.Contains(err.Error(), "NO_BRANCH") {
			return "", nil
		}
		return "", err
	}
	tip := strings.TrimSpace(res)
	if !core.ValidSHA(tip) {
		return "", fmt.Errorf("bad branch tip")
	}
	return tip, nil
}

func (a *Agent) upload(ctx context.Context, path, tip, file string) error {
	var body io.Reader = http.NoBody
	if f, err := core.OpenRegular(file); err == nil { // (written by the export's container: never a link followed)
		defer f.Close()
		body = f
	}
	req, err := http.NewRequestWithContext(ctx, "POST", a.Server+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	req.Header.Set("X-Sb-Tip", tip)
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// syncMemory makes this machine's copy of a project's memory match the control plane's
// (in place: it is bind-mounted into running chats).
func (a *Agent) syncMemory(ctx context.Context, pid string) error {
	if !validID(pid) {
		return fmt.Errorf("bad project id")
	}
	ctx, cancel := context.WithTimeout(ctx, callMax)
	defer cancel()
	var files map[string]string
	if _, _, err := a.get(ctx, "/machine/v1/p/"+pid+"/memory", &files); err != nil {
		return err
	}
	dir := a.paths("", pid).Memory
	if err := core.MkdirChatReads(dir); err != nil { // (chats read it: core/chatuser.go)
		return err
	}
	keep := map[string]bool{}
	for rel, content := range files {
		clean := filepath.Clean("/" + rel)[1:]
		if clean != rel || !strings.HasSuffix(rel, ".md") || strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") {
			continue
		}
		p := filepath.Join(dir, rel)
		if err := core.MkdirChatReads(filepath.Dir(p)); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err
		}
		keep[p] = true
	}
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !keep[p] {
			_ = os.Remove(p)
		}
		return nil
	})
}

// syncSkills makes this machine's copy of a project's skills match the control plane's (in
// place: it is bind-mounted into running chats at /sb/skills).
func (a *Agent) syncSkills(ctx context.Context, pid string) error {
	if !validID(pid) {
		return fmt.Errorf("bad project id")
	}
	ctx, cancel := context.WithTimeout(ctx, callMax)
	defer cancel()
	status, body, err := a.get(ctx, "/machine/v1/p/"+pid+"/skills", nil)
	if err != nil {
		return err
	}
	if status != 200 {
		return fmt.Errorf("HTTP %d", status)
	}
	return core.SyncDirFromTar(a.skillsDir(pid), bytes.NewReader(body))
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
