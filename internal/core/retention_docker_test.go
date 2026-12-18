package core

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// gitContainersRunAsRoot makes this test's git containers run as root where they must be: an
// agent container's Docker VM shows every mounted file as root's, so the project's 0700
// mirrors are unreadable as this process's user inside a container and the git containers run
// as root (matching the VM's view). A host that keeps UIDs — CI, a local daemon — lets them
// run as this process's user, the fixtures' owner: root there, with --cap-drop ALL, can't
// traverse a 0700 dir of another user's, and even with capabilities git refuses another
// user's repository (dubious ownership). Probed with a container before choosing.
func gitContainersRunAsRoot(t *testing.T, e *Engine, p *store.Project) {
	t.Helper()
	image, _, err := e.EnsureBaseImage(context.Background(), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	uid, gid := os.Getuid(), os.Getgid()
	_, err = docker(ctx, "run", "--rm", "--pull=never", "--network", "none",
		"--user", strconv.Itoa(uid)+":"+strconv.Itoa(gid), "--cap-drop", "ALL",
		"-v", e.reposDir(p.ID)+":/x:ro", image, "sh", "-c", "cd /x")
	if err == nil {
		return // (a container as this process's user reads the fixtures: the default flow, as in production)
	}
	prev := ChatTarget()
	SetChatUser(0, 0)
	t.Cleanup(func() {
		SetChatUser(prev.UID, prev.GID)
		_ = os.Remove(e.reposDir(p.ID) + ".owner")
	})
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
// unsaved work is still held with its notice. A merge's conflict resolution counts by
// content: one whose blob is upstream's is accepted, one that isn't is held, and one that
// deleted a file upstream still has is held — including on a branch whose commits since the
// fork are all merges, where the per-commit comparison has nothing to count. (The ~24
// archived chats this project held from 2026-12-06 were merged into a rebuilt upstream
// history: every patch was upstream, no commit id was, and the old exact-id check kept them
// forever.)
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

	// merged with a conflict resolution: a commit cherry-picked upstream and a merge whose
	// resolution's content went nowhere — held even though the commit's patch matched (a
	// check taking any match, not every match, would free it)
	mustGit(t, work, "remote", "add", "up", up)
	mustGit(t, work, "checkout", "-q", "-b", "sb/mres", "origin/main")
	write(work, "m.txt", "branch side\n")
	commitAll(work, "branch's m")
	mustGit(t, work, "push", "-q", "origin", "sb/mres")
	write(upw, "m.txt", "branch side\n")
	commitAll(upw, "m one (the same patch as the branch's)")
	write(upw, "m.txt", "upstream side\n")
	commitAll(upw, "upstream's m")
	mustGit(t, upw, "push", "-q", "origin", "main")
	mustGit(t, work, "fetch", "-q", "up")
	if _, err := git(work, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-edit", "up/main"); err == nil {
		t.Fatal("the merge was supposed to conflict")
	}
	write(work, "m.txt", "resolution nowhere\n")
	mustGit(t, work, "add", "-A")
	commit(t, work, "merge: resolved to content that went nowhere")
	mustGit(t, work, "push", "-q", "origin", "sb/mres")

	// the same, resolved to what upstream has: the resolution's content is upstream's, so
	// the branch is accepted
	mustGit(t, work, "checkout", "-q", "-b", "sb/mok", "origin/main")
	write(work, "m.txt", "branch side\n")
	commitAll(work, "branch's m")
	if _, err := git(work, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-edit", "up/main"); err == nil {
		t.Fatal("the merge was supposed to conflict")
	}
	write(work, "m.txt", "upstream side\n")
	mustGit(t, work, "add", "-A")
	commit(t, work, "merge: resolved to what upstream has")
	mustGit(t, work, "push", "-q", "origin", "sb/mok")

	// one commit that matches upstream and one that went nowhere: held even though one
	// commit matched
	mustGit(t, work, "checkout", "-q", "-b", "sb/mixed", "origin/main")
	write(work, "mx1.txt", "mx one\n")
	commitAll(work, "mx one")
	write(upw, "mx1.txt", "mx one\n")
	commitAll(upw, "mx one (upstream)")
	mustGit(t, upw, "push", "-q", "origin", "main")
	write(work, "mx2.txt", "mx two\n")
	commitAll(work, "mx two")
	mustGit(t, work, "push", "-q", "origin", "sb/mixed")

	// a branch whose only commits are empty: no patch to compare — held, as the id check
	// held them
	mustGit(t, work, "checkout", "-q", "-b", "sb/empty", "origin/main")
	commit(t, work, "an empty commit")
	mustGit(t, work, "push", "-q", "origin", "sb/empty")

	// a branch whose commits since the fork are all merges — the per-commit comparison has
	// nothing to count (n == 0): built with plumbing so the shape is exact. Its resolutions
	// are checked by content: one whose blob is upstream's is accepted, one that isn't is
	// held (the old check took "no non-merge commits" as "nothing to lose" and freed both).
	//   upstream: T → cu1 (m0 "side1"), T → cu2 (m0 "side2") → cm (their merge) →
	//             cy (m0 "main", upf.txt "fork side") = upstream's main
	//   branch:   x = cu1+cu2 merged, m0 "fork side" (a blob upstream has, as upf.txt)
	//             n0bad = x+cy merged, m0 "n0 nowhere"; n0ok = x+cy merged, m0 "main"
	tree := func(dir string) string {
		t.Helper()
		mustGit(t, dir, "add", "-A")
		return mustGit(t, dir, "write-tree")
	}
	commitTree := func(dir, tr string, parents ...string) string {
		t.Helper()
		args := []string{"-c", "user.name=t", "-c", "user.email=t@t", "commit-tree", tr}
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		return mustGit(t, dir, append(args, "-m", "n0 fixture")...)
	}
	head := mustGit(t, upw, "rev-parse", "HEAD")
	write(upw, "m0.txt", "side1\n")
	cu1 := commitTree(upw, tree(upw), head)
	write(upw, "m0.txt", "side2\n")
	cu2 := commitTree(upw, tree(upw), head)
	write(upw, "m0.txt", "upstream side\n")
	cm := commitTree(upw, tree(upw), cu1, cu2)
	write(upw, "m0.txt", "main\n")
	write(upw, "upf.txt", "fork side\n")
	cy := commitTree(upw, tree(upw), cm)
	mustGit(t, upw, "rm", "-q", "-f", "upf.txt") // x's tree has no upf.txt
	write(upw, "m0.txt", "fork side\n")
	x := commitTree(upw, tree(upw), cu1, cu2)
	write(upw, "upf.txt", "fork side\n")
	write(upw, "m0.txt", "n0 nowhere\n")
	mbad := commitTree(upw, tree(upw), x, cy)
	write(upw, "m0.txt", "main\n")
	mok2 := commitTree(upw, tree(upw), x, cy)
	mustGit(t, upw, "push", "-q", "origin", cy+":refs/heads/main")
	mustGit(t, upw, "remote", "add", "mirror", mirror)
	mustGit(t, upw, "push", "-q", "mirror", mbad+":refs/heads/sb/n0bad", mok2+":refs/heads/sb/n0ok")

	// a merge resolution that deleted a file: a branch commit that matches upstream and a
	// merge whose resolution deleted a file upstream still has — held (the deletion went
	// nowhere; a check comparing only the blobs that remained would free it)
	mustGit(t, upw, "reset", "-q", "--hard", cy)
	write(upw, "F.txt", "branch\n")
	u1 := commitTree(upw, tree(upw), cy)
	write(upw, "F.txt", "upstream\n")
	u2 := commitTree(upw, tree(upw), u1)
	mustGit(t, upw, "push", "-q", "origin", u2+":refs/heads/main")
	mustGit(t, work, "checkout", "-q", "-b", "sb/delres", "origin/main")
	write(work, "F.txt", "branch\n")
	a1 := commit(t, work, "delres: F")
	mustGit(t, work, "fetch", "-q", "up")
	mustGit(t, work, "update-index", "--force-remove", "F.txt")
	dd := commitTree(work, mustGit(t, work, "write-tree"), a1, u2)
	mustGit(t, work, "push", "-q", "origin", dd+":refs/heads/sb/delres")
	mustGit(t, work, "reset", "-q", "--hard", a1) // (the index kept the deleted F: clean it for the next branch)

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
	mok := add("sb/mok", diskFreed)
	n0ok := add("sb/n0ok", diskFreed)
	mres := add("sb/mres", diskFreed)
	mixed := add("sb/mixed", diskFreed)
	emptyb := add("sb/empty", diskFreed)
	n0bad := add("sb/n0bad", diskFreed)
	delres := add("sb/delres", diskFreed)
	nowhere := add("sb/nowhere", diskFreed)
	unsaved := add("sb/unsaved", diskKept)
	_ = e.SetRetentionDays(30)
	e.applyRetention()
	for name, th := range map[string]*store.Thread{
		"squashed into the project's base": sqm, "squashed upstream": sq,
		"rebased upstream": rb, "rebuilt into upstream's history": rw,
		"merged with a resolution upstream has": mok, "merge-only branch, resolution upstream": n0ok,
	} {
		if _, err := e.st.Thread(th.ID); err == nil {
			t.Errorf("a chat whose work is %s wasn't deleted", name)
		}
	}
	for name, th := range map[string]*store.Thread{
		"a merge resolution that went nowhere": mres, "a commit that went nowhere": mixed,
		"a branch of only empty commits": emptyb, "a merge-only branch whose resolution went nowhere": n0bad,
		"a merge resolution that deleted a file upstream still has": delres,
		"unmerged work": nowhere,
	} {
		if _, err := e.st.Thread(th.ID); err != nil {
			t.Errorf("a chat with %s was deleted", name)
		}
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
