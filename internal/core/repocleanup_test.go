package core

// What a repository's data does when it leaves a project (repocleanup.go): the mirror moves
// aside to projects/<id>/removed (kept: it may hold branches agents published but never
// pushed), the upstream copy and push staging are deleted, the settings recorded for it go
// with it — and a mirror a live container still mounts waits for that container. Drives the
// real PatchProject and startContainer paths with the fake Docker harness (it records every
// `docker run`'s mounts and answers `exec stat` with the real dev:inode).

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type removalFixture struct {
	e     *Engine
	fake  *fakeDockerCtl
	ctx   context.Context
	p     *store.Project
	model string
	urls  map[string]string
	other *store.Project // the second project, made on first use
	oth   *store.Thread  // its chat
}

// newRemovalFixture: a project with repos alpha, beta and gamma (real local remotes, so the
// mirrors and upstream copies are real), and the fake Docker in place.
func newRemovalFixture(t *testing.T) *removalFixture {
	t.Helper()
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	ctx := context.Background()
	// The base image exists (fake): the project has no bootstrap, so chats run on it.
	fake.update(func(s *fakeState) {
		s.Images = append(s.Images, fakeImage{Ref: e.images.BaseTag(), Labels: map[string]string{"switchboard": "1"}})
	})
	runner, err := filepath.Abs("../../runner")
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.RunnerDir = runner
	prov, err := e.st.CreateProvider("cleanup", "openai-compatible", "http://localhost:8000/v1", "cleanup-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SyncModels(prov.ID, []string{"m1"}, nil); err != nil {
		t.Fatal(err)
	}
	model := prov.ID + "/m1"
	urls := map[string]string{}
	var repos []store.Repo
	for _, n := range []string{"alpha", "beta", "gamma"} {
		remote := filepath.Join(t.TempDir(), n+".git")
		if err := seedRepo(t.TempDir(), remote, n); err != nil {
			t.Fatal(err)
		}
		urls[n] = remote
		repos = append(repos, store.Repo{Name: n, URL: remote})
	}
	p := &store.Project{Name: "cleanup", DefaultModel: model, Repos: repos}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	return &removalFixture{e: e, fake: fake, ctx: ctx, p: p, model: model, urls: urls}
}

// startChat: a chat of the fixture, its container started through the real path.
func (f *removalFixture) startChat(t *testing.T) *store.Thread {
	t.Helper()
	th := &store.Thread{ProjectID: f.p.ID, Kind: "chat", ModelID: f.model}
	if err := f.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	if err := f.e.startContainer(f.ctx, th.ID, false); err != nil {
		t.Fatal(err)
	}
	return th
}

// mountsOf: the container's recorded mounts, by destination.
func (f *removalFixture) mountsOf(t *testing.T, th *store.Thread) map[string]string {
	t.Helper()
	b := f.fake.box(chatContainerName(f.ctx, th.ID, f.e.hostLabel()))
	if b == nil {
		t.Fatalf("no container recorded for chat %s", th.ID)
	}
	m := map[string]string{}
	for _, mm := range b.Mounts {
		m[mm.Destination] = mm.Source
	}
	return m
}

