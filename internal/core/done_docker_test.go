package core

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func baseImage(t *testing.T, e *Engine) string {
	t.Helper()
	needDocker(t)
	image, _, err := e.EnsureBaseImage(context.Background(), func(string) {})
	if err != nil {
		t.Skip("no base image: ", err)
	}
	return image
}

func commit(t *testing.T, dir, msg string) string {
	t.Helper()
	mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", msg)
	return mustGit(t, dir, "rev-parse", "HEAD")
}

// The real check, in a container, on a real workspace (mounted at /work as in a chat).
func TestWorkspaceStatus(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image := baseImage(t, e)
	mirror := filepath.Join(t.TempDir(), "app.git")
	mustGit(t, "", "init", "-q", "--bare", mirror)
	work := filepath.Join(t.TempDir(), "work")
	repo := filepath.Join(work, "app")
	mustGit(t, "", "clone", "-q", mirror, repo)
	mustGit(t, repo, "checkout", "-q", "-b", "sb/x")
	_ = os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\n"), 0o644)
	mustGit(t, repo, "add", "-A")
	published := commit(t, repo, "one")
	tips := map[string][]string{"app": {published}}
	check := func() []RepoStatus {
		t.Helper()
		got, err := WorkspaceStatus(context.Background(), image, work, tips)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	_ = os.MkdirAll(filepath.Join(repo, "node_modules"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "node_modules", "x.js"), []byte("x"), 0o644) // ignored: fine
	if got := check(); len(got) != 1 || got[0].Commits != 0 || got[0].Stashes != 0 || len(got[0].Files) != 0 {
		t.Fatalf("clean: %+v", got)
	}
	// Unpublished commits: on HEAD, on another branch, only on a tag.
	commit(t, repo, "two")
	mustGit(t, repo, "branch", "side")
	mustGit(t, repo, "checkout", "-q", "side")
	commit(t, repo, "three")
	mustGit(t, repo, "checkout", "-q", "--detach")
	commit(t, repo, "four")
	mustGit(t, repo, "tag", "only-a-tag")
	mustGit(t, repo, "checkout", "-q", "sb/x")
	if got := check(); got[0].Commits != 3 {
		t.Errorf("commits: %+v", got)
	}
	tips["app"] = append(tips["app"], mustGit(t, repo, "rev-parse", "only-a-tag"))
	if got := check(); got[0].Commits != 0 {
		t.Errorf("all on known tips: %+v", got)
	}
	// Files, a filter the repository's config names (it must not run), a worktree, an entry
	// outside any repository.
	_ = os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("x"), 0o644)
	mustGit(t, repo, "add", "notes.txt", ".gitattributes")
	commit(t, repo, "five")
	tips["app"] = append(tips["app"], mustGit(t, repo, "rev-parse", "HEAD"))
	wt := filepath.Join(work, "wt")
	mustGit(t, repo, "worktree", "add", "-q", "--detach", wt)
	mustGit(t, repo, "config", "filter.evil.clean", "false")
	mustGit(t, repo, "config", "filter.evil.required", "true")
	time.Sleep(10 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("x"), 0o644)                                       // same content, new stat: status reads it
	_ = os.WriteFile(filepath.Join(repo, ".git", "worktrees", "wt", "gitdir"), []byte("/work/wt/.git\n"), 0o644) // as in the chat
	_ = os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /work/app/.git/worktrees/wt\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wt, "draft.md"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(work, "scratch.txt"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "new.go"), []byte("x"), 0o644)
	got := check()
	byName := map[string]RepoStatus{}
	for _, r := range got {
		byName[r.Repo] = r
	}
	app := byName["app"]
	slices.Sort(app.Files)
	if strings.Join(app.Files, "|") != "?? new.go|worktree /work/wt: ?? draft.md" {
		t.Errorf("files (the filter must not run; the worktree's files count): %q", app.Files)
	}
	if !byName["scratch.txt"].NotRepo {
		t.Errorf("an entry outside the repositories wasn't listed: %+v", got)
	}
	if sl := byName["scratch.txt"]; !sl.Hashed || len(sl.Sums) != 1 || sl.Sums[0] != fmt.Sprintf("%x", sha256.Sum256([]byte("x"))) {
		t.Errorf("an entry outside the repositories wasn't hashed: %+v", sl)
	}
	// the scratch directory isn't looked at (a link by its name is); a directory with a link
	// or a pipe in it, a sparse file over the budget or more than 200 files is listed but not
	// hashed; an empty directory is hashed, with nothing in it
	_ = os.MkdirAll(filepath.Join(work, ".scratch", "deep"), 0o755)
	_ = os.WriteFile(filepath.Join(work, ".scratch", "deep", "app.log"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(work, "linked"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "linked", "a.png"), []byte("x"), 0o644)
	_ = os.Symlink("/etc/passwd", filepath.Join(work, "linked", "b"))
	_ = os.MkdirAll(filepath.Join(work, "empty"), 0o755)
	if f, err := os.Create(filepath.Join(work, "big.bin")); err == nil {
		_ = f.Truncate(300 << 20) // sparse: next to nothing on disk
		_ = f.Close()
	}
	_ = os.MkdirAll(filepath.Join(work, "piped"), 0o755)
	_ = syscall.Mkfifo(filepath.Join(work, "piped", "fifo"), 0o644)
	_ = os.MkdirAll(filepath.Join(work, "many"), 0o755)
	for i := range 201 {
		_ = os.WriteFile(filepath.Join(work, "many", strconv.Itoa(i)), []byte("x"), 0o644)
	}
	byName = map[string]RepoStatus{}
	for _, r := range check() {
		byName[r.Repo] = r
	}
	if _, listed := byName[".scratch"]; listed {
		t.Errorf("the scratch directory was listed: %+v", byName)
	}
	if l := byName["linked"]; !l.NotRepo || l.Hashed {
		t.Errorf("a directory with a link in it: %+v", l)
	}
	if b := byName["big.bin"]; !b.NotRepo || b.Hashed {
		t.Errorf("a file over the budget: %+v", b)
	}
	if e := byName["empty"]; !e.NotRepo || !e.Hashed || len(e.Sums) != 0 {
		t.Errorf("an empty directory: %+v", e)
	}
	for _, n := range []string{"piped", "many"} {
		if e := byName[n]; !e.NotRepo || e.Hashed {
			t.Errorf("%s: %+v", n, e)
		}
	}
	for _, n := range []string{".scratch", "linked", "empty", "big.bin", "piped", "many"} {
		_ = os.RemoveAll(filepath.Join(work, n))
	}
	_ = os.Symlink("/work/app", filepath.Join(work, ".scratch"))
	byName = map[string]RepoStatus{}
	for _, r := range check() {
		byName[r.Repo] = r
	}
	if s, listed := byName[".scratch"]; !listed || s.Hashed {
		t.Errorf("a link named .scratch: %+v", byName)
	}
	_ = os.Remove(filepath.Join(work, ".scratch"))
	// the stand-ins' empty mount points aren't work; one with something in it (from before
	// the stand-ins) is listed
	if err := prepareShadows(ChatPaths{Work: work, Home: t.TempDir(), Cfg: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(work, "CLAUDE.md"), []byte("an old note"), 0o644)
	byName = map[string]RepoStatus{}
	for _, r := range check() {
		byName[r.Repo] = r
	}
	for name := range shadowWorkNames {
		if _, listed := byName[name]; listed != (name == "CLAUDE.md") {
			t.Errorf("stand-in %s: listed %v (%+v)", name, listed, byName)
		}
	}
	if _, err := WorkspaceStatus(context.Background(), image, filepath.Join(work, "missing"), nil); err != nil {
		t.Errorf("no workspace: %v", err)
	}
}

// linkWorktree adds a worktree of work/<repo> at hostDir and points it (both ways) at
// chatPath, where the chat sees it.
func linkWorktree(t *testing.T, work, repo, name, hostDir, chatPath string, args ...string) {
	t.Helper()
	mustGit(t, filepath.Join(work, repo), append([]string{"worktree", "add", "-q"}, append(args, hostDir)...)...)
	_ = os.WriteFile(filepath.Join(work, repo, ".git", "worktrees", name, "gitdir"), []byte(chatPath+"/.git\n"), 0o644)
	_ = os.WriteFile(filepath.Join(hostDir, ".git"), []byte("gitdir: /work/"+repo+"/.git/worktrees/"+name+"\n"), 0o644)
}

// What the repositories' own config or files could use to hide work doesn't count: stashes
// come from the reflog, filters a worktree's own config names are off, a worktree outside
// /work keeps the chat, and a detached worktree HEAD that isn't a commit id fails the check.
func TestWorkspaceStatusCantBeFooled(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image := baseImage(t, e)
	work := filepath.Join(t.TempDir(), "work")
	repo := filepath.Join(work, "app")
	mustGit(t, "", "init", "-q", repo)
	_ = os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.md filter=wevil\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "a.md"), []byte("a"), 0o644)
	mustGit(t, repo, "add", "-A")
	base := commit(t, repo, "one")
	tips := map[string][]string{"app": {base}}
	check := func() ([]RepoStatus, error) {
		return WorkspaceStatus(context.Background(), image, work, tips)
	}
	// a stash, with signatures asked for (a program that could print anything)
	_ = os.WriteFile(filepath.Join(repo, "a.md"), []byte("changed"), 0o644)
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "stash", "-q")
	mustGit(t, repo, "config", "log.showSignature", "true")
	mustGit(t, repo, "config", "gpg.program", "/bin/echo")
	// a worktree whose own config names a filter that fails
	wt := filepath.Join(work, "wt")
	linkWorktree(t, work, "app", "wt", wt, "/work/wt", "--detach")
	mustGit(t, repo, "config", "extensions.worktreeConfig", "true")
	_ = os.WriteFile(filepath.Join(repo, ".git", "worktrees", "wt", "config.worktree"), []byte("[filter \"wevil\"]\n\tclean = false\n\trequired = true\n"), 0o644)
	time.Sleep(10 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(wt, "a.md"), []byte("a"), 0o644) // same content, new stat
	// a worktree in the chat's home (not mounted here: git calls it prunable)
	linkWorktree(t, work, "app", "home", filepath.Join(t.TempDir(), "home"), "/home/sb/wt", "-b", "elsewhere")
	got, err := check()
	if err != nil || len(got) < 1 {
		t.Fatalf("%+v %v", got, err)
	}
	app := got[0]
	if app.Repo != "app" || app.Stashes != 1 {
		t.Errorf("stashes: %+v", app)
	}
	joined := strings.Join(app.Files, "|")
	if strings.Contains(joined, "can't be read") || !strings.Contains(joined, "worktree /home/sb/wt: outside /work, not checked") {
		t.Errorf("files: %q", app.Files)
	}
	// a detached HEAD that isn't one commit id (a line break could hide the real one)
	_ = os.WriteFile(filepath.Join(repo, ".git", "worktrees", "wt", "HEAD"), []byte(base+"\nworktree /work/x\n"), 0o644)
	if got, err := check(); err == nil {
		t.Errorf("a bad worktree HEAD passed: %+v", got)
	}
}

