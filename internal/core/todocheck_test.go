package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// todoTree is a coordinator's tree on a clock the test moves; both agents have reported.
type todoTree struct {
	*doneTree
	t   *testing.T
	now time.Time
}

func newTodoTree(t *testing.T) *todoTree {
	t.Helper()
	d := &todoTree{doneTree: newDoneTree(t), t: t, now: time.Now()}
	d.e.clock = func() time.Time { return d.now }
	d.e.Emit(d.p.ID, d.main.ID, "user_message", map[string]string{"text": "go"}, false)
	return d
}

func (d *todoTree) list(id string, items ...string) { // "> x" in progress, "x" pending
	d.t.Helper()
	var out []todoItem
	for _, s := range items {
		it := todoItem{Content: s, Status: "pending"}
		if c, ok := strings.CutPrefix(s, "> "); ok {
			it = todoItem{Content: c, Status: "in_progress"}
		}
		out = append(out, it)
	}
	raw, _ := json.Marshal(out)
	if err := d.e.st.SetTodos(id, raw); err != nil {
		d.t.Fatal(err)
	}
}

func (d *todoTree) pr(id, repo string, n int, state string) {
	d.t.Helper()
	if err := d.e.st.PutPullRequest(&store.PullRequest{ThreadID: id, Repo: repo, ProjectID: d.p.ID, Kind: "pull_request", Number: n,
		URL: "https://github.com/me/" + repo + "/pull/" + itoa(n), Branch: "sb/" + id, Base: "main", State: state}); err != nil {
		d.t.Fatal(err)
	}
}

func (d *todoTree) status(id, s string) {
	d.t.Helper()
	if err := d.e.st.SetThreadStatus(id, s); err != nil {
		d.t.Fatal(err)
	}
}

// checks reads a chat's list as the apps do: "state: why" of each item.
func (d *todoTree) checks(id string) []string {
	d.t.Helper()
	raw, err := d.e.CheckedTodos(d.thread(d.t, id))
	var items []struct {
		Check *struct{ State, Why string }
	}
	if err != nil || json.Unmarshal(raw, &items) != nil {
		d.t.Fatalf("list: %v %s", err, raw)
	}
	var out []string
	for _, it := range items {
		s := ""
		if it.Check != nil {
			s = it.Check.State + ": " + it.Check.Why
		}
		out = append(out, s)
	}
	return out
}

// mail takes what waits for the coordinator, and leaves it idle (a wake's start fails here:
// the tree has no model).
func (d *todoTree) mail() []store.Mail {
	d.t.Helper()
	if n, _ := d.e.st.PendingMail(d.main.ID); n == 0 {
		return nil
	}
	// the start first: with its mail gone it wouldn't try, and the next wake needs its lock
	eventually(d.t, "the wake's start to fail", func() bool { return d.thread(d.t, d.main.ID).Status == "error" })
	start := d.e.lock("start:" + d.main.ID)
	start.Lock()
	defer start.Unlock()
	got, _ := d.e.st.TakeMail(d.main.ID, 20, false)
	d.status(d.main.ID, "idle")
	return got
}

func (d *todoTree) quiet(what string) {
	d.t.Helper()
	d.now = d.now.Add(2 * time.Hour)
	d.e.sweepTodos()
	d.now = d.now.Add(2 * time.Hour)
	d.e.sweepTodos()
	if got := d.mail(); len(got) != 0 {
		d.t.Errorf("%s: woken: %q", what, got[0].Body)
	}
}

func (d *todoTree) woken(what, says string) {
	d.t.Helper()
	d.e.sweepTodos()
	if got := d.mail(); len(got) != 0 {
		d.t.Fatalf("%s: woken at once: %q", what, got[0].Body)
	}
	d.now = d.now.Add(todoFactAge)
	d.e.sweepTodos()
	got := d.mail()
	if len(got) != 1 || got[0].Kind != "system" || !strings.Contains(got[0].Body, says) {
		d.t.Fatalf("%s: want one wake saying %q, got %+v", what, says, got)
	}
}

