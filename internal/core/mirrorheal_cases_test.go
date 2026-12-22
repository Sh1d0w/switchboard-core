package core

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// healRigOn is newHealRig with the remote changed first.
func healRigOn(t *testing.T, branch string, prep func(remote string)) *healRig {
	t.Helper()
	fake := installFakeDocker(t)
	t.Setenv("FAKE_DOCKER_SCRIPTS", "1")
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := seedRepo(t.TempDir(), remote, "app"); err != nil {
		t.Fatal(err)
	}
	prep(remote)
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	h := &healRig{t: t, e: e, p: p, fake: fake, remote: remote, mirror: e.mirrorPath(p.ID, "app"), work: filepath.Join(t.TempDir(), "w")}
	h.ensure()
	mustGit(t, "", "clone", "-q", "-b", branch, remote, h.work)
	return h
}

func (h *healRig) repairs() (n int) {
	for _, c := range h.fake.state().Calls {
		if strings.HasPrefix(c, "script app ") {
			n++
		}
	}
	return n
}

func (h *healRig) upstream() string { return h.e.upstreamPath(h.p.ID, "app") }

// newerUpstream is a commit on the remote and in the upstream copy, its objects loose; it
// answers one of its files' object there.
func (h *healRig) newerUpstream() string {
	h.t.Helper()
	h.commit("newer", h.remote, "refs/heads/main")
	upstreamFetched.Delete(h.upstream())
	h.e.refreshUpstream(h.t.Context(), h.p, "")
	id := mustGit(h.t, h.upstream(), "rev-parse", "main:newer")
	return filepath.Join(h.upstream(), "objects", id[:2], id[2:])
}

func flipBytes(t *testing.T, p string) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 2; i < len(b); i++ {
		b[i] ^= 0xff
	}
	_ = os.Chmod(p, 0o644)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A link an agent planted in one mirror leads a repair to no other one.
func TestRepairFollowsNoLinks(t *testing.T) {
	h := newHealRig(t)
	other := filepath.Join(filepath.Dir(h.mirror), "other.git")
	for _, plant := range [][2]string{
		{"sb-damaged", "../other.git/objects"}, {"objects/pack", "../../other.git/objects/pack"},
		{"refs/heads/sb", "../../../other.git/refs/heads"}, {"config.sb-new", "../other.git/config"}, {"objects", "../other.git/objects"}, {"HEAD", "../other.git/HEAD"},
	} {
		_ = os.RemoveAll(other)
		mustGit(t, "", "clone", "-q", "--bare", h.remote, other)
		listing := func() string {
			out, err := exec.Command("sh", "-c", `cd "$1" && find . -type f -exec sha256sum {} + | sort`, "sh", other).CombinedOutput()
			if err != nil {
				t.Fatal(err)
			}
			return string(out)
		}
		before := listing()
		_ = os.RemoveAll(filepath.Join(h.mirror, plant[0]))
		if err := os.Symlink(plant[1], filepath.Join(h.mirror, plant[0])); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
		h.ensure()
		h.sound()
		if listing() != before {
			t.Errorf("%s: the other repository's mirror changed", plant[0])
		}
	}
	for _, c := range h.fake.state().Calls {
		if strings.Contains(c, h.e.reposDir(h.p.ID)+":/sb/repos ") {
			t.Errorf("a repair sees every mirror: %s", c)
		}
	}
}

// A remote whose HEAD names a branch it doesn't have isn't damage: its mirror is never
// replaced, nor is a start refused over it.
func TestRemoteHeadWithoutItsBranch(t *testing.T) {
	h := healRigOn(t, "develop", func(r string) {
		mustGit(t, r, "branch", "-m", "main", "develop")
		mustGit(t, r, "symbolic-ref", "HEAD", "refs/heads/master")
	})
	work := h.commit("work", h.mirror, "refs/heads/sb/t1")
	h.chat("sb/t1", work)
	h.ensure()
	mustGit(t, h.work, "push", "-q", h.mirror, "HEAD:refs/heads/sb/t2")
	h.ensure()
	if n := h.repairs(); n != 0 || len(h.removed()) != 0 {
		t.Errorf("%d repairs, removed %v", n, h.removed())
	}
	// a mirror from before, its HEAD as the remote's
	mustGit(t, h.mirror, "symbolic-ref", "HEAD", "refs/heads/master")
	h.ensure()
	h.sound()
	if got := mustGit(t, h.mirror, "rev-parse", "HEAD", "sb/t1"); got != mustGit(t, h.remote, "rev-parse", "develop")+"\n"+work {
		t.Errorf("HEAD, sb/t1: %s", got)
	}
	if len(h.removed()) != 0 {
		t.Error("it was replaced")
	}
	if s, err := h.e.ResyncRepo(t.Context(), h.p.ID, "app"); err != nil || len(s.Problems) > 0 {
		t.Errorf("%+v %v", s, err)
	}
}

