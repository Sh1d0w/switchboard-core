package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ---------- workflows: definitions, runs, steps, questions (core/workflow*.go) ----------

const workflowSchema = `
CREATE TABLE IF NOT EXISTS workflows(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, name TEXT NOT NULL, slug TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '', rev INTEGER NOT NULL DEFAULT 1, graph TEXT NOT NULL,
  created_by TEXT NOT NULL DEFAULT 'user', created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS workflows_project ON workflows(project_id, name);
CREATE TABLE IF NOT EXISTS workflow_versions(
  workflow_id TEXT NOT NULL, rev INTEGER NOT NULL, graph TEXT NOT NULL, saved INTEGER NOT NULL,
  PRIMARY KEY(workflow_id, rev));
CREATE TABLE IF NOT EXISTS workflow_runs(
  id TEXT PRIMARY KEY, workflow_id TEXT NOT NULL, rev INTEGER NOT NULL, project_id TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '', host_thread TEXT NOT NULL DEFAULT '', starter TEXT NOT NULL DEFAULT '',
  started_by TEXT NOT NULL DEFAULT 'user', task TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT '{}', error TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL, updated INTEGER NOT NULL, ended INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS workflow_runs_project ON workflow_runs(project_id, created DESC);
CREATE INDEX IF NOT EXISTS workflow_runs_status ON workflow_runs(status);
CREATE TABLE IF NOT EXISTS workflow_steps(
  id TEXT PRIMARY KEY, run_id TEXT NOT NULL, block_id TEXT NOT NULL, generation INTEGER NOT NULL,
  pass INTEGER NOT NULL, thread_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
  stale_by TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT '', headline TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '', outputs TEXT NOT NULL DEFAULT '[]', issues TEXT NOT NULL DEFAULT '[]',
  refusals INTEGER NOT NULL DEFAULT 0, note TEXT NOT NULL DEFAULT '',
  started INTEGER NOT NULL, ended INTEGER NOT NULL DEFAULT 0,
  UNIQUE(run_id, block_id, generation, pass));
CREATE INDEX IF NOT EXISTS workflow_steps_thread ON workflow_steps(thread_id) WHERE thread_id <> '';
CREATE TABLE IF NOT EXISTS workflow_questions(
  id TEXT PRIMARY KEY, run_id TEXT NOT NULL, step_id TEXT NOT NULL DEFAULT '', block_id TEXT NOT NULL,
  kind TEXT NOT NULL, prompt TEXT NOT NULL, options TEXT NOT NULL DEFAULT '[]',
  answer TEXT NOT NULL DEFAULT '', note TEXT NOT NULL DEFAULT '', answered_by TEXT NOT NULL DEFAULT '',
  answered_at INTEGER NOT NULL DEFAULT 0, outdated INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS workflow_questions_run ON workflow_questions(run_id, created);
CREATE TABLE IF NOT EXISTS workflow_events(
  id INTEGER PRIMARY KEY AUTOINCREMENT, run_id TEXT NOT NULL, kind TEXT NOT NULL,
  action_key TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL DEFAULT '{}', created INTEGER NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS workflow_events_key ON workflow_events(run_id, action_key) WHERE action_key <> '';
`

// Workflow is a project's saved graph; Graph is its JSON (core/workflowgraph.go reads it).
type Workflow struct {
	ID          string          `json:"id"`
	ProjectID   string          `json:"project_id"`
	Name        string          `json:"name"`
	Slug        string          `json:"slug"`
	Description string          `json:"description"`
	Rev         int             `json:"rev"`
	Graph       json.RawMessage `json:"graph"`
	CreatedBy   string          `json:"created_by"`
	Created     int64           `json:"created"`
	Updated     int64           `json:"updated"`
}

// WorkflowRun is one run of a workflow at the rev it started on. State is the scheduler's
// (tokens, generations, loop counts), written with every transition.
type WorkflowRun struct {
	ID         string          `json:"id"`
	WorkflowID string          `json:"workflow_id"`
	Rev        int             `json:"rev"`
	ProjectID  string          `json:"project_id"`
	Name       string          `json:"name"`
	HostThread string          `json:"host_thread"`
	Starter    string          `json:"starter"`
	StartedBy  string          `json:"started_by"`
	Task       string          `json:"task"`
	Status     string          `json:"status"` // running | needs_you | done | failed | cancelled
	State      json.RawMessage `json:"-"`
	Error      string          `json:"error"`
	Created    int64           `json:"created"`
	Updated    int64           `json:"updated"`
	Ended      int64           `json:"ended"`
}

