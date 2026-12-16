package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildAttempts(t *testing.T) {
	s := testStore(t)
	a := &BuildAttempt{ProjectID: "p", ThreadID: "t", Machine: LocalMachine, Status: "running", Started: 1000}
	if err := s.PutBuildAttempt(a); err != nil {
		t.Fatal(err)
	}
	if a.ID == "" {
		t.Fatal("no id")
	}
	got, err := s.LastBuildAttempt("t")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != a.ID || got.Status != "running" {
		t.Errorf("got %+v", got)
	}
	if _, err := s.LastBuildAttempt("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a chat that never built: %v", err)
	}
	// the newest: a later start (same millisecond: the rowid breaks the tie)
	b := &BuildAttempt{ProjectID: "p", ThreadID: "t", Status: "running", Started: 1000}
	if err := s.PutBuildAttempt(b); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LastBuildAttempt("t"); got.ID != b.ID {
		t.Errorf("newest with the same started: %s, want %s", got.ID, b.ID)
	}
	// running lookup finds the one still going
	if got, err := s.RunningBuildAttempt("t"); err != nil || got.ID != b.ID {
		t.Errorf("running: %+v %v", got, err)
	}
	// settled: not running any more (both of this chat's)
	a.Status, a.Ended, a.Seconds = "built", 2000, 1
	if err := s.PutBuildAttempt(a); err != nil {
		t.Fatal(err)
	}
	b.Status, b.Ended, b.Seconds = "built", 2000, 1
	if err := s.PutBuildAttempt(b); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunningBuildAttempt("t"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a settled attempt reads as running: %v", err)
	}
	// the project's newest of any chat
	c := &BuildAttempt{ProjectID: "p", ThreadID: "t2", Status: "running", Started: 3000}
	if err := s.PutBuildAttempt(c); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LastProjectBuildAttempt("p"); err != nil || got.ID != c.ID {
		t.Errorf("project's newest: %+v %v", got, err)
	}
	if _, err := s.LastProjectBuildAttempt("other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a project that never built: %v", err)
	}
}

func TestBuildAttemptLogCap(t *testing.T) {
	s := testStore(t)
	a := &BuildAttempt{ProjectID: "p", ThreadID: "t", Status: "running", Started: 1}
	if err := s.PutBuildAttempt(a); err != nil {
		t.Fatal(err)
	}
	// more than the cap, in two appends: the end is kept, every byte counted
	half := strings.Repeat("x", MaxBuildAttemptLog/2+10)
	tailLines := strings.Repeat("end\n", MaxBuildAttemptLog/4)
	if err := s.AppendBuildOutput(a.ID, half); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendBuildOutput(a.ID, tailLines); err != nil {
		t.Fatal(err)
	}
	got, err := s.BuildAttempt(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Output) > MaxBuildAttemptLog {
		t.Errorf("output kept over the cap: %d", len(got.Output))
	}
	if !strings.HasSuffix(got.Output, "end\n") {
		t.Error("the end of the log is not the end kept")
	}
	if got.OutputTotal != len(half)+len(tailLines) {
		t.Errorf("output_total: %d, want %d", got.OutputTotal, len(half)+len(tailLines))
	}
}

// An append to a settled attempt is dropped: its log is final (a late batch of a build a newer
// start of the chat's project cut).
func TestAppendBuildOutputSettledDropped(t *testing.T) {
	s := testStore(t)
	a := &BuildAttempt{ProjectID: "p", ThreadID: "t", Status: "running", Started: 1}
	if err := s.PutBuildAttempt(a); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendBuildOutput(a.ID, "before\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.SettleBuildAttempt(a.ID, "interrupted", "a newer build began"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendBuildOutput(a.ID, "after\n"); err != nil { // benign: settled already
		t.Fatal(err)
	}
	got, _ := s.BuildAttempt(a.ID)
	if strings.Contains(got.Output, "after") || got.OutputTotal != len("before\n") {
		t.Errorf("a settled attempt kept growing: %+v", got)
	}
}

