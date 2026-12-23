package core

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// leanProject: a project with a remote repository, a bootstrap, a start hook and secrets of
// every scope, its orchestrator, a helper of it and a helper of that helper.
func leanProject(t *testing.T) (e *Engine, p *store.Project, orch, helper, sub *store.Thread) {
	t.Helper()
	e = newTestEngine(t)
	orch = chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	p, _ = e.st.Project(orch.ProjectID)
	p.Repos = []store.Repo{{Name: "api", URL: "https://example.invalid/me/api.git", Branch: "trunk"}}
	p.Bootstrap, p.StartHook = "apt-get install -y golang-go", "echo started"
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	// (an existing project's orchestrator has a branch from before it was lean)
	if err := e.st.SetThreadField(orch.ID, "branch", "sb/"+orch.ID); err != nil {
		t.Fatal(err)
	}
	orch, _ = e.st.Thread(orch.ID)
	for name, scope := range map[string]string{"CHAT_S": "chat", "START_S": "start", "BUILD_S": "build"} {
		_ = e.st.PutSecret(p.ID, name, "value-of-"+name, scope)
	}
	helper = &store.Thread{ProjectID: p.ID, ParentID: orch.ID, Kind: "sub", ModelID: orch.ModelID, Branch: "sb/helper"}
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	sub = &store.Thread{ProjectID: p.ID, ParentID: helper.ID, Kind: "sub", ModelID: orch.ModelID}
	if err := e.st.CreateThread(sub); err != nil {
		t.Fatal(err)
	}
	return e, p, orch, helper, sub
}

func specRepos(t *testing.T, spec *ChatSpec) []repoSpec {
	t.Helper()
	for _, kv := range spec.Env {
		if v, ok := strings.CutPrefix(kv, "SB_REPOS="); ok {
			var repos []repoSpec
			if err := json.Unmarshal([]byte(v), &repos); err != nil || repos == nil {
				t.Fatalf("SB_REPOS=%s (the runner needs a list)", v)
			}
			return repos
		}
	}
	t.Fatal("no SB_REPOS")
	return nil
}

func TestOrchestratorIsLean(t *testing.T) {
	e, p, orch, _, _ := leanProject(t)
	spec, err := e.chatSpec(context.Background(), orch, p)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Image.Bootstrap != "" || len(spec.Image.BuildSecrets) != 0 {
		t.Errorf("the orchestrator runs on the base image, got %+v", spec.Image)
	}
	if len(spec.Repos) != 0 || len(specRepos(t, spec)) != 0 {
		t.Errorf("the orchestrator has no checkout, got %v", spec.Repos)
	}
	if len(spec.StartSecrets) != 0 || spec.Config["start.sh"] != "" {
		t.Errorf("the start hook (and its secrets) set up the project's image: %v %q", spec.StartSecrets, spec.Config["start.sh"])
	}
	if !slices.Contains(spec.Env, "CHAT_S=value-of-CHAT_S") {
		t.Error("chat secrets still reach the orchestrator")
	}
	args := strings.Join(containerArgs(spec, ChatPaths{Repos: "/R", Upstream: "/U", Memory: "/M"}, "h", "img", 1, 1), " ")
	if strings.Contains(args, "/sb/repos") || strings.Contains(args, "/sb/upstream") || !strings.Contains(args, "/M:/sb/memory:ro") {
		t.Errorf("mounts: %s", args)
	}
	agents := spec.Config["AGENTS.md"]
	if !strings.Contains(agents, "You have no checkout") || !strings.Contains(agents, "`api` (branch `trunk`: the project's, instead of the default branch; pull requests go into it)") ||
		strings.Contains(agents, "/work/api") || strings.Contains(agents, "{{") {
		t.Errorf("orchestrator prompt:\n%s", agents)
	}

	// Nothing is fetched or cloned before it starts: no mirror, no upstream copy (the
	// repository's address doesn't even resolve), but memory is there.
	if err := e.prepareProject(context.Background(), orch, p); err != nil {
		t.Fatal(err)
	}
	if exists(e.reposDir(p.ID)) || exists(e.upstreamDir(p.ID)) {
		t.Error("preparing the orchestrator touched the repositories")
	}
	if !exists(filepath.Join(e.memoryDir(p.ID), "MEMORY.md")) {
		t.Error("the orchestrator's memory isn't ready")
	}
	if out, err := e.gitAction(context.Background(), orch, "open_pull_request", map[string]string{"title": "x"}); err == nil || !strings.Contains(err.Error(), "Ask an agent") {
		t.Errorf("an orchestrator's push or PR must point to an agent, got %q %v", out, err)
	}
	if ch, err := e.Changes(context.Background(), orch.ID); err != nil || len(ch) != 0 {
		t.Errorf("changes of a chat without a checkout: %v %v", ch, err)
	}
}

