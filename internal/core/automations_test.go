package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestTimetableInItsTimeZone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no tzdata")
	}
	// 09:00 New York every day, across the spring change (8 March 2026): 14:00 then 13:00 UTC
	from := time.Date(2026, 3, 7, 10, 0, 0, 0, ny)
	got, err := nextRuns("0 9 * * *", 0, "America/New_York", from, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-03-08T13:00:00Z", "2026-03-09T13:00:00Z", "2026-03-10T13:00:00Z"}
	for i, w := range want {
		if g := got[i].UTC().Format(time.RFC3339); g != w {
			t.Errorf("run %d: %s, want %s", i, g, w)
		}
	}
	// 02:30 doesn't exist on the spring day: that day is skipped, never run twice or looped on
	got, _ = nextRuns("30 2 * * *", 0, "America/New_York", time.Date(2026, 3, 7, 12, 0, 0, 0, ny), 2)
	if len(got) != 2 || got[0].In(ny).Day() != 9 || got[1].In(ny).Day() != 10 {
		t.Errorf("spring gap: %v", got)
	}
	// the autumn change (1 November 2026): 09:00 local is 13:00 then 14:00 UTC
	got, _ = nextRuns("0 9 * * *", 0, "America/New_York", time.Date(2026, 10, 31, 8, 0, 0, 0, ny), 2)
	if got[0].UTC().Hour() != 13 || got[1].UTC().Hour() != 14 {
		t.Errorf("autumn: %v", got)
	}
	// the same timetable in two zones runs at different moments
	a, _ := nextRuns("0 9 * * *", 0, "Europe/Sofia", from, 1)
	b, _ := nextRuns("0 9 * * *", 0, "Asia/Tokyo", from, 1)
	if a[0].Equal(b[0]) {
		t.Error("time zone ignored")
	}
	if _, err := nextRuns("0 9 * * *", 0, "Mars/Olympus", from, 1); err == nil {
		t.Error("bad zone accepted")
	}
	// a one-off: once, then never
	at := time.Now().Add(time.Hour).UnixMilli()
	if got, _ := nextRuns("", at, "UTC", time.Now(), 3); len(got) != 1 || got[0].UnixMilli() != at {
		t.Errorf("once: %v", got)
	}
	if got, _ := nextRuns("", at, "UTC", time.Now().Add(2*time.Hour), 3); len(got) != 0 {
		t.Errorf("once after its time: %v", got)
	}
}

func TestFrequencyLimit(t *testing.T) {
	for _, c := range []struct {
		cron string
		ok   bool
	}{
		{"*/5 * * * *", false}, {"0,5 * * * *", false}, {"0,10 9 * * 1", false}, {"* * * * *", false},
		{"*/15 * * * *", true}, {"0 * * * *", true}, {"0 9 * * 1-5", true}, {"0,15,30,45 * * * *", true}, {"0 3 29 2 *", true},
	} {
		err := checkTimetable(c.cron, 0, "Europe/Sofia")
		if (err == nil) != c.ok {
			t.Errorf("%q: %v", c.cron, err)
		}
		if err != nil && !c.ok && !strings.Contains(err.Error(), "at most every 15 minutes") {
			t.Errorf("%q: unclear message %q", c.cron, err)
		}
	}
	if err := checkTimetable("0 9 * * *", time.Now().Add(time.Hour).UnixMilli(), ""); err == nil {
		t.Error("cron and once together accepted")
	}
	if err := checkTimetable("", 0, ""); err == nil {
		t.Error("no timetable accepted")
	}
}