// What each state of an item's agent and requests makes of it, and whether it's told.
func TestTodoChecks(t *testing.T) {
	for _, c := range []struct {
		name, item, want string
		set              func(d *todoTree)
		told             bool
	}{
		{"no agent", "Plan the release", "outdated: No agent is working on this", nil, true},
		{"at work", "Fix login", "", func(d *todoTree) { d.link("Fix login"); d.status(d.helper.ID, "running") }, false},
		{"its own agent at work", "Fix login", "", func(d *todoTree) { d.link("Fix login"); d.status(d.grand.ID, "running") }, false},
		{"idle, no report", "Fix login", "paused: Its agent is idle", func(d *todoTree) { d.link("Fix login") }, true},
		{"failed", "Fix login", "paused: Its agent stopped on an error", func(d *todoTree) { d.link("Fix login"); d.status(d.helper.ID, "error") }, true},
		{"stopped by the user", "Fix login", "paused: Its agent was stopped", func(d *todoTree) {
			d.link("Fix login")
			d.status(d.helper.ID, "stopped")
			d.e.markUserStopped(d.helper.ID, false)
		}, true},
		{"stopped with a request open", "Fix login", "paused: Its agent was stopped", func(d *todoTree) {
			d.link("Fix login")
			d.pr(d.helper.ID, "app", 9, "open")
			d.status(d.helper.ID, "stopped")
			d.e.markUserStopped(d.helper.ID, false)
		}, false},
		{"asks the user", "Fix login", "waiting: Waiting for your answer", func(d *todoTree) {
			d.link("Fix login")
			_ = d.e.st.PutInbox(&store.InboxItem{ProjectID: d.p.ID, ThreadID: d.helper.ID, Kind: "question", Body: "Which?"})
		}, false},
		{"its agent asks the user", "Fix login", "waiting: Waiting for your answer", func(d *todoTree) {
			d.link("Fix login")
			_ = d.e.st.PutInbox(&store.InboxItem{ProjectID: d.p.ID, ThreadID: d.grand.ID, Kind: "approval", Body: "{}"})
		}, false},
		{"on a timer", "Fix login", "waiting: Waiting on a timer", func(d *todoTree) {
			d.link("Fix login")
			_ = d.e.st.AddTimer(&store.Timer{ProjectID: d.p.ID, ThreadID: d.helper.ID, Note: "deploy", Due: d.now.Add(24 * time.Hour).UnixMilli(), MaxFires: 1}, 3)
		}, false},
		{"request open", "Fix login", "waiting: PR #9 is open", func(d *todoTree) {
			d.link("Fix login")
			d.pr(d.helper.ID, "app", 9, "open")
		}, false},
		{"one of its requests merged", "Fix login", "waiting: PR #4 is open", func(d *todoTree) {
			d.link("Fix login")
			d.pr(d.helper.ID, "app", 9, "merged")
			d.pr(d.helper.ID, "web", 4, "open")
		}, false},
		{"reported", "Fix login", "outdated: Its agent has finished", func(d *todoTree) { d.link("Fix login"); hasReported(d.t, d.e, d.helper) }, true},
		{"closed unmerged", "Fix login", "outdated: PR #9 was closed without merging", func(d *todoTree) {
			d.link("Fix login")
			hasReported(d.t, d.e, d.helper)
			d.pr(d.helper.ID, "app", 9, "closed")
		}, true},
		{"closed unmerged, no report", "Fix login", "outdated: PR #9 was closed without merging", func(d *todoTree) {
			d.link("Fix login")
			d.pr(d.helper.ID, "app", 9, "closed")
		}, true},
		{"one agent at work, one stopped", "Fix login", "", func(d *todoTree) {
			d.link("Fix login")
			_ = d.e.st.LinkTodo(d.main.ID, "Fix login", d.sibl.ID)
			d.status(d.sibl.ID, "running")
		}, false},
		{"deleted", "Fix login", "outdated: Its agent was deleted", func(d *todoTree) { _ = d.e.st.LinkTodo(d.main.ID, "Fix login", "t0123456789") }, true},
		{"no slot yet", "Fix login", "waiting: Waiting for a free agent slot", func(d *todoTree) {
			p := &store.PendingSpawn{ProjectID: d.p.ID, ThreadID: d.main.ID, Role: "dev", Task: "x"}
			_, _ = d.e.st.AddPendingSpawn(p, 5)
			_ = d.e.st.LinkTodo(d.main.ID, "Fix login", p.ID)
		}, false},
		{"names a merged request", "Release after PR #9", "outdated: PR #9 was merged", func(d *todoTree) { d.pr(d.sibl.ID, "app", 9, "merged") }, true},
		{"names an open request", "Land PR #9", "waiting: PR #9 is open", func(d *todoTree) { d.pr(d.sibl.ID, "app", 9, "open") }, false},
		{"a number two repositories have", "Land PR #9", "", func(d *todoTree) {
			d.pr(d.sibl.ID, "app", 9, "merged")
			d.pr(d.helper.ID, "web", 9, "open")
		}, false},
		{"an issue's number", "Triage issue #9 with the user", "outdated: No agent is working on this", func(d *todoTree) { d.pr(d.sibl.ID, "app", 9, "merged") }, true},
		{"a number that's no request", "#9 priority: the release", "outdated: No agent is working on this", func(d *todoTree) { d.pr(d.sibl.ID, "app", 9, "merged") }, true},
		{"the repository named", "Land web #9", "waiting: PR #9 is open", func(d *todoTree) {
			d.pr(d.sibl.ID, "app", 9, "merged")
			d.pr(d.helper.ID, "web", 9, "open")
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newTodoTree(t)
			d.list(d.main.ID, "> "+c.item)
			if c.set != nil {
				c.set(d)
			}
			if got := d.checks(d.main.ID); got[0] != c.want {
				t.Errorf("check %q, want %q", got[0], c.want)
			}
			if !c.told {
				d.quiet(c.name)
				return
			}
			d.woken(c.name, c.item)
			d.quiet("told already")
		})
	}
}

