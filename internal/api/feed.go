package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The project's feed: one indexed page for the Dashboard, and the user's read, pin and
// dismiss. Live changes ride the existing event stream as ephemeral `feed` events (no
// polling, nothing added to `events`): an item for a change to one, a read-all flag for many.

func (a *API) feedRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/feed", a.listFeed)
	h("PATCH /api/v1/feed/{id}", a.patchFeed)
	h("POST /api/v1/feed/read-all", a.readAllFeed)
}

func (a *API) listFeed(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := store.FeedFilter{
		Project: q.Get("project"),
		Unread:  q.Get("unread") == "1" || q.Get("unread") == "true",
		Before:  q.Get("before"),
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return errors.New("limit must be a positive number")
		}
		f.Limit = n
	}
	if v := q.Get("kinds"); v != "" {
		for _, k := range strings.Split(v, ",") {
			if k = strings.TrimSpace(k); k != "" {
				f.Kinds = append(f.Kinds, k)
			}
		}
	}
	items, next, err := a.st.ListFeed(f)
	if err != nil {
		return err
	}
	if items == nil {
		items = []store.FeedItem{}
	}
	unread, alerts := a.st.CountFeed(f.Project)
	writeJSON(w, 200, map[string]any{"items": items, "next": next, "unread": unread, "open_alerts": alerts})
	return nil
}

func (a *API) patchFeed(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Read      *bool `json:"read"`
		Pinned    *bool `json:"pinned"`
		Dismissed *bool `json:"dismissed"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Read == nil && req.Pinned == nil && req.Dismissed == nil {
		return errors.New("nothing to change: send read, pinned or dismissed")
	}
	it, err := a.st.PatchFeed(r.PathValue("id"), req.Read, req.Pinned, req.Dismissed)
	if err != nil {
		return err
	}
	a.e.FeedChanged(it.ProjectID, "feed", map[string]any{"item": it})
	writeJSON(w, 200, it)
	return nil
}

func (a *API) readAllFeed(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Project string `json:"project"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	changed, err := a.st.ReadAllFeed(req.Project)
	if err != nil {
		return err
	}
	if changed > 0 {
		a.e.FeedChanged(req.Project, "feed", map[string]any{"read_all": true, "project": req.Project})
	}
	writeJSON(w, 200, map[string]int{"changed": changed})
	return nil
}
