package core

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type chats struct {
	t  *testing.T
	e  *Engine
	p  *store.Project
	db *sql.DB
}

func newChats(t *testing.T) *chats {
	t.Helper()
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &chats{t, e, p, db}
}

// add makes a chat; archived ones are archived daysAgo days ago, their disk as given.
func (c *chats) add(parent *store.Thread, kind string, archived bool, daysAgo int, disk string) *store.Thread {
	c.t.Helper()
	th := &store.Thread{ProjectID: c.p.ID, Kind: kind, Archived: archived, Disk: disk, MachineID: store.LocalMachine}
	if parent != nil {
		th.ParentID = parent.ID
	}
	if err := c.e.st.CreateThread(th); err != nil {
		c.t.Fatal(err)
	}
	c.age(th.ID, daysAgo)
	return th
}

func (c *chats) age(id string, daysAgo int) {
	c.t.Helper()
	at := time.Now().Add(-time.Duration(daysAgo)*24*time.Hour - time.Minute).UnixMilli()
	if _, err := c.db.Exec(`UPDATE threads SET updated=? WHERE id=?`, at, id); err != nil {
		c.t.Fatal(err)
	}
}

func (c *chats) exists(id string) bool {
	_, err := c.e.st.Thread(id)
	return err == nil
}

// a blob on disk, as the API stores attachments
func (c *chats) blob(name string) string {
	c.t.Helper()
	b, err := c.e.PutBlob(c.p.ID, name, []byte("content of "+name))
	if err != nil {
		c.t.Fatal(err)
	}
	return b.SHA
}

func (c *chats) event(th *store.Thread, typ string, payload any) {
	c.t.Helper()
	b, _ := json.Marshal(payload)
	if err := c.e.st.AppendEvent(&store.Event{ProjectID: c.p.ID, ThreadID: th.ID, Type: typ, Payload: b}); err != nil {
		c.t.Fatal(err)
	}
}

// Deleting a chat removes the attachments and images only it used, wherever it referred to
// them: a message's attachments, media it showed, its artifacts, its uploads.
func TestDeleteChatRemovesItsAttachments(t *testing.T) {
	c := newChats(t)
	chat := c.add(nil, "chat", true, 0, "")
	helper := c.add(chat, "sub", true, 0, "")
	other := c.add(nil, "chat", false, 0, "")
	sent, shown, made, uploaded, shared, waiting := c.blob("photo.png"), c.blob("chart.png"), c.blob("diagram.svg"), c.blob("notes.pdf"), c.blob("logo.png"), c.blob("spec.md")
	c.event(chat, "user_message", map[string]any{"text": "look", "attachments": []map[string]string{{"sha": sent, "name": "photo.png"}}})
	c.event(helper, "media", map[string]string{"sha": shown, "mime": "image/png"})
	ar := &store.Artifact{ProjectID: c.p.ID, ThreadID: helper.ID, Kind: "markdown", Title: "Report", Content: "![d](/api/v1/blobs/" + made + ")", Author: helper.ID}
	if err := c.e.st.CreateArtifact(ar); err != nil {
		t.Fatal(err)
	}
	for _, u := range []struct{ th, sha string }{{chat.ID, uploaded}, {chat.ID, shared}, {other.ID, shared}} {
		if _, err := c.db.Exec(`INSERT INTO uploads(thread_id, sha, name, created) VALUES(?,?,?,0)`, u.th, u.sha, "x"); err != nil {
			t.Fatal(err)
		}
	}
	c.event(chat, "user_message", map[string]any{"text": "and this", "attachments": []map[string]string{{"sha": waiting}}})
	if err := c.e.st.PutMail(&store.Mail{ThreadID: other.ID, FromThread: "user", Kind: "user", Body: "see " + waiting}); err != nil {
		t.Fatal(err)
	}
	if n := blobFiles(t, c.e); n != 6 {
		t.Fatalf("test setup: %d blobs", n)
	}
	if err := c.e.DeleteChat(chat.ID); err != nil {
		t.Fatal(err)
	}
	if n := blobFiles(t, c.e); n != 2 {
		t.Errorf("%d blobs left, want 2 (one another chat uploaded, one in a message waiting for it)", n)
	}
	for _, sha := range []string{sent, shown, made, uploaded} {
		if exists(c.e.BlobPath(sha)) {
			t.Errorf("blob %s… only the deleted chats used is still there", sha[:8])
		}
	}
	for _, sha := range []string{shared, waiting} {
		if !exists(c.e.BlobPath(sha)) {
			t.Errorf("blob %s… something else uses was removed", sha[:8])
		}
	}
	var n int
	_ = c.db.QueryRow(`SELECT COUNT(*) FROM uploads WHERE thread_id IN (?, ?)`, chat.ID, helper.ID).Scan(&n)
	if n != 0 {
		t.Error("the deleted chats' uploads are still listed")
	}
	if c.exists(helper.ID) {
		t.Error("the helper is still there")
	}
}

