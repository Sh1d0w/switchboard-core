package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The coordinator drafts a workflow, the user approves it, the editor's API reads it, and it
// starts like an editor-made one; an edit the user makes meanwhile turns its next proposal stale.
func TestCoordinatorDraftsEditsAndStartsWorkflow(t *testing.T) {
	h := newWfHarness(t)
	main, err := h.e.MainThread(h.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"name": "Bug fix", "graph": json.RawMessage(featureDevPreset(h.model, h.model, h.model)), "reason": "r"}); err == nil {
		t.Fatal("saved without the user's request")
	}
	turn(t, h.e, main, "user", "user")
	var g map[string]any
	_ = json.Unmarshal(featureDevPreset(h.model, h.model, h.model), &g)
	bad := map[string]any{"blocks": []any{map[string]any{"id": "s", "kind": "start", "title": "Start"}}, "edges": []any{}}
	if out, err := tool(t, h.e, main, "workflow_validate", map[string]any{"graph": bad}); err != nil || !strings.Contains(out, "problem") {
		t.Fatalf("validate: %q %v", out, err)
	}
	out, err := tool(t, h.e, main, "workflow_save", map[string]any{"name": "Bug fix", "description": "Fix, test, verify", "graph": g, "reason": "the user asked"})
	if err != nil || !strings.Contains(out, "new workflow \"Bug fix\"") {
		t.Fatalf("propose: %q %v", out, err)
	}
	if ws, _ := h.e.Workflows(h.p.ID); len(ws) != 0 {
		t.Fatal("saved before the user approved")
	}
	approveNewest(t, h.e, main.ID)
	ws, _ := h.e.Workflows(h.p.ID)
	if len(ws) != 1 || ws[0].Name != "Bug fix" || ws[0].CreatedBy != main.ID || len(ws[0].Problems) != 0 {
		t.Fatalf("the editor doesn't see it: %+v", ws)
	}
	w := ws[0]

	// an edit: the implementer's instructions and a higher loop cap; the summary names them
	for _, b := range g["blocks"].([]any) {
		if m := b.(map[string]any); m["id"] == "implementer" {
			m["instructions"] = "Fix the bug the task names, with a regression test."
		}
	}
	for _, x := range g["edges"].([]any) {
		if m := x.(map[string]any); m["back"] == true {
			m["max"] = 5
		}
	}
	read, _ := tool(t, h.e, main, "workflow_read", map[string]any{"id": "$bug-fix"})
	if !strings.Contains(read, `"rev": 1`) {
		t.Fatalf("read: %s", read)
	}
	out, err = tool(t, h.e, main, "workflow_save", map[string]any{"id": w.ID, "rev": 1, "graph": g, "reason": "more loops"})
	if err != nil || !strings.Contains(out, "changed block Implementer: instructions") || !strings.Contains(out, "changed edge") {
		t.Fatalf("edit summary: %q %v", out, err)
	}
	// the user saves in the editor before approving: the proposal mustn't overwrite that
	ed := w.Workflow
	ed.Description = "edited by hand"
	if _, err := h.e.SaveWorkflow(&ed, 1); err != nil {
		t.Fatal(err)
	}
	approveNewest(t, h.e, main.ID)
	if cur, _ := h.e.WorkflowDef(w.ID); cur.Rev != 2 || cur.Description != "edited by hand" {
		t.Fatalf("a stale proposal overwrote the user's edit: rev %d %q", cur.Rev, cur.Description)
	}
	ms, _ := h.e.st.TakeMail(main.ID, 50, true)
	if len(ms) == 0 || !strings.Contains(ms[len(ms)-1].Body, "changed since you read it") {
		t.Fatalf("the agent wasn't told it was stale: %+v", ms)
	}
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"id": w.ID, "rev": 1, "graph": g, "reason": "more loops"}); err == nil {
		t.Fatal("a proposal on an old rev was taken")
	}
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"id": w.ID, "rev": 2, "graph": g, "reason": "more loops"}); err != nil {
		t.Fatal(err)
	}
	approveNewest(t, h.e, main.ID)
	cur, _ := h.e.WorkflowDef(w.ID)
	if cur.Rev != 3 || !strings.Contains(string(cur.Graph), "regression test") || cur.Description != "edited by hand" {
		t.Fatalf("edit not saved: rev %d", cur.Rev)
	}

	turn(t, h.e, main, "user", "user")
	if out, err := tool(t, h.e, main, "workflow_start", map[string]any{"id": "$bug-fix", "task": "Fix the crash on empty input"}); err != nil || !strings.Contains(out, "Started a run") {
		t.Fatalf("start: %q %v", out, err)
	}
	if p := h.prompt(h.launched("planner", 1)); !strings.Contains(p, "Fix the crash on empty input") {
		t.Fatalf("the run didn't start like an editor-made one:\n%s", p)
	}
}

func TestWorkflowToolsOnlyInUsersChats(t *testing.T) {
	h := newWfHarness(t)
	main, _ := h.e.MainThread(h.p.ID)
	helper := &store.Thread{ID: store.NewID("t"), ProjectID: h.p.ID, ParentID: main.ID, Kind: "sub", Role: "agent", ModelID: h.model}
	if err := h.e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"workflow_list", "workflow_save", "workflow_start"} {
		if !hasTool(h.e, main, name) || hasTool(h.e, helper, name) {
			t.Fatalf("%s: main %v, agent %v", name, hasTool(h.e, main, name), hasTool(h.e, helper, name))
		}
	}
}
