package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// A schedule from before automations opens as an automation that does what it did: a helper,
// in the server's time, on every repository, told when it needs the user, archived when done.
func TestScheduleBecomesAutomation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE schedules(id TEXT PRIMARY KEY, project_id TEXT NOT NULL, name TEXT NOT NULL, cron TEXT NOT NULL,
			task TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, last_run INTEGER NOT NULL DEFAULT 0,
			last_thread TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL)`,
		`ALTER TABLE schedules ADD COLUMN since INTEGER NOT NULL DEFAULT 0`,
		`INSERT INTO schedules(id,project_id,name,cron,task,enabled,last_run,last_thread,created,since) VALUES('sc_old','p1','Nightly','0 3 * * *','Update deps',1,1700000000000,'t1',1600000000000,1600000000000)`,
		`CREATE TABLE threads(id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL, role TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', model_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'idle', branch TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
			created INTEGER NOT NULL, updated INTEGER NOT NULL)`,
		`INSERT INTO threads(id,project_id,kind,created,updated) VALUES('t1','p1','sub',1,1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	x, err := s.Automation("sc_old")
	if err != nil {
		t.Fatal(err)
	}
	if x.Name != "Nightly" || x.Cron != "0 3 * * *" || x.Task != "Update deps" || !x.Enabled || x.LastRun != 1700000000000 || x.Since != 1600000000000 {
		t.Errorf("kept: %+v", x)
	}
	if x.TZ != "" || len(x.Repos) != 0 || x.Model != "" || x.Mode != "helper" || x.Notify != "attention" || x.After != "archive" ||
		x.CreatedBy != "user" || x.Rev != 0 || x.OnceAt != 0 || x.AllowPush || x.AllowPR || !x.Legacy || x.Updated != x.Created {
		t.Errorf("defaults: %+v", x)
	}
	th, err := s.Thread("t1")
	if err != nil || th.Automation != "" || th.Repos != nil {
		t.Errorf("old chat: %v %+v", err, th)
	}
	// a new one isn't from before
	n := &Automation{ProjectID: "p1", Name: "New", Task: "x", Cron: "0 4 * * *", Mode: "chat", Notify: "always", After: "keep", Enabled: true}
	if err := s.CreateAutomation(n); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Automation(n.ID); got.Legacy || got.Mode != "chat" || got.Notify != "always" || got.After != "keep" {
		t.Errorf("new: %+v", got)
	}
	// a chat with a repository subset keeps it; an empty subset is not "all"
	for _, c := range []struct {
		repos []string
		want  int
	}{{[]string{"web"}, 1}, {[]string{}, 0}} {
		th := &Thread{ProjectID: "p1", Kind: "chat", Automation: n.ID, Repos: c.repos}
		if err := s.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		got, _ := s.Thread(th.ID)
		if got.Repos == nil || len(got.Repos) != c.want || got.Automation != n.ID {
			t.Errorf("subset %v read as %#v", c.repos, got.Repos)
		}
	}
}
