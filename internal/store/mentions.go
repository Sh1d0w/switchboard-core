package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

// ---------- models the user @mentioned in the coordinator, open until an agent takes one ----------

// A model the user @mentions in a message to the coordinator is for the work that message asks
// for (core/mentions.go). Taken by a turn, a message's mentions become the chat's open ones
// (a new message from the user replaces them, an answer to a question doesn't; a message that
// reaches a turn under way adds its own); the first agent started on one uses it up
// (core/spawnguard.go). They expire with a turn's permission (grantTTL).

const mentionsSchema = `
CREATE TABLE IF NOT EXISTS open_mentions(
  thread_id TEXT PRIMARY KEY, ids TEXT NOT NULL, used TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL);
`

// putMentions makes ids the chat's open mentions (replace; none: no open ones) or adds those
// it hasn't (a message mid-turn).
func putMentions(tx *sql.Tx, threadID string, ids []string, replace bool) error {
	var used []string
	if !replace {
		was, wasUsed, err := openMentions(tx, threadID)
		if err != nil {
			return err
		}
		ids, used = addMentions(was, ids), wasUsed
	}
	if len(ids) == 0 {
		_, err := tx.Exec(`DELETE FROM open_mentions WHERE thread_id=?`, threadID)
		return err
	}
	_, err := tx.Exec(`INSERT INTO open_mentions(thread_id,ids,used,created) VALUES(?,?,?,?)
		ON CONFLICT(thread_id) DO UPDATE SET ids=excluded.ids, used=excluded.used, created=excluded.created`,
		threadID, mentionsJSON(ids), mentionsJSON(used), now())
	return err
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

func openMentions(q queryRower, threadID string) (ids, used []string, err error) {
	var a, b string
	err = q.QueryRow(`SELECT ids, used FROM open_mentions WHERE thread_id=? AND created>?`, threadID, now()-grantTTL.Milliseconds()).Scan(&a, &b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	return parseMentions(a), parseMentions(b), err
}

// OpenMentions are the models (ids) the user mentioned in the chat's last message to it, and
// in those that reached that turn, in order; used: those an agent was started on since.
func (s *Store) OpenMentions(threadID string) (ids, used []string) {
	ids, used, _ = openMentions(s.db, threadID)
	return ids, used
}

// UseMention notes that an agent was started on a mentioned model.
func (s *Store) UseMention(threadID, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids, used, err := openMentions(s.db, threadID)
	if err != nil || !slices.Contains(ids, id) || slices.Contains(used, id) {
		return
	}
	_, _ = s.db.Exec(`UPDATE open_mentions SET used=? WHERE thread_id=?`, mentionsJSON(append(used, id)), threadID)
}

// mentionsJSON stores model ids ("" none); parseMentions reads them back.
func mentionsJSON(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	b, _ := json.Marshal(ids)
	return string(b)
}

func parseMentions(s string) []string {
	var ids []string
	if s != "" {
		_ = json.Unmarshal([]byte(s), &ids)
	}
	return ids
}

// addMentions appends the ids in add that ids doesn't have yet, in order.
func addMentions(ids, add []string) []string {
	for _, id := range add {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}