func TestAnyDefaultBranchNameIsWhole(t *testing.T) {
	h := healRigOn(t, "dev+next", func(r string) { mustGit(t, r, "branch", "-m", "main", "dev+next") })
	h.ensure()
	if s := h.e.MirrorStates(h.p)["app"]; s.State != "ok" || h.repairs() != 0 {
		t.Errorf("%+v, %d repairs", s, h.repairs())
	}
	for _, bad := range []string{"", "refs/heads/main", "ref: refs/heads/", "ref: refs/heads/a b", "ref: refs/tags/x"} {
		_ = os.WriteFile(filepath.Join(h.mirror, "HEAD"), []byte(bad+"\n"), 0o644)
		if mirrorWhole(h.mirror) {
			t.Errorf("%q is a HEAD", bad)
		}
	}
}

// The upstream copy is read too when a clone failed, and on Resync: a chat's checkout needs both.
func TestDamagedUpstreamCopyIsClonedAgain(t *testing.T) {
	for name, harm := range map[string]func(h *healRig){
		"alone":              func(*healRig) {},
		"and the mirror":     func(h *healRig) { _ = os.Remove(filepath.Join(h.mirror, "HEAD")) },
		"the mirror is gone": func(h *healRig) { _ = os.RemoveAll(h.mirror) },
	} {
		h := newHealRig(t)
		flipBytes(t, h.newerUpstream()) // (a file's bytes: every commit and tree is still there)
		harm(h)
		s, err := h.e.ResyncRepo(t.Context(), h.p.ID, "app")
		if err != nil || s.State != "ok" || len(s.Problems) > 0 || !strings.Contains(s.Message, "cloned again") {
			t.Errorf("%s: %+v %v", name, s, err)
		}
		mustGit(t, h.upstream(), "fsck", "--full")
		h.sound()
		if len(h.removed()) > 0 {
			t.Errorf("%s: a mirror was replaced", name)
		}
	}
	// out of reach: said, and a sound mirror stays in use
	h := newHealRig(t)
	flipBytes(t, h.newerUpstream())
	_ = os.Rename(h.remote, h.remote+".away")
	s, err := h.e.ResyncRepo(t.Context(), h.p.ID, "app")
	if err != nil || s.State != "ok" || !strings.Contains(strings.Join(s.Problems, "\n"), "cloning it again failed") {
		t.Errorf("%+v %v", s, err)
	}
	h.sound()
}

// A chat stopped, or deleted, while its start is tried again after a failed clone stays so.
func TestStopHoldsDuringTheRetry(t *testing.T) {
	for _, before := range []bool{false, true} {
		h := newHealRig(t)
		th := h.chat("sb/t1", mustGit(t, h.remote, "rev-parse", "main"))
		h.e.setStatus(th, "starting")
		rt, err := h.e.runtime(th.ID)
		if err != nil {
			t.Fatal(err)
		}
		stop := func() {
			if err := h.e.Stop(th.ID, false); err != nil {
				t.Fatal(err)
			}
		}
		if before {
			stop() // (as the runner's report was on its way)
		}
		again := h.e.endFailedSetup(rt, setupFailure{Total: 1, Failed: []repoFailure{{Name: "app", Message: "exit code 128"}}})
		if (again == nil) != before {
			t.Fatalf("stopped before %v: a second start %v", before, again != nil)
		}
		if !before {
			stop()
			again()
		}
		if cur, _ := h.e.st.Thread(th.ID); cur.Status != "stopped" || h.e.liveRuntime(th.ID) != nil {
			t.Errorf("stopped before %v: %s", before, cur.Status)
		}
	}
}

// A start that waits for another one's repair ends with its own chat.
func TestWaitForARepairCanBeGivenUp(t *testing.T) {
	for _, key := range []string{"make-mirrors:", "base:"} {
		h := newHealRig(t)
		_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
		l := h.e.lock(key + h.p.ID)
		l.Lock()
		ctx, cancel := context.WithCancelCause(t.Context())
		done := make(chan error, 1)
		go func() { done <- h.e.ensureMirrors(ctx, h.p) }()
		cancel(errStartGivenUp)
		select {
		case err := <-done:
			if !errors.Is(err, errStartGivenUp) {
				t.Errorf("%s %v", key, err)
			}
		case <-time.After(20 * time.Second):
			t.Errorf("%s it still waits", key)
		}
		l.Unlock()
		h.ensure()
		h.sound()
	}
}

// git killed, as for lack of memory, says nothing about the mirror: nothing is replaced, no
// work is called lost.
func TestKilledGitIsNotDamage(t *testing.T) {
	h := newHealRig(t)
	h.record(h.commit("accepted", h.mirror, "refs/heads/"+mainBranch))
	real, _ := exec.LookPath("git")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\ncase \"$PWD $*\" in *repos/app.git*'rev-list --objects'*) kill -9 $$ ;; esac\nexec "+real+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	for _, headGone := range []bool{false, true} {
		if headGone {
			_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
		}
		t.Setenv("PATH", bin+":"+path)
		_, err := h.e.ResyncRepo(t.Context(), h.p.ID, "app")
		t.Setenv("PATH", path)
		if err == nil || strings.Contains(err.Error(), "losing work") || len(h.removed()) > 0 {
			t.Errorf("HEAD gone %v: %v, removed %v", headGone, err, h.removed())
		}
	}
	h.ensure()
	h.sound()
}

