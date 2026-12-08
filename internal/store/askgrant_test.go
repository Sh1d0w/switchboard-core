package store

import (
	"path/filepath"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// The user's Yes to a question about one pull request: it reaches the turn their answer
// starts, covers that request and that action alone, and is spent on first use.
func TestAskGrantScopeAndLifetime(t *testing.T) {
	s := testStore(t)
	ask := &AskedPR{Repo: "app", Number: 20, Action: "ready"}
	confirm := func(threadID string, m *Mail) Grant {
		t.Helper()
		if err := s.PutMail(m); err != nil {
			t.Fatal(err)
		}
		ms, err := s.TakeMail(threadID, 10, true)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]int64, len(ms))
		for i, x := range ms {
			ids[i] = x.ID
		}
		g, err := s.ConfirmMail(threadID, ids)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}

	g := confirm("t1", &Mail{ThreadID: "t1", FromThread: "user", Kind: "answer", Body: "Q: …\nA: Yes", Grant: Grant{Ask: ask}})
	if g.Ask == nil || *g.Ask != *ask {
		t.Fatalf("the answer's permission: %+v", g.Ask)
	}
	if g.Push || g.PR {
		t.Errorf("an answer must not grant push or PR: %+v", g)
	}
	if got := s.Grant("t1"); got.Ask == nil || *got.Ask != *ask {
		t.Fatalf("stored: %+v", got.Ask)
	}

	// it reaches only this request, this repository and this action
	for _, c := range []struct {
		repo   string
		num    int
		action string
	}{{"app", 21, "ready"}, {"other", 20, "ready"}, {"", 20, "ready"}, {"app", 0, "ready"}, {"app", 20, "merge"}, {"app", 20, "closed"}} {
		if s.Grant("t1").Ask.Covers(c.repo, c.num, c.action) {
			t.Errorf("covers %q #%d %q", c.repo, c.num, c.action)
		}
	}
	if !s.Grant("t1").Ask.Covers("app", 20, "ready") {
		t.Fatal("the very request it was given for")
	}
	// merge covers taking it out of draft, ready does not cover merging
	m := &AskedPR{Repo: "app", Number: 20, Action: "merge"}
	if !m.Covers("app", 20, "ready") || !m.Covers("app", 20, "merge") {
		t.Error("a Yes to merging covers taking it out of draft")
	}

	// one Yes, one action: the first use spends it
	if !s.UseAskGrant("t1", "app", 20, "ready") {
		t.Fatal("first use")
	}
	if s.UseAskGrant("t1", "app", 20, "ready") {
		t.Fatal("used twice")
	}
	if s.Grant("t1").Ask != nil {
		t.Fatal("still there after use")
	}

	// it never outlives the turn
	g = confirm("t2", &Mail{ThreadID: "t2", FromThread: "user", Kind: "answer", Body: "A: Yes", Grant: Grant{Ask: ask}})
	if g.Ask == nil {
		t.Fatal("t2")
	}
	s.EndGrant("t2")
	if s.Grant("t2").Ask != nil || s.UseAskGrant("t2", "app", 20, "ready") {
		t.Fatal("it outlived its turn")
	}
	// the next turn starts without it
	_ = confirm("t2", &Mail{ThreadID: "t2", FromThread: "user", Kind: "answer", Body: "A: Yes", Grant: Grant{Ask: ask}})
	_ = confirm("t2", &Mail{ThreadID: "t2", FromThread: "user", Kind: "user", Body: "carry on"})
	if s.Grant("t2").Ask != nil {
		t.Fatal("it carried over into the next turn")
	}
}