// WorkflowStep is one pass of a block in a generation.
type WorkflowStep struct {
	ID         string          `json:"id"`
	RunID      string          `json:"run_id"`
	BlockID    string          `json:"block_id"`
	Generation int             `json:"generation"`
	Pass       int             `json:"pass"`
	ThreadID   string          `json:"thread_id"`
	Status     string          `json:"status"` // waiting | running | done | needs_you | failed | cancelled
	StaleBy    string          `json:"stale_by"`
	Outcome    string          `json:"outcome"`
	Headline   string          `json:"headline"`
	Summary    string          `json:"summary"`
	Outputs    json.RawMessage `json:"outputs"`
	Issues     json.RawMessage `json:"issues"`
	Refusals   int             `json:"refusals"`
	Note       string          `json:"note"`
	Started    int64           `json:"started"`
	Ended      int64           `json:"ended"`
}

// WorkflowQuestion waits on the user: an approval gate, or a block that needs them.
type WorkflowQuestion struct {
	ID         string          `json:"id"`
	RunID      string          `json:"run_id"`
	StepID     string          `json:"step_id"`
	BlockID    string          `json:"block_id"`
	Kind       string          `json:"kind"` // gate | needs_you
	Prompt     string          `json:"prompt"`
	Options    json.RawMessage `json:"options"`
	Answer     string          `json:"answer"`
	Note       string          `json:"note"`
	AnsweredBy string          `json:"answered_by"`
	AnsweredAt int64           `json:"answered_at"`
	Outdated   bool            `json:"outdated"`
	Created    int64           `json:"created"`
}

const wfCols = `id,project_id,name,slug,description,rev,graph,created_by,created,updated`