func TestPresetsRoundTrip(t *testing.T) {
	for _, c := range []struct {
		p    Preset
		cron string
		says string
	}{
		{Preset{Kind: "hourly", Minute: 0, Every: 1}, "0 * * * *", "Every hour at :00"},
		{Preset{Kind: "hourly", Minute: 30, Every: 4}, "30 */4 * * *", "Every 4 hours at :30"},
		{Preset{Kind: "daily", Minute: 5, Hour: 3}, "5 3 * * *", "Every day at 03:05"},
		{Preset{Kind: "weekdays", Minute: 0, Hour: 9}, "0 9 * * 1-5", "Every weekday at 09:00"},
		{Preset{Kind: "weekly", Minute: 0, Hour: 9, Days: []int{1}}, "0 9 * * 1", "Every Monday at 09:00"},
		{Preset{Kind: "weekly", Minute: 15, Hour: 18, Days: []int{0, 3, 5}}, "15 18 * * 0,3,5", "Every Sunday, Wednesday and Friday at 18:15"},
		{Preset{Kind: "monthly", Minute: 0, Hour: 6, Day: 31}, "0 6 31 * *", "Monthly on day 31 at 06:00"},
		{Preset{Kind: "cron", Cron: "0 9 1-7 * 1"}, "0 9 1-7 * 1", "Cron 0 9 1-7 * 1"},
	} {
		if got := c.p.cron(); got != c.cron {
			t.Errorf("%+v: cron %q, want %q", c.p, got, c.cron)
		}
		back := presetOf(c.cron)
		if back.Kind != c.p.Kind || back.Minute != c.p.Minute || back.Hour != c.p.Hour || back.Day != c.p.Day ||
			!slices.Equal(back.Days, c.p.Days) || (c.p.Kind == "hourly" && back.Every != c.p.Every) {
			t.Errorf("%q read as %+v, want %+v", c.cron, back, c.p)
		}
		if got := describeTimetable(c.cron, 0, "Europe/Sofia"); got != c.says+" (Europe/Sofia)" {
			t.Errorf("%q says %q", c.cron, got)
		}
	}
	if got := presetOf("0 9 * * 7"); got.Kind != "weekly" || !slices.Equal(got.Days, []int{0}) {
		t.Errorf("7 is Sunday: %+v", got)
	}
	for _, other := range []string{"*/20 * * * *", "0 9 * 1 *", "0 9-17 * * *", "0 */5 * * *"} {
		if p := presetOf(other); p.Kind != "cron" {
			t.Errorf("%q read as %+v", other, p)
		}
	}
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC).UnixMilli()
	if got := describeTimetable("", at, "UTC"); got != "Once, on Tue 1 Dec 2026 at 09:30 (UTC)" {
		t.Errorf("once says %q", got)
	}
	if got := describeTimetable("0 3 * * *", 0, ""); !strings.HasSuffix(got, "(server time)") {
		t.Errorf("legacy says %q", got)
	}
}

