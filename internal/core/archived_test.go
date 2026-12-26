package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// branch gives a chat a branch in the project's mirror, at a made-up commit.
func (c *chats) branch(th *store.Thread, digit string) {
	c.t.Helper()
	name := "sb/" + th.ID
	if _, err := c.db.Exec(`UPDATE threads SET branch=? WHERE id=?`, name, th.ID); err != nil {
		c.t.Fatal(err)
	}
	ref := filepath.Join(c.e.mirrorPath(c.p.ID, "demo"), "refs/heads", name)
	if err := os.MkdirAll(filepath.Dir(ref), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(ref, []byte(strings.Repeat(digit, 40)+"\n"), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (c *chats) archived() map[string]ArchivedChat {
	c.t.Helper()
	v, err := c.e.Archived(c.p.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	out := map[string]ArchivedChat{}
	for _, x := range v.Chats {
		out[x.ID] = x
	}
	return out
}

func codes(skipped []SkippedDelete) map[string]string {
	out := map[string]string{}
	for _, s := range skipped {
		out[s.ID] = s.Code
	}
	return out
}

// deleteAll runs a bulk delete to its end; what it kept, by code, from the answer and the event.
func (c *chats) deleteAll(ids []string, discard bool) map[string]string {
	c.t.Helper()
	plan, err := c.e.PlanArchiveDelete(c.p.ID, ids, 0, discard)
	if err != nil {
		c.t.Fatal(err)
	}
	sub := c.e.hub.Subscribe("")
	defer c.e.hub.Unsubscribe(sub)
	c.e.DeleteArchived(plan)
	out := codes(plan.Skipped)
	for {
		select {
		case ev := <-sub.C:
			if ev.Type != "archive_deleted" {
				continue
			}
			var p struct{ Skipped []SkippedDelete }
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				c.t.Fatal(err)
			}
			for id, code := range codes(p.Skipped) {
				out[id] = code
			}
			return out
		case <-time.After(30 * time.Second):
			c.t.Fatal("no archive_deleted")
		}
	}
}

// A bulk delete leaves what holds work nothing else has, by ids and by age, unless it's told
// to discard it; the main chat, a chat at work and one not archived stay whatever it's told.
func TestDeleteArchivedKeepsHeldWork(t *testing.T) {
	for _, byAge := range []bool{false, true} {
		c := newChats(t)
		main := c.add(nil, "orchestrator", true, 40, diskFreed)
		clear := c.add(main, "sub", true, 40, diskFreed)
		unsaved := c.add(main, "sub", true, 40, diskKept)
		unchecked := c.add(main, "sub", true, 40, "")
		unmerged := c.add(main, "sub", true, 40, diskFreed)
		failing := c.add(main, "sub", true, 40, diskFreed)
		withKid := c.add(main, "sub", true, 40, diskFreed)
		kid := c.add(withKid, "sub", true, 40, diskKept)
		withConsult := c.add(main, "sub", true, 40, diskFreed)
		consult := c.add(withConsult, "sub", true, 40, "")
		if _, err := c.db.Exec(`UPDATE threads SET consult=? WHERE id=?`, consultEnded, consult.ID); err != nil {
			t.Fatal(err)
		}
		busy := c.add(main, "sub", true, 40, diskFreed)
		_ = c.e.st.SetThreadStatus(busy.ID, "running")
		c.age(busy.ID, 40)
		c.e.archive.check = func(_ context.Context, th *store.Thread) ([]string, error) {
			switch th.ID {
			case unmerged.ID:
				return []string{"infra"}, nil
			case failing.ID:
				return nil, errors.New("no Docker")
			}
			return nil, nil
		}
		var ids []string
		if !byAge {
			ids = []string{clear.ID, unsaved.ID, unchecked.ID, unmerged.ID, failing.ID, withKid.ID, withConsult.ID, busy.ID, main.ID}
		}
		got := c.deleteAll(ids, false)
		want := map[string]string{unsaved.ID: keepUnsaved, unchecked.ID: keepUnknown, unmerged.ID: keepUnmerged, failing.ID: keepUnknown,
			withKid.ID: keepUnsaved, busy.ID: keepWorking}
		want[main.ID] = keepMain
		if byAge {
			want[kid.ID] = keepUnsaved // (every archived chat is one of its own there)
		}
		for id, code := range want {
			if got[id] != code || !c.exists(id) {
				t.Errorf("by age %v: kept as %q (still there: %v), want %q", byAge, got[id], c.exists(id), code)
			}
		}
		if len(got) != len(want) || !c.exists(kid.ID) {
			t.Errorf("by age %v: kept %v, want %v", byAge, got, want)
		}
		if c.exists(clear.ID) || c.exists(withConsult.ID) || c.exists(consult.ID) {
			t.Errorf("by age %v: a chat that holds nothing stayed", byAge)
		}
		got = c.deleteAll(ids, true)
		for _, th := range []*store.Thread{unsaved, unchecked, unmerged, failing, withKid, kid} {
			if c.exists(th.ID) {
				t.Errorf("by age %v: not deleted with its work: %v", byAge, got)
			}
		}
		if !c.exists(main.ID) || !c.exists(busy.ID) {
			t.Errorf("by age %v: the main chat or a working one went", byAge)
		}
	}
}

// What changes while a chat's branch is compared is noticed before it's deleted.
func TestDeleteArchivedLooksAgain(t *testing.T) {
	c := newChats(t)
	main := c.add(nil, "orchestrator", false, 0, "")
	moved, back, helped := c.add(main, "sub", true, 40, diskFreed), c.add(main, "sub", true, 40, diskFreed), c.add(main, "sub", true, 40, diskFreed)
	gone := c.add(main, "sub", true, 40, diskFreed)
	c.branch(moved, "a")
	c.e.archive.check = func(_ context.Context, th *store.Thread) ([]string, error) {
		switch th.ID {
		case moved.ID:
			c.branch(moved, "b")
		case back.ID:
			_ = c.e.SetArchived(back.ID, false)
		case helped.ID:
			c.add(helped, "sub", true, 0, diskFreed)
		case gone.ID: // (by another delete)
			_, _, err := c.e.deleteTree(gone.ID, nil)
			check(t, err)
		}
		return nil, nil
	}
	got := c.deleteAll([]string{moved.ID, back.ID, helped.ID, gone.ID}, false)
	if len(got) != 3 || c.exists(gone.ID) || got[moved.ID] != keepChanged || got[back.ID] != keepNotArchived || got[helped.ID] != keepChanged {
		t.Errorf("kept %v", got)
	}
	for _, th := range []*store.Thread{moved, back, helped} {
		if !c.exists(th.ID) {
			t.Error("deleted a chat that changed meanwhile")
		}
	}
}

// A branch the server can't read, or has otherwise than its chat published it, is no sign that
// there's nothing to lose.
func TestDeleteArchivedKeepsUnreadableBranches(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for name, damage := range map[string]func(t *testing.T, mirror, ref string){
		"emptied": func(t *testing.T, _, ref string) { check(t, os.WriteFile(ref, nil, 0o644)) },
		"gone":    func(t *testing.T, mirror, _ string) { check(t, os.RemoveAll(mirror)) },
		"another commit": func(t *testing.T, _, ref string) {
			check(t, os.WriteFile(ref, []byte(strings.Repeat("b", 40)), 0o644))
		},
		"too many": func(t *testing.T, mirror, ref string) {
			var b strings.Builder
			for i := range 5001 {
				fmt.Fprintf(&b, "%s refs/heads/x%d\n", sha, i)
			}
			check(t, os.Remove(ref))
			check(t, os.WriteFile(filepath.Join(mirror, "packed-refs"), []byte(b.String()), 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChats(t)
			main := c.add(nil, "orchestrator", false, 0, "")
			held := c.add(main, "sub", true, 40, diskFreed)
			c.branch(held, "a")
			check(t, c.e.st.SetSetting("tip:"+held.ID+"/demo", sha))
			mirror := c.e.mirrorPath(c.p.ID, "demo")
			damage(t, mirror, filepath.Join(mirror, "refs/heads/sb", held.ID))
			if h := c.archived()[held.ID].Holds; h.State != holdsUnknown || h.Reason == "" {
				t.Errorf("listed as %+v", h)
			}
			if got := c.deleteAll([]string{held.ID}, false); got[held.ID] != keepUnknown || !c.exists(held.ID) {
				t.Errorf("kept %v", got)
			}
			check(t, c.e.SetRetentionDays(30))
			c.e.applyRetention()
			if !c.exists(held.ID) {
				t.Error("retention deleted it")
			}
		})
	}
	// with no tip on record (a chat from before those), a mirror that can't be read whole counts
	for name, damage := range map[string]func(mirror, ref string) error{
		"emptied": func(_, ref string) error { return os.WriteFile(ref, nil, 0o644) },
		"no refs": func(mirror, _ string) error { return os.RemoveAll(filepath.Join(mirror, "refs")) },
		"emptied, an older one packed": func(mirror, ref string) error {
			packed := strings.Repeat("c", 40) + " refs/heads/sb/" + filepath.Base(ref) + "\n"
			return errors.Join(os.WriteFile(ref, nil, 0o644), os.WriteFile(filepath.Join(mirror, "packed-refs"), []byte(packed), 0o644))
		},
	} {
		c := newChats(t)
		c.e.archive.check = func(context.Context, *store.Thread) ([]string, error) { return nil, nil }
		held := c.add(c.add(nil, "orchestrator", false, 0, ""), "sub", true, 40, diskFreed)
		c.branch(held, "a")
		mirror := c.e.mirrorPath(c.p.ID, "demo")
		check(t, damage(mirror, filepath.Join(mirror, "refs/heads/sb", held.ID)))
		if got := c.deleteAll([]string{held.ID}, false); got[held.ID] != keepUnknown {
			t.Errorf("%s: kept %v", name, got)
		}
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestArchivedRows(t *testing.T) {
	c := newChats(t)
	main := c.add(nil, "orchestrator", true, 90, diskFreed)
	live := c.add(main, "sub", false, 40, "")
	helper := c.add(live, "sub", true, 30, diskFreed)
	tree := c.add(main, "sub", true, 40, diskFreed)
	kid := c.add(tree, "sub", true, 40, diskFreed)
	grandkid := c.add(kid, "sub", true, 40, diskKept)
	unchecked := c.add(main, "sub", true, 5, "")
	for _, th := range []*store.Thread{tree, grandkid} {
		if err := c.e.st.CreateArtifact(&store.Artifact{ProjectID: c.p.ID, ThreadID: th.ID, Kind: "plan", Title: "Plan", Content: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	pr := &store.PullRequest{ThreadID: kid.ID, Repo: "infra", ProjectID: c.p.ID, Kind: "pull_request", Number: 142, URL: "https://github.com/acme/infra/pull/142", State: "open"}
	if err := c.e.st.PutPullRequest(pr); err != nil {
		t.Fatal(err)
	}
	pr.State = "merged"
	if err := c.e.st.UpdatePullRequest(pr); err != nil {
		t.Fatal(err)
	}
	v, err := c.e.Archived("")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range v.Chats {
		ids = append(ids, x.ID)
	}
	if !slices.Equal(ids, []string{tree.ID, helper.ID, unchecked.ID}) {
		t.Fatalf("rows %v, want the archived trees, the oldest first, never the main chat", ids)
	}
	x := v.Chats[0]
	if x.Agents != 2 || x.Artifacts != 2 || len(x.Pulls) != 1 || x.Pulls[0].Number != 142 || x.Pulls[0].State != "merged" {
		t.Errorf("the tree's row: %+v", x)
	}
	if x.Holds.State != holdsWork || !x.Holds.Unsaved {
		t.Errorf("a helper's unsaved files: %+v", x.Holds)
	}
	if h := v.Chats[1].Holds; h.State != holdsClear {
		t.Errorf("nothing committed: %+v", h)
	}
	if h := v.Chats[2].Holds; h.State != holdsUnknown || h.Reason == "" {
		t.Errorf("not checked yet: %+v", h)
	}
	if _, err := c.e.Archived("p_nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a project that isn't there: %v", err)
	}
}

// The list doesn't wait for git: what isn't known yet comes as archived_holds, and stays known
// while the chat's own branch doesn't move.
func TestArchivedAnswersAtOnce(t *testing.T) {
	c := newChats(t)
	main := c.add(nil, "orchestrator", false, 0, "")
	merged, held, failing := c.add(main, "sub", true, 40, diskFreed), c.add(main, "sub", true, 30, diskFreed), c.add(main, "sub", true, 20, diskFreed)
	c.branch(merged, "a")
	c.branch(held, "b")
	c.branch(failing, "c")
	release := make(chan struct{})
	c.e.archive.check = func(ctx context.Context, th *store.Thread) ([]string, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		switch th.ID {
		case held.ID:
			return []string{"demo"}, nil
		case failing.ID:
			return nil, errors.New("no Docker")
		}
		return nil, nil
	}
	sub := c.e.hub.Subscribe("")
	defer c.e.hub.Unsubscribe(sub)
	for id, x := range c.archived() {
		if x.Holds.State != holdsChecking {
			t.Errorf("%s before its check: %+v", id, x.Holds)
		}
	}
	close(release)
	news := map[string]Holds{}
	for left := -1; left != 0; {
		select {
		case ev := <-sub.C:
			if ev.Type != "archived_holds" {
				continue
			}
			var p struct {
				Items    []HoldsNews
				Checking int
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				t.Fatal(err)
			}
			for _, x := range p.Items {
				news[x.ID] = x.Holds
			}
			left = p.Checking
		case <-time.After(30 * time.Second):
			t.Fatal("the checks didn't end")
		}
	}
	want := map[string]string{merged.ID: holdsClear, held.ID: holdsWork, failing.ID: holdsUnknown}
	rows := c.archived()
	for id, state := range want {
		if news[id].State != state || rows[id].Holds.State != state {
			t.Errorf("told %+v, listed %+v, want %s", news[id], rows[id].Holds, state)
		}
	}
	if got := rows[held.ID].Holds.Unmerged; !slices.Equal(got, []string{"demo"}) {
		t.Errorf("unmerged in %v", got)
	}
	c.branch(merged, "d")
	c.e.archive.check = func(ctx context.Context, _ *store.Thread) ([]string, error) { <-ctx.Done(); return nil, ctx.Err() }
	if h := c.archived()[merged.ID].Holds; h.State != holdsChecking {
		t.Errorf("its branch moved: %+v", h)
	}
}

// Real repositories: a merge, a squash merge upstream, work that's nowhere, and none at all.
func TestArchivedHoldsFromGit(t *testing.T) {
	e, p, parent, remote := newRepoProject(t)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mirror, up := e.mirrorPath(p.ID, "app"), e.upstreamPath(p.ID, "app")
	if !exists(up) {
		_ = os.MkdirAll(filepath.Dir(up), 0o700)
		mustGit(t, "", "clone", "-q", "--bare", remote, up)
	}
	work := filepath.Join(t.TempDir(), "w")
	mustGit(t, "", "clone", "-q", mirror, work)
	mustGit(t, work, "remote", "add", "up", up)
	base := strings.TrimSpace(mustGit(t, work, "rev-parse", "HEAD"))
	write := func(branch, file string) {
		mustGit(t, work, "checkout", "-q", "-b", branch, base)
		for _, part := range []string{"one", "two"} {
			if err := os.WriteFile(filepath.Join(work, file+"-"+part), []byte(file+part+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			mustGit(t, work, "add", "-A")
			mustGit(t, work, "commit", "-q", "-m", file+" "+part)
		}
		mustGit(t, work, "push", "-q", "origin", branch)
	}
	write("sb/merged", "merged")
	write("sb/squashed", "squashed")
	write("sb/nowhere", "nowhere")
	mustGit(t, work, "push", "-q", "origin", base+":refs/heads/sb/idle")
	mustGit(t, work, "checkout", "-q", "-b", "next", base)
	mustGit(t, work, "merge", "-q", "--no-ff", "-m", "merge", "sb/merged")
	mustGit(t, work, "merge", "-q", "--squash", "sb/squashed")
	mustGit(t, work, "commit", "-q", "-m", "squashed (#7)")
	head := strings.TrimSpace(mustGit(t, up, "symbolic-ref", "HEAD"))
	mustGit(t, work, "push", "-q", "-f", "up", "next:"+head)
	add := func(branch, disk string) *store.Thread {
		th := &store.Thread{ProjectID: p.ID, ParentID: parent.ParentID, Kind: "sub", Branch: branch, Archived: true, Disk: disk, MachineID: store.LocalMachine}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		return th
	}
	merged, squashed, nowhere, idle := add("sb/merged", diskFreed), add("sb/squashed", diskFreed), add("sb/nowhere", diskFreed), add("sb/idle", diskFreed)
	unsaved := add("sb/idle", diskKept)
	c := &chats{t, e, p, db}
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	if h := c.archived()[unsaved.ID].Holds; h.State != holdsWork || !h.Unsaved {
		t.Errorf("unsaved files are known at once: %+v", h)
	}
	for done := false; !done; {
		select {
		case ev := <-sub.C:
			var x struct{ Checking int }
			if ev.Type == "archived_holds" {
				_ = json.Unmarshal(ev.Payload, &x)
				done = x.Checking == 0
			}
		case <-time.After(5 * time.Minute):
			t.Fatal("the checks didn't end")
		}
	}
	rows := c.archived()
	for name, th := range map[string]*store.Thread{"merged": merged, "squashed": squashed, "idle": idle} {
		if h := rows[th.ID].Holds; h.State != holdsClear {
			t.Errorf("%s: %+v", name, h)
		}
	}
	if h := rows[nowhere.ID].Holds; h.State != holdsWork || h.Unsaved || !slices.Equal(h.Unmerged, []string{"app"}) {
		t.Errorf("nowhere else: %+v", h)
	}
	got := c.deleteAll([]string{merged.ID, squashed.ID, nowhere.ID, idle.ID, unsaved.ID}, false)
	if len(got) != 2 || got[nowhere.ID] != keepUnmerged || got[unsaved.ID] != keepUnsaved {
		t.Errorf("kept %v", got)
	}
}
