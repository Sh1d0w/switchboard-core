package store

import (
	"encoding/json"
	"slices"
	"testing"
)

// The lists looked at are those with an item open, as their writers marshal them; the sweep
// takes coordinators' only.
func TestTodoChats(t *testing.T) {
	s := testStore(t)
	p := &Project{Name: "demo"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	type item struct {
		Content string `json:"content"`
		Status  string `json:"status"`
	}
	chat := func(kind, status string) string {
		th := &Thread{ProjectID: p.ID, Kind: kind}
		if err := s.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal([]item{{"x", status}})
		if err := s.SetTodos(th.ID, raw); err != nil {
			t.Fatal(err)
		}
		return th.ID
	}
	lead, sub := chat("orchestrator", "pending"), chat("sub", "in_progress")
	settle := chat("orchestrator", "completed")
	chat("orchestrator", "cancelled")
	if got, err := s.TodoChats(p.ID, 0); err != nil || len(got) != 2 || !slices.Contains(got, lead) || !slices.Contains(got, sub) {
		t.Errorf("project's: %v %v", got, err)
	}
	if got, err := s.TodoChatsSince(0); err != nil || !slices.Equal(got, []string{lead}) {
		t.Errorf("coordinators': %v %v", got, err)
	}
	if err := s.LinkTodo(settle, "x", "a1"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.TodoChatsSince(0); err != nil || !slices.Equal(got, []string{lead, settle}) {
		t.Errorf("with a link to settle: %v %v", got, err)
	}
}

// A fact keeps when it was first seen; one that no longer holds is forgotten unless it was told.
func TestTodoFacts(t *testing.T) {
	s := testStore(t)
	see := func(at int64, facts ...string) map[string]TodoFact {
		t.Helper()
		got, err := s.SeeTodoFacts("t1", facts, at)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	see(10, "a", "b")
	if err := s.TellTodoFacts("t1", []string{"b"}, 20); err != nil {
		t.Fatal(err)
	}
	if got := see(30, "a", "b"); got["a"] != (TodoFact{Seen: 10}) || got["b"] != (TodoFact{Seen: 10, Told: 20}) {
		t.Errorf("seen again: %+v", got)
	}
	see(40)
	if got := see(50, "a", "b"); got["a"] != (TodoFact{Seen: 50}) || got["b"].Told != 20 {
		t.Errorf("back again: %+v", got)
	}
	if at, err := s.TodoFactsTold("t1"); err != nil || at != 20 {
		t.Errorf("last told %d %v", at, err)
	}
}
