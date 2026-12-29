package store

// ExportFilter picks the chats an export holds: those active in [From, To] (unix ms: made
// before its end, active after its start), in one of Projects and having used one of Models
// (its current model, or any it made a request with). An empty list means all.
type ExportFilter struct {
	From     int64    `json:"from"`
	To       int64    `json:"to"`
	Projects []string `json:"projects,omitempty"`
	Models   []string `json:"models,omitempty"`
}

// ExportChat is one chat an export holds: the chat, every model it used, how many events and
// model requests (usage rows) it has, and when it was last active (its newest event, or its own last
// change when that's later).
type ExportChat struct {
	Thread
	Models     []string `json:"models"`
	Events     int      `json:"events"`
	Requests   int      `json:"requests"`
	LastActive int64    `json:"last_active"`
}

// colIn is "col IN (?,…)" for vals, its values appended to args.
func colIn(col string, vals []string, args *[]any) string {
	q, a := inList(vals)
	*args = append(*args, a...)
	return col + " IN " + q
}

// ExportChats lists the chats the filter picks, oldest first, with the models each used and
// how many events it has.
func (s *Store) ExportChats(f ExportFilter) ([]ExportChat, error) {
	// (a chat's row isn't touched by every event: its newest event counts too)
	q := `SELECT ` + threadCols + ` FROM threads WHERE created<=? AND (updated>=? OR EXISTS (SELECT 1 FROM events e WHERE e.thread_id=threads.id AND e.ts>=?))`
	args := []any{f.To, f.From, f.From}
	if len(f.Projects) > 0 {
		q += ` AND ` + colIn("project_id", f.Projects, &args)
	}
	if len(f.Models) > 0 {
		q += ` AND (` + colIn("model_id", f.Models, &args) +
			` OR EXISTS (SELECT 1 FROM usage u WHERE u.thread_id=threads.id AND ` + colIn("u.model_id", f.Models, &args) + `)` +
			` OR EXISTS (SELECT 1 FROM usage_models u WHERE u.thread_id=threads.id AND ` + colIn("u.model_id", f.Models, &args) + `))`
	}
	rows, err := s.db.Query(q+` ORDER BY created, id`, args...)
	if err != nil {
		return nil, err
	}
	var out []ExportChat
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, ExportChat{Thread: *t})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		c := &out[i]
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM events WHERE thread_id=?`, c.ID).Scan(&c.Events); err != nil {
			return nil, err
		}
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage WHERE thread_id=?`, c.ID).Scan(&c.Requests); err != nil {
			return nil, err
		}
		if err := s.db.QueryRow(`SELECT COALESCE(MAX(ts), 0) FROM events WHERE thread_id=?`, c.ID).Scan(&c.LastActive); err != nil {
			return nil, err
		}
		c.LastActive = max(c.LastActive, c.Updated)
		c.Models = []string{}
		if c.ModelID != "" {
			c.Models = append(c.Models, c.ModelID)
		}
		mr, err := s.db.Query(`SELECT model_id FROM usage WHERE thread_id=? AND model_id!='' UNION SELECT model_id FROM usage_models WHERE thread_id=? AND model_id!='' ORDER BY model_id`, c.ID, c.ID)
		if err != nil {
			return nil, err
		}
		for mr.Next() {
			var m string
			if err := mr.Scan(&m); err != nil {
				mr.Close()
				return nil, err
			}
			if m != c.ModelID {
				c.Models = append(c.Models, m)
			}
		}
		mr.Close()
	}
	return out, nil
}

// ExportUsage is one model request of a chat, as stored (ID is the usage row's rowid).
type ExportUsage struct {
	ID int64 `json:"id"`
	RequestUsage
}

// ThreadUsageAfter is a chat's model requests after usage row afterID, oldest first, at most
// limit of them: for paging through all of them.
func (s *Store) ThreadUsageAfter(threadID string, afterID int64, limit int) ([]ExportUsage, error) {
	rows, err := s.db.Query(`SELECT rowid, ts, model_id, input, output, cached, cache_write, cost FROM usage
		WHERE thread_id=? AND rowid>? ORDER BY rowid LIMIT ?`, threadID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ExportUsage{}
	for rows.Next() {
		var u ExportUsage
		if err := rows.Scan(&u.ID, &u.TS, &u.ModelID, &u.Input, &u.Output, &u.Cached, &u.CacheWrite, &u.Cost); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
