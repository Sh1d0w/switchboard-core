package store

import (
	"database/sql"
	"errors"
)

// ---------- net log: the hosts a chat reached ----------

// What a chat's egress proxies let out or refused (core/netlog.go), by host: never a path, a
// header or a body. A row is a stretch: connections from one place to one host and port that
// ended the same way, less than NetGap apart. Rows follow their chat: deleted with it.

const netLogSchema = `
CREATE TABLE IF NOT EXISTS net_log(
  id INTEGER PRIMARY KEY AUTOINCREMENT, project_id TEXT NOT NULL, thread_id TEXT NOT NULL,
  ts INTEGER NOT NULL, last INTEGER NOT NULL, via TEXT NOT NULL, host TEXT NOT NULL, port INTEGER NOT NULL,
  outcome TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
  n INTEGER NOT NULL, up INTEGER NOT NULL, down INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS net_log_thread ON net_log(thread_id, host, port);
CREATE INDEX IF NOT EXISTS net_log_project ON net_log(project_id);
CREATE TABLE IF NOT EXISTS net_batch(thread_id TEXT PRIMARY KEY, project_id TEXT NOT NULL, batch TEXT NOT NULL);
`

// NetGap (ms): connections to a host closer than this are one stretch.
const NetGap = 60_000

// maxNetRows: past it a chat's new stretches share one row per place and outcome, without a
// host (a program that makes up host names can't fill the disk).
var maxNetRows = 50_000

// NetLine is one stretch of connections, or a part of one.
type NetLine struct {
	ID      int64  `json:"id,omitempty"`
	TS      int64  `json:"ts"`   // the first connection's start, ms
	Last    int64  `json:"last"` // the last one's end, ms
	Via     string `json:"via"`  // container | browser | device | docker
	Host    string `json:"host"` // "": more hosts than the log keeps apart
	Port    int    `json:"port"`
	Outcome string `json:"outcome"` // ok | refused | failed
	Reason  string `json:"reason,omitempty"`
	N       int64  `json:"n"` // connections
	Up      int64  `json:"up"`
	Down    int64  `json:"down"`
}

// Joins tells whether b belongs to a's stretch.
func (a *NetLine) Joins(b *NetLine) bool {
	return a.Via == b.Via && a.Host == b.Host && a.Port == b.Port && a.Outcome == b.Outcome && a.Reason == b.Reason &&
		(a.Host == "" || b.TS < a.Last+NetGap && a.TS < b.Last+NetGap)
}

// Join adds b to a's stretch.
func (a *NetLine) Join(b *NetLine) {
	a.TS, a.Last = min(a.TS, b.TS), max(a.Last, b.Last)
	a.N, a.Up, a.Down = a.N+b.N, a.Up+b.Up, a.Down+b.Down
}

// Hostless is the line without its host: what it becomes past a limit on hosts.
func (a NetLine) Hostless() NetLine {
	a.Host, a.Port = "", 0
	return a
}

const netCols = `id,ts,last,via,host,port,outcome,reason,n,up,down`

func scanNetLine(sc interface{ Scan(...any) error }) (l NetLine, err error) {
	err = sc.Scan(&l.ID, &l.TS, &l.Last, &l.Via, &l.Host, &l.Port, &l.Outcome, &l.Reason, &l.N, &l.Up, &l.Down)
	return l, err
}

// AddNetLines adds lines to a chat's log, in any order, joining them to the stretches there.
// Lines of a chat that's gone are dropped.
func (s *Store) AddNetLines(threadID string, lines []NetLine) error {
	return s.AddNetBatch(threadID, "", lines)
}

// AddNetBatch is AddNetLines for a machine's batch ("": none): the chat's last one, sent
// again, adds nothing.
func (s *Store) AddNetBatch(threadID, batch string, lines []NetLine) error {
	if len(lines) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var project string
	if err := tx.QueryRow(`SELECT project_id FROM threads WHERE id=?`, threadID).Scan(&project); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if batch != "" {
		r, err := tx.Exec(`INSERT INTO net_batch(thread_id,project_id,batch) VALUES(?,?,?)
			ON CONFLICT(thread_id) DO UPDATE SET batch=excluded.batch WHERE batch<>excluded.batch`, threadID, project, batch)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return err
		}
	}
	var rows int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM net_log WHERE thread_id=?`, threadID).Scan(&rows); err != nil {
		return err
	}
	for _, l := range lines {
		near, err := netNear(tx, threadID, &l)
		if err != nil {
			return err
		}
		if len(near) == 0 && rows >= maxNetRows && l.Host != "" {
			l = l.Hostless()
			if near, err = netNear(tx, threadID, &l); err != nil {
				return err
			}
		}
		if len(near) == 0 {
			if _, err := tx.Exec(`INSERT INTO net_log(project_id,thread_id,ts,last,via,host,port,outcome,reason,n,up,down) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
				project, threadID, l.TS, l.Last, l.Via, l.Host, l.Port, l.Outcome, l.Reason, l.N, l.Up, l.Down); err != nil {
				return err
			}
			rows++
			continue
		}
		for i := range near {
			l.Join(&near[i])
			if i > 0 { // (a late line closed the gap between two)
				if _, err := tx.Exec(`DELETE FROM net_log WHERE id=?`, near[i].ID); err != nil {
					return err
				}
				rows--
			}
		}
		if _, err := tx.Exec(`UPDATE net_log SET ts=?,last=?,n=?,up=?,down=? WHERE id=?`, l.TS, l.Last, l.N, l.Up, l.Down, near[0].ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// netNear are the chat's stretches l belongs to.
func netNear(tx *sql.Tx, threadID string, l *NetLine) ([]NetLine, error) {
	q, args := `SELECT `+netCols+` FROM net_log WHERE thread_id=? AND host=? AND port=? AND via=? AND outcome=? AND reason=?`,
		[]any{threadID, l.Host, l.Port, l.Via, l.Outcome, l.Reason}
	if l.Host != "" {
		q += ` AND last>? AND ts<?`
		args = append(args, l.TS-NetGap, l.Last+NetGap)
	}
	rows, err := tx.Query(q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NetLine
	for rows.Next() {
		x, err := scanNetLine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// NetLog is a chat's network log, the latest stretch first.
func (s *Store) NetLog(threadID string) ([]NetLine, error) {
	rows, err := s.db.Query(`SELECT `+netCols+` FROM net_log WHERE thread_id=? ORDER BY last DESC, id DESC`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NetLine
	for rows.Next() {
		l, err := scanNetLine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ShellCalls calls f with a chat's finished shell commands (tool_call events), newest first,
// those before an event id (0: all), until f returns false. (Payloads are json.Marshal's, so
// the kind is always written this way.)
func (s *Store) ShellCalls(threadID string, before int64, f func(Event) bool) error {
	if before <= 0 {
		before = 1<<63 - 1
	}
	for {
		rows, err := s.db.Query(`SELECT id,project_id,thread_id,type,payload,ts FROM events
			WHERE thread_id=? AND type='tool_call' AND id<? AND instr(payload,'"kind":"execute"')>0 ORDER BY id DESC LIMIT ?`, threadID, before, eventsPage)
		if err != nil {
			return err
		}
		var page []Event
		for rows.Next() {
			var e Event
			var p string
			if err := rows.Scan(&e.ID, &e.ProjectID, &e.ThreadID, &e.Type, &p, &e.TS); err != nil {
				rows.Close()
				return err
			}
			e.Payload = []byte(p)
			page = append(page, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range page {
			if !f(e) {
				return nil
			}
			before = e.ID
		}
		if len(page) < eventsPage {
			return nil
		}
	}
}
