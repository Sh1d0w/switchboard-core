package store

import (
	"database/sql"
	"errors"
	"strings"
)

// ---------- spawns refused at the agent limit, tracked until started or dropped ----------

// A coordinator's spawn_agent refused because the project already has its limit of agents at
// work is recorded here, not queued: nothing starts it by itself. The coordinator sees each
// one at the start of every turn (core/state.go) until it starts an agent for it or drops it
// with a reason. (A model that said "pending a slot" used to forget it for good.)

const pendingSchema = `
CREATE TABLE IF NOT EXISTS pending_spawns(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, thread_id TEXT NOT NULL,
  role TEXT NOT NULL, model TEXT NOT NULL DEFAULT '', effort TEXT NOT NULL DEFAULT '',
  task TEXT NOT NULL, refusals INTEGER NOT NULL DEFAULT 1,
  created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS pending_spawns_thread ON pending_spawns(thread_id, created);
CREATE INDEX IF NOT EXISTS pending_spawns_project ON pending_spawns(project_id);
`

// PendingSpawn is one spawn refused at the agent limit: what was asked, by which chat, when.
type PendingSpawn struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	ThreadID  string `json:"thread_id"` // the chat that asked (the project's coordinator)
	Role      string `json:"role"`
	Model     string `json:"model,omitempty"`  // as given to spawn_agent ("" the default)
	Effort    string `json:"effort,omitempty"` // as given
	Task      string `json:"task"`
	Refusals  int    `json:"refusals"` // times it was asked for and refused (a retry adds one)
	Created   int64  `json:"created"`
	Updated   int64  `json:"updated"`
}

const pendingCols = `id,project_id,thread_id,role,model,effort,task,refusals,created,updated`

func scanPending(sc interface{ Scan(...any) error }) (*PendingSpawn, error) {
	var p PendingSpawn
	err := sc.Scan(&p.ID, &p.ProjectID, &p.ThreadID, &p.Role, &p.Model, &p.Effort, &p.Task, &p.Refusals, &p.Created, &p.Updated)
	return &p, err
}

// SameTask: two tasks are the same request when they match after case and whitespace are
// folded (a retry of a refused spawn is usually the identical text). Deliberately simple and
// deterministic: no fuzzy matching that could clear the wrong request.
func SameTask(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	return norm(a) == norm(b)
}

// AddPendingSpawn records a refused spawn. A retry of one already pending for the chat (the
// same role and task) counts as a refusal of that one instead of a second row; created is
// whether a new row was made. At most max rows per chat (refused past that: ErrConflict).
func (s *Store) AddPendingSpawn(p *PendingSpawn, max int) (created bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+pendingCols+` FROM pending_spawns WHERE thread_id=? ORDER BY created, rowid`, p.ThreadID)
	if err != nil {
		return false, err
	}
	var have []PendingSpawn
	for rows.Next() {
		x, err := scanPending(rows)
		if err != nil {
			rows.Close()
			return false, err
		}
		have = append(have, *x)
	}
	rows.Close()
	t := now()
	for _, x := range have {
		if strings.EqualFold(x.Role, p.Role) && SameTask(x.Task, p.Task) {
			if _, err := tx.Exec(`UPDATE pending_spawns SET refusals=refusals+1, model=?, effort=?, updated=? WHERE id=?`, p.Model, p.Effort, t, x.ID); err != nil {
				return false, err
			}
			x.Refusals++
			x.Model, x.Effort, x.Updated = p.Model, p.Effort, t
			*p = x
			return false, tx.Commit()
		}
	}
	if len(have) >= max {
		return false, ErrConflict
	}
	p.ID, p.Refusals, p.Created, p.Updated = NewID("ps_"), 1, t, t
	if _, err := tx.Exec(`INSERT INTO pending_spawns(`+pendingCols+`) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.ProjectID, p.ThreadID, p.Role, p.Model, p.Effort, p.Task, p.Refusals, p.Created, p.Updated); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// PendingSpawns lists a chat's pending spawns, oldest first.
func (s *Store) PendingSpawns(threadID string) ([]PendingSpawn, error) {
	return s.pendingWhere(`thread_id=?`, threadID)
}

// ProjectPendingSpawns lists a project's pending spawns, oldest first.
func (s *Store) ProjectPendingSpawns(projectID string) ([]PendingSpawn, error) {
	return s.pendingWhere(`project_id=?`, projectID)
}

func (s *Store) pendingWhere(cond string, arg any) ([]PendingSpawn, error) {
	rows, err := s.db.Query(`SELECT `+pendingCols+` FROM pending_spawns WHERE `+cond+` ORDER BY created, rowid`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingSpawn{}
	for rows.Next() {
		p, err := scanPending(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// AllPendingSpawns lists every project's pending spawns, oldest first (the apps' sidebars).
func (s *Store) AllPendingSpawns() ([]PendingSpawn, error) {
	return s.pendingWhere(`1=?`, 1)
}

// PendingSpawn is one pending spawn.
func (s *Store) PendingSpawn(id string) (*PendingSpawn, error) {
	p, err := scanPending(s.db.QueryRow(`SELECT `+pendingCols+` FROM pending_spawns WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

// DeletePendingSpawn removes one (started or dropped); ErrNotFound when it was gone already.
func (s *Store) DeletePendingSpawn(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM pending_spawns WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
