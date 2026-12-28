package store

import (
	"fmt"
	"testing"
)

// A project's current requests: every open one, however old, and only the closed or merged
// ones that changed since the cut-off, the newest closedMax of them; newest first.
func TestCurrentPullRequests(t *testing.T) {
	s := openTest(t)
	day := int64(24 * 3600 * 1000)
	put := func(thread, project, state string, created, updated int64) {
		t.Helper()
		if err := s.PutPullRequest(&PullRequest{ThreadID: thread, Repo: "app", ProjectID: project, Kind: "pull_request",
			Number: 1, URL: "u", Branch: "b", Base: "main", State: state, Created: created}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE pull_requests SET updated=? WHERE thread_id=?`, updated, thread); err != nil {
			t.Fatal(err)
		}
	}
	now := 100 * day
	put("old-open", "p1", "open", 10*day, 10*day) // open a long time: still listed
	put("old-merged", "p1", "merged", 20*day, 21*day)
	put("old-closed", "p1", "closed", 30*day, 30*day)
	for i := 0; i < 5; i++ { // merged this week
		put(fmt.Sprintf("m%d", i), "p1", "merged", now-day+int64(i), now-day+int64(i))
	}
	put("closed-today", "p1", "closed", now-2*day, now)
	put("other", "p2", "merged", now, now) // another project's

	got, err := s.CurrentPullRequests("p1", now-7*day, 4)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, pr := range got {
		ids = append(ids, pr.ThreadID)
	}
	// the 4 closed or merged that changed last (closed-today, m4, m3, m2) and the open one,
	// by when they were opened, newest first
	if want := "[m4 m3 m2 closed-today old-open]"; fmt.Sprint(ids) != want {
		t.Errorf("listed %v, want %s", ids, want)
	}
	if all, _ := s.PullRequests("p1", ""); len(all) != 9 {
		t.Errorf("the full list (the watcher's, the coordinator's state) has %d, want 9", len(all))
	}
}

// A look at a request that finds it as it was moves only checked: updated is when it last changed.
func TestUpdatePullRequestKeepsUpdated(t *testing.T) {
	s := openTest(t)
	pr := &PullRequest{ThreadID: "t1", Repo: "app", ProjectID: "p1", Kind: "pull_request", Number: 1, URL: "u", Branch: "b", Base: "main", Title: "Search"}
	if err := s.PutPullRequest(pr); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE pull_requests SET updated=5`); err != nil {
		t.Fatal(err)
	}
	look := func(set func()) int64 {
		t.Helper()
		set()
		if err := s.UpdatePullRequest(pr); err != nil {
			t.Fatal(err)
		}
		got, err := s.PullRequest("t1", "app")
		if err != nil || got.Updated != pr.Updated || got.Checked != pr.Checked || got.Notified != pr.Notified {
			t.Fatalf("saved %+v, told %+v (%v)", got, pr, err)
		}
		return got.Updated
	}
	if at := look(func() { pr.Checked, pr.Notified = 9, "passing" }); at != 5 {
		t.Errorf("updated = %d after a look that found nothing, want 5", at)
	}
	for name, set := range map[string]func(){
		"title": func() { pr.Title = "Find" }, "state": func() { pr.State = "closed" }, "draft": func() { pr.Draft = true }, "checks": func() { pr.Checks = "passing" },
		"conflict": func() { pr.Conflict = true }, "reviews": func() { pr.Reviews++ }, "changes": func() { pr.ChangesRequested = true }, "head": func() { pr.HeadSHA = "abc" },
	} {
		if _, err := s.db.Exec(`UPDATE pull_requests SET updated=5`); err != nil {
			t.Fatal(err)
		}
		if at := look(set); at <= 5 {
			t.Errorf("%s changed, updated stayed", name)
		}
	}
	if err := s.UpdatePullRequest(&PullRequest{ThreadID: "gone", Repo: "app", Number: 1}); err != nil {
		t.Errorf("one that isn't there: %v", err)
	}
}
