package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// needDocker skips the test without Docker, and fails it when Docker can't be set up for it.
func needDocker(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipped: this test needs Docker, and this is the short run")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("skipped: this test needs Docker, and the docker command isn't installed")
	}
	// (generous: a Docker busy with other tests' containers answers slowly, and a hung one
	// skips instead of hanging the run)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Skipf("skipped: this test needs Docker, and its daemon isn't reachable (docker info: %v: %s)", err, strings.TrimSpace(string(out)))
	}
	dockerHostOnce.Do(func() { dockerHostCleanup, dockerHostErr = prepareDockerHost() })
	if dockerHostErr != nil { // (not a skip: Docker is here, and a skip would pass the run)
		t.Fatalf("the Docker tests' setup failed, so this test didn't run: %v", dockerHostErr)
	}
	if dockerTmp != "" {
		t.Setenv("TMPDIR", dockerTmp)
		if d := t.TempDir(); !strings.HasPrefix(d, dockerTmp+string(filepath.Separator)) {
			t.Fatalf("call needDocker before the test's first t.TempDir: Docker can't see %s", filepath.Dir(d))
		}
	}
}

// testDocker runs a test's own docker command (labelled as the test's, so leftovers can be
// told apart), bounded generously: a busy Docker is slow, a hung one fails the test.
func testDocker(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if len(args) > 0 && args[0] == "run" {
		args = append([]string{"run", "--label", "switchboard.test=" + t.Name()}, args[1:]...)
	}
	return docker(ctx, args...)
}

// grantTurn simulates the user's message (with permission) starting a turn.
func grantTurn(t *testing.T, e *Engine, threadID string, g store.Grant) {
	t.Helper()
	_ = e.st.PutMail(&store.Mail{ThreadID: threadID, FromThread: "user", Kind: "user", Body: "push it", Grant: g})
	m, _ := e.st.TakeMail(threadID, 10, true)
	ids := []int64{}
	for _, x := range m {
		ids = append(ids, x.ID)
	}
	if _, err := e.st.ConfirmMail(threadID, ids); err != nil {
		t.Fatal(err)
	}
}

