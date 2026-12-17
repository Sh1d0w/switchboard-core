package store

import (
	"strings"
	"testing"
	"time"
)

// Machine token rotation at the store level: a rotation keeps the new token sealed for its
// window (retries get the same one), the token it replaces works for the window when the
// rotation asks it to (an agent's own), and not when it doesn't (an Owner's).
func TestMachineTokenRotationWindow(t *testing.T) {
	s := testStore(t)
	m, tok, err := s.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	// the token it replaces works inside the window
	t1, err := s.IssueMachineToken(m.ID, true, "rot-1")
	if err != nil {
		t.Fatal(err)
	}
	if t1 == tok || !strings.HasPrefix(t1, "sbm_") {
		t.Fatalf("the new token: %q", t1)
	}
	if _, _, err := s.MachineByToken(tok); err != nil {
		t.Fatalf("the replaced token inside its window: %v", err)
	}
	// a retry within the window gets the same token back
	got, ok, err := s.PendingMachineToken(m.ID)
	if err != nil || !ok || got != t1 {
		t.Fatalf("the pending token: %q %v %v", got, ok, err)
	}
	// the pending token carries the rotation id it was issued for
	if nonce, err := s.PendingMachineNonce(m.ID); err != nil || nonce != "rot-1" {
		t.Fatalf("the pending nonce: %q %v", nonce, err)
	}
	// an Owner's rotation ends the old token at once
	t2, err := s.IssueMachineToken(m.ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.MachineByToken(t1); err != ErrNotFound {
		t.Fatalf("the token an Owner's rotation replaced: %v", err)
	}
	if _, _, err := s.MachineByToken(t2); err != nil {
		t.Fatalf("the Owner's token: %v", err)
	}
}

// A machine enrolled before token rotation gets its 90 days started at its first hello: the
// stamp only fills an empty one, and only for a machine that has a token.
func TestMachineTokenStamp(t *testing.T) {
	s := testStore(t)
	m, _, err := s.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StampMachineTokenIssued(m.ID); err != nil {
		t.Fatal(err)
	}
	issued, err := s.MachineTokenIssued(m.ID)
	if err != nil || issued == 0 {
		t.Fatalf("the stamp: %d %v", issued, err)
	}
	before, _ := s.MachineTokenIssued(m.ID)
	time.Sleep(2 * time.Millisecond)
	if err := s.StampMachineTokenIssued(m.ID); err != nil {
		t.Fatal(err)
	}
	again, _ := s.MachineTokenIssued(m.ID)
	if again != before {
		t.Fatalf("a second stamp moved the issue time: %d → %d", before, again)
	}
	// "this machine" enrols without a token: it's left alone
	if err := s.CreateLocalMachine(4); err != nil {
		t.Fatal(err)
	}
	if err := s.StampMachineTokenIssued(LocalMachine); err != nil {
		t.Fatal(err)
	}
	if issued, err := s.MachineTokenIssued(LocalMachine); err != nil || issued != 0 {
		t.Fatalf("this machine's issue time: %d %v", issued, err)
	}
}
