package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/logring"
)

// The server's own log: its last lines (about 2 MB), every one masked and scrubbed as it was
// logged (core.Engine.Log). A read like the others, open to whatever reaches the API
// (access-decisions.md, server-log).

func (a *API) logRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/log", a.serverLog)
}

// serverLog answers ?lines=N (default 300, at most 2000), ?grep= (any case) and ?before=<seq>
// (older lines, for the next page) with {"lines": [...], "more": bool}, oldest first.
func (a *API) serverLog(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	var lq logring.Query
	if v := q.Get("lines"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("lines must be a number from 1 to %d", logring.MaxLines)
		}
		lq.N = n
	}
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return errors.New("before must be a line's seq")
		}
		lq.Before = n
	}
	lq.Grep = q.Get("grep")
	lines, more := a.e.Log().Lines(lq)
	writeJSON(w, 200, map[string]any{"lines": nonNil(lines), "more": more})
	return nil
}
