package store

import (
	"slices"
	"testing"
)

// The models the user @mentions in the coordinator go with the turn their message starts or
// reaches, in order and once each; an agent's mail names none; a new turn starts without them.
func TestTurnMentions(t *testing.T) {
	s := testStore(t)
	put := func(m *Mail) {
		t.Helper()
		if err := s.PutMail(m); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func(threadID string) Grant {
		t.Helper()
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

	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "plan it", Mentions: []string{"p/a", "p/b", "p/a"}})
	put(&Mail{ThreadID: "t1", FromThread: "t2", Kind: "agent", Body: "use p/x", Mentions: []string{"p/x"}})
	if g := confirm("t1"); !slices.Equal(g.Mentions, []string{"p/a", "p/b"}) {
		t.Fatalf("the turn's mentions: %v", g.Mentions)
	}
	if got := s.Grant("t1").Mentions; !slices.Equal(got, []string{"p/a", "p/b"}) {
		t.Fatalf("stored: %v", got)
	}

	// a message that reaches the turn adds its own; one without any keeps them
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "and review", Mentions: []string{"p/c", "p/b"}})
	if _, err := s.InterjectMail("t1", 10); err != nil {
		t.Fatal(err)
	}
	if got := s.Grant("t1").Mentions; !slices.Equal(got, []string{"p/a", "p/b", "p/c"}) {
		t.Fatalf("after a message mid-turn: %v", got)
	}
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "thanks"})
	put(&Mail{ThreadID: "t1", FromThread: "t2", Kind: "report", Body: "done"})
	if _, err := s.InterjectMail("t1", 10); err != nil {
		t.Fatal(err)
	}
	if got := s.Grant("t1").Mentions; !slices.Equal(got, []string{"p/a", "p/b", "p/c"}) {
		t.Fatalf("a message without mentions changed them: %v", got)
	}

	// the turn ends: gone; the next turn has only its own messages'
	s.EndGrant("t1")
	if got := s.Grant("t1").Mentions; len(got) != 0 {
		t.Fatalf("after the turn: %v", got)
	}
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "why three agents?"})
	if g := confirm("t1"); len(g.Mentions) != 0 {
		t.Fatalf("a new turn kept the old mentions: %v", g.Mentions)
	}

	// an agent's mail alone starts a turn with none
	put(&Mail{ThreadID: "t3", FromThread: "t2", Kind: "report", Body: "done", Mentions: []string{"p/x"}})
	if g := confirm("t3"); len(g.Mentions) != 0 {
		t.Fatalf("an agent's mail named a model: %v", g.Mentions)
	}
}