// InsertBuildAttempt writes with the id the caller made; an id already in the table is ignored.
func TestInsertBuildAttempt(t *testing.T) {
	s := testStore(t)
	a := &BuildAttempt{ID: NewID("ba_"), ProjectID: "p", ThreadID: "t", Status: "running", Started: 1000}
	if err := s.InsertBuildAttempt(a); err != nil {
		t.Fatal(err)
	}
	if got, err := s.BuildAttempt(a.ID); err != nil || got.Status != "running" {
		t.Fatalf("inserted: %+v %v", got, err)
	}
	b := *a
	b.Status = "failed"
	if err := s.InsertBuildAttempt(&b); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.BuildAttempt(a.ID); got.Status != "running" {
		t.Errorf("an existing id was overwritten: %+v", got)
	}
}

func TestBuildAttemptsKeep(t *testing.T) {
	s := testStore(t)
	for i := 0; i < 13; i++ {
		a := &BuildAttempt{ProjectID: "p", ThreadID: "t", Status: "failed", Started: int64(1000 + i), Error: fmt.Sprintf("no %d", i)}
		if err := s.PutBuildAttempt(a); err != nil {
			t.Fatal(err)
		}
	}
	// a chat keeps its newest attempts only
	var kept []string
	rows, err := s.db.Query(`SELECT error FROM build_attempts WHERE thread_id='t' ORDER BY started`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, e)
	}
	if len(kept) != 10 {
		t.Fatalf("kept %d attempts, want 10", len(kept))
	}
	if kept[0] != "no 3" || kept[9] != "no 12" {
		t.Errorf("kept the wrong ones: %v", kept)
	}
}

func TestSettleBuildAttempts(t *testing.T) {
	s := testStore(t)
	running := func(thread string) string {
		a := &BuildAttempt{ProjectID: "p", ThreadID: thread, Status: "running", Started: 1000}
		if err := s.PutBuildAttempt(a); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	ids := []string{running("t"), running("t"), running("t2")}
	// every running attempt: the server stopped under them
	n, err := s.SettleBuildAttempts("the server stopped while its build was running")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("settled %d, want 3", n)
	}
	for _, id := range ids {
		a, err := s.BuildAttempt(id)
		if err != nil {
			t.Fatal(err)
		}
		if a.Status != "interrupted" || a.Error == "" || a.Ended == 0 {
			t.Errorf("%s: %+v", id, a)
		}
	}
	// one chat's own
	t1, t2 := running("t"), running("t2")
	n, err = s.SettleThreadBuildAttempts("t", "a newer build began")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("settled %d of one chat, want 1", n)
	}
	if a, _ := s.BuildAttempt(t1); a.Status != "interrupted" {
		t.Errorf("this chat's attempt was not settled: %s", a.Status)
	}
	if a, _ := s.BuildAttempt(t2); a.Status != "running" {
		t.Error("another chat's attempt was settled")
	}
}

