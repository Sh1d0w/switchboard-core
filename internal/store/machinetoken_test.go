package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// machineRow reads a machine's token columns the tests look at.
func machineRow(t *testing.T, s *Store, id string) (pending string, pendingAt, issued int64) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT token_pending, token_pending_at, token_issued FROM machines WHERE id=?`, id).Scan(&pending, &pendingAt, &issued); err != nil {
		t.Fatal(err)
	}
	return pending, pendingAt, issued
}

// dueNow: a dueBefore that makes every stamped token due.
func dueNow() int64 { return now() + 1 }

// ageToken moves a machine's token_issued back, so it is due.
func ageToken(t *testing.T, s *Store, id string, d time.Duration) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE machines SET token_issued=? WHERE id=?`, now()-d.Milliseconds(), id); err != nil {
		t.Fatal(err)
	}
}

// Machine token rotation at the store level: a machine's own rotation keeps the new token
// sealed for its window (a retry with the same rotation id gets the same one, on the replaced
// token too), the replaced token is still found (viaPrev) inside the window, and an Owner's
// rotation ends the old token at once and keeps nothing.
func TestMachineTokenRotationWindow(t *testing.T) {
	s := testStore(t)
	m, tok, err := s.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	ageToken(t, s, m.ID, 85*24*time.Hour)
	t1, retry, err := s.RotateOwnMachineToken(m.ID, tok, "rot-1", dueNow())
	if err != nil || retry {
		t.Fatal(err, retry)
	}
	if t1 == tok || !strings.HasPrefix(t1, "sbm_") {
		t.Fatalf("the new token: %q", t1)
	}
	if _, viaPrev, err := s.MachineByToken(tok); err != nil || !viaPrev {
		t.Fatalf("the replaced token inside its window: %v %v", viaPrev, err)
	}
	if mm, _, err := s.MachineByToken(t1); err != nil || !mm.TokenPending {
		t.Fatalf("the new token's row doesn't say a copy is pending: %+v %v", mm, err)
	}
	// a retry within the window (the answer was lost: the machine still carries the replaced
	// token) gets the same token back
	if again, retry, err := s.RotateOwnMachineToken(m.ID, tok, "rot-1", dueNow()); err != nil || !retry || again != t1 {
		t.Fatalf("the retry: %q %v %v", again, retry, err)
	}
	// an Owner's rotation ends the old token at once, and keeps no copy of the new one (no
	// machine asked for it: nothing could fetch it again)
	t2, err := s.IssueMachineToken(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.MachineByToken(t1); err != ErrNotFound {
		t.Fatalf("the token an Owner's rotation replaced: %v", err)
	}
	if _, _, err := s.MachineByToken(tok); err != ErrNotFound {
		t.Fatalf("the token before it, after the Owner's rotation: %v", err)
	}
	if mm, _, err := s.MachineByToken(t2); err != nil || mm.TokenPending {
		t.Fatalf("the Owner's token: %+v %v", mm, err)
	}
	if pending, at, _ := machineRow(t, s, m.ID); pending != "" || at != 0 {
		t.Fatalf("an Owner's rotation kept its token: %q %d", pending, at)
	}
}

// Review finding 19: the checks and the issue are one locked step, in order: a retry, another
// rotation in flight, a replaced token, a token that isn't due.
func TestMachineOwnRotationRefusals(t *testing.T) {
	s := testStore(t)
	m, tok, err := s.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	// not stamped yet (never connected): not due
	if _, _, err := s.RotateOwnMachineToken(m.ID, tok, "rot-a", dueNow()); !errors.Is(err, ErrRotationNotDue) {
		t.Fatalf("an unstamped token: %v", err)
	}
	if err := s.StampMachineTokenIssued(m.ID); err != nil {
		t.Fatal(err)
	}
	// stamped now, but dueBefore is earlier: not due
	if _, _, err := s.RotateOwnMachineToken(m.ID, tok, "rot-a", now()-time.Hour.Milliseconds()); !errors.Is(err, ErrRotationNotDue) {
		t.Fatalf("a token that isn't due: %v", err)
	}
	if _, _, err := s.RotateOwnMachineToken(m.ID, tok, "", dueNow()); err == nil {
		t.Fatal("a rotation without its id was taken")
	}
	t1, _, err := s.RotateOwnMachineToken(m.ID, tok, "rot-a", dueNow())
	if err != nil {
		t.Fatal(err)
	}
	// another id while one is in flight: refused, on either token
	if _, _, err := s.RotateOwnMachineToken(m.ID, tok, "rot-thief", dueNow()); !errors.Is(err, ErrRotationInFlight) {
		t.Fatalf("another id on the replaced token: %v", err)
	}
	if _, _, err := s.RotateOwnMachineToken(m.ID, t1, "rot-thief", dueNow()); !errors.Is(err, ErrRotationInFlight) {
		t.Fatalf("another id on the new token: %v", err)
	}
	// the machine uses its new token: the sealed copy is blanked (finding 18) …
	if err := s.ConfirmMachineToken(m.ID, t1); err != nil {
		t.Fatal(err)
	}
	if pending, _, _ := machineRow(t, s, m.ID); pending != "" {
		t.Fatal("the new token's copy is kept after its first use")
	}
	// … and the replaced token, still inside its window, can't start a rotation of its own:
	// nothing is pending, and it isn't the current token
	if _, _, err := s.RotateOwnMachineToken(m.ID, tok, "rot-thief", dueNow()); !errors.Is(err, ErrTokenReplaced) {
		t.Fatalf("a rotation on the replaced token after the new one was used: %v", err)
	}
	// nor can the replaced token's own rotation id fetch anything now
	if _, _, err := s.RotateOwnMachineToken(m.ID, tok, "rot-a", dueNow()); !errors.Is(err, ErrTokenReplaced) {
		t.Fatalf("a retry after the new token was used: %v", err)
	}
}

// Review finding 18: the sealed copy of a rotation's token goes at its first use (only its
// own: a newer rotation's copy stays), and the sweep blanks one whose window passed unused.
func TestMachineTokenPendingBlanked(t *testing.T) {
	s := testStore(t)
	m, tok, err := s.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	ageToken(t, s, m.ID, 85*24*time.Hour)
	t1, _, err := s.RotateOwnMachineToken(m.ID, tok, "rot-1", dueNow())
	if err != nil {
		t.Fatal(err)
	}
	// the replaced token's request doesn't confirm anything
	if err := s.ConfirmMachineToken(m.ID, tok); err != nil {
		t.Fatal(err)
	}
	if pending, _, _ := machineRow(t, s, m.ID); pending == "" {
		t.Fatal("the replaced token's request blanked the new token's copy")
	}
	// inside the window, the sweep leaves it
	s.BlankExpiredMachineTokens()
	if pending, _, _ := machineRow(t, s, m.ID); pending == "" {
		t.Fatal("the sweep blanked a copy inside its window")
	}
	// its window passed unused: the sweep blanks it
	if _, err := s.db.Exec(`UPDATE machines SET token_pending_at=? WHERE id=?`, now()-11*time.Minute.Milliseconds(), m.ID); err != nil {
		t.Fatal(err)
	}
	s.BlankExpiredMachineTokens()
	if pending, at, _ := machineRow(t, s, m.ID); pending != "" || at != 0 {
		t.Fatalf("the sweep left an expired copy: %q %d", pending, at)
	}
	// a token's first use blanks its own copy
	ageToken(t, s, m.ID, 85*24*time.Hour)
	t2, _, err := s.RotateOwnMachineToken(m.ID, t1, "rot-2", dueNow())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmMachineToken(m.ID, t2); err != nil {
		t.Fatal(err)
	}
	if pending, at, _ := machineRow(t, s, m.ID); pending != "" || at != 0 {
		t.Fatalf("the first use left the copy: %q %d", pending, at)
	}
	if mm, _, err := s.MachineByToken(t2); err != nil || mm.TokenPending {
		t.Fatalf("after its first use: %+v %v", mm, err)
	}
}

// A machine enrolled before token rotation gets its 90 days started at its first request:
// the stamp only fills an empty one, and only for a machine that has a token.
func TestMachineTokenStamp(t *testing.T) {
	s := testStore(t)
	m, _, err := s.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	issuedOf := func(id string) int64 {
		t.Helper()
		mm, err := s.Machine(id)
		if err != nil {
			t.Fatal(err)
		}
		return mm.TokenIssued
	}
	if err := s.StampMachineTokenIssued(m.ID); err != nil {
		t.Fatal(err)
	}
	before := issuedOf(m.ID)
	if before == 0 {
		t.Fatal("the stamp didn't start the clock")
	}
	time.Sleep(2 * time.Millisecond)
	if err := s.StampMachineTokenIssued(m.ID); err != nil {
		t.Fatal(err)
	}
	if again := issuedOf(m.ID); again != before {
		t.Fatalf("a second stamp moved the issue time: %d → %d", before, again)
	}
	// "this machine" enrols without a token: it's left alone, and gets none
	if err := s.CreateLocalMachine(4); err != nil {
		t.Fatal(err)
	}
	if err := s.StampMachineTokenIssued(LocalMachine); err != nil {
		t.Fatal(err)
	}
	if issued := issuedOf(LocalMachine); issued != 0 {
		t.Fatalf("this machine's issue time: %d", issued)
	}
	if _, err := s.IssueMachineToken(LocalMachine); err == nil {
		t.Fatal("this machine was given a token")
	}
}
