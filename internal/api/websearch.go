package api

import (
	"context"
	"net/http"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// webSearchRoutes: Settings → Web search. The token of the user's own instance is
// write-only: it's never sent back, only whether one is set.
func (a *API) webSearchRoutes(h func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error)) {
	h("GET /api/v1/websearch", func(w http.ResponseWriter, r *http.Request) error {
		writeJSON(w, 200, a.e.WebSearchStatus(r.Context()))
		return nil
	})
	h("PUT /api/v1/websearch", func(w http.ResponseWriter, r *http.Request) error {
		var req core.WebSearchSettings
		if err := decode(r, &req); err != nil {
			return err
		}
		if err := a.e.SetWebSearch(req); err != nil {
			return err
		}
		writeJSON(w, 200, a.e.WebSearchStatus(r.Context()))
		return nil
	})
	// a search from the settings: {"query", "category"?, "time_range"?, "site"?, "limit"?}
	h("POST /api/v1/websearch/test", func(w http.ResponseWriter, r *http.Request) error {
		var req map[string]any
		if err := decode(r, &req); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		out, err := a.e.TryWebSearch(ctx, req)
		if err != nil {
			return err
		}
		writeJSON(w, 200, out)
		return nil
	})
	// recreate the built-in instance; with {"update": true}, download the pinned image again
	h("POST /api/v1/websearch/restart", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Update bool `json:"update"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 12*time.Minute)
		defer cancel()
		if err := a.e.RestartWebSearch(ctx, req.Update); err != nil {
			return err
		}
		writeJSON(w, 200, a.e.WebSearchStatus(r.Context()))
		return nil
	})
}
