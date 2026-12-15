package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ---------- net grants: a host the user let one chat through ----------

// When a project is on the allowlist and the proxy refuses a host, the chat's agent can ask
// for access (ask_user with a network subject); the user's Allow on the card can let that one
// chat through until it expires or the chat is archived (a net_grant row, consulted by the
// egress proxy at every dial), or add the host to the project's allowlist for good
// (core/netask.go). Every decision lands in net_grant_log with the inbox item it came from,
// so the grants a card made can be told apart from the ones typed into Settings.

const netGrantSchema = `
CREATE TABLE IF NOT EXISTS net_grants(
  id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, host TEXT NOT NULL,
  created INTEGER NOT NULL, expires INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS net_grants_thread ON net_grants(thread_id, expires);
CREATE TABLE IF NOT EXISTS net_grant_log(
  id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT NOT NULL, thread_id TEXT NOT NULL,
  inbox_id TEXT NOT NULL, host TEXT NOT NULL, scope TEXT NOT NULL, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS net_grant_log_project ON net_grant_log(project_id, id);
`

// NetGrant is one chat's leave to reach one host, until Expires (ms) or the chat is archived.
type NetGrant struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id"`
	Host     string `json:"host"`
	Created  int64  `json:"created"`
	Expires  int64  `json:"expires"`
}

// PutNetGrant gives a chat its leave to reach host until expires (ms).
func (s *Store) PutNetGrant(threadID, host string, expires int64) (*NetGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := &NetGrant{ID: NewID("ng_"), ThreadID: threadID, Host: host, Created: now(), Expires: expires}
	_, err := s.db.Exec(`INSERT INTO net_grants(id,thread_id,host,created,expires) VALUES(?,?,?,?,?)`,
		g.ID, g.ThreadID, g.Host, g.Created, g.Expires)
	return g, err
}

// NetGrants are a chat's grants that haven't expired yet, at the given time (ms).
func (s *Store) NetGrants(threadID string, at int64) ([]NetGrant, error) {
	rows, err := s.db.Query(`SELECT id,thread_id,host,created,expires FROM net_grants WHERE thread_id=? AND expires>?`, threadID, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NetGrant{}
	for rows.Next() {
		var g NetGrant
		if err := rows.Scan(&g.ID, &g.ThreadID, &g.Host, &g.Created, &g.Expires); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// DeleteNetGrants takes a chat's grants away (it was archived: its leave ends with it).
func (s *Store) DeleteNetGrants(threadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM net_grants WHERE thread_id=?`, threadID)
	return err
}

// NetGrantLog is one recorded decision on a chat's network request: what was asked, what the
// user chose (deny | chat | project), and the inbox item the click was on.
type NetGrantLog struct {
	ID        int64  `json:"id"`
	ProjectID string `json:"project_id"`
	ThreadID  string `json:"thread_id"`
	InboxID   string `json:"inbox_id"`
	Host      string `json:"host"`
	Scope     string `json:"scope"` // deny | chat | project
	Created   int64  `json:"created"`
}

// LogNetGrant records a decision on a network request (the audit grain: the inbox item links
// it to the card and the chat's answer event).
func (s *Store) LogNetGrant(projectID, threadID, inboxID, host, scope string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO net_grant_log(project_id,thread_id,inbox_id,host,scope,created) VALUES(?,?,?,?,?,?)`,
		projectID, threadID, inboxID, host, scope, now())
	return err
}

// NetGrantLog lists a project's recorded network decisions, newest first (at most limit).
func (s *Store) NetGrantLog(projectID string, limit int) ([]NetGrantLog, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id,project_id,thread_id,inbox_id,host,scope,created FROM net_grant_log WHERE project_id=? ORDER BY id DESC LIMIT ?`, projectID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NetGrantLog{}
	for rows.Next() {
		var l NetGrantLog
		if err := rows.Scan(&l.ID, &l.ProjectID, &l.ThreadID, &l.InboxID, &l.Host, &l.Scope, &l.Created); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// AddProjectAllow adds host to a project's allowlist (once; the comparison is the proxy's,
// case-insensitive) and returns the new list. It reads and writes the project under the store
// lock, so two cards answered at once can't lose one of the two hosts.
func (s *Store) AddProjectAllow(projectID, host string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var allow string
	if err := s.db.QueryRow(`SELECT allow FROM projects WHERE id=?`, projectID).Scan(&allow); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var list []string
	_ = json.Unmarshal([]byte(allow), &list)
	for _, a := range list {
		if strings.EqualFold(strings.TrimSpace(a), host) {
			return list, nil
		}
	}
	list = append(list, host)
	b, _ := json.Marshal(list)
	if _, err := s.db.Exec(`UPDATE projects SET allow=? WHERE id=?`, string(b), projectID); err != nil {
		return nil, err
	}
	return list, nil
}

// NetDeniedRecent tells whether the user denied a network request for host in this project
// since (ms): the chat may not ask for it again until then (the deny cooldown).
func (s *Store) NetDeniedRecent(projectID, host string, since int64) (bool, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM net_grant_log WHERE project_id=? AND host=? AND scope='deny' AND created>?`,
		projectID, host, since).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ErrPendingNetworkQuestion: the chat already has a network request waiting for the user.
var ErrPendingNetworkQuestion = errors.New("a network request is already waiting")

// PutNetworkQuestion inserts a network request's inbox item unless the chat already has one
// waiting, under one lock: two asks issued at once can't both pass the one-card-per-chat
// check (netask.go).
func (s *Store) PutNetworkQuestion(it *InboxItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, err := s.pendingNetworkQuestion(it.ThreadID)
	if err != nil {
		return err
	}
	if pending {
		return ErrPendingNetworkQuestion
	}
	return s.putInbox(it)
}

// HasPendingNetworkQuestion tells whether a chat already has a network request waiting for
// the user (one card per chat: a second ask is refused while one is open).
func (s *Store) HasPendingNetworkQuestion(threadID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingNetworkQuestion(threadID)
}

// pendingNetworkQuestion is the check's core, for callers already holding the lock.
func (s *Store) pendingNetworkQuestion(threadID string) (bool, error) {
	rows, err := s.db.Query(`SELECT ask FROM inbox WHERE thread_id=? AND kind='question' AND answered=0`, threadID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ask string
		if err := rows.Scan(&ask); err != nil {
			return false, err
		}
		if ask == "" {
			continue
		}
		var a struct {
			Network json.RawMessage `json:"network"`
		}
		if json.Unmarshal([]byte(ask), &a) == nil && len(a.Network) > 0 && string(a.Network) != "null" {
			return true, nil
		}
	}
	return false, rows.Err()
}
