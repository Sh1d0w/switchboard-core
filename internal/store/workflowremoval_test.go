package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// Opening a database never clears a 1.14 server's workflows: swbctl auth may open it beside one.
func TestOpenLeavesWorkflowTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	schema, err := os.ReadFile("testdata/workflows-1.14.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, there, err := s.WorkflowLeftovers(); err != nil || !there {
		t.Errorf("tables there: %v, %v", there, err)
	}
	fresh, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if _, _, there, err := fresh.WorkflowLeftovers(); err != nil || there {
		t.Errorf("a new database has workflow tables: %v, %v", there, err)
	}
}