func TestInboxOutcome(t *testing.T) {
	s := testStore(t)
	approval := func(thread, action string) *InboxItem {
		it := &InboxItem{ProjectID: "p", ThreadID: thread, Kind: "approval",
			Body: fmt.Sprintf(`{"action":%q,"script":"x\n"}`, action)}
		if err := s.PutInbox(it); err != nil {
			t.Fatal(err)
		}
		return it
	}
	answered := func(thread, action, answer string) *InboxItem {
		it := approval(thread, action)
		if _, err := s.AnswerInbox(it.ID, answer); err != nil {
			t.Fatal(err)
		}
		return it
	}
	waiting := answered("t1", "bootstrap_save", "approve")
	skill := answered("t2", "skill_save", "approve") // answered, no outcome: not a bootstrap approval
	question := &InboxItem{ProjectID: "p", ThreadID: "t3", Kind: "question", Body: "ok?"}
	if err := s.PutInbox(question); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerInbox(question.ID, "yes"); err != nil {
		t.Fatal(err)
	}
	unsettled, err := s.BootstrapApprovalsUnsettled()
	if err != nil {
		t.Fatal(err)
	}
	if len(unsettled) != 1 || unsettled[0].ID != waiting.ID {
		t.Errorf("unsettled bootstrap approvals: %v (want only %s)", unsettled, waiting.ID)
	}
	// an outcome recorded: no longer unsettled
	if err := s.SetInboxOutcome(waiting.ID, "saved"); err != nil {
		t.Fatal(err)
	}
	if unsettled, _ := s.BootstrapApprovalsUnsettled(); len(unsettled) != 0 {
		t.Errorf("still unsettled after its outcome: %v", unsettled)
	}
	var outcome string
	if err := s.db.QueryRow(`SELECT outcome FROM inbox WHERE id=?`, waiting.ID).Scan(&outcome); err != nil {
		t.Fatal(err)
	}
	if outcome != "saved" {
		t.Errorf("outcome recorded: %q", outcome)
	}
	_ = skill
}

// A database from before the outcome column: answered bootstrap approvals must not come back
// as unsettled at the start that adds the column (the migration's backfill), or every upgrade
// would reconcile every historical approval — false outcomes, wakes, cost.
func TestInboxOutcomeBackfillOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE inbox(
	  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, thread_id TEXT NOT NULL, kind TEXT NOT NULL,
	  body TEXT NOT NULL, answer TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, answered INTEGER NOT NULL DEFAULT 0)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO inbox(id,project_id,thread_id,kind,body,answer,created,answered) VALUES
	  ('old1','p','t1','approval','{"action":"bootstrap_save"}','approve',100,1),
	  ('old2','p','t2','approval','{"action":"bootstrap_save"}','deny',101,1),
	  ('wait','p','t3','approval','{"action":"bootstrap_save"}','',102,0)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	unsettled, err := s.BootstrapApprovalsUnsettled()
	if err != nil {
		t.Fatal(err)
	}
	if len(unsettled) != 0 {
		t.Errorf("answered before the upgrade came back unsettled: %v", unsettled)
	}
	for _, id := range []string{"old1", "old2"} {
		var outcome string
		if err := s.db.QueryRow(`SELECT outcome FROM inbox WHERE id=?`, id).Scan(&outcome); err != nil {
			t.Fatal(err)
		}
		if outcome != "pre-upgrade" {
			t.Errorf("%s: outcome %q, want pre-upgrade", id, outcome)
		}
	}
	// an answered row from the new code with no outcome is still reconciled
	if _, err := s.AnswerInbox("wait", "approve"); err != nil {
		t.Fatal(err)
	}
	if unsettled, _ := s.BootstrapApprovalsUnsettled(); len(unsettled) != 1 || unsettled[0].ID != "wait" {
		t.Errorf("unsettled after the upgrade: %v", unsettled)
	}
}

func TestPendingBootstrapProposals(t *testing.T) {
	s := testStore(t)
	put := func(project, thread, action string) *InboxItem {
		it := &InboxItem{ProjectID: project, ThreadID: thread, Kind: "approval",
			Body: fmt.Sprintf(`{"action":%q}`, action)}
		if err := s.PutInbox(it); err != nil {
			t.Fatal(err)
		}
		return it
	}
	first := put("p", "t1", "bootstrap_save")
	second := put("p", "t2", "bootstrap_save")
	put("p", "t3", "skill_save")
	other := put("other", "t4", "bootstrap_save")
	if _, err := s.AnswerInbox(second.ID, "deny"); err != nil {
		t.Fatal(err)
	}
	got, err := s.PendingBootstrapProposals("p")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != first.ID {
		t.Errorf("pending: %v", got)
	}
	got, _ = s.PendingBootstrapProposals("other")
	if len(got) != 1 || got[0].ID != other.ID {
		t.Errorf("pending of another project: %v", got)
	}
}
