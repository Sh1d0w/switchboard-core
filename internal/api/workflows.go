package api

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func (a *API) workflowRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	// every project's definitions (no project), or one project's, each with its problems
	h("GET /api/v1/workflows", func(w http.ResponseWriter, r *http.Request) error {
		xs, err := a.e.Workflows(r.URL.Query().Get("project"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"workflows": xs})
		return nil
	})
	h("GET /api/v1/workflows/{id}", func(w http.ResponseWriter, r *http.Request) error {
		x, err := a.e.WorkflowDef(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
	type def struct {
		ProjectID   string          `json:"project_id"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Graph       json.RawMessage `json:"graph"`
		Rev         int             `json:"rev"` // the rev it was read at (PUT; 409 when it moved)
		Preset      string          `json:"preset"`
	}
	h("POST /api/v1/workflows", func(w http.ResponseWriter, r *http.Request) error {
		var req def
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Preset == "feature-dev" {
			x, err := a.e.AddFeatureDevWorkflow(req.ProjectID)
			if err != nil {
				return err
			}
			writeJSON(w, 200, x)
			return nil
		}
		x, err := a.e.SaveWorkflow(&store.Workflow{ProjectID: req.ProjectID, Name: req.Name, Description: req.Description, Graph: req.Graph, CreatedBy: "user"}, 0)
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
	h("PUT /api/v1/workflows/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var req def
		if err := decode(r, &req); err != nil {
			return err
		}
		x, err := a.e.SaveWorkflow(&store.Workflow{ID: r.PathValue("id"), Name: req.Name, Description: req.Description, Graph: req.Graph}, req.Rev)
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
	h("DELETE /api/v1/workflows/{id}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.DeleteWorkflow(r.PathValue("id")))
	})
	// a graph's problems, without saving it (the editor checks as you go)
	h("POST /api/v1/workflows/validate", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Graph json.RawMessage `json:"graph"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		ps, err := a.e.ValidateWorkflow(req.Graph)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"problems": nonNil(ps)})
		return nil
	})
	h("POST /api/v1/workflows/{id}/runs", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Task string `json:"task"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		run, err := a.e.StartWorkflowRun(r.PathValue("id"), req.Task, "", "user")
		if err != nil {
			return err
		}
		x, err := a.e.WorkflowRunView(run.ID)
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
	h("GET /api/v1/workflow-runs", func(w http.ResponseWriter, r *http.Request) error {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		xs, err := a.e.WorkflowRuns(r.URL.Query().Get("project"), min(max(limit, 0), 200))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"runs": xs})
		return nil
	})
	// a run with its pinned graph, every step (each pass a step) and its open questions
	h("GET /api/v1/workflow-runs/{id}", func(w http.ResponseWriter, r *http.Request) error {
		x, err := a.e.WorkflowRunView(r.PathValue("id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
	h("POST /api/v1/workflow-runs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.e.CancelWorkflowRun(r.PathValue("id"), "user"))
	})
	// an approval gate or a needs-you question: answer is one of its options, note goes to the
	// block's next pass
	h("POST /api/v1/workflow-questions/{id}/answer", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Answer string `json:"answer"`
			Note   string `json:"note"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		return ok(w, a.e.AnswerWorkflowQuestion(r.PathValue("id"), req.Answer, req.Note, "user"))
	})
	h("GET /api/v1/control-room", func(w http.ResponseWriter, r *http.Request) error {
		x, err := a.e.ControlRoomView()
		if err != nil {
			return err
		}
		writeJSON(w, 200, x)
		return nil
	})
}