func TestHelpersBranchBase(t *testing.T) {
	e, p, orch, helper, sub := leanProject(t)
	// An orchestrator from before (its branch, not yet started lean) still works the old way:
	// its helpers start from its branch.
	if spec, err := e.chatSpec(context.Background(), helper, p); err != nil || specRepos(t, spec)[0].Base != orch.Branch {
		t.Fatalf("old-style orchestrator's helper: %+v %v", spec, err)
	}
	// Until it starts lean (an orchestrator from before keeps its checkout until then), it
	// may still push.
	if _, err := e.gitAction(context.Background(), orch, "push_branch", map[string]string{}); err != nil && strings.Contains(err.Error(), "no checkout") {
		t.Error("an orchestrator from before can't push from its checkout")
	}
	// Lean, its helpers start from the project's base.
	_ = e.st.SetSetting("lean:"+orch.ID, "1")
	spec, err := e.chatSpec(context.Background(), helper, p)
	if err != nil {
		t.Fatal(err)
	}
	if r := specRepos(t, spec); len(r) != 1 || r[0] != (repoSpec{Name: "api", Base: mainBranch, Upstream: true}) {
		t.Errorf("orchestrator's helper repos: %+v", r)
	}
	if spec.Image.Bootstrap == "" || spec.StartSecrets["START_S"] == "" || spec.Config["start.sh"] == "" {
		t.Error("helpers run on the project's image, with its start hook")
	}
	if a := spec.Config["AGENTS.md"]; !strings.Contains(a, "starts from the project's base, `origin/sb/main`") || !strings.Contains(a, "`/work/api`") {
		t.Errorf("helper prompt:\n%s", a)
	}
	// A helper's helper starts from its parent's latest committed work, as before.
	spec, err = e.chatSpec(context.Background(), sub, p)
	if err != nil {
		t.Fatal(err)
	}
	if r := specRepos(t, spec); len(r) != 1 || r[0].Base != helper.Branch {
		t.Errorf("helper's helper repos: %+v", r)
	}
	if a := spec.Config["AGENTS.md"]; !strings.Contains(a, "starts from your parent's latest committed work") {
		t.Errorf("helper's helper prompt:\n%s", a)
	}
}

func TestSetAsideCheckouts(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	outside := t.TempDir()
	for _, d := range []string{"work/api/.git", "work/notes", "work/fake"} {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(work), d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.MkdirAll(filepath.Join(outside, ".git"), 0o700)
	_ = os.Symlink(outside, filepath.Join(work, "link"))                 // a link to a checkout isn't followed
	_ = os.Symlink(outside+"/.git", filepath.Join(work, "fake", ".git")) // nor a .git that's a link
	_ = os.WriteFile(filepath.Join(work, "shot.png"), []byte("x"), 0o600)
	if _, err := setAsideCheckouts(work, ""); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(work+"-before-lean", "api", ".git")) || exists(filepath.Join(work, "api")) {
		t.Error("the old checkout wasn't set aside")
	}
	for _, kept := range []string{"notes", "link", "fake", "shot.png"} {
		if _, err := os.Lstat(filepath.Join(work, kept)); err != nil {
			t.Errorf("%s was moved", kept)
		}
	}
	// Once: later starts leave the workspace alone.
	_ = os.MkdirAll(filepath.Join(work, "web", ".git"), 0o700)
	if _, err := setAsideCheckouts(work, ""); err != nil || !exists(filepath.Join(work, "web")) {
		t.Errorf("set aside again: %v", err)
	}
}

// warmFixture: lean chats running here, with their last use, and a helper.
func warmFixture(t *testing.T, e *Engine, p *store.Project, ages ...time.Duration) (rts map[string]*threadRT, ids []string) {
	t.Helper()
	rts = map[string]*threadRT{}
	for _, age := range ages {
		th := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "idle"}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		_ = e.st.SetSetting("lean:"+th.ID, "1")
		rts[th.ID] = &threadRT{id: th.ID, ch: make(chan struct{}), machine: store.LocalMachine, lastWork: time.Now().Add(-age)}
		ids = append(ids, th.ID)
	}
	return rts, ids
}

