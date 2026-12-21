package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestWorkflowStore(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := &Workflow{ProjectID: "p1", Name: "Feature dev", Slug: "feature-dev", Graph: json.RawMessage(`{"blocks":[]}`)}
	if err := s.SaveWorkflow(w, 0); err != nil || w.Rev != 1 {
		t.Fatalf("create: %v rev %d", err, w.Rev)
	}
	w.Graph = json.RawMessage(`{"blocks":[{"id":"a"}]}`)
	if err := s.SaveWorkflow(w, 1); err != nil || w.Rev != 2 {
		t.Fatalf("save: %v rev %d", err, w.Rev)
	}
	if err := s.SaveWorkflow(w, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale save: %v", err)
	}
	if g, err := s.WorkflowAt(w.ID, 1); err != nil || string(g) != `{"blocks":[]}` {
		t.Fatalf("rev 1: %s %v", g, err)
	}
	r := &WorkflowRun{WorkflowID: w.ID, Rev: 1, ProjectID: "p1", Status: "running"}
	if err := s.CreateWorkflowRun(r); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteWorkflow(w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkflowAt(w.ID, 1); err != nil {
		t.Fatalf("a run's pinned rev goes with the definition: %v", err)
	}
	if _, err := s.WorkflowAt(w.ID, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unpinned rev stays: %v", err)
	}
	x := &WorkflowStep{RunID: r.ID, BlockID: "a", Generation: 0, Pass: 1, Status: "running", ThreadID: "t9"}
	if err := s.PutWorkflowStep(x); err != nil {
		t.Fatal(err)
	}
	if got, err := s.WorkflowStepByThread("t9"); err != nil || got.ID != x.ID || string(got.Outputs) != "[]" {
		t.Fatalf("by thread: %+v %v", got, err)
	}
	q := &WorkflowQuestion{RunID: r.ID, BlockID: "gate", Kind: "gate", Prompt: "Approve?"}
	if err := s.PutWorkflowQuestion(q); err != nil {
		t.Fatal(err)
	}
	if open, _ := s.WorkflowQuestions("", true); len(open) != 1 {
		t.Fatalf("open: %d", len(open))
	}
	if ok, _ := s.AnswerWorkflowQuestion(q.ID, "approve", "", "user"); !ok {
		t.Fatal("first answer refused")
	}
	if ok, _ := s.AnswerWorkflowQuestion(q.ID, "reject", "", "user"); ok {
		t.Fatal("second answer taken")
	}
	if done, err := s.WorkflowEvent(r.ID, "end", "end:pr", nil); done || err != nil {
		t.Fatalf("first event: %v %v", done, err)
	}
	if done, err := s.WorkflowEvent(r.ID, "end", "end:pr", nil); !done || err != nil {
		t.Fatalf("replayed event: %v %v", done, err)
	}
	if runs, _ := s.WorkflowRuns([]string{"p1"}, []string{"running"}, 0); len(runs) != 1 {
		t.Fatalf("runs: %d", len(runs))
	}
}
