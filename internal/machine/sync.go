package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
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
func (a *Agent) syncProject(ctx context.Context, pid string, repos []string) error {
	l := a.lock("project:" + pid)
	l.Lock()
	defer l.Unlock()
	mirror := a.paths("", pid).Repos
	if err := os.MkdirAll(mirror, 0o700); err != nil {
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
			what := repo
			err := a.syncRepo(ctx, pid, repo, mirror, skip)
			if err == nil {
				what, err = repo+" upstream", a.syncUpstream(ctx, pid, repo)
			}
			if err == nil {
				return
			}
			errs[i] = fmt.Errorf("%s: %w", what, err)
			var ue *url.Error
			if errors.As(err, &ue) && ctx.Err() == nil && parent.Err() == nil {
				stop(errs[i])
			}
		}()
	}
	wg.Wait()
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

func (a *Agent) syncRepo(ctx context.Context, pid, repo, mirror string, skip []string) error {
	in, err := os.MkdirTemp(a.spool(), "sync-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(in)
	local := core.ReadRefs(filepath.Join(mirror, repo+".git"))
	refs, def, err := a.fetchBundle(ctx, "/machine/v1/p/"+pid+"/repos/"+repo+"/bundle", local, filepath.Join(in, "x.bundle"))
	if err != nil {
		return err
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
		return nil
	}
	bl := a.lock("base-image") // (repositories syncing together: one pull or build of it)
	bl.Lock()
	image, err := a.baseImage(ctx)
	bl.Unlock()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(in, "refs"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(in, "skip"), []byte(strings.Join(skip, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(in, "head"), []byte(head), 0o600); err != nil {
		return err
	}
	_, err = core.GitContainer(ctx, image, a.uid, a.gid, mirror, true, in, "/in:ro", core.MachineImportScript, repo)
	return err
}

// syncUpstream refreshes the host-only upstream copy.
func (a *Agent) syncUpstream(ctx context.Context, pid, repo string) error {
	dir := filepath.Join(a.paths("", pid).Upstream, repo+".git")
	tmp, err := os.MkdirTemp(a.spool(), "up-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "x.bundle")
	refs, def, err := a.fetchBundle(ctx, "/machine/v1/p/"+pid+"/repos/"+repo+"/upstream", core.ReadRefs(dir), file)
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

// fetchBundle asks the control plane for what this copy (haves: its refs) lacks: the
// branch tips (only well-formed ones are kept), the default branch, and a bundle in file.
func (a *Agent) fetchBundle(ctx context.Context, path string, haves map[string]string, file string) (map[string]string, string, error) {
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
	req.Header.Set("Authorization", "Bearer "+a.Token)
	resp, err := a.client.Do(req)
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
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", err
	}
	_, err = io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return refs, resp.Header.Get("X-Sb-Default"), err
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
	if err := os.WriteFile(filepath.Join(out, "not"), []byte(strings.Join(not, "\n")+"\n"), 0o600); err != nil {
		return "", err
	}
	l := a.lock("project:" + pid) // not while a sync rewrites the copy
	l.Lock()
	res, err := core.GitContainer(ctx, image, a.uid, a.gid, a.paths("", pid).Repos, false, out, "/out", core.MachineExportScript, repo, ref)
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
	if f, err := os.Open(file); err == nil {
		defer f.Close()
		body = f
	}
	req, err := http.NewRequestWithContext(ctx, "POST", a.Server+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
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
	var files map[string]string
	if _, _, err := a.get(ctx, "/machine/v1/p/"+pid+"/memory", &files); err != nil {
		return err
	}
	dir := a.paths("", pid).Memory
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	keep := map[string]bool{}
	for rel, content := range files {
		clean := filepath.Clean("/" + rel)[1:]
		if clean != rel || !strings.HasSuffix(rel, ".md") || strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") {
			continue
		}
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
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
