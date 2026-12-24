package store

import (
	"path/filepath"
	"testing"
)

// The stages column takes over a project's own advisor; one that followed the server's default,
// or had it off, has none, and the server's default is gone.
func TestStagesMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{} // project id → its old advisor
	for _, adv := range []string{"", "off", `pv_1/we"ird:free`} {
		p := &Project{Name: "p" + adv}
		if err := s.CreateProject(p); err != nil {
			t.Fatal(err)
		}
		ids[p.ID] = adv
	}
	if _, err := s.db.Exec(`ALTER TABLE projects DROP COLUMN stages`); err != nil {
		t.Fatal(err)
	}
	for id, adv := range ids {
		if _, err := s.db.Exec(`UPDATE projects SET advisor=? WHERE id=?`, adv, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetSetting("advisor_model", "pv_1/default"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for i := 0; i < 2; i++ { // (the second open leaves what is there)
		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		for id, adv := range ids {
			want := Stages{}
			if adv != "" && adv != "off" {
				want.Advisor.Model = adv
			}
			if i == 1 {
				want.Tester = StageAgent{"pv_1/t", "high"}
			}
			p, err := s.Project(id)
			if err != nil || p.Stages != want {
				t.Errorf("open %d, advisor %q: %+v %v, want %+v", i+1, adv, p.Stages, err, want)
				continue
			}
			p.Stages.Tester = StageAgent{"pv_1/t", "high"}
			if err := s.UpdateProject(p); err != nil {
				t.Fatal(err)
			}
		}
		if v := s.Setting("advisor_model"); v != "" {
			t.Errorf("the server's default advisor is still %q", v)
		}
		s.Close()
	}
}

func TestStageSlots(t *testing.T) {
	var s Stages
	for _, n := range StageNames {
		s.Slot(n).Model = n
	}
	if s != (Stages{StageAgent{Model: "planner"}, StageAgent{Model: "advisor"}, StageAgent{Model: "tester"}, StageAgent{Model: "reviewer"}}) || s.Slot("cook") != nil {
		t.Errorf("%+v", s)
	}
}
