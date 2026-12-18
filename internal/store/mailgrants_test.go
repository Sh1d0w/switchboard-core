package store

import (
	"slices"
	"strings"
	"testing"
)

func probeTurn(t *testing.T, s *Store, th string, m *Mail) {
	t.Helper()
	if err := s.PutMail(m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TakeMail(th, 10, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMail(th, []int64{m.ID}); err != nil {
		t.Fatal(err)
	}
}

// Major 1: mentions the user left open in an earlier turn survive a turn started by an
// agent's message; undoing an unrelated interjected agent note must not wipe them.
func TestUndeliverKeepsEarlierTurnMentions(t *testing.T) {
	s := testStore(t)
	th := "lead"
	probeTurn(t, s, th, &Mail{ThreadID: th, FromThread: "user", Kind: "user", Body: "ask @m1", Mentions: []string{"m1"}})
	if ids, _ := s.OpenMentions(th); !slices.Contains(ids, "m1") {
		t.Fatalf("setup: %v", ids)
	}
	probeTurn(t, s, th, &Mail{ThreadID: th, FromThread: "kid", Kind: "report", Body: "done"})
	if ids, _ := s.OpenMentions(th); !slices.Contains(ids, "m1") {
		t.Fatalf("agent turn dropped mentions: %v", ids)
	}
	note := &Mail{ThreadID: th, FromThread: "kid2", Kind: "agent", Body: "fyi"}
	if err := s.PutMail(note); err != nil {
		t.Fatal(err)
	}
	if in, _, err := s.InterjectMailInline(th, 20, 16384, 17408, 600); err != nil || len(in) != 1 {
		t.Fatalf("interject %v %v", in, err)
	}
	if err := s.UndeliverMail(th, []int64{note.ID}); err != nil {
		t.Fatal(err)
	}
	if ids, _ := s.OpenMentions(th); !slices.Contains(ids, "m1") {
		t.Errorf("undoing an unrelated agent note wiped the user's open mention: %v", ids)
	}
}

// Major 2a: a turn's grant that expired is not revived by an undo.
func TestUndeliverDoesNotReviveExpiredGrant(t *testing.T) {
	s := testStore(t)
	th := "lead"
	probeTurn(t, s, th, &Mail{ThreadID: th, FromThread: "user", Kind: "user", Body: "go"})
	old := now() - grantTTL.Milliseconds() - 60_000
	s.db.Exec(`UPDATE grants SET created=? WHERE thread_id=?`, old, th)
	s.db.Exec(`UPDATE mailbox SET created=? WHERE thread_id=?`, old, th)
	if g := s.Grant(th); g.User {
		t.Fatalf("not expired: %+v", g)
	}
	note := &Mail{ThreadID: th, FromThread: "kid", Kind: "agent", Body: "fyi"}
	s.PutMail(note)
	if in, _, err := s.InterjectMailInline(th, 20, 16384, 17408, 600); err != nil || len(in) != 1 {
		t.Fatalf("interject %v %v", in, err)
	}
	if err := s.UndeliverMail(th, []int64{note.ID}); err != nil {
		t.Fatal(err)
	}
	if g := s.Grant(th); g.User || g.Wrote {
		t.Errorf("expired user-turn grant revived by undo: %+v", g)
	}
}

// Major 2b: a push grant still in force (the turn started 30 min ago with a user message
// that had waited 1h45 in the queue) is kept by an undo.
func TestUndeliverKeepsValidPush(t *testing.T) {
	s := testStore(t)
	th := "lead"
	m := &Mail{ThreadID: th, FromThread: "user", Kind: "user", Body: "push it", Grant: Grant{Push: true}}
	s.PutMail(m)
	s.db.Exec(`UPDATE mailbox SET created=? WHERE id=?`, now()-grantTTL.Milliseconds()+15*60_000, m.ID)
	s.TakeMail(th, 10, true)
	if g, _ := s.ConfirmMail(th, []int64{m.ID}); !g.Push {
		t.Fatalf("setup %+v", g)
	}
	s.db.Exec(`UPDATE mailbox SET created=created-? WHERE id=?`, 30*60_000, m.ID)
	s.db.Exec(`UPDATE grants SET created=created-? WHERE thread_id=?`, 30*60_000, th)
	if g := s.Grant(th); !g.Push {
		t.Fatalf("grant should still be in force: %+v", g)
	}
	note := &Mail{ThreadID: th, FromThread: "kid", Kind: "agent", Body: "fyi"}
	s.PutMail(note)
	if in, _, err := s.InterjectMailInline(th, 20, 16384, 17408, 600); err != nil || len(in) != 1 {
		t.Fatalf("interject %v %v", in, err)
	}
	s.UndeliverMail(th, []int64{note.ID})
	if g := s.Grant(th); !g.Push {
		t.Errorf("undo of an unrelated note dropped the turn's push grant still in force: %+v", g)
	}
}

// Minor 3: mail deferred only for the shared budget doesn't set Behind on its sender's
// later mail (that mail either fits or waits without a false "next turn" notice).
func TestBehindOnlyForNoticeWorthyBlocker(t *testing.T) {
	s := testStore(t)
	th := "lead"
	for _, n := range []int{8000, 8000, 8000, 50} {
		if err := s.PutMail(&Mail{ThreadID: th, FromThread: "kid", Kind: "agent", Body: strings.Repeat("x", n)}); err != nil {
			t.Fatal(err)
		}
	}
	in, def, err := s.InterjectMailInline(th, 20, 16384, 17408, 600)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range def {
		if m.Behind {
			t.Errorf("mail #%d bytes=%d marked Behind behind a budget-only deferral", m.ID, m.Bytes)
		}
		if noticeWorthyStore(m) {
			t.Errorf("mail #%d bytes=%d is notice-worthy but only left for budget", m.ID, m.Bytes)
		}
	}
	// The later 50-byte mail fits in the remaining budget and goes inline.
	found := slices.ContainsFunc(in, func(m Mail) bool { return m.Bytes == 50 || len(m.Body) == 50 })
	if !found {
		t.Errorf("later short mail didn't go inline: inline=%d deferred=%d", len(in), len(def))
	}
}

func noticeWorthyStore(m Mail) bool {
	return m.Behind || m.Bytes > 16384 || m.Cost > 17408 || m.Lines > 600
}

// Minor 4: deleting a chat/project and restoring a backup clear grant_mail and grant_base too.
func TestGrantTablesCleanedWithChatsAndRestore(t *testing.T) {
	s := testStore(t)
	p := &Project{Name: "p"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &Thread{ProjectID: p.ID, Kind: "chat"}
	if err := s.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	m := &Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "go"}
	if err := s.PutMail(m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TakeMail(th.ID, 10, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMail(th.ID, []int64{m.ID}); err != nil {
		t.Fatal(err)
	}
	note := &Mail{ThreadID: th.ID, FromThread: "kid", Kind: "agent", Body: "fyi"}
	s.PutMail(note)
	if _, _, err := s.InterjectMailInline(th.ID, 10, 16384, 17408, 600); err != nil {
		t.Fatal(err)
	}
	count := func(tbl string) int {
		var n int
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM ` + tbl).Scan(&n)
		return n
	}
	if count("grant_mail") == 0 || count("grant_base") == 0 {
		t.Fatalf("setup: grant_mail=%d grant_base=%d", count("grant_mail"), count("grant_base"))
	}
	if err := s.stopRestored(); err != nil {
		t.Fatal(err)
	}
	if count("grant_mail") != 0 || count("grant_base") != 0 {
		t.Errorf("restore kept grant rows: grant_mail=%d grant_base=%d", count("grant_mail"), count("grant_base"))
	}
	if _, _, err := s.InterjectMailInline(th.ID, 10, 16384, 17408, 600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteThreads([]string{th.ID}); err != nil {
		t.Fatal(err)
	}
	if count("grant_mail") != 0 || count("grant_base") != 0 {
		t.Errorf("DeleteThreads kept grant rows: mail=%d base=%d", count("grant_mail"), count("grant_base"))
	}
}
