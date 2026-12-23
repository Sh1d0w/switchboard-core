package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Code review comments the user leaves on a chat's diff (a request's Changes, or its branch). Each is
// anchored to a line range on one side of one file in one repository, at the branch tip it
// was made on, and keeps the code it refers to (the snippet) so it can follow the code when
// the branch moves. A comment is a draft until it is sent with a review; replies (the
// user's and the agent's) form its thread. Everything belongs to the chat and goes with it.

const reviewSchema = `
CREATE TABLE IF NOT EXISTS review_comments(
  id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, review_id TEXT NOT NULL DEFAULT '',
  repo TEXT NOT NULL, path TEXT NOT NULL, side TEXT NOT NULL,
  line_start INTEGER NOT NULL, line_end INTEGER NOT NULL, "commit" TEXT NOT NULL,
  snippet TEXT NOT NULL, body TEXT NOT NULL, state TEXT NOT NULL, outdated INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS review_comments_thread ON review_comments(thread_id, created);
CREATE TABLE IF NOT EXISTS review_replies(
  id TEXT PRIMARY KEY, comment_id TEXT NOT NULL, thread_id TEXT NOT NULL, author TEXT NOT NULL,
  body TEXT NOT NULL, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS review_replies_comment ON review_replies(comment_id, created);
`

// Review comment states. Outdated is separate (ReviewComment.Outdated): a resolved comment
// can be outdated too.
const (
	ReviewDraft    = "draft"    // not sent yet
	ReviewOpen     = "open"     // sent, waiting for the agent
	ReviewReplied  = "replied"  // the agent answered without resolving it
	ReviewResolved = "resolved" // done (the agent said so, or the user resolved it)
)

type ReviewComment struct {
	ID        string `json:"id"`
	ThreadID  string `json:"thread_id"`
	ReviewID  string `json:"review_id"` // the review it was sent with ("" while a draft)
	Repo      string `json:"repo"`
	Path      string `json:"path"`
	Side      string `json:"side"` // new | old
	LineStart int    `json:"line_start"`
	LineEnd   int    `json:"line_end"`
	Commit    string `json:"commit"` // the branch tip its lines are numbered at
	Snippet   string `json:"snippet"`
	Body      string `json:"body"`
	State     string `json:"state"`
	// Outdated: the branch moved and its lines are gone from the diff.
	Outdated bool          `json:"outdated"`
	Created  int64         `json:"created"`
	Updated  int64         `json:"updated"`
	Replies  []ReviewReply `json:"replies"`
}

type ReviewReply struct {
	ID        string `json:"id"`
	CommentID string `json:"comment_id"`
	Author    string `json:"author"` // user | agent
	Body      string `json:"body"`
	Created   int64  `json:"created"`
}

const reviewCols = `id,thread_id,review_id,repo,path,side,line_start,line_end,"commit",snippet,body,state,outdated,created,updated`

func scanReview(sc interface{ Scan(...any) error }) (*ReviewComment, error) {
	var c ReviewComment
	var out int
	if err := sc.Scan(&c.ID, &c.ThreadID, &c.ReviewID, &c.Repo, &c.Path, &c.Side, &c.LineStart, &c.LineEnd, &c.Commit,
		&c.Snippet, &c.Body, &c.State, &out, &c.Created, &c.Updated); err != nil {
		return nil, err
	}
	c.Outdated = out == 1
	c.Replies = []ReviewReply{}
	return &c, nil
}

