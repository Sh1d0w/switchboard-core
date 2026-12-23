package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// branchFiles (git.ts), run by Node as the runner is: the chat's own branch against its base,
// whatever is checked out; a file has the same id before and after it's committed; a repository
// git can't tell of is named, never read as unchanged.
func TestBranchFiles(t *testing.T) {
	r := newWorkspaceRig(t)
	r.sh(`git init -q -b main "$WORK/app" && cd "$WORK/app" && printf 'a\n' > main.go && printf 'b\n' > gone.go && git add -A && git commit -q -m one &&
		git update-ref refs/remotes/upstream/main HEAD && git checkout -q -b sb/t1`)
	gitTS, _ := filepath.Abs("git.ts")
	type result struct {
		Files  map[string]string `json:"files"`
		Unread []string          `json:"unread"`
	}
	list := func(base, uncommitted string) (out result) {
		t.Helper()
		c := exec.Command(r.node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
			`import { branchFiles } from "`+gitTS+`"; process.stdout.write(JSON.stringify(await branchFiles(`+uncommitted+`)))`)
		c.Env = append(os.Environ(), "SB_BRANCH=sb/t1", "SB_WORK_DIR="+r.work, `SB_REPOS=[{"name":"app","base":"`+base+`"}]`)
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("node: %v: %s", err, b)
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
		return out
	}
	const up = "upstream/main"
	in := func(script string) { t.Helper(); r.sh(`cd "$WORK/app" && ` + script) }
	if got := list(up, "true"); len(got.Files) != 0 || len(got.Unread) != 0 {
		t.Fatalf("nothing changed: %+v", got)
	}
	in(`printf 'c\n' > main.go && rm gone.go && printf 'n\n' > "é new.go" && ln -s main.go link`)
	if got := list(up, "false"); len(got.Files) != 0 {
		t.Errorf("uncommitted files listed: %+v", got)
	}
	before := list(up, "true")
	if len(before.Files) != 4 || before.Files["app/main.go"] == "" || before.Files["app/gone.go"] != "" || before.Files["app/é new.go"] == "" {
		t.Errorf("uncommitted: %+v", before)
	}
	in(`git add -A && git commit -q -m two`)
	after := list(up, "false")
	for f, id := range before.Files {
		if got, there := after.Files[f]; !there || got != id {
			t.Errorf("%s: %q before the commit, %q after", f, id, got)
		}
	}
	for _, at := range []string{"git checkout -q main", "git checkout -q --detach main"} {
		in(at)
		if got := list(up, "false"); len(got.Files) != 4 || len(got.Unread) != 0 {
			t.Errorf("%s: %+v", at, got)
		}
	}
	if got := list("sb/gone", "false"); len(got.Unread) != 1 {
		t.Errorf("a base that isn't there: %+v", got)
	}
	in("git branch -q -D sb/t1")
	if got := list(up, "false"); len(got.Unread) != 1 {
		t.Errorf("no branch of its own: %+v", got)
	}
	in("git checkout -q --orphan sb/t1 && git commit -q -m alone")
	if got := list(up, "false"); len(got.Unread) != 1 || got.Unread[0] != "app" {
		t.Errorf("no common history: %+v", got)
	}
}
