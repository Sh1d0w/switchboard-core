package store

import (
	"path/filepath"
	"testing"
)

func TestPutInboxKeepsAGivenID(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	given := &InboxItem{ID: NewID("ib_"), Kind: "approval", Body: "{}"}
	want := given.ID
	if err := s.PutInbox(given); err != nil {
		t.Fatal(err)
	}
	if items, err := s.Inbox(true); err != nil || len(items) != 1 || items[0].ID != want {
		t.Fatalf("%v %+v, want %s", err, items, want)
	}
	fresh := &InboxItem{Kind: "approval", Body: "{}"}
	if err := s.PutInbox(fresh); err != nil || fresh.ID == "" || fresh.ID == want {
		t.Fatalf("no ID of its own: %v %q", err, fresh.ID)
	}
}
