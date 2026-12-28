package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// ---------- Operator: the assistant built into the server (core/operator.go) ----------

// Operator keeps nothing in the chats' tables: no thread, event, mailbox or inbox row, so no
// path that wakes, places, lists or sweeps chats can meet one of its ids. Its own tables:
//
//	op_conversations  a conversation: its scope ("" for every project; a project's id only on
//	                  those from before Operator was one chat, which are read-only), title, the
//	                  chat it was opened about, whether a turn runs, its summary of older turns
//	op_events         its transcript, in the chat event envelope (thread_id the conversation,
//	                  project_id its scope), with an id sequence of its own (GET /operator/stream)
//	op_messages       the conversation as its model is sent it (llm.Message JSON)
//	op_queue          messages sent while a turn ran, taken by the next turn, and the news of
//	                  followed chats that starts one
//	op_follows        the chats a conversation gave work to and hears back from (operatorfollow.go)
//	op_refs           the projects and chats each stored tool result came from, so their deletion
//	                  reaches them (OpForget…)
//	op_proposals      its change cards: the exact change the server applies when the user approves
//	op_audit          what was answered, and what came of it
//
// Each table is a migration (store.go), its indexes the migration's follow-up.

const (
	opConversationsTable = `CREATE TABLE op_conversations(
  id TEXT PRIMARY KEY, scope TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', chat TEXT NOT NULL DEFAULT '',
  running INTEGER NOT NULL DEFAULT 0, summary TEXT NOT NULL DEFAULT '', summary_to INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL, updated INTEGER NOT NULL)`
	opConversationsIndex = `CREATE INDEX IF NOT EXISTS op_conversations_updated ON op_conversations(updated DESC, created DESC);
CREATE INDEX IF NOT EXISTS op_conversations_scope ON op_conversations(scope)`
	opEventsTable = `CREATE TABLE op_events(
  id INTEGER PRIMARY KEY AUTOINCREMENT, conversation_id TEXT NOT NULL, scope TEXT NOT NULL,
  type TEXT NOT NULL, payload TEXT NOT NULL, ts INTEGER NOT NULL)`
	opEventsIndex   = `CREATE INDEX IF NOT EXISTS op_events_conversation ON op_events(conversation_id, id)`
	opMessagesTable = `CREATE TABLE op_messages(
  id INTEGER PRIMARY KEY AUTOINCREMENT, conversation_id TEXT NOT NULL, body TEXT NOT NULL, ts INTEGER NOT NULL)`
	opMessagesIndex = `CREATE INDEX IF NOT EXISTS op_messages_conversation ON op_messages(conversation_id, id)`
	opQueueTable    = `CREATE TABLE op_queue(
  id INTEGER PRIMARY KEY AUTOINCREMENT, conversation_id TEXT NOT NULL, text TEXT NOT NULL,
  chat TEXT NOT NULL DEFAULT '', ts INTEGER NOT NULL)`
	opQueueIndex = `CREATE INDEX IF NOT EXISTS op_queue_conversation ON op_queue(conversation_id, id)`
	opRefsTable  = `CREATE TABLE op_refs(
  src TEXT NOT NULL, owner INTEGER NOT NULL, conversation_id TEXT NOT NULL,
  project_id TEXT NOT NULL DEFAULT '', chat_id TEXT NOT NULL DEFAULT '')`
	opRefsIndex = `CREATE INDEX IF NOT EXISTS op_refs_chat ON op_refs(chat_id) WHERE chat_id <> '';
CREATE INDEX IF NOT EXISTS op_refs_project ON op_refs(project_id) WHERE project_id <> '';
CREATE INDEX IF NOT EXISTS op_refs_conversation ON op_refs(conversation_id)`
	opProposalsTable = `CREATE TABLE op_proposals(
  id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL, scope TEXT NOT NULL, kind TEXT NOT NULL,
  title TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL, target_name TEXT NOT NULL,
  target_project TEXT NOT NULL DEFAULT '', changes TEXT NOT NULL, effects TEXT NOT NULL,
  warning TEXT NOT NULL DEFAULT '', note TEXT NOT NULL DEFAULT '', plan TEXT NOT NULL,
  state TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', told INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL, expires INTEGER NOT NULL, resolved INTEGER NOT NULL DEFAULT 0)`
	opProposalsIndex = `CREATE INDEX IF NOT EXISTS op_proposals_conversation ON op_proposals(conversation_id, state);
CREATE INDEX IF NOT EXISTS op_proposals_state ON op_proposals(state, expires);
CREATE INDEX IF NOT EXISTS op_proposals_target ON op_proposals(target_id);
CREATE INDEX IF NOT EXISTS op_proposals_project ON op_proposals(target_project) WHERE target_project <> ''`
	opAuditTable = `CREATE TABLE op_audit(
  id INTEGER PRIMARY KEY AUTOINCREMENT, proposal_id TEXT NOT NULL, conversation_id TEXT NOT NULL,
  kind TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL, target_project TEXT NOT NULL DEFAULT '',
  answer TEXT NOT NULL, outcome TEXT NOT NULL, plan TEXT NOT NULL, ts INTEGER NOT NULL)`
	opAuditIndex = `CREATE INDEX IF NOT EXISTS op_audit_target ON op_audit(target_id);
CREATE INDEX IF NOT EXISTS op_audit_project ON op_audit(target_project) WHERE target_project <> ''`
)