// autoProject is a project with three repositories, a model and its main chat.
func autoProject(t *testing.T) (*Engine, *store.Project, *store.Thread) {
	t.Helper()
	e := newTestEngine(t)
	pv, err := e.st.CreateProvider("pv", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SyncModels(pv.ID, []string{"m"}, nil); err != nil {
		t.Fatal(err)
	}
	// (no machine has the label: a run's chat is made but never started here)
	p := &store.Project{Name: "auto", DefaultModel: pv.ID + "/m", Repos: []store.Repo{{Name: "api"}, {Name: "web"}, {Name: "docs"}}, MachineLabels: []string{"nowhere"}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	main, err := e.MainThread(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return e, p, main
}

func newAuto(t *testing.T, e *Engine, x store.Automation) *store.Automation {
	t.Helper()
	if x.Task == "" {
		x.Task = "Check the dependencies"
	}
	if x.Name == "" {
		x.Name = "Nightly deps"
	}
	if x.Cron == "" && x.OnceAt == 0 {
		x.Cron = "0 * * * *"
	}
	if x.TZ == "" {
		x.TZ = "UTC"
	}
	x.Enabled = true
	if err := e.CreateAutomation(&x, ""); err != nil {
		t.Fatal(err)
	}
	return &x
}

// TestAutomationModeAgent: "agent" is the mode's name everywhere people and agents read it;
// the stored and sent value stays "helper", which the released apps compare against (and still
// send).
func TestAutomationModeAgent(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "n", Task: "x", Cron: "0 3 * * *", Mode: "agent"})
	if x.Mode != "helper" {
		t.Fatalf("created as agent: %+v", x)
	}
	for _, in := range []string{"agent", "helper"} {
		mode := in
		if got, err := e.UpdateAutomation(x.ID, AutomationPatch{Mode: &mode}, -1, ""); err != nil || got.Mode != "helper" {
			t.Errorf("mode %q: %v %+v", in, err, got)
		}
	}
	bad := "solo"
	if _, err := e.UpdateAutomation(x.ID, AutomationPatch{Mode: &bad}, -1, ""); err == nil || err.Error() != "mode must be agent or chat" {
		t.Errorf("bad mode: %v", err)
	}
	if modeName("helper") != "agent" || modeName("chat") != "chat" {
		t.Error("modeName")
	}
	for _, d := range automationTools {
		if d.Name != "automation_save" {
			continue
		}
		mode := d.InputSchema["properties"].(map[string]any)["mode"].(map[string]any)
		if !slices.Equal(mode["enum"].([]string), []string{"agent", "chat"}) || !strings.HasPrefix(mode["description"].(string), "agent (default)") {
			t.Errorf("the tool's mode: %v", mode)
		}
	}
}

func TestAutomationSaveChecks(t *testing.T) {
	e, p, _ := autoProject(t)
	for name, x := range map[string]store.Automation{
		"no name":     {ProjectID: p.ID, Task: "x", Cron: "0 3 * * *"},
		"no task":     {ProjectID: p.ID, Name: "n", Cron: "0 3 * * *"},
		"bad cron":    {ProjectID: p.ID, Name: "n", Task: "x", Cron: "0 3 *"},
		"too often":   {ProjectID: p.ID, Name: "n", Task: "x", Cron: "*/5 * * * *"},
		"bad zone":    {ProjectID: p.ID, Name: "n", Task: "x", Cron: "0 3 * * *", TZ: "Nowhere/Here"},
		"bad repo":    {ProjectID: p.ID, Name: "n", Task: "x", Cron: "0 3 * * *", Repos: []string{"nope"}},
		"bad model":   {ProjectID: p.ID, Name: "n", Task: "x", Cron: "0 3 * * *", Model: "pv_x/y"},
		"bad mode":    {ProjectID: p.ID, Name: "n", Task: "x", Cron: "0 3 * * *", Mode: "solo"},
		"once passed": {ProjectID: p.ID, Name: "n", Task: "x", OnceAt: time.Now().Add(-time.Hour).UnixMilli(), Enabled: true},
		"no project":  {ProjectID: "p_none", Name: "n", Task: "x", Cron: "0 3 * * *"},
	} {
		if err := e.CreateAutomation(&x, ""); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: " Nightly  deps ", Cron: "0  3 * * *", Repos: []string{"web", "web"}})
	if x.Name != "Nightly  deps" || x.Cron != "0 3 * * *" || !slices.Equal(x.Repos, []string{"web"}) || x.Mode != "helper" || x.Notify != "attention" || x.After != "archive" || x.CreatedBy != "user" {
		t.Errorf("not normalised: %+v", x)
	}
	// a change bumps the rev; a stale rev is refused; switching it isn't a change
	name := "Deps"
	got, err := e.UpdateAutomation(x.ID, AutomationPatch{Name: &name}, 0, "")
	if err != nil || got.Rev != 1 {
		t.Fatalf("update: %v %+v", err, got)
	}
	if _, err := e.UpdateAutomation(x.ID, AutomationPatch{Name: &name}, 0, ""); !errors.Is(err, store.ErrConflict) {
		t.Errorf("stale rev: %v", err)
	}
	off := false
	if got, _ := e.UpdateAutomation(x.ID, AutomationPatch{Enabled: &off}, -1, ""); got.Rev != 2 || got.Enabled { // (switching is a change too)
		t.Errorf("switch: %+v", got)
	}
	// once instead of cron, and back
	at := time.Now().Add(2 * time.Hour).UnixMilli()
	on := true
	if got, err := e.UpdateAutomation(x.ID, AutomationPatch{OnceAt: &at, Enabled: &on}, -1, ""); err != nil || got.Cron != "" || got.OnceAt != at || len(got.Next) != 1 {
		t.Errorf("to once: %v %+v", err, got)
	}
	cron := "0 9 * * 1-5"
	if got, err := e.UpdateAutomation(x.ID, AutomationPatch{Cron: &cron}, -1, ""); err != nil || got.OnceAt != 0 || got.Cron != cron || len(got.Next) != 3 {
		t.Errorf("to cron: %v %+v", err, got)
	}
}

