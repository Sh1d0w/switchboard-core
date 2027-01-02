package runner

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		c.Env = append(os.Environ(), "SB_GUEST=", "SB_BRANCH=sb/t1", "SB_WORK_DIR="+r.work, `SB_REPOS=[{"name":"app","base":"`+base+`"}]`)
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
	in(`git checkout -q sb/t1 && printf 'a\n' > main.go && rm "é new.go"`)
	if got := list(up, "true"); len(got.Files) != 2 { // (gone.go and link)
		t.Errorf("a file put back and a new one deleted: %+v", got)
	}
	in(`git checkout -q . && git checkout -q --detach && printf 'x\n' > past.go && git add -A && git commit -q -m past`)
	if got := list(up, "false"); len(got.Files) != 5 || len(got.Unread) != 0 {
		t.Errorf("a commit on a detached HEAD, which is what gets published: %+v", got)
	}
	in(`git checkout -q --detach main && printf 'x\n' > aside.go && git add -A && git commit -q -m aside`)
	if got := list(up, "false"); len(got.Unread) != 1 {
		t.Errorf("a detached HEAD that went another way: %+v", got)
	}
	in("git checkout -q --detach main && git branch -q -D sb/t1")
	if got := list(up, "false"); len(got.Unread) != 1 {
		t.Errorf("no branch of its own: %+v", got)
	}
	in("git checkout -q --orphan sb/t1 && git commit -q -m alone")
	if got := list(up, "false"); len(got.Unread) != 1 || got.Unread[0] != "app" {
		t.Errorf("no common history: %+v", got)
	}
}

