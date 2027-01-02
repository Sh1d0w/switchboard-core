package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// zone is a time zone by its name, or by an offset as Java names a fixed one (GMT+02:00).
func zone(tz string) (*time.Location, error) {
	loc, err := time.LoadLocation(tz)
	if err == nil {
		return loc, nil
	}
	t, perr := time.Parse("-07:00", strings.TrimPrefix(strings.TrimPrefix(tz, "GMT"), "UTC"))
	if perr != nil {
		return nil, err
	}
	_, offset := t.Zone()
	return time.FixedZone(tz, offset), nil
}

// auditRoutes: a chat's activity log (core/audit.go).
//
//	GET /api/v1/threads/{id}/audit/commands  (?q=&failed=1&limit=&before=&tz=) the shell commands its agent ran
//	GET /api/v1/threads/{id}/audit/network   (?q=&failed=1&limit=&offset=&tz=) the hosts it reached
//
// With format=jsonl (&max_bytes=): everything the filters keep, as JSON Lines.
func (a *API) auditRoutes(h func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error)) {
	serve := func(network bool) func(w http.ResponseWriter, r *http.Request) error {
		return func(w http.ResponseWriter, r *http.Request) error {
			v := r.URL.Query()
			num := func(k string) int64 { n, _ := strconv.ParseInt(v.Get(k), 10, 64); return n }
			q := core.AuditQuery{Text: v.Get("q"), Failed: v.Get("failed") == "1", Before: num("before"), Limit: int(num("limit")), Offset: int(num("offset"))}
			if tz := v.Get("tz"); tz != "" {
				loc, err := zone(tz)
				if err != nil {
					writeJSON(w, 400, map[string]string{"error": "tz must be a time zone name or an offset, such as Europe/Berlin or GMT+02:00"})
					return nil
				}
				q.Loc = loc
			}
			id := r.PathValue("id")
			if v.Get("format") == "jsonl" {
				if _, err := a.st.Thread(id); err != nil {
					return err
				}
				w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
				return a.e.AuditLines(w, id, network, q, num("max_bytes"))
			}
			var out any
			var err error
			if network {
				out, err = a.e.AuditNetwork(id, q)
			} else {
				out, err = a.e.AuditCommands(id, q)
			}
			if err != nil {
				return err
			}
			writeJSON(w, 200, out)
			return nil
		}
	}
	h("GET /api/v1/threads/{id}/audit/commands", serve(false))
	h("GET /api/v1/threads/{id}/audit/network", serve(true))
}
