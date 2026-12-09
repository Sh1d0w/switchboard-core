package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func (a *API) automationRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	// every project's automations (no project), or one project's, with the server's time zone
	// (automations from before time zones run in it)
	h("GET /api/v1/automations", func(w http.ResponseWriter, r *http.Request) error {
		project := r.URL.Query().Get("project")
		if project != "" {
			if _, err := a.st.Project(project); err != nil {
				return err
			}
		}
		xs, err := a.e.Automations(project)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"automations": xs, "server_tz": core.ServerTZ()})
		return nil
	})
	h("GET /api/v1/automations/{id}", func(w http.ResponseWriter, r *http.Request) error {
		x, err := a.e.Automation(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
	h("POST /api/v1/automations", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			store.Automation
			Resolves string `json:"resolves"` // an agent's proposal this replaces (Review in editor)
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		x := req.Automation
		if err := a.e.CreateAutomation(&x, req.Resolves); err != nil {
			return err
		}
		out, err := a.e.Automation(x.ID)
		if err != nil {
			return err
		}
		writeJSON(w, 201, out)
		return nil
	})
	h("PATCH /api/v1/automations/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			core.AutomationPatch
			IfRev    *int   `json:"if_rev"`
			Resolves string `json:"resolves"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		ifRev := -1
		if req.IfRev != nil {
			ifRev = *req.IfRev
		}
		x, err := a.e.UpdateAutomation(r.PathValue("id"), req.AutomationPatch, ifRev, req.Resolves)
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
	h("DELETE /api/v1/automations/{id}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DeleteAutomation(r.PathValue("id"), "user", ""))
	})
	h("POST /api/v1/automations/{id}/run", func(w http.ResponseWriter, r *http.Request) error {
		t, run, err := a.e.RunAutomation(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"thread": t, "run": run})
		return nil
	})
	h("GET /api/v1/automations/{id}/runs", func(w http.ResponseWriter, r *http.Request) error {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		runs, err := a.e.AutomationRuns(r.PathValue("id"), limit)
		if err != nil {
			return err
		}
		writeJSON(w, 200, runs)
		return nil
	})
	// what the editor shows while a timetable is picked: always 200, with what's wrong as error
	h("POST /api/v1/automations/preview", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Cron   string `json:"cron"`
			OnceAt int64  `json:"once_at"`
			TZ     string `json:"tz"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		next, describe, err := core.PreviewTimetable(req.Cron, req.OnceAt, req.TZ)
		if err != nil {
			writeJSON(w, 200, map[string]string{"error": err.Error()})
			return nil
		}
		writeJSON(w, 200, map[string]any{"next": next, "describe": describe})
		return nil
	})
	// a deleted automation back (the definition its deletion event carried), paused
	h("POST /api/v1/automations/restore", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Definition store.Automation `json:"definition"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Definition.ProjectID == "" {
			return fmt.Errorf("definition.project_id is required")
		}
		x, err := a.e.RestoreAutomation(req.Definition)
		if err != nil {
			return err
		}
		writeJSON(w, 201, x)
		return nil
	})

	// The schedules routes from before automations (older swbctl and apps): the same
	// automations, in the shape they had. Kept for the migration from pre-1.0 builds.
	legacy := func(x store.Automation) map[string]any {
		out := map[string]any{"id": x.ID, "project_id": x.ProjectID, "name": x.Name, "cron": x.Cron, "task": x.Task, "enabled": x.Enabled,
			"last_run": x.LastRun, "last_thread": x.LastThread, "last_error": x.LastError, "created": x.Created}
		if len(x.Next) > 0 {
			out["next"] = x.Next[0]
		}
		return out
	}
	h("GET /api/v1/projects/{id}/schedules", func(w http.ResponseWriter, r *http.Request) error {
		if _, err := a.st.Project(r.PathValue("id")); err != nil {
			return err
		}
		xs, err := a.e.Automations(r.PathValue("id"))
		if err != nil {
			return err
		}
		out := []map[string]any{}
		for _, x := range xs {
			out = append(out, legacy(x))
		}
		writeJSON(w, 200, out)
		return nil
	})
	type legacyReq struct {
		Name    string `json:"name"`
		Cron    string `json:"cron"`
		Task    string `json:"task"`
		Enabled bool   `json:"enabled"`
	}
	h("POST /api/v1/projects/{id}/schedules", func(w http.ResponseWriter, r *http.Request) error {
		var req legacyReq
		if err := decode(r, &req); err != nil {
			return err
		}
		x := store.Automation{ProjectID: r.PathValue("id"), Name: req.Name, Cron: req.Cron, Task: req.Task, Enabled: req.Enabled}
		if err := a.e.CreateAutomation(&x, ""); err != nil {
			return err
		}
		cur, err := a.e.Automation(x.ID)
		if err != nil {
			return err
		}
		writeJSON(w, 201, legacy(*cur))
		return nil
	})
	h("PUT /api/v1/schedules/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var req legacyReq
		if err := decode(r, &req); err != nil {
			return err
		}
		_, err := a.e.UpdateAutomation(r.PathValue("id"), core.AutomationPatch{Name: &req.Name, Cron: &req.Cron, Task: &req.Task, Enabled: &req.Enabled}, -1, "")
		return ok(w, err)
	})
	h("DELETE /api/v1/schedules/{id}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DeleteAutomation(r.PathValue("id"), "user", ""))
	})
	h("POST /api/v1/schedules/{id}/run", func(w http.ResponseWriter, r *http.Request) error {
		t, _, err := a.e.RunAutomation(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, t)
		return nil
	})
}