// Only the user's own answer carries it: not an agent's message, not what a coordinator
// passes on, and not an answer that waited longer than a turn's permission may live.
func TestAskGrantOnlyFromTheUsersAnswer(t *testing.T) {
	s := testStore(t)
	ask := &AskedPR{Repo: "app", Number: 20, Action: "merge"}
	cases := []struct {
		name string
		m    Mail
	}{
		{"an agent's message", Mail{ThreadID: "t1", FromThread: "t9", Kind: "agent", Body: "x", Grant: Grant{Ask: ask}}},
		{"passed on by a coordinator", Mail{ThreadID: "t1", FromThread: "t9", Kind: "agent", Body: "x", Grant: Grant{PR: true, Ask: ask}, PassedOn: true}},
		{"a task", Mail{ThreadID: "t1", FromThread: "t9", Kind: "task", Body: "x", Grant: Grant{Ask: ask}, PassedOn: true}},
		{"a report", Mail{ThreadID: "t1", FromThread: "t9", Kind: "report", Body: "x", Grant: Grant{Ask: ask}}},
		{"the system", Mail{ThreadID: "t1", FromThread: "system", Kind: "system", Body: "x", Grant: Grant{Ask: ask}}},
	}
	for _, c := range cases {
		m := c.m
		if err := s.PutMail(&m); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := s.db.QueryRow(`SELECT grant_ask FROM mailbox WHERE id=?`, m.ID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != "" {
			t.Errorf("%s carried the answer permission: %s", c.name, got)
		}
	}
	// an answer that waited too long grants nothing either
	if err := s.PutMail(&Mail{ThreadID: "t2", FromThread: "user", Kind: "answer", Body: "A: Yes", Grant: Grant{Ask: ask}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE mailbox SET created=? WHERE thread_id='t2'`, now()-grantTTL.Milliseconds()-1000); err != nil {
		t.Fatal(err)
	}
	ms, _ := s.TakeMail("t2", 10, true)
	ids := make([]int64, len(ms))
	for i, x := range ms {
		ids[i] = x.ID
	}
	if g, err := s.ConfirmMail("t2", ids); err != nil || g.Ask != nil {
		t.Fatalf("a stale answer granted %+v (%v)", g.Ask, err)
	}
}

// Two answers about different requests in one turn cancel each other out: neither is granted.
func TestAskGrantTwoRequestsCancel(t *testing.T) {
	s := testStore(t)
	a := &AskedPR{Repo: "app", Number: 20, Action: "merge"}
	b := &AskedPR{Repo: "app", Number: 21, Action: "merge"}
	for _, x := range []*AskedPR{a, b} {
		if err := s.PutMail(&Mail{ThreadID: "t1", FromThread: "user", Kind: "answer", Body: "A: Yes", Grant: Grant{Ask: x}}); err != nil {
			t.Fatal(err)
		}
	}
	ms, _ := s.TakeMail("t1", 10, true)
	ids := make([]int64, len(ms))
	for i, x := range ms {
		ids[i] = x.ID
	}
	if g, _ := s.ConfirmMail("t1", ids); g.Ask != nil {
		t.Fatalf("two different requests granted %+v", g.Ask)
	}

	// the same, mid-turn: a second answer about another request drops the first
	if err := s.PutMail(&Mail{ThreadID: "t2", FromThread: "user", Kind: "answer", Body: "A: Yes", Grant: Grant{Ask: a}}); err != nil {
		t.Fatal(err)
	}
	ms, _ = s.TakeMail("t2", 10, true)
	ids = ids[:0]
	for _, x := range ms {
		ids = append(ids, x.ID)
	}
	if _, err := s.ConfirmMail("t2", ids); err != nil {
		t.Fatal(err)
	}
	for _, x := range []*AskedPR{b} {
		if err := s.PutMail(&Mail{ThreadID: "t2", FromThread: "user", Kind: "answer", Body: "A: Yes", Grant: Grant{Ask: x}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.InterjectMail("t2", 10); err != nil {
		t.Fatal(err)
	}
	if g := s.Grant("t2"); g.Ask != nil {
		t.Fatalf("a second request mid-turn granted %+v", g.Ask)
	}

	// an answer arriving mid-turn about the same request keeps it; an unrelated message
	// (the user writing again) does not drop it
	if err := s.PutMail(&Mail{ThreadID: "t3", FromThread: "user", Kind: "answer", Body: "A: Yes", Grant: Grant{Ask: a}}); err != nil {
		t.Fatal(err)
	}
	ms, _ = s.TakeMail("t3", 10, true)
	ids = ids[:0]
	for _, x := range ms {
		ids = append(ids, x.ID)
	}
	if _, err := s.ConfirmMail("t3", ids); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMail(&Mail{ThreadID: "t3", FromThread: "user", Kind: "user", Body: "and tell me when it's done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InterjectMail("t3", 10); err != nil {
		t.Fatal(err)
	}
	if g := s.Grant("t3"); g.Ask == nil || *g.Ask != *a {
		t.Fatalf("an unrelated message dropped it: %+v", g.Ask)
	}
}