// OpConversation is one of Operator's conversations.
type OpConversation struct {
	ID        string `json:"id"`
	Scope     string `json:"scope"`      // "": every project (a project id: an old, read-only one)
	ScopeName string `json:"scope_name"` // the project's name, "Server" (filled by the engine)
	Title     string `json:"title"`      // the first message, clipped
	Created   int64  `json:"created"`
	Updated   int64  `json:"updated"`
	Chat      string `json:"chat,omitempty"` // the chat it was opened about
	Running   bool   `json:"running"`        // a turn is under way
	Waiting   int    `json:"waiting"`        // its proposals waiting for an answer
	// Origin: the project an app opened it from (OriginName, filled by the engine)
	Origin     string `json:"origin,omitempty"`
	OriginName string `json:"origin_name,omitempty"`
	ReadOnly   bool   `json:"read_only"` // from before Operator was one chat: no new messages
	// Following: the chats it hears back from; Paused: their news waits for the user, since it
	// started as many turns by itself as it may (both filled by the engine)
	Following []OpFollow `json:"following"`
	Paused    bool       `json:"following_paused"`
	Wakes     int        `json:"-"` // turns its followed chats started since the user last spoke
	// Summary: its older user and assistant turns, summarised (never tool output); SummaryTo:
	// the last op_messages id it covers. The model is sent the summary, then what came after.
	Summary   string `json:"-"`
	SummaryTo int64  `json:"-"`
}

const opConvCols = `id,scope,title,chat,running,summary,summary_to,created,updated,origin,wakes,
	(SELECT COUNT(*) FROM op_proposals p WHERE p.conversation_id=op_conversations.id AND p.state='waiting')`

func scanOpConversation(sc interface{ Scan(...any) error }) (*OpConversation, error) {
	var c OpConversation
	var running int
	if err := sc.Scan(&c.ID, &c.Scope, &c.Title, &c.Chat, &running, &c.Summary, &c.SummaryTo, &c.Created, &c.Updated, &c.Origin, &c.Wakes, &c.Waiting); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	c.Running, c.ReadOnly, c.Following = running == 1, c.Scope != "", []OpFollow{}
	return &c, nil
}

// CreateOpConversation makes a conversation (its id, created and updated are set here).
func (s *Store) CreateOpConversation(c *OpConversation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.ID, c.Created = NewID("op_"), now()
	c.Updated, c.ReadOnly, c.Following = c.Created, c.Scope != "", []OpFollow{}
	_, err := s.db.Exec(`INSERT INTO op_conversations(id,scope,title,chat,created,updated,origin) VALUES(?,?,?,?,?,?,?)`,
		c.ID, c.Scope, c.Title, c.Chat, c.Created, c.Updated, c.Origin)
	return err
}

// OpConversation reads one conversation (ErrNotFound: none).
func (s *Store) OpConversation(id string) (*OpConversation, error) {
	return scanOpConversation(s.db.QueryRow(`SELECT `+opConvCols+` FROM op_conversations WHERE id=?`, id))
}

// OpConversations are the newest conversations, at most limit.
func (s *Store) OpConversations(limit int) ([]OpConversation, error) {
	return s.opConversations(`SELECT `+opConvCols+` FROM op_conversations ORDER BY updated DESC, created DESC LIMIT ?`, limit)
}

// OpDrafts are the conversations made longer ago than age that hold nothing: no message was sent
// to them, and no file waits.
func (s *Store) OpDrafts(age time.Duration) ([]string, error) {
	return s.opConvIDs(`SELECT id FROM op_conversations c WHERE scope='' AND title='' AND running=0 AND created<?
		AND NOT EXISTS(SELECT 1 FROM uploads WHERE thread_id=c.id) AND NOT EXISTS(SELECT 1 FROM pending_uploads WHERE thread_id=c.id)
		AND NOT EXISTS(SELECT 1 FROM op_queue WHERE conversation_id=c.id) AND NOT EXISTS(SELECT 1 FROM op_messages WHERE conversation_id=c.id)`, now()-age.Milliseconds())
}