// PutReviewComments stores new comments (all or none), giving each an id.
func (s *Store) PutReviewComments(cs []*ReviewComment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	for _, c := range cs {
		c.ID, c.Created, c.Updated, c.Replies = NewID("rc_"), t, t, []ReviewReply{}
		if _, err := tx.Exec(`INSERT INTO review_comments(`+reviewCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, c.ThreadID, c.ReviewID, c.Repo, c.Path, c.Side, c.LineStart, c.LineEnd, c.Commit,
			c.Snippet, c.Body, c.State, b2i(c.Outdated), c.Created, c.Updated); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReviewComments lists a chat's comments, oldest first, each with its replies.
func (s *Store) ReviewComments(threadID string) ([]ReviewComment, error) {
	rows, err := s.db.Query(`SELECT `+reviewCols+` FROM review_comments WHERE thread_id=? ORDER BY created, rowid`, threadID)
	if err != nil {
		return nil, err
	}
	var out []ReviewComment
	at := map[string]int{}
	for rows.Next() {
		c, err := scanReview(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		at[c.ID] = len(out)
		out = append(out, *c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	reps, err := s.db.Query(`SELECT id,comment_id,author,body,created FROM review_replies WHERE thread_id=? ORDER BY created, rowid`, threadID)
	if err != nil {
		return nil, err
	}
	defer reps.Close()
	for reps.Next() {
		var r ReviewReply
		if err := reps.Scan(&r.ID, &r.CommentID, &r.Author, &r.Body, &r.Created); err != nil {
			return nil, err
		}
		if i, ok := at[r.CommentID]; ok {
			out[i].Replies = append(out[i].Replies, r)
		}
	}
	return out, reps.Err()
}

// ReviewComment returns one comment with its replies.
func (s *Store) ReviewComment(id string) (*ReviewComment, error) {
	c, err := scanReview(s.db.QueryRow(`SELECT `+reviewCols+` FROM review_comments WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT id,comment_id,author,body,created FROM review_replies WHERE comment_id=? ORDER BY created, rowid`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r ReviewReply
		if err := rows.Scan(&r.ID, &r.CommentID, &r.Author, &r.Body, &r.Created); err != nil {
			return nil, err
		}
		c.Replies = append(c.Replies, r)
	}
	return c, rows.Err()
}

// CountReviewDrafts is how many unsent comments a chat has.
func (s *Store) CountReviewDrafts(threadID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM review_comments WHERE thread_id=? AND state=?`, threadID, ReviewDraft).Scan(&n)
	return n, err
}

// SendReviewDrafts marks all of a chat's drafts sent with a review, and returns them.
func (s *Store) SendReviewDrafts(threadID, reviewID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM review_comments WHERE thread_id=? AND state=? ORDER BY created, rowid`, threadID, ReviewDraft)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if _, err := tx.Exec(`UPDATE review_comments SET state=?, review_id=?, updated=? WHERE thread_id=? AND state=?`,
		ReviewOpen, reviewID, now(), threadID, ReviewDraft); err != nil {
		return nil, err
	}
	return ids, tx.Commit()
}

// UnsendReview turns a review's comments back into drafts (its message couldn't be
// delivered), and deletes the ones that were never drafts (sent at once).
func (s *Store) UnsendReview(threadID, reviewID string, wereDrafts []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(wereDrafts) > 0 {
		in, args := inList(wereDrafts)
		if _, err := tx.Exec(`UPDATE review_comments SET state='draft', review_id='' WHERE thread_id=? AND id IN `+in, append([]any{threadID}, args...)...); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM review_comments WHERE thread_id=? AND review_id=?`, threadID, reviewID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetReviewState changes a sent comment's state (resolve, reopen).
func (s *Store) SetReviewState(id, state string) error {
	return s.reviewUpdate(`UPDATE review_comments SET state=?, updated=? WHERE id=? AND state!='draft'`, state, now(), id)
}

// SetReviewDraftBody edits a draft (sent comments are what the agent read: they stay).
func (s *Store) SetReviewDraftBody(id, body string) error {
	return s.reviewUpdate(`UPDATE review_comments SET body=?, updated=? WHERE id=? AND state='draft'`, body, now(), id)
}

// DeleteReviewDraft deletes one unsent comment.
func (s *Store) DeleteReviewDraft(id string) error {
	return s.reviewUpdate(`DELETE FROM review_comments WHERE id=? AND state='draft'`, id)
}

// DeleteReviewDrafts discards all of a chat's unsent comments.
func (s *Store) DeleteReviewDrafts(threadID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM review_comments WHERE thread_id=? AND state='draft'`, threadID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// MoveReviewComment re-anchors a comment at the branch's new tip (its code moved).
func (s *Store) MoveReviewComment(id string, start, end int, commit string) error {
	return s.reviewUpdate(`UPDATE review_comments SET line_start=?, line_end=?, "commit"=? WHERE id=? AND outdated=0`, start, end, commit, id)
}

// MarkReviewOutdated: the comment's code is gone from the diff. It stays outdated.
func (s *Store) MarkReviewOutdated(id string) error {
	return s.reviewUpdate(`UPDATE review_comments SET outdated=1, updated=? WHERE id=?`, now(), id)
}

func (s *Store) reviewUpdate(q string, args ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ReviewMove is a comment followed to the branch's new tip.
type ReviewMove struct {
	ID         string
	Start, End int
	Commit     string
}

// ReanchorReviews applies what following the branch decided, in one transaction: comments
// moved to the new tip, and comments whose code changed or went, outdated (for good).
func (s *Store) ReanchorReviews(moves []ReviewMove, outdated []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range moves {
		if _, err := tx.Exec(`UPDATE review_comments SET line_start=?, line_end=?, "commit"=? WHERE id=? AND outdated=0`, m.Start, m.End, m.Commit, m.ID); err != nil {
			return err
		}
	}
	t := now()
	for _, id := range outdated {
		if _, err := tx.Exec(`UPDATE review_comments SET outdated=1, updated=? WHERE id=?`, t, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ErrTooManyReplies: an author reached the replies one comment takes from them.
var ErrTooManyReplies = errors.New("too many replies on this comment")

// AddReviewReply adds to a sent comment's thread and sets the comment's state with it. An
// author has at most limit replies on one comment (0: no limit).
func (s *Store) AddReviewReply(r *ReviewReply, state string, limit int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var threadID, cur string
	err = tx.QueryRow(`SELECT thread_id, state FROM review_comments WHERE id=?`, r.CommentID).Scan(&threadID, &cur)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if cur == ReviewDraft {
		return fmt.Errorf("that comment hasn't been sent yet")
	}
	if limit > 0 {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM review_replies WHERE comment_id=? AND author=?`, r.CommentID, r.Author).Scan(&n); err != nil {
			return err
		}
		if n >= limit {
			return ErrTooManyReplies
		}
	}
	r.ID, r.Created = NewID("rr_"), now()
	if _, err := tx.Exec(`INSERT INTO review_replies(id,comment_id,thread_id,author,body,created) VALUES(?,?,?,?,?,?)`,
		r.ID, r.CommentID, threadID, r.Author, r.Body, r.Created); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE review_comments SET state=?, updated=? WHERE id=?`, state, r.Created, r.CommentID); err != nil {
		return err
	}
	return tx.Commit()
}