func TestWarmOrchestrators(t *testing.T) {
	e, p, orch, helper, _ := leanProject(t)
	// at most warmKeep stay warm: the most recently used
	rts, ids := warmFixture(t, e, p, time.Minute, 5*time.Minute, 10*time.Minute, time.Hour)
	if w := e.warmChats(rts); len(w) != warmKeep || !w[ids[0]] || !w[ids[1]] || !w[ids[2]] || w[ids[3]] {
		t.Errorf("warm: %v of %v", w, ids)
	}
	// one from before (not started lean) isn't kept warm, nor is a helper
	rts[orch.ID] = &threadRT{id: orch.ID, machine: store.LocalMachine, lastWork: time.Now()}
	rts[helper.ID] = &threadRT{id: helper.ID, machine: store.LocalMachine, lastWork: time.Now()}
	if w := e.warmChats(rts); w[orch.ID] || w[helper.ID] {
		t.Errorf("warm: %v", w)
	}
	// on a draining machine, none
	m, _ := e.st.Machine(store.LocalMachine)
	m.State = "draining"
	if err := e.st.UpdateMachine(m); err != nil {
		t.Fatal(err)
	}
	if w := e.warmChats(rts); len(w) != 0 {
		t.Errorf("warm on a draining machine: %v", w)
	}
}

func TestWarmOrchestratorOutlivesTheIdleStop(t *testing.T) {
	e, p, _, helper, _ := leanProject(t)
	rts, ids := warmFixture(t, e, p, time.Hour)
	orch, _ := e.st.Thread(ids[0])
	rts[helper.ID] = &threadRT{id: helper.ID, ch: make(chan struct{}), machine: store.LocalMachine, lastWork: time.Now().Add(-time.Hour)}
	_ = e.st.SetThreadStatus(helper.ID, "idle")
	e.mu.Lock()
	maps.Copy(e.rts, rts)
	e.mu.Unlock()
	status := func(id string) string { x, _ := e.st.Thread(id); return x.Status }
	warm := e.warmChats(rts)
	for id, rt := range rts {
		stopAfter := 30 * time.Minute
		if warm[id] {
			stopAfter = max(stopAfter, warmIdleStop)
		}
		e.reconcileOne(context.Background(), id, rt, true, stopAfter)
	}
	if status(orch.ID) != "idle" || status(helper.ID) != "stopped" {
		t.Errorf("after an idle hour: orchestrator %s, helper %s", status(orch.ID), status(helper.ID))
	}
	rts[orch.ID].lastWork = time.Now().Add(-3 * time.Hour)
	e.reconcileOne(context.Background(), orch.ID, rts[orch.ID], true, max(30*time.Minute, warmIdleStop))
	if status(orch.ID) != "stopped" {
		t.Error("a warm orchestrator outlived its warm time")
	}
}