func TestAutomationModes(t *testing.T) {
	e, p, main := autoProject(t)
	h := newAuto(t, e, store.Automation{ProjectID: p.ID, Repos: []string{"web"}})
	child, run, err := e.RunAutomation(h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if child.Kind != "sub" || child.ParentID != main.ID || child.Automation != h.ID || !strings.HasPrefix(child.Title, "Nightly deps · ") {
		t.Errorf("helper run: %+v", child)
	}
	if run.Status != "starting" || run.Trigger != "manual" || run.ThreadID != child.ID {
		t.Errorf("run %+v", run)
	}
	evs, _ := e.st.Events(p.ID, main.ID, 0, 0)
	ran := false
	for _, ev := range evs {
		ran = ran || (ev.Type == "automation_ran" && strings.Contains(string(ev.Payload), child.ID))
	}
	if !ran {
		t.Error("no automation_ran in the coordinator's chat")
	}

	c := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Own", Mode: "chat"})
	own, _, err := e.RunAutomation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if own.Kind != "chat" || own.ParentID != "" || own.Automation != c.ID || own.ModelID != p.DefaultModel {
		t.Errorf("chat run: %+v", own)
	}
	// its instructions don't make the turn the user's
	mails, _ := e.st.TakeMail(own.ID, 10, true)
	if len(mails) != 1 || mails[0].FromThread == "user" || !strings.Contains(mails[0].Body, "Check the dependencies") {
		t.Fatalf("mail %+v", mails)
	}
	g, _ := e.st.ConfirmMail(own.ID, []int64{mails[0].ID})
	if g.User || g.Push || g.PR {
		t.Errorf("an automation's turn has the user's permission: %+v", g)
	}
}

func TestRepoSubset(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Repos: []string{"web", "docs"}})
	child, _, err := e.RunAutomation(x.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := e.st.Thread(child.ID)
	if !slices.Equal(cur.Repos, []string{"web", "docs"}) {
		t.Fatalf("stored repos %v", cur.Repos)
	}
	spec, err := e.chatSpec(context.Background(), cur, p)
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Only || !slices.Equal(spec.Repos, []string{"web", "docs"}) {
		t.Errorf("spec repos %v only=%v", spec.Repos, spec.Only)
	}
	var names []string
	for _, r := range specRepos(t, spec) {
		names = append(names, r.Name)
	}
	if !slices.Equal(names, []string{"web", "docs"}) {
		t.Errorf("SB_REPOS %v", names)
	}
	args := strings.Join(containerArgs(spec, ChatPaths{Repos: "/R", Upstream: "/U", Memory: "/M"}, "h", "img", 1, 1), " ")
	if strings.Contains(args, "/R:/sb/repos ") || strings.Contains(args, "api.git") || !strings.Contains(args, "/R/web.git:/sb/repos/web.git") || !strings.Contains(args, "/R/docs.git:/sb/repos/docs.git") {
		t.Errorf("mounts: %s", args)
	}
	// a helper-mode run is itself a helper, so it can't start helpers (two levels only)
	if _, err := e.spawn(cur, "checker", "check the docs", "", store.Grant{}); err == nil {
		t.Error("a helper-mode run started a helper")
	}
	// a chat-mode run is a top-level chat: a helper it starts is limited the same way (but isn't
	// the automation's run)
	own := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Own subset", Mode: "chat", Repos: []string{"web", "docs"}})
	ownRun, _, err := e.RunAutomation(own.ID)
	if err != nil {
		t.Fatal(err)
	}
	ownRun, _ = e.st.Thread(ownRun.ID)
	sub, err := e.spawn(ownRun, "checker", "check the docs", "", store.Grant{})
	if err != nil {
		t.Fatal(err)
	}
	sub, _ = e.st.Thread(sub.ID)
	subSpec, err := e.chatSpec(context.Background(), sub, p)
	if err != nil || !subSpec.Only || !slices.Equal(subSpec.Repos, []string{"web", "docs"}) || sub.Automation != "" {
		t.Errorf("run's helper: %v %v only=%v automation=%q", err, subSpec.Repos, subSpec.Only, sub.Automation)
	}
	// every repository (none chosen): the whole directory, as for any chat
	all := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "All"})
	c2, _, _ := e.RunAutomation(all.ID)
	c2, _ = e.st.Thread(c2.ID)
	spec2, _ := e.chatSpec(context.Background(), c2, p)
	if spec2.Only || len(spec2.Repos) != 3 {
		t.Errorf("all repos: %v", spec2.Repos)
	}
	// the chosen repositories leave the project: the chat can't start rather than see them all
	p.Repos = []store.Repo{{Name: "api"}}
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.chatSpec(context.Background(), cur, p); err == nil {
		t.Error("a run whose repositories are gone starts with all of them")
	}
	if _, _, err := e.RunAutomation(x.ID); err == nil {
		t.Error("an automation whose repositories are gone started")
	}
	runs, _ := e.st.Runs(x.ID, 0)
	if runs[0].Status != "start_failed" || !strings.Contains(runs[0].Error, "web, docs") {
		t.Errorf("run %+v", runs[0])
	}
}

func TestGrantFromToggles(t *testing.T) {
	e, p, main := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID})
	run := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub", Automation: x.ID}
	if err := e.st.CreateThread(run); err != nil {
		t.Fatal(err)
	}
	if g := e.automationGrant(run, store.Grant{}); g.Push || g.PR {
		t.Errorf("off: %+v", g)
	}
	r := &store.AutomationRun{AutomationID: x.ID, ProjectID: p.ID, ThreadID: run.ID, Trigger: "schedule", Status: "running"}
	if err := e.st.AddRun(r); err != nil {
		t.Fatal(err)
	}
	push := true
	if _, err := e.UpdateAutomation(x.ID, AutomationPatch{AllowPush: &push}, -1, ""); err != nil {
		t.Fatal(err)
	}
	if g := e.automationGrant(run, store.Grant{}); !g.Push || g.PR {
		t.Errorf("push: %+v", g)
	}
	no, pr := false, true
	if _, err := e.UpdateAutomation(x.ID, AutomationPatch{AllowPush: &no, AllowPR: &pr}, -1, ""); err != nil {
		t.Fatal(err)
	}
	if g := e.automationGrant(run, store.Grant{}); !g.Push || !g.PR {
		t.Errorf("pr (which pushes): %+v", g)
	}
	if g := e.automationGrant(main, store.Grant{}); g.Push || g.PR {
		t.Errorf("another chat: %+v", g)
	}
	// only while the run is going: what the chat does later has no such permission
	r.Status = "done"
	_ = e.st.UpdateRun(r)
	if g := e.automationGrant(run, store.Grant{}); g.Push || g.PR {
		t.Errorf("after the run: %+v", g)
	}
}

