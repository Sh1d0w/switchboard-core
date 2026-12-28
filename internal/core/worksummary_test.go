package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func (b *workBench) project(name string) *workBench {
	b.Helper()
	p := &store.Project{Name: name}
	if err := b.e.st.CreateProject(p); err != nil {
		b.Fatal(err)
	}
	o := &workBench{b.T, b.e, p, nil}
	o.coord = o.thread("", "orchestrator", "", name)
	return o
}

func (b *workBench) summary(projectID string, d *store.AuthDevice) *WorkSummary {
	b.Helper()
	v, err := b.e.WorkSummary(projectID, d)
	if err != nil {
		b.Fatal(err)
	}
	return v
}

func TestWorkSummary(t *testing.T) {
	quiet := newWorkBench(t)
	quiet.report(quiet.agent("implementer", "Dates", "Show dates"), "Each item says when it arrives.", "")
	quiet.see(quiet.view().Cards[0].ID)

	ready := quiet.project("Docs")
	done := ready.agent("implementer", "Search", "Add search")
	ready.pull(done, 7, nil)

	needs := quiet.project("Mobile")
	for i := range 3 {
		_ = needs.e.st.SetThreadStatus(needs.agent("implementer", fmt.Sprintf("Task %d", i), "Do it").ID, "running")
	}
	asking := needs.agent("implementer", "Coupon", "Fix it")
	for i := range 3 {
		needs.ask(asking, fmt.Sprintf("Question %d?", i))
	}

	// without a coordinator: a chat whose agent asks, one at work, one with nothing going on
	bare := &store.Project{Name: "Notes"}
	if err := quiet.e.st.CreateProject(bare); err != nil {
		t.Fatal(err)
	}
	nb := &workBench{t, quiet.e, bare, nil}
	chat := nb.thread("", "chat", "", "Trip")
	nb.ask(nb.thread(chat.ID, "sub", "", "Hotels"), "Which week?")
	_ = nb.e.st.SetThreadStatus(nb.thread("", "chat", "", "Budget").ID, "running")
	nb.thread("", "chat", "", "Idle")

	v := quiet.summary("", nil)
	var order []string
	at := map[string]ProjectSummary{}
	for _, p := range v.Projects {
		order = append(order, p.ProjectID)
		at[p.ProjectID] = p
	}
	if len(order) != 4 || order[2] != ready.p.ID || order[3] != quiet.p.ID {
		t.Errorf("order %v: want the two that need the user, the one with a request, the quiet one", order)
	}
	m := at[needs.p.ID]
	if m.Chat != needs.coord.ID || len(m.Rows) != 3 || m.More != 1 || m.Counts != needs.view().Counts {
		t.Errorf("the busy project: %+v", m)
	}
	if r := m.Rows[0]; r.ID != asking.ID || r.Group != workNeeds || len(r.Asks) != 2 || r.AsksTotal != 3 {
		t.Errorf("its first row: %+v", r)
	}
	if r := at[ready.p.ID].Rows; len(r) != 1 || r[0].Group != workReady || len(r[0].Pulls) != 1 || !r[0].Pulls[0].Ready {
		t.Errorf("the request's row: %+v", r)
	}
	if q := at[quiet.p.ID]; len(q.Rows) != 0 || q.More != 0 {
		t.Errorf("seen work has no row: %+v", q)
	}
	n := at[bare.ID]
	if n.Chat != "" || len(n.Rows) != 2 || n.Rows[0].Kind != "chat" || n.Rows[0].ID != chat.ID || n.Rows[0].AsksTotal != 1 || n.Rows[1].Title != "Budget" ||
		n.Counts != (WorkCounts{Needs: 1, Working: 1}) {
		t.Errorf("no coordinator: %+v", n)
	}
	if one := quiet.summary(needs.p.ID, nil); len(one.Projects) != 1 || one.Projects[0].ProjectID != needs.p.ID {
		t.Errorf("one project: %+v", one.Projects)
	}
	if _, err := quiet.e.WorkSummary("p_nope", nil); err == nil {
		t.Error("a project that isn't there was answered")
	}
	b, _ := json.Marshal(v)
	for _, key := range []string{`"report"`, `"news"`, `"artifacts"`, `"proof"`} {
		if strings.Contains(string(b), key) {
			t.Errorf("%s is in the summary", key)
		}
	}
}

