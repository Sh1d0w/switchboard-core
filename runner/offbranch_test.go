package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// offBranch (git.ts), run by Node as the runner is: the chat's own branch and a detached HEAD
// publish; another named branch is reported, ahead only with commits of this chat's own that
// its branch doesn't have (a branch checked out to read, others' commits, isn't).
func TestOffBranch(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	repo := t.TempDir()
	sh := func(script string) {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.Dir = repo
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t1@switchboard.local")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", script, err, out)
		}
	}
	sh("git init -q -b sb/t1 && git commit -q --allow-empty -m init")
	sh("git checkout -q -b review && GIT_COMMITTER_EMAIL=someone@else git commit -q --allow-empty -m theirs && git checkout -q sb/t1")
	gitTS, _ := filepath.Abs("git.ts")
	check := func() string {
		t.Helper()
		c := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
			`import { offBranch } from "`+gitTS+`"; process.stdout.write(JSON.stringify(await offBranch(process.argv[1])))`, repo)
		c.Env = append(os.Environ(), "SB_BRANCH=sb/t1", "SB_THREAD=t1")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("node: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for _, c := range []struct{ step, want string }{
		{"true", "null"}, // its own branch
		{"git checkout -q review", `{"branch":"review","ahead":false}`},                                                     // others' commits: read only
		{"git checkout -q -b side sb/t1", `{"branch":"side","ahead":false}`},                                                // nothing of its own yet
		{"git commit -q --allow-empty -m mine", `{"branch":"side","ahead":true}`},                                           // its own commit, not on sb/t1
		{"git checkout -q sb/t1 && git merge -q --ff-only side && git checkout -q side", `{"branch":"side","ahead":false}`}, // merged onto its branch
		{"git checkout -q --detach", "null"},
	} {
		sh(c.step)
		if got := check(); got != c.want {
			t.Errorf("after %q: %s, want %s", c.step, got, c.want)
		}
	}
}