// setRepoData: the mirror (with a branch a chat published and never pushed), the upstream copy
// (with a commit of its own, so the deleted directory is proven not merely moved) and the
// staging repository (borrowing objects from the upstream copy, as stageBranch builds it).
func (f *removalFixture) setRepoData(t *testing.T, name string) {
	t.Helper()
	e, p := f.e, f.p
	if err := e.ensureMirrors(t.Context(), p); err != nil { // also clones the upstream copy
		t.Fatal(err)
	}
	mirror := e.mirrorPath(p.ID, name)
	if !exists(mirror) {
		t.Fatalf("no mirror for %s", name)
	}
	// A branch the mirror holds and the remote does not: the only copy of it.
	if _, err := git(mirror, "branch", "-f", "sb/published", "HEAD"); err != nil {
		t.Fatal(err)
	}
	up := e.upstreamPath(p.ID, name)
	if !exists(up) {
		t.Fatalf("no upstream copy for %s", name)
	}
	// A commit the copy holds and the remote does not: proof the deleted directory is really
	// gone, not moved. (The copy is bare: no work tree for a commit, so the tree and commit
	// are made by hand and the ref written with update-ref.)
	tree, err := git(up, "mktree", "--missing")
	if err != nil {
		t.Fatal(err)
	}
	commit, err := git(up, "-c", "user.email=t@t", "-c", "user.name=t", "commit-tree", tree, "-m", "upstream-only")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := git(up, "update-ref", "refs/heads/upstream-only", commit); err != nil {
		t.Fatal(err)
	}
	st := e.stagePath(p.ID, name)
	if err := os.MkdirAll(filepath.Dir(st), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := git(filepath.Dir(st), "init", "--bare", "-q", st); err != nil {
		t.Fatal(err)
	}
	alt := filepath.Join(up, "objects") + "\n"
	if err := os.WriteFile(filepath.Join(st, "objects", "info", "alternates"), []byte(alt), 0o644); err != nil {
		t.Fatal(err)
	}
}

// setSettings: what guardRefs and followBase record for beta, plus another project's chat
// with the same repository name (its settings must survive the cleanup).
func (f *removalFixture) setSettings(t *testing.T) {
	t.Helper()
	e, p := f.e, f.p
	_ = e.st.SetSetting("base:"+p.ID+"/beta", "tip-beta")
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: f.model}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetSetting("tip:"+th.ID+"/beta", "abc123")
	_ = e.st.SetSetting("pin:"+th.ID+"/beta", "abc123")
	oth := f.otherThread(t)
	_ = e.st.SetSetting("tip:"+oth.ID+"/beta", "other-tip")
}

// otherProject: a second project, made once (its chats keep settings for the same repository
// name, which the cleanup must not touch).
func (f *removalFixture) otherProject(t *testing.T) *store.Project {
	t.Helper()
	if f.other != nil {
		return f.other
	}
	other := &store.Project{Name: "other"}
	if err := f.e.st.CreateProject(other); err != nil {
		t.Fatal(err)
	}
	f.other = other
	return other
}

func (f *removalFixture) otherThread(t *testing.T) *store.Thread {
	t.Helper()
	if f.oth != nil {
		return f.oth
	}
	oth := &store.Thread{ProjectID: f.otherProject(t).ID, Kind: "chat", ModelID: f.model}
	if err := f.e.st.CreateThread(oth); err != nil {
		t.Fatal(err)
	}
	f.oth = oth
	return oth
}

func (f *removalFixture) entries(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, en := range ents {
		out = append(out, en.Name())
	}
	return out
}