func scanWorkflow(sc interface{ Scan(...any) error }) (*Workflow, error) {
	var w Workflow
	var g string
	if err := sc.Scan(&w.ID, &w.ProjectID, &w.Name, &w.Slug, &w.Description, &w.Rev, &g, &w.CreatedBy, &w.Created, &w.Updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	w.Graph = json.RawMessage(g)
	return &w, nil
}

// Workflows lists a project's workflows ("" every project's), by name.
func (s *Store) Workflows(projectID string) ([]Workflow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, args := `SELECT `+wfCols+` FROM workflows`, []any{}
	if projectID != "" {
		q, args = q+` WHERE project_id=?`, append(args, projectID)
	}
	rows, err := s.db.Query(q+` ORDER BY name COLLATE NOCASE, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Workflow{}
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

func (s *Store) Workflow(id string) (*Workflow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanWorkflow(s.db.QueryRow(`SELECT `+wfCols+` FROM workflows WHERE id=?`, id))
}

// WorkflowAt is the graph a run pinned: rev's version.
func (s *Store) WorkflowAt(id string, rev int) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var g string
	err := s.db.QueryRow(`SELECT graph FROM workflow_versions WHERE workflow_id=? AND rev=?`, id, rev).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return json.RawMessage(g), err
}

// SaveWorkflow creates w (no ID) or saves a new rev of it; every rev's graph is kept.
// baseRev, when > 0, must be the stored rev (ErrConflict otherwise). A new slug another of the
// project's workflows has is refused (ErrSlugTaken); one kept on an edit isn't, so older duplicates stay
// editable. An empty slug is never checked (core refuses the names that make one).
func (s *Store) SaveWorkflow(w *Workflow, baseRev int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	oldSlug := ""
	if w.ID != "" {
		_ = tx.QueryRow(`SELECT slug FROM workflows WHERE id=?`, w.ID).Scan(&oldSlug)
	}
	if w.Slug != "" && w.Slug != oldSlug {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM workflows WHERE project_id=? AND slug=? AND id<>?`, w.ProjectID, w.Slug, w.ID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrSlugTaken
		}
	}
	if w.ID == "" {
		w.ID, w.Rev, w.Created = NewID("wf"), 1, t
		if w.CreatedBy == "" {
			w.CreatedBy = "user"
		}
	} else {
		var rev int
		var created int64
		var by string
		err := tx.QueryRow(`SELECT rev,created,created_by FROM workflows WHERE id=?`, w.ID).Scan(&rev, &created, &by)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if baseRev > 0 && baseRev != rev {
			return ErrConflict
		}
		w.Rev, w.Created, w.CreatedBy = rev+1, created, by
	}
	w.Updated = t
	if _, err := tx.Exec(`INSERT OR REPLACE INTO workflows(`+wfCols+`) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		w.ID, w.ProjectID, w.Name, w.Slug, w.Description, w.Rev, string(w.Graph), w.CreatedBy, w.Created, w.Updated); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO workflow_versions(workflow_id,rev,graph,saved) VALUES(?,?,?,?)`, w.ID, w.Rev, string(w.Graph), t); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteWorkflow removes a definition and its revs; its runs stay (they pinned their graph).
func (s *Store) DeleteWorkflow(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM workflows WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_, err = s.db.Exec(`DELETE FROM workflow_versions WHERE workflow_id=? AND rev NOT IN (SELECT rev FROM workflow_runs WHERE workflow_id=?)`, id, id)
	return err
}

const wfRunCols = `id,workflow_id,rev,project_id,name,host_thread,starter,started_by,task,status,state,error,created,updated,ended`

func scanWfRun(sc interface{ Scan(...any) error }) (*WorkflowRun, error) {
	var r WorkflowRun
	var st string
	if err := sc.Scan(&r.ID, &r.WorkflowID, &r.Rev, &r.ProjectID, &r.Name, &r.HostThread, &r.Starter, &r.StartedBy, &r.Task, &r.Status, &st, &r.Error,
		&r.Created, &r.Updated, &r.Ended); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.State = json.RawMessage(st)
	return &r, nil
}

func (s *Store) CreateWorkflowRun(r *WorkflowRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := now()
	if r.ID == "" {
		r.ID = NewID("wr")
	}
	r.Created, r.Updated = t, t
	if len(r.State) == 0 {
		r.State = json.RawMessage("{}")
	}
	_, err := s.db.Exec(`INSERT INTO workflow_runs(`+wfRunCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.WorkflowID, r.Rev, r.ProjectID, r.Name, r.HostThread, r.Starter, r.StartedBy, r.Task, r.Status, string(r.State), r.Error, r.Created, r.Updated, r.Ended)
	return err
}

// SaveWorkflowRun writes a run's status, state, host and error.
func (s *Store) SaveWorkflowRun(r *WorkflowRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.Updated = now()
	_, err := s.db.Exec(`UPDATE workflow_runs SET host_thread=?,status=?,state=?,error=?,updated=?,ended=? WHERE id=?`,
		r.HostThread, r.Status, string(r.State), r.Error, r.Updated, r.Ended, r.ID)
	return err
}

func (s *Store) WorkflowRun(id string) (*WorkflowRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanWfRun(s.db.QueryRow(`SELECT `+wfRunCols+` FROM workflow_runs WHERE id=?`, id))
}

// WorkflowRuns lists runs, newest first: of the projects given (none: every project), of
// these statuses (none: any), at most limit.
func (s *Store) WorkflowRuns(projects, statuses []string, limit int) ([]WorkflowRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	where, args := []string{"1=1"}, []any{}
	if projects != nil {
		if len(projects) == 0 {
			return []WorkflowRun{}, nil
		}
		where = append(where, "project_id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(projects)), ",")+")")
		for _, p := range projects {
			args = append(args, p)
		}
	}
	if len(statuses) > 0 {
		where = append(where, "status IN ("+strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")+")")
		for _, st := range statuses {
			args = append(args, st)
		}
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT `+wfRunCols+` FROM workflow_runs WHERE `+strings.Join(where, " AND ")+` ORDER BY created DESC, id DESC LIMIT ?`,
		append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkflowRun{}
	for rows.Next() {
		r, err := scanWfRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// WorkflowRunByHost: the run a host chat holds.
func (s *Store) WorkflowRunByHost(threadID string) (*WorkflowRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanWfRun(s.db.QueryRow(`SELECT `+wfRunCols+` FROM workflow_runs WHERE host_thread=?`, threadID))
}

const stepCols = `id,run_id,block_id,generation,pass,thread_id,status,stale_by,outcome,headline,summary,outputs,issues,refusals,note,started,ended`

func scanStep(sc interface{ Scan(...any) error }) (*WorkflowStep, error) {
	var x WorkflowStep
	var outs, iss string
	if err := sc.Scan(&x.ID, &x.RunID, &x.BlockID, &x.Generation, &x.Pass, &x.ThreadID, &x.Status, &x.StaleBy, &x.Outcome, &x.Headline, &x.Summary,
		&outs, &iss, &x.Refusals, &x.Note, &x.Started, &x.Ended); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	x.Outputs, x.Issues = json.RawMessage(outs), json.RawMessage(iss)
	return &x, nil
}

func rawOr(r json.RawMessage, def string) string {
	if len(r) == 0 {
		return def
	}
	return string(r)
}

// PutWorkflowStep inserts or replaces a step row.
func (s *Store) PutWorkflowStep(x *WorkflowStep) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x.ID == "" {
		x.ID = NewID("ws")
	}
	if x.Started == 0 {
		x.Started = now()
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO workflow_steps(`+stepCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		x.ID, x.RunID, x.BlockID, x.Generation, x.Pass, x.ThreadID, x.Status, x.StaleBy, x.Outcome, x.Headline, x.Summary,
		rawOr(x.Outputs, "[]"), rawOr(x.Issues, "[]"), x.Refusals, x.Note, x.Started, x.Ended)
	return err
}

func (s *Store) WorkflowStep(id string) (*WorkflowStep, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanStep(s.db.QueryRow(`SELECT `+stepCols+` FROM workflow_steps WHERE id=?`, id))
}

// WorkflowStepByThread: the step a block chat works for.
func (s *Store) WorkflowStepByThread(threadID string) (*WorkflowStep, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanStep(s.db.QueryRow(`SELECT `+stepCols+` FROM workflow_steps WHERE thread_id=?`, threadID))
}

// WorkflowSteps: a run's steps in the order they started.
func (s *Store) WorkflowSteps(runID string) ([]WorkflowStep, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+stepCols+` FROM workflow_steps WHERE run_id=? ORDER BY started, rowid`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkflowStep{}
	for rows.Next() {
		x, err := scanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *x)
	}
	return out, rows.Err()
}

