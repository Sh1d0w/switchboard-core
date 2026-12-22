package store

import (
	"database/sql"
	"encoding/json"
)

// What server 1.14's workflows left in the database, cleared at the first start without them
// (core/workflowremoval.go). It goes once updating straight from 1.14 is no longer supported.

var workflowTables = []string{"workflow_events", "workflow_questions", "workflow_steps", "workflow_runs", "workflow_versions", "workflows"}

// LeftRun is a workflow run that hadn't ended when the server was updated.
type LeftRun struct {
	ProjectID, Name string
	Host, Title     string // the run's chat (Host "": it was deleted)
	Starter         string // the chat that started it ("" the user)
}

// WorkflowLeftovers: the runs that hadn't ended, and the chats whose proposal to save a workflow
// still waits. there is false when the database has no workflow tables: nothing to clear.
func (s *Store) WorkflowLeftovers() (runs []LeftRun, proposers []string, there bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='workflow_runs'`).Scan(&n); err != nil || n == 0 {
		return nil, nil, false, err
	}
	rows, err := s.db.Query(`SELECT r.project_id, r.name, COALESCE(h.id,''), COALESCE(h.title,''), r.starter FROM workflow_runs r
		LEFT JOIN threads h ON h.id=r.host_thread WHERE r.status NOT IN ('done','failed','cancelled') ORDER BY r.created, r.id`)
	if err != nil {
		return nil, nil, true, err
	}
	defer rows.Close()
	for rows.Next() {
		var r LeftRun
		if err := rows.Scan(&r.ProjectID, &r.Name, &r.Host, &r.Title, &r.Starter); err != nil {
			return nil, nil, true, err
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, true, err
	}
	proposers, err = column(s.db.Query(`SELECT DISTINCT thread_id FROM inbox WHERE ` + openWorkflowSave))
	return runs, proposers, true, err
}

const (
	openWorkflowSave     = `kind='approval' AND answered=0 AND CASE WHEN json_valid(body) THEN json_extract(body,'$.action') END='workflow_save'`
	openWorkflowQuestion = `kind='question' AND answered=0 AND CASE WHEN json_valid(ask) THEN json_extract(ask,'$.workflow_question') END IS NOT NULL`
)

// RemoveWorkflows clears it all in one transaction, dropping the tables last: a crash leaves
// everything for the next start. The blocks' chats end (their processes: core's
// restoreConsults), the runs' questions and the proposals close, the feed items and mail
// (notes, which start no turn) are written.
func (s *Store) RemoveWorkflows(feed []FeedItem, mail []Mail) (blocks int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	t := now()
	exec := func(q string, args ...any) {
		if err == nil {
			_, err = tx.Exec(q, args...)
		}
	}
	ids, err := column(tx.Query(`SELECT t.id FROM threads t JOIN settings c ON c.key='consult:'||t.id
		WHERE t.consult NOT IN ('','ended') AND CASE WHEN json_valid(c.value) THEN json_extract(c.value,'$.initiator') END='workflow'`))
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		var host string
		if err := tx.QueryRow(`SELECT parent_id FROM threads WHERE id=?`, id).Scan(&host); err != nil {
			return 0, err
		}
		exec(endConsultSQL, host, "stopped", t, id)
		exec(`UPDATE mailbox SET delivered=-1 WHERE thread_id=? AND delivered IN (0, ?)`, id, mailInFlight)
	}
	// a host that was only starting its container for a block has no work of its own to lose
	exec(`UPDATE threads SET status='idle' WHERE status='starting' AND id IN (SELECT host_thread FROM workflow_runs WHERE status NOT IN ('done','failed','cancelled'))
		AND NOT EXISTS (SELECT 1 FROM mailbox WHERE thread_id=threads.id AND `+pendingWhere+`)`, mailInFlight, NoteMail, RelayMail, HeldMail)
	exec(`UPDATE inbox SET answer='', answered=? WHERE `+openWorkflowQuestion, t)
	if err != nil {
		return 0, err
	}
	if err := closeProposals(tx, t); err != nil {
		return 0, err
	}
	for _, f := range feed {
		exec(`INSERT INTO feed_items(id,project_id,source,kind,title,body,created,updated,settled) VALUES(?,?,?,?,?,?,?,?,?)`,
			NewID("fi_"), f.ProjectID, f.Source, f.Kind, f.Title, f.Body, t, t, t)
	}
	for _, m := range mail {
		exec(`INSERT INTO mailbox(thread_id,from_thread,kind,body,created,lines) VALUES(?,?,?,?,?,?)`, m.ThreadID, m.FromThread, NoteMail, m.Body, t, MailLines(m.Body))
	}
	for _, table := range workflowTables {
		exec(`DROP TABLE IF EXISTS ` + table)
	}
	if err != nil {
		return 0, err
	}
	return len(ids), tx.Commit()
}

// closeProposals declines the waiting proposals to save a workflow; their cards in the chats say so.
func closeProposals(tx *sql.Tx, t int64) error {
	ids, err := column(tx.Query(`SELECT id FROM inbox WHERE ` + openWorkflowSave))
	if err != nil {
		return err
	}
	for _, id := range ids {
		p, _ := json.Marshal(map[string]any{"id": id, "approved": false, "action": "workflow_save", "message": "Workflows were removed from Switchboard"})
		if _, err := tx.Exec(`INSERT INTO events(project_id,thread_id,type,payload,ts) SELECT project_id,thread_id,'approval_resolved',?,? FROM inbox WHERE id=?`, string(p), t, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE inbox SET answer='deny', answered=? WHERE id=?`, t, id); err != nil {
			return err
		}
	}
	return nil
}

// column reads a query's one text column, and closes it.
func column(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
