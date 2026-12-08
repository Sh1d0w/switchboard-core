package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// WorkTree (tree.ts), run by Node as the runner is, on a real repository: what changes the
// fingerprint (an edit, a new file, a file put back) and what doesn't (a commit, ignored and
// scratch files, a file written outside the repository), with the paths that changed.
func TestWorkTree(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "app")
	sh := func(script string) {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.Dir = repo
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", script, err, out)
		}
	}
	_ = os.MkdirAll(repo, 0o755)
	sh("git init -q && printf 'x.go\\n' > /dev/null && printf 'build/\\n' > .gitignore && printf 'package x\\n' > x.go && mkdir docs && printf '# a\\n' > docs/a.md && git add -A && git commit -qm init")

	// each step: a shell command, then a fingerprint (the script reads the steps from stdin)
	steps := []string{
		"true",                              // 0 baseline
		"true",                              // 1 nothing changed
		"printf 'package x // b\\n' > x.go", // 2 an edit
		"mkdir -p build && echo bin > build/out && echo s > ../scratch.txt", // 3 ignored, and outside: no change
		"git add -A && git commit -qm edit",                                 // 4 a commit: no change
		"echo new > y.go",                                                   // 5 a new file
		"rm y.go && printf 'package x\\n' > x.go",                           // 6 both put back as they were (tree of step 1)
		"echo doc >> docs/a.md",                                             // 7 only docs
	}
	script := `
import { WorkTree } from "./tree.ts";
import { execSync } from "node:child_process";
const [repo, tmp, steps] = [process.argv[1], process.argv[2], JSON.parse(process.argv[3])];
const wt = new WorkTree(() => [{ name: "app", dir: repo }], tmp);
const out = [];
for (const s of steps) {
  execSync(s, { cwd: repo, env: { ...process.env, GIT_AUTHOR_NAME: "t", GIT_AUTHOR_EMAIL: "t@t", GIT_COMMITTER_NAME: "t", GIT_COMMITTER_EMAIL: "t@t" } });
  const t0 = performance.now();
  const r = await wt.fingerprint();
  r.ms = Math.round(performance.now() - t0);
  out.push(r);
}
console.log(JSON.stringify(out));
`
	stepsJSON, _ := json.Marshal(steps)
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, repo, filepath.Join(dir, "tmp"), string(stepsJSON))
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []struct {
		Tree    string   `json:"tree"`
		Changed []string `json:"tree_changed"`
		Skipped string   `json:"tree_skipped"`
		MS      int      `json:"ms"`
	}
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(steps) {
		t.Fatalf("%v: %s", err, out)
	}
	for i, g := range got {
		if g.Tree == "" || g.Skipped != "" {
			t.Fatalf("step %d: no fingerprint: %+v", i, g)
		}
		t.Logf("step %d %-60q %s %v %d ms", i, steps[i], g.Tree, g.Changed, g.MS)
	}
	same := func(a, b int) bool { return got[a].Tree == got[b].Tree }
	if !same(0, 1) || same(1, 2) || !same(2, 3) || !same(3, 4) || same(4, 5) || !same(6, 1) || same(6, 7) {
		t.Errorf("fingerprints: %+v", got)
	}
	if strings.Join(got[2].Changed, ",") != "app/x.go" || strings.Join(got[5].Changed, ",") != "app/y.go" ||
		strings.Join(got[6].Changed, ",") != "app/x.go,app/y.go" || strings.Join(got[7].Changed, ",") != "app/docs/a.md" || got[1].Changed != nil {
		t.Errorf("changed paths: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "index.lock")); err == nil {
		t.Error("the repository's index is locked")
	}
	// (nothing staged in the repository's own index: x.go differs from the commit of step 4)
	if b, _ := exec.Command("git", "-C", repo, "status", "--porcelain").Output(); string(b) != " M docs/a.md\n M x.go\n" {
		t.Errorf("the repository's own index changed: %q", b)
	}
}