// OpRunningConversations are the conversations a turn was running in.
func (s *Store) OpRunningConversations() ([]OpConversation, error) {
	return s.opConversations(`SELECT ` + opConvCols + ` FROM op_conversations WHERE running=1`)
}

// OpConversationsIn are a project's conversations (its scope).
func (s *Store) OpConversationsIn(scope string) ([]OpConversation, error) {
	return s.opConversations(`SELECT `+opConvCols+` FROM op_conversations WHERE scope=?`, scope)
}

func (s *Store) opConversations(q string, args ...any) ([]OpConversation, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpConversation
	for rows.Next() {
		c, err := scanOpConversation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// TouchOpConversation marks a conversation updated now, titled title when it has no title yet.
func (s *Store) TouchOpConversation(id, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE op_conversations SET updated=?, title=CASE WHEN title='' THEN ? ELSE title END WHERE id=?`, now(), title, id)
	return err
}

// SetOpRunning records whether a turn runs in a conversation.
func (s *Store) SetOpRunning(id string, running bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE op_conversations SET running=? WHERE id=?`, b2i(running), id)
	return err
}

// SetOpSummary records a conversation's summary of its messages up to id upTo.
func (s *Store) SetOpSummary(id, summary string, upTo int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE op_conversations SET summary=?, summary_to=? WHERE id=?`, summary, upTo, id)
	return err
}

// DeleteOpConversations deletes conversations (ids; none: every one) with their transcript,
// messages, queue, proposals and files. Proposals still waiting are recorded as cancelled in the
// audit first, and returned as they were. orphans: the blobs nothing refers to any more (the
// caller removes their files).
func (s *Store) DeleteOpConversations(ids []string) (cancelled []OpProposal, orphans []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	where, args := "1=1", []any(nil)
	if ids != nil {
		if len(ids) == 0 {
			return nil, nil, nil
		}
		in, a := inList(ids)
		where, args = "conversation_id IN "+in, a
	}
	if cancelled, err = queryOpProposals(tx, `SELECT `+opPropCols+` FROM op_proposals WHERE state='waiting' AND `+where, args...); err != nil {
		return nil, nil, err
	}
	for _, p := range cancelled {
		if err := addOpAudit(tx, &p, "", OpCancelled); err != nil {
			return nil, nil, err
		}
	}
	for _, t := range []string{"op_events", "op_messages", "op_queue", "op_refs", "op_follows", "op_proposals"} {
		if _, err := tx.Exec(`DELETE FROM `+t+` WHERE `+where, args...); err != nil {
			return nil, nil, err
		}
	}
	convs := `SELECT id FROM op_conversations WHERE ` + strings.Replace(where, "conversation_id", "id", 1)
	for _, q := range []string{
		`DELETE FROM uploads WHERE thread_id IN (` + convs + `)`,
		`DELETE FROM pending_uploads WHERE thread_id IN (` + convs + `)`, // (their part files are the caller's)
		`DELETE FROM op_conversations WHERE id IN (` + convs + `)`,
	} {
		if _, err := tx.Exec(q, args...); err != nil {
			return nil, nil, err
		}
	}
	if orphans, err = collectOrphans(tx, nil); err != nil {
		return nil, nil, err
	}
	return cancelled, orphans, tx.Commit()
}

// ---------- the transcript ----------

// OpRef names what a stored Operator record came from: a project, a chat of it, or both.
type OpRef struct {
	ProjectID string
	ChatID    string
}

// opRefSrc: the table an op_refs row points into.
const (
	opRefEvent   = "e"
	opRefMessage = "m"
)

// AppendOpEvents stores events of Operator's stream in one transaction, in order, with the
// records each came from (refs: by event, nil for none), and sets their ids. An event of a
// conversation that is gone isn't stored (its id stays 0); one of none (ThreadID "": settings,
// a deletion) always is.
func (s *Store) AppendOpEvents(evs []*Event, refs [][]OpRef) error {
	if len(evs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids := make([]int64, len(evs))
	for i, e := range evs {
		if e.TS == 0 {
			e.TS = now()
		}
		if len(e.Payload) == 0 {
			e.Payload = json.RawMessage("{}")
		}
		// (an event of a conversation deleted meanwhile, by a turn that was ending, isn't kept)
		res, err := tx.Exec(`INSERT INTO op_events(conversation_id,scope,type,payload,ts) SELECT ?1,?2,?3,?4,?5
			WHERE ?1='' OR EXISTS (SELECT 1 FROM op_conversations WHERE id=?1)`, e.ThreadID, e.ProjectID, e.Type, string(e.Payload), e.TS)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		if ids[i], err = res.LastInsertId(); err != nil {
			return err
		}
		if i < len(refs) {
			if err := addOpRefs(tx, opRefEvent, ids[i], e.ThreadID, refs[i]); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for i, e := range evs { // (ids only once committed: a rolled back event has none)
		e.ID = ids[i]
	}
	return nil
}

func addOpRefs(tx execer, src string, owner int64, conv string, refs []OpRef) error {
	for _, r := range refs {
		if r.ProjectID == "" && r.ChatID == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO op_refs(src,owner,conversation_id,project_id,chat_id) VALUES(?,?,?,?,?)`, src, owner, conv, r.ProjectID, r.ChatID); err != nil {
			return err
		}
	}
	return nil
}