func (d *todoTree) link(item string) {
	d.t.Helper()
	if err := d.e.st.LinkTodo(d.main.ID, item, d.helper.ID); err != nil {
		d.t.Fatal(err)
	}
}

// An agent named in the item counts as its agent; the state note says what the records say.
func TestTodoNamesItsAgent(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Fix login ("+d.helper.ID+")", "Write docs")
	d.status(d.helper.ID, "running")
	if got := d.checks(d.main.ID); got[0] != "" || !strings.HasPrefix(got[1], "outdated") {
		t.Errorf("checks %q", got)
	}
	d.status(d.helper.ID, "error")
	note, err := d.e.stateNote(d.thread(t, d.main.ID))
	if err != nil || !strings.Contains(note, "(records: agent "+d.helper.ID+" stopped on an error)") || !strings.Contains(note, "Write docs (records: no agent") {
		t.Errorf("state note %v:\n%s", err, note)
	}
	if b := d.e.stateBrief(d.thread(t, d.main.ID), nil); !strings.Contains(b, "Write docs (records: no agent") {
		t.Errorf("refresh brief:\n%s", b)
	}
}

// An item with no agent never wakes the coordinator while something of its is under way: that
// ends in a turn, whose state note shows the item.
func TestTodoNoAgentWaitsForWorkUnderWay(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "Plan the release")
	d.status(d.sibl.ID, "running")
	d.quiet("an agent at work")
	d.status(d.sibl.ID, "idle")
	d.pr(d.sibl.ID, "app", 3, "open")
	d.quiet("a request open")
	d.list(d.main.ID, "Plan the next release") // reworded: the same fact, still untold
	pr, _ := d.e.st.PullRequest(d.sibl.ID, "app")
	pr.State = "merged"
	_ = d.e.st.UpdatePullRequest(pr)
	d.e.sweepTodos()
	if got := d.mail(); len(got) != 1 {
		t.Fatalf("not woken once nothing is under way: %+v", got)
	}
	d.list(d.main.ID, "Plan the last release")
	d.quiet("reworded after it was told")
	d.e.Emit(d.p.ID, d.main.ID, "user_message", map[string]string{"text": "and?"}, false)
	d.woken("after the user's next message", "Plan the last release")
}

