package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runWorkspaceScript runs the workspace check on this machine, over a temporary /work (and
// /tmp), and parses what it says. (The Docker tests run it in the base image; this one needs
// only sh and git, so it runs everywhere.)
func runWorkspaceScript(t *testing.T, work string, tips string) []RepoStatus {
	t.Helper()
	tmp := t.TempDir()
	// (/tmp first: the temporary /work is itself under /tmp;
	// and git's own "worktrees" directory isn't /work)
	script := strings.ReplaceAll(workspaceScript, "/tmp/", tmp+"/")
	script = strings.ReplaceAll(script, "/worktrees/", "\x00")
	script = strings.ReplaceAll(strings.ReplaceAll(script, "/work", work), "\x00", "/worktrees/")
	cmd := exec.Command("sh", "-c", script, "sh")
	cmd.Stdin = strings.NewReader("SB-x\n" + tips)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("workspace script: %v: %s", err, out)
	}
	if os.Getenv("SB_DEBUG_SCRIPT") != "" {
		t.Logf("%s", out)
	}
	repos, err := parseWorkspace(string(out), "SB-x")
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, out)
	}
	return repos
}

// What kept finished chats' workspaces for nothing: a log and a pid file at the top of /work,
// a worktree in the scratch directory with a changed file, and a third-party clone whose
// commits are its own remote's history. A file of the agent's at the top, a change in a real
// checkout and a commit only the clone has still count.
func TestWorkspaceCheckPassesOverThrowaways(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	work := t.TempDir()
	write := func(p, s string) {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(work, "app.log"), "listening\n")
	write(filepath.Join(work, "daemon.pid"), "123\n")
	write(filepath.Join(work, "notes.md"), "the agent's own notes\n")

	// the project's repository, with a worktree in the scratch directory
	app := filepath.Join(work, "app")
	mustGit(t, "", "init", "-q", app)
	write(filepath.Join(app, "a.md"), "a")
	mustGit(t, app, "add", "-A")
	tip := commit(t, app, "one")
	mustGit(t, app, "worktree", "add", "-q", "--detach", filepath.Join(work, ".scratch", "base"), "HEAD")
	write(filepath.Join(work, ".scratch", "base", "a.md"), "changed in a throwaway worktree")

	// a third-party clone: its history is on its remote; one commit of the agent's isn't
	upstream := filepath.Join(t.TempDir(), "forma.git")
	seed := filepath.Join(t.TempDir(), "seed")
	mustGit(t, "", "init", "-q", seed)
	for _, m := range []string{"one", "two", "three"} {
		commit(t, seed, m)
	}
	mustGit(t, "", "init", "-q", "--bare", "-b", "main", upstream)
	mustGit(t, seed, "push", "-q", upstream, "HEAD:refs/heads/main")
	forma := filepath.Join(work, "forma")
	mustGit(t, "", "clone", "-q", upstream, forma)

	byName := func(rs []RepoStatus) map[string]RepoStatus {
		m := map[string]RepoStatus{}
		for _, r := range rs {
			m[r.Repo] = r
		}
		return m
	}
	got := byName(runWorkspaceScript(t, work, "app "+tip+"\n"))
	if _, ok := got["app.log"]; ok {
		t.Error("a log file at the top of /work counts as work")
	}
	if _, ok := got["daemon.pid"]; ok {
		t.Error("a pid file counts as work")
	}
	if r, ok := got["notes.md"]; !ok || !r.NotRepo {
		t.Errorf("the agent's own file at the top of /work must still count: %+v", got)
	}
	if r := got["app"]; len(r.Files) != 0 || r.Commits != 0 {
		t.Errorf("a change in a scratch worktree counts as work: %+v", r)
	}
	if r := got["forma"]; r.Commits != 0 {
		t.Errorf("a clone's own history counts as unpublished: %d commits", r.Commits)
	}

	commit(t, forma, "the agent's")
	write(filepath.Join(app, "a.md"), "a real change")
	got = byName(runWorkspaceScript(t, work, "app "+tip+"\n"))
	if r := got["forma"]; r.Commits != 1 {
		t.Errorf("a commit only the clone has must count: %d", r.Commits)
	}
	if r := got["app"]; len(r.Files) != 1 || !strings.Contains(r.Files[0], "a.md") {
		t.Errorf("a change in the checkout must count: %+v", r.Files)
	}
}