// OpEvents are a conversation's events, oldest first: those after q.Since (at most 5000), or
// the newest q.Last before q.Before (Lean doesn't apply: Operator's transcripts are short).
func (s *Store) OpEvents(conv string, q EventsQuery) ([]Event, error) {
	from, to, limit := q.Since, int64(math.MaxInt64), 5000
	if q.Last > 0 {
		limit = min(q.Last, 5000)
		before := q.Before
		if before <= 0 {
			before = math.MaxInt64
		}
		return s.opEvents(`SELECT * FROM (SELECT id,scope,conversation_id,type,payload,ts FROM op_events
			WHERE conversation_id=? AND id<? ORDER BY id DESC LIMIT ?) ORDER BY id`, conv, before, limit)
	}
	return s.opEvents(`SELECT id,scope,conversation_id,type,payload,ts FROM op_events
		WHERE conversation_id=? AND id>? AND id<=? ORDER BY id LIMIT ?`, conv, from, to, limit)
}

// OpStreamEvents are Operator's events after since, oldest first, at most limit.
func (s *Store) OpStreamEvents(since int64, limit int) ([]Event, error) {
	return s.opEvents(`SELECT id,scope,conversation_id,type,payload,ts FROM op_events WHERE id>? ORDER BY id LIMIT ?`, since, limit)
}

// PruneOpEvents deletes the events of no conversation (settings, deletions) stored before
// the time before (Unix ms), and says how many went. The newest event of the stream is kept
// whatever it is: the table's sequence, and GET /operator's last_event, never go back.
func (s *Store) PruneOpEvents(before int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM op_events WHERE conversation_id='' AND ts<? AND id<(SELECT MAX(id) FROM op_events)`, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// LastOpEventID is the newest id of Operator's stream (0: none yet).
func (s *Store) LastOpEventID() (int64, error) {
	var id sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(id) FROM op_events`).Scan(&id)
	return id.Int64, err
}