// The sweep never wakes a coordinator that waits, or that isn't to be woken.
func TestTodoSweepLeavesAlone(t *testing.T) {
	for name, set := range map[string]func(d *todoTree){
		"asks the user": func(d *todoTree) {
			_ = d.e.st.PutInbox(&store.InboxItem{ProjectID: d.p.ID, ThreadID: d.main.ID, Kind: "question", Body: "Which?"})
		},
		"asked in its last words": func(d *todoTree) {
			d.e.Emit(d.p.ID, d.main.ID, "assistant_text", map[string]string{"text": "Shall I go on?"}, false)
		},
		"on a timer": func(d *todoTree) {
			_ = d.e.st.AddTimer(&store.Timer{ProjectID: d.p.ID, ThreadID: d.main.ID, Note: "x", Due: d.now.Add(24 * time.Hour).UnixMilli(), MaxFires: 1}, 3)
		},
		"at work":  func(d *todoTree) { d.status(d.main.ID, "running") },
		"stopped":  func(d *todoTree) { d.status(d.main.ID, "stopped"); d.e.markUserStopped(d.main.ID, false) },
		"archived": func(d *todoTree) { _ = d.e.st.SetArchived(d.main.ID, true) },
		"quiet for over a week": func(d *todoTree) {
			d.now = d.now.Add(8 * 24 * time.Hour)
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newTodoTree(t)
			d.list(d.main.ID, "Fix login")
			d.link("Fix login")
			set(d)
			d.quiet(name)
		})
	}
}

// One wake an hour: what comes up meanwhile waits, then goes in one message; and what was told
// is kept in the database (a restart doesn't repeat it).
func TestTodoWakesOncePerHour(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "Fix login", "Add tests")
	d.link("Fix login")
	_ = d.e.st.LinkTodo(d.main.ID, "Add tests", d.sibl.ID)
	d.status(d.sibl.ID, "running")
	d.woken("the first", "Fix login")
	d.status(d.sibl.ID, "error")
	d.e.sweepTodos()
	d.now = d.now.Add(50 * time.Minute)
	d.e.sweepTodos()
	if got := d.mail(); len(got) != 0 {
		t.Fatalf("a second wake within the hour: %q", got[0].Body)
	}
	d.now = d.now.Add(10 * time.Minute)
	d.e.sweepTodos()
	got := d.mail()
	if len(got) != 1 || !strings.Contains(got[0].Body, "Add tests") || strings.Contains(got[0].Body, "Fix login") {
		t.Fatalf("after the hour: %+v", got)
	}
}

