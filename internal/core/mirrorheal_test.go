package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type healRig struct {
	t      *testing.T
	e      *Engine
	p      *store.Project
	fake   *fakeDockerCtl
	remote string
	mirror string
	work   string // a checkout to commit from
}

// newHealRig is a project with one repository, app, whose mirror is made. The git containers'
// scripts run on this host (fakedocker_test.go).
func newHealRig(t *testing.T) *healRig {
	t.Helper()
	fake := installFakeDocker(t)
	t.Setenv("FAKE_DOCKER_SCRIPTS", "1")
	return makeHealRig(t, fake)
}

func makeHealRig(t *testing.T, fake *fakeDockerCtl) *healRig {
	t.Helper()
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := seedRepo(t.TempDir(), remote, "app"); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	h := &healRig{t: t, e: e, p: p, fake: fake, remote: remote, mirror: e.mirrorPath(p.ID, "app"), work: filepath.Join(t.TempDir(), "w")}
	h.ensure()
	mustGit(t, "", "clone", "-q", remote, h.work)
	return h
}

func (h *healRig) ensure() {
	h.t.Helper()
	if err := h.e.ensureMirrors(h.t.Context(), h.p); err != nil {
		h.t.Fatal(err)
	}
}

// commit makes a commit on the checkout and puts it on ref of dst; it returns its id.
func (h *healRig) commit(name, dst, ref string) string {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.work, name), []byte(name+"\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
	mustGit(h.t, h.work, "add", "-A")
	mustGit(h.t, h.work, "commit", "-qm", name)
	mustGit(h.t, h.work, "push", "-q", dst, "HEAD:"+ref)
	return mustGit(h.t, h.work, "rev-parse", "HEAD")
}

func (h *healRig) record(sha string) { _ = h.e.st.SetSetting(baseKey(h.p, "app"), sha) }

// chat is a chat of the project that published sha.
func (h *healRig) chat(branch, sha string) *store.Thread {
	h.t.Helper()
	th := &store.Thread{ProjectID: h.p.ID, Kind: "sub", Branch: branch}
	if err := h.e.st.CreateThread(th); err != nil {
		h.t.Fatal(err)
	}
	h.e.published(th, map[string]string{"app": sha})
	return th
}

// breakObjects cuts every object file of the mirror short.
func (h *healRig) breakObjects() {
	h.t.Helper()
	n := 0
	_ = filepath.WalkDir(filepath.Join(h.mirror, "objects"), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasSuffix(p, ".idx") {
			_ = os.Chmod(p, 0o644)
			if err := os.Truncate(p, 10); err != nil {
				h.t.Fatal(err)
			}
			n++
		}
		return nil
	})
	if n == 0 {
		h.t.Fatal("no objects to break")
	}
}

func (h *healRig) sound() {
	h.t.Helper()
	if out, err := exec.Command("git", "-C", h.mirror, "fsck", "--full", "--no-dangling").CombinedOutput(); err != nil {
		h.t.Errorf("fsck: %s", out)
	}
	clone := filepath.Join(h.t.TempDir(), "c")
	mustGit(h.t, "", "clone", "-q", h.mirror, clone)
	if _, err := os.Stat(filepath.Join(clone, "README.md")); err != nil {
		h.t.Error("a clone of it has no files")
	}
	if s := h.e.MirrorStates(h.p)["app"]; s.State != "ok" {
		h.t.Errorf("state %+v", s)
	}
}

func (h *healRig) removed() []string {
	ents, _ := filepath.Glob(filepath.Join(h.e.removedDir(h.p.ID), "app.git*"))
	return ents
}