// TestWorkTreeBench measures the fingerprint on a real repository (SB_TREE_BENCH: a clone to
// change; it is left changed): cold, warm, after an edit, with new files.
func TestWorkTreeBench(t *testing.T) {
	repo := os.Getenv("SB_TREE_BENCH")
	node, err := exec.LookPath("node")
	if repo == "" || err != nil {
		t.Skip("SB_TREE_BENCH (a clone of a repository) not set, or no node")
	}
	script := `
import { WorkTree } from "./tree.ts";
import fs from "node:fs";
const [repo, tmp] = [process.argv[1], process.argv[2]];
const wt = new WorkTree(() => [{ name: "r", dir: repo }], tmp);
const time = async (what, f) => { f?.(); const t0 = performance.now(); const r = await wt.fingerprint(); console.log(what.padEnd(36), (performance.now() - t0).toFixed(1).padStart(7), "ms", r.tree_skipped ?? "", (r.tree_changed ?? []).length, "paths"); };
await time("first (copies the index)");
for (let i = 0; i < 3; i++) await time("nothing changed");
const files = fs.readdirSync(repo).filter((f) => f.endsWith(".md") || f.endsWith(".go"));
await time("one file edited", () => fs.appendFileSync(repo + "/" + (files[0] ?? "README.md"), "\nx\n"));
await time("nothing changed");
await time("20 new untracked files", () => { for (let i = 0; i < 20; i++) fs.writeFileSync(repo + "/new" + i + ".txt", "n" + i); });
await time("nothing changed");
await time("a 5 MB new file", () => fs.writeFileSync(repo + "/big.bin", Buffer.alloc(5 << 20, 7)));
await time("nothing changed");
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, repo, t.TempDir())
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Logf("\n%s", out)
}

// Past its time cap a fingerprint is skipped, with the reason; after two in a row the runner
// stops trying for the session, and says so on every call.
func TestWorkTreeCap(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	repo := t.TempDir()
	setup := exec.Command("sh", "-c", "git init -q && for i in $(seq 1 300); do echo $i > f$i.go; done")
	setup.Dir = repo
	if out, err := setup.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	script := `
import { WorkTree, mayTouchFiles } from "./tree.ts";
const wt = new WorkTree(() => [{ name: "app", dir: process.argv[1] }], process.argv[2], 1);
const out = [];
for (let i = 0; i < 3; i++) out.push((await wt.fingerprint()).tree_skipped ?? "");
out.push(mayTouchFiles("execute", "go test"), mayTouchFiles("other", "x"), mayTouchFiles("read", "x.go"), mayTouchFiles("other", "switchboard_report"));
console.log(JSON.stringify(out));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, repo, t.TempDir())
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []any
	if err := json.Unmarshal(out, &got); err != nil || len(got) != 7 {
		t.Fatalf("%v: %s", err, out)
	}
	if got[0] != "the work tree's fingerprint took over 1 ms" || got[1] != got[0] || !strings.HasSuffix(got[2].(string), "2 times; off for this session") {
		t.Errorf("skipped: %q", got[:3])
	}
	if got[3] != true || got[4] != true || got[5] != false || got[6] != false {
		t.Errorf("mayTouchFiles: %v", got[3:])
	}
}

// runTree runs a script on WorkTree (tree.ts) with Node, as the runner does: steps are shell
// commands run in dir, each followed by a fingerprint; it returns each one's result.
type treeResult struct {
	Tree    string   `json:"tree"`
	Head    string   `json:"head"`
	Changed []string `json:"tree_changed"`
	More    int      `json:"tree_more"`
	Skipped string   `json:"tree_skipped"`
}

func runTree(t *testing.T, repos map[string]string, tmp string, pruneMB float64, steps []string, dir string) []treeResult {
	t.Helper()
	return runTreeKeep(t, repos, tmp, pruneMB, 0, steps, dir)
}

