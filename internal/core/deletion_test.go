package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A sweep that runs out of time starts the next one where it stopped: every chat gets its turn.
func TestSweepRotates(t *testing.T) {
	c := newChats(t)
	c.e.checkWorkspace = func(context.Context, *store.Thread, map[string][]string) ([]RepoStatus, error) { return nil, nil }
	defer func(b time.Duration) { sweepBudget = b }(sweepBudget)
	sweepBudget = 0 // one chat per sweep
	var chats []*store.Thread
	for range 3 {
		th := c.add(nil, "chat", true, 1, "")
		_ = os.MkdirAll(filepath.Join(c.e.threadDir(th.ID), "work"), 0o700)
		chats = append(chats, th)
	}
	freed := func() int {
		n := 0
		for _, th := range chats {
			if !exists(c.e.threadDir(th.ID)) {
				n++
			}
		}
		return n
	}
	for round := 1; round <= 3; round++ {
		c.e.sweep()
		if freed() != round {
			t.Fatalf("after sweep %d: %d freed", round, freed())
		}
	}
}

func TestDeletingTheMainChatAlone(t *testing.T) {
	c := newChats(t)
	main := c.add(nil, "orchestrator", false, 0, "")
	if err := c.e.DeleteChat(main.ID); !errors.Is(err, ErrDeleteMain) || !c.exists(main.ID) {
		t.Errorf("deleted the main chat on its own: %v", err)
	}
	if err := c.e.DeleteProject(c.p.ID); err != nil || c.exists(main.ID) {
		t.Errorf("with its project it goes: %v", err)
	}
}

// A tree goes in bulk only if all of it is archived; what's skipped at the last moment is
// told to the apps.
func TestBulkDeleteSkipsWhatIsntArchived(t *testing.T) {
	c := newChats(t)
	main := c.add(nil, "orchestrator", false, 0, "")
	a := c.add(main, "sub", true, 0, diskFreed)
	c.add(a, "sub", false, 0, "") // brought back, works on
	b := c.add(main, "sub", true, 0, diskFreed)
	plan, err := c.e.PlanArchiveDelete(c.p.ID, []string{a.ID, b.ID}, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].ID != a.ID || !strings.Contains(plan.Skipped[0].Reason, "isn't archived") {
		t.Errorf("skipped: %+v", plan.Skipped)
	}
	sub := c.e.hub.Subscribe(c.p.ID)
	defer c.e.hub.Unsubscribe(sub)
	_ = c.e.SetArchived(b.ID, false) // brought back before the deleting
	c.e.DeleteArchived(plan)
	if !c.exists(b.ID) {
		t.Fatal("deleted a chat brought back meanwhile")
	}
	for end := time.After(2 * time.Second); ; {
		select {
		case ev := <-sub.C:
			if ev.Type == "archive_deleted" {
				if !strings.Contains(string(ev.Payload), b.ID) {
					t.Errorf("archive_deleted: %s", ev.Payload)
				}
				return
			}
		case <-end:
			t.Fatal("no archive_deleted event")
		}
	}
}

// A turn that starts makes earlier findings ("kept") and a choice to discard moot; a Done
// request waiting for the turn stays.
func TestATurnForgetsKeptAndDiscard(t *testing.T) {
	d := newDoneTree(t)
	rt := d.busy(d.sibl.ID)
	_ = d.e.SetArchived(d.sibl.ID, true)
	for disk, want := range map[string]string{diskKept: "", "discard:user": "", "done:user": "done:user"} {
		_, _ = d.e.st.SetThreadDisk(d.sibl.ID, disk)
		if code := ctlCall(t, rt, "POST", "/events", `[{"type":"run_started","payload":{}}]`); code != 204 {
			t.Fatalf("run_started: %d", code)
		}
		if got := d.thread(t, d.sibl.ID).Disk; got != want {
			t.Errorf("%s after a turn started: %q, want %q", disk, got, want)
		}
	}
}

