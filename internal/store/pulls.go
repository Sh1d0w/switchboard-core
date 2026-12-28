package store

import (
	"database/sql"
	"errors"
)

// ---------- pull requests a chat opened, and how they stand ----------

// A helper's work lands through a pull request (GitHub) or merge request (GitLab) it opens
// as a draft. The control plane watches each open one (core/pulls.go): its state, conflicts,
// checks and reviews, and tells the helper when something needs it. One row per chat and
// repository: a chat has one branch per repository, so one request.

const pullsSchema = `
CREATE TABLE IF NOT EXISTS pull_requests(
  thread_id TEXT NOT NULL, repo TEXT NOT NULL, project_id TEXT NOT NULL,
  kind TEXT NOT NULL, number INTEGER NOT NULL, url TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
  branch TEXT NOT NULL, base TEXT NOT NULL,
  state TEXT NOT NULL, draft INTEGER NOT NULL DEFAULT 0,
  checks TEXT NOT NULL DEFAULT 'unknown', conflict INTEGER NOT NULL DEFAULT 0,
  reviews INTEGER NOT NULL DEFAULT 0, changes_requested INTEGER NOT NULL DEFAULT 0,
  head_sha TEXT NOT NULL DEFAULT '', notified TEXT NOT NULL DEFAULT '',
  checked INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL, updated INTEGER NOT NULL,
  PRIMARY KEY(thread_id, repo));
CREATE INDEX IF NOT EXISTS pull_requests_project ON pull_requests(project_id);
`

// PullRequest is one chat's request in one repository, as last seen on its host.
type PullRequest struct {
	ThreadID  string `json:"thread_id"`
	Repo      string `json:"repo"`
	ProjectID string `json:"project_id"`
	Kind      string `json:"kind"` // pull_request (GitHub) | merge_request (GitLab)
	Number    int    `json:"number"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	Branch    string `json:"branch"`
	Base      string `json:"base"`
	State     string `json:"state"` // open | merged | closed
	Draft     bool   `json:"draft"`
	Checks    string `json:"checks"` // passing | failing | pending | none | unknown (no access)
	Conflict  bool   `json:"conflict"`
	// Reviews: review comments and reviews seen so far (a new one is news for the helper);
	// ChangesRequested: a reviewer asked for changes and hasn't approved since.
	Reviews          int    `json:"reviews"`
	ChangesRequested bool   `json:"changes_requested"`
	HeadSHA          string `json:"head_sha"`
	Notified         string `json:"-"` // what the helper was last told (the watcher's, core/pulls.go)
	Checked          int64  `json:"checked"`
	Created          int64  `json:"created"`
	Updated          int64  `json:"updated"`
}

const prCols = `thread_id,repo,project_id,kind,number,url,title,branch,base,state,draft,checks,conflict,reviews,changes_requested,head_sha,notified,checked,created,updated`

func scanPR(sc interface{ Scan(...any) error }) (*PullRequest, error) {
	var pr PullRequest
	var draft, conflict, changes int
	if err := sc.Scan(&pr.ThreadID, &pr.Repo, &pr.ProjectID, &pr.Kind, &pr.Number, &pr.URL, &pr.Title, &pr.Branch, &pr.Base,
		&pr.State, &draft, &pr.Checks, &conflict, &pr.Reviews, &changes, &pr.HeadSHA, &pr.Notified, &pr.Checked, &pr.Created, &pr.Updated); err != nil {
		return nil, err
	}
	pr.Draft, pr.Conflict, pr.ChangesRequested = draft == 1, conflict == 1, changes == 1
	return &pr, nil
}

// PutPullRequest records a request a chat opened (or opened again: a new number replaces the
// old one, which was closed), as open.
func (s *Store) PutPullRequest(pr *PullRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := now()
	if pr.Created == 0 {
		pr.Created = t
	}
	pr.Updated = t
	if pr.State == "" {
		pr.State = "open"
	}
	if pr.Checks == "" {
		pr.Checks = "unknown"
	}
	_, err := s.db.Exec(`INSERT INTO pull_requests(`+prCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(thread_id, repo) DO UPDATE SET project_id=excluded.project_id, kind=excluded.kind, number=excluded.number,
		url=excluded.url, title=excluded.title, branch=excluded.branch, base=excluded.base, state=excluded.state, draft=excluded.draft,
		updated=excluded.updated,
		checks=CASE WHEN pull_requests.number=excluded.number THEN pull_requests.checks ELSE excluded.checks END,
		notified=CASE WHEN pull_requests.number=excluded.number THEN pull_requests.notified ELSE '' END,
		reviews=CASE WHEN pull_requests.number=excluded.number THEN pull_requests.reviews ELSE 0 END,
		head_sha=CASE WHEN pull_requests.number=excluded.number THEN pull_requests.head_sha ELSE '' END,
		conflict=CASE WHEN pull_requests.number=excluded.number THEN pull_requests.conflict ELSE 0 END,
		changes_requested=CASE WHEN pull_requests.number=excluded.number THEN pull_requests.changes_requested ELSE 0 END`,
		pr.ThreadID, pr.Repo, pr.ProjectID, pr.Kind, pr.Number, pr.URL, pr.Title, pr.Branch, pr.Base, pr.State, b2i(pr.Draft),
		pr.Checks, b2i(pr.Conflict), pr.Reviews, b2i(pr.ChangesRequested), pr.HeadSHA, pr.Notified, pr.Checked, pr.Created, pr.Updated)
	return err
}

