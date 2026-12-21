package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The agents' workflow tools: the coordinator and the user's own chats draft, change and start
// workflows through the editor's own save (SaveWorkflow) and run (StartWorkflowRun). A save is
// a proposal the user approves at the revision the agent read, so an edit made in the editor
// meanwhile is never overwritten: the approval goes stale and the agent reads it again.

const maxPendingWorkflows = 3

const workflowOnlyWhen = " Only when the user asks you to, in their message."

var workflowTools = []ToolDef{
	{"workflow_list", "List this project's workflows: id, name, `$` name, revision, its blocks in order and what keeps it from running.",
		obj(map[string]any{})},
	{"workflow_read", "Read a workflow's definition: its name, description, revision and graph (blocks and edges, as workflow_save takes them), and its problems.",
		obj(map[string]any{"id": str("The workflow's id or `$` name")}, "id")},
	{"workflow_validate", "Check a graph without saving it: the problems that would keep it from running (an empty list: it runs).",
		obj(map[string]any{"graph": map[string]any{"type": "object", "description": "The graph, as workflow_save takes it"}}, "graph")},
	{"workflow_save", "Propose a new workflow or a change to one: the user sees what changes (blocks, edges, fields) and approves or declines it; you get a message with the result. " +
		"graph: {blocks, edges}. A block: {id, kind: start|agent|gate|join|end, title, model, instructions, outcomes: [{id, label, guard: tests_passed|outputs}], " +
		"dod: [headline|outputs|tests_passed|committed], outputs: {headline, slots: [{id, label, kind, required}]}, workspace: write|read-only|none, " +
		"prompt (a gate's question), join: all|any, actions (an end's: pr, report), x, y}. An edge: {id, from, outcome, to, back (a loop back), max (its cap, 1-10)}. " +
		"Instructions may quote earlier blocks with {{from.<block>.<slot|headline|summary>}}. Workflow_read an existing one first and pass its rev." + workflowOnlyWhen,
		obj(map[string]any{
			"id":          str("To change a workflow: its id. Leave out to create one"),
			"rev":         map[string]any{"type": "integer", "description": "The revision you read (workflow_read): the change is saved only if it's still the current one"},
			"name":        str("Its name, with a letter a–z or a digit; `$` picks it by this"),
			"description": str("One line: what it's for"),
			"graph":       map[string]any{"type": "object", "description": "The whole graph (blocks and edges); leave out to keep it"},
			"reason":      str("One line: what the user asked for"),
		}, "reason")},
	{"workflow_start", "Start a run of a workflow on a task, as the user's `$` does: its blocks run in their own chats and the run shows in the Control Room. You're told when it ends." + workflowOnlyWhen,
		obj(map[string]any{"id": str("The workflow's id or `$` name"), "task": str("The run's task, complete: what to build or fix, and where")}, "id", "task")},
}

func init() { allTools = append(allTools, workflowTools...) }

var errNotAskedWorkflow = errors.New("changing or starting workflows needs the user's request in this turn; nothing was done. Ask the user, or tell them what you would set up")