const qCols = `id,run_id,step_id,block_id,kind,prompt,options,answer,note,answered_by,answered_at,outdated,created`

func scanQuestion(sc interface{ Scan(...any) error }) (*WorkflowQuestion, error) {
	var q WorkflowQuestion
	var opts string
	var od int
	if err := sc.Scan(&q.ID, &q.RunID, &q.StepID, &q.BlockID, &q.Kind, &q.Prompt, &opts, &q.Answer, &q.Note, &q.AnsweredBy, &q.AnsweredAt, &od, &q.Created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	q.Options, q.Outdated = json.RawMessage(opts), od == 1
	return &q, nil
}

func (s *Store) PutWorkflowQuestion(q *WorkflowQuestion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q.ID == "" {
		q.ID = NewID("wq")
	}
	if q.Created == 0 {
		q.Created = now()
	}
	od := 0
	if q.Outdated {
		od = 1
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO workflow_questions(`+qCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		q.ID, q.RunID, q.StepID, q.BlockID, q.Kind, q.Prompt, rawOr(q.Options, "[]"), q.Answer, q.Note, q.AnsweredBy, q.AnsweredAt, od, q.Created)
	return err
}

func (s *Store) WorkflowQuestion(id string) (*WorkflowQuestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanQuestion(s.db.QueryRow(`SELECT `+qCols+` FROM workflow_questions WHERE id=?`, id))
}

// WorkflowQuestions: a run's questions ("" every run's), oldest first; open only when asked.
func (s *Store) WorkflowQuestions(runID string, open bool) ([]WorkflowQuestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	where, args := []string{"1=1"}, []any{}
	if runID != "" {
		where, args = append(where, "run_id=?"), append(args, runID)
	}
	if open {
		where = append(where, "answered_at=0 AND outdated=0")
	}
	rows, err := s.db.Query(`SELECT `+qCols+` FROM workflow_questions WHERE `+strings.Join(where, " AND ")+` ORDER BY created, rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkflowQuestion{}
	for rows.Next() {
		q, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *q)
	}
	return out, rows.Err()
}

// AnswerWorkflowQuestion records the answer once: false when it was answered or outdated already.
func (s *Store) AnswerWorkflowQuestion(id, answer, note, by string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE workflow_questions SET answer=?,note=?,answered_by=?,answered_at=? WHERE id=? AND answered_at=0 AND outdated=0`,
		answer, note, by, now(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// WorkflowEvent appends to a run's outbox; a key already recorded is refused with done true
// (an End action replayed after a restart).
func (s *Store) WorkflowEvent(runID, kind, key string, payload any) (done bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(payload)
	_, err = s.db.Exec(`INSERT INTO workflow_events(run_id,kind,action_key,payload,created) VALUES(?,?,?,?,?)`, runID, kind, key, string(b), now())
	if err != nil && key != "" && strings.Contains(err.Error(), "UNIQUE") {
		return true, nil
	}
	return false, err
}

// WorkflowActionDone: the run recorded the action key.
func (s *Store) WorkflowActionDone(runID, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM workflow_events WHERE run_id=? AND action_key=?`, runID, key).Scan(&n)
	return n > 0
}

// SettleRunQuestion closes the inbox cards of a run's question (ask.workflow_question), with
// the answer's label, or none when it went out of date; it returns the cards it closed.
func (s *Store) SettleRunQuestion(qid, answer string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id FROM inbox WHERE kind='question' AND answered=0 AND CASE WHEN json_valid(ask) THEN json_extract(ask,'$.workflow_question') END=?`, qid)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := s.db.Exec(`UPDATE inbox SET answer=?, answered=? WHERE id=? AND answered=0`, answer, now(), id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}
