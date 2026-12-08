package store

import (
	"fmt"
	"testing"
)

// A chat read from its end: the newest n events, then the n before the oldest one read, each
// page oldest first and of that chat only.
func TestLastEvents(t *testing.T) {
	s := openTest(t)
	var mine []int64
	for i := 0; i < 12; i++ {
		if i%3 == 0 { // another chat's in between
			if err := s.AppendEvent(&Event{ProjectID: "p", ThreadID: "t2", Type: "status"}); err != nil {
				t.Fatal(err)
			}
		}
		e := &Event{ProjectID: "p", ThreadID: "t1", Type: "status"}
		if err := s.AppendEvent(e); err != nil {
			t.Fatal(err)
		}
		mine = append(mine, e.ID)
	}
	ids := func(evs []Event) string {
		var out []int64
		for _, e := range evs {
			if e.ThreadID != "t1" {
				t.Errorf("another chat's event %d", e.ID)
			}
			out = append(out, e.ID)
		}
		return fmt.Sprint(out)
	}
	page, err := s.LastEvents("t1", 0, 5)
	if err != nil || ids(page) != fmt.Sprint(mine[7:]) {
		t.Fatalf("newest 5: %s (%v), want %v", ids(page), err, mine[7:])
	}
	page, _ = s.LastEvents("t1", page[0].ID, 5)
	if ids(page) != fmt.Sprint(mine[2:7]) {
		t.Errorf("5 before: %s, want %v", ids(page), mine[2:7])
	}
	page, _ = s.LastEvents("t1", page[0].ID, 5)
	if ids(page) != fmt.Sprint(mine[:2]) {
		t.Errorf("the rest: %s, want %v", ids(page), mine[:2])
	}
	if page, _ = s.LastEvents("t1", mine[0], 5); len(page) != 0 {
		t.Errorf("before the first: %s", ids(page))
	}
}