// A turn shown a fact that leaves its list as it was is reminded once; one that updates it isn't.
func TestTodoIgnoredFactReminded(t *testing.T) {
	turn := func(d *todoTree, updates bool) {
		if _, err := d.e.stateNote(d.thread(d.t, d.main.ID)); err != nil {
			d.t.Fatal(err)
		}
		d.e.Emit(d.p.ID, d.main.ID, "run_started", map[string]any{}, false)
		if updates {
			d.e.Emit(d.p.ID, d.main.ID, "todo_update", map[string]any{}, false)
		}
		d.e.todosIgnored(d.thread(d.t, d.main.ID), "end_turn")
	}
	d := newTodoTree(t)
	d.list(d.main.ID, "> Fix login")
	d.link("Fix login")
	turn(d, false)
	got := d.mail()
	if len(got) != 1 || !strings.Contains(got[0].Body, "Fix login") {
		t.Fatalf("reminder: %+v", got)
	}
	turn(d, false)
	d.quiet("reminded already")

	d = newTodoTree(t)
	d.list(d.main.ID, "> Fix login")
	d.link("Fix login")
	turn(d, true)
	d.quiet("it updated its list after it was shown the fact")

	// a tick made during its turn isn't its own update
	d = newTodoTree(t)
	d.list(d.main.ID, "> Fix login", "Write the changelog")
	d.link("Fix login")
	d.pr(d.helper.ID, "app", 9, "merged")
	if _, err := d.e.stateNote(d.thread(t, d.main.ID)); err != nil {
		t.Fatal(err)
	}
	d.e.Emit(d.p.ID, d.main.ID, "run_started", map[string]any{}, false)
	_ = d.e.st.SetArchived(d.helper.ID, true)
	if ok, err := d.e.st.SetThreadDone(d.helper.ID, "user"); !ok || err != nil {
		t.Fatal("mark done", err)
	}
	d.e.tickMerged(d.main.ID)
	if it := d.e.todosOf(d.main); it[0].Status != "completed" {
		t.Fatalf("not ticked: %+v", it)
	}
	d.e.todosIgnored(d.thread(t, d.main.ID), "end_turn")
	if got := d.mail(); len(got) != 1 || !strings.Contains(got[0].Body, "Write the changelog") {
		t.Fatalf("a list only the tick changed: %+v", got)
	}
}

// A linked item is ticked once its agent is done with every request merged; never one that
// only names the request, nor while the agent isn't done or a request isn't merged.
func TestTodoTickedOnMerge(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Fix login", "Release after PR #9")
	d.link("Fix login")
	d.pr(d.helper.ID, "app", 9, "merged")
	d.pr(d.helper.ID, "web", 4, "open")
	d.e.tickMerged(d.main.ID)
	if it := d.e.todosOf(d.main); it[0].Status != "in_progress" {
		t.Fatal("ticked with a request open")
	}
	pr, _ := d.e.st.PullRequest(d.helper.ID, "web")
	pr.State = "merged"
	_ = d.e.st.UpdatePullRequest(pr)
	d.e.tickMerged(d.main.ID)
	if it := d.e.todosOf(d.main); it[0].Status != "in_progress" {
		t.Fatal("ticked before its agent was done")
	}
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "merged", false); err != nil {
		t.Fatal(err)
	}
	it := d.e.todosOf(d.main)
	if it[0].Status != "completed" || it[1].Status != "pending" {
		t.Fatalf("after the merge: %+v", it)
	}
	if evs, _ := d.e.st.RecentEvents(d.main.ID, []string{"todo_update"}, 5); len(evs) != 1 {
		t.Errorf("%d todo_update events, want 1", len(evs))
	}
}

// An item its coordinator completed itself is settled: opened again, the merge before doesn't
// tick it. Nor does one tick an item that wasn't on the list when it landed.
func TestTodoReopenedNotTicked(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "Plan")
	d.link("Fix login")
	_ = d.e.st.LinkTodo(d.main.ID, "Never listed", d.helper.ID)
	_ = d.e.st.SetTodos(d.main.ID, []byte(`[{"content":"Fix login","status":"completed"},{"content":"Plan","status":"pending"}]`))
	d.pr(d.helper.ID, "app", 9, "merged")
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "merged", false); err != nil {
		t.Fatal(err)
	}
	d.list(d.main.ID, "> Fix login", "Never listed")
	d.e.sweepTodos()
	for _, it := range d.e.todosOf(d.main) {
		if it.Status == "completed" {
			t.Errorf("ticked: %+v", it)
		}
	}
}

