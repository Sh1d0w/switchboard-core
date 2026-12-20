package store

import "testing"

func TestCreateLocalMachineName(t *testing.T) {
	s := testStore(t)
	if err := s.CreateLocalMachine(4); err != nil {
		t.Fatal(err)
	}
	m, err := s.Machine(LocalMachine)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != LocalMachineName {
		t.Fatalf("new local machine name: %q, want %q", m.Name, LocalMachineName)
	}
}

func TestCreateLocalMachineRenamesLegacyName(t *testing.T) {
	s := testStore(t)
	if err := s.CreateLocalMachine(4); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE machines SET name='This machine' WHERE id=?`, LocalMachine); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateLocalMachine(4); err != nil {
		t.Fatal(err)
	}
	m, err := s.Machine(LocalMachine)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != LocalMachineName {
		t.Fatalf("legacy local machine name: %q, want %q", m.Name, LocalMachineName)
	}
}

func TestCreateLocalMachineKeepsCustomName(t *testing.T) {
	s := testStore(t)
	if err := s.CreateLocalMachine(4); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE machines SET name='Neptune' WHERE id=?`, LocalMachine); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateLocalMachine(4); err != nil {
		t.Fatal(err)
	}
	m, err := s.Machine(LocalMachine)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "Neptune" {
		t.Fatalf("custom local machine name: %q, want %q", m.Name, "Neptune")
	}
}
