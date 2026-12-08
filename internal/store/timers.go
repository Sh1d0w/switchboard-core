package store

import (
	"database/sql"
	"errors"
)

// ---------- timers: a chat asks to be woken later ----------

// An agent waiting on something Switchboard can't see (an external deploy, a job on another
// system) sets a timer instead of staying awake or being forgotten: when it's due, a message
// with the agent's note starts the chat's next turn (core/timers.go). One-off or repeating,
// with a cap on fires and a lifetime; a chat's timers go with it (DeleteThreads), and when it
// is stopped, finished or archived (core).

const timerSchema = `
CREATE TABLE IF NOT EXISTS timers(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, thread_id TEXT NOT NULL,
  note TEXT NOT NULL, due INTEGER NOT NULL, every_s INTEGER NOT NULL DEFAULT 0,
  fires INTEGER NOT NULL DEFAULT 0, max_fires INTEGER NOT NULL DEFAULT 1,
  expires INTEGER NOT NULL, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS timers_thread ON timers(thread_id, due);
CREATE INDEX IF NOT EXISTS timers_project ON timers(project_id);
`

// Timer is one chat's request to be woken: what for, when next, and how often.
type Timer struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	ThreadID  string `json:"thread_id"`
	Note      string `json:"note"`    // what the agent wants to check (its own words)
	Due       int64  `json:"due"`     // next fire, ms
	EverySec  int    `json:"every_s"` // 0: fires once
	Fires     int    `json:"fires"`   // times it has fired
	MaxFires  int    `json:"max_fires"`
	Expires   int64  `json:"expires"` // no fire after this, ms
	Created   int64  `json:"created"`
}

const timerCols = `id,project_id,thread_id,note,due,every_s,fires,max_fires,expires,created`

func scanTimer(sc interface{ Scan(...any) error }) (*Timer, error) {
	var t Timer
	err := sc.Scan(&t.ID, &t.ProjectID, &t.ThreadID, &t.Note, &t.Due, &t.EverySec, &t.Fires, &t.MaxFires, &t.Expires, &t.Created)
	return &t, err
}

// AddTimer records a timer (its id and created are set here); a chat with max timers already
// is refused (ErrConflict), and one stopped, finished or archived (ErrNotFound: a set_timer
// that lands after the user's Stop doesn't outlive it).
func (s *Store) AddTimer(t *Timer, max int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var live int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM threads WHERE id=? AND archived=0 AND done_by='' AND status NOT IN ('stopped','done')`, t.ThreadID).Scan(&live); err != nil {
		return err
	}
	if live == 0 {
		return ErrNotFound
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM timers WHERE thread_id=?`, t.ThreadID).Scan(&n); err != nil {
		return err
	}
	if n >= max {
		return ErrConflict
	}
	t.ID, t.Created = NewID("tm_"), now()
	if _, err := tx.Exec(`INSERT INTO timers(`+timerCols+`) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.ProjectID, t.ThreadID, t.Note, t.Due, t.EverySec, t.Fires, t.MaxFires, t.Expires, t.Created); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) timersWhere(cond string, args ...any) ([]Timer, error) {
	rows, err := s.db.Query(`SELECT `+timerCols+` FROM timers WHERE `+cond+` ORDER BY due, rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Timer{}
	for rows.Next() {
		t, err := scanTimer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// Timers lists a chat's timers, the next due first.
func (s *Store) Timers(threadID string) ([]Timer, error) {
	return s.timersWhere(`thread_id=?`, threadID)
}

// ProjectTimers lists a project's timers, the next due first.
func (s *Store) ProjectTimers(projectID string) ([]Timer, error) {
	return s.timersWhere(`project_id=?`, projectID)
}

// AllTimers lists every timer, the next due first (the firing loop: a few per chat at most).
func (s *Store) AllTimers() ([]Timer, error) { return s.timersWhere(`1=1`) }

// Timer is one timer.
func (s *Store) Timer(id string) (*Timer, error) {
	t, err := scanTimer(s.db.QueryRow(`SELECT `+timerCols+` FROM timers WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// RescheduleTimer sets a timer's next fire and how many times it has fired.
func (s *Store) RescheduleTimer(id string, due int64, fires int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE timers SET due=?, fires=? WHERE id=?`, due, fires, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteTimer removes one timer; ErrNotFound when it was gone already.
func (s *Store) DeleteTimer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM timers WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