func (e *Engine) workflowTool(t *store.Thread, name string, a map[string]any) (string, error) {
	if !automationToolsFor(t) {
		return "", errors.New("workflows can only be changed from the user's own chats, not by an agent another chat started")
	}
	s := func(k string) string { v, _ := a[k].(string); return strings.TrimSpace(v) }
	switch name {
	case "workflow_list":
		return e.toolWorkflowList(t)
	case "workflow_read":
		w, err := e.workflowByRef(t.ProjectID, s("id"))
		if err != nil {
			return "", err
		}
		v := e.workflowView(w)
		out, _ := json.MarshalIndent(map[string]any{"id": w.ID, "name": w.Name, "slug": w.Slug, "description": w.Description, "rev": w.Rev,
			"graph": w.Graph, "problems": v.Problems}, "", " ")
		return string(out), nil
	case "workflow_validate":
		raw, err := graphArg(a["graph"])
		if err != nil {
			return "", err
		}
		ps, err := e.ValidateWorkflow(raw)
		if err != nil {
			return "", err
		}
		return problemsText(ps), nil
	}
	if !e.st.Grant(t.ID).User {
		return "", errNotAskedWorkflow
	}
	switch name {
	case "workflow_save":
		return e.toolWorkflowSave(t, a, clip(s("reason"), 200))
	case "workflow_start":
		w, err := e.workflowByRef(t.ProjectID, s("id"))
		if err != nil {
			return "", err
		}
		r, err := e.StartWorkflowRun(w.ID, s("task"), t.ID, t.ID)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Started a run of %q (%s): it shows in the Control Room, and you're told when it ends or needs the user.", w.Name, r.ID), nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// workflowByRef: a workflow of the project by id or `$` name.
func (e *Engine) workflowByRef(projectID, ref string) (*store.Workflow, error) {
	ref = strings.TrimPrefix(ref, "$")
	if w, err := e.st.Workflow(ref); err == nil && w.ProjectID == projectID {
		return w, nil
	}
	ws, err := e.st.Workflows(projectID)
	if err != nil {
		return nil, err
	}
	for i := range ws {
		if slug := workflowSlug(ref); slug != "" && ws[i].Slug == slug {
			return &ws[i], nil
		}
	}
	return nil, fmt.Errorf("no workflow %q in this project (workflow_list)", ref)
}

func graphArg(v any) (json.RawMessage, error) {
	if s, ok := v.(string); ok { // (some models send the object as a string)
		v = json.RawMessage(s)
	}
	raw, err := json.Marshal(v)
	if err != nil || v == nil {
		return nil, errors.New("graph must be an object with blocks and edges")
	}
	if _, err := parseGraph(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func problemsText(ps []wfProblem) string {
	if len(ps) == 0 {
		return "No problems: it can run."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d problem(s) keep it from running:\n", len(ps))
	for _, p := range ps {
		where := cmp.Or(p.Block, p.Edge)
		if where != "" {
			where = " (" + where + ")"
		}
		fmt.Fprintf(&b, "- %s%s\n", p.Message, where)
	}
	return b.String()
}

func (e *Engine) toolWorkflowList(t *store.Thread) (string, error) {
	ws, err := e.Workflows(t.ProjectID)
	if err != nil {
		return "", err
	}
	if len(ws) == 0 {
		return "No workflows in this project yet.", nil
	}
	var parts []string
	for _, w := range ws {
		g, _ := parseGraph(w.Graph)
		var blocks []string
		if g != nil {
			for _, b := range g.Blocks {
				blocks = append(blocks, b.Title)
			}
		}
		state := "runs"
		if len(w.Problems) > 0 {
			state = fmt.Sprintf("%d problem(s): %s", len(w.Problems), w.Problems[0].Message)
		}
		parts = append(parts, fmt.Sprintf("%s %q ($%s) rev %d — %s\n  blocks: %s", w.ID, w.Name, w.Slug, w.Rev, state, strings.Join(blocks, ", ")))
	}
	return strings.Join(parts, "\n"), nil
}

// toolWorkflowSave: the agent's proposal, with what it changes, for the user to approve.
func (e *Engine) toolWorkflowSave(t *store.Thread, a map[string]any, reason string) (string, error) {
	if reason == "" {
		return "", errors.New("reason is required: say what the user asked for")
	}
	if n := e.st.PendingInbox(t.ID, "workflow_save"); n >= maxPendingWorkflows {
		return "", fmt.Errorf("you already have %d workflow proposals waiting for the user; wait for their answers first", n)
	}
	id, _ := a["id"].(string)
	var cur *store.Workflow
	x := store.Workflow{ProjectID: t.ProjectID}
	if id = strings.TrimSpace(id); id != "" {
		c, err := e.workflowByRef(t.ProjectID, id)
		if err != nil {
			return "", err
		}
		rev, _ := a["rev"].(float64)
		if int(rev) != c.Rev {
			return "", fmt.Errorf("%q is at revision %d, not %v: read it again (workflow_read) and propose your change on that (nothing was proposed)", c.Name, c.Rev, a["rev"])
		}
		cur, x = c, *c
	}
	if v, ok := a["name"].(string); ok && strings.TrimSpace(v) != "" {
		x.Name = strings.TrimSpace(v)
	}
	if v, ok := a["description"].(string); ok {
		x.Description = strings.TrimSpace(v)
	}
	if v, ok := a["graph"]; ok && v != nil {
		raw, err := graphArg(v)
		if err != nil {
			return "", fmt.Errorf("%v (nothing was proposed)", err)
		}
		x.Graph = raw
	}
	if x.Name == "" {
		return "", errors.New("give the workflow a name (nothing was proposed)")
	}
	if len(x.Graph) == 0 {
		return "", errors.New("give the workflow its graph (nothing was proposed)")
	}
	slug := workflowSlug(x.Name)
	if slug == "" {
		return "", fmt.Errorf("%v (nothing was proposed)", errNoSlug)
	}
	for _, w := range e.mustWorkflows(t.ProjectID) {
		if (cur == nil || slug != cur.Slug) && w.Slug == slug && (cur == nil || w.ID != cur.ID) {
			return "", fmt.Errorf("the project has a workflow named %q already: pick another name, or change that one (nothing was proposed)", w.Name)
		}
	}
	ps, err := e.ValidateWorkflow(x.Graph)
	if err != nil {
		return "", fmt.Errorf("%v (nothing was proposed)", err)
	}
	var before *store.Workflow
	op, rev := "create", 0
	if cur != nil {
		op, rev, before = "edit", cur.Rev, cur
	}
	changes := workflowChanges(before, &x)
	if cur != nil && len(changes) == 0 {
		return "The workflow " + cur.Name + " already is exactly that; nothing to change.", nil
	}
	proj, _ := e.st.Project(t.ProjectID)
	projName := ""
	if proj != nil {
		projName = proj.Name
	}
	def, _ := json.Marshal(map[string]any{"name": x.Name, "description": x.Description, "graph": x.Graph})
	if ps == nil {
		ps = []wfProblem{}
	}
	body, _ := json.Marshal(map[string]any{"action": "workflow_save", "op": op, "name": x.Name, "project": projName, "project_id": t.ProjectID,
		"workflow_id": x.ID, "rev": strconv.Itoa(rev), "payload": string(def), "changes": strings.Join(changes, "\n"), "reason": reason, "problems": ps})
	it := &store.InboxItem{ProjectID: t.ProjectID, ThreadID: t.ID, Kind: "approval", Body: string(body)}
	if err := e.st.PutInbox(it); err != nil {
		return "", err
	}
	ev := map[string]any{"id": it.ID, "action": "workflow_save", "op": op, "workflow_id": x.ID, "rev": rev, "project_id": t.ProjectID,
		"project_name": projName, "name": x.Name, "description": x.Description, "graph": x.Graph, "before": before, "changes": changes,
		"problems": ps, "reason": reason}
	e.Emit(t.ProjectID, t.ID, "approval", ev, false)
	note := ""
	if len(ps) > 0 {
		note = " It has problems that keep it from running until they're fixed:\n" + problemsText(ps)
	}
	return fmt.Sprintf("Asked the user to approve %s %q (%s), changing:\n- %s\nYou'll get a message with their answer; carry on meanwhile.%s",
		map[string]string{"create": "the new workflow", "edit": "this change to"}[op], x.Name, it.ID, strings.Join(changes, "\n- "), note), nil
}

func (e *Engine) mustWorkflows(projectID string) []store.Workflow {
	ws, _ := e.st.Workflows(projectID)
	return ws
}

// workflowChanges: what a proposal changes, a line each (block and edge level).
func workflowChanges(before, after *store.Workflow) []string {
	out := []string{}
	if before == nil {
		g, _ := parseGraph(after.Graph)
		n, m := 0, 0
		if g != nil {
			n, m = len(g.Blocks), len(g.Edges)
		}
		return append(out, fmt.Sprintf("new workflow %q: %d blocks, %d edges", after.Name, n, m))
	}
	if before.Name != after.Name {
		out = append(out, fmt.Sprintf("name: %q → %q", before.Name, after.Name))
	}
	if before.Description != after.Description {
		out = append(out, "description")
	}
	g0, _ := parseGraph(before.Graph)
	g1, _ := parseGraph(after.Graph)
	if g0 == nil || g1 == nil {
		return out
	}
	title := func(g *wfGraph, id string) string {
		if b := g.block(id); b != nil && b.Title != "" {
			return b.Title
		}
		return id
	}
	for _, b := range g1.Blocks {
		old := g0.block(b.ID)
		if old == nil {
			out = append(out, fmt.Sprintf("added block %s (%s)", title(g1, b.ID), b.Kind))
			continue
		}
		if f := blockFieldChanges(old, &b); len(f) > 0 {
			out = append(out, fmt.Sprintf("changed block %s: %s", title(g1, b.ID), strings.Join(f, ", ")))
		}
	}
	for _, b := range g0.Blocks {
		if g1.block(b.ID) == nil {
			out = append(out, "removed block "+title(g0, b.ID))
		}
	}
	edge := func(g *wfGraph, x wfEdge) string {
		s := fmt.Sprintf("%s —%s→ %s", title(g, x.From), x.Outcome, title(g, x.To))
		if x.Back {
			s += fmt.Sprintf(" (loop back, at most %d)", cmp.Or(x.Max, defaultLoopCap))
		}
		return s
	}
	key := func(x wfEdge) string { return x.From + "\x00" + x.Outcome + "\x00" + x.To }
	have := map[string]wfEdge{}
	for _, x := range g0.Edges {
		have[key(x)] = x
	}
	for _, x := range g1.Edges {
		old, ok := have[key(x)]
		switch {
		case !ok:
			out = append(out, "added edge "+edge(g1, x))
		case old.Back != x.Back || cmp.Or(old.Max, defaultLoopCap) != cmp.Or(x.Max, defaultLoopCap):
			out = append(out, "changed edge "+edge(g1, x))
		}
		delete(have, key(x))
	}
	for _, x := range g0.Edges {
		if _, ok := have[key(x)]; ok {
			out = append(out, "removed edge "+edge(g0, x))
		}
	}
	return out
}

func blockFieldChanges(a, b *wfBlock) []string {
	var out []string
	add := func(name string, differ bool) {
		if differ {
			out = append(out, name)
		}
	}
	add("kind", a.Kind != b.Kind)
	add("title", a.Title != b.Title)
	add("model", a.Model != b.Model)
	add("instructions", a.Instructions != b.Instructions)
	add("outcomes", !reflect.DeepEqual(a.Outcomes, b.Outcomes))
	add("done checks", !slices.Equal(a.DoD, b.DoD))
	add("outputs", !reflect.DeepEqual(a.Outputs, b.Outputs))
	add("workspace", a.Workspace != b.Workspace)
	add("tools", !slices.Equal(a.Tools, b.Tools))
	add("join", a.Join != b.Join)
	add("question", a.Prompt != b.Prompt)
	add("actions", !slices.Equal(a.Actions, b.Actions))
	return out
}

// resolveWorkflowApproval saves exactly the proposal through the editor's save, at the revision
// the agent read; the agent is told either way.
func (e *Engine) resolveWorkflowApproval(it *store.InboxItem, approved bool, a map[string]string) {
	outcome, msg, id := "declined", fmt.Sprintf("[The user declined the workflow %q]", a["name"]), a["workflow_id"]
	if approved {
		var def struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Graph       json.RawMessage `json:"graph"`
		}
		rev, _ := strconv.Atoi(a["rev"])
		w := &store.Workflow{ID: id, ProjectID: a["project_id"], CreatedBy: it.ThreadID}
		err := json.Unmarshal([]byte(a["payload"]), &def)
		if err == nil {
			w.Name, w.Description, w.Graph = def.Name, def.Description, def.Graph
			_, err = e.SaveWorkflow(w, rev)
		}
		switch {
		case err == nil:
			outcome, id = "saved", w.ID
			msg = fmt.Sprintf("[Approved by the user and saved: workflow %q (%s), rev %d; `$%s` starts it]", w.Name, w.ID, w.Rev, w.Slug)
		case errors.Is(err, store.ErrConflict):
			outcome, msg = "stale", fmt.Sprintf(notSaved+"the workflow %q changed since you read it (someone edited it): read it again and propose your change on that", a["name"])
		default:
			outcome, msg = "failed", fmt.Sprintf(notSaved+"%v", err)
		}
	}
	e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": approved, "action": "workflow_save",
		"workflow_id": id, "outcome": outcome, "message": forUser(msg)}, false)
	e.tellOutcome(it.ThreadID, msg, "", false)
}
