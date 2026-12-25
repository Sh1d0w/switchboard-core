package store

import (
	"encoding/json"
	"testing"
)

func workThread(t *testing.T, s *Store, projectID, parent string) *Thread {
	t.Helper()
	th := &Thread{ProjectID: projectID, ParentID: parent, Kind: "sub", Title: "x"}
	if err := s.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return th
}

func workEvent(t *testing.T, s *Store, th *Thread, typ string, payload any) int64 {
	t.Helper()
	b, _ := json.Marshal(payload)
	ev := &Event{ProjectID: th.ProjectID, ThreadID: th.ID, Type: typ, Payload: b}
	if err := s.AppendEvent(ev); err != nil {
		t.Fatal(err)
	}
	return ev.ID
}

// A read mark only moves forward, never past what exists, and only for the project's own chats;
// it goes with its chat, and with its project.
func TestWorkMarks(t *testing.T) {
	s := openTest(t)
	p := &Project{Name: "p"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	a, b := workThread(t, s, p.ID, ""), workThread(t, s, p.ID, "")
	first := workEvent(t, s, a, "status", map[string]string{})
	last := workEvent(t, s, a, "status", map[string]string{})
	mark := func(project, id string, ev int64) int {
		t.Helper()
		n, err := s.MarkWorkSeen(project, map[string]int64{id: ev})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	at := func(id string) int64 {
		t.Helper()
		m, _, err := s.WorkMarks(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return m[id].Event
	}
	if n := mark(p.ID, a.ID, first); n != 1 || at(a.ID) != first {
		t.Fatalf("first mark: changed %d, at %d, want 1 at %d", n, at(a.ID), first)
	}
	if mark(p.ID, a.ID, last+100); at(a.ID) != last {
		t.Errorf("a mark past the newest event = %d, want %d: later news would be swallowed", at(a.ID), last)
	}
	if n := mark(p.ID, a.ID, first); n != 0 || at(a.ID) != last {
		t.Errorf("an older mark changed %d, at %d, want it ignored", n, at(a.ID))
	}
	if n := mark("another", b.ID, last); n != 0 || at(b.ID) != 0 {
		t.Errorf("another project's request marked this one's chat")
	}
	mark(p.ID, b.ID, last)
	if _, err := s.DeleteThreads([]string{a.ID}); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.WorkMarks(p.ID); len(m) != 1 || m[b.ID].Event != last {
		t.Errorf("marks after deleting a chat = %v, want the other's only", m)
	}
	if _, err := s.DeleteProject(p.ID); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.WorkMarks(p.ID); len(m) != 0 {
		t.Errorf("marks after deleting the project = %v", m)
	}
}

// A server that gets Work cards with an upgrade starts from its newest event, once.
func TestWorkBaseline(t *testing.T) {
	s := openTest(t)
	th := workThread(t, s, "p", "")
	last := workEvent(t, s, th, "status", map[string]string{})
	if _, err := s.db.Exec(`DELETE FROM settings WHERE key=?`, workBaselineKey); err != nil { // (as before the upgrade)
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.db.Exec(workSchema); err != nil {
			t.Fatal(err)
		}
		if _, base, err := s.WorkMarks("p"); err != nil || base != last {
			t.Fatalf("baseline = %d, %v, want %d", base, err, last)
		}
		workEvent(t, s, th, "status", map[string]string{})
	}
}

// Of the messages between agents only reports are read, oldest first, the newest n.
func TestWorkEvents(t *testing.T) {
	s := openTest(t)
	a, b := workThread(t, s, "p", ""), workThread(t, s, "p", "")
	workEvent(t, s, a, "agent_message", map[string]string{"kind": "task"})
	r := workEvent(t, s, a, "agent_message", map[string]string{"kind": "report"})
	workEvent(t, s, a, "tool_call", map[string]string{})
	m := workEvent(t, s, b, "media", map[string]string{})
	evs, err := s.WorkEvents([]string{a.ID, b.ID}, []string{"agent_message", "media"}, 10)
	if err != nil || len(evs) != 2 || evs[0].ID != r || evs[1].ID != m {
		t.Fatalf("events = %v, %v, want the report then the picture", evs, err)
	}
	if evs, _ = s.WorkEvents([]string{a.ID, b.ID}, []string{"agent_message", "media"}, 1); len(evs) != 1 || evs[0].ID != m {
		t.Errorf("limited to one = %v, want the newest", evs)
	}
}