// What needs the user, then what is being worked on, then the rest, the latest activity first in
// each and the kind and id after that, whatever order they come in.
func TestSortRows(t *testing.T) {
	want := []SummaryRow{
		{ID: "asks-new", Group: workNeeds, Updated: 20},
		{ID: "asks-old", Group: workNeeds, Updated: 1},
		{ID: "works-new", Group: workWorking, Updated: 30},
		{Kind: "agent", ID: "works-a", Group: workWorking, Updated: 5},
		{Kind: "agent", ID: "works-b", Group: workWorking, Updated: 5},
		{Kind: "chat", ID: "works-a", Group: workWorking, Updated: 5},
		{ID: "result", Group: workNew, Updated: 90},
		{ID: "merge", Group: workReady, Updated: 80},
		{ID: "result-old", Group: workNew, Updated: 70},
	}
	name := func(rows []SummaryRow) (out []string) {
		for _, r := range rows {
			out = append(out, r.Kind+"/"+r.ID)
		}
		return out
	}
	for shift := range want {
		rows := slices.Concat(want[shift:], want[:shift])
		if sortRows(rows); !slices.Equal(name(rows), name(want)) {
			t.Errorf("from %d: %v, want %v", shift, name(rows), name(want))
		}
	}
}

// A project being worked on comes before one with only a request to merge, and an agent at work
// is placed by its last activity, not by when it was started.
func TestWorkSummaryActiveFirst(t *testing.T) {
	c := newChats(t)
	busy := &workBench{t, c.e, c.p, nil}
	busy.coord = busy.thread("", "orchestrator", "", "Storefront")
	first, second := busy.agent("implementer", "First", "x"), busy.agent("implementer", "Second", "x")
	helper := busy.thread(first.ID, "sub", "", "Helper")
	merge := busy.agent("implementer", "Merge me", "x")
	busy.pull(merge, 7, nil)
	for _, th := range []*store.Thread{first, second, helper} {
		check(t, c.e.st.SetThreadStatus(th.ID, "running"))
	}
	ready := busy.project("Docs")
	ready.pull(ready.agent("implementer", "Search", "x"), 8, nil)
	quiet, still := busy.project("Quiet"), busy.project("Still")
	if still.p.ID < quiet.p.ID {
		quiet, still = still, quiet
	}
	solo := still.thread("", "chat", "", "Solo")
	at := time.Now().UnixMilli()
	if _, err := c.db.Exec(`UPDATE threads SET created=? WHERE project_id IN (?,?)`, at-1e6, quiet.p.ID, still.p.ID); err != nil {
		t.Fatal(err)
	}
	turn := func(th *store.Thread, typ string, ts int64) {
		t.Helper()
		if _, err := c.db.Exec(`INSERT INTO events(project_id,thread_id,type,payload,ts) VALUES(?,?,?,'{}',?)`, th.ProjectID, th.ID, typ, ts); err != nil {
			t.Fatal(err)
		}
	}
	same := func(when string, projects []*workBench, rows ...*store.Thread) {
		t.Helper()
		sum := busy.summary("", nil)
		var got, want []string
		for _, p := range sum.Projects {
			got = append(got, p.ProjectID)
		}
		for _, r := range sum.Projects[0].Rows {
			got = append(got, r.ID)
		}
		for _, p := range projects {
			want = append(want, p.p.ID)
		}
		for _, r := range rows {
			want = append(want, r.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", when, got, want)
		}
	}
	all := []*workBench{busy, ready, quiet, still}
	turn(first, "run_started", at+1000)
	turn(second, "run_started", at+2000)
	same("two at work", all, second, first, merge)
	turn(helper, "run_started", at+3000)
	same("the helper's turn is its agent's activity", all, first, second, merge)

	for _, status := range []string{"stopped", "idle", "stopped"} { // (the app was opened: its container started and stopped)
		check(t, c.e.st.SetThreadStatus(still.coord.ID, status))
		same("a resting coordinator "+status, all, first, second, merge)
	}
	check(t, c.e.st.SetThreadField(second.ID, "title", "Renamed"))
	same("renamed at work", all, first, second, merge)

	turn(solo, "run_finished", at+4000) // (no row any more)
	same("a chat's turn ended", []*workBench{busy, still, ready, quiet}, first, second, merge)
	turn(quiet.coord, "user_message", at+5000)
	same("the user wrote", []*workBench{busy, quiet, still, ready}, first, second, merge)
	still.ask(solo, "Which one?")
	if _, err := c.db.Exec(`UPDATE events SET ts=? WHERE thread_id=? AND type='question'`, at+6000, solo.ID); err != nil {
		t.Fatal(err)
	}
	if r := busy.summary(still.p.ID, nil).Projects[0].Rows[0]; r.ID != solo.ID || r.Updated != at+6000 {
		t.Errorf("the chat that asked: %+v, want it dated %d", r, at+6000)
	}
	for i, typ := range []string{"answer", "approval_resolved"} {
		want := at + 7000 + int64(i)
		turn(solo, typ, want)
		if p := busy.summary(still.p.ID, nil).Projects[0]; p.Updated != want {
			t.Errorf("%s: updated %d, want %d", typ, p.Updated, want)
		}
	}
}

// What no card shows: a failed automation, an urgent alert, the coordinator's own request.
func TestWorkSummaryOtherRows(t *testing.T) {
	b := newWorkBench(t)
	mk := func(name, errText string, on bool) *store.Automation {
		x := &store.Automation{ProjectID: b.p.ID, Name: name, Task: "x", Cron: "0 7 * * *", Mode: "helper", Notify: "never", After: "archive", Enabled: on}
		if err := b.e.st.CreateAutomation(x); err != nil {
			t.Fatal(err)
		}
		if err := b.e.st.SetAutomationError(x.ID, errText); err != nil {
			t.Fatal(err)
		}
		return x
	}
	failed := mk("Nightly", "no machine has room", true)
	mk("Weekly", "", true)
	mk("Off", "no machine has room", false)
	for i, sev := range []string{"urgent", "attention"} {
		if _, err := b.e.feedPost(b.coord, map[string]any{"kind": "alert", "severity": sev, "title": "Alert " + sev, "key": fmt.Sprint("k", i)}); err != nil {
			t.Fatal(err)
		}
	}
	b.pull(b.coord, 9, nil)
	blocked := b.agent("implementer", "Draft", "x")
	b.pull(blocked, 10, func(pr *store.PullRequest) { pr.Checks = "failing" })
	b.see(blocked.ID) // (its news would take the last of the three rows)

	p := b.summary("", nil).Projects[0]
	got := map[string]SummaryRow{}
	for _, r := range p.Rows {
		got[r.Kind] = r
	}
	if r := got["automation"]; r.ID != failed.ID || r.Group != workNeeds || r.Error != "no machine has room" {
		t.Errorf("automation: %+v", r)
	}
	if r := got["alert"]; r.Title != "Alert urgent" || r.Group != workNeeds {
		t.Errorf("alert: %+v", r)
	}
	if r := got["pull"]; r.ID != "storefront#9" || r.Group != workReady || len(r.Pulls) != 1 {
		t.Errorf("request: %+v", r)
	}
	if c := b.view().Counts; p.Counts.Needs != c.Needs+2 || p.Counts.Ready != c.Ready+1 {
		t.Errorf("counts %+v, the cards' %+v", p.Counts, c)
	}
}

// A request ready to merge shows however long ago its agent finished.
func TestWorkSummaryOldRequest(t *testing.T) {
	c := newChats(t)
	b := &workBench{t, c.e, c.p, nil}
	b.coord = c.add(nil, "orchestrator", false, 0, "")
	old := c.add(b.coord, "sub", true, 40, diskFreed)
	b.pull(old, 12, nil)
	c.age(old.ID, 40)
	p := b.summary("", nil).Projects[0]
	if len(b.view().Cards) != 0 || len(p.Rows) != 1 || p.Rows[0].Kind != "pull" || p.Rows[0].ID != "storefront#12" || p.Counts.Ready != 1 {
		t.Errorf("%+v", p)
	}
}

// A request whose review failed isn't ready, with its card or without: the preview refuses it.
func TestWorkSummaryFailedReviewWithoutCard(t *testing.T) {
	c := newChats(t)
	b := &workBench{t, c.e, c.p, nil}
	b.coord = b.thread("", "orchestrator", "", "Storefront")
	a := b.agent("implementer", "API", "x")
	pr := b.pull(a, 214, nil)
	rev := b.agent("reviewer", "Review", "Review "+pr.URL)
	b.e.Emit(b.p.ID, rev.ID, "agent_message", map[string]string{"from": rev.ID, "to": b.coord.ID, "kind": "report", "text": "It breaks.", "verdict": verdictFail}, false)
	c.age(a.ID, 0) // (a minute older than the others)
	c.age(rev.ID, 0)
	for range workLive + 5 {
		b.agent("implementer", "Later", "y")
	}
	if slices.ContainsFunc(b.view().Cards, func(c WorkCard) bool { return c.ID == a.ID }) {
		t.Fatal("test setup: the request still has its card")
	}
	if p := b.summary("", nil).Projects[0]; p.Counts.Ready != 0 || b.preview(pr).Mergeable {
		t.Errorf("a failed reviewer, yet %d ready", p.Counts.Ready)
	}

	c = newChats(t)
	b = &workBench{t, c.e, c.p, nil}
	b.coord = c.add(nil, "orchestrator", false, 0, "")
	old := c.add(b.coord, "sub", true, 40, diskFreed)
	b.stagedProject()
	b.e.Emit(b.p.ID, old.ID, "tool_call", map[string]any{"id": "1", "title": "edit", "kind": "edit", "status": "completed", "input": `{"path":"/work/storefront/a.go"}`}, false)
	check(t, b.e.st.SetSetting(stagesKey(old.ID), `{"slots":["reviewer"],"runs":[{"stage":"reviewer","consult":"tgone","model":"m1","start":1,"end":2,"verdict":"fail","acked":true}]}`))
	pr = b.pull(old, 12, nil)
	c.age(old.ID, 40)
	if p := b.summary("", nil).Projects[0]; p.Counts.Ready != 0 || b.preview(pr).Mergeable {
		t.Errorf("a failed stage, yet %d ready", p.Counts.Ready)
	}
}

// Marking every project's feed read changes every project's rows.
func TestFeedReadAllChangesWork(t *testing.T) {
	b := newWorkBench(t)
	other := b.project("Docs")
	sub := b.e.hub.Subscribe("")
	defer b.e.hub.Unsubscribe(sub)
	b.e.FeedChanged("", "feed", map[string]any{"read_all": true, "project": ""})
	told := map[string]bool{}
	for !told[b.p.ID] || !told[other.p.ID] {
		select {
		case ev := <-sub.C:
			if ev.Type == "work" {
				told[ev.ProjectID] = true
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("told %v", told)
		}
	}
}

// A message and a turn that starts or ends move a project among the others.
func TestActivityChangesWork(t *testing.T) {
	b := newWorkBench(t)
	sub := b.e.hub.Subscribe(b.p.ID)
	defer b.e.hub.Unsubscribe(sub)
	for _, typ := range []string{"user_message", "run_started", "run_finished"} {
		b.e.Emit(b.p.ID, b.coord.ID, typ, map[string]any{}, false)
		for told := false; !told; {
			select {
			case ev := <-sub.C:
				told = ev.Type == "work"
			case <-time.After(30 * time.Second):
				t.Fatalf("no work event after %s", typ)
			}
		}
	}
}

func TestWorkSummaryServer(t *testing.T) {
	b := newWorkBench(t)
	other := b.project("Docs")
	b.e.resourceNotice(store.LocalMachine, "disk", "full", "Disk almost full", "3 GB left")
	for _, id := range []string{b.p.ID, other.p.ID} {
		if err := b.e.st.PutInbox(&store.InboxItem{ProjectID: id, Kind: "mcp_auth", Body: `{"action":"mcp_auth","server_id":"m1","server_name":"Linear"}`}); err != nil {
			t.Fatal(err)
		}
	}
	dev := func(id, scope string) *store.AuthDevice {
		d, err := b.e.st.CreateAuthDevice(id, "Name of "+id, "desktop", scope, nil, store.AuthTokenHash(id))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	me, phone, guest := dev("d_me", "owner"), dev("d_phone", "owner"), dev("d_guest", "device")
	for i, d := range []*store.AuthDevice{phone, me} {
		if _, err := b.e.st.CreateAuthConfirmation(fmt.Sprintf("ac_%d", i), d.ID, "Add a machine", "POST", "/api/v1/machines", "", 1e11); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.e.st.CreateAuthConfirmation("ac_old", phone.ID, "Late", "POST", "/api/v1/machines", "", -1e9); err != nil {
		t.Fatal(err)
	}
	s := b.summary("", me).Server
	kinds := map[string]int{} // (made in the same millisecond: in no set order)
	for _, it := range s.Items {
		kinds[it.Kind]++
	}
	if len(s.Items) != 2 || kinds["resource"] != 1 || kinds["mcp_auth"] != 1 {
		t.Errorf("items: %+v", s.Items)
	}
	if len(s.Approvals) != 1 || s.Approvals[0].ID != "ac_0" || s.Approvals[0].DeviceName != "Name of d_phone" {
		t.Errorf("approvals: %+v", s.Approvals)
	}
	for _, d := range []*store.AuthDevice{guest, nil} {
		if s := b.summary("", d).Server; len(s.Approvals) != 0 || len(s.Items) != 2 {
			t.Errorf("not an Owner's device: %+v", s)
		}
	}
}

// The worst case: 4 projects of 30 agents, each project's 4000 events all long reports.
func BenchmarkWorkSummary(b *testing.B) {
	dir := b.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	e, err := New(Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	text, _ := json.Marshal(map[string]string{"kind": "report", "text": strings.Repeat("What changed and how it was checked. ", 40)})
	for range 4 {
		p := &store.Project{Name: "Storefront"}
		if err := st.CreateProject(p); err != nil {
			b.Fatal(err)
		}
		coord := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "idle"}
		if err := st.CreateThread(coord); err != nil {
			b.Fatal(err)
		}
		for range 30 {
			th := &store.Thread{ProjectID: p.ID, ParentID: coord.ID, Kind: "sub", Status: "idle"}
			if err := st.CreateThread(th); err != nil {
				b.Fatal(err)
			}
			for range 4000 / 30 {
				if err := st.AppendEvent(&store.Event{ProjectID: p.ID, ThreadID: th.ID, Type: "agent_message", Payload: text}); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	for b.Loop() {
		if _, err := e.WorkSummary("", nil); err != nil {
			b.Fatal(err)
		}
	}
}

// A chat outside the coordinator's team is one row and one count: its card's.
func TestWorkSummaryStandaloneChatOnce(t *testing.T) {
	b := newWorkBench(t)
	chat := b.thread("", "chat", "", "Settings page")
	is := func(when, group string) {
		t.Helper()
		p, c := b.summary(b.p.ID, nil).Projects[0], b.view().Counts
		if len(p.Rows) != 1 || p.Rows[0].ID != chat.ID || p.Rows[0].Kind != "agent" || p.Rows[0].Group != group || p.Counts != c {
			t.Errorf("%s: rows %+v, counts %+v, the cards' %+v", when, p.Rows, p.Counts, c)
		}
	}
	check(t, b.e.st.SetThreadStatus(chat.ID, "running"))
	is("at work", workWorking)
	it := b.ask(chat, "Tabs or a list?")
	is("asking", workNeeds)
	b.answer(it, "Tabs")
	_ = b.e.st.DropMail(chat.ID) // (its turn took the answer)
	b.turn(chat, 0, "The settings page has tabs now.", "end_turn")
	check(t, b.e.st.SetThreadStatus(chat.ID, "idle"))
	is("finished", workNew)
	b.pull(chat, 9, nil)
	is("a request", workReady)
}