// At a turn's end the runner tells the server what the branch's commits hold, and whether
// something isn't committed.
func TestTellBranch(t *testing.T) {
	r := newWorkspaceRig(t)
	r.sh(`git init -q -b main "$WORK/app" && cd "$WORK/app" && printf 'a\n' > main.go && git add -A && git commit -q -m one &&
		git update-ref refs/remotes/upstream/main HEAD && git checkout -q -b sb/t1 && printf 'b\n' > main.go && git commit -q -a -m two`)
	dir, err := os.MkdirTemp("", "sbb") // (short: a socket's path is limited)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "ctl.sock"))
	if err != nil {
		t.Fatal(err)
	}
	type list struct {
		Files  map[string]string `json:"branch_files"`
		Unread []string          `json:"branch_unread"`
	}
	type body struct {
		list
		Left *bool `json:"branch_left"`
	}
	got := make(chan body, 1)
	calls := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b body
		if r.Method != "POST" || r.URL.Path != "/branch" || json.NewDecoder(r.Body).Decode(&b) != nil {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if calls++; calls == 1 { // (the server away a moment: told again)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		got <- b
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	gitTS, _ := filepath.Abs("git.ts")
	tell := func() body {
		t.Helper()
		c := exec.Command(r.node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", `import { tellBranch } from "`+gitTS+`"; await tellBranch()`)
		c.Env = append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+dir, "SB_BRANCH=sb/t1", "SB_PUBLISHED_RETRY_MS=1", "SB_WORK_DIR="+r.work, `SB_REPOS=[{"name":"app","base":"upstream/main"}]`)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("node: %v: %s", err, out)
		}
		select {
		case b := <-got:
			return b
		default:
			t.Fatal("it told nothing")
			return body{}
		}
	}
	if b := tell(); b.Left == nil || *b.Left || b.Files["app/main.go"] == "" || b.Unread == nil || len(b.Unread) != 0 {
		t.Errorf("all committed: %+v", b)
	}
	r.sh(`printf 'n\n' > "$WORK/app/try.go"`)
	if b := tell(); b.Left == nil || !*b.Left || len(b.Files) != 1 || b.Files["app/main.go"] == "" {
		t.Errorf("a file not committed: %+v", b)
	}
	// (a report's list: all of it, and beside it what is committed, with the same ids)
	c := exec.Command(r.node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
		`import { branchList } from "`+gitTS+`"; const b = await branchList(true); const c = Object.entries(b.branch_committed); `+
			`process.stdout.write([Object.keys(b.branch_files).length, c.length, b.branch_left, c.every(([f, id]) => b.branch_files[f] === id)].join())`)
	c.Env = append(os.Environ(), "SB_GUEST=", "SB_BRANCH=sb/t1", "SB_WORK_DIR="+r.work, `SB_REPOS=[{"name":"app","base":"upstream/main"}]`)
	if out, err := c.CombinedOutput(); err != nil || string(out) != "2,1,false,true" {
		t.Errorf("a report's list: %v: %s", err, out)
	}
	_ = srv.Close()
	c = exec.Command(r.node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", `import { tellBranch } from "`+gitTS+`"; await tellBranch()`)
	c.Env = append(os.Environ(), "SB_GUEST=", "SB_SOCK_DIR="+dir, "SB_BRANCH=sb/t1", "SB_PUBLISHED_RETRY_MS=1", "SB_WORK_DIR="+r.work, `SB_REPOS=[]`)
	if out, err := c.CombinedOutput(); err != nil {
		t.Errorf("no server to tell: %v: %s", err, out)
	}
}

// Merging the base in leaves the branch's files their ids, unless it changed the same lines'
// surroundings; a change of the chat's own, however small, doesn't.
func TestBranchFilesAcrossBaseMerge(t *testing.T) {
	r := newWorkspaceRig(t)
	r.sh(`git init -q -b main "$WORK/app" && cd "$WORK/app" && seq 1 40 > main.go && printf '\0a' > bin && git add -A && git commit -q -m one &&
		git update-ref refs/remotes/upstream/main HEAD && git checkout -q -b sb/t1 && sed -i 's/^30$/thirty/' main.go && printf '\0b' > bin && git commit -q -a -m two`)
	gitTS, _ := filepath.Abs("git.ts")
	list := func(uncommitted string) string {
		t.Helper()
		c := exec.Command(r.node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
			`import { branchFiles } from "`+gitTS+`"; const b = await branchFiles(`+uncommitted+`); process.stdout.write(JSON.stringify([Object.entries(b.files).sort(), b.unread]))`)
		c.Env = append(os.Environ(), "SB_GUEST=", "SB_BRANCH=sb/t1", "SB_WORK_DIR="+r.work, `SB_REPOS=[{"name":"app","base":"upstream/main"}]`)
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("node: %v: %s", err, b)
		}
		return string(b)
	}
	before := list("false")
	if !strings.Contains(before, "app/main.go") || !strings.Contains(before, "app/bin") || !strings.HasSuffix(before, ",[]]") {
		t.Fatal(before)
	}
	r.sh(`cd "$WORK/app" && git checkout -q main && sed -i '1i zero' main.go && printf 'n\n' > base.go && git add -A && git commit -q -m base && git update-ref refs/remotes/upstream/main HEAD &&
		git checkout -q sb/t1 && git merge -q --no-edit main`)
	if got := list("false"); got != before {
		t.Errorf("the base merged in: %s, before %s", got, before)
	}
	last := before
	for _, change := range []string{`sed -i 's/^thirty$/thirty /' main.go`, `printf '\0c' > bin`, `chmod +x main.go`, `printf 'n\n' > new.go && git add -N new.go`, `chmod +x new.go`, `printf 'end\n' >> main.go`, `sed -i 's/^end$/end  /' main.go`, `printf '\351\n' >> main.go`, `sed -i 's/\xe9/\xe8/' main.go`} {
		r.sh(`cd "$WORK/app" && ` + change)
		dirty := list("true")
		if dirty == last {
			t.Errorf("%s: not seen", change)
		}
		r.sh(`cd "$WORK/app" && git commit -q -a -m change`)
		if last = list("false"); last != dirty {
			t.Errorf("%s: %s before the commit, %s after", change, dirty, last)
		}
	}
}
