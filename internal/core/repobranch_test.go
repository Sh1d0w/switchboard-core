package core

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestRepoBranchNames(t *testing.T) {
	for _, b := range []string{"develop", "release/1.2", "feature_x-2"} {
		if err := ValidateRepos([]store.Repo{{Name: "app", URL: "https://example.com/a.git", Branch: b}}); err != nil {
			t.Errorf("%q refused: %v", b, err)
		}
	}
	for _, b := range []string{"sb/main", "sb/t1", "a..b", "-x", "x.lock", "x/", "has space", "a//b", ".hidden"} {
		if err := ValidateRepos([]store.Repo{{Name: "app", URL: "https://example.com/a.git", Branch: b}}); err == nil {
			t.Errorf("%q taken", b)
		}
	}
	repos := []store.Repo{{Name: "app", Branch: "  develop \n"}}
	CleanRepos(repos)
	if repos[0].Branch != "develop" {
		t.Errorf("not trimmed: %q", repos[0].Branch)
	}
}

// A chat with no parent starts from the repository's branch as the project sets it (upstream's
// for a repository with a remote, the mirror's otherwise), and so does an agent of the
// coordinator whose work goes out as a pull request; a repository without one, from its
// default branch.
func TestChatsStartFromTheProjectsBranch(t *testing.T) {
	e := newTestEngine(t)
	c := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	th := &store.Thread{ProjectID: c.ProjectID, Kind: "chat", ModelID: c.ModelID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	p, err := e.st.Project(th.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	p.Repos = []store.Repo{
		{Name: "app", URL: "https://github.com/octo/app.git", Branch: "develop", Conn: "c1"},
		{Name: "local", Branch: "next"},
		{Name: "plain", URL: "https://github.com/octo/plain.git", Conn: "c1"},
	}
	bases := func(th *store.Thread) []string {
		spec, err := e.chatSpec(context.Background(), th, p)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range specRepos(t, spec) {
			out = append(out, r.Base)
		}
		return out
	}
	if got := strings.Join(bases(th), ","); got != "upstream/develop,next," {
		t.Errorf("a chat starts from %q", got)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: c.ModelID}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", ModelID: c.ModelID}
	if err := e.st.CreateThread(h); err != nil {
		t.Fatal(err)
	}
	// (pull requests: upstream's; the repository without a connection: the project's base)
	if got := strings.Join(bases(h), ","); got != "upstream/develop,"+mainBranch+"," {
		t.Errorf("an agent of the coordinator starts from %q", got)
	}
}

// branchProject: a project whose repository's remote has main and develop (one more commit).
func branchProject(t *testing.T) (*Engine, *store.Project, *store.Thread, string, string) {
	t.Helper()
	needDocker(t)
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "app.git")
	if err := seedRepo(t.TempDir(), remote, "app"); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", remote, work)
	mustGit(t, work, "checkout", "-q", "-b", "develop")
	mustGit(t, work, "commit", "-q", "--allow-empty", "-m", "develop's own")
	mustGit(t, work, "push", "-q", "origin", "develop")
	develop := mustGit(t, work, "rev-parse", "HEAD")
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	if err := e.ensureBase(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return e, p, lead, e.mirrorPath(p.ID, "app"), develop
}

func setBranch(e *Engine, p *store.Project, b string) []store.Repo {
	before := append([]store.Repo(nil), p.Repos...)
	p.Repos = []store.Repo{{Name: "app", URL: p.Repos[0].URL, Branch: b}}
	_ = e.st.UpdateProject(p)
	return before
}

// Setting a repository's branch moves sb/main there while it holds nothing accepted, and
// guardRefs doesn't put the old one back.
func TestBaseFollowsTheBranchWhileNothingIsAccepted(t *testing.T) {
	e, p, _, mirror, develop := branchProject(t)
	ctx := context.Background()
	if head(t, mirror, mainBranch) == develop {
		t.Fatal("sb/main started on develop")
	}
	before := setBranch(e, p, "develop")
	if err := e.moveBase(ctx, p, p.Repos[0], before[0].Branch); err != nil {
		t.Fatal(err)
	}
	e.guardRefs(ctx, p)
	if got := head(t, mirror, mainBranch); got != develop || e.st.Setting(baseKey(p, "app")) != develop {
		t.Fatalf("sb/main at %s (recorded %s), develop is %s", got, e.st.Setting(baseKey(p, "app")), develop)
	}
}

// With agents' work accepted into it, sb/main stays, and the coordinator is told.
func TestBaseKeepsAcceptedWorkWhenTheBranchChanges(t *testing.T) {
	e, p, lead, mirror, _ := branchProject(t)
	ctx := context.Background()
	accepted := commitOn(t, mirror, mainBranch, mainBranch, "agents.txt")
	_ = e.st.SetSetting(baseKey(p, "app"), accepted) // (as accept records it)
	before := setBranch(e, p, "develop")
	if err := e.moveBase(ctx, p, p.Repos[0], before[0].Branch); err != nil {
		t.Fatal(err)
	}
	if got := head(t, mirror, mainBranch); got != accepted || e.st.Setting(baseKey(p, "app")) != accepted {
		t.Fatalf("sb/main moved: %s", got)
	}
	evs, err := e.st.RecentEvents(lead.ID, []string{"warning"}, 5)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), "sb/main stays where it was") {
		t.Fatalf("the coordinator wasn't told: %v %v", evs, err)
	}
}