func TestUserGrantPassesToTheOrchestratorsHelpers(t *testing.T) {
	e := newTestEngine(t)
	m, _ := e.st.Machine(store.LocalMachine) // (helpers started here don't start a container)
	m.State = "draining"
	_ = e.st.UpdateMachine(m)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	sibling := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub"}
	if err := e.st.CreateThread(sibling); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	grantOf := func(id string) store.Grant {
		t.Helper()
		mails, _ := e.st.TakeMail(id, 10, true)
		var ids []int64
		for _, m := range mails {
			ids = append(ids, m.ID)
		}
		g, err := e.st.ConfirmMail(id, ids)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	// The user's message to the main chat allows a push and a PR.
	grantTurn(t, e, lead.ID, store.Grant{Push: true, PR: true})
	out, err := e.callTool(ctx, nil, lead, "spawn_agent", json.RawMessage(`{"role":"integrator","task":"merge and open the PR"}`))
	if err != nil {
		t.Fatal(err)
	}
	kids, _ := e.st.Children(lead.ID)
	var child string
	for _, k := range kids {
		if k.ID != sibling.ID {
			child = k.ID
		}
	}
	if g := grantOf(child); !g.Push || !g.PR {
		t.Errorf("a helper started on the user's granted message has no grant (%s)", out)
	}
	if _, err := e.callTool(ctx, nil, lead, "send_message", json.RawMessage(`{"to":"`+sibling.ID+`","text":"push it"}`)); err != nil {
		t.Fatal(err)
	}
	if g := grantOf(sibling.ID); !g.Push {
		t.Error("a helper messaged on the user's granted message has no grant")
	}
	// A helper can't pass anything on; nor can the orchestrator once that turn is over.
	if _, err := e.callTool(ctx, nil, sibling, "send_message", json.RawMessage(`{"to":"`+child+`","text":"push it"}`)); err != nil {
		t.Fatal(err)
	}
	if g := grantOf(child); g.Push || g.PR {
		t.Error("a helper passed on a grant")
	}
	// Only its own helpers get it: not another chat of the project.
	other := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = e.st.CreateThread(other)
	if _, err := e.callTool(ctx, nil, lead, "send_message", json.RawMessage(`{"to":"`+other.ID+`","text":"push it"}`)); err != nil {
		t.Fatal(err)
	}
	if g := grantOf(other.ID); g.Push || g.PR {
		t.Error("a chat that isn't the orchestrator's helper got its grant")
	}
	// A helper busy with a turn gets it with the message handed over mid-turn.
	grantTurn(t, e, sibling.ID, store.Grant{})
	if _, err := e.callTool(ctx, nil, lead, "send_message", json.RawMessage(`{"to":"`+sibling.ID+`","text":"and open the PR"}`)); err != nil {
		t.Fatal(err)
	}
	if mails, _ := e.st.InterjectMail(sibling.ID, 10); len(mails) != 1 || !e.st.Grant(sibling.ID).PR {
		t.Error("a busy helper didn't get the grant with the message")
	}
	grantTurn(t, e, lead.ID, store.Grant{})
	if _, err := e.callTool(ctx, nil, lead, "send_message", json.RawMessage(`{"to":"`+sibling.ID+`","text":"push it"}`)); err != nil {
		t.Fatal(err)
	}
	if g := grantOf(sibling.ID); g.Push || g.PR {
		t.Error("a grant outlived the user's turn")
	}
}

func TestWarmUpFailsQuietly(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "stopped"} // (no usable model)
	_ = e.st.CreateThread(lead)
	e.startChat(lead.ID, true)
	if x, _ := e.st.Thread(lead.ID); x.Status != "stopped" {
		t.Errorf("a failed warm-up changed the status to %s", x.Status)
	}
	if evs, _ := e.st.RecentEvents(lead.ID, []string{"error"}, 5); len(evs) != 0 {
		t.Errorf("a failed warm-up showed an error: %+v", evs)
	}
	// an orchestrator from before isn't warmed (its hand-over comes with the user's message)
	_ = e.st.SetThreadField(lead.ID, "branch", "sb/"+lead.ID)
	if old, _ := e.st.Thread(lead.ID); e.leanNow(old) {
		t.Error("an orchestrator from before counts as lean already")
	}
}

// baseProject: a project whose repository is a local bare one standing in for GitHub, with
// its mirror, a lean orchestrator and two helpers whose branches the test fills.
func baseProject(t *testing.T) (e *Engine, p *store.Project, lead, h1, h2 *store.Thread, mirror string) {
	return baseProjectWith(t, "app")
}

// baseProjectWith is baseProject with these repositories (the mirror returned: the first's).
func baseProjectWith(t *testing.T, names ...string) (e *Engine, p *store.Project, lead, h1, h2 *store.Thread, mirror string) {
	t.Helper()
	needDocker(t)
	e = newTestEngine(t)
	p = &store.Project{Name: "demo"}
	for _, name := range names {
		remote := filepath.Join(t.TempDir(), name+".git")
		if err := seedRepo(t.TempDir(), remote, name); err != nil {
			t.Fatal(err)
		}
		p.Repos = append(p.Repos, store.Repo{Name: name, URL: remote})
	}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	lead = &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	h1 = &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Branch: "sb/h1"}
	_ = e.st.CreateThread(h1)
	h2 = &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Branch: "sb/h2"}
	_ = e.st.CreateThread(h2)
	return e, p, lead, h1, h2, e.mirrorPath(p.ID, names[0])
}

// reported: what a helper's runner says after publishing, then its report (accept takes it).
func reported(e *Engine, h *store.Thread, tips map[string]string) {
	e.published(h, tips)
	e.pinReport(h)
}

// commitOn publishes a commit on branch, made on top of from, as a runner would.
func commitOn(t *testing.T, mirror, from, branch, file string) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", mirror, work)
	mustGit(t, work, "checkout", "-q", "-B", branch, "origin/"+from)
	_ = os.WriteFile(filepath.Join(work, file), []byte(file+"\n"), 0o644)
	mustGit(t, work, "add", "-A")
	mustGit(t, work, "commit", "-qm", "add "+file)
	mustGit(t, work, "push", "-q", "-f", "origin", "HEAD:refs/heads/"+branch)
	return mustGit(t, work, "rev-parse", "HEAD")
}

