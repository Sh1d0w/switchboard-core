package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func reviewStore(t *testing.T) (*Store, *Thread, *Thread) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	p := &Project{Name: "p"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	a := &Thread{ProjectID: p.ID, Kind: "chat"}
	b := &Thread{ProjectID: p.ID, Kind: "chat"}
	for _, th := range []*Thread{a, b} {
		if err := s.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	return s, a, b
}

func count(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReviewCommentsLifecycle(t *testing.T) {
	s, a, b := reviewStore(t)
	c1 := &ReviewComment{ThreadID: a.ID, Repo: "app", Path: "x.go", Side: "new", LineStart: 3, LineEnd: 4, Commit: "c1", Snippet: "a\nb", Body: "one", State: ReviewDraft}
	c2 := &ReviewComment{ThreadID: a.ID, Repo: "app", Path: "y.go", Side: "old", LineStart: 9, LineEnd: 9, Commit: "c1", Snippet: "z", Body: "two", State: ReviewDraft}
	other := &ReviewComment{ThreadID: b.ID, Repo: "app", Path: "x.go", Side: "new", LineStart: 1, LineEnd: 1, Commit: "c1", Body: "b's", State: ReviewDraft}
	if err := s.PutReviewComments([]*ReviewComment{c1, c2, other}); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CountReviewDrafts(a.ID); n != 2 {
		t.Fatalf("drafts: %d", n)
	}
	if err := s.AddReviewReply(&ReviewReply{CommentID: c1.ID, Author: "agent", Body: "hi"}, ReviewReplied, 0); err == nil {
		t.Fatal("replied to a draft")
	}
	if err := s.SetReviewState(c1.ID, ReviewResolved); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolved a draft: %v", err)
	}
	ids, err := s.SendReviewDrafts(a.ID, "rv_1")
	if err != nil || len(ids) != 2 || ids[0] != c1.ID {
		t.Fatalf("send: %v %v", ids, err)
	}
	if err := s.SetReviewDraftBody(c1.ID, "edited"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("edited a sent comment: %v", err)
	}
	if err := s.AddReviewReply(&ReviewReply{CommentID: c1.ID, Author: "agent", Body: "done"}, ReviewResolved, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.AddReviewReply(&ReviewReply{CommentID: c1.ID, Author: "user", Body: "thanks"}, ReviewOpen, 0); err != nil {
		t.Fatal(err)
	}
	// an author's replies on one comment are capped (the user's don't count toward the agent's)
	if err := s.AddReviewReply(&ReviewReply{CommentID: c1.ID, Author: "agent", Body: "again"}, ReviewReplied, 1); !errors.Is(err, ErrTooManyReplies) {
		t.Fatalf("a reply over the cap: %v", err)
	}
	// and two batched moves/outdates go in together
	if err := s.ReanchorReviews([]ReviewMove{{ID: c1.ID, Start: 3, End: 4, Commit: "c1"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveReviewComment(c2.ID, 12, 12, "c2"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkReviewOutdated(c2.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveReviewComment(c2.ID, 1, 1, "c3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("moved an outdated comment: %v", err)
	}
	cs, err := s.ReviewComments(a.ID)
	if err != nil || len(cs) != 2 {
		t.Fatalf("list: %d %v", len(cs), err)
	}
	if cs[0].State != ReviewOpen || cs[0].ReviewID != "rv_1" || len(cs[0].Replies) != 2 || cs[0].Replies[0].Body != "done" || cs[0].Replies[1].Author != "user" {
		t.Fatalf("c1: %+v", cs[0])
	}
	if !cs[1].Outdated || cs[1].LineStart != 12 || cs[1].Commit != "c2" || cs[1].Snippet != "z" || len(cs[1].Replies) != 0 {
		t.Fatalf("c2: %+v", cs[1])
	}

	// a review that couldn't be delivered: drafts come back, comments sent at once go
	now := &ReviewComment{ThreadID: a.ID, ReviewID: "rv_2", Repo: "app", Path: "z.go", Side: "new", LineStart: 1, LineEnd: 1, Commit: "c1", Body: "now", State: ReviewOpen}
	d := &ReviewComment{ThreadID: a.ID, Repo: "app", Path: "z.go", Side: "new", LineStart: 2, LineEnd: 2, Commit: "c1", Body: "d", State: ReviewDraft}
	_ = s.PutReviewComments([]*ReviewComment{now, d})
	sent, _ := s.SendReviewDrafts(a.ID, "rv_2")
	if err := s.UnsendReview(a.ID, "rv_2", sent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReviewComment(now.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("an undelivered comment stayed")
	}
	if c, _ := s.ReviewComment(d.ID); c.State != ReviewDraft || c.ReviewID != "" {
		t.Fatalf("an undelivered draft: %+v", c)
	}

	// deleting the chat deletes its comments and replies, and nothing else's
	if _, err := s.DeleteThreads([]string{a.ID}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM review_comments WHERE thread_id=?`, a.ID); n != 0 {
		t.Fatalf("comments left: %d", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM review_replies`); n != 0 {
		t.Fatalf("replies left: %d", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM review_comments WHERE thread_id=?`, b.ID); n != 1 {
		t.Fatalf("the other chat's comments: %d", n)
	}
	// and the project's delete takes the rest (also chats it wasn't given)
	_, _ = s.SendReviewDrafts(b.ID, "rv_b")
	if err := s.AddReviewReply(&ReviewReply{CommentID: other.ID, Author: "agent", Body: "x"}, ReviewReplied, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteProject(a.ProjectID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM review_comments`) + count(t, s, `SELECT COUNT(*) FROM review_replies`); n != 0 {
		t.Fatalf("comments or replies outlived the project: %d", n)
	}
}
