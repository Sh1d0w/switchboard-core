package store

import (
	"errors"
	"path/filepath"
	"testing"
)

// A database from before pending spawns gets the table when it's opened (an additive table:
// the schema version stays, so an older build still opens the database), keeping its data.
func TestPendingSpawnsTableAddedToOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateThread(&Thread{ID: "t_1", ProjectID: "p", Kind: "orchestrator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE pending_spawns`); err != nil { // as an older version left it
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	_ = s.db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != SchemaVersion() {
		t.Errorf("user_version %d, want %d", v, SchemaVersion())
	}
	if _, err := s.Thread("t_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPendingSpawn(&PendingSpawn{ProjectID: "p", ThreadID: "t_1", Role: "r", Task: "x"}, 5); err != nil {
		t.Fatal(err)
	}
}

// A retry of a pending spawn counts against it instead of adding a row; the cap refuses more;
// deleting one twice says it's gone.
func TestPendingSpawnsStore(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := &PendingSpawn{ProjectID: "p", ThreadID: "t_1", Role: "tester", Model: "m1", Task: "Run  the tests"}
	if created, err := s.AddPendingSpawn(a, 2); err != nil || !created || a.ID == "" || a.Refusals != 1 {
		t.Fatalf("add: %v %v %+v", created, err, a)
	}
	again := &PendingSpawn{ProjectID: "p", ThreadID: "t_1", Role: "Tester", Model: "m2", Task: "run the tests"}
	if created, err := s.AddPendingSpawn(again, 2); err != nil || created || again.ID != a.ID || again.Refusals != 2 || again.Model != "m2" {
		t.Fatalf("retry: %v %v %+v", created, err, again)
	}
	other := &PendingSpawn{ProjectID: "p", ThreadID: "t_2", Role: "tester", Task: "run the tests"} // (another chat's)
	if created, _ := s.AddPendingSpawn(other, 2); !created {
		t.Error("another chat's request merged into this one's")
	}
	_, _ = s.AddPendingSpawn(&PendingSpawn{ProjectID: "p", ThreadID: "t_1", Role: "tester", Task: "something else"}, 2)
	if _, err := s.AddPendingSpawn(&PendingSpawn{ProjectID: "p", ThreadID: "t_1", Role: "tester", Task: "third"}, 2); !errors.Is(err, ErrConflict) {
		t.Errorf("past the cap: %v", err)
	}
	if mine, _ := s.PendingSpawns("t_1"); len(mine) != 2 || mine[0].ID != a.ID {
		t.Errorf("t_1's: %+v", mine)
	}
	if all, _ := s.ProjectPendingSpawns("p"); len(all) != 3 {
		t.Errorf("the project's: %d", len(all))
	}
	if err := s.DeletePendingSpawn(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePendingSpawn(a.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted twice: %v", err)
	}
	if _, err := s.DeleteProject("p"); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.ProjectPendingSpawns("p"); len(all) != 0 {
		t.Errorf("left after the project was deleted: %d", len(all))
	}
}