// An agent that's gone doesn't hold the tick of the one that took its item over.
func TestTodoTickAfterAgentReplaced(t *testing.T) {
	for _, first := range []string{"deleted", "dropped"} {
		d := newTodoTree(t)
		d.list(d.main.ID, "> Fix login")
		p := &store.PendingSpawn{ProjectID: d.p.ID, ThreadID: d.main.ID, Role: "agent", Task: "fix the login"}
		old := &store.Thread{ProjectID: d.p.ID, ParentID: d.main.ID, Kind: "sub", Status: "error"}
		if _, err := d.e.st.AddPendingSpawn(p, 10); err != nil {
			t.Fatal(err)
		}
		if err := d.e.st.CreateThread(old); err != nil {
			t.Fatal(err)
		}
		id, want := old.ID, "outdated: Its agent was deleted"
		if first == "dropped" {
			id, want = p.ID, "outdated: No agent is working on this"
		}
		d.e.linkTodo(d.main, "Fix login", id)
		_, _ = d.e.st.DeleteThreads([]string{old.ID})
		_ = d.e.DropPendingSpawn(p.ID, "later")
		if got := d.checks(d.main.ID); got[0] != want {
			t.Errorf("%s, alone: %q", first, got)
		}
		d.status(d.helper.ID, "running")
		d.e.linkTodo(d.main, "Fix login", d.helper.ID)
		if got := d.checks(d.main.ID); got[0] != "" {
			t.Errorf("%s, another at work: %q", first, got)
		}
		d.status(d.helper.ID, "idle")
		d.pr(d.helper.ID, "app", 9, "merged")
		if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "merged", false); err != nil {
			t.Fatal(err)
		}
		if it := d.e.todosOf(d.main); it[0].Status != "completed" {
			t.Errorf("%s: not ticked", first)
		}
	}
}

// Nor does it give the reason for an item another agent has, before the links are tidied.
func TestTodoGoneAgentGivesNoReason(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Research")
	old := &store.Thread{ProjectID: d.p.ID, ParentID: d.main.ID, Kind: "sub", Status: "error"}
	if err := d.e.st.CreateThread(old); err != nil {
		t.Fatal(err)
	}
	d.link("Research")
	d.e.linkTodo(d.main, "Research", old.ID)
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.e.st.DeleteThreads([]string{old.ID}); err != nil {
		t.Fatal(err)
	}
	if got := d.checks(d.main.ID); !strings.Contains(got[0], "finished") {
		t.Errorf("reads %q", got)
	}
}

// A completed item whose agent ended without a request has nothing left to settle.
func TestTodoLinkEndsWithoutRequest(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Research")
	d.link("Research")
	links := func() int { ls, _ := d.e.st.TodoLinks(d.main.ID); return len(ls) }
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", false); err != nil {
		t.Fatal(err)
	}
	if it := d.e.todosOf(d.main); it[0].Status != "in_progress" || links() != 1 {
		t.Fatalf("open: %+v, %d links", it, links())
	}
	_ = d.e.st.SetTodos(d.main.ID, []byte(`[{"content":"Research","status":"completed"}]`))
	d.e.sweepTodos()
	if links() != 0 {
		t.Error("link kept")
	}
}

// Settled by a merge further down too, with nothing open on the list.
func TestTodoReopenedAfterNestedMerge(t *testing.T) {
	for _, how := range []string{"merge", "sweep"} {
		d := newTodoTree(t)
		d.link("Fix login")
		_ = d.e.st.SetTodos(d.main.ID, []byte(`[{"content":"Fix login","status":"completed"}]`))
		d.pr(d.helper.ID, "app", 9, "merged")
		_ = d.e.st.SetArchived(d.helper.ID, true)
		if ok, err := d.e.st.SetThreadDone(d.helper.ID, "merged"); !ok || err != nil {
			t.Fatal("mark done", err)
		}
		d.pr(d.grand.ID, "web", 4, "merged")
		if how == "merge" {
			d.e.tickAbove(d.grand)
		} else {
			d.e.sweepTodos()
		}
		d.list(d.main.ID, "> Fix login")
		d.e.tickMerged(d.main.ID)
		if it := d.e.todosOf(d.main); it[0].Status != "in_progress" {
			t.Errorf("%s: ticked for the work before", how)
		}
	}
}

