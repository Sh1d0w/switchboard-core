package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func head(t *testing.T, mirror, ref string) string {
	t.Helper()
	out, _ := git(mirror, "rev-parse", "-q", "--verify", ref)
	return out
}

func TestAcceptTakesWhatWasReported(t *testing.T) {
	e, p, lead, h1, _, mirror := baseProject(t)
	ctx := context.Background()
	if err := e.ensureBase(ctx, p); err != nil {
		t.Fatal(err)
	}
	reportedTip := commitOn(t, mirror, mainBranch, h1.Branch, "one.txt")
	reported(e, h1, map[string]string{"app": reportedTip})
	later := commitOn(t, mirror, h1.Branch, h1.Branch, "later.txt") // published after the report
	e.published(h1, map[string]string{"app": later})
	if _, err := e.Accept(ctx, lead, h1.ID, ""); err != nil || head(t, mirror, mainBranch) != reportedTip {
		t.Fatalf("accept takes the reported commit, not a later one: %v", err)
	}
	if _, err := e.Accept(ctx, lead, h1.ID, later[:10]); err != nil || head(t, mirror, mainBranch) != later {
		t.Fatalf("accept of a named commit: %v", err)
	}
	other := commitOn(t, mirror, "main", "sb/elsewhere", "x.txt")
	if _, err := e.Accept(ctx, lead, h1.ID, other); err == nil || !strings.Contains(err.Error(), "isn't on") {
		t.Fatalf("a commit that isn't on the helper's branch: %v", err)
	}
	if head(t, mirror, mainBranch) != later {
		t.Fatal("a refused accept moved the base")
	}
	if e.st.Setting(baseKey(p, "app")) != later {
		t.Error("the base's tip isn't recorded")
	}
}

func TestAcceptResults(t *testing.T) {
	e, p, lead, h1, h2, mirror := baseProject(t)
	ctx := context.Background()
	if _, err := e.Accept(ctx, lead, h1.ID, ""); err == nil || !strings.Contains(err.Error(), "hasn't published") {
		t.Fatalf("nothing published: %v", err)
	}
	tip := commitOn(t, mirror, "main", h1.Branch, "one.txt")
	e.published(h1, map[string]string{"app": tip})
	if _, err := e.Accept(ctx, lead, h1.ID, ""); err == nil || !strings.Contains(err.Error(), "hasn't reported") {
		t.Fatalf("published, not reported: %v", err)
	}
	e.pinReport(h1)
	if _, err := e.Accept(ctx, lead, h1.ID, ""); err != nil {
		t.Fatal(err)
	}
	// work the base already has (behind it): nothing to do, not a refusal
	reported(e, h2, map[string]string{"app": head(t, mirror, "main")})
	if out, err := e.Accept(ctx, lead, h2.ID, ""); err != nil || !strings.Contains(out, "Nothing to accept") {
		t.Fatalf("behind the base: %q %v", out, err)
	}
	// only the orchestrator's own helpers
	sub := &store.Thread{ProjectID: p.ID, ParentID: h1.ID, Kind: "sub", Branch: "sb/h3"}
	_ = e.st.CreateThread(sub)
	chat := &store.Thread{ProjectID: p.ID, Kind: "chat", Branch: "sb/c1"}
	_ = e.st.CreateThread(chat)
	for _, x := range []*store.Thread{sub, chat} {
		reported(e, x, map[string]string{"app": tip})
		if _, err := e.Accept(ctx, lead, x.ID, ""); err == nil || !strings.Contains(err.Error(), "isn't one of your agents") {
			t.Errorf("accepting %s's work: %v", x.Kind, err)
		}
	}
}

func TestAcceptIsAllOrNone(t *testing.T) {
	e, p, lead, h1, _, app := baseProjectWith(t, "app", "web")
	ctx := context.Background()
	if err := e.ensureBase(ctx, p); err != nil {
		t.Fatal(err)
	}
	web := e.mirrorPath(p.ID, "web")
	before := head(t, app, mainBranch)
	reported(e, h1, map[string]string{
		"app": commitOn(t, app, mainBranch, h1.Branch, "a.txt"),
		"web": commitOn(t, web, mainBranch, h1.Branch, "w.txt"),
	})
	// web's base can't be written (as if something held it): app's move is taken back
	lock := filepath.Join(web, "refs", "heads", "sb", "main.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Accept(ctx, lead, h1.ID, ""); err == nil {
		t.Fatal("accept went through with web's base locked")
	}
	if head(t, app, mainBranch) != before || e.st.Setting(baseKey(p, "app")) != before {
		t.Fatal("app's base moved although web's couldn't")
	}
	_ = os.Remove(lock)
	if _, err := e.Accept(ctx, lead, h1.ID, ""); err != nil || head(t, app, mainBranch) == before {
		t.Fatalf("accept after the lock went: %v", err)
	}
}