// runTreeKeep is runTree with a prune that keeps the objects of at most keep tree entries
// (0: the runner's own limit), past which it starts afresh.
func runTreeKeep(t *testing.T, repos map[string]string, tmp string, pruneMB float64, keep int, steps []string, dir string) []treeResult {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { WorkTree } from "./tree.ts";
import { execSync } from "node:child_process";
const [repos, tmp, pruneMB, steps, dir, keep] = [JSON.parse(process.argv[1]), process.argv[2], Number(process.argv[3]), JSON.parse(process.argv[4]), process.argv[5], Number(process.argv[6])];
const wt = new WorkTree(() => Object.entries(repos).map(([name, dir]) => ({ name, dir })), tmp, 5000, pruneMB);
if (keep > 0) wt.pruneKeep = keep;
const out = [];
for (const s of steps) {
  execSync(s, { cwd: dir, shell: "/bin/sh", env: { ...process.env, GIT_AUTHOR_NAME: "t", GIT_AUTHOR_EMAIL: "t@t", GIT_COMMITTER_NAME: "t", GIT_COMMITTER_EMAIL: "t@t" } });
  out.push(await wt.fingerprint());
}
await wt.fingerprint(); // (the last prune is done)
console.log(JSON.stringify(out));
`
	rj, _ := json.Marshal(repos)
	sj, _ := json.Marshal(steps)
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, string(rj), tmp, fmt.Sprint(pruneMB), string(sj), dir, fmt.Sprint(keep))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []treeResult
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(steps) {
		t.Fatalf("%v: %s", err, out)
	}
	for i, g := range got {
		t.Logf("step %d %-50.50q %+v", i, steps[i], g)
	}
	return got
}

func shIn(t *testing.T, dir, script string) string {
	t.Helper()
	c := exec.Command("sh", "-c", script)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The fingerprint writes nothing into the repository's own objects (they go to the runner's
// private directory, which is pruned past its limit), diff-tree still names what changed,
// and the repository stays sound (git fsck). A linked worktree (.git a file) works the same.
func TestWorkTreeOwnObjects(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "app")
	_ = os.MkdirAll(repo, 0o755)
	shIn(t, repo, "git init -q && printf 'package x\\n' > x.go && git add -A && git commit -qm init && git worktree add -q ../wt -b side")
	objects := func() string { return shIn(t, repo, "find .git/objects -type f | wc -l") }
	before := objects()
	tmp := filepath.Join(dir, "tmp")
	// a 3 MB file rewritten three times, then 300 new files: well past a 4 MB limit
	steps := []string{
		"true",
		"head -c 3000000 /dev/urandom > app/big.bin",
		"head -c 3000000 /dev/urandom > app/big.bin",
		"head -c 3000000 /dev/urandom > app/big.bin",
		"mkdir app/many && for i in $(seq 1 300); do echo $i > app/many/f$i.go; done",
		"echo y >> app/x.go && echo w > wt/w.go",
		"true",
	}
	got := runTree(t, map[string]string{"app": repo, "wt": filepath.Join(dir, "wt")}, tmp, 4, steps, dir)
	if after := objects(); after != before {
		t.Errorf("the repository's objects went from %s to %s files", before, after)
	}
	for i, g := range got {
		if g.Tree == "" || g.Skipped != "" || g.Head == "" {
			t.Fatalf("step %d: %+v", i, g)
		}
	}
	if strings.Join(got[3].Changed, ",") != "app/big.bin" || strings.Join(got[5].Changed, ",") != "app/x.go,wt/w.go" || got[6].Tree != got[5].Tree {
		t.Errorf("changed paths after the prunes: %+v", got)
	}
	// 300 paths: grouped by directory
	if strings.Join(got[4].Changed, ",") != "app/many/" || got[4].More != 0 {
		t.Errorf("300 new files: %v (+%d)", got[4].Changed, got[4].More)
	}
	var size int64
	_ = filepath.Walk(tmp, func(_ string, fi os.FileInfo, _ error) error {
		if fi != nil && !fi.IsDir() {
			size += fi.Size()
		}
		return nil
	})
	if size > 9<<20 { // (the latest tree's 3 MB file and the index, not four of them)
		t.Errorf("the private objects weren't pruned: %d bytes", size)
	}
	if out := shIn(t, repo, "git status --porcelain"); out != "M x.go\n?? big.bin\n?? many/" {
		t.Errorf("the repository's own index changed: %q", out)
	}
	if out := shIn(t, repo, "git fsck 2>&1 | grep -v '^Checking' || true"); out != "" {
		t.Errorf("fsck: %q", out)
	}
}

// A repository whose prune started afresh (too many files to keep one by one) can't say what
// changed in it at its next fingerprint: that's tree_more, not a list of only the other
// repository's paths (a doc there would hide a code change here).
func TestWorkTreePruneAfresh(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, r := range []string{a, b} {
		_ = os.MkdirAll(r, 0o755)
		shIn(t, r, "git init -q && printf 'package x\\n' > x.go && echo r > README.md && git add -A && git commit -qm init")
	}
	steps := []string{
		"true",
		"head -c 3000000 /dev/urandom > a/big.bin", // (past the limit: a's prune after it starts afresh, more than 2 entries to keep)
		"echo y >> a/x.go && echo doc >> b/README.md",
		"echo z >> a/x.go",
	}
	got := runTreeKeep(t, map[string]string{"a": a, "b": b}, filepath.Join(dir, "tmp"), 1, 2, steps, dir)
	for i, g := range got {
		if g.Tree == "" || g.Skipped != "" {
			t.Fatalf("step %d: %+v", i, g)
		}
	}
	if g := got[2]; strings.Join(g.Changed, ",") != "b/README.md" || g.More == 0 {
		t.Errorf("after a prune afresh, a's change went unsaid: %+v", g)
	}
	if g := got[3]; strings.Join(g.Changed, ",") != "a/x.go" || g.More != 0 { // (known again)
		t.Errorf("the next one: %+v", g)
	}
}

// The private index never writes into the agent's .git, a split index's shared part included.
func TestWorkTreeSplitIndex(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "app")
	_ = os.MkdirAll(repo, 0o755)
	shIn(t, repo, "git init -q && git config core.splitIndex true && echo a > a.go && git add -A && git commit -qm init")
	list := func() string { return shIn(t, repo, "ls .git | sort") }
	before := list()
	steps := []string{"true", "for i in $(seq 1 40); do echo $i > f$i.go; done", "echo b >> a.go"}
	got := runTree(t, map[string]string{"app": repo}, filepath.Join(dir, "tmp"), 64, steps, repo)
	if got[2].Tree == "" || strings.Join(got[2].Changed, ",") != "app/a.go" {
		t.Errorf("fingerprints: %+v", got)
	}
	if after := list(); after != before {
		t.Errorf("the agent's .git changed:\n%s\n→\n%s", before, after)
	}
}

// HEAD: a commit and a checkout of another branch change it, an edit doesn't; an edit inside
// a submodule or a nested repository changes the tree (it's fingerprinted too); a git add
// that fails for more than a file is a skipped fingerprint, not the old tree.
func TestWorkTreeHeadNestedFailures(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root, an unwritable directory is writable")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "app")
	_ = os.MkdirAll(repo, 0o755)
	shIn(t, repo, "git init -q && echo a > a.go && git add -A && git commit -qm init && git branch other && "+
		"mkdir -p vendor/lib && cd vendor/lib && git init -q && echo l > l.go && git add -A && git commit -qm lib")
	tmp := filepath.Join(dir, "tmp")
	steps := []string{
		"true",                      // 0
		"echo b >> a.go",            // 1 an edit: tree moves, head doesn't
		"git commit -qam two",       // 2 a commit: head moves, tree doesn't
		"echo x >> vendor/lib/l.go", // 3 an edit in the nested repository
		"git checkout -q other",     // 4 another branch: both move (a.go back, vendor gone from the index? it stays untracked)
		"chmod 555 ../tmp/*.objects && echo c > c.go",  // 5 the private object directory unwritable
		"chmod 755 ../tmp/*.objects 2>/dev/null; true", // 6 afresh
	}
	got := runTree(t, map[string]string{"app": repo}, tmp, 64, steps, repo)
	if got[1].Tree == got[0].Tree || got[1].Head != got[0].Head || strings.Join(got[1].Changed, ",") != "app/a.go" {
		t.Errorf("an edit: %+v", got[1])
	}
	if got[2].Tree != got[1].Tree || got[2].Head == got[1].Head {
		t.Errorf("a commit: %+v", got[2])
	}
	if got[3].Tree == got[2].Tree || strings.Join(got[3].Changed, ",") != "app/vendor/lib/l.go" {
		t.Errorf("an edit in a nested repository: %+v", got[3])
	}
	if got[4].Head == got[3].Head || got[4].Tree == got[3].Tree {
		t.Errorf("a checkout of another branch: %+v", got[4])
	}
	if got[5].Skipped == "" || got[5].Tree != "" || got[5].Head != got[4].Head { // (the same repositories, nested ones too: HEAD didn't move)
		t.Errorf("an unwritable object directory: %+v", got[5])
	}
	if got[6].Skipped != "" || got[6].Tree == "" {
		t.Errorf("after the failure: %+v", got[6])
	}
}

// addFailedPerFile and grouped (tree.ts).
func TestWorkTreeHelpers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `
import { addFailedPerFile, grouped } from "./tree.ts";
const many = []; for (let i = 0; i < 150; i++) many.push("app/coverage/lcov-report/f" + i + ".html");
const mixed = [...many, "app/x.go"];
const flat = []; for (let i = 0; i < 150; i++) flat.push("app/f" + i + ".go");
console.log(JSON.stringify([
  addFailedPerFile("error: open(\"secret.go\"): Permission denied\nerror: unable to index file 'secret.go'\n"),
  addFailedPerFile("error: 'nested/' does not have a commit checked out\nerror: unable to index file 'nested/'\n"),
  addFailedPerFile("error: insufficient permission for adding an object to repository database /x\nerror: c.go: failed to insert into database\nerror: unable to index file 'c.go'\n"),
  addFailedPerFile("fatal: Unable to create '/x/index.lock': File exists.\n"),
  addFailedPerFile(""),
  grouped(["a", "b"]), grouped(many), grouped(mixed), grouped(flat),
]));
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := `[true,true,false,false,false,{"paths":["a","b"],"more":0},{"paths":["app/coverage/lcov-report/"],"more":0},{"paths":["app/coverage/lcov-report/","app/x.go"],"more":0},{"paths":["app/"],"more":0}]`
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