// A chat's branch whose newest commit is gone goes back to its recorded one, and that's said.
func TestBranchThatWentBackIsNamed(t *testing.T) {
	h := newHealRig(t)
	base := mustGit(t, h.remote, "rev-parse", "main")
	h.chat("sb/t1", base)
	newer := h.commit("newer", h.mirror, "refs/heads/sb/t1")
	if err := os.Truncate(filepath.Join(h.mirror, "objects", newer[:2], newer[2:]), 0); err != nil {
		if err = os.Chmod(filepath.Join(h.mirror, "objects", newer[:2], newer[2:]), 0o644); err == nil {
			err = os.Truncate(filepath.Join(h.mirror, "objects", newer[:2], newer[2:]), 0)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	h.ensure()
	h.sound()
	if s := h.e.MirrorStates(h.p)["app"]; !strings.Contains(s.Message, "sb/t1 ("+newer[:10]) || mustGit(t, h.mirror, "rev-parse", "sb/t1") != base {
		t.Errorf("%+v", s)
	}
}

// A quick look at a mirror leaves the thorough one a failed clone asked for.
func TestQuickLookLeavesTheThoroughOne(t *testing.T) {
	h := newHealRig(t)
	h.e.mirrorSuspect.Store(mirrorKey(h.p.ID, "app"), true)
	for _, deep := range []bool{false, true} {
		if _, err := h.e.checkMirrors(t.Context(), h.p, deep, []string{"app"}); err != nil {
			t.Fatal(err)
		}
		if _, still := h.e.mirrorSuspect.Load(mirrorKey(h.p.ID, "app")); still == deep {
			t.Errorf("deep %v: asked for %v", deep, still)
		}
	}
}

// What's known of a mirror goes with its repository; one no chat needed yet isn't missing.
func TestMirrorStatesFollowTheProject(t *testing.T) {
	h := newHealRig(t)
	h.record(h.commit("accepted", h.mirror, "refs/heads/"+mainBranch))
	h.breakObjects()
	if err := h.e.ensureMirrors(t.Context(), h.p); err == nil {
		t.Fatal("work would be lost")
	}
	p, _ := h.e.st.Project(h.p.ID)
	repos := p.Repos
	p.Repos = []store.Repo{{Name: "other", URL: h.remote}}
	_ = h.e.st.UpdateProject(p)
	h.e.sweepRemovedRepos(t.Context(), p)
	p.Repos = repos
	_ = h.e.st.UpdateProject(p)
	h.e.refreshOneUpstream(t.Context(), p, repos[0], "") // (as setting its branch does)
	if s := h.e.MirrorStates(p); len(s) != 0 {
		t.Errorf("%+v", s)
	}
	h.ensure()
	h.sound()
}

// Given up, a git container is removed before the caller goes on: it would write on beside the
// next one.
func TestGivenUpGitContainerIsRemoved(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image, _, err := e.EnsureBaseImage(context.Background(), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(2*time.Second, func() { cancel(errStartGivenUp) })
	before := time.Now()
	if _, err := GitContainer(ctx, image, dir, false, dir, "/in:ro", "sleep 120"); !errors.Is(err, errStartGivenUp) {
		t.Errorf("%v", err)
	}
	if d := time.Since(before); d > time.Minute {
		t.Errorf("it took %v", d)
	}
	out, err := testDocker(t, "ps", "-a", "--filter", "name=switchboard-git-", "--filter", "volume="+dir, "--format", "{{.Names}}")
	if err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("left behind: %s %v", out, err)
	}
}

// The runner reports a failed setup before its chat is ready, for the chat's own repositories.
func TestSetupFailedOnlyBeforeReady(t *testing.T) {
	h := newHealRig(t)
	th := h.chat("sb/t1", mustGit(t, h.remote, "rev-parse", "main"))
	own := h.e.ownFailures(th.ID, []repoFailure{{Name: "x"}, {Name: "app"}, {Name: "app"}})
	if len(own) != 1 || own[0].Name != "app" {
		t.Errorf("%+v", own)
	}
	rt, err := h.e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	post := func(body string) int { return ctlPost(rt, "/setup-failed", body) }
	if c := post(`{"failed":[{"name":"x"}],"total":1}`); c != 400 {
		t.Errorf("another project's repository: %d", c)
	}
	if c := ctlPost(rt, "/events", `[{"type":"runner","payload":{"state":"ready"}}]`); c >= 300 {
		t.Fatalf("ready: %d", c)
	}
	if c := post(`{"failed":[{"name":"app"}],"total":1}`); c != 409 {
		t.Errorf("after ready: %d", c)
	}
	h.e.bgWG.Wait()
	if cur, _ := h.e.st.Thread(th.ID); cur.Status == "error" {
		t.Error("a ready chat was failed")
	}
}