func (s *Store) opEvents(q string, args ...any) ([]Event, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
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

// ---------- what the model is sent ----------

// OpMessage is one message of a conversation as its model is sent it (Body: an llm.Message).
type OpMessage struct {
	ID   int64
	Body json.RawMessage
	Refs []OpRef // what it came from (a tool result's projects and chats)
}

// AppendOpMessages stores messages of a conversation, in order, and sets their ids
// (ErrNotFound: the conversation is gone, and none is stored).
func (s *Store) AppendOpMessages(conv string, ms []*OpMessage) error {
	if len(ms) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids := make([]int64, len(ms))
	for i, m := range ms {
		res, err := tx.Exec(`INSERT INTO op_messages(conversation_id,body,ts) SELECT ?1,?2,?3 WHERE EXISTS (SELECT 1 FROM op_conversations WHERE id=?1)`, conv, string(m.Body), now())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound // (its conversation is gone)
		}
		if ids[i], err = res.LastInsertId(); err != nil {
			return err
		}
		if err := addOpRefs(tx, opRefMessage, ids[i], conv, m.Refs); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for i, m := range ms {
		m.ID = ids[i]
	}
	return nil
}

// OpMessages are a conversation's messages after id after, oldest first.
func (s *Store) OpMessages(conv string, after int64) ([]OpMessage, error) {
	rows, err := s.db.Query(`SELECT id,body FROM op_messages WHERE conversation_id=? AND id>? ORDER BY id`, conv, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpMessage
	for rows.Next() {
		var m OpMessage
		var b string
		if err := rows.Scan(&m.ID, &b); err != nil {
			return nil, err
		}
		m.Body = json.RawMessage(b)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---------- messages sent while a turn runs ----------

// OpQueued is a message sent while a turn ran: the next turn takes it.
type OpQueued struct {
	Text string
	Chat string // the chat the conversation was opened about, with its first message
	Wake bool   // news of followed chats, not the user's message (one held goes only with others)
	TS   int64
	// Files the user sent with it
	Attachments []Attachment
}

// ErrOpQueueFull: as many messages wait for the conversation's next turn as may.
var ErrOpQueueFull = errors.New("too many messages waiting")

// ErrOpFileGone: a message names a file the conversation doesn't hold (any more).
var ErrOpFileGone = errors.New("a file of the message isn't uploaded to this conversation")

// QueueOpMessage keeps a message for the conversation's next turn, unless max wait already
// (ErrOpQueueFull) or the conversation is gone (ErrNotFound). Its files are marked sent with it,
// so one removed, or swept, meanwhile refuses the message (ErrOpFileGone) and none goes after;
// one sent before keeps the name it had, in m too.
func (s *Store) QueueOpMessage(conv string, m OpQueued, max int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx(func(tx *sql.Tx) error {
		var convs, waiting int
		if err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM op_conversations WHERE id=?1), (SELECT COUNT(*) FROM op_queue WHERE conversation_id=?1 AND wake=0)`, conv).Scan(&convs, &waiting); err != nil {
			return err
		}
		switch {
		case convs == 0:
			return ErrNotFound
		case waiting >= max:
			return ErrOpQueueFull
		}
		for i := range m.Attachments {
			a := &m.Attachments[i]
			err := tx.QueryRow(`UPDATE uploads SET sent=1, name=CASE WHEN sent=0 THEN ? ELSE name END WHERE thread_id=? AND sha=? RETURNING name`, a.Name, conv, a.SHA).Scan(&a.Name)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrOpFileGone
			}
			if err != nil {
				return err
			}
		}
		_, err := tx.Exec(`INSERT INTO op_queue(conversation_id,text,chat,attachments,ts) VALUES(?,?,?,?,?)`, conv, m.Text, m.Chat, attachmentsJSON(m.Attachments), now())
		return err
	})
}

// OpFiles are the files the user sent in a conversation, oldest first.
func (s *Store) OpFiles(conv string) ([]Attachment, error) {
	rows, err := s.db.Query(`SELECT u.sha, u.name, b.mime, b.size FROM uploads u JOIN blobs b ON b.sha=u.sha
		WHERE u.thread_id=? AND u.sent=1 ORDER BY u.created, u.rowid`, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		var a Attachment
		if err := rows.Scan(&a.SHA, &a.Name, &a.Mime, &a.Size); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// OpFileConversations are the conversations whose transcripts show the file.
func (s *Store) OpFileConversations(sha string) ([]string, error) {
	return s.opConvIDs(`SELECT u.thread_id FROM uploads u JOIN op_conversations c ON c.id=u.thread_id WHERE u.sha=? AND u.sent=1`, sha)
}

// TakeOpQueue takes a conversation's waiting messages, oldest first (they're gone after).
func (s *Store) TakeOpQueue(conv string) ([]OpQueued, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT text,chat,wake,ts,attachments FROM op_queue WHERE conversation_id=? ORDER BY id`, conv)
	if err != nil {
		return nil, err
	}
	var out []OpQueued
	ready := false // (held news alone starts no turn: QueueOpNews)
	for rows.Next() {
		var m OpQueued
		var wake int
		var files string
		if err := rows.Scan(&m.Text, &m.Chat, &wake, &m.TS, &files); err != nil {
			rows.Close()
			return nil, err
		}
		m.Attachments = parseAttachments(files)
		m.Wake, ready = wake > 0, ready || wake < 2
		out = append(out, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil || !ready {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM op_queue WHERE conversation_id=?`, conv); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// ---------- proposals ----------

// The states of an Operator proposal (docs/site/reference/operator.md, "Proposal").
const (
	OpWaiting   = "waiting"
	OpApplied   = "applied"
	OpDenied    = "denied"
	OpStale     = "stale"     // a value changed since it was proposed: nothing applied
	OpExpired   = "expired"   // not answered in time
	OpCancelled = "cancelled" // its conversation (or what it changes) was deleted
	OpFailed    = "failed"    // applying it failed (Error says why)
)

// OpTarget is what a proposal changes.
type OpTarget struct {
	Type string `json:"type"` // model | project | machine | automation | chat | server
	ID   string `json:"id"`
	Name string `json:"name"`
}

// OpChange is one field of a proposal, as the card shows it.
type OpChange struct {
	Field  string `json:"field"`
	Label  string `json:"label"`
	Before string `json:"before"`
	After  string `json:"after"`
	// Text: After is a text the user is to read whole (a message, a task), not a value
	Text bool `json:"text,omitempty"`
}

// OpProposal is one of Operator's change cards. Everything but Note is the server's own text,
// made from its templates and the stored change (Plan), which is what an approval applies.
type OpProposal struct {
	ID             string     `json:"id"`
	ConversationID string     `json:"conversation_id"`
	Kind           string     `json:"kind"`
	Title          string     `json:"title"`
	Target         OpTarget   `json:"target"`
	Changes        []OpChange `json:"changes"`
	Effects        []string   `json:"effects"`
	Warning        string     `json:"warning"`
	Note           string     `json:"note"`
	State          string     `json:"state"`
	Error          string     `json:"error"`
	Created        int64      `json:"created"`
	Expires        int64      `json:"expires"`
	Resolved       int64      `json:"resolved"`
	// Confirm: approving it needs a second Owner device (filled by the engine, not stored)
	Confirm bool `json:"confirm"`
	// Chat: the chat its approval started or gave work to ("" none)
	Chat string `json:"chat,omitempty"`
	// Scope: its conversation's; TargetProject: the project what it changes belongs to ("" for
	// none: a model, a machine, the server); Plan: the exact change (core's); Told: Operator was
	// told how it ended
	Scope         string          `json:"-"`
	TargetProject string          `json:"-"`
	Plan          json.RawMessage `json:"-"`
	Told          bool            `json:"-"`
}

const opPropCols = `id,conversation_id,scope,kind,title,target_type,target_id,target_name,target_project,changes,effects,warning,note,plan,state,error,told,created,expires,resolved,chat`

func scanOpProposal(sc interface{ Scan(...any) error }) (*OpProposal, error) {
	var p OpProposal
	var changes, effects, plan string
	var told int
	if err := sc.Scan(&p.ID, &p.ConversationID, &p.Scope, &p.Kind, &p.Title, &p.Target.Type, &p.Target.ID, &p.Target.Name, &p.TargetProject,
		&changes, &effects, &p.Warning, &p.Note, &plan, &p.State, &p.Error, &told, &p.Created, &p.Expires, &p.Resolved, &p.Chat); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal([]byte(changes), &p.Changes)
	_ = json.Unmarshal([]byte(effects), &p.Effects)
	if p.Changes == nil {
		p.Changes = []OpChange{}
	}
	if p.Effects == nil {
		p.Effects = []string{}
	}
	p.Plan, p.Told = json.RawMessage(plan), told == 1
	return &p, nil
}

type querier interface {
	Query(string, ...any) (*sql.Rows, error)
}

func queryOpProposals(q querier, query string, args ...any) ([]OpProposal, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpProposal
	for rows.Next() {
		p, err := scanOpProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// ErrOpTooManyWaiting: the conversation has as many proposals waiting as it may.
var ErrOpTooManyWaiting = errors.New("too many proposals waiting")

// AddOpProposal stores a new proposal, waiting (its id is set here), unless its conversation
// has maxWaiting waiting already (ErrOpTooManyWaiting) or is gone (ErrNotFound).
func (s *Store) AddOpProposal(p *OpProposal, maxWaiting int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var convs, waiting int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM op_conversations WHERE id=?`, p.ConversationID).Scan(&convs); err != nil {
		return err
	}
	if convs == 0 {
		return ErrNotFound
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM op_proposals WHERE conversation_id=? AND state='waiting'`, p.ConversationID).Scan(&waiting); err != nil {
		return err
	}
	if waiting >= maxWaiting {
		return ErrOpTooManyWaiting
	}
	p.ID, p.State, p.Created = NewID("opp_"), OpWaiting, now()
	changes, _ := json.Marshal(p.Changes)
	effects, _ := json.Marshal(p.Effects)
	if _, err := tx.Exec(`INSERT INTO op_proposals(`+opPropCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'')`,
		p.ID, p.ConversationID, p.Scope, p.Kind, p.Title, p.Target.Type, p.Target.ID, p.Target.Name, p.TargetProject,
		string(changes), string(effects), p.Warning, p.Note, string(p.Plan), p.State, p.Error, 0, p.Created, p.Expires, 0); err != nil {
		return err
	}
	return tx.Commit()
}

// OpProposal reads one proposal (ErrNotFound: none).
func (s *Store) OpProposal(id string) (*OpProposal, error) {
	return scanOpProposal(s.db.QueryRow(`SELECT `+opPropCols+` FROM op_proposals WHERE id=?`, id))
}

// OpProposals are the proposals in a state ("": all), newest first, at most 200.
func (s *Store) OpProposals(state string) ([]OpProposal, error) {
	if state == "" {
		return queryOpProposals(s.db, `SELECT `+opPropCols+` FROM op_proposals ORDER BY created DESC LIMIT 200`)
	}
	return queryOpProposals(s.db, `SELECT `+opPropCols+` FROM op_proposals WHERE state=? ORDER BY created DESC LIMIT 200`, state)
}

// OpUntold are a conversation's proposals that ended without Operator being told, oldest first.
func (s *Store) OpUntold(conv string) ([]OpProposal, error) {
	return queryOpProposals(s.db, `SELECT `+opPropCols+` FROM op_proposals WHERE conversation_id=? AND state<>'waiting' AND told=0 ORDER BY resolved, id`, conv)
}

// MarkOpTold records that Operator was told how these proposals ended.
func (s *Store) MarkOpTold(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	in, args := inList(ids)
	_, err := s.db.Exec(`UPDATE op_proposals SET told=1 WHERE id IN `+in, args...)
	return err
}

// SetOpEffects rewrites what a proposal's card says it does.
func (s *Store) SetOpEffects(id string, effects []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, _ := json.Marshal(effects)
	_, err := s.db.Exec(`UPDATE op_proposals SET effects=? WHERE id=?`, string(raw), id)
	return err
}

// ResolveOpProposal ends a waiting proposal: state, with errText for a failure, and an audit
// row of the answer ("approve", "deny", or "" when the server ended it). ErrConflict: it isn't
// waiting any more. chat: the chat it started or gave work to ("" none). It returns the
// proposal as it is now.
func (s *Store) ResolveOpProposal(id, state, answer, errText, chat string) (*OpProposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE op_proposals SET state=?, error=?, resolved=?, chat=? WHERE id=? AND state='waiting'`, state, errText, now(), chat, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := scanOpProposal(tx.QueryRow(`SELECT `+opPropCols+` FROM op_proposals WHERE id=?`, id)); err != nil {
			return nil, err
		}
		return nil, ErrConflict
	}
	p, err := scanOpProposal(tx.QueryRow(`SELECT `+opPropCols+` FROM op_proposals WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	if err := addOpAudit(tx, p, answer, state); err != nil {
		return nil, err
	}
	return p, tx.Commit()
}

func addOpAudit(tx execer, p *OpProposal, answer, outcome string) error {
	_, err := tx.Exec(`INSERT INTO op_audit(proposal_id,conversation_id,kind,target_type,target_id,target_project,answer,outcome,plan,ts) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.ConversationID, p.Kind, p.Target.Type, p.Target.ID, p.TargetProject, answer, outcome, string(p.Plan), now())
	return err
}

// OpAudit is one answered (or ended) proposal, as the audit keeps it.
type OpAudit struct {
	ProposalID string `json:"proposal_id"`
	Kind       string `json:"kind"`
	TargetID   string `json:"target_id"`
	Answer     string `json:"answer"`
	Outcome    string `json:"outcome"`
	TS         int64  `json:"ts"`
}

// OpAuditOf is a proposal's audit rows, oldest first.
func (s *Store) OpAuditOf(proposalID string) ([]OpAudit, error) {
	rows, err := s.db.Query(`SELECT proposal_id,kind,target_id,answer,outcome,ts FROM op_audit WHERE proposal_id=? ORDER BY id`, proposalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpAudit
	for rows.Next() {
		var a OpAudit
		if err := rows.Scan(&a.ProposalID, &a.Kind, &a.TargetID, &a.Answer, &a.Outcome, &a.TS); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// OpWaitingBefore are the waiting proposals that expire before at.
func (s *Store) OpWaitingBefore(at int64) ([]OpProposal, error) {
	return queryOpProposals(s.db, `SELECT `+opPropCols+` FROM op_proposals WHERE state='waiting' AND expires<?`, at)
}

// ---------- tokens ----------

// OpTokensSince is what Operator's model requests took since a time (Unix ms): input, cache
// reads and writes, and output, together (its daily cap counts them all). It is read before
// every step, so it has an index of its own (usage_no_project in store.go: a chat's usage has a project).
func (s *Store) OpTokensSince(since int64) (int64, error) {
	var n sql.NullInt64
	err := s.db.QueryRow(`SELECT SUM(input+cached+cache_write+output) FROM usage WHERE ts>=? AND project_id='' AND thread_id LIKE 'op\_%' ESCAPE '\'`, since).Scan(&n)
	return n.Int64, err
}

// ---------- deletes reach Operator's records ----------

// opRemovedProject and opRemovedChat replace what a stored record held of a project or chat
// that was deleted.
const (
	opRemovedProject = "Removed: its project was deleted."
	opRemovedChat    = "Removed: its chat was deleted."
	// opRemovedDrew replaces what Operator wrote in a turn that read one of them
	opRemovedDrew = "Removed: it drew on a project or chat that was deleted."
)

// opStub empties the events and messages the refs matching where point to: a tool step keeps
// its place in the transcript as a "removed" line, a proposal its state as cancelled, a feed post
// its kind; the model's copy of a tool result is that line too. What Operator wrote in the turns
// that read them goes as well (opRedactTurns). (In the delete's transaction.)
func opStub(tx *sql.Tx, where, note string, args ...any) error {
	if err := opRedactTurns(tx, where, append([]any{note}, args...)); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE op_events SET payload = CASE type
			WHEN 'tool_call' THEN json_set(payload, '$.title', ?1, '$.input', '', '$.output', '')
			WHEN 'op_proposal' THEN json_set(payload, '$.title', ?1, '$.target', json_object('type', json_extract(payload, '$.target.type'), 'id', '', 'name', ''),
				'$.changes', json('[]'), '$.effects', json('[]'), '$.warning', '', '$.note', '',
				'$.state', CASE json_extract(payload, '$.state') WHEN 'waiting' THEN 'cancelled' ELSE json_extract(payload, '$.state') END)
			WHEN 'op_conversation' THEN json_remove(json_set(payload, '$.following', json('[]')), '$.origin', '$.origin_name')
			WHEN 'op_health' THEN json_object('areas', json_array(json_object('area', 'server', 'level', 'ok', 'text', ?1)), 'took_ms', 0)
			WHEN 'op_news' THEN json_object('chat', '', 'title', '', 'project', '', 'project_name', '', 'news', json_extract(payload, '$.news'))
			WHEN 'op_feed_post' THEN json_object('item_id', '', 'project_id', '', 'kind', json_extract(payload, '$.kind'), 'title', ?1)
			ELSE json_object('message', ?1) END
		WHERE json_valid(payload) AND id IN (SELECT owner FROM op_refs WHERE src='e' AND ` + where + `)`,
		`UPDATE op_messages SET body = json_set(body, '$.text', ?1) WHERE json_valid(body) AND id IN (SELECT owner FROM op_refs WHERE src='m' AND ` + where + `)`,
		`DELETE FROM op_refs WHERE ` + where,
	} {
		if _, err := tx.Exec(q, append([]any{note}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// opForgetChats: chats are being deleted (DeleteThreads' transaction). What Operator stored of
// them goes, a "removed" line in its place; proposals about them still waiting are cancelled;
// a conversation opened about one of them forgets it.
func opForgetChats(tx *sql.Tx, in string, args []any) error {
	// (the chats' ids are ?2… after the note, opStub's first argument)
	if err := opStub(tx, "chat_id IN "+numberedIn(len(args), 2), opRemovedChat, args...); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE op_proposals SET state='cancelled', resolved=` + nowSQL + `, target_name='' WHERE target_type='chat' AND state='waiting' AND target_id IN ` + in,
		`UPDATE op_proposals SET target_name='' WHERE target_type='chat' AND target_id IN ` + in,
		`UPDATE op_proposals SET chat='' WHERE chat IN ` + in,
		`DELETE FROM op_follows WHERE chat_id IN ` + in,
		`UPDATE op_conversations SET chat='' WHERE chat IN ` + in,
		`UPDATE op_events SET payload = json_remove(payload, '$.chat') WHERE type='user_message' AND json_valid(payload) AND json_extract(payload, '$.chat') IN ` + in,
	} {
		if _, err := tx.Exec(q, args...); err != nil {
			return err
		}
	}
	return nil
}

// opForgetProject: a project is being deleted (DeleteProject's transaction). Its conversations go
// whole (the engine has stopped their turns); what other conversations stored of it goes, a
// "removed" line in its place; proposals about it are cancelled and lose its name; the audit
// forgets it.
func opForgetProject(tx *sql.Tx, id string) error {
	for _, q := range []string{
		`DELETE FROM op_events WHERE scope=?1`,
		`DELETE FROM op_messages WHERE conversation_id IN (SELECT id FROM op_conversations WHERE scope=?1)`,
		`DELETE FROM op_queue WHERE conversation_id IN (SELECT id FROM op_conversations WHERE scope=?1)`,
		`DELETE FROM op_refs WHERE conversation_id IN (SELECT id FROM op_conversations WHERE scope=?1)`,
		`DELETE FROM op_follows WHERE project_id=?1 OR conversation_id IN (SELECT id FROM op_conversations WHERE scope=?1)`,
		`UPDATE op_conversations SET origin='' WHERE origin=?1`,
		`DELETE FROM op_proposals WHERE scope=?1`,
		`DELETE FROM op_audit WHERE target_project=?1 OR conversation_id IN (SELECT id FROM op_conversations WHERE scope=?1)`,
		`DELETE FROM op_conversations WHERE scope=?1`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if err := opStub(tx, "project_id=?2", opRemovedProject, id); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE op_proposals SET state=CASE state WHEN 'waiting' THEN 'cancelled' ELSE state END,
		resolved=CASE state WHEN 'waiting' THEN `+nowSQL+` ELSE resolved END, target_name='', target_id='', target_project='',
		title=?, changes='[]', effects='[]', warning='', note='', error='', plan='{}'
		WHERE target_project=?`, opRemovedProject, id)
	return err
}

// nowSQL is now() as SQLite writes it, in Unix ms.
const nowSQL = `CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)`

// numberedIn is an IN list of n numbered parameters from ?first on: "(?2,?3)".
func numberedIn(n, first int) string {
	var b strings.Builder
	b.WriteByte('(')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("?" + strconv.Itoa(first+i))
	}
	b.WriteByte(')')
	return b.String()
}
