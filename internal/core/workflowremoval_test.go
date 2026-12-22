package core

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// oldWorkflows gives the engine's database the workflow tables server 1.14 made.
func oldWorkflows(t *testing.T, e *Engine) *sql.DB {
	t.Helper()
	schema, err := os.ReadFile("../store/testdata/workflows-1.14.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.cfg.DataDir, "db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return db
}

func workflowTablesLeft(t *testing.T, db *sql.DB) (n int) {
	t.Helper()
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'workflow%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func leftRun(t *testing.T, db *sql.DB, id, project, host, starter, status string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO workflow_runs(id,workflow_id,rev,project_id,name,host_thread,starter,status,created,updated) VALUES(?,'wf1',1,?,'Feature dev',?,?,?,1,1)`,
		id, project, host, starter, status); err != nil {
		t.Fatal(err)
	}
}

// A 1.14 server updated in the middle of runs: they end without waking anyone, an ordinary
// consult beside them works on, and doing it again changes nothing.
func TestRemoveWorkflows(t *testing.T) {
	e, opus, host, rt, _, configs := remoteConsultSetup(t)
	db := oldWorkflows(t, e)
	lead, _ := e.st.Thread(host.ParentID)

	block := launched(t, e, host, opus, rt)
	plain := launched(t, e, host, opus, rt)
	waiting, _ := askAt(t, e, host, opus) // a block whose start hadn't gone through
	for _, id := range []string{block.ID, waiting.ID} {
		e.updateConsult(id, func(r *consultRecord) { r.Initiator = "workflow" })
	}
	unread := &store.Mail{ThreadID: block.ID, FromThread: "system", Kind: "system", Body: "go on"}
	_ = e.st.PutMail(unread)
	starting := &store.Thread{ProjectID: host.ProjectID, ParentID: lead.ID, Kind: "sub", Role: "workflow", Title: "Feature dev: dark mode", Status: "starting", MachineID: host.MachineID}
	if err := e.st.CreateThread(starting); err != nil {
		t.Fatal(err)
	}
	leftRun(t, db, "wr1", host.ProjectID, host.ID, lead.ID, "running")
	leftRun(t, db, "wr2", host.ProjectID, starting.ID, "", "needs_you")
	leftRun(t, db, "wr3", host.ProjectID, "tgone", lead.ID, "done")
	stopped := &store.Thread{ProjectID: host.ProjectID, ParentID: lead.ID, Kind: "sub", Role: "workflow", Title: "Feature dev: stopped", Status: "starting", MachineID: host.MachineID}
	if err := e.st.CreateThread(stopped); err != nil {
		t.Fatal(err)
	}
	leftRun(t, db, "wr4", host.ProjectID, stopped.ID, "", "cancelled") // (stopped just before the update)

	put := func(kind, body, ask string) string {
		it := &store.InboxItem{ProjectID: host.ProjectID, ThreadID: lead.ID, Kind: kind, Body: body, Ask: json.RawMessage(ask)}
		if err := e.st.PutInbox(it); err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	runQ := put("question", "Approve?", `{"kind":"choice","workflow_question":"wq1"}`)
	plainQ := put("question", "Which one?", `{"kind":"text"}`)
	noAsk := put("question", "Old question", "")
	proposal := put("approval", `{"action":"workflow_save","name":"Feature dev","problems":[{"message":"no end"}]}`, "")
	push := put("approval", `{"action":"push_branch","repo":"r"}`, "")
	brokenItem := put("approval", `not json`, "")

	if err := e.RemoveWorkflows(); err != nil {
		t.Fatal(err)
	}
	if n := workflowTablesLeft(t, db); n != 0 {
		t.Errorf("%d workflow tables and indexes left", n)
	}
	e.dropRuntime(block.ID) // (the server restarted: nothing of it lives here)
	w := httptest.NewRecorder()
	e.consultRoute(rt, http.NotFoundHandler(), false).ServeHTTP(w, httptest.NewRequest("GET", "/consult/"+block.ID+"/pending", nil))
	if w.Code != http.StatusGone {
		t.Errorf("a block's old runner got %d, not 410", w.Code)
	}

	hostMail, _ := e.st.PendingMail(host.ID)
	threads, _ := e.st.Threads("")
	e.restoreConsults(threads)
	waitUntil(t, "the block's processes to be ended", func() bool { return controlCount(rt, "consult_end", block.ID) == 1 })
	e.consultState(rt, block.ID, "ended", "", 0)
	for _, id := range []string{block.ID, waiting.ID} {
		waitUntil(t, "a block's end", func() bool { return e.consultRec(id).Outcome == outcomeCancelled })
		waitUntil(t, "its config removed", func() bool { return configs.has("remove " + id) })
		if why := e.consultRec(id).Why; !strings.Contains(why, "workflows were removed") {
			t.Errorf("block %s ended because %q", id, why)
		}
		if c, _ := e.st.Thread(id); c.Consult != consultEnded || c.Status != "stopped" {
			t.Errorf("block %s: %s, %s", id, c.Consult, c.Status)
		}
	}
	if d, _ := e.st.MailState(unread.ID); d != -1 {
		t.Errorf("the block's unread message: state %d", d)
	}
	if c, _ := e.st.Thread(plain.ID); c.Consult != consultWorking {
		t.Errorf("the ordinary consult: %s", c.Consult)
	}
	if n, _ := e.st.PendingMail(host.ID); n != hostMail {
		t.Errorf("the run's chat was mailed: %d messages wait, %d before", n, hostMail)
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 0 {
		t.Errorf("the chat that started a run would wake: %d", n)
	}
	for _, id := range []string{starting.ID, stopped.ID} {
		if s, _ := e.st.Thread(id); s.Status != "idle" {
			t.Errorf("a run's chat that was starting for a block: %s", s.Status)
		}
	}

	answered := func(id string) bool { it, _ := e.st.InboxItem(id); return it.Answered != 0 }
	for id, want := range map[string]bool{runQ: true, proposal: true, plainQ: false, noAsk: false, push: false, brokenItem: false} {
		if answered(id) != want {
			t.Errorf("inbox %s: answered %v", id, !want)
		}
	}
	if evs, _ := e.st.RecentEvents(lead.ID, []string{"approval_resolved"}, 10); len(evs) != 1 || !strings.Contains(string(evs[0].Payload), proposal) {
		t.Errorf("the proposal's card: %v", evs)
	}

	notes := func() (feed []store.FeedItem, mail int) {
		feed, _, err := e.st.ListFeed(store.FeedFilter{})
		if err != nil {
			t.Fatal(err)
		}
		_ = db.QueryRow(`SELECT COUNT(*) FROM mailbox WHERE thread_id=? AND kind='note'`, lead.ID).Scan(&mail)
		return feed, mail
	}
	feed, mail := notes()
	if len(feed) != 1 || mail != 1 {
		t.Fatalf("%d feed notes, %d notes to the chat that started one", len(feed), mail)
	}
	if f := feed[0]; !strings.Contains(f.Title, "2 runs") || !strings.Contains(f.Body, host.ID) || !strings.Contains(f.Body, starting.ID) || strings.Contains(f.Body, "tgone") {
		t.Errorf("the note: %s\n%s", f.Title, f.Body)
	}

	if err := e.RemoveWorkflows(); err != nil {
		t.Fatal(err)
	}
	oldWorkflows(t, e) // (back to 1.14 and forward again: its tables are there, empty)
	if err := e.RemoveWorkflows(); err != nil {
		t.Fatal(err)
	}
	if feed, mail := notes(); workflowTablesLeft(t, db) != 0 || len(feed) != 1 || mail != 1 {
		t.Errorf("done again: %d feed notes, %d notes", len(feed), mail)
	}
}

// The clearing is one transaction: one that fails leaves everything for the next start.
func TestRemoveWorkflowsAllOrNothing(t *testing.T) {
	e, opus, host, rt, _, _ := remoteConsultSetup(t)
	db := oldWorkflows(t, e)
	block := launched(t, e, host, opus, rt)
	e.updateConsult(block.ID, func(r *consultRecord) { r.Initiator = "workflow" })
	leftRun(t, db, "wr1", host.ProjectID, host.ID, "", "running")
	if _, err := db.Exec(`CREATE TRIGGER full BEFORE INSERT ON feed_items BEGIN SELECT RAISE(ABORT,'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveWorkflows(); err == nil {
		t.Fatal("no error")
	}
	if c, _ := e.st.Thread(block.ID); c.Consult != consultWorking || workflowTablesLeft(t, db) == 0 {
		t.Errorf("half done: the block is %s", c.Consult)
	}
	if _, err := db.Exec(`DROP TRIGGER full`); err != nil {
		t.Fatal(err)
	}
	if err := e.RemoveWorkflows(); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.st.Thread(block.ID); c.Consult != consultEnded || workflowTablesLeft(t, db) != 0 {
		t.Errorf("the next start: the block is %s", c.Consult)
	}
}