// A request of the agent's own agent still open holds the tick.
func TestTodoTickWaitsForSubAgents(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Fix login")
	d.link("Fix login")
	d.pr(d.helper.ID, "app", 9, "merged")
	d.pr(d.grand.ID, "web", 4, "open")
	_ = d.e.st.SetArchived(d.helper.ID, true)
	if ok, err := d.e.st.SetThreadDone(d.helper.ID, "user"); !ok || err != nil {
		t.Fatal("mark done", err)
	}
	d.e.tickMerged(d.main.ID)
	if it := d.e.todosOf(d.main); it[0].Status != "in_progress" {
		t.Fatal("ticked with its agent's agent's request open")
	}
	pr, _ := d.e.st.PullRequest(d.grand.ID, "web")
	pr.State = "merged"
	_ = d.e.st.UpdatePullRequest(pr)
	d.e.tickMerged(d.main.ID)
	if it := d.e.todosOf(d.main); it[0].Status != "completed" {
		t.Fatal("not ticked once all are merged")
	}
}

// A closed request keeps the item open, and a finished agent's coordinator hears of it with its
// next turn.
func TestTodoClosedRequestNotTicked(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Fix login")
	d.link("Fix login")
	d.pr(d.helper.ID, "app", 9, "closed")
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", false); err != nil {
		t.Fatal(err)
	}
	if it := d.e.todosOf(d.main); it[0].Status != "in_progress" {
		t.Fatalf("ticked: %+v", it)
	}
	pr, _ := d.e.st.PullRequest(d.helper.ID, "app")
	if !d.e.tellParentClosed(d.thread(t, d.helper.ID), pr) {
		t.Fatal("not told")
	}
	got, _ := d.e.st.TakeMail(d.main.ID, 5, false)
	if len(got) != 1 || got[0].Kind != store.NoteMail || !strings.Contains(got[0].Body, "closed without being merged") {
		t.Fatalf("note: %+v", got)
	}
}

// A list rewritten from a copy older than the tick keeps the tick; a later turn may reopen the
// item, and it isn't ticked again.
func TestTodoTickSurvivesOldCopy(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Fix login")
	d.link("Fix login")
	d.pr(d.helper.ID, "app", 9, "merged")
	d.e.Emit(d.p.ID, d.main.ID, "run_started", map[string]any{}, false)
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "merged", false); err != nil {
		t.Fatal(err)
	}
	old := []todoItem{{Content: "Fix  login", Status: "in_progress"}, {Content: "Next", Status: "pending"}}
	d.e.keepTicks(d.main, old)
	if old[0].Status != "completed" || old[1].Status != "pending" {
		t.Errorf("an old copy undid the tick: %+v", old)
	}
	d.e.Emit(d.p.ID, d.main.ID, "run_started", map[string]any{}, false)
	d.list(d.main.ID, "> Fix login")
	again := []todoItem{{Content: "Fix login", Status: "in_progress"}}
	d.e.keepTicks(d.main, again)
	d.e.tickMerged(d.main.ID)
	if it := d.e.todosOf(d.main); again[0].Status != "in_progress" || it[0].Status != "in_progress" {
		t.Errorf("reopened after the tick, and ticked again: %+v %+v", again, it)
	}
	d.e.keepTicks(d.main, nil) // it left the list
	if l, _ := d.e.st.TodoLinks(d.main.ID); len(l) != 0 {
		t.Errorf("links kept: %+v", l)
	}
}

// A chat's own step stands still when the chat does.
func TestTodoOwnStep(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.helper.ID, "Read", "> Build", "Test")
	for _, c := range []struct {
		set  func()
		want string
	}{
		{func() { d.status(d.helper.ID, "running") }, ""},
		{func() { d.status(d.helper.ID, "idle") }, "paused: Nothing is running"},
		{func() { d.status(d.grand.ID, "running") }, "waiting: Waiting for its agents"},
		{func() { d.status(d.grand.ID, "idle"); d.pr(d.helper.ID, "app", 9, "open") }, "waiting: PR #9 is open"},
		{func() { d.status(d.helper.ID, "stopped"); d.e.markUserStopped(d.helper.ID, false) }, "paused: Stopped"},
	} {
		c.set()
		if got := d.checks(d.helper.ID); got[0] != "" || got[1] != c.want || got[2] != "" {
			t.Errorf("checks %q, want %q on the step it's on", got, c.want)
		}
	}
	d.quiet("an agent's own list")
}