// TestRemovedReposCleanedOnSave: removing repos from the project cleans their data — the
// mirror moves aside with what it held, the upstream copy and staging go, the recorded
// settings go — and a chat started after the save sees none of them (spec, mirrors,
// /sb/upstream). With a live chat holding a mirror, that mirror waits for the chat.
func TestRemovedReposCleanedOnSave(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p

	chat1 := f.startChat(t) // mounts all three mirrors
	f.setRepoData(t, "beta")
	f.setRepoData(t, "gamma")
	f.setSettings(t)
	if got := e.st.Setting("base:" + p.ID + "/beta"); got != "tip-beta" {
		t.Fatalf("base setting not recorded: %q", got)
	}

	// The user removes beta and gamma in the picker and saves: the full reduced list goes
	// through the real PatchProject.
	reduced := []store.Repo{{Name: "alpha", URL: f.urls["alpha"]}}
	saved, err := e.PatchProject(f.ctx, p.ID, ProjectPatch{Repos: &reduced})
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Repos) != 1 || saved.Repos[0].Name != "alpha" {
		t.Fatalf("project kept %v after the removal", saved.Repos)
	}

	// The removed repos' upstream copies, staging and settings are gone at once — even while
	// chat1 still runs (that is the leak being fixed: /sb/upstream shows them to every chat).
	for _, n := range []string{"beta", "gamma"} {
		if exists(e.upstreamPath(p.ID, n)) {
			t.Errorf("removed repo %s: its upstream copy is still on disk", n)
		}
		if exists(e.stagePath(p.ID, n)) {
			t.Errorf("removed repo %s: its staging repository is still on disk", n)
		}
		if s := e.st.Setting("base:" + p.ID + "/" + n); s != "" {
			t.Errorf("removed repo %s: base setting survived: %q", n, s)
		}
		for _, th := range []string{"tip", "pin"} {
			if s := e.st.Setting(th + ":" + chat1.ID + "/" + n); s != "" {
				t.Errorf("removed repo %s: %s setting survived: %q", n, th, s)
			}
		}
	}
	// The other project's settings for the same name are untouched.
	oth := f.otherThread(t)
	if s := e.st.Setting("tip:" + oth.ID + "/beta"); s != "other-tip" {
		t.Errorf("the other project's tip was cleaned: %q", s)
	}

	// A chat started after the save: clean spec, clean mounts — each repository's mirror and
	// upstream copy mounted on its own, never the directories (a whole upstream mount would
	// keep showing the removed repositories' copies to a chat started before the deletion).
	chat2 := f.startChat(t)
	m2 := f.mountsOf(t, chat2)
	if _, ok := m2["/sb/repos/alpha.git"]; !ok {
		t.Errorf("chat2: no mount for the kept repo: %v", m2)
	}
	if _, ok := m2["/sb/upstream/alpha.git"]; !ok {
		t.Errorf("chat2: no upstream mount for the kept repo: %v", m2)
	}
	if _, ok := m2["/sb/upstream"]; ok {
		t.Error("chat2 mounts the upstream directory whole: every project repository's copy would be visible")
	}
	for _, n := range []string{"beta", "gamma"} {
		if _, ok := m2["/sb/repos/"+n+".git"]; ok {
			t.Errorf("chat2 mounts the removed repo %s", n)
		}
		if _, ok := m2["/sb/upstream/"+n+".git"]; ok {
			t.Errorf("chat2 mounts the removed repo %s's upstream copy", n)
		}
	}
	t2, err := e.st.Thread(chat2.ID)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := e.st.Project(t2.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	spec2, err := e.chatSpec(f.ctx, t2, p2)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec2.Repos) != 1 || spec2.Repos[0] != "alpha" {
		t.Errorf("chat2's spec still has the removed repos: %v", spec2.Repos)
	}

	// chat1's mirror waits while it runs; once it stops, the sweep moves it aside — with the
	// branch no one pushed.
	if !exists(e.mirrorPath(p.ID, "beta")) {
		t.Error("beta's mirror was moved while chat1 still mounted it")
	}
	e.StopContainer(chat1.ID)
	e.SweepRemovedRepos(f.ctx)
	for _, n := range []string{"beta", "gamma"} {
		if exists(e.mirrorPath(p.ID, n)) {
			t.Errorf("removed repo %s: its mirror survived the stop and the sweep", n)
		}
	}
	// The moved copies keep what they held: the branch no one pushed.
	for _, n := range []string{"beta", "gamma"} {
		moved := filepath.Join(e.removedDir(p.ID), n+".git")
		if !exists(moved) {
			t.Fatalf("removed repo %s: its mirror was not moved to the removed folder: %v", n, f.entries(e.removedDir(p.ID)))
		}
		out, err := git(moved, "rev-parse", "--verify", "sb/published")
		if err != nil || out == "" {
			t.Errorf("the moved mirror of %s lost the published branch: %v %q", n, err, out)
		}
	}
	// And nothing mounts the removed folder: no chat can see it.
	for _, b := range f.fake.state().Boxes {
		for _, m := range b.Mounts {
			if m.Source == e.removedDir(p.ID) {
				t.Errorf("a container mounts the removed folder")
			}
		}
	}
}

