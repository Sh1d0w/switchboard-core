package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ---------- the chats a conversation of Operator's follows (core/operatorfollow.go) ----------

const (
	opFollowsTable = `CREATE TABLE op_follows(
  conversation_id TEXT NOT NULL, chat_id TEXT NOT NULL, project_id TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'working', since INTEGER NOT NULL, told TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL,
  PRIMARY KEY(conversation_id, chat_id))`
	opFollowsIndex = `CREATE INDEX IF NOT EXISTS op_follows_chat ON op_follows(chat_id)`
)

// OpFollow is a chat a conversation gave work to and hears back from.
type OpFollow struct {
	ConversationID string `json:"-"`
	ChatID         string `json:"chat"`
	ProjectID      string `json:"project"`
	// Title and ProjectName: filled by the engine
	Title       string `json:"title"`
	ProjectName string `json:"project_name"`
	State       string `json:"state"` // working | asks | finished | failed | stopped
	Since       int64  `json:"since"` // when it came to that state
	// Told: the newest question of the chat the conversation was told about
	Told string `json:"-"`
}

// ErrOpTooManyFollows: the conversation follows as many chats as it may.
var ErrOpTooManyFollows = errors.New("too many chats followed")

// FollowOpChat makes a conversation follow a chat, from working on (again, when it does
// already), unless it follows max others (ErrOpTooManyFollows) or is gone (ErrNotFound).
func (s *Store) FollowOpChat(conv, chat, project string, max int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var convs, others int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM op_conversations WHERE id=?1), (SELECT COUNT(*) FROM op_follows WHERE conversation_id=?1 AND chat_id<>?2)`,
		conv, chat).Scan(&convs, &others); err != nil {
		return err
	}
	switch {
	case convs == 0:
		return ErrNotFound
	case others >= max:
		return ErrOpTooManyFollows
	}
	_, err := s.db.Exec(`INSERT INTO op_follows(conversation_id,chat_id,project_id,since,created) VALUES(?1,?2,?3,?4,?4)
		ON CONFLICT(conversation_id,chat_id) DO UPDATE SET state='working', since=excluded.since, created=excluded.created`, conv, chat, project, now())
	return err
}

// UnfollowOpChat stops following a chat (false: it wasn't followed).
func (s *Store) UnfollowOpChat(conv, chat string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM op_follows WHERE conversation_id=? AND chat_id=?`, conv, chat)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// OpFollows are the chats a conversation follows (conv "": every conversation's), oldest first.
func (s *Store) OpFollows(conv string) ([]OpFollow, error) {
	q, args := `SELECT conversation_id,chat_id,project_id,state,since,told FROM op_follows`, []any(nil)
	if conv != "" {
		q, args = q+` WHERE conversation_id=?`, []any{conv}
	}
	rows, err := s.db.Query(q+` ORDER BY created, chat_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OpFollow{}
	for rows.Next() {
		var f OpFollow
		if err := rows.Scan(&f.ConversationID, &f.ChatID, &f.ProjectID, &f.State, &f.Since, &f.Told); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SetOpFollowState records what a followed chat came to at a time (Unix ms).
func (s *Store) SetOpFollowState(conv, chat, state string, at int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE op_follows SET state=?, since=? WHERE conversation_id=? AND chat_id=?`, state, at, conv, chat)
	return err
}

// QueueOpNews takes the news of followed chats and queues note for the conversation's next
// turn, together: a chat that finished, failed or was stopped isn't followed any more, one that
// asks is told about up to its question asked[chat]. wake: the news starts a turn by itself, and
// counts as one of those (OpConversation.Wakes); otherwise it is held for the turn that the
// user's next message starts.
func (s *Store) QueueOpNews(conv, note string, news []OpFollow, asked map[string]string, wake bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE op_conversations SET wakes=wakes+?, updated=? WHERE id=?`, b2i(wake), now(), conv)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		for _, f := range news {
			if q, asks := asked[f.ChatID]; asks {
				_, err = tx.Exec(`UPDATE op_follows SET told=? WHERE conversation_id=? AND chat_id=?`, q, conv, f.ChatID)
			} else {
				_, err = tx.Exec(`DELETE FROM op_follows WHERE conversation_id=? AND chat_id=?`, conv, f.ChatID)
			}
			if err != nil {
				return err
			}
		}
		_, err = tx.Exec(`INSERT INTO op_queue(conversation_id,text,wake,ts) VALUES(?,?,?,?)`, conv, note, 2-b2i(wake), now())
		return err
	})
}

// ResetOpWakes: the user spoke, so followed chats may start turns again.
func (s *Store) ResetOpWakes(conv string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE op_conversations SET wakes=0 WHERE id=? AND wakes>0`, conv)
	return err
}

