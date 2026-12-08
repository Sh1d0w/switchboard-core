package store

import "testing"

// Held mail is released all at once per sender, once that sender's oldest has waited past the
// cut; another sender's younger held mail keeps waiting. Release by sender takes all of its.
func TestReleaseHeldMail(t *testing.T) {
	s := testStore(t)
	put := func(from string, created int64) {
		t.Helper()
		m := &Mail{ThreadID: "lead", FromThread: from, Kind: HeldMail, Body: "news"}
		if err := s.PutMail(m); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE mailbox SET created=? WHERE id=?`, created, m.ID); err != nil {
			t.Fatal(err)
		}
	}
	put("a", 1000)
	put("a", 5000) // (younger than the cut: goes with a's older one)
	put("b", 6000)
	if n, _ := s.StartingMail("lead"); n != 0 {
		t.Fatalf("held mail starts a turn (%d)", n)
	}
	if ids, err := s.ReleaseHeldMail("", 2000); err != nil || len(ids) != 1 || ids[0] != "lead" {
		t.Fatalf("released: %v %v", ids, err)
	}
	if n, _ := s.WaitingMailFrom("lead", "a", "agent"); n != 2 {
		t.Errorf("a's held mail released: %d of 2", n)
	}
	if n, _ := s.WaitingMailFrom("lead", "b", HeldMail); n != 1 {
		t.Errorf("b's young held mail went too")
	}
	if ids, _ := s.ReleaseHeldMail("", 2000); len(ids) != 0 {
		t.Errorf("released again: %v", ids)
	}
	if ids, err := s.ReleaseHeldMail("b", 0); err != nil || len(ids) != 1 {
		t.Fatalf("by sender: %v %v", ids, err)
	}
	if n, _ := s.StartingMail("lead"); n != 3 {
		t.Errorf("starting after both: %d", n)
	}
}