// TestRemovedReposSweepCleansLeftovers: leftovers of a removal done before there was a sweep
// (a damaged mirror copy, an upstream copy, staging, settings) are cleaned by the sweep the
// server runs at start — and another project's same-named repo's settings are not.
func TestRemovedReposSweepCleansLeftovers(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p

	f.setRepoData(t, "beta")
	f.setSettings(t)
	// A damaged copy of the removed repo, as ensureMirrors leaves one.
	damaged := e.mirrorPath(p.ID, "beta") + ".damaged-1734480000"
	if err := os.Rename(e.mirrorPath(p.ID, "beta"), damaged); err != nil {
		t.Fatal(err)
	}
	// The project no longer has beta: it was removed before this server ran. UpdateProject
	// writes every column, so the row is read back first and only the repos change.
	cur, err := e.st.Project(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur.Repos = []store.Repo{{Name: "alpha", URL: f.urls["alpha"]}}
	if err := e.st.UpdateProject(cur); err != nil {
		t.Fatal(err)
	}

	e.SweepRemovedRepos(f.ctx)

	if exists(damaged) {
		t.Error("the damaged copy survived the sweep")
	}
	if exists(e.mirrorPath(p.ID, "beta")) || exists(e.upstreamPath(p.ID, "beta")) || exists(e.stagePath(p.ID, "beta")) {
		t.Error("beta's data survived the sweep")
	}
	if s := e.st.Setting("base:" + p.ID + "/beta"); s != "" {
		t.Errorf("base setting survived: %q", s)
	}
	oth := f.otherThread(t)
	if s := e.st.Setting("tip:" + oth.ID + "/beta"); s != "other-tip" {
		t.Errorf("the other project's tip was cleaned: %q", s)
	}
	// The removed folder holds the damaged copy (and the healthy mirror setRepoData made),
	// moved aside.
	ents := f.entries(e.removedDir(p.ID))
	found := false
	for _, en := range ents {
		if en == "beta.git.damaged-1734480000" {
			found = true
		}
	}
	if !found {
		t.Errorf("the damaged copy was not moved to the removed folder: %v", ents)
	}
}

// TestRemovedReposImplicitRepoKept: a project with an empty repository list (the store always
// saves one) has one implicit repo named after the project; its mirror is not "removed" data
// and must survive a sweep.
func TestRemovedReposImplicitRepoKept(t *testing.T) {
	f := newRemovalFixture(t)
	e := f.e
	implicit := &store.Project{Name: "solo"}
	if err := e.st.CreateProject(implicit); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), implicit); err != nil {
		t.Fatal(err)
	}
	mirror := e.mirrorPath(implicit.ID, "solo")
	if !exists(mirror) {
		t.Fatal("the implicit repo's mirror was not built")
	}
	e.sweepRemovedRepos(f.ctx, implicit)
	if !exists(mirror) {
		t.Error("the implicit repo's mirror was swept")
	}
}