// The same bytes uploaded again while a delete elsewhere is removing them stay: the file
// is removed only when no blob row came back.
func TestReuploadSurvivesADelete(t *testing.T) {
	c := newChats(t)
	a := c.add(nil, "chat", false, 0, "")
	b := c.add(nil, "chat", false, 0, "")
	att, err := c.e.UploadAttachment(a.ID, "photo.png", []byte("the same bytes"))
	if err != nil {
		t.Fatal(err)
	}
	orphans, err := c.e.st.DeleteThreads([]string{a.ID}) // (deleting a: its rows went)
	if err != nil || len(orphans) != 1 {
		t.Fatalf("%v %v", orphans, err)
	}
	if _, err := c.e.UploadAttachment(b.ID, "photo.png", []byte("the same bytes")); err != nil {
		t.Fatal(err)
	}
	c.e.removeBlobs(orphans) // (… and now its files)
	if !exists(c.e.BlobPath(att.SHA)) || !c.e.st.Uploaded(b.ID, att.SHA) {
		t.Error("the file another chat just uploaded was removed")
	}
}

// Deleting a project keeps a file a message in another project's chat still carries.
func TestDeleteProjectKeepsWhatOthersWaitWith(t *testing.T) {
	c := newChats(t)
	chat := c.add(nil, "chat", false, 0, "")
	sha := c.blob("plan.pdf")
	c.event(chat, "user_message", map[string]any{"attachments": []map[string]string{{"sha": sha}}})
	q := &store.Project{Name: "other"}
	if err := c.e.st.CreateProject(q); err != nil {
		t.Fatal(err)
	}
	other := &store.Thread{ProjectID: q.ID, Kind: "chat"}
	_ = c.e.st.CreateThread(other)
	if err := c.e.st.PutMail(&store.Mail{ThreadID: other.ID, FromThread: "user", Kind: "user", Body: "see " + sha}); err != nil {
		t.Fatal(err)
	}
	if err := c.e.DeleteProject(c.p.ID); err != nil {
		t.Fatal(err)
	}
	if !exists(c.e.BlobPath(sha)) {
		t.Error("a file a waiting message in another project carries was removed")
	}
}

// What the engine remembers about a chat in memory goes with it, with the chat alone and
// with its project.
func TestDeletedChatsAreForgotten(t *testing.T) {
	c := newChats(t)
	main := c.add(nil, "orchestrator", false, 0, "")
	sub := c.add(main, "sub", true, 0, diskFreed)
	remember := func(id string) {
		c.e.toolDenialAsked.Store(id, int64(1))
		c.e.videoAsked.Store(id, int64(1))
		c.e.reviewAsks.Store(id, 1)
		c.e.acceptedChecks.Store(id+"/repo", acceptedCheck{"fp", true})
	}
	remembered := func(id string) []string {
		var out []string
		for name, m := range map[string]*sync.Map{"toolDenialAsked": &c.e.toolDenialAsked, "videoAsked": &c.e.videoAsked, "reviewAsks": &c.e.reviewAsks} {
			if _, ok := m.Load(id); ok {
				out = append(out, name)
			}
		}
		if _, ok := c.e.acceptedChecks.Load(id + "/repo"); ok {
			out = append(out, "acceptedChecks")
		}
		return out
	}
	remember(sub.ID)
	remember(main.ID)
	c.e.acceptedChecks.Store(sub.ID+"x/repo", acceptedCheck{"fp", true}) // (another chat whose id starts the same)
	if err := c.e.DeleteChat(sub.ID); err != nil {
		t.Fatal(err)
	}
	if left := remembered(sub.ID); len(left) > 0 {
		t.Errorf("a deleted chat still remembered in %v", left)
	}
	if _, ok := c.e.acceptedChecks.Load(sub.ID + "x/repo"); !ok {
		t.Error("another chat's check went too")
	}
	if err := c.e.DeleteProject(c.p.ID); err != nil {
		t.Fatal(err)
	}
	if left := remembered(main.ID); len(left) > 0 {
		t.Errorf("a deleted project's chat still remembered in %v", left)
	}
}
