package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestControlRoomShowsAnEndedRunOnce(t *testing.T) {
	run := func(id, status string) RunView {
		return RunView{WorkflowRun: store.WorkflowRun{ID: id, Status: status}}
	}
	cr := &ControlRoom{Live: []RunView{run("a", "needs_you"), run("b", "running")}, Recent: []RunView{run("a", "done")},
		Questions: []RoomQuestion{{WorkflowQuestion: store.WorkflowQuestion{RunID: "a"}}, {WorkflowQuestion: store.WorkflowQuestion{RunID: "b"}}}, Counts: map[string]int{}}
	cr.settle(map[string]bool{"a": true})
	if len(cr.Live) != 1 || cr.Live[0].ID != "b" || len(cr.Questions) != 1 || cr.Questions[0].RunID != "b" {
		t.Fatalf("live %+v questions %+v", cr.Live, cr.Questions)
	}
	if cr.Counts["running"] != 1 || cr.Counts["done"] != 1 || cr.Counts["needs_you"] != 0 {
		t.Fatalf("counts %v", cr.Counts)
	}
}

func TestWorkflowSlugsAreUniqueInAProject(t *testing.T) {
	h := newWfHarness(t)
	g := featureDevPreset(h.model, h.model, h.model)
	a, err := h.e.SaveWorkflow(&store.Workflow{ProjectID: h.p.ID, Name: "Bug fix", Graph: g}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.e.SaveWorkflow(&store.Workflow{ProjectID: h.p.ID, Name: "bug  FIX!", Graph: g}, 0)
	if err == nil || errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "$bug-fix") {
		t.Fatalf("a second $bug-fix: %v", err)
	}
	b, err := h.e.SaveWorkflow(&store.Workflow{ProjectID: h.p.ID, Name: "Triage", Graph: g}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.SaveWorkflow(&store.Workflow{ID: b.ID, Name: "Bug fix", Graph: g}, b.Rev); err == nil {
		t.Fatal("renamed onto another workflow's slug")
	}
	if _, err := h.e.SaveWorkflow(&store.Workflow{ID: a.ID, Name: "Bug Fix", Graph: g}, a.Rev); err != nil {
		t.Fatalf("its own slug refused: %v", err)
	}
	for _, name := range []string{"Сборка", "!!!"} {
		if w, err := h.e.SaveWorkflow(&store.Workflow{ProjectID: h.p.ID, Name: name, Graph: g}, 0); !errors.Is(err, errNoSlug) {
			t.Fatalf("a name without a-z or 0-9 (%q): %+v %v", name, w, err)
		}
	}
	if _, err := h.e.SaveWorkflow(&store.Workflow{ID: b.ID, Name: "Сборка", Graph: g}, b.Rev); !errors.Is(err, errNoSlug) {
		t.Fatalf("renamed to a name without a-z: %v", err)
	}
	if w, err := h.e.SaveWorkflow(&store.Workflow{ProjectID: h.p.ID, Name: "Сборка 2", Graph: g}, 0); err != nil || w.Slug != "2" {
		t.Fatalf("a digit makes a slug: %+v %v", w, err)
	}
	// an older database's duplicate: the coordinator may propose an edit that keeps its name
	db, err := sql.Open("sqlite", filepath.Join(h.e.cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO workflows(id,project_id,name,slug,description,rev,graph,created_by,created,updated) VALUES('wf_dup',?,'Bug fix','bug-fix','',1,?,'user',1,1)`, h.p.ID, string(g)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO workflows(id,project_id,name,slug,description,rev,graph,created_by,created,updated) VALUES('wf_noslug',?,'Деплой','','',1,?,'user',1,1)`, h.p.ID, string(g)); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"!!!", "Деплой", "$"} {
		if w, err := h.e.workflowByRef(h.p.ID, ref); err == nil {
			t.Fatalf("%q found %s by its empty slug", ref, w.ID)
		}
	}
	main, err := h.e.MainThread(h.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	turn(t, h.e, main, "user", "user")
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"id": "wf_dup", "rev": 1, "description": "kept", "reason": "r"}); err != nil {
		t.Fatalf("an older duplicate's edit refused: %v", err)
	}
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"id": b.ID, "rev": b.Rev, "name": "Bug fix", "reason": "r"}); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatal("proposed a rename onto another workflow's slug")
	}
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"name": "Сборка", "graph": json.RawMessage(g), "reason": "r"}); err == nil || !strings.Contains(err.Error(), "a letter a–z") {
		t.Fatalf("proposed a name without a-z: %v", err)
	}
	for _, want := range []string{"Feature dev", "Feature dev 2"} {
		if w, err := h.e.AddFeatureDevWorkflow(h.p.ID); err != nil || w.Name != want {
			t.Fatalf("preset: %+v %v, want %q", w, err, want)
		}
	}
}

// A proposal's inbox entry carries its problems (as the card reads them), and approving it
// still saves it; a failure reaches the card without the agent's prefix.
func TestWorkflowProposalProblemsAndOutcome(t *testing.T) {
	h := newWfHarness(t)
	main, err := h.e.MainThread(h.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	turn(t, h.e, main, "user", "user")
	bad := map[string]any{"blocks": []any{map[string]any{"id": "s", "kind": "start", "title": "Start"}}, "edges": []any{}}
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"name": "Half done", "graph": bad, "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	its, _ := h.e.st.Inbox(true)
	var body struct {
		Problems []struct{ Message string } `json:"problems"`
	}
	if len(its) == 0 || json.Unmarshal([]byte(its[0].Body), &body) != nil || len(body.Problems) == 0 || body.Problems[0].Message == "" {
		t.Fatalf("no problems in the inbox body: %+v", its)
	}
	sub := h.e.hub.Subscribe("")
	defer h.e.hub.Unsubscribe(sub)
	approveNewest(t, h.e, main.ID)
	if ws, _ := h.e.Workflows(h.p.ID); len(ws) != 1 || len(ws[0].Problems) == 0 {
		t.Fatalf("not saved as a draft: %+v", ws)
	}

	// the same name taken meanwhile: approved, but not saved
	if _, err := tool(t, h.e, main, "workflow_save", map[string]any{"name": "Other", "graph": bad, "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.SaveWorkflow(&store.Workflow{ProjectID: h.p.ID, Name: "Other", Graph: json.RawMessage(featureDevPreset(h.model, h.model, h.model))}, 0); err != nil {
		t.Fatal(err)
	}
	approveNewest(t, h.e, main.ID)
	var msgs []string
	for done := false; !done; {
		select {
		case ev := <-sub.C:
			if ev.Type == "approval_resolved" {
				var p map[string]any
				_ = json.Unmarshal(ev.Payload, &p)
				if p["outcome"] == "failed" {
					msgs = append(msgs, p["message"].(string))
				}
			}
		case <-time.After(200 * time.Millisecond):
			done = true
		}
	}
	if len(msgs) != 1 || strings.HasPrefix(msgs[0], "[") || !strings.Contains(msgs[0], "$other") {
		t.Fatalf("failure messages %q", msgs)
	}
	ms, _ := h.e.st.TakeMail(main.ID, 50, true)
	if len(ms) == 0 || !strings.Contains(ms[len(ms)-1].Body, "[Approved by the user, but not saved]") {
		t.Fatalf("the agent wasn't told: %+v", ms)
	}
}