// lastAutomationEvent is the newest `automation` event with action "run" of the project.
func lastRunEvent(t *testing.T, e *Engine, projectID string) map[string]any {
	t.Helper()
	evs, _ := e.st.Events(projectID, "", 0, 0)
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type == "automation" {
			var p map[string]any
			_ = json.Unmarshal(evs[i].Payload, &p)
			if p["action"] == "run" {
				return p
			}
		}
	}
	t.Fatal("no run event")
	return nil
}

func TestRunFollowsItsChat(t *testing.T) {
	e, p, _ := autoProject(t)
	for _, c := range []struct {
		name, mode, notify, after string
		ask                       bool   // it asks the user before finishing
		end                       string // the chat's last status
		want                      string
		archived, notified        bool
	}{
		{"chat done archive", "chat", "attention", "archive", false, "idle", "done", true, false},
		{"chat done keep", "chat", "always", "keep", false, "idle", "done", false, true},
		{"helper reported", "helper", "never", "archive", false, "done", "done", true, false},
		{"needs the user", "chat", "attention", "archive", true, "idle", "needs_you", false, true},
		{"failed", "helper", "attention", "archive", false, "error", "error", false, true},
		{"stopped quietly", "chat", "never", "archive", false, "stopped", "stopped", false, false},
	} {
		x := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: c.name, Mode: c.mode, Notify: c.notify, After: c.after})
		th, run, err := e.RunAutomation(x.ID)
		if err != nil {
			t.Fatal(err)
		}
		e.statusChanged(th.ID, "starting")
		e.statusChanged(th.ID, "idle") // its container is up; its turn hasn't begun
		if r, _ := e.st.Run(run.ID); r.Status != "starting" {
			t.Errorf("%s: %s before its turn began", c.name, r.Status)
		}
		e.statusChanged(th.ID, "running")
		if r, _ := e.st.Run(run.ID); r.Status != "running" {
			t.Errorf("%s: %s, want running", c.name, r.Status)
		}
		if c.ask {
			if err := e.st.PutInbox(&store.InboxItem{ProjectID: p.ID, ThreadID: th.ID, Kind: "question", Body: "which branch?"}); err != nil {
				t.Fatal(err)
			}
		}
		e.statusChanged(th.ID, c.end)
		r, _ := e.st.Run(run.ID)
		if r.Status != c.want || r.Ended == 0 {
			t.Errorf("%s: run %+v, want %s", c.name, r, c.want)
		}
		if cur, _ := e.st.Thread(th.ID); cur.Archived != c.archived {
			t.Errorf("%s: archived=%v", c.name, cur.Archived)
		}
		ev := lastRunEvent(t, e, p.ID)
		if (ev["notify"] == true) != c.notified {
			t.Errorf("%s: notify=%v", c.name, ev["notify"])
		}
		if c.ask { // the user answers; it finishes
			its, _ := e.st.Inbox(true)
			for _, it := range its {
				_, _ = e.st.AnswerInbox(it.ID, "main")
			}
			e.statusChanged(th.ID, "running")
			e.statusChanged(th.ID, "idle")
			if r, _ := e.st.Run(run.ID); r.Status != "done" || !r.Answered {
				t.Errorf("answered: %+v", r)
			}
		}
	}
	// a helper that reports stays open when its automation keeps runs open
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Kept", After: "keep"})
	th, _, _ := e.RunAutomation(x.ID)
	if !e.keepRunOpen(th) {
		t.Error("keep: archived on report")
	}
	y := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Archived"})
	th2, _, _ := e.RunAutomation(y.ID)
	if e.keepRunOpen(th2) {
		t.Error("archive: kept on report")
	}
}

