package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// WorkflowView: a definition with what keeps it from running.
type WorkflowView struct {
	store.Workflow
	Problems []wfProblem `json:"problems"`
}

func (e *Engine) workflowView(w *store.Workflow) WorkflowView {
	v := WorkflowView{Workflow: *w, Problems: []wfProblem{}}
	if ps, err := e.ValidateWorkflow(w.Graph); err != nil {
		v.Problems = []wfProblem{{Message: err.Error()}}
	} else if ps != nil {
		v.Problems = ps
	}
	return v
}

func (e *Engine) Workflows(projectID string) ([]WorkflowView, error) {
	ws, err := e.st.Workflows(projectID)
	if err != nil {
		return nil, err
	}
	out := []WorkflowView{}
	for i := range ws {
		out = append(out, e.workflowView(&ws[i]))
	}
	return out, nil
}

func (e *Engine) WorkflowDef(id string) (*WorkflowView, error) {
	w, err := e.st.Workflow(id)
	if err != nil {
		return nil, err
	}
	v := e.workflowView(w)
	return &v, nil
}

// SaveWorkflow creates (no ID) or saves a new rev of a definition. A graph with problems is
// kept (an editor saves drafts); only a run refuses it. baseRev > 0: the rev it was read at.
func (e *Engine) SaveWorkflow(w *store.Workflow, baseRev int) (*WorkflowView, error) {
	if strings.TrimSpace(w.Name) == "" {
		return nil, errors.New("give the workflow a name")
	}
	if w.ID != "" {
		cur, err := e.st.Workflow(w.ID)
		if err != nil {
			return nil, err
		}
		w.ProjectID = cur.ProjectID // (a definition stays in its project)
	}
	if _, err := e.st.Project(w.ProjectID); err != nil {
		return nil, err
	}
	if len(w.Graph) == 0 {
		w.Graph = json.RawMessage(`{"blocks":[],"edges":[]}`)
	}
	g, err := parseGraph(w.Graph)
	if err != nil {
		return nil, err
	}
	if len(g.Blocks) > 200 || len(g.Edges) > 600 {
		return nil, errors.New("a workflow holds at most 200 blocks and 600 edges")
	}
	w.Name = strings.TrimSpace(w.Name)
	w.Slug = workflowSlug(w.Name)
	if w.Slug == "" {
		return nil, errNoSlug
	}
	if err := e.st.SaveWorkflow(w, baseRev); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, wfConflict("the workflow changed since you opened it; reload it")
		}
		if errors.Is(err, store.ErrSlugTaken) {
			return nil, fmt.Errorf("the project has a workflow started by $%s already: pick another name", w.Slug)
		}
		return nil, err
	}
	e.Emit(w.ProjectID, "", "workflow", map[string]any{"id": w.ID, "rev": w.Rev, "name": w.Name}, false)
	return e.WorkflowDef(w.ID)
}

func (e *Engine) DeleteWorkflow(id string) error {
	w, err := e.st.Workflow(id)
	if err != nil {
		return err
	}
	if runs, err := e.st.WorkflowRuns([]string{w.ProjectID}, []string{"running", "needs_you"}, 500); err == nil {
		for _, r := range runs {
			if r.WorkflowID == id {
				return errors.New("a run of it is still going: stop it first")
			}
		}
	}
	if err := e.st.DeleteWorkflow(id); err != nil {
		return err
	}
	e.Emit(w.ProjectID, "", "workflow", map[string]any{"id": id, "deleted": true}, false)
	return nil
}

// AddFeatureDevWorkflow: the starter preset in a project, on its default model.
func (e *Engine) AddFeatureDevWorkflow(projectID string) (*WorkflowView, error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return nil, err
	}
	m := p.DefaultModel
	name, have := "Feature dev", e.mustWorkflows(projectID)
	taken := func(w store.Workflow) bool { return w.Slug == workflowSlug(name) }
	for n := 2; n <= 100 && slices.ContainsFunc(have, taken); n++ {
		name = fmt.Sprintf("Feature dev %d", n)
	}
	w := &store.Workflow{ProjectID: projectID, Name: name, Description: "Plan, approve, build and test in a loop, review alongside, verify, then a draft pull request.",
		Graph: featureDevPreset(m, m, m)}
	return e.SaveWorkflow(w, 0)
}

var errNoSlug = errors.New("give the workflow a name with a letter a–z or a digit, so $ can start it")

// workflowSlug: the name as `$` picks it (lower case, dashes).
func workflowSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

// RunView: a run with its steps and open questions.
type RunView struct {
	store.WorkflowRun
	Project   string                   `json:"project"`
	Gen       int                      `json:"gen"`
	Loops     map[string]int           `json:"loops"`
	Graph     json.RawMessage          `json:"graph"`
	Steps     []store.WorkflowStep     `json:"steps"`
	Questions []store.WorkflowQuestion `json:"questions"`
}