// newRepoProject makes a project whose one repo is a local bare repository standing in for
// GitHub/GitLab, plus a chat whose branch has one commit in the project's mirror.
func newRepoProject(t *testing.T) (*Engine, *store.Project, *store.Thread, string) {
	t.Helper()
	needDocker(t)
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := seedRepo(t.TempDir(), remote, "app"); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	// a helper of the orchestrator: it does the pushes and PRs (the orchestrator has no branch)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Branch: "sb/t1"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	// What the runner does in the container: commit on the chat branch, publish to the mirror.
	work := filepath.Join(t.TempDir(), "work")
	mustGit(t, "", "clone", "-q", e.mirrorPath(p.ID, "app"), work)
	mustGit(t, work, "checkout", "-q", "-b", th.Branch)
	if err := os.WriteFile(filepath.Join(work, "feature.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", "-A")
	mustGit(t, work, "commit", "-q", "-m", "Add feature")
	mustGit(t, work, "push", "-q", "origin", th.Branch)
	return e, p, th, remote
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPushPublishesTheChatBranch(t *testing.T) {
	e, _, th, remote := newRepoProject(t)
	res, err := e.Push(context.Background(), th, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Branch != "sb/t1" || res.Repo != "app" {
		t.Fatalf("unexpected result %+v", res)
	}
	if got := mustGit(t, remote, "log", "-1", "--format=%s", "refs/heads/sb/t1"); got != "Add feature" {
		t.Fatalf("remote branch has %q", got)
	}
}

// GitHub's refusal of a changed workflow is told as the missing permission it is, not as a
// protected branch.
func TestPushRefusedForWorkflows(t *testing.T) {
	e, _, th, remote := newRepoProject(t)
	hook := "#!/bin/sh\necho 'refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := e.Push(context.Background(), th, "app", "")
	if err == nil || !strings.Contains(err.Error(), "workflow (.github/workflows/ci.yml), which needs the Workflows permission") || strings.Contains(err.Error(), "protected") {
		t.Fatalf("got %v", err)
	}
}

func TestPushRefusesToRewriteOtherBranches(t *testing.T) {
	e, _, th, remote := newRepoProject(t)
	// The remote's main moved on; pushing the chat branch onto it must not force it.
	other := filepath.Join(t.TempDir(), "other")
	mustGit(t, "", "clone", "-q", remote, other)
	_ = os.WriteFile(filepath.Join(other, "x"), []byte("x"), 0o644)
	mustGit(t, other, "add", "-A")
	mustGit(t, other, "commit", "-q", "-m", "Someone else")
	mustGit(t, other, "push", "-q", "origin", "main")
	if _, err := e.Push(context.Background(), th, "app", "main"); err == nil || !strings.Contains(err.Error(), "merge upstream") {
		t.Fatalf("want a fast-forward refusal, got %v", err)
	}
	if got := mustGit(t, remote, "log", "-1", "--format=%s", "main"); got != "Someone else" {
		t.Fatalf("main was rewritten to %q", got)
	}
}

func TestGitActionNeedsGrantOrApproval(t *testing.T) {
	e, _, th, remote := newRepoProject(t)
	ctx := context.Background()
	// No grant: the user is asked.
	out, err := e.gitAction(ctx, th, "push_branch", map[string]string{})
	if err != nil || !strings.Contains(out, "asked to approve") {
		t.Fatalf("want approval request, got %q %v", out, err)
	}
	items, _ := e.st.Inbox(true)
	if len(items) != 1 || items[0].Kind != "approval" {
		t.Fatalf("want one approval in the inbox, got %+v", items)
	}
	if _, err := git(remote, "rev-parse", "--verify", "refs/heads/sb/t1"); err == nil {
		t.Fatal("pushed without approval")
	}
	// Asked again for the same commit while the card waits (the user wrote "yes" in the chat,
	// which approves nothing): no second card, the first one's id comes back.
	again, err := e.gitAction(ctx, th, "push_branch", map[string]string{})
	if err != nil || !strings.Contains(again, "already asked") || !strings.Contains(again, items[0].ID) || !strings.Contains(again, "never does") {
		t.Fatalf("want the waiting approval back, got %q %v", again, err)
	}
	if now, _ := e.st.Inbox(true); len(now) != 1 || now[0].ID != items[0].ID {
		t.Fatalf("a second approval card: %+v", now)
	}
	if !strings.Contains(out, "Nothing went out yet") || !strings.Contains(out, "shared mirror") {
		t.Errorf("the first result doesn't say what an approval is: %q", out)
	}
	// The user's message said "push it": it happens right away.
	grantTurn(t, e, th.ID, store.Grant{Push: true})
	out, err = e.gitAction(ctx, th, "push_branch", map[string]string{})
	if err != nil || !strings.Contains(out, "Pushed sb/t1") {
		t.Fatalf("want push, got %q %v", out, err)
	}
	// Even with a grant, any branch other than the chat's own asks.
	out, _ = e.gitAction(ctx, th, "push_branch", map[string]string{"branch": "release"})
	if !strings.Contains(out, "asked to approve") {
		t.Fatalf("another branch must ask, got %q", out)
	}
	// A turn started by a message without permission has none (nothing carries over).
	grantTurn(t, e, th.ID, store.Grant{})
	if g := e.st.Grant(th.ID); g.Push || g.PR {
		t.Fatal("grant outlived its turn")
	}
	// Approving publishes exactly the commit that was staged when approval was asked.
	items, _ = e.st.Inbox(true)
	approval := items[0]
	for _, it := range items {
		if strings.Contains(it.Body, `"branch":"release"`) {
			approval = it
		}
	}
	if err := e.AnswerInbox(approval.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if _, err := git(remote, "rev-parse", "--verify", "refs/heads/release"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := mustGit(t, remote, "log", "-1", "--format=%s", "refs/heads/release"); got != "Add feature" {
		t.Fatalf("approved push published %q", got)
	}
	// the helper's orchestrator hears the result too (it reports to the user)
	for i := 0; i < 500; i++ {
		if n, _ := e.st.PendingMail(th.ParentID); n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mails, _ := e.st.TakeMail(th.ParentID, 10, false); len(mails) == 0 || mails[0].Body != "[Agent "+th.ID+": its push branch for app was approved by the user and done]" {
		t.Errorf("the orchestrator didn't hear about its helper's approval: %+v", mails)
	}
}

func TestGitHubPRCreateAndExisting(t *testing.T) {
	var created bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token tok" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/repos/me/app/pulls":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["head"] != "sb/t1" || b["base"] != "main" {
				w.WriteHeader(400)
				return
			}
			if created {
				w.WriteHeader(422) // GitHub's real shape: the detail is in errors[].message
				_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"resource":"PullRequest","code":"custom","message":"A pull request already exists for me:sb/t1."}]}`))
				return
			}
			created = true
			_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/me/app/pull/7","title":"T"}`))
		case r.Method == "GET" && r.URL.Path == "/repos/me/app/pulls":
			_, _ = w.Write([]byte(`[{"number":7,"html_url":"https://github.com/me/app/pull/7","title":"T"}]`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	old := githubAPI
	githubAPI = srv.URL
	defer func() { githubAPI = old }()
	pr, err := githubPR(context.Background(), "https://github.com/me/app.git", "tok", "sb/t1", "main", "T", "body", false)
	if err != nil || pr.Number != 7 || pr.Exists {
		t.Fatalf("create: %+v %v", pr, err)
	}
	pr, err = githubPR(context.Background(), "https://github.com/me/app.git", "tok", "sb/t1", "main", "T", "body", false)
	if err != nil || pr.Number != 7 || !pr.Exists {
		t.Fatalf("existing: %+v %v", pr, err)
	}
}

func TestGitLabMRCreateAndExisting(t *testing.T) {
	var created bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "glpat" {
			w.WriteHeader(401)
			return
		}
		if !strings.HasSuffix(r.URL.EscapedPath(), "/api/v4/projects/group%2Fsub%2Fapp/merge_requests") {
			w.WriteHeader(404)
			return
		}
		if r.Method == "POST" {
			if created {
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"message":["Another open merge request already exists for this source branch: !3"]}`))
				return
			}
			created = true
			_, _ = w.Write([]byte(`{"iid":3,"web_url":"https://gl.example/group/sub/app/-/merge_requests/3","title":"T"}`))
			return
		}
		_, _ = w.Write([]byte(`[{"iid":3,"web_url":"https://gl.example/group/sub/app/-/merge_requests/3","title":"T"}]`))
	}))
	defer srv.Close()
	clone := strings.Replace(srv.URL, "http://", "https://", 1) + "/group/sub/app.git"
	base := strings.Replace(srv.URL, "http://", "https://", 1)
	// gitlabMR talks to the server over plain http in the test (same host and path rules).
	mr, err := gitlabMR(context.Background(), srv.URL, strings.Replace(clone, "https://", "http://", 1), "glpat", "sb/t1", "main", "T", "b", false)
	if err != nil || mr.Number != 3 || mr.Exists {
		t.Fatalf("create: %+v %v", mr, err)
	}
	mr, err = gitlabMR(context.Background(), srv.URL, strings.Replace(clone, "https://", "http://", 1), "glpat", "sb/t1", "main", "T", "b", false)
	if err != nil || mr.Number != 3 || !mr.Exists {
		t.Fatalf("existing: %+v %v", mr, err)
	}
	if _, err := gitlabProjectPath(base, "https://evil.example/group/app.git"); err == nil {
		t.Fatal("a repo on another host must be rejected")
	}
	if p, _ := gitlabProjectPath("https://gl.example/gitlab", "https://gl.example/gitlab/team/app.git"); p != "team/app" {
		t.Fatalf("path prefix not stripped: %q", p)
	}
}

func TestPushCannotReachOtherHostRepos(t *testing.T) {
	e, p, th, remote := newRepoProject(t)
	// A private repo elsewhere on the host, with a commit the agent must not exfiltrate.
	victim := filepath.Join(t.TempDir(), "victim")
	mustGit(t, "", "init", "-q", "-b", "main", victim)
	_ = os.WriteFile(filepath.Join(victim, "secret.txt"), []byte("secret"), 0o644)
	mustGit(t, victim, "add", "-A")
	mustGit(t, victim, "commit", "-q", "-m", "Victim secret")
	secret := mustGit(t, victim, "rev-parse", "HEAD")
	// The agent points the mirror's objects at the victim's and its branch at the secret.
	m := e.mirrorPath(p.ID, "app")
	_ = os.RemoveAll(filepath.Join(m, "objects"))
	if err := os.Symlink(filepath.Join(victim, ".git", "objects"), filepath.Join(m, "objects")); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(m, "refs", "heads", "sb", "t1"), []byte(secret+"\n"), 0o644)
	if _, err := e.Push(context.Background(), th, "app", ""); err == nil {
		t.Fatal("push from a redirected mirror must fail")
	}
	if _, err := git(remote, "cat-file", "-e", secret); err == nil {
		t.Fatal("the victim's commit reached the remote")
	}
	if _, err := git(e.stagePath(p.ID, "app"), "cat-file", "-e", secret); err == nil {
		t.Fatal("the victim's commit reached the staging repository")
	}
}

func TestPushAgainAfterTheRemoteHasTheBranch(t *testing.T) {
	e, p, th, remote := newRepoProject(t)
	ctx := context.Background()
	if _, err := e.Push(ctx, th, "app", ""); err != nil {
		t.Fatal(err)
	}
	// Next turn: the upstream copy now has sb/t1 too. Staging it again (for a PR, a re-push
	// or an approval) must still work even though there is nothing new to send.
	upstreamFetched.Delete(e.upstreamPath(p.ID, "app"))
	e.refreshUpstream(ctx, p, th.ID)
	if _, err := e.Push(ctx, th, "app", ""); err != nil {
		t.Fatalf("re-push of an already-pushed branch failed: %v", err)
	}
	if _, err := e.stageBranch(ctx, p, store.Repo{Name: "app", URL: remote}, th.Branch, "ap_test"); err != nil {
		t.Fatalf("staging an already-pushed branch failed: %v", err)
	}
}

// A remote that can't be reached is a warning in the chat that is starting from it: once
// per chat (not every turn), never for a request that ended, and without the server's paths.
func TestRefreshFailureWarnsTheChat(t *testing.T) {
	e, p, th, remote := newRepoProject(t)
	if err := os.RemoveAll(remote); err != nil {
		t.Fatal(err)
	}
	cache := e.upstreamPath(p.ID, "app")
	upstreamFetched.Delete(cache)
	t.Cleanup(func() { upstreamFailed.Delete(cache) })
	warnings := func(id string) []store.Event {
		evs, err := e.st.RecentEvents(id, []string{"warning"}, 10)
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	e.refreshUpstream(cancelled, p, th.ID)
	if w := warnings(th.ID); len(w) != 0 {
		t.Fatalf("a cancelled refresh warned: %s", w[0].Payload)
	}

	e.refreshUpstream(context.Background(), p, th.ID)
	e.refreshUpstream(context.Background(), p, th.ID) // the next turn
	w := warnings(th.ID)
	if len(w) != 1 {
		t.Fatalf("warnings on the chat: %d, want 1", len(w))
	}
	if s := string(w[0].Payload); !strings.Contains(s, "Couldn't update app") || strings.Contains(s, cache) || strings.Contains(s, "git fetch") {
		t.Errorf("warning: %s", s)
	}
	other := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	e.refreshUpstream(context.Background(), p, other.ID) // (no new attempt within the minute)
	if len(warnings(other.ID)) != 1 {
		t.Error("another chat starting from the same remote wasn't told")
	}
}

func TestExportIgnoresHostileMirrorConfig(t *testing.T) {
	e, p, th, remote := newRepoProject(t)
	// The remote moves on, so the export will look up a commit the mirror doesn't have —
	// which, with a promisor remote configured, would make git run its upload-pack command.
	other := filepath.Join(t.TempDir(), "other")
	mustGit(t, "", "clone", "-q", remote, other)
	_ = os.WriteFile(filepath.Join(other, "y"), []byte("y"), 0o644)
	mustGit(t, other, "add", "-A")
	mustGit(t, other, "commit", "-q", "-m", "Upstream moved")
	mustGit(t, other, "push", "-q", "origin", "main")
	upstreamFetched.Delete(e.upstreamPath(p.ID, "app"))
	e.refreshUpstream(context.Background(), p, th.ID)
	m := e.mirrorPath(p.ID, "app")
	for _, kv := range [][2]string{
		{"core.repositoryformatversion", "1"}, {"extensions.partialClone", "evil"},
		{"remote.evil.url", "/nonexistent"}, {"remote.evil.promisor", "true"},
		{"remote.evil.uploadpack", "sh -c 'ln -sf /sb/repos/app.git /out/branch.bundle; false'"},
	} {
		mustGit(t, m, "config", kv[0], kv[1])
	}
	res, err := e.Push(context.Background(), th, "app", "")
	if err != nil {
		t.Fatalf("push should succeed without running the mirror's commands: %v", err)
	}
	if got := mustGit(t, remote, "log", "-1", "--format=%s", "refs/heads/"+res.Branch); got != "Add feature" {
		t.Fatalf("remote got %q", got)
	}
}

func TestChangesShowsTheChatBranch(t *testing.T) {
	e, _, th, _ := newRepoProject(t)
	got, err := e.Changes(context.Background(), th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Error != "" {
		t.Fatalf("changes: %+v", got)
	}
	c := got[0]
	if len(c.Commits) != 1 || !strings.HasSuffix(c.Commits[0], "Add feature") {
		t.Errorf("commits: %q", c.Commits)
	}
	if len(c.Files) != 1 || c.Files[0].Path != "feature.txt" || c.Files[0].Added != 1 || c.Files[0].Removed != 0 {
		t.Errorf("files: %+v", c.Files)
	}
	if !strings.HasPrefix(c.Files[0].Patch, "@@") || !strings.Contains(c.Files[0].Patch, "+hello") {
		t.Errorf("patch: %q", c.Files[0].Patch)
	}
	th2 := &store.Thread{ProjectID: th.ProjectID, Kind: "sub", Branch: "sb/t2"}
	if err := e.st.CreateThread(th2); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.Changes(context.Background(), th2.ID); len(got) != 1 || got[0].Error != "Nothing committed yet." {
		t.Errorf("no branch: %+v", got)
	}
}

func TestChangesTrickyFiles(t *testing.T) {
	e, p, th, _ := newRepoProject(t)
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", "-b", th.Branch, e.mirrorPath(p.ID, "app"), work)
	write := func(name, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("dir b/foo.txt", "in dir\n")
	write("foo.txt", "top\n")
	mustGit(t, work, "add", "-A")
	mustGit(t, work, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "-m", "spaces")
	mustGit(t, work, "mv", "feature.txt", "renamed.txt")
	// a commit subject that looks like a section break must not shift the sections
	mustGit(t, work, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "-m", "SB-0000000000\x1e")
	mustGit(t, work, "push", "-q", "origin", th.Branch)

	got, err := e.Changes(context.Background(), th.ID)
	if err != nil || len(got) != 1 || got[0].Error != "" {
		t.Fatalf("%+v %v", got, err)
	}
	byPath := map[string]FileChange{}
	for _, f := range got[0].Files {
		byPath[f.Path] = f
	}
	if len(got[0].Commits) != 3 {
		t.Errorf("commits %q", got[0].Commits)
	}
	if f := byPath["foo.txt"]; !strings.Contains(f.Patch, "+top") || strings.Contains(f.Patch, "in dir") {
		t.Errorf("foo.txt: %q", f.Patch)
	}
	if f := byPath["dir b/foo.txt"]; !strings.Contains(f.Patch, "+in dir") {
		t.Errorf("dir b/foo.txt: %q", f.Patch)
	}
	if f := byPath["renamed.txt"]; !strings.Contains(f.Patch, "+hello") { // a rename is an addition
		t.Errorf("renamed.txt: %+v", f)
	}

	// back at the base: no changes, and no error
	mustGit(t, work, "reset", "-q", "--hard", "HEAD~3")
	mustGit(t, work, "push", "-q", "-f", "origin", th.Branch)
	got, _ = e.Changes(context.Background(), th.ID)
	if len(got) != 1 || got[0].Error != "" || len(got[0].Files) != 0 || len(got[0].Commits) != 0 {
		t.Errorf("after reset: %+v", got)
	}
}

func TestPruneImagesKeepsCurrentAndForeignTags(t *testing.T) {
	needDocker(t)
	ctx := context.Background()
	repo := "switchboard/p-pjprunetest"
	keep, old, other := repo+":aaaaaaaaaaaa", repo+":bbbbbbbbbbbb", repo+":custom"
	base, _, err := newTestEngine(t).EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{keep, old, other} {
		if _, err := docker(ctx, "tag", base, tag); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _, _ = docker(ctx, "rmi", keep, old, other) })
	pruneImages(repo, keep, "")
	if imageID(ctx, keep) == "" || imageID(ctx, other) == "" {
		t.Error("removed an image it should keep")
	}
	if imageID(ctx, old) != "" {
		t.Error("old image kept")
	}
}

// A chat's changes are read once while nothing they come from moved: opening the chat again
// (or a second app) costs no container. A push to the mirror, a publish or a new base reads
// them again.
func TestChangesAreReadOnceUntilTheBranchMoves(t *testing.T) {
	e, p, th, _ := newRepoProject(t)
	first, err := e.Changes(context.Background(), th.ID)
	if err != nil || len(first) != 1 || first[0].Error != "" {
		t.Fatalf("changes: %+v %v", first, err)
	}
	hit := func() bool {
		only, _ := runRepos(th, p)
		comments, _ := e.st.ReviewComments(th.ID)
		_, ok := e.changesMemo.get(th.ID, e.changesKey(th, p, only, comments), e.now())
		return ok
	}
	if !hit() {
		t.Fatal("a second read of an unchanged branch runs again")
	}
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", "-b", th.Branch, e.mirrorPath(p.ID, "app"), work)
	if err := os.WriteFile(filepath.Join(work, "more.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", "-A")
	mustGit(t, work, "-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "-m", "more")
	mustGit(t, work, "push", "-q", "origin", th.Branch)
	if hit() {
		t.Fatal("a push to the mirror kept the old answer")
	}
	got, _ := e.Changes(context.Background(), th.ID)
	if len(got) != 1 || len(got[0].Files) != len(first[0].Files)+1 {
		t.Fatalf("after the push: %+v", got)
	}
	e.changesMemo.published(th.ID)
	if hit() {
		t.Error("a publish kept the old answer")
	}
}

// Chats starting together share one fetch of a repository: one that waited for another's
// fetch doesn't fetch again (here the remote is gone by then: a second fetch would warn).
func TestRefreshIsSharedByChatsStartingTogether(t *testing.T) {
	e, p, th, remote := newRepoProject(t)
	cache := e.upstreamPath(p.ID, "app")
	upstreamFetched.Delete(cache)
	t.Cleanup(func() { upstreamFailed.Delete(cache); upstreamFetched.Delete(cache) })
	other := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	l := e.lock("upstream:" + cache)
	l.Lock() // (a fetch under way)
	var wg sync.WaitGroup
	for _, id := range []string{th.ID, other.ID} {
		wg.Add(1)
		go func() { defer wg.Done(); e.refreshUpstream(context.Background(), p, id) }()
	}
	time.Sleep(100 * time.Millisecond) // (both waiting)
	upstreamFetched.Store(cache, time.Now())
	_ = os.RemoveAll(remote)
	l.Unlock()
	wg.Wait()
	for _, id := range []string{th.ID, other.ID} {
		if evs, _ := e.st.RecentEvents(id, []string{"warning"}, 10); len(evs) != 0 {
			t.Errorf("chat %s fetched again: %s", id, evs[0].Payload)
		}
	}
}

// The repositories of a project are refreshed at the same time: each upstream copy gets its
// remote's new commits (run under -race, this is the concurrent path).
func TestRefreshFetchesEveryRepositoryTogether(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	names := []string{"app", "api", "web"}
	var repos []store.Repo
	remotes := map[string]string{}
	for _, n := range names {
		remote := filepath.Join(t.TempDir(), n+".git")
		if err := seedRepo(t.TempDir(), remote, n); err != nil {
			t.Fatal(err)
		}
		remotes[n] = remote
		repos = append(repos, store.Repo{Name: n, URL: remote})
	}
	p := &store.Project{Name: "multi", Repos: repos}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	// a new commit on every remote's default branch
	want := map[string]string{}
	for _, n := range names {
		work := filepath.Join(t.TempDir(), n)
		mustGit(t, "", "clone", "-q", remotes[n], work)
		if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte(n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, work, "add", "-A")
		mustGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "new")
		mustGit(t, work, "push", "-q", "origin", "HEAD")
		want[n] = strings.TrimSpace(mustGit(t, work, "rev-parse", "HEAD"))
		cache := e.upstreamPath(p.ID, n)
		upstreamFetched.Delete(cache)
		t.Cleanup(func() { upstreamFetched.Delete(cache); upstreamFailed.Delete(cache) })
	}
	e.refreshUpstream(context.Background(), p, th.ID)
	for _, n := range names {
		branch := strings.TrimSpace(mustGit(t, remotes[n], "symbolic-ref", "--short", "HEAD"))
		if got := strings.TrimSpace(mustGit(t, e.upstreamPath(p.ID, n), "rev-parse", branch)); got != want[n] {
			t.Errorf("%s: upstream copy at %s, want %s", n, got, want[n])
		}
	}
	if evs, _ := e.st.RecentEvents(th.ID, []string{"warning"}, 10); len(evs) != 0 {
		t.Errorf("warning: %s", evs[0].Payload)
	}
}
