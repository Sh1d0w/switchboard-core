package store

import "strings"

// ---------- a todo item's agents, and what a chat was told of its list ----------

// todo_links: the agent a chat started for one of its todo items (spawn_agent's `todo`). The
// list itself is the agent's text, rewritten whole, so a link is kept by the item's words.
// ticked: the event that completed the item for it (0: not yet). todo_facts: what the records
// say of a list's open items, since when, and when the chat was woken for it (0: not yet).
const todoLinksSchema = `
CREATE TABLE IF NOT EXISTS todo_links(
  thread_id TEXT NOT NULL, item TEXT NOT NULL, agent_id TEXT NOT NULL,
  ticked INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(thread_id, item, agent_id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS todo_facts(
  thread_id TEXT NOT NULL, fact TEXT NOT NULL, seen INTEGER NOT NULL,
  told INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(thread_id, fact)) WITHOUT ROWID;
`

// TodoLink is an agent (or a pending spawn) at work on a todo item.
type TodoLink struct {
	Item   string // TodoKey of its words
	Agent  string
	Ticked int64 // the event id that completed the item
}

// TodoFact is one thing the records say of a chat's list (ms; Told 0: not told).
type TodoFact struct{ Seen, Told int64 }

// TodoKey: an item's words, case and spacing aside.
func TodoKey(content string) string {
	return strings.ToLower(strings.Join(strings.Fields(content), " "))
}

// LinkTodo links an item to an agent (again: its tick starts afresh).
func (s *Store) LinkTodo(threadID, content, agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO todo_links(thread_id,item,agent_id) VALUES(?,?,?)
		ON CONFLICT(thread_id,item,agent_id) DO UPDATE SET ticked=0`, threadID, TodoKey(content), agentID)
	return err
}

// MoveTodoLinks: the agent that takes a pending spawn's place has its items.
func (s *Store) MoveTodoLinks(threadID, from, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE OR REPLACE todo_links SET agent_id=? WHERE thread_id=? AND agent_id=?`, to, threadID, from)
	return err
}

// TodoLinks are a chat's links.
func (s *Store) TodoLinks(threadID string) ([]TodoLink, error) {
	rows, err := s.db.Query(`SELECT item,agent_id,ticked FROM todo_links WHERE thread_id=? ORDER BY item,agent_id`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TodoLink
	for rows.Next() {
		var l TodoLink
		if err := rows.Scan(&l.Item, &l.Agent, &l.Ticked); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// TickTodoLinks records the event that completed an item (its key).
func (s *Store) TickTodoLinks(threadID, item string, event int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE todo_links SET ticked=? WHERE thread_id=? AND item=?`, event, threadID, item)
	return err
}

// UnlinkTodo drops an item's links (its key): it left the list.
func (s *Store) UnlinkTodo(threadID, item string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM todo_links WHERE thread_id=? AND item=?`, threadID, item)
	return err
}

// UnlinkTodoAgent drops one agent's link to an item (its key).
func (s *Store) UnlinkTodoAgent(threadID, item, agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM todo_links WHERE thread_id=? AND item=? AND agent_id=?`, threadID, item, agentID)
	return err
}

// SeeTodoFacts records what the records say of a chat's list now: a new fact since at, one
// that no longer holds forgotten unless it was told. It returns those that hold.
func (s *Store) SeeTodoFacts(threadID string, facts []string, at int64) (map[string]TodoFact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT fact,seen,told FROM todo_facts WHERE thread_id=?`, threadID)
	if err != nil {
		return nil, err
	}
	have := map[string]TodoFact{}
	for rows.Next() {
		var k string
		var f TodoFact
		if err := rows.Scan(&k, &f.Seen, &f.Told); err != nil {
			rows.Close()
			return nil, err
		}
		have[k] = f
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]TodoFact{}
	for _, k := range facts {
		f, ok := have[k]
		if !ok {
			f = TodoFact{Seen: at}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO todo_facts(thread_id,fact,seen) VALUES(?,?,?)`, threadID, k, at); err != nil {
				return nil, err
			}
		}
		out[k] = f
	}
	for k, f := range have {
		if _, holds := out[k]; !holds && f.Told == 0 {
			if _, err := tx.Exec(`DELETE FROM todo_facts WHERE thread_id=? AND fact=?`, threadID, k); err != nil {
				return nil, err
			}
		}
	}
	return out, tx.Commit()
}

// TellTodoFacts records that the chat was woken for these facts.
func (s *Store) TellTodoFacts(threadID string, facts []string, at int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, k := range facts {
		if _, err := tx.Exec(`INSERT INTO todo_facts(thread_id,fact,seen,told) VALUES(?1,?2,?3,?3)
			ON CONFLICT(thread_id,fact) DO UPDATE SET told=MAX(told,excluded.told)`, threadID, k, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TodoFactsTold: when the chat was last woken for a fact (0: never).
func (s *Store) TodoFactsTold(threadID string) (int64, error) {
	var at int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(told),0) FROM todo_facts WHERE thread_id=?`, threadID).Scan(&at)
	return at, err
}

// openTodos: a list with an item still open (SQL on todos).
const openTodos = `(items LIKE '%"status":"pending"%' OR items LIKE '%"status":"in_progress"%')`

// TodoChats: a project's chats whose list has open items, archived ones only if they changed
// since.
func (s *Store) TodoChats(projectID string, since int64) ([]string, error) {
	return s.todoChats(openTodos+` AND t.project_id=? AND (t.archived=0 OR t.updated>=?)`, projectID, since)
}

// TodoChatsSince: every coordinator not archived that changed since and whose list has open
// items, or a link not settled yet.
func (s *Store) TodoChatsSince(since int64) ([]string, error) {
	return s.todoChats(`(`+openTodos+` OR EXISTS(SELECT 1 FROM todo_links l WHERE l.thread_id=t.id AND l.ticked=0))
		AND t.kind='orchestrator' AND t.archived=0 AND t.updated>=?`, since)
}

func (s *Store) todoChats(where string, args ...any) ([]string, error) {
	rows, err := s.db.Query(`SELECT t.id FROM todos JOIN threads t ON t.id=todos.thread_id WHERE `+where+` ORDER BY t.created`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
