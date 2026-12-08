package store

import (
	"path/filepath"
	"testing"
)

// A chat that was working when disk states arrived was marked freed by the first migration;
// starting again puts that right (the sweep looks at it again).
func TestWorkingChatsArentFreed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	working := &Thread{ProjectID: "p", Kind: "sub", Archived: true, Status: "running", Disk: "freed"}
	done := &Thread{ProjectID: "p", Kind: "sub", Archived: true, Status: "done", Disk: "freed"}
	for _, th := range []*Thread{working, done} {
		if err := s.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if th, _ := s.Thread(working.ID); th.Disk != "" {
		t.Errorf("a working chat stays freed: %q", th.Disk)
	}
	if th, _ := s.Thread(done.ID); th.Disk != "freed" {
		t.Errorf("a finished chat lost its state: %q", th.Disk)
	}
}
