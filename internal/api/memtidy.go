package api

import (
	"net/http"
)

// memoryTidyRoutes: a project's memory tidy (its timetable and model, starting one now)
// and undoing memory changes (a tidy's, from its line in the main chat).
func (a *API) memoryTidyRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/v1/projects/{id}/memory-tidy", func(w http.ResponseWriter, r *http.Request) error {
		s, err := a.e.MemoryTidySettings(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, s)
		return nil
	})
	h("PUT /api/v1/projects/{id}/memory-tidy", func(w http.ResponseWriter, r *http.Request) error {
		var req struct { // either may be left out
			Schedule *string `json:"schedule"`
			Model    *string `json:"model"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.SetMemoryTidySettings(r.PathValue("id"), req.Schedule, req.Model))
	})
	h("POST /api/v1/projects/{id}/memory-tidy", func(w http.ResponseWriter, r *http.Request) error {
		t, err := a.e.StartMemoryTidy(r.PathValue("id"), "manual")
		if err != nil {
			return err
		}
		writeJSON(w, 201, t)
		return nil
	})
	// undo memory commits (newest first) with a new commit: {"commit": sha} or {"commits": [...]}
	h("POST /api/v1/projects/{id}/memory/revert", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Commit  string   `json:"commit"`
			Commits []string `json:"commits"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Commit != "" {
			req.Commits = append([]string{req.Commit}, req.Commits...)
		}
		after, err := a.e.MemoryRevert(r.PathValue("id"), req.Commits)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]string{"commit": after})
		return nil
	})
}