func TestDeleteProjectRemovesItsAttachments(t *testing.T) {
	c := newChats(t)
	chat := c.add(nil, "chat", false, 0, "")
	sha := c.blob("photo.png")
	c.event(chat, "user_message", map[string]any{"attachments": []map[string]string{{"sha": sha}}})
	if err := c.e.DeleteProject(c.p.ID); err != nil {
		t.Fatal(err)
	}
	if blobFiles(t, c.e) != 0 {
		t.Error("the project's attachments are still on disk")
	}
}

func TestDeleteArchivedInBulk(t *testing.T) {
	c := newChats(t)
	main := c.add(nil, "orchestrator", false, 0, "")
	a := c.add(main, "sub", true, 40, diskFreed)
	aKid := c.add(a, "sub", true, 40, diskFreed)
	b := c.add(main, "sub", true, 2, diskFreed)
	active := c.add(main, "sub", false, 40, "")
	busy := c.add(main, "sub", true, 40, diskFreed)
	_ = c.e.st.SetThreadStatus(busy.ID, "running")

	plan, err := c.e.PlanArchiveDelete(c.p.ID, []string{aKid.ID, a.ID, active.ID, main.ID, busy.ID, "t_nope"}, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.Deleted, a.ID) || !slices.Contains(plan.Deleted, aKid.ID) || len(plan.Deleted) != 2 {
		t.Errorf("deleted %v, want a with its helper", plan.Deleted)
	}
	reasons := map[string]string{}
	for _, s := range plan.Skipped {
		reasons[s.ID] = s.Reason
	}
	if reasons[active.ID] != "not archived" || reasons[main.ID] != "the project's main chat" || !strings.Contains(reasons[busy.ID], "working") ||
		reasons["t_nope"] == "" || len(reasons) != 4 {
		t.Errorf("skipped: %v", reasons)
	}
	c.e.DeleteArchived(plan)
	if c.exists(a.ID) || c.exists(aKid.ID) || !c.exists(b.ID) || !c.exists(active.ID) || !c.exists(busy.ID) {
		t.Error("deleted the wrong chats")
	}

	// By age: only the ones archived longer ago.
	old := c.add(main, "sub", true, 10, diskFreed)
	plan, _ = c.e.PlanArchiveDelete(c.p.ID, nil, 7*24*time.Hour, false)
	if strings.Join(plan.Deleted, ",") != old.ID {
		t.Errorf("older than 7 days: %v", plan.Deleted)
	}
	// Brought back between the answer and the deleting: it stays.
	_ = c.e.SetArchived(old.ID, false)
	c.e.DeleteArchived(plan)
	if !c.exists(old.ID) {
		t.Error("a chat brought back meanwhile was deleted")
	}
}

func TestRetention(t *testing.T) {
	c := newChats(t)
	c.e.applyRetention() // off by default
	main := c.add(nil, "orchestrator", true, 90, diskFreed)
	gone := c.add(main, "sub", true, 40, diskFreed)
	goneKid := c.add(gone, "sub", true, 40, diskFreed)
	recent := c.add(main, "sub", true, 3, diskFreed)
	active := c.add(main, "sub", false, 40, "")
	kept := c.add(main, "sub", true, 40, diskKept)
	unchecked := c.add(main, "sub", true, 40, "")
	withBusyKid := c.add(main, "sub", true, 40, diskFreed)
	busyKid := c.add(withBusyKid, "sub", true, 40, diskFreed)
	_ = c.e.st.SetThreadStatus(busyKid.ID, "running")
	c.age(busyKid.ID, 40)
	c.e.applyRetention()
	if !c.exists(gone.ID) {
		t.Fatal("retention is off by default, yet a chat went")
	}
	if err := c.e.SetRetentionDays(30); err != nil {
		t.Fatal(err)
	}
	if c.e.SetRetentionDays(400) == nil || c.e.SetRetentionDays(-1) == nil {
		t.Error("out of range accepted")
	}
	c.e.applyRetention()
	if c.exists(gone.ID) || c.exists(goneKid.ID) {
		t.Error("an archived chat past the setting (with its helper) wasn't deleted")
	}
	for name, th := range map[string]*store.Thread{"main chat": main, "recent": recent, "not archived": active, "unsaved work": kept,
		"not checked yet": unchecked, "with a working helper": withBusyKid, "working": busyKid} {
		if !c.exists(th.ID) {
			t.Errorf("%s: deleted", name)
		}
	}
	notices := func(id string) int {
		evs, _ := c.e.st.RecentEvents(id, []string{"error"}, 20)
		return len(evs)
	}
	if notices(kept.ID) != 1 || notices(main.ID) != 1 || notices(unchecked.ID) != 0 {
		t.Errorf("notices: kept %d, its parent %d, unchecked %d", notices(kept.ID), notices(main.ID), notices(unchecked.ID))
	}
	c.e.applyRetention()
	if notices(kept.ID) != 1 {
		t.Error("the notice was given again")
	}
}
