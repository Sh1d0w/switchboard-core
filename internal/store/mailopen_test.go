package store

import (
	"strconv"
	"strings"
	"testing"
)

// PendingMailCounts reads only the open mail's index (a partial index needs its own term in
// the query, written out), and counts what PendingMail counts.
func TestPendingMailCountsReadsOpenMail(t *testing.T) {
	if !strings.Contains(openMail, strconv.Itoa(mailInFlight)) {
		t.Fatalf("openMail %q doesn't name mailInFlight (%d)", openMail, mailInFlight)
	}
	s := openTest(t)
	for i, kind := range []string{"user", "note", "agent", "relay", "user", "held"} {
		m := &Mail{ThreadID: "t" + strconv.Itoa(i%2), FromThread: "user", Kind: kind, Body: "x"}
		if err := s.PutMail(m); err != nil {
			t.Fatal(err)
		}
		switch i {
		case 0:
			_, _ = s.db.Exec(`UPDATE mailbox SET delivered=? WHERE id=?`, mailInFlight, m.ID)
		case 2:
			_, _ = s.db.Exec(`UPDATE mailbox SET delivered=12345 WHERE id=?`, m.ID)
		case 4:
			_, _ = s.db.Exec(`UPDATE mailbox SET delivered=-1 WHERE id=?`, m.ID)
		}
	}
	got, err := s.PendingMailCounts()
	if err != nil {
		t.Fatal(err)
	}
	for _, th := range []string{"t0", "t1"} {
		if n, _ := s.PendingMail(th); got[th] != n {
			t.Errorf("%s: counts %d, PendingMail %d", th, got[th], n)
		}
	}
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT thread_id, COUNT(*) FROM mailbox WHERE `+openMail+` AND `+pendingWhere+` GROUP BY thread_id`,
		mailInFlight, NoteMail, RelayMail, HeldMail)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var a, b, c int
		var d string
		_ = rows.Scan(&a, &b, &c, &d)
		plan = append(plan, d)
	}
	if !strings.Contains(strings.Join(plan, "; "), "mailbox_open") {
		t.Fatalf("plan doesn't use mailbox_open: %v", plan)
	}
}