func TestDueOverlapAndOnce(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Cron: "0 * * * *"})
	now := time.Now()
	e.dueAutomations(now) // not due yet
	if runs, _ := e.st.Runs(x.ID, 0); len(runs) != 0 {
		t.Fatalf("ran early: %+v", runs)
	}
	e.dueAutomations(now.Add(61 * time.Minute))
	runs, _ := e.st.Runs(x.ID, 0)
	if len(runs) != 1 || runs[0].Status != "starting" || runs[0].Trigger != "schedule" {
		t.Fatalf("due: %+v", runs)
	}
	e.statusChanged(runs[0].ThreadID, "running")
	// it comes due again while the first run is still going: skipped, and not again and again
	e.dueAutomations(now.Add(121 * time.Minute))
	e.dueAutomations(now.Add(122 * time.Minute))
	runs, _ = e.st.Runs(x.ID, 0)
	if len(runs) != 2 || runs[0].Status != "skipped" {
		t.Fatalf("overlap: %+v", runs)
	}
	// one-off: runs once, then it's switched off
	at := now.Add(30 * time.Minute)
	o := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Once", OnceAt: at.UnixMilli(), Mode: "chat"})
	e.dueAutomations(now)
	e.dueAutomations(at.Add(time.Minute))
	e.dueAutomations(at.Add(2 * time.Minute))
	runs, _ = e.st.Runs(o.ID, 0)
	cur, _ := e.st.Automation(o.ID)
	if len(runs) != 1 || cur.Enabled {
		t.Errorf("once: runs %+v enabled %v", runs, cur.Enabled)
	}
	cur.OnceAt = time.Now().Add(-time.Minute).UnixMilli() // (its time has really passed)
	if err := e.st.UpdateAutomation(cur, -1); err != nil {
		t.Fatal(err)
	}
	if err := e.SetAutomationEnabled(o.ID, true, "user", ""); err == nil {
		t.Error("a one-off whose time passed switched back on")
	}
	// a start that fails for now (the helper limit) is retried later, as the same run, and
	// the user is told once; a run by hand meanwhile doesn't reset the count
	busy := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Busy", Cron: "0 * * * *"})
	main, _ := e.MainThread(p.ID)
	for i := 0; i < 4; i++ {
		_ = e.st.CreateThread(&store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub", Status: "running"})
	}
	e.dueAutomations(now.Add(61 * time.Minute))
	e.dueAutomations(now.Add(62 * time.Minute)) // too soon to try again
	_, _, _ = e.RunAutomation(busy.ID)          // by hand: fails too, its own row
	e.retries.Delete(busy.ID)
	e.dueAutomations(now.Add(70 * time.Minute))
	runs, _ = e.st.Runs(busy.ID, 0)
	if len(runs) != 2 || runs[1].Status != "start_failed" || runs[1].Attempts != 2 || runs[1].Trigger != "schedule" || runs[0].Trigger != "manual" {
		t.Errorf("failed start: %+v", runs)
	}
	notices := func(id string) int {
		n := 0
		its, _ := e.st.Inbox(true)
		for _, it := range its {
			if it.Kind == "automation" && strings.Contains(it.Body, id) {
				n++
			}
		}
		return n
	}
	if n := notices(busy.ID); n != 1 {
		t.Errorf("%d notices", n)
	}
	// a start that can't work until the user changes something isn't retried, and is told
	// once even when it comes due again
	p.DefaultModel = ""
	_ = e.st.UpdateProject(p)
	f := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Fails", Mode: "chat", Cron: "0 * * * *"})
	e.dueAutomations(now.Add(61 * time.Minute))
	if _, waiting := e.retries.Load(f.ID); waiting {
		t.Error("a broken start is retried")
	}
	e.dueAutomations(now.Add(66 * time.Minute)) // not again before its next time
	e.dueAutomations(now.Add(121 * time.Minute))
	runs, _ = e.st.Runs(f.ID, 0)
	if len(runs) != 2 || runs[0].Status != "start_failed" || runs[0].Ended == 0 || runs[0].Attempts != 1 {
		t.Errorf("broken start: %+v", runs)
	}
	if n := notices(f.ID); n != 1 {
		t.Errorf("broken: %d notices", n)
	}
	// it can always be paused
	off := false
	if _, err := e.UpdateAutomation(f.ID, AutomationPatch{Enabled: &off}, -1, ""); err != nil {
		t.Errorf("pausing a broken automation: %v", err)
	}
}

