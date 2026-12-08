package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ---------- automations (the schedules table) ----------

// An Automation starts an agent with the user's instructions on a timetable: a cron
// expression in its time zone, or once at a moment (OnceAt). It runs as a helper under the
// project's main chat, or as a chat of its own (Mode). It lives in the schedules table, whose
// rows from before keep working as they did (helper, server time, every repository).
type Automation struct {
	ID        string   `json:"id"`
	ProjectID string   `json:"project_id"`
	Name      string   `json:"name"`
	Task      string   `json:"task"`
	Cron      string   `json:"cron"`    // "" for a one-off
	OnceAt    int64    `json:"once_at"` // ms; 0 unless a one-off
	TZ        string   `json:"tz"`      // IANA zone; "" the server's local time (rows from before)
	Repos     []string `json:"repos"`   // empty: all of the project's, including ones added later
	Model     string   `json:"model"`   // "" the project's default
	Mode      string   `json:"mode"`    // helper | chat
	Notify    string   `json:"notify"`  // never | attention | always
	After     string   `json:"after"`   // archive | keep
	AllowPush bool     `json:"allow_push"`
	AllowPR   bool     `json:"allow_pr"`
	// AllowMcpAsk: its runs may use connected tools set to Ask without asking (only the
	// user sets it; an agent's proposal never does)
	AllowMcpAsk bool   `json:"allow_mcp_ask"`
	Enabled     bool   `json:"enabled"`
	CreatedBy   string `json:"created_by"`  // "user", or the chat of the agent whose proposal the user approved
	Approved    int64  `json:"approved_at"` // when the user approved an agent's proposal (0: the user's own)
	Rev         int    `json:"rev"`         // bumped by every change: what it does, when, and switching it on or off
	Created     int64  `json:"created"`
	Updated     int64  `json:"updated"`
	Legacy      bool   `json:"legacy"` // made as a schedule, before automations

	LastRun    int64  `json:"-"` // the last time it came due (runs count from max(LastRun, Since))
	LastThread string `json:"-"`
	LastError  string `json:"-"`
	Since      int64  `json:"-"` // when its timetable last changed or it was switched on

	// filled by the engine
	Describe      string         `json:"describe"`
	Next          []int64        `json:"next"`
	RunningThread string         `json:"running_thread"`
	Last          *AutomationRun `json:"last"`
	Failing       bool           `json:"failing"`
}

const automationCols = `id,project_id,name,cron,task,enabled,last_run,last_thread,last_error,created,since,
	tz,repos,model,mode,notify,after,created_by,rev,once_at,allow_push,allow_pr,approved_at,updated,legacy,allow_mcp_ask`

func scanAutomation(sc interface{ Scan(...any) error }) (*Automation, error) {
	var x Automation
	var en, push, pr, legacy, mcpAsk int
	var repos string
	err := sc.Scan(&x.ID, &x.ProjectID, &x.Name, &x.Cron, &x.Task, &en, &x.LastRun, &x.LastThread, &x.LastError, &x.Created, &x.Since,
		&x.TZ, &repos, &x.Model, &x.Mode, &x.Notify, &x.After, &x.CreatedBy, &x.Rev, &x.OnceAt, &push, &pr, &x.Approved, &x.Updated, &legacy, &mcpAsk)
	x.Enabled, x.AllowPush, x.AllowPR, x.Legacy, x.AllowMcpAsk = en == 1, push == 1, pr == 1, legacy == 1, mcpAsk == 1
	_ = json.Unmarshal([]byte(repos), &x.Repos)
	if x.Repos == nil {
		x.Repos = []string{}
	}
	if x.Updated == 0 {
		x.Updated = x.Created
	}
	return &x, err
}

func reposJSON(r []string) string {
	if len(r) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(r)
	return string(b)
}

// CreateAutomation stores a new automation (its ID is made here unless given: a restore).
func (s *Store) CreateAutomation(x *Automation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x.ID == "" {
		x.ID = NewID("sc_")
	}
	x.Created, x.Updated = now(), now()
	x.Since = x.Created
	if x.Repos == nil {
		x.Repos = []string{}
	}
	_, err := s.db.Exec(`INSERT INTO schedules(`+automationCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		x.ID, x.ProjectID, x.Name, x.Cron, x.Task, b2i(x.Enabled), 0, "", "", x.Created, x.Since,
		x.TZ, reposJSON(x.Repos), x.Model, x.Mode, x.Notify, x.After, x.CreatedBy, x.Rev, x.OnceAt, b2i(x.AllowPush), b2i(x.AllowPR), x.Approved, x.Updated, b2i(x.Legacy), b2i(x.AllowMcpAsk))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrConflict
	}
	return err
}