func inode(t *testing.T, p string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

func TestMissingMirrorIsMadeAgain(t *testing.T) {
	h := newHealRig(t)
	base := mustGit(t, h.remote, "rev-parse", "main")
	h.record(base) // (upstream has it: nothing is lost)
	if err := os.RemoveAll(h.mirror); err != nil {
		t.Fatal(err)
	}
	if s := h.e.MirrorStates(h.p)["app"]; s.State != "missing" {
		t.Errorf("before: %+v", s)
	}
	h.ensure()
	h.sound()
	if got := mustGit(t, h.mirror, "rev-parse", "refs/heads/"+mainBranch); got != base {
		t.Errorf("sb/main %s", got)
	}
}

// A mirror whose HEAD is damaged is repaired where it is (chats have it mounted), its
// branches as they were.
func TestDamagedHeadIsRepairedInPlace(t *testing.T) {
	for name, break_ := range map[string]func(head string) error{
		"gone":         os.Remove,
		"garbage":      func(p string) error { return os.WriteFile(p, []byte("\x00\x00"), 0o644) },
		"empty":        func(p string) error { return os.WriteFile(p, nil, 0o644) },
		"other branch": func(p string) error { return os.WriteFile(p, []byte("ref: refs/heads/none\n"), 0o644) },
		"a directory":  func(p string) error { return errors.Join(os.Remove(p), os.Mkdir(p, 0o755)) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHealRig(t)
			mine := h.commit("mine", h.mirror, "refs/heads/sb/t1")
			h.chat("sb/t1", mine)
			h.record(mine)
			mustGit(t, h.mirror, "update-ref", "refs/heads/"+mainBranch, mine)
			was := inode(t, h.mirror)
			if err := break_(filepath.Join(h.mirror, "HEAD")); err != nil {
				t.Fatal(err)
			}
			h.ensure()
			h.sound()
			if got := ReadHead(h.mirror); got != "refs/heads/main" {
				t.Errorf("HEAD %q", got)
			}
			for _, b := range []string{"sb/t1", mainBranch} {
				if got := mustGit(t, h.mirror, "rev-parse", b); got != mine {
					t.Errorf("%s: %s", b, got)
				}
			}
			if !os.SameFile(was, inode(t, h.mirror)) || len(h.removed()) > 0 {
				t.Error("it was replaced")
			}
		})
	}
}

// Objects gone bad come back from the upstream copy, sb/main on its recorded tip.
func TestDamagedObjectsComeBackFromUpstream(t *testing.T) {
	h := newHealRig(t)
	base := mustGit(t, h.remote, "rev-parse", "main")
	h.record(base)
	mustGit(t, h.mirror, "update-ref", "refs/heads/"+mainBranch, base)
	h.breakObjects()
	h.ensure()
	h.sound()
	if got := mustGit(t, h.mirror, "rev-parse", "refs/heads/"+mainBranch); got != base {
		t.Errorf("sb/main %s", got)
	}
	// the objects gone altogether: the same
	if err := os.RemoveAll(filepath.Join(h.mirror, "objects")); err != nil {
		t.Fatal(err)
	}
	h.ensure()
	h.sound()
}

// A chat's branch whose own commits are intact survives damage to what upstream has.
func TestAgentsBranchSurvivesARepair(t *testing.T) {
	h := newHealRig(t)
	pack, _ := filepath.Glob(filepath.Join(h.mirror, "objects", "pack", "*.pack"))
	mine := h.commit("mine", h.mirror, "refs/heads/sb/t1")
	h.chat("sb/t1", mine)
	loose := 0
	for _, p := range pack {
		_ = os.Chmod(p, 0o644)
		_ = os.Truncate(p, 20)
	}
	if len(pack) == 0 { // (cloned as loose objects: break upstream's commit)
		sha := mustGit(t, h.remote, "rev-parse", "main")
		f := filepath.Join(h.mirror, "objects", sha[:2], sha[2:])
		_ = os.Chmod(f, 0o644)
		if err := os.WriteFile(f, []byte("bad"), 0o644); err != nil {
			t.Fatal(err)
		}
		loose++
	}
	h.e.mirrorSuspect.Store(mirrorKey(h.p.ID, "app"), true)
	h.ensure()
	h.sound()
	if got := mustGit(t, h.mirror, "rev-parse", "sb/t1"); got != mine {
		t.Errorf("sb/t1 %s (%d loose)", got, loose)
	}
}