// removalNotices counts the coordinator's notices about removed repositories whose message
// contains one of the phrases: the head ("… left the project") and the move notice
// ("… removed folder").
func (f *removalFixture) removalNotices(t *testing.T, threadID string, phrases ...string) int {
	t.Helper()
	evs, err := f.e.st.RecentEvents(threadID, []string{"warning"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		s := string(ev.Payload)
		for _, ph := range phrases {
			if strings.Contains(s, ph) {
				n++
				break
			}
		}
	}
	return n
}

// TestRemovedReposWarningSaidOnce: the coordinator is told a repository left the project once,
// at the removal — not again on the sweeps that follow while a running chat holds its mirror —
// and told again when the chat stops and the mirror can finally move (then as a move notice,
// without the "left the project" head: the removal was told already). (Without this, the
// ten-minute Reconcile sweep would repeat the notice for as long as the chat runs.)
func TestRemovedReposWarningSaidOnce(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p
	coord := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: f.model}
	if err := e.st.CreateThread(coord); err != nil {
		t.Fatal(err)
	}

	chat1 := f.startChat(t) // mounts all three mirrors
	f.setRepoData(t, "beta")

	// Remove beta: the sweep deletes its upstream copy and tells the coordinator the mirror is
	// held by the running chat.
	reduced := []store.Repo{{Name: "alpha", URL: f.urls["alpha"]}, {Name: "gamma", URL: f.urls["gamma"]}}
	if _, err := e.PatchProject(f.ctx, p.ID, ProjectPatch{Repos: &reduced}); err != nil {
		t.Fatal(err)
	}
	if n := f.removalNotices(t, coord.ID, "left the project", "removed folder"); n != 1 {
		t.Fatalf("after the removal: %d notices, want 1", n)
	}
	if n := f.removalNotices(t, coord.ID, "left the project"); n != 1 {
		t.Fatalf("after the removal: %d heads, want 1", n)
	}

	// The sweeps that follow while chat1 still holds the mirror have nothing new to say.
	e.SweepRemovedRepos(f.ctx)
	e.SweepRemovedRepos(f.ctx)
	if n := f.removalNotices(t, coord.ID, "left the project", "removed folder"); n != 1 {
		t.Fatalf("repeated sweeps while the mirror is held: %d notices, want 1 (no repeat)", n)
	}

	// chat1 stops: the mirror can move now, and the coordinator is told — the move, not the
	// removal again.
	e.StopContainer(chat1.ID)
	e.SweepRemovedRepos(f.ctx)
	if n := f.removalNotices(t, coord.ID, "left the project", "removed folder"); n != 2 {
		t.Fatalf("after the mirror moved: %d notices, want 2", n)
	}
	if n := f.removalNotices(t, coord.ID, "left the project"); n != 1 {
		t.Fatalf("after the mirror moved: %d heads, want 1 (the move notice carries no head)", n)
	}
}

// dropRepo saves the project without the named repository (the save itself is not what these
// tests drive: the sweep is, from a snapshot taken before the removal).
func (f *removalFixture) dropRepo(t *testing.T, name string) *store.Project {
	t.Helper()
	cur, err := f.e.st.Project(f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	var reduced []store.Repo
	for _, r := range cur.Repos {
		if r.Name != name {
			reduced = append(reduced, r)
		}
	}
	cur.Repos = reduced
	if err := f.e.st.UpdateProject(cur); err != nil {
		t.Fatal(err)
	}
	return cur
}

// TestRemovedReposDockerUnlistedWaits: when Docker couldn't be asked, no mirror is moved —
// but the unguarded cleanups (the upstream copy, staging, the settings) still go, and the
// notice says the shared copy is kept. Once Docker answers again, the sweep moves it.
func TestRemovedReposDockerUnlistedWaits(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p
	f.setRepoData(t, "beta")
	f.dropRepo(t, "beta")
	coord := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: f.model}
	if err := e.st.CreateThread(coord); err != nil {
		t.Fatal(err)
	}

	t.Setenv("FAKE_DOCKER_PS_FAIL", "Cannot connect to the Docker daemon")
	e.SweepRemovedRepos(f.ctx)
	if exists(e.upstreamPath(p.ID, "beta")) || exists(e.stagePath(p.ID, "beta")) {
		t.Error("beta's upstream copy or staging survived a sweep that couldn't ask Docker (they are not guarded)")
	}
	if s := e.st.Setting("base:" + p.ID + "/beta"); s != "" {
		t.Errorf("beta's base setting survived: %q", s)
	}
	if !exists(e.mirrorPath(p.ID, "beta")) {
		t.Error("beta's mirror was moved while Docker couldn't say whether a container holds it")
	}
	if n := f.removalNotices(t, coord.ID, "kept until those chats stop"); n != 1 {
		t.Errorf("the kept notice was not said: %d", n)
	}

	// Docker answers again: the sweep moves what it held, and says so.
	os.Unsetenv("FAKE_DOCKER_PS_FAIL")
	e.SweepRemovedRepos(f.ctx)
	if exists(e.mirrorPath(p.ID, "beta")) {
		t.Error("beta's mirror survived the sweep once Docker answered")
	}
	if !exists(filepath.Join(e.removedDir(p.ID), "beta.git")) {
		t.Error("beta's mirror was not moved to the removed folder")
	}
	if n := f.removalNotices(t, coord.ID, "removed folder"); n != 1 {
		t.Errorf("the move notice was not said: %d", n)
	}
	if n := f.removalNotices(t, coord.ID, "left the project"); n != 1 {
		t.Errorf("the removal head was said %d times, want 1", n)
	}
}

