package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type workspaceResult struct {
	Problems []string `json:"problems"`
	Failed   []struct {
		Name     string `json:"name"`
		Source   string `json:"source"`
		Message  string `json:"message"`
		Code     *int   `json:"code"`
		Signal   string `json:"signal"`
		TimedOut bool   `json:"timed_out"`
		Stderr   string `json:"stderr"`
	} `json:"failed"`
	OK int `json:"ok"`
}

type workspaceRig struct {
	t                    *testing.T
	node                 string
	work, mirrors, extra string
}

func newWorkspaceRig(t *testing.T) *workspaceRig {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	r := &workspaceRig{t: t, node: node, work: t.TempDir(), mirrors: t.TempDir(), extra: t.TempDir()}
	return r
}

func (r *workspaceRig) sh(script string) string {
	r.t.Helper()
	c := exec.Command("sh", "-ec", script)
	c.Dir = r.mirrors
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=0",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x", "WORK="+r.work)
	out, err := c.CombinedOutput()
	if err != nil {
		r.t.Fatalf("%s: %v: %s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// mirror makes a mirror with one commit on develop.
func (r *workspaceRig) mirror(name string) {
	r.t.Helper()
	r.sh("git init -q -b develop s-" + name + " && cd s-" + name + " && echo hi > a.txt && git add -A && git commit -q -m one && cd .. && git clone -q --bare s-" + name + " " + name + ".git && rm -rf s-" + name)
}

// wrapGit puts a script named git first on PATH; $REAL is the real one.
func (r *workspaceRig) wrapGit(script string) string {
	r.t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.extra, "git"), []byte("#!/bin/sh\nREAL="+real+"\n"+script+"\nexec $REAL \"$@\"\n"), 0o755); err != nil {
		r.t.Fatal(err)
	}
	return "PATH=" + r.extra + ":" + os.Getenv("PATH")
}

func (r *workspaceRig) prepare(repos string, env ...string) workspaceResult {
	r.t.Helper()
	gitTS, _ := filepath.Abs("git.ts")
	c := exec.Command(r.node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
		`import { prepareWorkspace } from "`+gitTS+`"; process.stdout.write(JSON.stringify(await prepareWorkspace()))`)
	c.Env = append(append(os.Environ(), "SB_BRANCH=sb/t1", "SB_THREAD=t1", "SB_WORK_DIR="+r.work, "SB_REPOS_DIR="+r.mirrors, "SB_UPSTREAM_DIR="+r.mirrors+"/up",
		"SB_HOOKS_DIR="+filepath.Join(r.extra, "hooks"), "SB_REPOS="+repos, "SB_CHECKOUT_RETRY_MS=1"), env...)
	c.Stderr = os.Stderr
	out, err := c.Output()
	if err != nil {
		r.t.Fatalf("node: %v", err)
	}
	var res workspaceResult
	if err := json.Unmarshal(out, &res); err != nil {
		r.t.Fatalf("%v: %s", err, out)
	}
	return res
}

func (r *workspaceRig) nothingLeft(name string) {
	r.t.Helper()
	for _, p := range []string{name, ".scratch/.sb-cloning"} {
		if _, err := os.Lstat(filepath.Join(r.work, p)); err == nil {
			r.t.Errorf("%s was left in the workspace", p)
		}
	}
}

// A repository that can't be cloned is reported with git's exit code and words and its
// mirror; the others are checked out, and counted.
func TestWorkspaceReportsAMissingMirror(t *testing.T) {
	r := newWorkspaceRig(t)
	r.mirror("good")
	res := r.prepare(`[{"name":"gone"},{"name":"good"}]`)
	if res.OK != 1 || len(res.Failed) != 1 {
		t.Fatalf("%+v", res)
	}
	f := res.Failed[0]
	if f.Name != "gone" || f.Source != r.mirrors+"/gone.git" || f.Code == nil || *f.Code != 128 || f.TimedOut || !strings.Contains(f.Stderr, "does not exist") {
		t.Errorf("%+v", f)
	}
	r.nothingLeft("gone")
	if got := r.sh("git -C $WORK/good symbolic-ref --short HEAD"); got != "sb/t1" {
		t.Errorf("good is on %s", got)
	}
}

// The 2026-12-22 failure: git killed by the time limit prints nothing, so the failure says
// what happened; it isn't tried again (a slow disk gets no faster for it).
func TestWorkspaceSaysACloneRanOutOfTime(t *testing.T) {
	r := newWorkspaceRig(t)
	r.mirror("big")
	path := r.wrapGit(`case "$1" in clone) echo x >> ` + r.extra + `/clones; exec sleep 30 ;; esac`)
	res := r.prepare(`[{"name":"big"}]`, path, "SB_CHECKOUT_MS=400")
	if res.OK != 0 || len(res.Failed) != 1 {
		t.Fatalf("%+v", res)
	}
	if f := res.Failed[0]; !f.TimedOut || f.Code != nil || f.Signal != "SIGTERM" || !strings.Contains(f.Message, "time limit") {
		t.Errorf("%+v", f)
	}
	if n := r.sh("wc -l < " + r.extra + "/clones"); n != "1" {
		t.Errorf("cloned %s times", n)
	}
	r.nothingLeft("big")
}

func TestWorkspaceTriesAFailedCloneOnceMore(t *testing.T) {
	r := newWorkspaceRig(t)
	r.mirror("app")
	path := r.wrapGit(`if [ "$1" = clone ] && [ ! -e ` + r.extra + `/once ]; then touch ` + r.extra + `/once; echo "fatal: failed to copy file" >&2; exit 128; fi`)
	if res := r.prepare(`[{"name":"app"}]`, path); res.OK != 1 || len(res.Failed)+len(res.Problems) != 0 {
		t.Fatalf("%+v", res)
	}
	r.sh("test -f $WORK/app/a.txt")
	r.nothingLeft("nothing")
}

// A repository with no commits yet starts empty on the chat's branch; one whose HEAD names a
// branch it doesn't have, while it has others, is damaged.
func TestWorkspaceEmptyAndHeadless(t *testing.T) {
	r := newWorkspaceRig(t)
	r.sh("git init -q --bare empty.git")
	r.mirror("headless")
	r.sh("git -C headless.git symbolic-ref HEAD refs/heads/none")
	res := r.prepare(`[{"name":"empty"},{"name":"headless"}]`)
	if res.OK != 1 || len(res.Failed) != 1 || res.Failed[0].Name != "headless" || !strings.Contains(res.Failed[0].Message, "HEAD names a branch") {
		t.Fatalf("%+v", res)
	}
	if got := r.sh("git -C $WORK/empty symbolic-ref HEAD"); got != "refs/heads/sb/t1" {
		t.Errorf("empty's HEAD: %s", got)
	}
}

// Files left where a checkout was (its .git gone) are kept beside a new checkout.
func TestWorkspaceKeepsFilesThatLostTheirCheckout(t *testing.T) {
	r := newWorkspaceRig(t)
	r.mirror("app")
	r.sh("mkdir $WORK/app && echo mine > $WORK/app/note.txt")
	res := r.prepare(`[{"name":"app"}]`)
	if res.OK != 1 || len(res.Problems) != 1 {
		t.Fatalf("%+v", res)
	}
	if got := r.sh("cat $WORK/app/a.txt $WORK/app.not-a-checkout-*/note.txt"); got != "hi\nmine" {
		t.Errorf("%q", got)
	}
	if res := r.prepare(`[{"name":"app"}]`); res.OK != 1 || len(res.Problems) != 0 { // (a checkout there is left as it is)
		t.Fatalf("again: %+v", res)
	}
}
