package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// bin/git, as an agent's shell finds it: in a consult agent (SB_GUEST) reading passes and what
// stages, commits, stashes, resets, switches or rewrites is refused (aliases by what they run);
// elsewhere writers take one lock per repository, so two at once both land.
func TestGitWrapper(t *testing.T) {
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("no /usr/bin/git")
	}
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	wrapper, _ := filepath.Abs("bin/git")
	dir := t.TempDir()
	// (the user's own settings, aliases and remotes left out: an empty global config)
	global := filepath.Join(t.TempDir(), "gitconfig")
	_ = os.WriteFile(global, nil, 0o644)
	system := filepath.Join(t.TempDir(), "system")
	_ = os.WriteFile(system, nil, 0o644)
	// (and the host's system file: an empty one; a consult's git sets its own, the guard)
	gitEnv := []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=" + global, "GIT_CONFIG_SYSTEM=" + system}
	// (hermetic: the shell running the test has a git and Switchboard environment of its own — a
	//  commit trailer's core.hooksPath (GIT_CONFIG_COUNT), a GIT_DIR, an SB_GUEST — and it would
	//  change what the wrapper judges; the test sets every setting it means, and a later one wins)
	cleanEnv := []string{}
	for _, kv := range os.Environ() {
		k := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			k = kv[:i]
		}
		if !strings.HasPrefix(k, "GIT_") && !strings.HasPrefix(k, "SB_") {
			cleanEnv = append(cleanEnv, kv)
		}
	}
	runIn := func(at string, env []string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // (a wrapper that let a server through: not a hung test)
		defer cancel()
		cmd := exec.CommandContext(ctx, wrapper, args...)
		cmd.Dir = at
		cmd.Env = slices.Concat(cleanEnv, gitEnv, env) // (a fresh slice: two writers run at once, and appending to cleanEnv shared its spare room)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	run := func(env []string, args ...string) (string, error) { return runIn(dir, env, args...) }
	// countEnv: GIT_CONFIG_COUNT=count (as written: a leading zero too) over n settings that
	// change nothing, the last one key=/dev/null when key is given
	countEnv := func(count string, n int, key string) []string {
		env := []string{"GIT_CONFIG_COUNT=" + count}
		for i := 0; i < n; i++ {
			k := fmt.Sprintf("a.k%d", i)
			if i == n-1 && key != "" {
				k = key
			}
			env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, k), fmt.Sprintf("GIT_CONFIG_VALUE_%d=/dev/null", i))
		}
		return env
	}
	refused := func(out string) bool {
		return strings.Contains(out, "is refused") && strings.Contains(out, "consult agent")
	}
	for _, c := range [][]string{{"init", "-q", "-b", "main"}, {"config", "alias.ci", "commit"}, {"config", "alias.sh", "!echo hi"},
		{"config", "alias.st", "status"}, {"config", "alias.deep", "ci2"}, {"config", "alias.ci2", "-c core.quotepath=off commit"}, {"config", "alias.add", "status"},
		{"config", "alias.loop1", "loop2"}, {"config", "alias.loop2", "loop1"}} {
		if out, err := run(nil, c...); err != nil {
			t.Fatalf("%v: %v %s", c, err, out)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "f"), []byte("a\n"), 0o644)
	if out, err := run(nil, "add", "f"); err != nil {
		t.Fatal(err, out)
	}
	if out, err := run(nil, "commit", "-qm", "init"); err != nil {
		t.Fatal(err, out)
	}
	_ = os.WriteFile(filepath.Join(dir, "f"), []byte("a\nb\n"), 0o644)

	guard := filepath.Join(t.TempDir(), "guard")
	mirrors := t.TempDir()                                                                                      // (the workspace repositories' mirrors, their origin: /sb/repos)
	guest := []string{"SB_GUEST=tc1", "SB_WORK_DIR=" + dir, "SB_GIT_GUARD=" + guard, "SB_REPOS_DIR=" + mirrors} // (the workspace: /work in a container)
	for _, c := range []string{"status --short", "diff --stat", "log --oneline", "show HEAD", "branch", "branch -a", "branch --show-current", "tag -l", "blame f", "rev-parse HEAD",
		"st", "config core.bare", "config --get-regexp alias", "config -l", "stash list", "remote -v", "worktree list", "reflog -n 1",
		"symbolic-ref --short HEAD", "-C . status", "--no-pager log -1", "apply --stat /dev/null", "--version",
		"branch -v", "branch -vv", "tag -v nope", "fetch --dry-run", "submodule status", "submodule", "fsck"} {
		if out, _ := run(guest, strings.Fields(c)...); refused(out) { // (git's own errors aren't refusals)
			t.Errorf("a consult's %q was refused: %s", c, out)
		}
	}
	for _, c := range []string{"add f", "commit -am x", "stash", "checkout -- f", "switch -c x", "restore f", "reset --hard", "branch newb", "branch -D main",
		"tag v1", "tag -a v1 -m x", "apply --index /dev/null", "ci -m x", "sh", "push", "pull", "clean -fd", "rebase main", "merge main", "cherry-pick HEAD", "rm f", "mv f g",
		// the review's bypasses: a command's other name, a -c alias, nested aliases (with options of their own), an alias named as a command,
		// checkout-index, changing settings (a hooks path the chat's own commits would run)
		"stage f", "-c alias.z=add z f", "deep -m x", "loop1", "checkout-index -a -f", "config core.hooksPath /tmp/h",
		"config --unset core.bare", "config --add x.y 1", "config set x.y 1", "-c core.x=1 update-index --refresh", "update-ref refs/heads/x HEAD",
		"symbolic-ref HEAD refs/heads/x", "reflog expire --all", "worktree add ../w", "remote add o /tmp", "notes add -m x", "gc", "branch --set-upstream-to origin/main"} {
		out, err := run(guest, strings.Fields(c)...)
		if err == nil || !refused(out) {
			t.Errorf("a consult's %q: %v %s", c, err, out)
		}
	}
	// a read-ish command's writing form says the workspace's git is read-only (not "uncommitted")
	for _, c := range []string{"fetch --no-such-option", "branch newb", "submodule update", "fsck --lost-found", "config x.y 1"} {
		if out, _ := run(guest, strings.Fields(c)...); !strings.Contains(out, "read-only in the workspace") {
			t.Errorf("a consult's %q: %s", c, out)
		}
	}
	// an alias whose own words start with options (given with -c)
	if out, err := run(guest, "-c", "alias.z=-c x.y=1 add", "z", "f"); err == nil || !strings.Contains(out, "refused for a consult agent") {
		t.Errorf("a consult's -c alias with options: %v %s", err, out)
	}
	// a consult's git ignores SB_GIT_LOCKED (the pass for a locked git's children)
	if out, err := run(append(guest, "SB_GIT_LOCKED=1"), "add", "f"); err == nil || !strings.Contains(out, "refused for a consult agent") {
		t.Errorf("SB_GIT_LOCKED let a consult stage: %v %s", err, out)
	}
	if out, _ := run(nil, "diff", "--stat"); !strings.Contains(out, "1 file changed") {
		t.Errorf("the refusals changed the work tree: %s", out)
	}
	// a workflow's write block (SB_WRITER) commits: it isn't held as a consult
	if out, err := run(append(guest, "SB_WRITER=1"), "stash", "list"); err != nil || refused(out) {
		t.Errorf("a write block's read: %v %s", err, out)
	}
	if out, err := run(append(guest, "SB_WRITER=1"), "checkout", "-q", "-b", "wb"); err != nil || refused(out) {
		t.Errorf("a write block's switch: %v %s", err, out)
	}
	if out, err := run(append(guest, "SB_WRITER=1"), "commit", "-q", "-am", "by a block"); err != nil || refused(out) {
		t.Errorf("a write block's commit: %v %s", err, out)
	}
	if out, err := run(nil, "reset", "-q", "--soft", "HEAD~1"); err != nil {
		t.Fatalf("undoing it: %v %s", err, out)
	}
	if out, err := run(nil, "checkout", "-q", "main"); err != nil {
		t.Fatalf("back: %v %s", err, out)
	}
	if out, err := run(nil, "reset", "-q"); err != nil {
		t.Fatalf("unstage: %v %s", err, out)
	}
	if out, _ := run(nil, "diff", "--cached", "--stat"); strings.TrimSpace(out) != "" {
		t.Errorf("the refusals staged: %s", out)
	}
	if out, _ := run(nil, "config", "--get", "core.hooksPath"); strings.TrimSpace(out) != "" {
		t.Errorf("a consult changed a setting: %s", out)
	}

	// outside the workspace a consult's git is its own: a test's temporary repository, a clone
	tmp := t.TempDir()
	for _, c := range [][]string{{"init", "-q", "own"}, {"-C", "own", "commit", "-q", "--allow-empty", "-m", "x"}, {"clone", "-q", dir, "copy"},
		{"-C", "copy", "switch", "-q", "-c", "b"}, {"-C", "copy", "config", "x.y", "1"}} {
		if out, err := runIn(tmp, guest, c...); err != nil || refused(out) {
			t.Errorf("a consult's %v outside the workspace: %v %s", c, err, out)
		}
	}
	_ = os.WriteFile(filepath.Join(tmp, "own", "o"), []byte("o\n"), 0o644)
	if out, err := runIn(filepath.Join(tmp, "own"), guest, "add", "o"); err != nil {
		t.Errorf("a consult's add in its own repository: %v %s", err, out)
	} else if out, err := runIn(filepath.Join(tmp, "own"), guest, "commit", "-qm", "o"); err != nil {
		t.Errorf("a consult's commit in its own repository: %v %s", err, out)
	}
	// ...but the workspace's repository, however it's named from there, stays read-only
	other := filepath.Join(tmp, "own")
	for _, c := range []struct {
		env  []string
		args []string
	}{
		{nil, []string{"-C", dir, "add", "f"}},
		{[]string{"GIT_DIR=" + filepath.Join(dir, ".git")}, []string{"add", "f"}},
		{nil, []string{"--git-dir=" + filepath.Join(dir, ".git"), "--work-tree=.", "add", "o"}},
		{nil, []string{"--git-dir", filepath.Join(dir, ".git"), "commit", "-qm", "x"}},
		{[]string{"GIT_WORK_TREE=" + dir}, []string{"checkout", "-f"}},
		{[]string{"GIT_INDEX_FILE=" + filepath.Join(dir, ".git", "index")}, []string{"add", "o"}},
		{nil, []string{"init", filepath.Join(dir, "sub")}},
		{nil, []string{"clone", "-q", other, filepath.Join(dir, "c")}},
		{nil, []string{"init", "--separate-git-dir", filepath.Join(dir, "sep"), "x2"}},
		{nil, []string{"-C", dir, "init"}},
	} {
		out, err := runIn(other, append(append([]string{}, guest...), c.env...), c.args...)
		if err == nil || !refused(out) {
			t.Errorf("a consult's %v %v from outside the workspace: %v %s", c.env, c.args, err, out)
		}
	}
	// a repository of its own whose work tree it set to the workspace (git ignores a -c one)
	if out, err := runIn(tmp, guest, "init", "-q", "own2"); err != nil {
		t.Fatal(err, out)
	}
	if out, err := runIn(filepath.Join(tmp, "own2"), guest, "config", "core.worktree", dir); err != nil {
		t.Fatal(err, out)
	}
	if out, err := runIn(filepath.Join(tmp, "own2"), guest, "checkout", "-f"); err == nil || !refused(out) {
		t.Errorf("a consult's checkout into the workspace through core.worktree: %v %s", err, out)
	}
	// N1: from a shell in the workspace, init and clone into a directory elsewhere are its own;
	// without a directory they'd write in the workspace
	for _, c := range [][]string{{"clone", "-q", dir, filepath.Join(tmp, "fromwork")}, {"init", "-q", filepath.Join(tmp, "initfromwork")}} {
		if out, err := runIn(dir, guest, c...); err != nil || refused(out) {
			t.Errorf("a consult's %v from the workspace: %v %s", c, err, out)
		}
	}
	for _, c := range [][]string{{"init", "-q"}, {"clone", "-q", other}, {"clone", "-q", other + "/"}} {
		if out, err := runIn(dir, guest, c...); err == nil || !refused(out) {
			t.Errorf("a consult's %v writing in the workspace: %v %s", c, err, out)
		}
	}
	// N2: a push from a clone elsewhere into the workspace's repository is refused, however the
	// destination is named; a push to a repository elsewhere works
	copyDir := filepath.Join(tmp, "copy")
	for _, c := range [][]string{{"push", "-q", "origin", "HEAD:refs/heads/pushed1"}, {"push", "-q", dir, "HEAD:refs/heads/pushed2"},
		{"push", "-q", "file://" + dir, "HEAD:refs/heads/pushed3"}, {"push", "-q", "--repo=" + dir}, {"push", "-q", "-u", "origin", "HEAD:refs/heads/pushed5"}} {
		if out, err := runIn(copyDir, guest, c...); err == nil || !refused(out) {
			t.Errorf("a consult's %v into the workspace: %v %s", c, err, out)
		}
	}
	if out, err := runIn(tmp, guest, "init", "-q", "--bare", "bare.git"); err != nil {
		t.Fatal(err, out)
	}
	if out, err := runIn(copyDir, guest, "push", "-q", filepath.Join(tmp, "bare.git"), "HEAD:refs/heads/out"); err != nil || refused(out) {
		t.Errorf("a consult's push elsewhere: %v %s", err, out)
	}
	if out, _ := run(nil, "branch", "--list", "pushed*"); strings.TrimSpace(out) != "" {
		t.Errorf("pushed into the workspace: %s", out)
	}
	// N3: a global option's value isn't taken for the command (--attr-source <tree>)
	if out, err := run(guest, "--attr-source", "status", "add", "f"); err == nil || !refused(out) {
		t.Errorf("--attr-source let a consult stage: %v %s", err, out)
	}
	// The second review's bypasses (each reproduced): the workspace's refs, index, settings and
	// files stay as they are through all of them.
	state := func() string {
		refs, _ := run(nil, "for-each-ref", "--format=%(refname) %(objectname)")
		cached, _ := run(nil, "diff", "--cached", "--stat")
		ents, _ := os.ReadDir(dir)
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		_, fh := os.Stat(filepath.Join(dir, ".git", "FETCH_HEAD"))
		return refs + "|" + cached + "|" + mustRead(t, filepath.Join(dir, ".git", "config")) + "|" + strings.Join(names, ",") + "|" + mustRead(t, filepath.Join(dir, ".git", "HEAD")) + "|" + fmt.Sprint(fh == nil)
	}
	before := state()
	own := filepath.Join(tmp, "own")
	bare := filepath.Join(tmp, "bare.git")
	base := filepath.Base(dir) // (dir and tmp are siblings: t.TempDir)
	patch := filepath.Join(tmp, "p.patch")
	if out, err := run(nil, "diff"); err != nil || out == "" {
		t.Fatal(err, out)
	} else {
		_ = os.WriteFile(patch, []byte(out), 0o644)
	}
	if out, err := runIn(bare, nil, "config", "receive.advertisePushOptions", "true"); err != nil {
		t.Fatal(err, out)
	}
	solo := filepath.Join(tmp, "solo")
	solo2 := filepath.Join(tmp, "solo2")
	_ = os.MkdirAll(filepath.Join(copyDir, "sib"), 0o755)
	_ = os.MkdirAll(filepath.Join(copyDir, ".git", "remotes"), 0o755)
	_ = os.WriteFile(filepath.Join(copyDir, ".git", "remotes", "legacy"), []byte("URL: "+dir+"\n"), 0o644)
	for _, c := range []struct {
		at   string
		args []string
	}{
		{copyDir, []string{"remote", "add", "a/b", dir}}, {copyDir, []string{"remote", "add", "sib", dir}}, {copyDir, []string{"remote", "add", "c/d", bare}},
		{copyDir, []string{"config", "alias.pp", "push"}},
		{tmp, []string{"init", "-q", "-b", "b21", solo}}, {solo, []string{"commit", "-q", "--allow-empty", "-m", "s"}}, {solo, []string{"remote", "add", "only", dir}},
		{tmp, []string{"init", "-q", "-b", "main", solo2}}, {solo2, []string{"commit", "-q", "--allow-empty", "-m", "s"}}, {solo2, []string{"remote", "add", "only", bare}},
	} {
		if out, err := runIn(c.at, guest, c.args...); err != nil || refused(out) {
			t.Fatalf("a consult's %v outside the workspace: %v %s", c.args, err, out)
		}
	}
	prefix, last := dir[:len(dir)-1], dir[len(dir)-1:]
	fake := filepath.Join(tmp, "fake") // (a directory whose .git file leads to the workspace's repository)
	_ = os.MkdirAll(fake, 0o755)
	_ = os.WriteFile(filepath.Join(fake, ".git"), []byte("gitdir: "+filepath.Join(dir, ".git")+"\n"), 0o644)
	_ = os.Symlink(dir, filepath.Join(tmp, "w.git"))
	_ = os.MkdirAll(filepath.Join(copyDir, "~", base), 0o755) // (a "~/<workspace>" that is there: git's receive-pack takes ~ as $HOME)
	for _, c := range []struct {
		why  string
		at   string
		env  []string
		args []string
	}{
		// M1: aliases expanded before init, clone and push are judged (-c, GIT_CONFIG_*, --config-env, repo config, nested, either form)
		{"M1 -c alias push", copyDir, nil, []string{"-c", "alias.p=push", "p", "-q", dir, "main:refs/heads/b9"}},
		{"M1 -c alias init", tmp, nil, []string{"-c", "alias.i=init", "i", "-q", dir + "/i3"}},
		{"M1 GIT_CONFIG_COUNT alias clone", tmp, []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=alias.cl", "GIT_CONFIG_VALUE_0=clone"}, []string{"cl", "-q", copyDir, dir + "/c4"}},
		{"M1 --config-env alias", copyDir, []string{"SBALIAS=push"}, []string{"--config-env=alias.ce=SBALIAS", "ce", "-q", dir, "main:refs/heads/b9b"}},
		{"M1 repo config alias", copyDir, nil, []string{"pp", "-q", dir, "main:refs/heads/b9c"}},
		{"M1 nested alias", copyDir, nil, []string{"-c", "alias.a1=a2", "-c", "alias.a2=push", "a1", "-q", dir, "main:refs/heads/b9d"}},
		{"M1 alias.<name>.command", copyDir, nil, []string{"-c", "alias.Sub.command=push", "Sub", "-q", dir, "main:refs/heads/b9e"}},
		{"M1 help.autocorrect", copyDir, nil, []string{"-c", "help.autocorrect=immediate", "pus", "-q", dir, "main:refs/heads/b19"}},
		{"M1 alias with quotes", copyDir, nil, []string{"-c", `alias.q="push"`, "q", "-q", dir, "main:refs/heads/b20"}},
		{"M1 shell alias outside", tmp, nil, []string{"-c", "alias.s=!git -C " + dir + " branch shelled", "s"}},
		// M2: send-pack and http-push
		{"M2 send-pack", copyDir, nil, []string{"send-pack", dir, "main:refs/heads/b10"}},
		{"M2 send-pack alias", copyDir, nil, []string{"-c", "alias.sp=send-pack", "sp", dir, "main:refs/heads/b10b"}},
		{"M2 http-push", copyDir, nil, []string{"http-push", "file://" + dir, "main"}},
		// M3: where a push lands, as git resolves it
		{"M3 first word over --repo", copyDir, nil, []string{"push", "-q", "--repo=" + own, dir, "main:refs/heads/b11"}},
		{"M3 unlisted value option", copyDir, nil, []string{"push", "-q", "--recurse-submodules", "no", dir, "main:refs/heads/b12"}},
		{"M3 abbreviated option", copyDir, nil, []string{"push", "-q", "--receive", "git-receive-pack", dir, "main:refs/heads/b13"}},
		{"M3 receive-pack of its own", copyDir, nil, []string{"push", "-q", "--receive-pack=git receive-pack " + dir + " #", bare, "main:refs/heads/b13b"}},
		{"M3 remote with a slash", copyDir, nil, []string{"push", "-q", "a/b", "main:refs/heads/b14"}},
		{"M3 -c remote", copyDir, nil, []string{"-c", "remote.r3.url=" + dir, "push", "-q", "r3", "main:refs/heads/b15"}},
		{"M3 --config-env remote", copyDir, []string{"SBURL=" + dir}, []string{"--config-env=remote.r4.url=SBURL", "push", "-q", "r4", "main:refs/heads/b16"}},
		{"M3 -c remote named as a URL", copyDir, nil, []string{"-c", "remote.file://nowhere.url=" + dir, "push", "-q", "file://nowhere", "main:refs/heads/b24"}},
		{"M3 insteadOf", copyDir, nil, []string{"-c", "url." + dir + ".insteadOf=file:///nowhere", "push", "-q", "file:///nowhere", "main:refs/heads/b17"}},
		{"M3 env pushInsteadOf", copyDir, []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url." + dir + ".pushInsteadOf", "GIT_CONFIG_VALUE_0=ssh://x/y"}, []string{"push", "-q", "ssh://x/y", "main:refs/heads/b17b"}},
		{"M3 insteadOf completing a path", copyDir, nil, []string{"-c", "url." + prefix + ".insteadOf=yy://h/", "push", "-q", "yy://h/" + last, "main:refs/heads/b17c"}},
		{"M3 ext::", copyDir, nil, []string{"-c", "protocol.ext.allow=always", "push", "-q", "ext::git %s " + dir, "main:refs/heads/b18"}},
		{"M3 the only remote", solo, nil, []string{"-c", "push.default=current", "push", "-q"}},
		{"M3 pushDefault with a slash", copyDir, nil, []string{"-c", "remote.pushDefault=a/b", "-c", "push.default=current", "push", "-q"}},
		{"M3 pushDefault -c remote", copyDir, nil, []string{"-c", "remote.pushDefault=r5", "-c", "remote.r5.url=" + dir, "-c", "push.default=current", "push", "-q"}},
		{"M3 branch pushRemote", copyDir, nil, []string{"-c", "branch.b.pushRemote=" + dir, "-c", "push.default=current", "push", "-q"}},
		{"M3 remote over a directory of its name", copyDir, nil, []string{"push", "-q", "sib", "main:refs/heads/b22"}},
		{"M3 remotes file", copyDir, nil, []string{"push", "-q", "legacy", "main:refs/heads/b23"}},
		{"M3 submodules pushed too", copyDir, nil, []string{"push", "-q", "--recurse-submodules=on-demand", bare, "main:refs/heads/b25"}},
		// M4: init and clone, every option known exactly
		{"M4 unlisted value option", tmp, nil, []string{"clone", "-q", "--revision", "refs/heads/main", copyDir, dir + "/c1"}},
		{"M4 abbreviated --branch", tmp, nil, []string{"clone", "-q", "--bran", "main", copyDir, dir + "/c2"}},
		{"M4 abbreviated --separate-git-dir", tmp, nil, []string{"init", "-q", "--separate-git=" + dir + "/sep2", "x3"}},
		{"M4 clone after --", tmp, nil, []string{"clone", "-q", "--", copyDir, "-/../../" + base + "/c3"}},
		{"M4 init after --", tmp, nil, []string{"init", "-q", "--", "-/../../" + base + "/i1"}},
		{"M4 short options bundled", tmp, nil, []string{"clone", "-qb", "main", copyDir, dir + "/c5"}},
		{"M4 short option's value attached", tmp, nil, []string{"clone", "-q", "-bmain", copyDir, dir + "/c6"}},
		{"M4 init -qb", tmp, nil, []string{"init", "-qb", "main", dir + "/i4"}},
		{"M4 clone's work tree", tmp, nil, []string{"clone", "-q", "-c", "core.worktree=" + dir, copyDir, "wt"}},
		// L1: the read commands' writing forms (abbreviations, bundles, negations)
		// (fetch --dry-run --no-dry-run is a real fetch now: it passes, checked below)
		{"L1 fetch --no-dry", dir, nil, []string{"fetch", "--dry-run", "--no-dry", copyDir}},
		{"L1 fetch --set-upstream", dir, nil, []string{"fetch", "--dry-run", "--set-upstream", copyDir, "main"}},
		{"L1 branch -dq", dir, nil, []string{"branch", "-r", "-dq", "origin/x"}},
		{"L1 branch -vM", dir, nil, []string{"branch", "-a", "-vM", "main", "main2"}},
		{"L1 branch --del", dir, nil, []string{"branch", "-r", "--del", "origin/x"}},
		{"L1 branch --delete-merged", dir, nil, []string{"branch", "-a", "--delete-merged", "x"}},
		{"L1 tag -l -d", dir, nil, []string{"tag", "-l", "-d", "v1"}},
		{"L1 apply --cach", dir, nil, []string{"apply", "--cach", patch}},
		{"L1 apply -v3", dir, nil, []string{"apply", "-v3", patch}},
		{"L1 symbolic-ref --del", dir, nil, []string{"symbolic-ref", "--del", "HEAD"}},
		{"L1 stash -- list", dir, nil, []string{"stash", "--", "list"}},
		{"L1 fsck --lost", dir, nil, []string{"fsck", "--lost"}},
		// a mode taken back, git's own options, a repository reached through a .git file or <path>.git
		{"L1 --no-list", dir, nil, []string{"branch", "--list", "--no-list", "newb"}},
		{"L1 --no-show-current", dir, nil, []string{"branch", "--show-current", "--no-show-current", "newc"}},
		{"L1 --no-points-at", dir, nil, []string{"tag", "--points-at", "HEAD", "--no-points-at", "v9"}},
		{"L1 --forked with a name", dir, nil, []string{"branch", "--forked", "x", "newd"}},
		{"global option not known", dir, nil, []string{"--shallow-file", "status", "add", "f"}},
		{"global option from an alias", copyDir, nil, []string{"-c", "alias.z=--no-pager --shallow-file x push", "z", "-q", dir, "main:refs/heads/b26"}},
		{"M3 push to a .git file", copyDir, nil, []string{"push", "-q", fake, "main:refs/heads/b27"}},
		{"M3 push to <path>.git", copyDir, nil, []string{"push", "-q", filepath.Join(tmp, "w"), "main:refs/heads/b28"}},
		{"M3 push to a file:// .git file", copyDir, nil, []string{"push", "-q", "file://" + fake, "main:refs/heads/b29"}},
		{"M4 init through a .git file", tmp, nil, []string{"init", "-q", fake}},
		{"M4 init in a .git file's directory", fake, nil, []string{"init", "-q"}},
		{"M4 GIT_DIR a .git file", tmp, []string{"GIT_DIR=" + filepath.Join(fake, ".git")}, []string{"init", "-q"}},
		{"receive-pack through a .git file", tmp, nil, []string{"receive-pack", fake}},
		// serving the workspace's repository
		{"receive-pack", tmp, nil, []string{"receive-pack", dir}},
		{"daemon", tmp, nil, []string{"daemon", "--export-all"}},
		// an empty word as the command (it would run the rest)
		{"H1 empty command add", dir, nil, []string{"", "add", "f"}},
		{"H1 empty command config", dir, nil, []string{"", "config", "x.y", "1"}},
		{"H1 empty command commit", dir, nil, []string{"-c", "core.hooksPath=/dev/null", "", "commit", "-q", "-m", "e"}},
		{"H1 empty command branch, elsewhere", own, nil, []string{"-C", dir, "", "branch", "e1"}},
		// git run on other repositories, or a program run, for the consult
		{"H2 for-each-repo", own, nil, []string{"-c", "x.y=" + dir, "for-each-repo", "--config=x.y", "--", "config", "y.z", "1"}},
		{"H2 for-each-repo tag", own, nil, []string{"-c", "x.y=" + dir, "for-each-repo", "--config=x.y", "--", "tag", "fer"}},
		{"H2 submodule foreach", own, nil, []string{"submodule", "--quiet", "foreach", "git -C " + dir + " branch sf"}},
		{"H2 bisect run", own, nil, []string{"bisect", "run", "true"}},
		{"H2 maintenance register", dir, nil, []string{"maintenance", "register"}},
		{"H2 filter-branch", own, nil, []string{"filter-branch", "--msg-filter", "cat"}},
		{"H2 -c core.hooksPath", dir, nil, []string{"-c", "core.hooksPath=/dev/null", "status"}},
		{"H2 -c core.HooksPath elsewhere", own, nil, []string{"-c", "core.HooksPath=/dev/null", "status"}},
		{"H2 --config-env core.hooksPath", dir, []string{"SBH=/dev/null"}, []string{"--config-env", "core.hooksPath=SBH", "status"}},
		{"H2 GIT_CONFIG_COUNT core.hooksPath", dir, []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/dev/null"}, []string{"status"}},
		{"H2 GIT_CONFIG_PARAMETERS core.hooksPath", dir, []string{"GIT_CONFIG_PARAMETERS='core.hookspath'='/dev/null'"}, []string{"status"}},
		{"H2 GIT_CONFIG_PARAMETERS old form", dir, []string{"GIT_CONFIG_PARAMETERS='core.hookspath=/dev/null'"}, []string{"status"}},
		{"H2 GIT_CONFIG_PARAMETERS a quote before it", dir, []string{`GIT_CONFIG_PARAMETERS='a.b'='x'\''y' 'core.hookspath'='/dev/null'`}, []string{"status"}},
		{"H2 core.fsmonitor command", dir, nil, []string{"-c", "core.fsmonitor=git -C " + dir + " branch fsm", "status"}},
		{"H2 core.alternateRefsCommand", own, nil, []string{"-c", "core.alternateRefsCommand=true", "status"}},
		{"H2 uploadpack.packObjectsHook", own, nil, []string{"-c", "uploadpack.packObjectsHook=true", "fetch", copyDir}},
		{"H2 core.sshCommand", own, nil, []string{"-c", "core.sshCommand=true", "ls-remote", "h:x"}},
		{"H2 credential.helper !", own, []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=!true"}, []string{"status"}},
		{"H2 diff textconv", dir, nil, []string{"-c", "diff.x.textconv=true", "log", "-p", "-1"}},
		{"H2 include.path", dir, nil, []string{"-c", "include.path=" + global, "status"}},
		{"H2 fetch --upload-pack", own, nil, []string{"fetch", "--upload-pack=true", copyDir}},
		{"H2 fetch --upl abbreviated", own, nil, []string{"fetch", "--upl=true", copyDir}},
		{"H2 rebase -x", own, nil, []string{"rebase", "-qx", "true", "HEAD"}},
		{"H2 rebase --exec", own, nil, []string{"rebase", "--exec=true", "HEAD"}},
		{"H2 grep -O", dir, nil, []string{"grep", "-nOless", "a"}},
		{"M1 reflog show --output", dir, nil, []string{"reflog", "show", "-p", "--output=" + filepath.Join(dir, ".git", "index")}},
		{"M1 reflog -p --output relative", dir, nil, []string{"reflog", "-p", "--output=.git/description"}},
		{"M1 stash show --output", dir, nil, []string{"stash", "show", "-p", "--output=.git/config"}},
		{"M1 stash list --output", dir, nil, []string{"stash", "list", "-p", "--output=.git/config"}},
		{"H2 GIT_CONFIG_COUNT with a leading zero", dir, countEnv("09", 9, "core.hooksPath"), []string{"status"}},
		{"H2 grep -O after flags", dir, nil, []string{"grep", "-iO", "a"}},
		{"H2 an editor that runs", own, nil, []string{"-c", "core.editor=vi", "commit", "-q", "--allow-empty", "-m", "x"}},
		{"H2 a credential helper", own, nil, []string{"-c", "credential.helper=store", "status"}},
		{"H2 core.hooksPath /dev/null elsewhere", own, nil, []string{"-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "x"}},
		{"H2 clone -u", tmp, nil, []string{"clone", "-q", "-u", "true", copyDir, filepath.Join(tmp, "cu")}},
		{"H2 clone -c a hook path", tmp, nil, []string{"clone", "-q", "-c", "core.hooksPath=/dev/null", copyDir, filepath.Join(tmp, "cc")}},
		// a file of the workspace's git dir written by name from elsewhere
		{"M1 config -f", own, nil, []string{"config", "-f", filepath.Join(dir, ".git", "config"), "core.hooksPath", "/dev/null"}},
		{"M1 config --file=", own, nil, []string{"config", "--file=" + filepath.Join(dir, ".git", "config"), "x.y", "1"}},
		{"M1 config -f relative", tmp, nil, []string{"config", "-f", "../" + base + "/.git/config", "x.y", "1"}},
		{"M1 config -f<path>", own, nil, []string{"config", "-f" + filepath.Join(dir, ".git", "config"), "x.y", "1"}},
		{"M1 config -f<relative path>", tmp, nil, []string{"-C", own, "config", "-f../../" + base + "/.git/config", "x.y", "1"}},
		{"M1 a value in a short bundle", own, nil, []string{"read-tree", "-mi" + filepath.Join(dir, ".git"), "HEAD"}},
		{"M1 archive -o", dir, nil, []string{"archive", "-o", filepath.Join(dir, ".git", "a.tar"), "HEAD"}},
		{"M1 format-patch -o<dir>", dir, nil, []string{"format-patch", "-1", "-o" + filepath.Join(dir, ".git", "p")}},
		{"M1 config -f a work tree file", own, nil, []string{"config", "-f", filepath.Join(dir, "conf"), "x.y", "1"}},
		{"M1 GIT_CONFIG", own, []string{"GIT_CONFIG=" + filepath.Join(dir, ".git", "config")}, []string{"config", "x.y", "1"}},
		{"M1 GIT_CONFIG_GLOBAL", own, []string{"GIT_CONFIG_GLOBAL=" + filepath.Join(dir, ".git", "config")}, []string{"config", "--global", "x.y", "1"}},
		{"M1 config --system", own, nil, []string{"config", "--system", "x.y", "1"}},
		{"M1 read-tree --index-output", own, nil, []string{"read-tree", "--index-output=" + filepath.Join(dir, ".git", "index"), "HEAD"}},
		{"M1 commit-graph --object-dir", own, nil, []string{"commit-graph", "write", "--object-dir", filepath.Join(dir, ".git", "objects")}},
		{"M1 checkout-index --prefix", own, nil, []string{"checkout-index", "-a", "--prefix=" + filepath.Join(dir, ".git", "x") + "/"}},
		{"M1 bundle into the git dir", own, nil, []string{"bundle", "create", filepath.Join(dir, ".git", "b"), "HEAD"}},
		{"M1 through <path>.git", own, nil, []string{"read-tree", "--index-output=" + filepath.Join(tmp, "w.git", ".git", "index"), "HEAD"}},
		{"M1 log --output", dir, nil, []string{"log", "-1", "--output=" + filepath.Join(dir, ".git", "HEAD")}},
		{"M1 GIT_INDEX_FILE named for the git dir", own, []string{"GIT_INDEX_FILE=" + filepath.Join(dir, ".git", "index")}, []string{"read-tree", "HEAD"}},
		// a remote in a home directory (git may expand it: where it lands can't be told)
		{"L4 push to ~", copyDir, []string{"HOME=" + filepath.Dir(dir)}, []string{"push", "-q", "~/" + base, "main:refs/heads/b30"}},
		{"L4 push to ~user", copyDir, nil, []string{"push", "-q", "~root/x", "main:refs/heads/b31"}},
	} {
		out, err := runIn(c.at, append(append([]string{}, guest...), c.env...), c.args...)
		if err == nil || !refused(out) {
			t.Errorf("%s: a consult's %v: %v %s", c.why, c.args, err, out)
		}
	}
	// an alias over a deprecated command: git 2.5x runs the alias (judged by it: refused), an
	// older git (the image's 2.47) the command itself, whatchanged (a read: it passes)
	deprecated, _ := exec.Command("/usr/bin/git", "--list-cmds=deprecated").Output()
	if out, err := run(guest, "-c", "alias.whatchanged=commit", "whatchanged", "-qm", "x", "--allow-empty"); strings.Contains(string(deprecated), "whatchanged") != (err != nil && refused(out)) {
		t.Errorf("M1 alias over a deprecated command (deprecated: %q): %v %s", deprecated, err, out)
	}
	if after := state(); after != before {
		t.Errorf("the workspace changed:\n%s\n%s", before, after)
	}
	// ...while reading the workspace and its own repositories' init, clone, commit and push work
	for _, c := range []string{"branch -a -v", "branch --contains HEAD", "branch --list ma*", "tag -n", "tag --contains HEAD", "fetch --dry-run " + copyDir,
		"fetch --dry-run -q --prune --no-write-fetch-head " + copyDir + " main", "symbolic-ref -q --short HEAD", "remote -v", "notes list",
		"submodule --quiet status", "fsck --connectivity-only", "stash list", "apply --stat " + patch, "apply --check -R " + patch, "-c alias.br=branch br -a"} {
		if out, err := run(guest, strings.Fields(c)...); err != nil {
			t.Errorf("a consult's %q: %v %s", c, err, out)
		}
	}
	if out, _ := run(guest, "whatchanged", "-1"); refused(out) { // (a deprecated command, no alias over it)
		t.Errorf("a consult's whatchanged was refused: %s", out)
	}
	for _, c := range []struct {
		at   string
		args []string
	}{
		{copyDir, []string{"push", "-q", bare, "main:refs/heads/ok1"}},
		{copyDir, []string{"-c", "alias.p=push", "p", "-q", bare, "main:refs/heads/ok2"}},
		{copyDir, []string{"push", "-q", "c/d", "main:refs/heads/ok3"}},
		{solo2, []string{"-c", "push.default=current", "push", "-q"}},
		{copyDir, []string{"send-pack", bare, "main:refs/heads/ok7"}},
		{copyDir, []string{"push", "-q", "-o", "x", "--repo=" + bare, "--force-with-lease", "--recurse-submodules=check", "--", bare, "main:refs/heads/ok8"}},
		{tmp, []string{"clone", "-qb", "main", copyDir, filepath.Join(tmp, "ok4")}},
		{tmp, []string{"init", "-qb", "main", filepath.Join(tmp, "ok5")}},
		{tmp, []string{"-c", "alias.i=init", "i", "-q", filepath.Join(tmp, "ok6")}},
		{dir, []string{"clone", "-q", "--no-checkout", "--depth=1", "file://" + copyDir, filepath.Join(tmp, "ok9")}},
	} {
		if out, err := runIn(c.at, guest, c.args...); err != nil || refused(out) {
			t.Errorf("a consult's %v outside the workspace: %v %s", c.args, err, out)
		}
	}
	if out, _ := runIn(bare, nil, "for-each-ref", "--format=%(refname:short)"); strings.Join(strings.Fields(out), " ") != "main ok1 ok2 ok3 ok7 ok8 out" {
		t.Errorf("its pushes elsewhere: %q", out)
	}
	// ...and its own files by name, settings that run nothing, git on itself
	for _, c := range []struct {
		at   string
		env  []string
		args []string
	}{
		{tmp, nil, []string{"config", "-f", filepath.Join(own, ".git", "config"), "x.y", "1"}},
		{own, []string{"GIT_CONFIG_GLOBAL=" + filepath.Join(tmp, "myglobal")}, []string{"config", "--global", "x.y", "1"}},
		{own, nil, []string{"read-tree", "--index-output=" + filepath.Join(tmp, "myindex"), "HEAD"}},
		{dir, nil, []string{"-c", "core.fsmonitor=false", "-c", "core.quotepath=off", "status"}},
		{dir, nil, []string{"-c", "alias.l=log", "l", "-1", "--output=" + filepath.Join(tmp, "mylog")}},
		{dir, nil, []string{"config", "--system", "--list"}},
		{own, nil, []string{"fetch", "-q", "--upload-pack=git-upload-pack", copyDir}},
		{dir, nil, []string{"--version"}},
		{dir, nil, []string{"grep", "-q", "-e", "a", "--", ".git", "f"}},
		{dir, nil, []string{"log", "-1", "--grep=.git"}},
		{dir, nil, []string{"log", "-1", "--", "testdata/x.git"}},
		{dir, nil, []string{"-c", "a.b=x'y", "status"}},
		{own, nil, []string{"config", "-f" + filepath.Join(tmp, "myconf"), "x.y", "1"}},
		{tmp, nil, []string{"init", "-q", filepath.Join(tmp, "https:", "host", "a", "b.git")}},
		// settings for an editor, pager or credential helper that do nothing (agents' habits, test suites)
		{own, nil, []string{"-c", "core.editor=true", "-c", "sequence.editor=:", "commit", "-q", "--allow-empty", "-m", "inert"}},
		{dir, nil, []string{"-c", "core.pager=cat", "-c", "pager.log=false", "-c", "credential.helper=", "log", "-1"}},
		{own, []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.editor", "GIT_CONFIG_VALUE_0=false"}, []string{"status"}},
		// a value that looks like an option, and an attached one
		{own, nil, []string{"commit", "-q", "--allow-empty", "-m", "--exec"}},
		{own, nil, []string{"push", "-q", "--dry-run", "-o", "--receive-pack=x", bare, "HEAD:refs/heads/dry"}},
		{dir, nil, []string{"grep", "-qeTODO", "--or", "-e", "a"}},
		{dir, nil, []string{"config", "-f", ".git/config", "--get", "core.bare"}},
		{own, nil, []string{"commit", "-q", "--allow-empty", "-m" + strings.Repeat("x", 900)}},
		{dir, countEnv("08", 8, ""), []string{"status"}},
		{dir, countEnv("010", 10, ""), []string{"status"}},
	} {
		if out, err := runIn(c.at, append(append([]string{}, guest...), c.env...), c.args...); err != nil || refused(out) {
			t.Errorf("a consult's %v: %v %s", c.args, err, out)
		}
	}
	if out, _ := runIn(own, guest, "-c", "core.hooksPath=", "status"); !strings.Contains(out, "core.hooksPath can't be set by a consult; its hooks stay as they are") {
		t.Errorf("M-A core.hooksPath refusal: %s", out)
	}
	// config --global with no GIT_CONFIG_GLOBAL: ~/.gitconfig, and the XDG one, by where they lead
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(filepath.Join(home, ".config", "git"), 0o755)
	for _, link := range []string{filepath.Join(home, ".gitconfig"), filepath.Join(home, ".config", "git", "config")} {
		_ = os.Symlink(filepath.Join(dir, ".git", "config"), link)
		cmd := exec.Command(wrapper, "config", "--global", "x.y", "1")
		cmd.Dir = own
		for _, e := range append(append(cleanEnv, gitEnv...), guest...) {
			if !strings.HasPrefix(e, "GIT_CONFIG_GLOBAL=") && !strings.HasPrefix(e, "HOME=") && !strings.HasPrefix(e, "XDG_CONFIG_HOME=") {
				cmd.Env = append(cmd.Env, e)
			}
		}
		cmd.Env = append(cmd.Env, "HOME="+home)
		if out, err := cmd.CombinedOutput(); err == nil || !refused(string(out)) {
			t.Errorf("M1 config --global through %s: %v %s", link, err, out)
		}
		_ = os.Remove(link)
	}
	// the guard's system file includes /etc/gitconfig, never what the caller's environment names
	if out, err := run(append(append([]string{}, guest...), "GIT_CONFIG_SYSTEM="+filepath.Join(tmp, "mine")), "status"); err != nil {
		t.Errorf("a consult's status: %v %s", err, out)
	}
	if got := mustRead(t, filepath.Join(guard, "system.gitconfig")); !strings.Contains(got, "path = /etc/gitconfig") || strings.Contains(got, "mine") {
		t.Errorf("L3 the guard's system file: %q", got)
	}
	// a guard that can't be written: nothing runs in the workspace (elsewhere it does)
	ro := filepath.Join(t.TempDir(), "ro")
	_ = os.MkdirAll(ro, 0o500)
	noGuard := []string{"SB_GUEST=tc1", "SB_WORK_DIR=" + dir, "SB_GIT_GUARD=" + filepath.Join(ro, "g"), "SB_REPOS_DIR=" + mirrors}
	if os.WriteFile(filepath.Join(ro, "probe"), nil, 0o600) == nil {
		t.Log("L2: running with permissions to write anywhere (root): not checked")
	} else {
		if out, err := run(noGuard, "status"); err == nil || !refused(out) || !strings.Contains(out, "guard") {
			t.Errorf("L2 a consult's status with no guard: %v %s", err, out)
		}
		if out, err := runIn(own, noGuard, "status"); err != nil || refused(out) {
			t.Errorf("L2 a consult's status elsewhere with no guard: %v %s", err, out)
		}
	}

	// The guard behind it: git started by the consult's git (here a hook in its own repository,
	// with the real git first on its PATH) or the real git with the consult's environment changes
	// no ref of the workspace's repository, and no push lands there, even when the workspace's
	// repository sets core.hooksPath itself; its own repositories are its own.
	sys := filepath.Join(guard, "system.gitconfig")
	seen := filepath.Join(tmp, "seen")
	_ = os.WriteFile(filepath.Join(own, ".git", "hooks", "post-commit"), []byte("#!/bin/sh\ngit -C "+dir+" branch hooked 2>/dev/null\necho \"$GIT_CONFIG_SYSTEM\" > "+seen+"\n"), 0o755)
	if out, err := runIn(own, guest, "commit", "-q", "--allow-empty", "-m", "hooked"); err != nil {
		t.Errorf("a consult's commit in its own repository: %v %s", err, out)
	}
	if got := strings.TrimSpace(mustRead(t, seen)); got != sys {
		t.Errorf("the hook's git config: %q, want %q", got, sys)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	var extra []string
	realGit := func(at string, args ...string) (string, error) {
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = at
		cmd.Env = append(cleanEnv, gitEnv[:5]...) // (the guard's system file, not the empty one)
		cmd.Env = append(cmd.Env, "GIT_CONFIG_SYSTEM="+sys, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=includeIf.gitdir:"+realDir+"/.path",
			"GIT_CONFIG_VALUE_0="+filepath.Join(guard, "work.gitconfig"))
		cmd.Env = append(cmd.Env, extra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, _ := runIn(own, guest, "-c", "x.y=1", "-c", "pager.status=false", "config", "--show-scope", "--get-regexp", "^includeif"); !strings.Contains(out, "command\tincludeif.gitdir:"+realDir+"/.path") {
		t.Errorf("the guard isn't included as a command-line setting: %q", out)
	}
	hooksDir := t.TempDir()
	globalHooks := filepath.Join(tmp, "globalhooks")
	_ = os.WriteFile(globalHooks, []byte("[core]\n\thooksPath = /dev/null\n[receive]\n\thideRefs = !refs\n"), 0o644)
	for _, local := range []bool{false, true} {
		if local { // (a workspace whose repository has hooks of its own elsewhere: husky)
			if out, err := run(nil, "config", "core.hooksPath", hooksDir); err != nil {
				t.Fatal(err, out)
			}
		}
		if out, err := realGit(copyDir, "push", "-q", dir, "main:refs/heads/g1"); err == nil {
			t.Errorf("the guard let a push in (local hooks %v): %s", local, out)
		}
		for _, env := range [][]string{nil, {"GIT_CONFIG_GLOBAL=" + globalHooks}} { // (and hooks set in the consult's global config)
			extra = env
			if out, err := realGit(dir, "branch", "g0"); err == nil {
				t.Errorf("the guard let a branch through (local hooks %v, %v): %s", local, env, out)
			}
			extra = nil
		}
	}
	if out, err := run(nil, "config", "--unset", "core.hooksPath"); err != nil {
		t.Fatal(err, out)
	}
	for _, c := range [][]string{{"branch", "g2"}, {"commit", "-q", "--allow-empty", "-m", "g3"}, {"update-ref", "refs/heads/g4", "HEAD"}, {"tag", "g5"}} {
		if out, err := realGit(dir, c...); err == nil {
			t.Errorf("the guard let %v through: %s", c, out)
		}
	}
	if out, err := realGit(copyDir, "commit", "-q", "--allow-empty", "-m", "own"); err != nil {
		t.Errorf("the guard held a commit elsewhere: %v %s", err, out)
	} else if out, err := realGit(copyDir, "push", "-q", bare, "HEAD:refs/heads/g6"); err != nil {
		t.Errorf("the guard held a push elsewhere: %v %s", err, out)
	}
	if after := state(); after != before {
		t.Errorf("the workspace changed past the guard:\n%s\n%s", before, after)
	}
	for _, p := range []string{"sub", "c", "sep", "own"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err == nil {
			t.Errorf("%s was made in the workspace", p)
		}
	}
	if out, _ := run(nil, "diff", "--cached", "--stat"); strings.TrimSpace(out) != "" {
		t.Errorf("staged from outside: %s", out)
	}

	// a consult's fetch, to review a branch that isn't checked out: it updates remote-tracking
	// refs (refs/remotes/*) and FETCH_HEAD only — the work tree, a branch, a tag and a setting
	// stay untouched (the guard's hook refuses any other ref update), and it goes through the
	// repository's lock like every writing command
	src := filepath.Join(tmp, "review-src") // (a repository with a branch to review: a pull request's head, say)
	for _, c := range [][]string{{"init", "-q", "-b", "main", src}, {"-C", src, "commit", "-q", "--allow-empty", "-m", "base"},
		{"-C", src, "switch", "-q", "-c", "pr-head"}, {"-C", src, "commit", "-q", "--allow-empty", "-m", "head"}, {"-C", src, "tag", "v1"},
		{"-C", src, "update-ref", "refs/notes/textconv/x", "HEAD"}} {
		if out, err := runIn(tmp, nil, c...); err != nil {
			t.Fatal(c, err, out)
		}
	}
	if out, err := run(guest, "fetch", "-q", src, "pr-head:refs/remotes/o/pr-head"); err != nil || refused(out) {
		t.Errorf("a consult's fetch of a branch to review: %v %s", err, out)
	}
	if out, err := run(guest, "rev-parse", "-q", "--verify", "refs/remotes/o/pr-head"); err != nil {
		t.Errorf("the fetched branch is not there: %s", out)
	}
	if out, _ := run(guest, "diff", "--stat", "HEAD", "refs/remotes/o/pr-head"); strings.TrimSpace(out) == "" {
		t.Errorf("the fetched branch can't be diffed against the checkout: %s", out)
	}
	if out, err := run(guest, "fetch", "-q", src); err != nil || refused(out) { // (no refspec: FETCH_HEAD only, as git does it)
		t.Errorf("a consult's fetch of a URL: %v %s", err, out)
	}
	if out, err := run(guest, "fetch", "-q", src, "pr-head:refs/heads/hijack"); err == nil || !refused(out) {
		t.Errorf("a consult's fetch into a branch: %v %s", err, out)
	}
	if out, err := run(guest, "rev-parse", "-q", "--verify", "refs/heads/hijack"); err == nil {
		t.Errorf("a fetch put a branch in the workspace: %s", out)
	}
	if out, err := run(guest, "fetch", "-q", "--tags", src); err == nil || !refused(out) { // (a tag is a ref: the hook refuses it)
		t.Errorf("a consult's fetch --tags: %v %s", err, out)
	}
	if out, _ := run(guest, "for-each-ref", "--format=%(refname)", "refs/tags/"); strings.TrimSpace(out) != "" {
		t.Errorf("a fetch put tags in the workspace: %s", out)
	}
	if out, err := run(guest, "fetch", "-q", src, "refs/notes/textconv/x:refs/notes/textconv/new"); err == nil || !refused(out) { // (a fetch writes no notes ref: SB_GIT_FETCH tells the hook)
		t.Errorf("a consult's fetch into a notes ref: %v %s", err, out)
	}
	if out, _ := run(guest, "for-each-ref", "--format=%(refname)", "refs/notes/"); strings.TrimSpace(out) != "" {
		t.Errorf("a fetch put a notes ref in the workspace: %s", out)
	}
	if out, err := run(guest, "fetch", "-q", "--dry-run", "--no-dry-run", src); err != nil || refused(out) { // (net a real fetch)
		t.Errorf("a consult's fetch --dry-run --no-dry-run: %v %s", err, out)
	}
	// the review's flow: the chat adds the remote, the consult fetches it
	if out, err := run(nil, "remote", "add", "o", src); err != nil {
		t.Fatal(err, out)
	}
	if out, err := run(guest, "fetch", "-q", "o"); err != nil || refused(out) {
		t.Errorf("a consult's fetch of the chat's remote: %v %s", err, out)
	}
	if out, err := run(guest, "rev-parse", "-q", "--verify", "refs/remotes/o/main"); err != nil {
		t.Errorf("the remote's branches: %s", out)
	}
	if out, _ := run(nil, "rev-list", "--count", "HEAD"); strings.TrimSpace(out) != "1" { // (a fetch made no commit of the workspace's own)
		t.Errorf("the fetch changed the checkout's history: %s", out)
	}
	if out, _ := run(nil, "diff", "--stat"); !strings.Contains(out, " f |") || !strings.Contains(out, "1 file changed, 1 insertion(+)") {
		t.Errorf("the fetch touched the work tree: %q", out)
	}

	// the workspace repositories' mirrors (their origin, where the chat publishes its branch)
	// are the workspace's too: read, cloned and fetched from, never pushed to or changed
	mirror := filepath.Join(mirrors, "r.git")
	if out, err := run(nil, "clone", "-q", "--bare", dir, mirror); err != nil {
		t.Fatal(err, out)
	}
	mirrorRefs := func() string { out, _ := runIn(mirror, nil, "for-each-ref"); return out }
	beforeMirror := mirrorRefs()
	for _, c := range []struct {
		at   string
		args []string
	}{
		{copyDir, []string{"push", "-q", mirror, "main:refs/heads/m1"}},
		{copyDir, []string{"push", "-q", "file://" + mirror, "main:refs/heads/m2"}},
		{copyDir, []string{"push", "-q", "-f", mirror, ":refs/heads/main"}},
		{mirror, []string{"update-ref", "refs/heads/m3", "HEAD"}},
		{tmp, []string{"-C", mirror, "fetch", "-q", copyDir, "main:refs/heads/m4"}},
		{tmp, []string{"--git-dir=" + mirror, "branch", "m5"}},
		{own, []string{"config", "-f", filepath.Join(mirror, "config"), "x.y", "1"}},
	} {
		if out, err := runIn(c.at, guest, c.args...); err == nil || !refused(out) {
			t.Errorf("a consult's %v into the mirrors: %v %s", c.args, err, out)
		}
	}
	// the mirrors' guard is only a system config, which a core.hooksPath of the consult's own
	// (its global config) outranks: a fetch into a mirror is refused by the wrapper itself,
	// whatever the consult's config says (the review's blocker: it injected a branch there)
	hooksover := filepath.Join(t.TempDir(), "hooks-global")
	_ = os.WriteFile(hooksover, []byte("[core]\n\thooksPath = /dev/null\n"), 0o644)
	if out, err := runIn(tmp, append(guest, "GIT_CONFIG_GLOBAL="+hooksover), "-C", mirror, "fetch", "-q", copyDir, "main:refs/heads/injected"); err == nil || !refused(out) {
		t.Errorf("a consult's fetch into a mirror with a global hooks path: %v %s", err, out)
	}
	if out := mirrorRefs(); strings.Contains(out, "refs/heads/injected") {
		t.Errorf("a fetch put a branch in the mirror: %s", out)
	}
	for _, c := range []struct {
		at   string
		args []string
	}{
		{mirror, []string{"log", "-1", "--oneline"}},
		{tmp, []string{"clone", "-q", mirror, filepath.Join(tmp, "frommirror")}},
		{own, []string{"fetch", "-q", mirror, "main:refs/heads/frommirror"}},
	} {
		if out, err := runIn(c.at, guest, c.args...); err != nil || refused(out) {
			t.Errorf("a consult's %v from the mirrors: %v %s", c.args, err, out)
		}
	}
	if out, _ := runIn(copyDir, guest, "push", "-q", mirror, "main:refs/heads/m8"); !strings.Contains(out, "is the chat's to publish to; a consult can't push there") {
		t.Errorf("a consult's push to the mirror, said: %s", out)
	}
	for _, c := range []struct {
		at   string
		args []string
	}{
		{mirror, []string{"symbolic-ref", "HEAD"}},
		{mirror, []string{"config", "--get", "core.bare"}},
		{tmp, []string{"-C", mirror, "tag", "-l", "v*"}},
		{tmp, []string{"-C", mirror, "symbolic-ref", "HEAD"}},
		{tmp, []string{"clone", "-q", mirror + "/", filepath.Join(tmp, "frommirror2")}},
		{tmp, []string{"clone", "-q", "--reference=" + mirror, copyDir, filepath.Join(tmp, "frommirror3")}},
		{tmp, []string{"clone", "-q", "--reference", mirror, copyDir, filepath.Join(tmp, "frommirror4")}},
	} {
		if out, err := runIn(c.at, guest, c.args...); err != nil || refused(out) {
			t.Errorf("a consult's %v in the mirrors: %v %s", c.args, err, out)
		}
	}
	// a workspace repository as a .bare with worktrees: its git dir isn't named .git
	bareDir := filepath.Join(dir, "proj", ".bare")
	for _, c := range [][]string{{"init", "-q", "--bare", "-b", "main", bareDir}, {"-C", bareDir, "worktree", "add", "-q", "--orphan", "-b", "main", "../main"},
		{"-C", filepath.Join(dir, "proj", "main"), "commit", "-q", "--allow-empty", "-m", "b"}} {
		if out, err := run(nil, c...); err != nil {
			t.Fatal(c, err, out)
		}
	}
	for _, c := range []struct {
		at   string
		args []string
	}{
		{own, []string{"config", "-f", filepath.Join(bareDir, "config"), "x.y", "1"}},
		{own, []string{"read-tree", "--index-output=" + filepath.Join(bareDir, "worktrees", "main", "index"), "HEAD"}},
		{filepath.Join(dir, "proj", "main"), []string{"commit", "-q", "--allow-empty", "-m", "c"}},
		{tmp, []string{"-C", bareDir, "branch", "b2"}},
	} {
		if out, err := runIn(c.at, guest, c.args...); err == nil || !refused(out) {
			t.Errorf("a consult's %v in a .bare layout: %v %s", c.args, err, out)
		}
	}
	if out, err := realGit(copyDir, "push", "-q", mirror, "main:refs/heads/m6"); err == nil {
		t.Errorf("the guard let a push into the mirrors: %s", out)
	}
	if out, err := realGit(mirror, "update-ref", "refs/heads/m7", "HEAD"); err == nil {
		t.Errorf("the guard let a ref update in the mirrors: %s", out)
	}
	if after := mirrorRefs(); after != beforeMirror {
		t.Errorf("the mirror changed:\n%s\n%s", beforeMirror, after)
	}

	// a read whose textconv the workspace caches (diff.<driver>.cachetextconv): the guard lets
	// the cache's notes ref through, and nothing else
	_ = os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("f diff=x\n"), 0o644)
	for _, c := range [][]string{{"config", "diff.x.textconv", "cat"}, {"config", "diff.x.cachetextconv", "true"}} {
		if out, err := run(nil, c...); err != nil {
			t.Fatal(err, out)
		}
	}
	if out, err := run(guest, "log", "-p", "-1"); err != nil {
		t.Errorf("L1 a consult's log -p with a cached textconv: %v %s", err, out)
	}
	if out, _ := run(nil, "for-each-ref", "--format=%(refname)", "refs/notes/"); strings.TrimSpace(out) != "refs/notes/textconv/x" {
		t.Errorf("L1 the textconv cache: %q", out)
	}
	cmd0 := exec.Command("/usr/bin/git", "update-ref", "--stdin")
	cmd0.Dir = dir
	cmd0.Env = append(append(cleanEnv, gitEnv[:5]...), "GIT_CONFIG_SYSTEM="+sys)
	cmd0.Stdin = strings.NewReader("create refs/notes/textconv/y HEAD\ncreate refs/heads/g7 HEAD\n")
	if out, err := cmd0.CombinedOutput(); err == nil {
		t.Errorf("L1 the guard let a branch through with a textconv cache: %s", out)
	}
	_ = os.Remove(filepath.Join(dir, ".gitattributes"))
	for _, c := range [][]string{{"config", "--remove-section", "diff.x"}, {"update-ref", "-d", "refs/notes/textconv/x"}} {
		if out, err := run(nil, c...); err != nil {
			t.Fatal(err, out)
		}
	}

	// a writer that waits too long for the lock is refused, saying why (not a silent exit 1)
	hold := exec.Command("flock", "-o", filepath.Join(dir, ".git", "sb-git.lock"), "sleep", "30") // (-o: flock alone holds it, so killing it frees it)
	if err := hold.Start(); err != nil {
		t.Fatal(err)
	}
	quick := filepath.Join(t.TempDir(), "git")
	_ = os.WriteFile(quick, []byte(strings.ReplaceAll(mustRead(t, wrapper), "-w 300", "-w 1")), 0o755)
	cmd := exec.Command(quick, "commit", "-qm", "x", "--allow-empty")
	cmd.Dir = dir
	cmd.Env = append(cleanEnv, gitEnv...)
	out, err := cmd.CombinedOutput()
	_ = hold.Process.Kill()
	_ = hold.Wait()
	if err == nil || !strings.Contains(string(out), "has held this repository") {
		t.Errorf("a writer kept waiting for the lock: %v %s", err, out)
	}

	// a consult's fetch goes through the repository's lock too: a writer holds it, the fetch
	// waits, then is refused saying why (not a silent exit 1)
	hold2 := exec.Command("flock", "-o", filepath.Join(dir, ".git", "sb-git.lock"), "sleep", "30") // (-o: flock alone holds it, so killing it frees it)
	if err := hold2.Start(); err != nil {
		t.Fatal(err)
	}
	cmd2 := exec.Command(quick, "fetch", "-q", src)
	cmd2.Dir = dir
	cmd2.Env = append(cleanEnv, gitEnv...)
	cmd2.Env = append(cmd2.Env, guest...)
	out2, err2 := cmd2.CombinedOutput()
	_ = hold2.Process.Kill()
	_ = hold2.Wait()
	if err2 == nil || !strings.Contains(string(out2), "has held this repository") {
		t.Errorf("a consult's fetch kept waiting for the lock: %v %s", err2, out2)
	}

	// the lock is flock's alone (-o): a hook's background job doesn't keep holding it
	hooks := filepath.Join(dir, ".git", "hooks")
	_ = os.MkdirAll(hooks, 0o755)
	_ = os.WriteFile(filepath.Join(hooks, "post-commit"), []byte("#!/bin/sh\nsleep 31 >/dev/null 2>&1 </dev/null &\n"), 0o755)
	t.Cleanup(func() { _ = exec.Command("pkill", "-f", "^sleep 31$").Run() })
	quickRun := func(args ...string) (string, error) {
		cmd := exec.Command(quick, args...)
		cmd.Dir = dir
		cmd.Env = append(cleanEnv, gitEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := quickRun("commit", "-qm", "hooked", "--allow-empty"); err != nil {
		t.Fatalf("the hooked commit: %v %s", err, out)
	}
	if out, err := quickRun("commit", "-qm", "after", "--allow-empty"); err != nil {
		t.Errorf("the hook's job held the lock: %v %s", err, out)
	}
	_ = os.Remove(filepath.Join(hooks, "post-commit"))
	_ = exec.Command("pkill", "-f", "^sleep 31$").Run()

	// two writers at once, outside a consult: both commits land
	_ = os.WriteFile(filepath.Join(dir, "g"), []byte("g\n"), 0o644)
	var wg sync.WaitGroup
	errs := make([]string, 2)
	for i, f := range []string{"f", "g"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_ = os.WriteFile(filepath.Join(dir, f), []byte(strings.Repeat("x", j+2)+"\n"), 0o644)
				if out, err := run(nil, "add", f); err != nil {
					errs[i] += out
				}
				if out, err := run(nil, "commit", "-qm", f, "--", f); err != nil {
					errs[i] += out
				}
			}
		}()
	}
	wg.Wait()
	if errs[0] != "" || errs[1] != "" {
		t.Errorf("concurrent writers: %q", errs)
	}
	if out, _ := run(nil, "rev-list", "--count", "HEAD"); strings.TrimSpace(out) != "13" {
		t.Errorf("commits: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "sb-git.lock")); err != nil {
		t.Errorf("no lock file: %v", err)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// guests.ts: headroom reads the cgroup (the working set: current less inactive_file), and the
// sweep kills what a consult left behind (tagged SB_GUEST=<id>), and nothing else.
func TestGuestHeadroomAndSweep(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	cg := t.TempDir()
	_ = os.WriteFile(filepath.Join(cg, "memory.max"), []byte("8589934592\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "memory.current"), []byte("7516192768\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cg, "memory.stat"), []byte("anon 1\ninactive_file 536870912\nactive_file 2\n"), 0o644)
	script := `
import { spawn } from "node:child_process";
import fs from "node:fs";
import { headroom, sweep, cleanStale, MIN_HEADROOM, agentPath, gitGuard } from "./guests.ts";
const room = headroom(process.argv[1]);
const tagged = spawn("sleep", ["60"], { env: { ...process.env, SB_GUEST: "tsweep1" }, detached: true, stdio: "ignore" });
const other = spawn("sleep", ["60"], { env: { ...process.env, SB_GUEST: "tsweep10" }, detached: true, stdio: "ignore" });
await new Promise((r) => setTimeout(r, 200));
const n = sweep("tsweep1");
// a child started with a cleared environment (no tag) goes too: it's in the guest's session
const leader = spawn("sh", ["-c", "env -i sleep 60 & echo $!; wait"], { env: { ...process.env, SB_GUEST: "tsweep2" }, detached: true, stdio: ["ignore", "pipe", "ignore"] });
const child = Number(await new Promise((r) => leader.stdout.once("data", (d) => r(String(d).trim()))));
const n2 = sweep("tsweep2", "/proc", leader.pid);
await new Promise((r) => setTimeout(r, 200));
const alive = (p) => { try { process.kill(typeof p === "number" ? p : p.pid, 0); return true; } catch { return false; } };
const untagged = alive(child);
// files of a guest no process runs (its container died) go; a running one's stay
for (const id of ["tsweep1", "tsweep10"]) fs.mkdirSync(process.env.HOME + "/.sbg/" + id + "/data", { recursive: true });
const cleaned = cleanStale();
const kept = fs.readdirSync(process.env.HOME + "/.sbg").join(",");
// a consult's git guard: written before its runner starts, and named in its environment
const gd = fs.mkdtempSync(process.env.HOME + "/g-");
const ge = gitGuard(gd, { ...process.env, GIT_CONFIG_COUNT: undefined, SB_GUEST: "tg", SB_WORK_DIR: gd + "/work", GIT_CONFIG_NOSYSTEM: "1" });
const guard = ge.GIT_CONFIG_SYSTEM === gd + "/git/system.gitconfig" && ge.SB_GIT_GUARD === gd + "/git" && !("GIT_CONFIG_NOSYSTEM" in ge) &&
  fs.readFileSync(ge.GIT_CONFIG_SYSTEM, "utf8").includes("gitdir:" + gd + "/work/") && fs.statSync(gd + "/git/hooks/reference-transaction").mode & 0o100 &&
  ge.GIT_CONFIG_COUNT === "1" && ge.GIT_CONFIG_KEY_0 === "includeIf.gitdir:" + gd + "/work/.path" && ge.GIT_CONFIG_VALUE_0 === gd + "/git/work.gitconfig";
const res = { guard: !!guard, gib: room / 1024 ** 3, refuse: room < MIN_HEADROOM, n, tagged: alive(tagged), other: alive(other), path: agentPath("/usr/bin", false, false).endsWith("/bin:/usr/bin"), cleaned, kept, n2, untagged, self: alive(process.pid) };
other.kill("SIGKILL");
console.log(JSON.stringify(res));
process.exit(0);
`
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script, cg)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// 8 GiB - (7 GiB - 0.5 GiB) = 1.5 GiB: just enough
	want := `{"guard":true,"gib":1.5,"refuse":false,"n":1,"tagged":false,"other":true,"path":true,"cleaned":1,"kept":"tsweep10","n2":2,"untagged":false,"self":true}`
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