// OpWakesQueued are the conversations whose queue holds news (a restart may leave some).
func (s *Store) OpWakesQueued() ([]string, error) {
	return s.opConvIDs(`SELECT DISTINCT conversation_id FROM op_queue WHERE wake=1`)
}

func (s *Store) opConvIDs(query string, args ...any) ([]string, error) {
	rows, err := s.db.Query(query, args...)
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

// DropOpQueue drops the user's messages a conversation hasn't read (a Stop) and says how many;
// news of its followed chats stays, held for the next turn the user starts.
func (s *Store) DropOpQueue(conv string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	err := s.inTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM op_queue WHERE conversation_id=? AND wake=0`, conv)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		_, err = tx.Exec(`UPDATE op_queue SET wake=2 WHERE conversation_id=? AND wake=1`, conv)
		return err
	})
	return int(n), err
}

// OpConversationsOf are the conversations that follow a project's chats, or were opened from it.
func (s *Store) OpConversationsOf(project string) ([]string, error) {
	return s.opConvIDs(`SELECT conversation_id FROM op_follows WHERE project_id=?1 UNION SELECT id FROM op_conversations WHERE origin=?1`, project)
}

// OpFollowersOf are the conversations that follow a chat.
func (s *Store) OpFollowersOf(chat string) ([]string, error) {
	return s.opConvIDs(`SELECT conversation_id FROM op_follows WHERE chat_id=?`, chat)
}

// ---------- deletes reach what Operator wrote ----------

// opSpan is a turn's records: from its first id up to the next turn's.
type opSpan struct{ from, to int64 }

// opRedactTurns removes what Operator wrote in the turns that read what is being deleted (the
// refs matching where): its answers, reasoning and calls' arguments, and the texts of the cards
// it proposed then. The conversation's summary goes too: the next long turn writes a new one
// from what is left.
func opRedactTurns(tx *sql.Tx, where string, args []any) error {
	type reads struct{ events, messages []int64 }
	convs := map[string]*reads{}
	// (a conversation's own record names what it follows: nothing Operator read)
	rows, err := tx.Query(`SELECT src, owner, conversation_id FROM op_refs WHERE `+where+
		` AND NOT (src='`+opRefEvent+`' AND owner IN (SELECT id FROM op_events WHERE type IN ('op_conversation', 'op_news')))`, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var src, conv string
		var owner int64
		if err := rows.Scan(&src, &owner, &conv); err != nil {
			rows.Close()
			return err
		}
		r := convs[conv]
		if r == nil {
			r = &reads{}
			convs[conv] = r
		}
		if src == opRefEvent {
			r.events = append(r.events, owner)
		} else {
			r.messages = append(r.messages, owner)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for conv, r := range convs {
		if _, err := tx.Exec(`UPDATE op_conversations SET summary='', summary_to=0 WHERE id=?`, conv); err != nil {
			return err
		}
		spans, err := opTurnSpans(tx, `SELECT id FROM op_events WHERE conversation_id=? AND type='run_started' ORDER BY id`, conv, r.events)
		if err != nil {
			return err
		}
		for _, sp := range spans {
			if err := opRedactEvents(tx, conv, sp); err != nil {
				return err
			}
		}
		// (a turn's messages start with the user's, or a note of Switchboard's; several in a row are one turn's)
		if spans, err = opTurnSpans(tx, `SELECT id FROM (SELECT id, json_extract(body,'$.role') AS role,
			LAG(json_extract(body,'$.role')) OVER (ORDER BY id) AS before FROM op_messages WHERE conversation_id=? AND json_valid(body))
			WHERE role='user' AND before IS NOT 'user' ORDER BY id`, conv, r.messages); err != nil {
			return err
		}
		for _, sp := range spans {
			if err := opRedactMessages(tx, conv, sp); err != nil {
				return err
			}
		}
	}
	return nil
}

// opTurnSpans are the turns (starts: a query of their first ids) that hold any of ids.
func opTurnSpans(tx *sql.Tx, starts, conv string, ids []int64) ([]opSpan, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(starts, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	spans := []opSpan{{0, 1 << 62}}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		spans[len(spans)-1].to = id
		spans = append(spans, opSpan{id, 1 << 62})
	}
	var out []opSpan
	for _, sp := range spans {
		for _, id := range ids {
			if id >= sp.from && id < sp.to {
				out = append(out, sp)
				break
			}
		}
	}
	return out, rows.Err()
}

func opRedactEvents(tx *sql.Tx, conv string, sp opSpan) error {
	const in = ` WHERE conversation_id=?2 AND id>=?3 AND id<?4 AND json_valid(payload) AND `
	// (the cards with a text of the model's: a message, a task)
	const cards = `SELECT json_extract(payload,'$.id') FROM op_events WHERE conversation_id=?2 AND id>=?3 AND id<?4 AND type='op_proposal' AND json_valid(payload)`
	for _, q := range []string{
		`UPDATE op_events SET payload=json_set(payload,'$.text',?1)` + in + `type IN ('assistant_text','reasoning')`,
		`UPDATE op_events SET payload=json_set(payload,'$.input','')` + in + `type='tool_call'`,
		`UPDATE op_proposals SET changes='[]', note=?1, plan='{}', state=CASE state WHEN 'waiting' THEN 'cancelled' ELSE state END,
			resolved=CASE state WHEN 'waiting' THEN ` + nowSQL + ` ELSE resolved END
			WHERE EXISTS (SELECT 1 FROM json_each(changes) WHERE json_extract(value,'$.text')) AND id IN (` + cards + `)`,
		`UPDATE op_events SET payload=json_set(payload,'$.changes',json('[]'),'$.note',?1,'$.state',
			CASE json_extract(payload,'$.state') WHEN 'waiting' THEN 'cancelled' ELSE json_extract(payload,'$.state') END)
			WHERE conversation_id=?2 AND type='op_proposal' AND json_valid(payload) AND json_extract(payload,'$.id') IN (` + cards + `)
			AND EXISTS (SELECT 1 FROM json_each(payload,'$.changes') WHERE json_extract(value,'$.text'))`,
	} {
		if _, err := tx.Exec(q, opRemovedDrew, conv, sp.from, sp.to); err != nil {
			return err
		}
	}
	return nil
}

func opRedactMessages(tx *sql.Tx, conv string, sp opSpan) error {
	rows, err := tx.Query(`SELECT id, body FROM op_messages WHERE conversation_id=? AND id>=? AND id<? AND body LIKE '%"assistant"%'`, conv, sp.from, sp.to)
	if err != nil {
		return err
	}
	bodies := map[int64]string{}
	for rows.Next() {
		var id int64
		var body string
		if err := rows.Scan(&id, &body); err != nil {
			rows.Close()
			return err
		}
		bodies[id] = body
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, body := range bodies {
		// (llm.Message's JSON: the calls stay, as their results do, with nothing of what they said)
		var m map[string]any
		if json.Unmarshal([]byte(body), &m) != nil || m["role"] != "assistant" {
			continue
		}
		m["text"] = opRemovedDrew
		delete(m, "reasoning")
		calls, _ := m["calls"].([]any)
		for _, c := range calls {
			if call, ok := c.(map[string]any); ok {
				call["args"] = "{}"
				delete(call, "signature")
			}
		}
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE op_messages SET body=? WHERE id=?`, strings.ToValidUTF8(string(b), ""), id); err != nil {
			return err
		}
	}
	return nil
}