// Accepted work that only the damaged mirror had: the start fails and says so, and nothing is
// replaced.
func TestRepairThatWouldLoseWorkIsRefused(t *testing.T) {
	for _, gone := range []bool{false, true} {
		h := newHealRig(t)
		ahead := h.commit("accepted", h.mirror, "refs/heads/"+mainBranch)
		h.record(ahead)
		if gone {
			if err := os.RemoveAll(h.mirror); err != nil {
				t.Fatal(err)
			}
		} else {
			h.breakObjects()
		}
		for range 2 {
			err := h.e.ensureMirrors(t.Context(), h.p)
			if err == nil || !strings.Contains(err.Error(), "sb/main ("+ahead[:10]) || !strings.Contains(err.Error(), "losing work") {
				t.Fatalf("gone %v: %v", gone, err)
			}
		}
		if len(h.removed()) > 0 || exists(h.mirror) == gone {
			t.Error("the mirror was replaced")
		}
		if s := h.e.MirrorStates(h.p)["app"]; s.State == "ok" || s.Message == "" {
			t.Errorf("state %+v", s)
		}
		// the work turns up on the remote: the next start goes ahead
		mustGit(t, h.work, "push", "-q", h.remote, "HEAD:refs/heads/main")
		h.e.refreshUpstream(t.Context(), h.p, "")
		h.ensure()
		h.sound()
		if got := mustGit(t, h.mirror, "rev-parse", "refs/heads/"+mainBranch); got != ahead {
			t.Errorf("sb/main %s", got)
		}
	}
}

// Beyond repair in place: made anew with the old one kept, but not while a chat has it mounted.
func TestMirrorBeyondRepairIsReplaced(t *testing.T) {
	h := newHealRig(t)
	base := mustGit(t, h.remote, "rev-parse", "main")
	h.chat("sb/t1", base)
	newer := h.commit("newer", h.mirror, "refs/heads/sb/t1") // (published, its report not here yet)
	t.Setenv("FAKE_DOCKER_BEYOND_REPAIR", "1")
	_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
	h.fake.update(func(s *fakeState) {
		s.Boxes = append(s.Boxes, fakeBox{ID: "aaaaaaaaaaaa", Name: "chat", State: "running", Labels: map[string]string{"switchboard": "1"},
			Mounts: []fakeMount{{Source: h.mirror, Destination: "/sb/repos/app.git"}}})
	})
	mirrorFreeWait = 0
	if err := h.e.ensureMirrors(t.Context(), h.p); err == nil || !strings.Contains(err.Error(), "running chats") {
		t.Fatalf("mounted: %v", err)
	}
	if len(h.removed()) > 0 {
		t.Fatal("it was moved from under a chat")
	}
	h.fake.update(func(s *fakeState) { s.Boxes = nil })
	h.ensure()
	h.sound()
	if len(h.removed()) != 1 {
		t.Errorf("kept: %v", h.removed())
	}
	if s := h.e.MirrorStates(h.p)["app"]; !strings.Contains(s.Message, "sb/t1 ("+newer[:10]) || mustGit(t, h.mirror, "rev-parse", "sb/t1") != base {
		t.Errorf("a branch went back without a word: %+v", s)
	}
	first := h.removed()[0]
	for range 3 { // (an agent could go on)
		_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
		h.ensure()
	}
	if kept := h.removed(); len(kept) != 2 || kept[0] != first {
		t.Errorf("kept: %v", kept)
	}
}

// Three chats starting together over a missing or damaged mirror: one seeds or repairs it, the
// others wait for that and find it whole.
func TestConcurrentStartsHealOnce(t *testing.T) {
	for _, missing := range []bool{true, false} {
		h := newHealRig(t)
		if missing {
			_ = os.RemoveAll(h.mirror)
		} else {
			_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
		}
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				if err := h.e.ensureMirrors(t.Context(), h.p); err != nil {
					t.Error(err)
				}
				if out, err := exec.Command("git", "clone", "-q", h.mirror, filepath.Join(t.TempDir(), "c")).CombinedOutput(); err != nil {
					t.Errorf("clone: %s", out)
				}
			})
		}
		wg.Wait()
		repairs := 0
		for _, c := range h.fake.state().Calls {
			if strings.HasPrefix(c, "script app main") {
				repairs++
			}
		}
		if want := map[bool]int{true: 0, false: 1}[missing]; repairs != want {
			t.Errorf("missing %v: %d repairs, want %d", missing, repairs, want)
		}
		if len(h.removed()) > 0 {
			t.Error("one start took another's mirror for a damaged one")
		}
		h.sound()
	}
}