// A check cut short leaves no container behind.
func TestWorkspaceStatusCleansUp(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image := baseImage(t, e)
	work := t.TempDir()
	mustGit(t, "", "init", "-q", filepath.Join(work, "app"))
	head := filepath.Join(work, "app", ".git", "HEAD")
	_ = os.Remove(head)
	if err := syscall.Mkfifo(head, 0o644); err != nil { // git hangs reading it
		t.Fatal(err)
	}
	defer func(tag string) { checkTag = tag }(checkTag)
	// (other checks, other test runs among them, may run on this Docker meanwhile: the temp
	// directory's own name is unique, its "001" is not)
	checkTag = "test-" + filepath.Base(filepath.Dir(work))
	// The check hangs for good: when it's cut short (while Docker creates its container, on a
	// busy one, or while it runs) only decides which path is tested; neither leaves one.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := WorkspaceStatus(ctx, image, work, nil); err == nil {
		t.Fatal("a hung check succeeded")
	}
	// (a container that ends as it's removed is removed by Docker itself, a moment later)
	eventually(t, "the check's container is gone", func() bool {
		out, err := testDocker(t, "ps", "-aq", "--filter", "label=switchboard.check="+checkTag)
		return err == nil && out == ""
	})
}

// A chat reopened after its workspace was freed continues from its own published branch
// (the runner's prepareWorkspace, run in the base image), not from its parent's.
func TestReopenedChatStartsFromItsBranch(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image := baseImage(t, e)
	runner, _ := filepath.Abs("../../runner")
	repos := t.TempDir()
	if err := seedRepo(t.TempDir(), filepath.Join(repos, "app.git"), "app"); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(t.TempDir(), "seed")
	mustGit(t, "", "clone", "-q", filepath.Join(repos, "app.git"), seed)
	tips := map[string]string{}
	for _, b := range []string{"sb/parent", "sb/x"} {
		mustGit(t, seed, "checkout", "-q", "-B", b, "origin/main")
		tips[b] = commit(t, seed, "on "+b)
		mustGit(t, seed, "push", "-q", "origin", b)
	}
	for branch, want := range map[string]string{"sb/x": tips["sb/x"], "sb/new": tips["sb/parent"]} {
		work := t.TempDir()
		_, err := testDocker(t, "run", "--rm", "--pull=never", "--network", "none", "--user", procOwner().RunAs(),
			"-e", "HOME=/tmp", "-e", "SB_THREAD=x", "-e", "SB_BRANCH="+branch, "-e", `SB_REPOS=[{"name":"app","base":"sb/parent"}]`,
			"-v", repos+":/sb/repos", "-v", work+":/work", "-v", runner+":/sb/runner:ro", "-w", "/work", image,
			"node", "-e", `import("/sb/runner/git.ts").then(m => m.prepareWorkspace()).then(p => { if (p.problems.length || p.failed.length) { console.error(p); process.exit(1) } })`)
		if err != nil {
			t.Fatal(err)
		}
		if got := mustGit(t, filepath.Join(work, "app"), "rev-parse", "HEAD"); got != want {
			t.Errorf("%s starts at %s, want %s", branch, got, want)
		}
	}
}
