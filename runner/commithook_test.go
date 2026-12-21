package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The agent's git hooks (git.ts: COMMIT_HOOK, installCommitHooks, commitHookEnv), installed by
// Node as the runner does and run by a real git: every commit the agent makes ends with its
// chat's Switchboard-Chat trailer exactly once (amends, merges, cherry-picks, squashes and
// rebases too, and with --no-verify), naming the chat that made it last; the repository's own
// hooks (its core.hooksPath, husky's, or .git/hooks) still run and still refuse; an empty
// message is still refused; nothing else is added.
func TestCommitHook(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	hooks := filepath.Join(dir, "hooks")
	gitTS, _ := filepath.Abs("git.ts")
	out, err := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
		`import { installCommitHooks, commitHookEnv } from "`+gitTS+`"; const d = process.argv[1]; installCommitHooks(d); installCommitHooks(d);
process.stdout.write(JSON.stringify([commitHookEnv({ GIT_CONFIG_COUNT: "1", GIT_CONFIG_KEY_0: "a.b", GIT_CONFIG_VALUE_0: "c" }, d),
  commitHookEnv(commitHookEnv({}, d), d), commitHookEnv({ SB_GUEST: "c1" }, d), commitHookEnv({}, d + "-none"), commitHookEnv({ SB_GUEST: "c1", SB_WRITER: "1" }, d)]))`, hooks).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v: %s", err, out)
	}
	var envs []map[string]string
	if err := json.Unmarshal(out, &envs); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// after what's there; once; never for a consult agent; not without the hooks
	if e := envs[0]; e["GIT_CONFIG_COUNT"] != "2" || e["GIT_CONFIG_KEY_0"] != "a.b" || e["GIT_CONFIG_KEY_1"] != "core.hooksPath" || e["GIT_CONFIG_VALUE_1"] != hooks {
		t.Errorf("appended: %v", e)
	}
	if e := envs[1]; e["GIT_CONFIG_COUNT"] != "1" || e["GIT_CONFIG_VALUE_0"] != hooks {
		t.Errorf("twice: %v", e)
	}
	if e := envs[2]; len(e) != 1 {
		t.Errorf("a consult agent's: %v", e)
	}
	if e := envs[3]; len(e) != 0 {
		t.Errorf("without hooks: %v", e)
	}
	if e := envs[4]; e["GIT_CONFIG_VALUE_0"] != hooks {
		t.Errorf("a workflow's write block: %v", e)
	}
	if st, err := os.Stat(filepath.Join(hooks, "prepare-commit-msg")); err != nil || st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("hook not executable: %v", err)
	}

	repo := filepath.Join(dir, "repo")
	_ = os.MkdirAll(repo, 0o755)
	base := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_EDITOR=true", "GIT_SEQUENCE_EDITOR=true",
		"GIT_AUTHOR_NAME=bot", "GIT_AUTHOR_EMAIL=bot@x", "GIT_COMMITTER_NAME=bot", "GIT_COMMITTER_EMAIL=bot@x",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0="+hooks)
	run := func(chat, script string) (string, error) {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.Dir = repo
		c.Env = append(base, "SB_THREAD="+chat)
		o, err := c.CombinedOutput()
		return string(o), err
	}
	sh := func(chat, script string) {
		t.Helper()
		if o, err := run(chat, script); err != nil {
			t.Fatalf("%s: %v: %s", script, err, o)
		}
	}
	msg := func(rev string) string {
		t.Helper()
		o, err := run("", "git log -1 --format=%B "+rev)
		if err != nil {
			t.Fatal(err, o)
		}
		return strings.TrimSpace(o)
	}
	trailers := func(rev string) []string {
		t.Helper()
		var got []string
		for _, l := range strings.Split(msg(rev), "\n") {
			if strings.HasPrefix(l, "Switchboard-Chat:") {
				got = append(got, l)
			}
		}
		return got
	}
	want := func(what, rev, chat string) {
		t.Helper()
		if got := trailers(rev); len(got) != 1 || got[0] != "Switchboard-Chat: "+chat {
			t.Errorf("%s: trailers %q, want one for %s; message:\n%s", what, got, chat, msg(rev))
		}
		if m := msg(rev); strings.Contains(strings.ToLower(m), "co-authored-by") {
			t.Errorf("%s: %q", what, m)
		}
	}

	sh("c1", "git init -q -b main && git commit -q --allow-empty -m init")
	want("-m", "HEAD", "c1")
	if m := msg("HEAD"); m != "init\n\nSwitchboard-Chat: c1" {
		t.Errorf("message: %q", m)
	}
	sh("c1", "git commit -q --amend --allow-empty --no-edit")
	want("amend", "HEAD", "c1")
	sh("c1", "git commit -q --amend --allow-empty -m 'init again' -m 'Switchboard-Chat: c1'")
	want("amend with the trailer in the message", "HEAD", "c1")
	sh("c2", "git commit -q --amend --allow-empty --no-edit")
	want("amended by another chat", "HEAD", "c2")
	sh("c1", "git commit -q --allow-empty --no-verify -m nv")
	want("--no-verify", "HEAD", "c1")
	sh("c1", "SB_BLOCK=impl SB_PASS=2 git commit -q --allow-empty -m blk")
	want("a workflow block's", "HEAD", "c1")
	if m := msg("HEAD"); !strings.Contains(m, "Sb-Block: impl\nSb-Pass: 2") {
		t.Errorf("a block's trailers: %q", m)
	}
	sh("c1", "SB_BLOCK=impl SB_PASS=3 git commit -q --amend --allow-empty --no-edit")
	if m := msg("HEAD"); strings.Count(m, "Sb-Pass:") != 1 || !strings.Contains(m, "Sb-Pass: 3") {
		t.Errorf("amended in a later pass: %q", m)
	}

	// the repository's own hooks path (husky): its hooks run, in order, and can refuse
	sh("c1", `mkdir .husky && git config core.hooksPath .husky &&
printf '#!/bin/sh\necho ran >> .git/pre-commit-ran\n' > .husky/pre-commit &&
printf '#!/bin/sh\nprintf "[T-1] " | cat - "$1" > "$1.t" && mv "$1.t" "$1"\n' > .husky/prepare-commit-msg && chmod +x .husky/*`)
	sh("c1", "echo a > a && git add a && git commit -q -m 'add a'")
	want("with husky", "HEAD", "c1")
	if !strings.HasPrefix(msg("HEAD"), "[T-1] add a") {
		t.Errorf("the repository's prepare-commit-msg didn't run: %q", msg("HEAD"))
	}
	if b, _ := os.ReadFile(filepath.Join(repo, ".git", "pre-commit-ran")); string(b) != "ran\n" {
		t.Errorf("the repository's pre-commit ran %q", b)
	}
	sh("c1", `printf '#!/bin/sh\necho no >&2; exit 1\n' > .husky/pre-commit`)
	if o, err := run("c1", "git commit -q --allow-empty -m refused"); err == nil || !strings.Contains(o, "no") {
		t.Errorf("the repository's pre-commit refusal: %v %s", err, o)
	}
	sh("c1", "git config --unset core.hooksPath")
	// .git/hooks
	sh("c1", `printf '#!/bin/sh\necho bad message >&2; exit 1\n' > .git/hooks/commit-msg && chmod +x .git/hooks/commit-msg`)
	if o, err := run("c1", "git commit -q --allow-empty -m refused"); err == nil || !strings.Contains(o, "bad message") {
		t.Errorf("the repository's commit-msg refusal: %v %s", err, o)
	}
	sh("c1", "rm .git/hooks/commit-msg")
	// an empty message stays refused
	if o, err := run("c1", "git commit --allow-empty"); err == nil || !strings.Contains(o, "empty commit message") {
		t.Errorf("empty message: %v %s", err, o)
	}

	// merges, cherry-picks, squashes, reverts and rebases
	sh("c3", "git checkout -q -b side HEAD~2 && echo s > s && git add s && git commit -q -m s1 && echo t > t && git add t && git commit -q -m s2 && git checkout -q main")
	sh("c1", "git merge -q --no-edit side")
	want("merge", "HEAD", "c1")
	sh("c3", "git checkout -q -b other side~2 && echo o > o && git add o && git commit -q -m o1 && git checkout -q main")
	sh("c4", "git cherry-pick other >/dev/null")
	want("cherry-pick", "HEAD", "c4")
	sh("c1", "git revert --no-edit HEAD >/dev/null")
	want("revert", "HEAD", "c1")
	sh("c1", "git checkout -q -b sq side~2 && git merge -q --squash side && git commit -q")
	want("squash merge, editor", "HEAD", "c1")
	sh("c1", "git checkout -q main && echo f > f && git add f && git commit -q -m 'feat f' && echo g >> f && git commit -qa -m 'squash! feat f' && git rebase -q -i --autosquash HEAD~2")
	want("autosquash", "HEAD", "c1")
	sh("c5", "git rebase -q side")
	want("rebased", "HEAD", "c5")
	want("rebased", "HEAD~1", "c5")
	want("not rebased", "side", "c3")
}