// A branch the remote doesn't have is refused once the server has the repository's copy; the
// default branch, and one that's there, aren't.
func TestRepoBranchMustExistUpstream(t *testing.T) {
	e, p, _, _, _ := branchProject(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	before := append([]store.Repo(nil), p.Repos...)
	try := func(b string) error {
		q := *p
		q.Repos = []store.Repo{{Name: "app", URL: before[0].URL, Branch: b}}
		return e.CheckRepoBranches(ctx, &q, before)
	}
	if err := try("develop"); err != nil {
		t.Errorf("develop: %v", err)
	}
	if err := try(""); err != nil {
		t.Errorf("the default branch: %v", err)
	}
	if err := try("nope"); err == nil || !strings.Contains(err.Error(), `no branch "nope"`) {
		t.Errorf("a missing branch: %v", err)
	}
}

// The team moves the branch on: the next chat's start takes sb/main to its newest commit, so
// chats that start from sb/main start from today's branch. With work accepted from agents
// that the branch doesn't have, sb/main stays, and the coordinator is told once.
func TestBaseFollowsTheTeamsNewCommits(t *testing.T) {
	e, p, lead, mirror, _ := branchProject(t)
	ctx := context.Background()
	remote := p.Repos[0].URL
	def := mustGit(t, remote, "symbolic-ref", "--short", "HEAD")
	work := filepath.Join(t.TempDir(), "team")
	mustGit(t, "", "clone", "-q", remote, work)
	push := func(msg string) string {
		t.Helper()
		mustGit(t, work, "commit", "-q", "--allow-empty", "-m", msg)
		mustGit(t, work, "push", "-q", "origin", def)
		if err := e.fetchUpstream(ctx, p, p.Repos[0]); err != nil {
			t.Fatal(err)
		}
		return mustGit(t, work, "rev-parse", "HEAD")
	}
	newest := push("a teammate's commit")
	e.followBase(ctx, p)
	e.guardRefs(ctx, p)
	if got := head(t, mirror, mainBranch); got != newest || e.st.Setting(baseKey(p, "app")) != newest {
		t.Fatalf("sb/main at %s (recorded %s), %s is at %s", got, e.st.Setting(baseKey(p, "app")), def, newest)
	}

	accepted := commitOn(t, mirror, mainBranch, mainBranch, "agents.txt")
	_ = e.st.SetSetting(baseKey(p, "app"), accepted) // (as accept records it)
	push("another teammate's commit")
	e.followBase(ctx, p)
	e.followBase(ctx, p) // (the next chat's start: told once)
	e.guardRefs(ctx, p)
	if got := head(t, mirror, mainBranch); got != accepted || e.st.Setting(baseKey(p, "app")) != accepted {
		t.Fatalf("sb/main dropped the accepted work: at %s", got)
	}
	evs, err := e.st.RecentEvents(lead.ID, []string{"warning"}, 5)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), "isn't following "+def) {
		t.Fatalf("the coordinator wasn't told once: %v %v", evs, err)
	}
}
