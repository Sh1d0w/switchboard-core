package core

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// gitContainersRunAsRoot makes this test's git containers run as root: a supported chat-user
// config (ResolveChatUser), and the one that works wherever the Docker VM shows every mounted
// file as root's (an agent container) — there the project's 0700 mirrors would be unreadable
// as this process's user.
func gitContainersRunAsRoot(t *testing.T, e *Engine, p *store.Project) {
	t.Helper()
	SetChatUser(0, 0)
	t.Cleanup(func() { SetChatUser(os.Getuid(), os.Getgid()) })
	if err := writeMarker(e.reposDir(p.ID)+".owner", Owner{0, 0}); err != nil {
		t.Fatal(err)
	}
}

// Retention leaves a chat whose committed work isn't in the project's base, its parent's
// branch or upstream yet: deleting it would lose that work. Work that's in one of them (as an
// ancestor: what git in the container decides, not an equal tip) lets the chat go.
func TestRetentionKeepsUnacceptedWork(t *testing.T) {
	e, p, parent, remote := newRepoProject(t)
	gitContainersRunAsRoot(t, e, p)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mirror := e.mirrorPath(p.ID, "app")
	up := e.upstreamPath(p.ID, "app") // the host-only upstream copy
	if !exists(up) {
		_ = os.MkdirAll(filepath.Dir(up), 0o700)
		mustGit(t, "", "clone", "-q", "--bare", remote, up)
	}
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", mirror, work)
	mustGit(t, work, "remote", "add", "up", up)
	// in the parent's branch: the helper's commit, then the parent's on top
	mustGit(t, work, "checkout", "-q", "-b", "sb/h2", "origin/main")
	inParentTip := commit(t, work, "a helper's work the parent took")
	commit(t, work, "the parent's own")
	mustGit(t, work, "push", "-q", "-f", "origin", "sb/h2:refs/heads/"+parent.Branch, inParentTip+":refs/heads/sb/h2")
	// upstream: the helper's commit, and a later one, are on an upstream branch
	mustGit(t, work, "checkout", "-q", "-b", "sb/h3", "origin/main")
	upTip := commit(t, work, "a helper's work that went upstream")
	commit(t, work, "more upstream")
	mustGit(t, work, "push", "-q", "up", "sb/h3:refs/heads/feature")
	mustGit(t, work, "push", "-q", "origin", upTip+":refs/heads/sb/h3")
	// nowhere yet
	mustGit(t, work, "checkout", "-q", "-b", "sb/h1", "origin/main")
	mine := commit(t, work, "the helper's own work")
	mustGit(t, work, "push", "-q", "origin", "sb/h1", "origin/main:refs/heads/sb/main")

	add := func(branch string) *store.Thread {
		th := &store.Thread{ProjectID: p.ID, ParentID: parent.ID, Kind: "sub", Branch: branch, Archived: true, Disk: diskFreed, MachineID: store.LocalMachine}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE threads SET updated=? WHERE id=?`, time.Now().Add(-40*24*time.Hour).UnixMilli(), th.ID); err != nil {
			t.Fatal(err)
		}
		return th
	}
	unaccepted, inParent, upstream := add("sb/h1"), add("sb/h2"), add("sb/h3")
	_ = e.SetRetentionDays(30)
	e.applyRetention()
	for name, th := range map[string]*store.Thread{"in its parent's branch": inParent, "upstream": upstream} {
		if _, err := e.st.Thread(th.ID); err == nil {
			t.Errorf("a chat whose work is %s wasn't deleted", name)
		}
	}
	if _, err := e.st.Thread(unaccepted.ID); err != nil {
		t.Fatal("a chat with unaccepted work was deleted")
	}
	evs, _ := e.st.RecentEvents(unaccepted.ID, []string{"error"}, 5)
	if len(evs) != 1 || !strings.Contains(string(evs[0].Payload), "isn't in the project base or upstream") {
		t.Errorf("notice: %d events", len(evs))
	}
	e.applyRetention() // said once
	if evs, _ := e.st.RecentEvents(unaccepted.ID, []string{"error"}, 5); len(evs) != 1 {
		t.Errorf("the notice was given again: %d", len(evs))
	}
	// accepted, and the base moved on past it
	mustGit(t, work, "checkout", "-q", "sb/h1")
	commit(t, work, "the next accepted work")
	mustGit(t, work, "push", "-q", "-f", "origin", "sb/h1:refs/heads/sb/main", mine+":refs/heads/sb/h1")
	e.applyRetention()
	if _, err := e.st.Thread(unaccepted.ID); err == nil {
		t.Error("accepted, yet not deleted")
	}
}

// Retention judges accepted work by patch, not by commit id: a branch merged by squash, by
// rebase, or into a rebuilt history (the same changes under new ids) is accepted and the chat
// goes; a branch whose commits are nowhere is still held, and a chat whose workspace holds
// unsaved work is still held with its notice. (The ~24 archived chats this project held from
// 2026-12-06 were merged into a rebuilt upstream history: every patch was upstream, no commit
// id was, and the old exact-id check kept them forever.)
func TestRetentionAcceptsWorkMergedByPatch(t *testing.T) {
	e, p, parent, remote := newRepoProject(t)
	gitContainersRunAsRoot(t, e, p)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mirror := e.mirrorPath(p.ID, "app")
	up := e.upstreamPath(p.ID, "app") // the host-only upstream copy
	if !exists(up) {
		_ = os.MkdirAll(filepath.Dir(up), 0o700)
		mustGit(t, "", "clone", "-q", "--bare", remote, up)
	}
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", mirror, work)
	upw := filepath.Join(t.TempDir(), "u") // a working copy of the upstream copy
	mustGit(t, "", "clone", "-q", up, upw)
	base := mustGit(t, work, "rev-parse", "origin/main")
	mustGit(t, work, "push", "-q", "origin", "origin/main:refs/heads/sb/main")
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", "-A")
	}
	commitAll := func(dir, msg string) string {
		t.Helper()
		mustGit(t, dir, "add", "-A")
		return commit(t, dir, msg)
	}
	writePatch := func(name, out string) string {
		t.Helper()
		f := filepath.Join(t.TempDir(), name)
		// (mustGit trims its output: the diff's last line needs its newline back for git apply)
		if err := os.WriteFile(f, []byte(out+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return f
	}

	// squashed into the project's base: sb/main takes the branch's whole net change as one commit
	mustGit(t, work, "checkout", "-q", "-b", "sb/sqm", "origin/main")
	write(work, "sqm1.txt", "sqm one\n")
	commitAll(work, "sqm one")
	write(work, "sqm2.txt", "sqm two\n")
	commitAll(work, "sqm two")
	mustGit(t, work, "push", "-q", "origin", "sb/sqm")
	mustGit(t, work, "checkout", "-q", "origin/main")
	mustGit(t, work, "apply", writePatch("sqm.patch", mustGit(t, work, "diff", base, "sb/sqm")))
	commitAll(work, "accept: the sqm work as one commit")
	mustGit(t, work, "push", "-q", "origin", "HEAD:refs/heads/sb/main")

	// squash-merged upstream: upstream's main gains one commit with the branch's whole net change
	mustGit(t, work, "checkout", "-q", "-b", "sb/sq", "origin/main")
	write(work, "sq1.txt", "sq one\n")
	commitAll(work, "sq one")
	write(work, "sq2.txt", "sq two\n")
	commitAll(work, "sq two")
	mustGit(t, work, "push", "-q", "origin", "sb/sq")
	mustGit(t, upw, "apply", writePatch("sq.patch", mustGit(t, work, "diff", base, "sb/sq")))
	commitAll(upw, "Merge sb/sq (squashed)")
	mustGit(t, upw, "push", "-q", "origin", "main")

	// rebase-merged upstream: upstream's main gains the branch's commits one by one, new ids
	mustGit(t, work, "checkout", "-q", "-b", "sb/rb", "origin/main")
	write(work, "rb1.txt", "rb one\n")
	commitAll(work, "rb one")
	write(work, "rb2.txt", "rb two\n")
	commitAll(work, "rb two")
	mustGit(t, work, "push", "-q", "origin", "sb/rb")
	write(upw, "rb1.txt", "rb one\n")
	commitAll(upw, "rb one (rebased)")
	write(upw, "rb2.txt", "rb two\n")
	commitAll(upw, "rb two (rebased)")
	mustGit(t, upw, "push", "-q", "origin", "main")

	// a rebuilt history: a branch with no commit in common with upstream at all, merges and all
	fresh := filepath.Join(t.TempDir(), "rw")
	mustGit(t, "", "init", "-q", "-b", "main", fresh)
	write(fresh, "rwbase.txt", "the rewritten base\n")
	commitAll(fresh, "root")
	mustGit(t, fresh, "checkout", "-q", "-b", "side")
	write(fresh, "rwside.txt", "a side line\n")
	commitAll(fresh, "side")
	mustGit(t, fresh, "checkout", "-q", "main")
	write(fresh, "rw1.txt", "rw one\n")
	commitAll(fresh, "rw one")
	write(fresh, "rw2.txt", "rw two\n")
	commitAll(fresh, "rw two")
	mustGit(t, fresh, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-edit", "side")
	mustGit(t, fresh, "push", "-q", mirror, "main:refs/heads/sb/rw")
	write(upw, "rwbase.txt", "the rewritten base\n")
	commitAll(upw, "rebuilt: base")
	write(upw, "rw1.txt", "rw one\n")
	commitAll(upw, "rebuilt: one")
	write(upw, "rw2.txt", "rw two\n")
	commitAll(upw, "rebuilt: two")
	write(upw, "rwside.txt", "a side line\n")
	commitAll(upw, "rebuilt: side")
	mustGit(t, upw, "push", "-q", "origin", "main")

	// nowhere yet, and one whose workspace keeps unsaved work
	mustGit(t, work, "checkout", "-q", "-b", "sb/nowhere", "origin/main")
	write(work, "feature.txt", "work that went nowhere\n")
	commitAll(work, "nowhere")
	mustGit(t, work, "push", "-q", "origin", "sb/nowhere")
	mustGit(t, work, "checkout", "-q", "-b", "sb/unsaved", "origin/main")
	write(work, "unsaved.txt", "the workspace keeps unsaved work\n")
	commitAll(work, "unsaved")
	mustGit(t, work, "push", "-q", "origin", "sb/unsaved")

	add := func(branch, disk string) *store.Thread {
		th := &store.Thread{ProjectID: p.ID, ParentID: parent.ID, Kind: "sub", Branch: branch, Archived: true, Disk: disk, MachineID: store.LocalMachine}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE threads SET updated=? WHERE id=?`, time.Now().Add(-40*24*time.Hour).UnixMilli(), th.ID); err != nil {
			t.Fatal(err)
		}
		return th
	}
	sqm := add("sb/sqm", diskFreed)
	sq := add("sb/sq", diskFreed)
	rb := add("sb/rb", diskFreed)
	rw := add("sb/rw", diskFreed)
	nowhere := add("sb/nowhere", diskFreed)
	unsaved := add("sb/unsaved", diskKept)
	_ = e.SetRetentionDays(30)
	e.applyRetention()
	for name, th := range map[string]*store.Thread{
		"squashed into the project's base": sqm, "squashed upstream": sq,
		"rebased upstream": rb, "rebuilt into upstream's history": rw,
	} {
		if _, err := e.st.Thread(th.ID); err == nil {
			t.Errorf("a chat whose work is %s wasn't deleted", name)
		}
	}
	if _, err := e.st.Thread(nowhere.ID); err != nil {
		t.Fatal("a chat with unmerged work was deleted")
	}
	evs, _ := e.st.RecentEvents(nowhere.ID, []string{"error"}, 5)
	if len(evs) != 1 || !strings.Contains(string(evs[0].Payload), "isn't in the project base or upstream") {
		t.Errorf("notice for the unmerged chat: %d events", len(evs))
	}
	if _, err := e.st.Thread(unsaved.ID); err != nil {
		t.Fatal("a chat whose workspace holds unsaved work was deleted")
	}
	evs, _ = e.st.RecentEvents(unsaved.ID, []string{"error"}, 5)
	if len(evs) != 1 || !strings.Contains(string(evs[0].Payload), "holds unsaved work") {
		t.Errorf("notice for the unsaved-work chat: %d events", len(evs))
	}
}
