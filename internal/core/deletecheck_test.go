package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A delete doesn't wait for a workspace check that holds the chat's start lock (Done
// checking a chat on a machine that doesn't answer): the check is given up, and the chat
// goes at once, with nothing said about the check.
func TestDeleteCancelsTheDoneCheck(t *testing.T) {
	d := newDoneTree(t)
	started := make(chan struct{})
	d.e.checkWorkspace = func(ctx context.Context, th *store.Thread, _ map[string][]string) ([]RepoStatus, error) {
		close(started)
		select {
		case <-ctx.Done(): // what a machine's command does when given up
			return nil, ctx.Err()
		case <-time.After(20 * time.Second):
			return nil, errors.New("the check wasn't cancelled")
		}
	}
	marked := make(chan error, 1)
	go func() {
		_, err := d.e.MarkDone(context.Background(), d.sibl.ID, "user", false)
		marked <- err
	}()
	<-started
	begun := time.Now()
	if err := d.e.DeleteChat(d.sibl.ID); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Errorf("the delete waited %v for the check", took)
	}
	if _, err := d.e.st.Thread(d.sibl.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("not deleted: %v", err)
	}
	if err := <-marked; err == nil {
		t.Error("Done went through on a chat being deleted")
	}
}

// The same when Done's request waited for the turn to end (finishDone): no "can't check"
// error is left on the chat's parent or anywhere else.
func TestDeleteCancelsTheCheckAfterTheTurn(t *testing.T) {
	d := newDoneTree(t)
	started := make(chan struct{})
	d.e.checkWorkspace = func(ctx context.Context, th *store.Thread, _ map[string][]string) ([]RepoStatus, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_ = d.e.SetArchived(d.sibl.ID, true)
	d.e.setDisk(d.sibl.ID, doneRequest{By: "user"}.disk())
	finished := make(chan struct{})
	go func() { d.e.finishDone(d.sibl.ID); close(finished) }()
	<-started
	if err := d.e.DeleteChat(d.sibl.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the check went on")
	}
	if _, err := d.e.st.Thread(d.sibl.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("not deleted: %v", err)
	}
	if n := errorEvents(t, d.e, d.main.ID); n != 0 {
		t.Errorf("%d error event(s) on the parent", n)
	}
}

// A check that begins while its chat is being deleted is given up before it starts; one on
// another chat, or after the delete, isn't.
func TestChecksDuringADelete(t *testing.T) {
	var w workspaceChecks
	over := w.deleteBegins([]string{"a"})
	ctx, end := w.begin(context.Background(), "a")
	if !errors.Is(context.Cause(ctx), errChatDeleted) {
		t.Error("a check began on a chat being deleted")
	}
	end()
	other, endOther := w.begin(context.Background(), "b")
	if other.Err() != nil {
		t.Error("another chat's check was given up")
	}
	over()
	after, endAfter := w.begin(context.Background(), "a")
	if after.Err() != nil {
		t.Error("given up after the delete was over")
	}
	endOther()
	endAfter()
	if len(w.running) != 0 || len(w.deleting) != 0 {
		t.Errorf("left behind: running=%v deleting=%v", w.running, w.deleting)
	}
}

// A chat that stops with messages still waiting says how many in its status event (the
// apps count what they saw, and miss a turn that ends before it runs); one that works
// doesn't.
func TestStatusCarriesWaitingMessages(t *testing.T) {
	d := newDoneTree(t)
	th := d.thread(t, d.sibl.ID)
	if err := d.e.st.PutMail(&store.Mail{ThreadID: th.ID, Kind: "user", Body: "it is done"}); err != nil {
		t.Fatal(err)
	}
	last := func() map[string]any {
		t.Helper()
		evs, err := d.e.st.RecentEvents(th.ID, []string{"status"}, 1)
		if err != nil || len(evs) == 0 {
			t.Fatalf("no status event: %v", err)
		}
		var p map[string]any
		_ = json.Unmarshal(evs[0].Payload, &p)
		return p
	}
	d.e.setStatus(th, "starting")
	if _, ok := last()["pending"]; ok {
		t.Error("a working chat's status counts its messages")
	}
	d.e.setStatus(th, "stopped")
	if p := last(); p["pending"] != float64(1) {
		t.Errorf("stopped with a message waiting: %v", p)
	}
	_ = d.e.st.DropMail(th.ID)
	d.e.setStatus(th, "idle")
	if p := last(); p["pending"] != float64(0) {
		t.Errorf("idle with none waiting: %v", p)
	}
}

// Done on an agent holds the start locks of its whole tree while it checks each workspace:
// deleting one of its own agents meanwhile gives up the check under way on another.
func TestDeleteOfAChildCancelsTheParentsDoneCheck(t *testing.T) {
	d := newDoneTree(t)
	started := make(chan struct{}, 2)
	d.e.checkWorkspace = func(ctx context.Context, th *store.Thread, _ map[string][]string) ([]RepoStatus, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Second):
			return nil, errors.New("the check wasn't cancelled")
		}
	}
	marked := make(chan error, 1)
	go func() {
		_, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", false)
		marked <- err
	}()
	<-started
	begun := time.Now()
	if err := d.e.DeleteChat(d.grand.ID); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Errorf("the delete waited %v for the parent's check", took)
	}
	if err := <-marked; err == nil {
		t.Error("Done went through while one of its chats was deleted")
	}
	if _, err := d.e.st.Thread(d.helper.ID); err != nil {
		t.Errorf("the parent went too: %v", err)
	}
}

// Stopping a chat that is stopped already, with messages waiting, drops them: the apps hear
// the count (no change of status would have said nothing, and they showed it queued).
func TestStopOfAStoppedChatTellsTheCount(t *testing.T) {
	d := newDoneTree(t)
	_ = d.e.st.SetThreadStatus(d.sibl.ID, "stopped")
	_ = d.e.st.PutMail(&store.Mail{ThreadID: d.sibl.ID, Kind: "user", Body: "it is done"})
	if err := d.e.Stop(d.sibl.ID, false); err != nil {
		t.Fatal(err)
	}
	evs, _ := d.e.st.RecentEvents(d.sibl.ID, []string{"status"}, 1)
	if len(evs) == 0 {
		t.Fatal("no status event")
	}
	var p map[string]any
	_ = json.Unmarshal(evs[0].Payload, &p)
	if p["status"] != "stopped" || p["pending"] != float64(0) {
		t.Errorf("status event: %v", p)
	}
}
