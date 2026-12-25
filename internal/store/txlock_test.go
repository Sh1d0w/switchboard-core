package store

import (
	"testing"
	"time"
)

// A transaction that reads before it writes waits for another connection's write, like a plain
// statement does: SQLite never waits for one that already holds its snapshot (SQLITE_BUSY at once).
func TestATransactionWaitsForAnotherWrite(t *testing.T) {
	s := openTest(t)
	other, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`INSERT INTO settings(key,value) VALUES('txlock','1')`); err != nil {
		t.Fatal(err)
	}
	raised := make(chan error, 1)
	go func() {
		_, err := s.RaiseAuthConfirmation("cf_1", "d1", "p", "POST", "/x", "", time.Minute, 3)
		raised <- err
	}()
	select {
	case err := <-raised:
		t.Fatalf("raised while another write was open: %v, want it to wait", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-raised; err != nil {
		t.Fatalf("after the other write: %v", err)
	}
}
