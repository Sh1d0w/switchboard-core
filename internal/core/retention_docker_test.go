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

// Retention leaves a chat whose committed work isn't in the project's base, its parent's
// branch or upstream yet: deleting it would lose that work. Work that's in one of them (as an
// ancestor: what git in the container decides, not an equal tip) lets the chat go.
func TestRetentionKeepsUnacceptedWork(t *testing.T) {
	e, p, parent, remote := newRepoProject(t)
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