// A sound mirror is looked at once, and again only when it changed.
func TestSoundMirrorIsNotCheckedAgain(t *testing.T) {
	h := newHealRig(t)
	checks := func() (n int) {
		for _, c := range h.fake.state().Calls {
			if strings.HasPrefix(c, "script look") {
				n++
			}
		}
		return n
	}
	h.ensure()
	if n := checks(); n != 0 {
		t.Errorf("one just made was looked at %d times", n)
	}
	h.commit("mine", h.mirror, "refs/heads/sb/t1")
	h.ensure()
	h.ensure()
	if n := checks(); n != 1 {
		t.Errorf("looked at %d times after one change", n)
	}
}

// Host git never runs in a mirror: what an agent plants there (hooks, a config that names
// commands) isn't run, and a repair leaves neither.
func TestRepairRunsNothingPlanted(t *testing.T) {
	h := newHealRig(t)
	proof := filepath.Join(t.TempDir(), "ran")
	for _, hook := range []string{"reference-transaction", "post-update", "pre-receive"} {
		if err := os.MkdirAll(filepath.Join(h.mirror, "hooks"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.mirror, "hooks", hook), []byte("#!/bin/sh\ntouch "+proof+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := os.OpenFile(filepath.Join(h.mirror, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cfg.WriteString("[core]\n\tfsmonitor = touch " + proof + "\n\talternateRefsCommand = touch " + proof + "\n[uploadpack]\n\tpackObjectsHook = touch " + proof + "\n")
	cfg.Close()
	real, _ := exec.LookPath("git")
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	// (a git started by the server has its working directory in its arguments or as its own; the scripts' are run by sh in a TMPDIR of theirs)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n[ -n \"$GIT_GRAFT_FILE\" ] || echo \"$PWD $*\" >> "+calls+"\nexec "+real+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
	h.ensure()
	if exists(proof) {
		t.Error("something planted ran")
	}
	b, _ := os.ReadFile(calls)
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.Contains(line, h.mirror) {
			t.Errorf("host git in the mirror: %s", line)
		}
	}
	if len(b) == 0 {
		t.Error("the git calls weren't seen")
	}
	if c, _ := os.ReadFile(filepath.Join(h.mirror, "config")); strings.Contains(string(c), "touch") || exists(filepath.Join(h.mirror, "hooks")) {
		t.Errorf("left: %s", c)
	}
	h.sound()
}

// A repository with no commits, before and after its first chat published.
func TestEmptyRepositoryIsSound(t *testing.T) {
	installFakeDocker(t)
	t.Setenv("FAKE_DOCKER_SCRIPTS", "1")
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "empty.git")
	mustGit(t, "", "init", "-q", "--bare", "-b", "main", remote)
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	_ = e.st.CreateProject(p)
	look := func() {
		t.Helper()
		if err := e.ensureMirrors(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		if bad, err := e.checkMirrors(t.Context(), p, true, []string{"app"}); err != nil || len(bad) > 0 {
			t.Fatalf("%v %v", bad, err)
		}
	}
	look()
	w := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "init", "-q", w)
	mustGit(t, w, "commit", "-q", "--allow-empty", "-m", "first")
	mustGit(t, w, "push", "-q", e.mirrorPath(p.ID, "app"), "HEAD:refs/heads/sb/t1")
	look()
}

func TestResyncRepo(t *testing.T) {
	h := newHealRig(t)
	if s, err := h.e.ResyncRepo(t.Context(), h.p.ID, "app"); err != nil || s.State != "ok" {
		t.Fatalf("a sound one: %+v %v", s, err)
	}
	// a blob only a thorough look finds
	blob := mustGit(t, h.mirror, "rev-parse", "main:README.md")
	h.breakObjects()
	s, err := h.e.ResyncRepo(t.Context(), h.p.ID, "app")
	if err != nil || s.State != "ok" || !strings.Contains(s.Message, "repaired") {
		t.Fatalf("%+v %v", s, err)
	}
	mustGit(t, h.mirror, "cat-file", "-p", blob)
	h.sound()
	if _, err := h.e.ResyncRepo(t.Context(), h.p.ID, "nope"); err == nil {
		t.Error("a repository the project doesn't have")
	}
	h.record(h.commit("accepted", h.mirror, "refs/heads/"+mainBranch))
	h.breakObjects()
	if _, err := h.e.ResyncRepo(t.Context(), h.p.ID, "app"); err == nil || !strings.Contains(err.Error(), "losing work") {
		t.Errorf("one that would lose work: %v", err)
	}
}

// A machine asking for the branches of a mirror that's gone is told so: an empty list would
// have its chats start without the repository.
func TestBundleOfADamagedMirrorIsRefused(t *testing.T) {
	h := newHealRig(t)
	_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
	rec := httptest.NewRecorder()
	h.e.serveBundle(rec, httptest.NewRequest("GET", "/", nil), h.p, "app", nil, false)
	if rec.Code != 409 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// A clone git refused: one more start, after a thorough look at the mirror; then an error.
func TestSetupFailedRepairsAndRetriesOnce(t *testing.T) {
	h := newHealRig(t)
	th := h.chat("sb/t1", mustGit(t, h.remote, "rev-parse", "main"))
	key := mirrorKey(h.p.ID, "app")
	fail := func() *store.Thread {
		rt, err := h.e.runtime(th.ID)
		if err != nil {
			t.Fatal(err)
		}
		f := setupFailure{Total: 1, Failed: []repoFailure{{Name: "app", Source: "/sb/repos/app.git", Message: "exit code 128"}}}
		if again := h.e.endFailedSetup(rt, f); (again != nil) != (func() bool { _, ok := h.e.mirrorSuspect.Load(key); return ok })() {
			t.Error("a new start without a look at the mirror")
		}
		cur, _ := h.e.st.Thread(th.ID)
		return cur
	}
	if cur := fail(); cur.Status == "error" {
		t.Error("failed at once")
	}
	h.ensure() // (the new start's look)
	if cur := fail(); cur.Status != "error" {
		t.Errorf("tried a third time: %s", cur.Status)
	}
	evs, _ := h.e.st.RecentEvents(th.ID, []string{"error"}, 5)
	if len(evs) != 1 || !json.Valid(evs[0].Payload) {
		t.Errorf("%d errors", len(evs))
	}
}

// The scripts in the real container, on the image's git.
func TestMirrorHealInDocker(t *testing.T) {
	needDocker(t)
	h := makeHealRig(t, nil)
	if _, _, err := h.e.EnsureBaseImage(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	mine := h.commit("mine", h.mirror, "refs/heads/sb/t1")
	h.chat("sb/t1", mine)
	h.ensure()
	h.sound()
	_ = os.Remove(filepath.Join(h.mirror, "HEAD"))
	h.ensure()
	h.sound()
	if got := mustGit(t, h.mirror, "rev-parse", "sb/t1"); got != mine {
		t.Errorf("sb/t1 %s", got)
	}
	h.breakObjects()
	if err := h.e.ensureMirrors(t.Context(), h.p); err == nil || !strings.Contains(err.Error(), "sb/t1") {
		t.Errorf("sb/t1's commits are gone: %v", err)
	}
	mustGit(t, h.work, "push", "-q", h.remote, "HEAD:refs/heads/kept")
	h.e.refreshUpstream(t.Context(), h.p, "")
	h.ensure()
	h.sound()
}