// TestRemovedReposMirrorHeldByParentMount: a container that mounted the repositories
// directory itself (the host's git helpers do: machinesync.go) sees every mirror under it:
// the sweep waits for it although the mirror's own path is not among its mounts. The
// unguarded deletes still go — only the mirror waits.
func TestRemovedReposMirrorHeldByParentMount(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p
	f.setRepoData(t, "beta")
	f.dropRepo(t, "beta")
	f.fake.update(func(s *fakeState) {
		s.Boxes = append(s.Boxes, fakeBox{ID: "holder0000000", Name: "sb-helper", State: "running",
			Labels: map[string]string{"switchboard": "1"},
			Mounts: []fakeMount{{Source: e.reposDir(p.ID), Destination: "/sb/repos"}}})
	})

	e.SweepRemovedRepos(f.ctx)
	if !exists(e.mirrorPath(p.ID, "beta")) {
		t.Error("beta's mirror was moved while a container mounted the repositories directory itself")
	}
	if exists(e.upstreamPath(p.ID, "beta")) {
		t.Error("beta's upstream copy survived: only the mirror waits for a container")
	}

	f.fake.update(func(s *fakeState) { s.Boxes = nil })
	e.SweepRemovedRepos(f.ctx)
	if exists(e.mirrorPath(p.ID, "beta")) {
		t.Error("beta's mirror survived the sweep once the holder went")
	}
}

// TestRemovedReposStaleSnapshotDoesNotRecreate: a caller holding the project as it was
// before the removal — a turn's refresh, a start's mirror check — does not make the removed
// repository's data again: each of them re-reads what is saved (repocleanup.go's
// repoSavedNow).
func TestRemovedReposStaleSnapshotDoesNotRecreate(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p
	f.setRepoData(t, "beta")
	stale := p // the snapshot a turn took before the removal: it still has beta
	f.dropRepo(t, "beta")
	e.SweepRemovedRepos(f.ctx) // the mirror and the copy are gone

	if err := e.ensureMirrors(t.Context(), stale); err != nil {
		t.Fatal(err)
	}
	if exists(e.mirrorPath(p.ID, "beta")) {
		t.Error("ensureMirrors made the removed repository's mirror again")
	}
	beta := store.Repo{Name: "beta", URL: f.urls["beta"]}
	if err := e.ensureUpstream(f.ctx, stale, beta); err != nil {
		t.Fatal(err)
	}
	if exists(e.upstreamPath(p.ID, "beta")) {
		t.Error("ensureUpstream cloned the removed repository's copy again")
	}
	if e.refreshOneUpstream(f.ctx, stale, beta, "t") {
		t.Error("refreshOneUpstream called the removed repository's copy fresh")
	}
	if exists(e.upstreamPath(p.ID, "beta")) {
		t.Error("the refresh made the removed repository's copy again")
	}
	if _, err := e.ensureStage(stale, beta); err == nil {
		t.Error("ensureStage staged for the removed repository")
	}
}

// TestRemovedReposReAddedMidSweep: the sweep re-reads what is saved before it deletes, moves
// or tells: a repository added back while the sweep was reading the disk keeps its data, and
// the coordinator is not told it left (the startup and Reconcile sweeps don't hold the
// project's lock a save does).
func TestRemovedReposReAddedMidSweep(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p
	f.setRepoData(t, "beta")
	coord := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: f.model}
	if err := e.st.CreateThread(coord); err != nil {
		t.Fatal(err)
	}

	// The store loses beta and gets it back; the sweep's snapshot is the one from the moment
	// beta was still gone.
	with := append([]store.Repo(nil), p.Repos...)
	cur := f.dropRepo(t, "beta")
	stale := &store.Project{}
	*stale = *cur // the snapshot: beta gone
	cur.Repos = with
	if err := e.st.UpdateProject(cur); err != nil {
		t.Fatal(err)
	}

	e.sweepRemovedRepos(f.ctx, stale)
	for _, what := range []string{e.mirrorPath(p.ID, "beta"), e.upstreamPath(p.ID, "beta"), e.stagePath(p.ID, "beta")} {
		if !exists(what) {
			t.Errorf("the re-added repository's data was cleaned: %s is gone", what)
		}
	}
	if n := f.removalNotices(t, coord.ID, "beta"); n != 0 {
		t.Errorf("the coordinator was told about the re-added repository: %d notices", n)
	}
}