func TestRunHistoryKeepsFiftyAndGoesWithIt(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID})
	y := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "Other"})
	for i := 0; i < store.RunsKept+7; i++ {
		_ = e.st.AddRun(&store.AutomationRun{AutomationID: x.ID, ProjectID: p.ID, Trigger: "schedule", Status: "skipped"})
	}
	_ = e.st.AddRun(&store.AutomationRun{AutomationID: y.ID, ProjectID: p.ID, Trigger: "manual", Status: "done", ThreadID: "t_gone"})
	runs, _ := e.st.Runs(x.ID, 200)
	if len(runs) != store.RunsKept || runs[0].ID < runs[1].ID {
		t.Errorf("%d runs kept", len(runs))
	}
	if ry, _ := e.st.Runs(y.ID, 0); len(ry) != 1 || !ry[0].ThreadGone {
		t.Errorf("other: %+v", ry)
	}
	if err := e.DeleteAutomation(x.ID, "user", ""); err != nil {
		t.Fatal(err)
	}
	if runs, _ := e.st.Runs(x.ID, 0); len(runs) != 0 {
		t.Errorf("%d runs after delete", len(runs))
	}
	if _, err := e.st.DeleteProject(p.ID); err != nil {
		t.Fatal(err)
	}
	if runs, _ := e.st.Runs(y.ID, 0); len(runs) != 0 {
		t.Errorf("%d runs after the project went", len(runs))
	}
	if xs, _ := e.st.Automations(p.ID); len(xs) != 0 {
		t.Errorf("automations after the project went: %v", xs)
	}
}

