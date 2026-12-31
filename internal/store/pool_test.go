package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// Projects needs one connection only: callers that each held one while waiting for a second
// blocked each other for good. With a single connection left free that happens every time,
// not just when the callers interleave badly.
func TestConcurrentProjectsDontExhaustThePool(t *testing.T) {
	s := openTest(t)
	if err := s.CreateProject(&Project{Name: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting(BrowserDefaultKey, "0"); err != nil {
		t.Fatal(err)
	}
	size := s.db.Stats().MaxOpenConnections
	if size < 1 {
		t.Fatal("the pool has no limit: this test would check nothing")
	}
	var held []*sql.Conn
	release := func() {
		for _, c := range held {
			c.Close()
		}
		held = nil
	}
	defer release()
	for range size - 1 {
		c, err := s.db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}

	type result struct {
		ps  []Project
		err error
	}
	start, results := make(chan struct{}), make(chan result, size)
	for range size {
		go func() {
			<-start
			ps, err := s.Projects()
			results <- result{ps, err}
		}()
	}
	close(start)
	deadlocked := time.After(time.Minute) // far beyond any load: only a deadlock gets here
	for range size {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if len(r.ps) != 1 || r.ps[0].Name != "p" || !r.ps[0].browserDefaultOff {
				t.Fatalf("projects = %+v, want p with the browser default off", r.ps)
			}
		case <-deadlocked:
			release() // lets the blocked callers finish, so the store can close
			t.Fatal("Projects() calls block each other: each needs a second connection")
		}
	}
}