// UpdateAutomation writes an automation's definition and switch. ifRev >= 0: only while its
// rev is still that (ErrConflict otherwise). A new timetable, or switching it on, counts
// from now: no catch-up run for times that passed under the old one or while it was off.
// The rev goes up when what it does or when changes.
func (s *Store) UpdateAutomation(x *Automation, ifRev int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cur, err := scanAutomation(tx.QueryRow(`SELECT `+automationCols+` FROM schedules WHERE id=?`, x.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if ifRev >= 0 && cur.Rev != ifRev {
		x.Rev = cur.Rev
		return ErrConflict
	}
	rev := cur.Rev
	if definitionChanged(cur, x) {
		rev++
	}
	since := cur.Since
	if cur.Cron != x.Cron || cur.OnceAt != x.OnceAt || cur.TZ != x.TZ || (!cur.Enabled && x.Enabled) {
		since = now()
	}
	x.Rev, x.Since, x.Updated = rev, since, now()
	x.Created, x.CreatedBy, x.Approved, x.Legacy = cur.Created, cur.CreatedBy, cur.Approved, cur.Legacy
	x.LastRun, x.LastThread, x.LastError = cur.LastRun, cur.LastThread, cur.LastError
	if x.ProjectID == "" {
		x.ProjectID = cur.ProjectID
	}
	if _, err := tx.Exec(`UPDATE schedules SET name=?, cron=?, task=?, enabled=?, since=?, tz=?, repos=?, model=?, mode=?, notify=?, after=?,
		rev=?, once_at=?, allow_push=?, allow_pr=?, allow_mcp_ask=?, updated=? WHERE id=?`,
		x.Name, x.Cron, x.Task, b2i(x.Enabled), x.Since, x.TZ, reposJSON(x.Repos), x.Model, x.Mode, x.Notify, x.After,
		x.Rev, x.OnceAt, b2i(x.AllowPush), b2i(x.AllowPR), b2i(x.AllowMcpAsk), x.Updated, x.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// definitionChanged: what the automation does or when, or its switch, differs.
func definitionChanged(a, b *Automation) bool {
	return a.Enabled != b.Enabled || a.Name != b.Name || a.Task != b.Task || a.Cron != b.Cron || a.OnceAt != b.OnceAt || a.TZ != b.TZ ||
		reposJSON(a.Repos) != reposJSON(b.Repos) || a.Model != b.Model || a.Mode != b.Mode || a.Notify != b.Notify ||
		a.After != b.After || a.AllowPush != b.AllowPush || a.AllowPR != b.AllowPR || a.AllowMcpAsk != b.AllowMcpAsk
}

func (s *Store) Automation(id string) (*Automation, error) {
	x, err := scanAutomation(s.db.QueryRow(`SELECT `+automationCols+` FROM schedules WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return x, err
}

// Automations lists a project's automations, or every project's for "".
func (s *Store) Automations(projectID string) ([]Automation, error) {
	q, args := `SELECT `+automationCols+` FROM schedules ORDER BY created`, []any{}
	if projectID != "" {
		q, args = `SELECT `+automationCols+` FROM schedules WHERE project_id=? ORDER BY created`, []any{projectID}
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Automation{}
	for rows.Next() {
		x, err := scanAutomation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *x)
	}
	return out, rows.Err()
}

// AutomationDue records that it came due at `at` (whether a run started, was skipped or
// couldn't start yet): the next one counts from there. A one-off is switched off.
func (s *Store) AutomationDue(id string, at int64, threadID, errText string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE schedules SET last_run=?, last_thread=CASE WHEN ?='' THEN last_thread ELSE ? END, last_error=?,
		enabled=CASE WHEN once_at>0 THEN 0 ELSE enabled END WHERE id=?`, at, threadID, threadID, errText, id)
	return err
}

// SetAutomationError records why a run couldn't start (it's tried again).
func (s *Store) SetAutomationError(id, errText string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE schedules SET last_error=? WHERE id=?`, errText, id)
	return err
}

// SetAutomationEnabled switches an automation on or off (a new rev when it changes;
// switching it on counts from now). Nothing else is checked: a broken automation can always
// be paused.
func (s *Store) SetAutomationEnabled(id string, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE schedules SET since=CASE WHEN enabled=0 AND ?=1 THEN ? ELSE since END,
		rev=CASE WHEN enabled!=? THEN rev+1 ELSE rev END, enabled=?, updated=? WHERE id=?`,
		b2i(on), now(), b2i(on), b2i(on), now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAutomation removes an automation and its run history.
func (s *Store) DeleteAutomation(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM schedules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM automation_runs WHERE automation_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- automation runs ----------

// AutomationRun is one time an automation came due or was run by hand.
type AutomationRun struct {
	ID           int64  `json:"id"`
	AutomationID string `json:"automation_id"`
	ProjectID    string `json:"project_id"`
	ThreadID     string `json:"thread_id"`
	Trigger      string `json:"trigger"` // schedule | manual
	Started      int64  `json:"started"`
	Ended        int64  `json:"ended"`
	// starting | running | done | needs_you | error | stopped | skipped | start_failed
	Status     string `json:"status"`
	Error      string `json:"error"`
	Attempts   int    `json:"attempts"` // tries to start it
	Answered   bool   `json:"answered"` // it needed the user, who answered, and then it finished
	Repeats    int    `json:"repeats"`  // skipped: how many times in a row (one row for them all)
	ThreadGone bool   `json:"thread_gone"`
}

// RunsKept is how many runs each automation's history keeps.
const RunsKept = 50

const runCols = `r.id,r.automation_id,r.project_id,r.thread_id,r.trigger,r.started,r.ended,r.status,r.error,r.attempts,r.answered,r.repeats,
	(r.thread_id != '' AND NOT EXISTS(SELECT 1 FROM threads t WHERE t.id=r.thread_id))`

func scanRun(sc interface{ Scan(...any) error }) (*AutomationRun, error) {
	var r AutomationRun
	var answered, gone int
	err := sc.Scan(&r.ID, &r.AutomationID, &r.ProjectID, &r.ThreadID, &r.Trigger, &r.Started, &r.Ended, &r.Status, &r.Error, &r.Attempts, &answered, &r.Repeats, &gone)
	r.Answered, r.ThreadGone = answered == 1, gone == 1
	return &r, err
}

// AddRun records a run and keeps the newest RunsKept of its automation's.
func (s *Store) AddRun(r *AutomationRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Started == 0 {
		r.Started = now()
	}
	if r.Repeats < 1 {
		r.Repeats = 1
	}
	res, err := s.db.Exec(`INSERT INTO automation_runs(automation_id,project_id,thread_id,trigger,started,ended,status,error,attempts,answered,repeats) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		r.AutomationID, r.ProjectID, r.ThreadID, r.Trigger, r.Started, r.Ended, r.Status, r.Error, r.Attempts, b2i(r.Answered), r.Repeats)
	if err != nil {
		return err
	}
	r.ID, _ = res.LastInsertId()
	_, err = s.db.Exec(`DELETE FROM automation_runs WHERE automation_id=? AND id NOT IN
		(SELECT id FROM automation_runs WHERE automation_id=? ORDER BY id DESC LIMIT ?)`, r.AutomationID, r.AutomationID, RunsKept)
	return err
}

// UpdateRun writes a run's thread, status, end, error, attempts and answered.
func (s *Store) UpdateRun(r *AutomationRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE automation_runs SET thread_id=?, status=?, ended=?, error=?, attempts=?, answered=?, repeats=? WHERE id=?`,
		r.ThreadID, r.Status, r.Ended, r.Error, r.Attempts, b2i(r.Answered), max(r.Repeats, 1), r.ID)
	return err
}

func (s *Store) Run(id int64) (*AutomationRun, error) {
	r, err := scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM automation_runs r WHERE r.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// Runs lists an automation's runs, newest first.
func (s *Store) Runs(automationID string, limit int) ([]AutomationRun, error) {
	if limit <= 0 || limit > RunsKept {
		limit = RunsKept
	}
	return s.queryRuns(`WHERE r.automation_id=? ORDER BY r.id DESC LIMIT ?`, automationID, limit)
}

// RunOf is the run that started a chat (ErrNotFound: none).
func (s *Store) RunOf(threadID string) (*AutomationRun, error) {
	r, err := scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM automation_runs r WHERE r.thread_id=? ORDER BY r.id DESC LIMIT 1`, threadID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// RunsActive are an automation's runs not finished yet (starting, running, needing the
// user), newest first.
func (s *Store) RunsActive(automationID string) ([]AutomationRun, error) {
	return s.queryRuns(`WHERE r.automation_id=? AND r.status IN ('starting','running','needs_you') ORDER BY r.id DESC`, automationID)
}

// LastRunBy is an automation's newest run with that trigger (ErrNotFound: none).
func (s *Store) LastRunBy(automationID, trigger string) (*AutomationRun, error) {
	r, err := scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM automation_runs r WHERE r.automation_id=? AND r.trigger=? ORDER BY r.id DESC LIMIT 1`, automationID, trigger))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// ActiveRuns are the runs not finished yet (starting, running, needing the user), of every
// automation.
func (s *Store) ActiveRuns() ([]AutomationRun, error) {
	return s.queryRuns(`WHERE r.status IN ('starting','running','needs_you') ORDER BY r.id`)
}

// LastRuns is each automation's newest run, by automation.
func (s *Store) LastRuns(projectID string) (map[string]*AutomationRun, error) {
	q := `WHERE r.id IN (SELECT MAX(id) FROM automation_runs GROUP BY automation_id)`
	var args []any
	if projectID != "" {
		q += ` AND r.project_id=?`
		args = append(args, projectID)
	}
	rs, err := s.queryRuns(q, args...)
	out := map[string]*AutomationRun{}
	for i := range rs {
		out[rs[i].AutomationID] = &rs[i]
	}
	return out, err
}

func (s *Store) queryRuns(where string, args ...any) ([]AutomationRun, error) {
	rows, err := s.db.Query(`SELECT `+runCols+` FROM automation_runs r `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AutomationRun{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// PendingInbox counts a chat's unanswered inbox items whose body has action (an approval's
// kind of request).
func (s *Store) PendingInbox(threadID, action string) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE thread_id=? AND answered=0 AND json_valid(body) AND json_extract(body,'$.action')=?`, threadID, action).Scan(&n)
	return n
}

// OpenInbox counts a chat's unanswered questions and approvals.
func (s *Store) OpenInbox(threadID string) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE thread_id=? AND answered=0`, threadID).Scan(&n)
	return n
}
