package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	page, err := lastEvents(s, "t1", 0, 5)
	if err != nil || ids(page) != fmt.Sprint(mine[7:]) {
		t.Fatalf("newest 5: %s (%v), want %v", ids(page), err, mine[7:])
	}
	page, _ = lastEvents(s, "t1", page[0].ID, 5)
	if ids(page) != fmt.Sprint(mine[2:7]) {
		t.Errorf("5 before: %s, want %v", ids(page), mine[2:7])
	}
	page, _ = lastEvents(s, "t1", page[0].ID, 5)
	if ids(page) != fmt.Sprint(mine[:2]) {
		t.Errorf("the rest: %s, want %v", ids(page), mine[:2])
	}
	if page, _ = lastEvents(s, "t1", mine[0], 5); len(page) != 0 {
		t.Errorf("before the first: %s", ids(page))
	}
}

func lastEvents(s *Store, threadID string, before int64, n int) ([]Event, error) {
	var out []Event
	err := s.ThreadEvents(threadID, EventsQuery{Last: n, Before: before}, func(page []Event) error {
		out = append(out, page...)
		return nil
	})
	return out, err
}

// A batch of events is stored in one transaction, in order; every connection syncs as
// NORMAL (WAL: a commit isn't synced on its own).
func TestAppendEventsInOrder(t *testing.T) {
	s := openTest(t)
	evs := []*Event{{ProjectID: "p", ThreadID: "t", Type: "a"}, {ProjectID: "p", ThreadID: "t", Type: "b"}, {ProjectID: "p", ThreadID: "t", Type: "c"}}
	if err := s.AppendEvents(evs); err != nil {
		t.Fatal(err)
	}
	if evs[0].ID == 0 || evs[1].ID != evs[0].ID+1 || evs[2].ID != evs[1].ID+1 {
		t.Fatalf("ids %d %d %d", evs[0].ID, evs[1].ID, evs[2].ID)
	}
	got, _ := s.Events("p", "t", 0, 10)
	if len(got) != 3 || got[0].Type != "a" || got[2].Type != "c" {
		t.Fatalf("stored %v", got)
	}
	for i := 0; i < 5; i++ { // (several pooled connections)
		var sync int
		if err := s.db.QueryRow(`PRAGMA synchronous`).Scan(&sync); err != nil || sync != 1 {
			t.Fatalf("synchronous %d (%v), want 1 (NORMAL)", sync, err)
		}
	}
}

// Durable syncs the WAL the commits are in (and finds none to sync once it's gone).
func TestDurable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(&Event{ProjectID: "p", ThreadID: "t", Type: "x", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("no WAL beside the database: %v", err)
	}
	if err := s.Durable(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(path + "-wal"); err == nil {
		t.Skip("the WAL outlived the store")
	}
	if err := s.Durable(); err != nil {
		t.Errorf("without a WAL: %v", err)
	}
}

// A chat's nearest event of a type on either side of another, never the event itself.
func TestEventBeforeAndAfter(t *testing.T) {
	s := openTest(t)
	add := func(thread, typ string) int64 {
		e := &Event{ProjectID: "p", ThreadID: thread, Type: typ}
		if err := s.AppendEvent(e); err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	first, second := add("t1", "run_started"), add("t1", "run_started")
	add("t2", "run_started")
	at := add("t1", "status")
	third := add("t1", "run_started")
	add("t1", "run_started")
	if e, err := s.EventBefore("t1", "run_started", at); err != nil || e.ID != second {
		t.Errorf("before: %+v %v, want %d", e, err, second)
	}
	if e, err := s.EventAfter("t1", "run_started", at); err != nil || e.ID != third {
		t.Errorf("after: %+v %v, want %d", e, err, third)
	}
	if _, err := s.EventBefore("t1", "run_started", first); !errors.Is(err, ErrNotFound) {
		t.Errorf("before the first: %v", err)
	}
	if _, err := s.EventAfter("t1", "status", at); !errors.Is(err, ErrNotFound) {
		t.Errorf("after the last: %v", err)
	}
}