// The apps are told when a list reads differently though nobody wrote it, once per change, and
// nothing is stored.
func TestTodoChecksGoToTheApps(t *testing.T) {
	d := newTodoTree(t)
	d.list(d.main.ID, "> Fix login")
	d.link("Fix login")
	d.status(d.helper.ID, "running")
	sub := d.e.hub.Subscribe("")
	defer d.e.hub.Unsubscribe(sub)
	next := func() string {
		for {
			select {
			case ev := <-sub.C:
				if ev.Type == "todo_update" {
					return string(ev.Payload)
				}
			default:
				return ""
			}
		}
	}
	d.e.emitTodoChecks(d.p.ID)
	if got := next(); got != "" {
		t.Errorf("nothing to say, and said %s", got)
	}
	d.status(d.helper.ID, "error")
	d.e.emitTodoChecks(d.p.ID)
	if got := next(); !strings.Contains(got, `"check":{"state":"paused"`) {
		t.Errorf("not told: %s", got)
	}
	d.e.emitTodoChecks(d.p.ID)
	if got := next(); got != "" {
		t.Errorf("told twice: %s", got)
	}
	d.status(d.helper.ID, "running")
	d.e.emitTodoChecks(d.p.ID)
	if got := next(); got == "" || strings.Contains(got, "check") {
		t.Errorf("at work again: %q", got)
	}
	if evs, _ := d.e.st.RecentEvents(d.main.ID, []string{"todo_update"}, 5); len(evs) != 0 {
		t.Errorf("stored: %+v", evs)
	}

	// a list as its agent writes it: the apps get the states with it, the stored event stays as written
	d.status(d.helper.ID, "error")
	d.e.Emit(d.p.ID, d.main.ID, "todo_update", json.RawMessage(`{"items":[{"content":"Fix login","status":"in_progress"}]}`), false)
	if got := next(); !strings.Contains(got, `"check":{"state":"paused"`) {
		t.Errorf("written: %s", got)
	}
	if evs, _ := d.e.st.RecentEvents(d.main.ID, []string{"todo_update"}, 5); len(evs) != 1 || strings.Contains(string(evs[0].Payload), "check") {
		t.Errorf("stored: %+v", evs)
	}
	d.status(d.helper.ID, "running") // (its agent starts right after)
	d.e.emitTodoChecks(d.p.ID)
	if got := next(); got == "" || strings.Contains(got, "check") {
		t.Errorf("at work after the write: %q", got)
	}
}

func TestTodoPullsIn(t *testing.T) {
	d := newTodoTree(t)
	d.pr(d.sibl.ID, "app", 9, "open")
	d.pr(d.sibl.ID, "issue-tracker", 7, "open")
	r, err := d.e.todoRecordsOf(d.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]int{
		"Land PR #9": 1, "Land pr#9": 1, "me/app#9": 1, "App #9": 1, "!9": 1, "Merge requests #8 and #9": 1,
		"See https://github.com/me/app/pull/9": 1, "issue-tracker#7": 1, "Close issue #12 with PR #9": 1,
		"Review #9 and #12 PRs": 1, "Land #9 (PR)": 1, "Fix #9 in PR #12": 0, "Close #9 and #8 (issues)": 0,
		"issue #9": 0, "#9 first": 0, "web#9": 0, "https://github.com/me/app/issues/9": 0,
		"Close issues #8 and #9 after PR #12": 0, "PR #99": 0, "Ask Mrs Smith about #9": 0,
	} {
		if prs, _ := r.pullsIn(text); len(prs) != want {
			t.Errorf("%q: %d requests, want %d", text, len(prs), want)
		}
	}
}