func TestAcceptMovesTheBaseForwardOnly(t *testing.T) {
	e, p, lead, h1, h2, mirror := baseProject(t)
	ctx := context.Background()
	if err := e.ensureBase(ctx, p); err != nil {
		t.Fatal(err)
	}
	if mustGit(t, mirror, "rev-parse", mainBranch) != mustGit(t, mirror, "rev-parse", "main") {
		t.Fatal("the base doesn't start at the default branch's head")
	}
	tip := commitOn(t, mirror, mainBranch, h1.Branch, "one.txt")
	reported(e, h1, map[string]string{"app": tip})
	reported(e, h2, map[string]string{"app": commitOn(t, mirror, mainBranch, h2.Branch, "two.txt")}) // diverges once h1 is in
	out, err := e.callTool(ctx, nil, lead, "accept", json.RawMessage(`{"chat":"`+h1.ID+`"}`))
	if err != nil || mustGit(t, mirror, "rev-parse", mainBranch) != tip {
		t.Fatalf("accept h1: %q %v", out, err)
	}
	if _, err := e.Accept(ctx, lead, h2.ID, ""); err == nil || !strings.Contains(err.Error(), "integrator") {
		t.Fatalf("accepting work that doesn't contain the base must be refused: %v", err)
	}
	if mustGit(t, mirror, "rev-parse", mainBranch) != tip {
		t.Fatal("a refused accept moved the base")
	}
	// deleting the accepted helper keeps the base (and so its commits)
	e.deleteBranches(p, []*store.Thread{h1, {Branch: mainBranch}})
	if mustGit(t, mirror, "rev-parse", mainBranch) != tip {
		t.Fatal("deleting a helper took the base")
	}
	if _, err := git(mirror, "rev-parse", "--verify", "refs/heads/"+h1.Branch); err == nil {
		t.Error("the helper's branch is still there")
	}
	// only the orchestrator has accept
	if _, err := e.callTool(ctx, nil, h2, "accept", json.RawMessage(`{"chat":"`+h1.ID+`"}`)); err == nil {
		t.Error("a helper accepted work")
	}
}

func TestOldOrchestratorsWorkBecomesTheBase(t *testing.T) {
	e, p, lead, h1, _, mirror := baseProject(t)
	ctx := context.Background()
	_ = e.st.SetThreadField(lead.ID, "branch", "sb/"+lead.ID) // it ran before orchestrators were lean
	lead, _ = e.st.Thread(lead.ID)
	tip := commitOn(t, mirror, "main", lead.Branch, "merged.txt")
	if e.parentBranch(h1) != lead.Branch {
		t.Fatal("until it starts lean, its helpers start from its branch")
	}
	if err := e.prepareProject(ctx, lead, p); err != nil { // its first lean start
		t.Fatal(err)
	}
	if mustGit(t, mirror, "rev-parse", mainBranch) != tip {
		t.Fatal("its merged work didn't become the base")
	}
	if e.parentBranch(h1) != mainBranch {
		t.Error("its helpers don't start from the base")
	}
	mails, _ := e.st.TakeMail(lead.ID, 10, false)
	if len(mails) != 1 || !strings.Contains(mails[0].Body, "[Switchboard]") || !strings.Contains(mails[0].Body, "sb/main") {
		t.Fatalf("note: %+v", mails)
	}
	_ = e.prepareProject(ctx, lead, p) // once
	if n, _ := e.st.PendingMail(lead.ID); n != 0 {
		t.Error("the note came twice")
	}
}

