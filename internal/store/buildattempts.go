package store

import (
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"
)

// Build attempts: the image build a chat's start needed, and the end of its log. A build's
// lines are streamed while it runs (ephemeral build_log events) and the project keeps the end
// of its saved script's build (projects.build_log); an attempt keeps what a chat's start built
// even when the project doesn't — a start's build that failed, a build on a pool machine whose
// lines the control plane only streamed — so the chat, and Operator's chat_build_log, can see
// why a start's build failed after the fact.

const buildAttemptsTable = `CREATE TABLE build_attempts(
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  thread_id TEXT NOT NULL DEFAULT '',
  machine TEXT NOT NULL DEFAULT '',
  machine_name TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'running',
  started INTEGER NOT NULL,
  ended INTEGER NOT NULL DEFAULT 0,
  seconds INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '',
  output TEXT NOT NULL DEFAULT '',
  output_total INTEGER NOT NULL DEFAULT 0)`

const buildAttemptsSchema = `
CREATE INDEX IF NOT EXISTS build_attempts_thread ON build_attempts(thread_id, started);
CREATE INDEX IF NOT EXISTS build_attempts_project ON build_attempts(project_id, started);
`

// BuildAttempt is one chat start's image build: where it ran, how it ended, and the end of its
// log (Output, masked before it gets here; the steps a build's lines carry are read from it).
type BuildAttempt struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	ThreadID    string `json:"thread_id"`
	Machine     string `json:"machine"`
	MachineName string `json:"machine_name"`
	Status      string `json:"status"` // running | built | failed | interrupted
	Started     int64  `json:"started"`
	Ended       int64  `json:"ended"`
	Seconds     int    `json:"seconds"`
	Error       string `json:"error"`
	Output      string `json:"-"`
	// OutputTotal: the log's bytes the build wrote (Output is the end of it when capped).
	OutputTotal int `json:"output_total"`
}

// MaxBuildAttemptLog is how much of a build's log an attempt keeps: the end of it.
const MaxBuildAttemptLog = 256 << 10

// buildAttemptsKeep: how many of a chat's attempts are kept, the newest.
const buildAttemptsKeep = 10

// PutBuildAttempt writes an attempt (ID empty: a new one, whose id comes back). An update is
// whole: the caller read the attempt and changes it. A chat keeps its newest attempts only.
func (s *Store) PutBuildAttempt(a *BuildAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == "" {
		a.ID = NewID("ba_")
		if err := s.insertBuildAttempt(a); err != nil {
			return err
		}
		return nil
	}
	_, err := s.db.Exec(`UPDATE build_attempts SET project_id=?,thread_id=?,machine=?,machine_name=?,status=?,started=?,ended=?,seconds=?,error=?,output=?,output_total=? WHERE id=?`,
		a.ProjectID, a.ThreadID, a.Machine, a.MachineName, a.Status, a.Started, a.Ended, a.Seconds, a.Error, a.Output, a.OutputTotal, a.ID)
	return err
}

// InsertBuildAttempt writes a new attempt with the id the caller already made (a caller that
// must not make two for one build reserves its id elsewhere first). An id already in the table
// is ignored. A chat keeps its newest attempts only.
func (s *Store) InsertBuildAttempt(a *BuildAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.insertBuildAttempt(a)
}

// insertBuildAttempt writes a's row and prunes the chat's attempts to its newest.
func (s *Store) insertBuildAttempt(a *BuildAttempt) error {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO build_attempts(id,project_id,thread_id,machine,machine_name,status,started,ended,seconds,error,output,output_total)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.ProjectID, a.ThreadID, a.Machine, a.MachineName, a.Status, a.Started, a.Ended, a.Seconds, a.Error, a.Output, a.OutputTotal); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM build_attempts WHERE thread_id=? AND id NOT IN
		(SELECT id FROM build_attempts WHERE thread_id=? ORDER BY started DESC, rowid DESC LIMIT ?)`,
		a.ThreadID, a.ThreadID, buildAttemptsKeep); err != nil {
		return err
	}
	return nil
}

const buildAttemptCols = `id,project_id,thread_id,machine,machine_name,status,started,ended,seconds,error,output,output_total`

func scanBuildAttempt(row interface{ Scan(...any) error }) (*BuildAttempt, error) {
	var a BuildAttempt
	err := row.Scan(&a.ID, &a.ProjectID, &a.ThreadID, &a.Machine, &a.MachineName, &a.Status,
		&a.Started, &a.Ended, &a.Seconds, &a.Error, &a.Output, &a.OutputTotal)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// LastBuildAttempt is a chat's newest attempt (ErrNotFound when it never built one).
func (s *Store) LastBuildAttempt(threadID string) (*BuildAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := scanBuildAttempt(s.db.QueryRow(`SELECT `+buildAttemptCols+` FROM build_attempts WHERE thread_id=? ORDER BY started DESC, rowid DESC LIMIT 1`, threadID))
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return a, err
}

// BuildAttempt is one attempt by its id (ErrNotFound when there is none).
func (s *Store) BuildAttempt(id string) (*BuildAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := scanBuildAttempt(s.db.QueryRow(`SELECT `+buildAttemptCols+` FROM build_attempts WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return a, err
}

