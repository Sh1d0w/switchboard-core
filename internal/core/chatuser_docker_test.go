package core

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
)

// Where chats run as another user than Switchboard (a root install: the sb-chat user), git
// in a project's copies runs as that user, and the upstream copies stay Switchboard's own.
// Git refuses a repository of another user's ("dubious ownership"), so every script that
// reads the upstream copy has to say it may: the base's fetch (a project's base then never
// reached a new upstream commit), the retention's look for accepted work (answered OUT for
// everything merged upstream) and a machine's seed.
func TestGitReadsTheUpstreamCopyOfAnotherUser(t *testing.T) {
	e, p, _, _, _, _ := baseProject(t)
	ctx := context.Background()
	if err := e.ensureBase(ctx, p); err != nil {
		t.Fatal(err)
	}
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	// the copies become another user's (as root in a container: this test isn't root), and
	// chats run as that user
	const other = 54321
	repos, up := e.reposDir(p.ID), e.upstreamPath(p.ID, "app")
	t.Cleanup(func() { _ = RemoveTree(repos, image) })
	if out, err := testDocker(t, "run", "--rm", "--pull=never", "--network", "none", "--user", "0:0", "-v", repos+":/x", image,
		"chown", "-R", "54321:54321", "/x"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if fi, err := os.Lstat(repos); err != nil || int(fi.Sys().(*syscall.Stat_t).Uid) != other {
		t.Skip("skipped: this Docker's root isn't the computer's (rootless, or user namespaces): the copies can't be made another user's")
	}
	SetChatUser(other, other)
	t.Cleanup(func() { SetChatUser(os.Getuid(), os.Getgid()) })
	if err := writeMarker(repos+".owner", Owner{other, other}); err != nil {
		t.Fatal(err)
	}
	if o := projectOwner(repos); o.UID != other {
		t.Fatalf("the project's git runs as %v, want the other user", o)
	}
	tip := commitOn(t, up, "main", "main", "later.txt") // (upstream moved on; the copies don't have it)

	// the base: moved to the upstream commit, which only a fetch from the upstream copy has
	out, err := e.onBase(ctx, p, "app", "ensure", "main", tip)
	if err != nil || out != "BASE "+tip {
		t.Errorf("the base from the upstream copy: %q %v, want BASE %s", out, err, tip)
	}
	// retention: a commit on an upstream branch is accepted
	later := commitOn(t, up, "main", "main", "latest.txt")
	out, err = GitContainer(ctx, image, repos, false, e.upstreamDir(p.ID), "/up:ro", acceptedScript, "app", later)
	if err != nil || strings.TrimSpace(out) != "IN" {
		t.Errorf("a commit on the upstream copy's branch: %q %v, want IN", out, err)
	}
	// a machine's seed: the upstream copy's tips, taken into the copy
	out, err = GitContainerMounts(ctx, image, repos, true, []string{up + ":/up:ro"}, MachineSeedScript, "app")
	if err != nil || !strings.Contains(out, later) {
		t.Errorf("the seed from the upstream copy: %q %v, want %s among its tips", out, err, later)
	}
}