// UpdatePullRequest saves what the watcher saw (and what it told the helper). Updated moves only
// when the request itself changed: a routine look at it is no activity.
func (s *Store) UpdatePullRequest(pr *PullRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.db.QueryRow(`UPDATE pull_requests SET title=?1, state=?2, draft=?3, checks=?4, conflict=?5, reviews=?6, changes_requested=?7,
		head_sha=?8, notified=?9, checked=?10,
		updated=CASE WHEN (title,state,draft,checks,conflict,reviews,changes_requested,head_sha)=(?1,?2,?3,?4,?5,?6,?7,?8) THEN updated ELSE ?11 END
		WHERE thread_id=?12 AND repo=?13 AND number=?14 RETURNING updated`,
		pr.Title, pr.State, b2i(pr.Draft), pr.Checks, b2i(pr.Conflict), pr.Reviews, b2i(pr.ChangesRequested),
		pr.HeadSHA, pr.Notified, pr.Checked, now(), pr.ThreadID, pr.Repo, pr.Number).Scan(&pr.Updated)
	if errors.Is(err, sql.ErrNoRows) { // (gone meanwhile, or opened again as another number)
		return nil
	}
	return err
}

// PullRequest is a chat's request in a repository.
func (s *Store) PullRequest(threadID, repo string) (*PullRequest, error) {
	pr, err := scanPR(s.db.QueryRow(`SELECT `+prCols+` FROM pull_requests WHERE thread_id=? AND repo=?`, threadID, repo))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return pr, err
}

// PullRequests lists a project's requests ("" for every project's), newest first; with
// threadID, only that chat's.
func (s *Store) PullRequests(projectID, threadID string) ([]PullRequest, error) {
	q, args := `SELECT `+prCols+` FROM pull_requests WHERE 1=1`, []any{}
	if projectID != "" {
		q, args = q+` AND project_id=?`, append(args, projectID)
	}
	if threadID != "" {
		q, args = q+` AND thread_id=?`, append(args, threadID)
	}
	return s.queryPRs(q+` ORDER BY created DESC`, args...)
}

// CurrentPullRequests lists a project's requests worth showing, newest first: every open one,
// and the closedMax closed or merged ones that changed last, if that was at closedSince or
// later. ("updated" of a request that's no longer open is when it was seen closing: the
// watcher reads open ones only.)
func (s *Store) CurrentPullRequests(projectID string, closedSince int64, closedMax int) ([]PullRequest, error) {
	return s.queryPRs(`SELECT `+prCols+` FROM pull_requests WHERE project_id=? AND (state='open' OR rowid IN (
		SELECT rowid FROM pull_requests WHERE project_id=? AND state!='open' AND updated>=? ORDER BY updated DESC LIMIT ?))
		ORDER BY created DESC`, projectID, projectID, closedSince, closedMax)
}

func (s *Store) queryPRs(q string, args ...any) ([]PullRequest, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PullRequest{}
	for rows.Next() {
		pr, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *pr)
	}
	return out, rows.Err()
}

// OpenPullRequests are the requests still open (the watcher's list); with threadID, a chat's.
func (s *Store) OpenPullRequests(threadID string) ([]PullRequest, error) {
	all, err := s.PullRequests("", threadID)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, pr := range all {
		if pr.State == "open" {
			out = append(out, pr)
		}
	}
	return out, nil
}