// LastProjectBuildAttempt is the project's newest attempt of any chat (ErrNotFound when none
// was recorded): a chat's start's build, or a bootstrap proposal's.
func (s *Store) LastProjectBuildAttempt(projectID string) (*BuildAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := scanBuildAttempt(s.db.QueryRow(`SELECT `+buildAttemptCols+` FROM build_attempts WHERE project_id=? ORDER BY started DESC, rowid DESC LIMIT 1`, projectID))
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return a, err
}

// RunningBuildAttempt is a chat's attempt whose build is still under way (ErrNotFound when
// none is: the start built nothing, or its build already ended).
func (s *Store) RunningBuildAttempt(threadID string) (*BuildAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := scanBuildAttempt(s.db.QueryRow(`SELECT `+buildAttemptCols+` FROM build_attempts WHERE thread_id=? AND status='running' ORDER BY started DESC, rowid DESC LIMIT 1`, threadID))
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return a, err
}

// AppendBuildOutput adds a build's masked log lines to its attempt, keeping the end of the log
// (MaxBuildAttemptLog) and counting every byte the build wrote. An attempt already settled
// (a newer build of the chat's project cut it) keeps the log it ended with: its lines are
// dropped, not appended.
func (s *Store) AppendBuildOutput(id, masked string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur string
	var total int
	if err := s.db.QueryRow(`SELECT output, output_total FROM build_attempts WHERE id=? AND status='running'`, id).Scan(&cur, &total); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // (settled already: its log is final)
		}
		return err
	}
	cur += masked
	if len(cur) > MaxBuildAttemptLog {
		cur = keepTail(cur, MaxBuildAttemptLog)
	}
	_, err := s.db.Exec(`UPDATE build_attempts SET output=?, output_total=? WHERE id=?`, cur, total+len(masked), id)
	return err
}

// keepTail is the end of s, at most n bytes, without a half character at its start.
func keepTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

// SettleBuildAttempts ends every attempt still running — the server stopped under it (a start
// at startup is settled before its chats are touched) or was restored — as interrupted, with
// msg as why. It returns how many it ended.
func (s *Store) SettleBuildAttempts(msg string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	res, err := s.db.Exec(`UPDATE build_attempts SET status='interrupted', ended=?, seconds=MAX(0, (? - started) / 1000), error=? WHERE status='running'`, now, now, msg)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SettleThreadBuildAttempts ends a chat's running attempts (a new start of it began: whatever
// its earlier start's build was doing, this start's log begins now).
func (s *Store) SettleThreadBuildAttempts(threadID, msg string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	res, err := s.db.Exec(`UPDATE build_attempts SET status='interrupted', ended=?, seconds=MAX(0, (? - started) / 1000), error=? WHERE thread_id=? AND status='running'`, now, now, msg, threadID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SettleBuildAttempt ends one attempt whose build is over: how it ended (built | failed |
// interrupted), why (errMsg, "" for none). The log it kept stays (it was appended as the build
// ran); a no-longer-running attempt (a newer start already settled it) is left alone.
func (s *Store) SettleBuildAttempt(id, status, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	_, err := s.db.Exec(`UPDATE build_attempts SET status=?, ended=?, seconds=MAX(0, (? - started) / 1000), error=? WHERE id=? AND status='running'`,
		status, now, now, errMsg, id)
	return err
}
