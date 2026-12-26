package store

import (
	"database/sql"
	"encoding/json"
	"strconv"
)

// ---------- Work cards: what the user has seen of each piece of a coordinator's work ----------

// A card is an agent of a coordinator with everything done for it (core/work.go). Its content
// comes from what's stored already; only the read mark is its own: the newest event the user
// had before them, shared by all their devices.

const workSchema = `
CREATE TABLE IF NOT EXISTS work_seen(
  thread_id TEXT PRIMARY KEY, project_id TEXT NOT NULL, event_id INTEGER NOT NULL, ts INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS work_seen_project ON work_seen(project_id);
CREATE INDEX IF NOT EXISTS inbox_thread ON inbox(thread_id, answered);
CREATE INDEX IF NOT EXISTS artifacts_thread ON artifacts(thread_id);
INSERT OR IGNORE INTO settings(key,value) SELECT '` + workBaselineKey + `', COALESCE(MAX(id),0) FROM events;
`

// workBaselineKey: the newest event when this server first had Work cards: what's older isn't new.
const workBaselineKey = "work_baseline"

// WorkMark is a card's read mark: the newest event seen, and when (ms, 0 never).
type WorkMark struct {
	Event int64
	TS    int64
}

// WorkMarks are the project's read marks by card, and the mark of a card that has none.
func (s *Store) WorkMarks(projectID string) (map[string]WorkMark, int64, error) {
	v, err := s.SettingErr(workBaselineKey)
	if err != nil {
		return nil, 0, err
	}
	base, _ := strconv.ParseInt(v, 10, 64)
	rows, err := s.db.Query(`SELECT thread_id,event_id,ts FROM work_seen WHERE project_id=?`, projectID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := map[string]WorkMark{}
	for rows.Next() {
		var id string
		var m WorkMark
		if err := rows.Scan(&id, &m.Event, &m.TS); err != nil {
			return nil, 0, err
		}
		out[id] = m
	}
	return out, base, rows.Err()
}

// MarkWorkSeen moves read marks forward, never back: a device that read the list earlier can't
// unread what another has seen since. through: by card, the newest event it showed.
func (s *Store) MarkWorkSeen(projectID string, through map[string]int64) (changed int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var last int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(id),0) FROM events`).Scan(&last); err != nil {
		return 0, err
	}
	for id, ev := range through {
		// (only a chat of this project, and never past what exists: later news stays new)
		res, err := tx.Exec(`INSERT INTO work_seen(thread_id,project_id,event_id,ts)
			SELECT id, project_id, ?, ? FROM threads WHERE id=? AND project_id=?
			ON CONFLICT(thread_id) DO UPDATE SET event_id=excluded.event_id, ts=excluded.ts WHERE excluded.event_id>work_seen.event_id`,
			min(ev, last), now(), id, projectID)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		changed += int(n)
	}
	return changed, tx.Commit()
}

// WorkEvents are the newest n events of these types in these chats, oldest first; of the
// messages between agents, only reports.
func (s *Store) WorkEvents(threadIDs, types []string, n int) ([]Event, error) {
	if len(threadIDs) == 0 || len(types) == 0 {
		return nil, nil
	}
	in, args := inList(threadIDs)
	inT, argsT := inList(types)
	args = append(append(args, argsT...), n)
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,type,payload,ts FROM (
		SELECT * FROM events WHERE thread_id IN `+in+` AND type IN `+inT+`
		AND (type<>'agent_message' OR (json_valid(payload) AND json_extract(payload,'$.kind')='report'))
		ORDER BY id DESC LIMIT ?) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}

func scanEvents(rows *sql.Rows) ([]Event, error) {
	var out []Event
	for rows.Next() {
		var e Event
		var p string
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ThreadID, &e.Type, &p, &e.TS); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(p)
		out = append(out, e)
	}
	return out, rows.Err()
}

// OpenInboxOf are the questions and approvals still waiting in these chats, oldest first.
func (s *Store) OpenInboxOf(threadIDs []string) ([]InboxItem, error) {
	if len(threadIDs) == 0 {
		return nil, nil
	}
	in, args := inList(threadIDs)
	return s.openInbox(`thread_id IN `+in, args...)
}

// OpenInboxServer are the open items that are no chat's: the server's own notices, and connected
// tools that need the user to sign in again (one a project). Oldest first.
func (s *Store) OpenInboxServer() ([]InboxItem, error) {
	return s.openInbox(`(project_id='' OR kind='mcp_auth')`)
}

func (s *Store) openInbox(where string, args ...any) ([]InboxItem, error) {
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,kind,body,answer,created,answered,ask FROM inbox
		WHERE answered=0 AND `+where+` ORDER BY created, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var ask string
		if err := rows.Scan(&it.ID, &it.ProjectID, &it.ThreadID, &it.Kind, &it.Body, &it.Answer, &it.Created, &it.Answered, &ask); err != nil {
			return nil, err
		}
		if ask != "" {
			it.Ask = json.RawMessage(ask)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ArtifactsOf are these chats' artifacts without their content, the latest changed first.
func (s *Store) ArtifactsOf(threadIDs []string) ([]Artifact, error) {
	if len(threadIDs) == 0 {
		return nil, nil
	}
	in, args := inList(threadIDs)
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,kind,title,version,created,updated FROM artifacts
		WHERE thread_id IN `+in+` ORDER BY updated DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Artifact
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.ID, &a.ProjectID, &a.ThreadID, &a.Kind, &a.Title, &a.Version, &a.Created, &a.Updated); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ArtifactCounts is how many artifacts each of a project's chats ("" every one) made.
func (s *Store) ArtifactCounts(projectID string) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT thread_id, COUNT(*) FROM artifacts WHERE ?1='' OR project_id=?1 GROUP BY thread_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}
