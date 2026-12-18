package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Recovery of stored mail: every agent message and report stays whole in SQLite, even after
// its sender is archived or its disk is freed. The user can list a chat's mail and read any
// message in full (the agent's read_mail serves the parent the same text, paged).
func (a *API) mailRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/threads/{id}/mail", func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if _, err := a.st.Thread(id); err != nil {
			return err
		}
		q := r.URL.Query()
		limit, offset := 50, 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return fmt.Errorf("limit must be a positive number")
			}
			limit = min(n, 200)
		}
		if v := q.Get("offset"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("offset must be a non-negative number")
			}
			offset = n
		}
		list, err := a.st.ThreadMail(id, limit, offset)
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(list))
		return nil
	})
	h("GET /api/v1/threads/{id}/mail/{mail_id}", func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if _, err := a.st.Thread(id); err != nil {
			return err
		}
		mailID, err := strconv.ParseInt(r.PathValue("mail_id"), 10, 64)
		if err != nil {
			return fmt.Errorf("bad mail id")
		}
		m, err := a.st.MailByID(mailID)
		if err != nil {
			return err
		}
		if m.ThreadID != id && m.FromThread != id {
			return store.ErrNotFound
		}
		q := r.URL.Query()
		body := m.Body
		offset, limit, paged := 0, 0, false
		if v := q.Get("offset"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("offset must be a non-negative number")
			}
			offset, paged = n, true
		}
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return fmt.Errorf("limit must be a positive number")
			}
			limit, paged = n, true
		}
		resp := map[string]any{
			"id": m.ID, "thread_id": m.ThreadID, "from_thread": m.FromThread, "kind": m.Kind,
			"created": m.Created, "bytes": len(m.Body), "lines": core.MailLines(m.Body),
		}
		if m.RunLine != "" {
			resp["run_line"] = m.RunLine
		}
		if len(m.Attachments) > 0 {
			resp["attachments"] = nonNil(m.Attachments)
		}
		if paged {
			chunk, start, end := core.SliceMail(body, offset, limit)
			resp["body"], resp["offset"], resp["end"] = chunk, start, end
			if end < len(m.Body) {
				resp["next_offset"] = end
			}
		} else {
			resp["body"] = body
		}
		writeJSON(w, 200, resp)
		return nil
	})
}
