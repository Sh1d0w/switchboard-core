package core

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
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
	t.Cleanup(func() {
		if err := RemoveTree(repos, image); err != nil {
			t.Errorf("removing the other user's copies: %v", err)
		}
	})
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
	// retention: a tip git can't read holds the chat — a check that can't run must not free it
	bogus := strings.Repeat("0", 39) + "1"
	out, err = GitContainer(ctx, image, repos, false, e.upstreamDir(p.ID), "/up:ro", acceptedScript, "app", bogus)
	if err != nil || strings.TrimSpace(out) != "OUT" {
		t.Errorf("a tip git can't read: %q %v, want OUT", out, err)
	}
	// a machine's seed: the upstream copy's tips, taken into the copy
	out, err = GitContainerMounts(ctx, image, repos, true, []string{up + ":/up:ro"}, MachineSeedScript, "app")
	if err != nil || !strings.Contains(out, later) {
		t.Errorf("the seed from the upstream copy: %q %v, want %s among its tips", out, err, later)
	}
}

// Before a project's files are handed over, another chat's container that runs as another
// user holds the hand-over off and is left alone; the starting chat's own is removed first.
func TestStartingChatsOlderContainerGoesBeforeTheHandOver(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	ctx := context.Background()
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	me, target := procOwner(), Owner{54321, 54321}
	run := func(thread, project string, o Owner) string {
		t.Helper()
		id, err := testDocker(t, "run", "-d", "--pull=never", "--network", "none", "--user", me.RunAs(),
			"--label", "switchboard=1", "--label", "switchboard.thread="+thread, "--label", "switchboard.project="+project,
			"--label", "switchboard.host="+e.hostLabel(), "--label", "switchboard.user="+o.Flag(), image, "sleep", "600")
		if err != nil {
			t.Fatal(err)
		}
		id = strings.TrimSpace(id)
		t.Cleanup(func() { _, _ = testDocker(t, "rm", "-f", id) })
		return id
	}
	up := func(id string) bool {
		out, _ := testDocker(t, "ps", "-q", "--no-trunc", "--filter", "id="+id)
		return strings.TrimSpace(out) != ""
	}
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	sfx := strings.ReplaceAll(e.instance, "-", "")[:8] // (thread ids no other test's containers have)
	own, other, fresh := "own"+sfx, "oth"+sfx, "new"+sfx
	ownBox, otherBox, newBox := run(own, p.ID, me), run(other, p.ID, me), run(fresh, p.ID, target)

	// another chat's older container: the project is busy, and nothing is removed
	busy, err := projectRunsOther(ctx, e.hostLabel(), e.cfg.DataDir, p.ID, own, target)
	if err != nil || !busy {
		t.Fatalf("with another chat's older container up: %v %v, want busy", busy, err)
	}
	if err := retireOlder(ctx, e.hostLabel(), e.cfg.DataDir, fresh, target); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"the starting chat's own": ownBox, "another chat's": otherBox, "one that runs as the chats' user": newBox} {
		if !up(id) {
			t.Fatalf("%s container was removed", name)
		}
	}
	// only its own: not busy, and it goes
	if _, err := testDocker(t, "rm", "-f", otherBox); err != nil {
		t.Fatal(err)
	}
	if busy, err := projectRunsOther(ctx, e.hostLabel(), e.cfg.DataDir, p.ID, own, target); err != nil || busy {
		t.Fatalf("with only its own older container up: %v %v, want not busy", busy, err)
	}
	if !up(ownBox) {
		t.Fatal("asking whether the project is busy removed a container")
	}
	if err := retireOlder(ctx, e.hostLabel(), e.cfg.DataDir, own, target); err != nil {
		t.Fatal(err)
	}
	if up(ownBox) {
		t.Fatal("the starting chat's older container is still up")
	}
	if !up(newBox) {
		t.Fatalf("a container of the chats' user (%s) was removed", target.Flag())
	}
}