// sb/main an agent made before the base was first recorded is taken only when it is the
// upstream copy's default branch commit; anything else is set back to that before it's
// recorded. Once recorded, a sb/main that went is put back, not made again.
func TestBaseIsUpstreamsWhenFirstRecorded(t *testing.T) {
	e, p, _, _, _, mirror := baseProject(t)
	ctx := context.Background()
	want := head(t, mirror, "main")
	stray := commitOn(t, mirror, "main", mainBranch, "agents.txt") // (sb/main made by an agent)
	if err := e.ensureBase(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := e.st.Setting(baseKey(p, "app")); got != want || head(t, mirror, mainBranch) != want {
		t.Fatalf("recorded %s, sb/main at %s; upstream's is %s (the agent's %s)", got, head(t, mirror, mainBranch), want, stray)
	}
	// recorded: an agent's sb/main that's gone comes back as recorded, not as upstream's head
	mustGit(t, mirror, "update-ref", "refs/heads/"+mainBranch, stray)
	_ = e.st.SetSetting(baseKey(p, "app"), stray) // (as if accepted)
	mustGit(t, mirror, "update-ref", "-d", "refs/heads/"+mainBranch)
	if err := e.ensureBase(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := e.st.Setting(baseKey(p, "app")); got != stray {
		t.Errorf("the record was replaced: %s", got)
	}
	e.guardRefs(ctx, p)
	if head(t, mirror, mainBranch) != stray {
		t.Errorf("sb/main wasn't put back: %s", head(t, mirror, mainBranch))
	}
}

func TestBaseOnARepositoryWithNoCommits(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "empty.git")
	mustGit(t, "", "init", "-q", "--bare", "-b", "main", remote)
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	_ = e.st.CreateProject(p)
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := e.ensureBase(ctx, p); err != nil || e.st.Setting(baseKey(p, "app")) != "" {
		t.Fatalf("no commits: no base, no error: %v", err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Branch: "sb/h1"}
	_ = e.st.CreateThread(h)
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "init", "-q", "-b", h.Branch, work)
	_ = os.WriteFile(filepath.Join(work, "f"), []byte("x"), 0o644)
	mustGit(t, work, "add", "-A")
	mustGit(t, work, "commit", "-qm", "first")
	mirror := e.mirrorPath(p.ID, "app")
	mustGit(t, work, "push", "-q", mirror, "HEAD:refs/heads/"+h.Branch)
	reported(e, h, map[string]string{"app": mustGit(t, work, "rev-parse", "HEAD")})
	if _, err := e.Accept(ctx, lead, h.ID, ""); err != nil || head(t, mirror, mainBranch) == "" {
		t.Fatalf("accept makes the base when there's none: %v", err)
	}
}

func TestGuardPutsBackWhatAgentsChanged(t *testing.T) {
	e, p, lead, h1, h2, mirror := baseProject(t)
	ctx := context.Background()
	if err := e.ensureBase(ctx, p); err != nil {
		t.Fatal(err)
	}
	base := head(t, mirror, mainBranch)
	tip := commitOn(t, mirror, mainBranch, h1.Branch, "one.txt")
	e.published(h1, map[string]string{"app": tip})
	stray := commitOn(t, mirror, "main", "sb/stray", "stray.txt")
	// a helper moves the base, and rewrites another chat's branch
	mustGit(t, mirror, "update-ref", "refs/heads/"+mainBranch, stray)
	mustGit(t, mirror, "update-ref", "refs/heads/"+h1.Branch, stray)
	// (and another moves its own branch forward: that's fine)
	forward := commitOn(t, mirror, mainBranch, h2.Branch, "two.txt")
	e.published(h2, map[string]string{"app": base})
	e.guardRefs(ctx, p)
	if head(t, mirror, mainBranch) != base || head(t, mirror, h1.Branch) != tip {
		t.Fatalf("not put back: base %s, h1 %s", head(t, mirror, mainBranch), head(t, mirror, h1.Branch))
	}
	if head(t, mirror, h2.Branch) != forward {
		t.Error("a branch that moved forward was put back")
	}
	evs, _ := e.st.RecentEvents(lead.ID, []string{"error"}, 10)
	var said []string
	for _, ev := range evs {
		var m map[string]string
		_ = json.Unmarshal(ev.Payload, &m)
		said = append(said, m["message"])
	}
	if all := strings.Join(said, "\n"); !strings.Contains(all, "Branch sb/main in app was changed outside Switchboard") || !strings.Contains(all, h1.Branch) {
		t.Errorf("the user wasn't told: %q", all)
	}
	// a helper starting puts it back too
	mustGit(t, mirror, "update-ref", "refs/heads/"+mainBranch, stray)
	if err := e.prepareProject(ctx, h2, p); err != nil || head(t, mirror, mainBranch) != base {
		t.Fatalf("a helper start didn't guard the base: %v", err)
	}
	// deleting the project forgets the recorded tips
	if _, err := e.st.DeleteProject(p.ID); err != nil || e.st.Setting(baseKey(p, "app")) != "" {
		t.Errorf("recorded base after deleting the project: %v", err)
	}
}

func TestSetAsideNamesUnsavedWork(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image, _, err := e.EnsureBaseImage(context.Background(), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := seedRepo(t.TempDir(), remote, "x"); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(t.TempDir(), "work")
	for _, name := range []string{"clean", "dirty", "unpublished", "broken"} {
		mustGit(t, "", "clone", "-q", remote, filepath.Join(work, name))
	}
	_ = os.WriteFile(filepath.Join(work, "dirty", "README.md"), []byte("changed\n"), 0o644)
	_ = os.WriteFile(filepath.Join(work, "unpublished", "new.txt"), []byte("x\n"), 0o644)
	mustGit(t, filepath.Join(work, "unpublished"), "add", "-A")
	mustGit(t, filepath.Join(work, "unpublished"), "commit", "-qm", "never pushed")
	_ = os.WriteFile(filepath.Join(work, "broken", ".git", "HEAD"), []byte("garbage"), 0o644) // git can't look: named
	// set aside before, without the marker, by an earlier version
	_ = os.MkdirAll(filepath.Join(work+"-before-lean", "clean"), 0o700)
	dirty, err := setAsideCheckouts(work, image)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(dirty, " ") != "broken dirty unpublished" {
		t.Fatalf("unsaved: %v", dirty)
	}
	// the list is kept with the marker: a start after one that failed still has it
	again, err := setAsideCheckouts(work, image)
	if err != nil || strings.Join(again, " ") != "broken dirty unpublished" {
		t.Fatalf("kept list: %v %v", again, err)
	}
}

func TestGrantsArrivingWhileWaitingAndOldOnes(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub"}
	_ = e.st.CreateThread(h)
	grantTurn(t, e, h.ID, store.Grant{}) // the helper's turn, without permission, waiting
	_ = e.st.PutMail(&store.Mail{ThreadID: h.ID, FromThread: lead.ID, Kind: "agent", Body: "push it", Grant: store.Grant{Push: true}, PassedOn: true})
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	if out, err := e.callTool(context.Background(), rt, h, "wait_for_messages", json.RawMessage(`{"timeout_seconds":1}`)); err != nil || !strings.Contains(out, "push it") {
		t.Fatalf("wait: %q %v", out, err)
	}
	if !e.st.Grant(h.ID).Push {
		t.Error("a grant in a message taken while waiting didn't join the turn")
	}
	// an agent's message carries no files, whatever it claims
	m := &store.Mail{ThreadID: h.ID, FromThread: lead.ID, Kind: "agent", Body: "x", PassedOn: true, Grant: store.Grant{PR: true},
		Attachments: []store.Attachment{{SHA: "abc", Name: "f"}}}
	_ = e.st.PutMail(m)
	if mails, _ := e.st.TakeMail(h.ID, 10, false); len(mails) != 1 || len(mails[0].Attachments) != 0 {
		t.Errorf("attachments on an agent's message: %+v", mails)
	}
	_ = time.Now
}

// A chat working on another machine publishes there; its commits reach this copy when its
// turn ends. Until then guard must not call its newer tip lost (nor touch its branch).
func TestGuardWaitsForAMachinesTip(t *testing.T) {
	e := &Engine{rts: map[string]*threadRT{}}
	local := &store.Thread{ID: "th_l", Status: "running"}
	remote := &store.Thread{ID: "th_r", Status: "running"}
	idle := &store.Thread{ID: "th_i", Status: "idle"}
	e.rts[local.ID] = &threadRT{machine: store.LocalMachine}
	e.rts[remote.ID] = &threadRT{machine: "mc_1"}
	e.rts[idle.ID] = &threadRT{machine: "mc_1"}
	for th, want := range map[*store.Thread]string{local: "forward", remote: "syncing", idle: "forward", {ID: "th_none", Status: "running"}: "forward"} {
		if got := e.tipCheck(th); got != want {
			t.Errorf("%s: %s, want %s", th.ID, got, want)
		}
	}
}
