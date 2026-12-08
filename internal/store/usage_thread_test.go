package store

import (
	"path/filepath"
	"testing"
)

// A chat's requests one by one, oldest first, the newest limit of them.
func TestThreadUsage(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := int64(1); i <= 3; i++ {
		_ = s.AddUsage(Usage{ProjectID: "p", ThreadID: "t1", ModelID: "m", Input: i, Cached: 10 * i})
	}
	_ = s.AddUsage(Usage{ProjectID: "p", ThreadID: "t2", ModelID: "m", Input: 99})
	rows, err := s.ThreadUsage("t1", 2)
	if err != nil || len(rows) != 2 || rows[0].Input != 2 || rows[1].Input != 3 || rows[1].Cached != 30 {
		t.Fatalf("rows: %+v %v", rows, err)
	}
}
