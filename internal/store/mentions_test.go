package store

import (
	"slices"
	"testing"
)

// The models the user @mentions in the coordinator stay open until an agent is started on
// them: in order and once each; a message mid-turn adds its own; turns its agents or an
// answer start keep them; the user's next message replaces them; an agent's mail names none.
func TestOpenMentions(t *testing.T) {
	s := testStore(t)
	put := func(m *Mail) {
		t.Helper()
		if err := s.PutMail(m); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func(threadID string) {
		t.Helper()
		ms, err := s.TakeMail(threadID, 10, true)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]int64, len(ms))
		for i, x := range ms {
			ids[i] = x.ID
		}
		if _, err := s.ConfirmMail(threadID, ids); err != nil {
			t.Fatal(err)
		}
	}
	want := func(threadID string, ids, used []string) {
		t.Helper()
		gotIDs, gotUsed := s.OpenMentions(threadID)
		if !slices.Equal(gotIDs, ids) || !slices.Equal(gotUsed, used) {
			t.Fatalf("open %v used %v, want %v %v", gotIDs, gotUsed, ids, used)
		}
	}

	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "plan it", Mentions: []string{"p/a", "p/b", "p/a"}})
	put(&Mail{ThreadID: "t1", FromThread: "t2", Kind: "agent", Body: "use p/x", Mentions: []string{"p/x"}})
	confirm("t1")
	want("t1", []string{"p/a", "p/b"}, nil)

	// a message that reaches the turn adds its own; one without any keeps them
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "and review", Mentions: []string{"p/c", "p/b"}})
	if _, err := s.InterjectMail("t1", 10); err != nil {
		t.Fatal(err)
	}
	want("t1", []string{"p/a", "p/b", "p/c"}, nil)
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "thanks"})
	if _, err := s.InterjectMail("t1", 10); err != nil {
		t.Fatal(err)
	}
	want("t1", []string{"p/a", "p/b", "p/c"}, nil)

	// an agent started on one uses it up (once; a model not mentioned is no use)
	s.UseMention("t1", "p/a")
	s.UseMention("t1", "p/a")
	s.UseMention("t1", "p/zz")
	want("t1", []string{"p/a", "p/b", "p/c"}, []string{"p/a"})

	// the turn ends, an agent's report or the user's answer starts the next: still open
	s.EndGrant("t1")
	put(&Mail{ThreadID: "t1", FromThread: "t2", Kind: "report", Body: "done"})
	confirm("t1")
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "answer", Body: "Q: which?\nA: the second"})
	confirm("t1")
	want("t1", []string{"p/a", "p/b", "p/c"}, []string{"p/a"})

	// the user's next message replaces them: with its own, or none
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "now @d", Mentions: []string{"p/d"}})
	confirm("t1")
	want("t1", []string{"p/d"}, nil)
	put(&Mail{ThreadID: "t1", FromThread: "user", Kind: "user", Body: "why three agents?"})
	confirm("t1")
	want("t1", nil, nil)

	// an agent's mail alone names nothing
	put(&Mail{ThreadID: "t3", FromThread: "t2", Kind: "report", Body: "done", Mentions: []string{"p/x"}})
	confirm("t3")
	want("t3", nil, nil)
}