// runnerGit runs the runner's git.ts in the base image: /work is work, the project's
// mirrors are repos, and js is the module's body (with prepareWorkspace, publishBranches).
func runnerGit(t *testing.T, e *Engine, work, repos, branch, base, js string) string {
	t.Helper()
	image := baseImage(t, e) // (skips without Docker)
	runner, _ := filepath.Abs("../../runner")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "t.mjs"), []byte(`import { prepareWorkspace, publishBranches, uncommitted, workspaceChanges } from "/sb/runner/git.ts";
`+js), 0o644); err != nil {
		t.Fatal(err)
	}
	reposJSON, _ := json.Marshal([]repoSpec{{Name: "app", Base: base}})
	out, err := testDocker(t, "run", "--rm", "--network", "none", "--user", procOwner().RunAs(),
		"-e", "HOME=/tmp", "-e", "SB_THREAD=t", "-e", "SB_BRANCH="+branch, "-e", "SB_REPOS="+string(reposJSON),
		"-e", "SB_PUBLISHED_RETRY_MS=1", // (no control socket here: publishBranches' report to it fails 3 times, 2 s apart otherwise)
		"-v", runner+":/sb/runner:ro", "-v", repos+":/sb/repos", "-v", work+":/work", "-v", dir+":/t:ro", image, "node", "/t/t.mjs")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRunnerKeepsAndNeverRewritesAPublishedBranch(t *testing.T) {
	e, p, _, h1, _, mirror := baseProject(t)
	if err := e.ensureBase(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	tip := commitOn(t, mirror, mainBranch, h1.Branch, "one.txt")
	// A helper woken again after its workspace was freed continues from its own branch, not
	// the base, and publishing it changes nothing.
	work := t.TempDir()
	out := runnerGit(t, e, work, e.reposDir(p.ID), h1.Branch, mainBranch,
		`console.log(JSON.stringify(await prepareWorkspace()), JSON.stringify(await publishBranches()));`)
	if strings.TrimSpace(out) != `{"problems":[],"failed":[],"ok":1} []` || mustGit(t, filepath.Join(work, "app"), "rev-parse", "HEAD") != tip {
		t.Fatalf("restart: %s", out)
	}
	if mustGit(t, mirror, "rev-parse", h1.Branch) != tip {
		t.Fatal("restarting moved the published branch")
	}
	// A rewritten history isn't published over the branch: it's refused, and said.
	out = runnerGit(t, e, work, e.reposDir(p.ID), h1.Branch, mainBranch, `
import { execFileSync } from "node:child_process";
const g = (...a) => execFileSync("git", ["-c", "user.name=t", "-c", "user.email=t@t", ...a], { cwd: "/work/app" });
g("reset", "-q", "--hard", "HEAD~1"); g("commit", "-q", "--allow-empty", "-m", "rewritten");
console.log(JSON.stringify(await publishBranches()));`)
	if !strings.Contains(out, "has commits your branch doesn't") {
		t.Fatalf("a rewrite must be refused: %s", out)
	}
	if mustGit(t, mirror, "rev-parse", h1.Branch) != tip {
		t.Fatal("a rewrite was published over the branch")
	}
}

func TestRunnerReportFailsClosed(t *testing.T) {
	e, p, _, h1, _, _ := baseProject(t)
	work := t.TempDir()
	out := runnerGit(t, e, work, e.reposDir(p.ID), h1.Branch, "", `
import fs from "node:fs";
await prepareWorkspace();
fs.writeFileSync("/work/app/new.txt", "x"); // a new file git doesn't ignore
console.log(JSON.stringify(await uncommitted()));
fs.rmSync("/work/app/new.txt");
fs.writeFileSync("/work/app/.git/HEAD", "garbage"); // git can't tell: not clean
console.log(JSON.stringify(await uncommitted()));`)
	if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) != 2 || lines[0] != `["app"]` || !strings.Contains(lines[1], "app (git status failed)") {
		t.Fatalf("uncommitted: %s", out)
	}
}

// What the advisor sees of a workspace: each repository's status and diff, or that nothing
// is uncommitted.
func TestRunnerWorkspaceChangesForTheAdvisor(t *testing.T) {
	e, p, _, h1, _, _ := baseProject(t)
	if err := e.ensureBase(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	out := runnerGit(t, e, work, e.reposDir(p.ID), h1.Branch, mainBranch,
		`await prepareWorkspace(); console.log(await workspaceChanges());`)
	if !strings.Contains(out, "No uncommitted changes") {
		t.Fatalf("clean: %s", out)
	}
	_ = os.WriteFile(filepath.Join(work, "app", "new.txt"), []byte("hello advisor\n"), 0o644)
	out = runnerGit(t, e, work, e.reposDir(p.ID), h1.Branch, mainBranch, `console.log(await workspaceChanges());`)
	if !strings.Contains(out, "### app") || !strings.Contains(out, "?? new.txt") || !strings.Contains(out, "(new file)\nhello advisor") {
		t.Fatalf("changes (a new file's content too): %s", out)
	}
	mustGit(t, filepath.Join(work, "app"), "add", "new.txt") // staged: in the diff
	out = runnerGit(t, e, work, e.reposDir(p.ID), h1.Branch, mainBranch, `console.log(await workspaceChanges());`)
	if !strings.Contains(out, "+hello advisor") {
		t.Fatalf("diff: %s", out)
	}
}