func TestAutomationToolsAreTheUsersOwn(t *testing.T) {
	e, p, main := autoProject(t)
	has := func(th *store.Thread, name string) bool {
		for _, d := range e.toolsFor(th) {
			if d.Name == name {
				return true
			}
		}
		return false
	}
	helper := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub", Role: "x"}
	standalone := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	x := newAuto(t, e, store.Automation{ProjectID: p.ID})
	runChat := &store.Thread{ProjectID: p.ID, Kind: "chat", Automation: x.ID}
	for _, th := range []*store.Thread{helper, standalone, runChat} {
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	save := map[string]any{"name": "Daily summary", "task": "Summarise yesterday's commits", "cron": "0 9 * * 1-5", "tz": "Europe/Sofia", "reason": "the user asked"}
	for _, th := range []*store.Thread{helper, runChat} {
		for _, name := range []string{"automation_list", "automation_save", "automation_pause", "automation_delete"} {
			if has(th, name) {
				t.Errorf("%s has %s", th.Kind, name)
			}
		}
		turn(t, e, th, "user", "user") // even when the user writes in it
		if _, err := tool(t, e, th, "automation_save", save); err == nil {
			t.Errorf("%s (automation %q) saved", th.Kind, th.Automation)
		}
	}
	for _, th := range []*store.Thread{main, standalone} {
		if !has(th, "automation_save") {
			t.Errorf("%s lacks automation_save", th.Kind)
		}
	}
	// a turn the user didn't start: nothing changes
	for _, c := range []struct{ from, kind string }{{helper.ID, "report"}, {"t_other", "agent"}, {"user", "system"}, {"automation", "system"}} {
		turn(t, e, main, c.from, c.kind)
		for _, name := range []string{"automation_save", "automation_pause", "automation_delete"} {
			if _, err := tool(t, e, main, name, map[string]any{"id": x.ID, "reason": "r", "name": "n", "task": "t", "cron": "0 9 * * *"}); !errors.Is(err, errNotAskedAutomation) {
				t.Errorf("%s in a turn from %s/%s: %v", name, c.from, c.kind, err)
			}
		}
	}
	if out, err := tool(t, e, main, "automation_list", nil); err != nil || !strings.Contains(out, x.ID) {
		t.Errorf("list: %v %s", err, out)
	}

	// the user asks: a proposal (never the push toggles), approved as proposed
	turn(t, e, main, "user", "user")
	withPush := map[string]any{"allow_push": true, "allow_pr": true}
	for k, v := range save {
		withPush[k] = v
	}
	out, err := tool(t, e, main, "automation_save", withPush)
	if err != nil || !strings.Contains(out, "only the user can set them") {
		t.Fatalf("save: %v %s", err, out)
	}
	if xs, _ := e.st.Automations(p.ID); len(xs) != 1 {
		t.Fatal("saved before the user approved")
	}
	its, _ := e.st.Inbox(true)
	var ap *store.InboxItem
	for i := range its {
		if its[i].Kind == "approval" && its[i].ThreadID == main.ID {
			ap = &its[i]
		}
	}
	if ap == nil {
		t.Fatal("no approval")
	}
	if err := e.AnswerInbox(ap.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	var made *store.Automation
	xs, _ := e.st.Automations(p.ID)
	for i := range xs {
		if xs[i].Name == "Daily summary" {
			made = &xs[i]
		}
	}
	if made == nil || made.CreatedBy != main.ID || made.Approved == 0 || made.AllowPush || made.AllowPR || made.Cron != "0 9 * * 1-5" || made.TZ != "Europe/Sofia" || !made.Enabled {
		t.Fatalf("approved: %+v", made)
	}

	// an edit the user changes the automation under: stale, nothing saved
	turn(t, e, main, "user", "user")
	if _, err := tool(t, e, main, "automation_save", map[string]any{"id": made.ID, "cron": "0 10 * * 1-5", "reason": "later"}); err != nil {
		t.Fatal(err)
	}
	evs, _ := e.st.Events(p.ID, main.ID, 0, 0)
	var card map[string]any
	for _, ev := range evs {
		if ev.Type == "approval" {
			_ = json.Unmarshal(ev.Payload, &card)
		}
	}
	if card["op"] != "edit" || !slices.Contains(anyStrings(card["changed"]), "cron") || card["before"] == nil {
		t.Errorf("card %v", card)
	}
	name := "Morning summary"
	if _, err := e.UpdateAutomation(made.ID, AutomationPatch{Name: &name}, -1, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInbox(card["id"].(string), "approve"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := e.st.Automation(made.ID); cur.Cron != "0 9 * * 1-5" || cur.Name != name {
		t.Errorf("stale proposal applied: %+v", cur)
	}
	mails, _ := e.st.TakeMail(main.ID, 50, false)
	if len(mails) == 0 || !strings.Contains(mails[len(mails)-1].Body, "changed after you proposed") {
		t.Errorf("agent not told it was stale: %+v", mails)
	}

	// at most three proposals waiting per chat
	turn(t, e, main, "user", "user")
	for i := 0; i < maxPendingAutomations; i++ {
		if _, err := tool(t, e, main, "automation_save", map[string]any{"name": "n", "task": "t", "cron": "0 9 * * *", "reason": "r"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tool(t, e, main, "automation_save", map[string]any{"name": "n", "task": "t", "cron": "0 9 * * *", "reason": "r"}); err == nil {
		t.Error("a fourth proposal")
	}
	if _, err := tool(t, e, standalone, "automation_save", map[string]any{"name": "n", "task": "t", "cron": "*/5 * * * *", "reason": "r"}); err == nil {
		t.Error("too often, or not the user's turn, but proposed")
	}

	// pause and delete: at once, shown in the chat, with the reason
	if _, err := tool(t, e, main, "automation_pause", map[string]any{"id": made.ID, "reason": "on holiday"}); err != nil {
		t.Fatal(err)
	}
	if cur, _ := e.st.Automation(made.ID); cur.Enabled {
		t.Error("not paused")
	}
	if _, err := tool(t, e, main, "automation_delete", map[string]any{"id": made.ID, "reason": "not needed"}); err != nil {
		t.Fatal(err)
	}
	evs, _ = e.st.Events(p.ID, main.ID, 0, 0)
	var deleted map[string]any
	for _, ev := range evs {
		var pl map[string]any
		_ = json.Unmarshal(ev.Payload, &pl)
		if ev.Type == "automation" && pl["action"] == "deleted" {
			deleted = pl
		}
	}
	if deleted == nil || deleted["reason"] != "not needed" || deleted["by"] != main.ID {
		t.Fatalf("delete event %v", deleted)
	}
	// Restore: back, paused, from the definition the event carried
	var def store.Automation
	b, _ := json.Marshal(deleted["automation"])
	_ = json.Unmarshal(b, &def)
	back, err := e.RestoreAutomation(def)
	if err != nil || back.Enabled || back.Name != name || back.ID != made.ID {
		t.Errorf("restore: %v %+v", err, back)
	}
}

func anyStrings(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

// Review in editor: the user saves their own version; the agent's proposal is declined.
func TestUserVersionReplacesProposal(t *testing.T) {
	e, p, main := autoProject(t)
	turn(t, e, main, "user", "user")
	if _, err := tool(t, e, main, "automation_save", map[string]any{"name": "n", "task": "t", "cron": "0 9 * * *", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	its, _ := e.st.Inbox(true)
	x := store.Automation{ProjectID: p.ID, Name: "Mine", Task: "t", Cron: "0 8 * * *", TZ: "UTC", Enabled: true}
	if err := e.CreateAutomation(&x, its[0].ID); err != nil {
		t.Fatal(err)
	}
	if its, _ := e.st.Inbox(true); len(its) != 0 {
		t.Error("the proposal is still waiting")
	}
	if xs, _ := e.st.Automations(p.ID); len(xs) != 1 || xs[0].Name != "Mine" {
		t.Errorf("automations %+v", xs)
	}
	mails, _ := e.st.TakeMail(main.ID, 50, false)
	if !strings.Contains(mails[len(mails)-1].Body, "saved their own version") {
		t.Errorf("mail %+v", mails[len(mails)-1])
	}
}