// TestRemovedReposNoURLHeldAndMoved: a repository without a URL has no upstream copy to
// delete: the removal notice carries no "deleted" sentence, says the shared copy is kept
// while the chat runs, and the move notice follows when the chat stops.
func TestRemovedReposNoURLHeldAndMoved(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p
	cur, err := e.st.Project(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur.Repos = append(append([]store.Repo(nil), cur.Repos...), store.Repo{Name: "local"})
	if err := e.st.UpdateProject(cur); err != nil {
		t.Fatal(err)
	}
	f.p = cur
	if err := e.ensureMirrors(t.Context(), cur); err != nil { // seeds local's mirror; there is no upstream copy
		t.Fatal(err)
	}
	if exists(e.upstreamPath(p.ID, "local")) {
		t.Fatal("a repository without a URL got an upstream copy")
	}
	coord := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: f.model}
	if err := e.st.CreateThread(coord); err != nil {
		t.Fatal(err)
	}
	chat1 := f.startChat(t) // holds local's mirror

	reduced := []store.Repo{{Name: "alpha", URL: f.urls["alpha"]}, {Name: "beta", URL: f.urls["beta"]}, {Name: "gamma", URL: f.urls["gamma"]}}
	if _, err := e.PatchProject(f.ctx, p.ID, ProjectPatch{Repos: &reduced}); err != nil {
		t.Fatal(err)
	}
	evs, err := e.st.RecentEvents(coord.ID, []string{"warning"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	var notice string
	for _, ev := range evs {
		if s := string(ev.Payload); strings.Contains(s, "local") {
			notice = s
		}
	}
	if !strings.Contains(notice, "left the project") || !strings.Contains(notice, "kept until those chats stop") {
		t.Fatalf("the removal notice is not the expected one: %q", notice)
	}
	if strings.Contains(notice, "upstream copies") {
		t.Errorf("the notice claims copies were deleted, but there were none: %q", notice)
	}

	e.StopContainer(chat1.ID)
	e.SweepRemovedRepos(f.ctx)
	if !exists(filepath.Join(e.removedDir(p.ID), "local.git")) {
		t.Error("local's mirror was not moved after the chat stopped")
	}
	if n := f.removalNotices(t, coord.ID, "removed folder"); n != 1 {
		t.Errorf("the move notice was not said: %d", n)
	}
}

// TestPatchProjectWaitsForTheProjectLock: two patches to one project run one at a time
// through the save and the sweep: a patch checking against a half-saved project, or a sweep
// cleaning by the other patch's list, would accept or remove the wrong thing.
func TestPatchProjectWaitsForTheProjectLock(t *testing.T) {
	f := newRemovalFixture(t)
	e, p := f.e, f.p
	l := e.lock("project:" + p.ID)
	l.Lock()
	done := make(chan error, 1)
	reduced := []store.Repo{{Name: "alpha", URL: f.urls["alpha"]}}
	go func() {
		_, err := e.PatchProject(f.ctx, p.ID, ProjectPatch{Repos: &reduced})
		done <- err
	}()
	select {
	case err := <-done:
		l.Unlock()
		t.Fatalf("PatchProject ran while the project's lock was held: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	l.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("PatchProject did not finish after the lock was released")
	}
	saved, err := e.st.Project(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Repos) != 1 || saved.Repos[0].Name != "alpha" {
		t.Fatalf("the patch did not save: %v", saved.Repos)
	}
}