func (e *Engine) WorkflowRunView(id string) (*RunView, error) {
	r, err := e.st.WorkflowRun(id)
	if err != nil {
		return nil, err
	}
	return e.runView(r, true)
}

func (e *Engine) runView(r *store.WorkflowRun, full bool) (*RunView, error) {
	v := &RunView{WorkflowRun: *r, Steps: []store.WorkflowStep{}, Questions: []store.WorkflowQuestion{}, Loops: map[string]int{}}
	if p, err := e.st.Project(r.ProjectID); err == nil {
		v.Project = p.Name
	}
	var st wfState
	if json.Unmarshal(r.State, &st) == nil {
		v.Gen = st.Gen
		if st.Loops != nil {
			v.Loops = st.Loops
		}
	}
	steps, err := e.st.WorkflowSteps(r.ID)
	if err != nil {
		return nil, err
	}
	v.Steps = steps
	if qs, err := e.st.WorkflowQuestions(r.ID, true); err == nil {
		v.Questions = qs
	}
	if full {
		if g, err := e.st.WorkflowAt(r.WorkflowID, r.Rev); err == nil {
			v.Graph = g
		}
	}
	return v, nil
}

// WorkflowRuns: a project's runs ("" every project), newest first.
func (e *Engine) WorkflowRuns(projectID string, limit int) ([]RunView, error) {
	var ps []string
	if projectID != "" {
		ps = []string{projectID}
	}
	runs, err := e.st.WorkflowRuns(ps, nil, cmp.Or(limit, 50))
	if err != nil {
		return nil, err
	}
	out := []RunView{}
	for i := range runs {
		if v, err := e.runView(&runs[i], false); err == nil {
			out = append(out, *v)
		}
	}
	return out, nil
}

// ControlRoom: what every project's runs are doing: the live ones with their graphs, the
// questions waiting on the user, and the runs that ended in the last day.
type ControlRoom struct {
	Live      []RunView      `json:"live"`
	Recent    []RunView      `json:"recent"`
	Questions []RoomQuestion `json:"questions"`
	Counts    map[string]int `json:"counts"`
}

// RoomQuestion: an open question with where it's from.
type RoomQuestion struct {
	store.WorkflowQuestion
	Project  string `json:"project"`
	RunName  string `json:"run_name"`
	RunTask  string `json:"run_task"`
	Block    string `json:"block"`
	ThreadID string `json:"thread_id"`
}

func (e *Engine) ControlRoomView() (*ControlRoom, error) {
	cr := &ControlRoom{Live: []RunView{}, Recent: []RunView{}, Questions: []RoomQuestion{}, Counts: map[string]int{}}
	live, err := e.st.WorkflowRuns(nil, []string{"running", "needs_you"}, 200)
	if err != nil {
		return nil, err
	}
	for i := range live {
		v, err := e.runView(&live[i], true)
		if err != nil {
			continue
		}
		cr.Live = append(cr.Live, *v)
		g, _ := parseGraph(v.Graph)
		for _, q := range v.Questions {
			rq := RoomQuestion{WorkflowQuestion: q, Project: v.Project, RunName: v.Name, RunTask: stateLine(v.Task, 120), Block: q.BlockID, ThreadID: v.HostThread}
			if g != nil && g.block(q.BlockID) != nil {
				rq.Block = g.block(q.BlockID).Title
			}
			for _, s := range v.Steps {
				if s.ID == q.StepID && s.ThreadID != "" {
					rq.ThreadID = s.ThreadID
				}
			}
			cr.Questions = append(cr.Questions, rq)
		}
	}
	ended, err := e.st.WorkflowRuns(nil, []string{"done", "failed", "cancelled"}, 50)
	if err != nil {
		return nil, err
	}
	since := time.Now().Add(-24 * time.Hour).UnixMilli()
	gone := map[string]bool{}
	for i := range ended {
		gone[ended[i].ID] = true
		if ended[i].Ended < since {
			continue
		}
		if v, err := e.runView(&ended[i], false); err == nil {
			cr.Recent = append(cr.Recent, *v)
		}
	}
	cr.settle(gone)
	return cr, nil
}

// settle drops from the live runs (and their questions) the ones that ended between the two
// reads, so each run shows once, ended; then counts them.
func (cr *ControlRoom) settle(ended map[string]bool) {
	cr.Live = slices.DeleteFunc(cr.Live, func(v RunView) bool { return ended[v.ID] })
	cr.Questions = slices.DeleteFunc(cr.Questions, func(q RoomQuestion) bool { return ended[q.RunID] })
	for _, v := range append(slices.Clone(cr.Live), cr.Recent...) {
		cr.Counts[v.Status]++
	}
}
