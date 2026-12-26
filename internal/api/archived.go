package api

import "net/http"

// The archived chats and what each still holds (core/archived.go). Deleting them is
// POST /projects/{id}/archive/delete, a project at a time.
func (a *API) archivedRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/archived", func(w http.ResponseWriter, r *http.Request) error {
		v, err := a.e.Archived(r.URL.Query().Get("project"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
}
