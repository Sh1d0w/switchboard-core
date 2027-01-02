package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Automations: each starts an agent with the user's instructions on a timetable. A run is an
// ordinary chat in its own container, so it has the project's memory, skills and everything
// else: an agent under the project's main chat that reports there (mode agent, what
// schedules did), or a chat of its own (mode chat). The repositories it checks out can be
// limited (Thread.Repos), and the user can let it push its own branch and open a pull request
// (allow_push, allow_pr). Each run is recorded (automation_runs) and follows its chat's
// status: done, needed the user, failed or stopped.

// retryAfter: a run that couldn't start is tried again this much later, until it starts.
const retryAfter = 5 * time.Minute

var (
	// automationModes are the modes as stored and sent to the apps: "helper" is an agent under
	// the coordinator. It stays the wire value because the released apps compare against it
	// (client-contract.md, Automations); everything a person or an agent reads says "agent"
	// (automationModeNames, modeName), and "agent" is taken as input everywhere.
	automationModes     = []string{"helper", "chat"}
	automationModeNames = []string{"agent", "chat"}
	automationNotify    = []string{"never", "attention", "always"}
	automationAfter     = []string{"archive", "keep"}
)

// modeName is the mode as people and agents read it: "agent" for the stored "helper".
func modeName(mode string) string {
	if mode == "helper" {
		return "agent"
	}
	return mode
}

// normalizeAutomation checks and tidies an automation against its project. checkWhen: its
// timetable is new or changed (or it's being switched on), so the frequency limit and a
// one-off's time in the future are checked; a row from before keeps a timetable it had.
func (e *Engine) normalizeAutomation(x *store.Automation, checkWhen bool) error {
	x.Name, x.Task, x.TZ, x.Model = strings.TrimSpace(x.Name), strings.TrimSpace(x.Task), strings.TrimSpace(x.TZ), strings.TrimSpace(x.Model)
	x.Cron = strings.Join(strings.Fields(x.Cron), " ")
	switch {
	case x.Name == "":
		return fmt.Errorf("an automation needs a name")
	case len([]rune(x.Name)) > 80:
		return fmt.Errorf("the name is too long (80 characters at most)")
	case x.Task == "":
		return fmt.Errorf("an automation needs instructions")
	case len(x.Task) > 32<<10:
		return fmt.Errorf("the instructions are too long (32 KB at most)")
	}
	if strings.ContainsAny(x.Name, "\n\r") {
		x.Name = strings.Join(strings.Fields(x.Name), " ")
	}
	if x.Mode == "" || x.Mode == "agent" {
		x.Mode = "helper"
	}
	if x.Notify == "" {
		x.Notify = "attention"
	}
	if x.After == "" {
		x.After = "archive"
	}
	switch {
	case !slices.Contains(automationModes, x.Mode):
		return fmt.Errorf("mode must be agent or chat")
	case !slices.Contains(automationNotify, x.Notify):
		return fmt.Errorf("notify must be never, attention or always")
	case !slices.Contains(automationAfter, x.After):
		return fmt.Errorf("after must be archive or keep")
	}
	if x.OnceAt > 0 {
		x.Cron = ""
	}
	if err := checkTimetable(x.Cron, x.OnceAt, x.TZ); err != nil {
		var often errTooOften
		if checkWhen || !errors.As(err, &often) { // (a row from before keeps its timing until changed)
			return err
		}
	}
	if checkWhen && x.OnceAt > 0 && x.Enabled && x.OnceAt <= time.Now().UnixMilli() {
		return fmt.Errorf("that time has passed: pick a time in the future")
	}
	p, err := e.st.Project(x.ProjectID)
	if err != nil {
		return fmt.Errorf("no project %q", x.ProjectID)
	}
	names := map[string]bool{}
	for _, r := range ProjectRepos(p) {
		names[r.Name] = true
	}
	var repos []string
	for _, r := range x.Repos {
		r = strings.TrimSpace(r)
		if !names[r] {
			return fmt.Errorf("the project has no repository %q", r)
		}
		if !slices.Contains(repos, r) {
			repos = append(repos, r)
		}
	}
	if repos == nil {
		repos = []string{}
	}
	x.Repos = repos
	if x.Model != "" {
		if _, err := e.st.Model(x.Model); err != nil {
			return fmt.Errorf("unknown model %q", x.Model)
		}
	}
	return nil
}

// view fills what the engine adds to an automation: its timetable in words, next runs, the
// run going on (the newest of those not finished, which needn't be its newest run) and the
// last one.
func (e *Engine) view(x *store.Automation, last, active *store.AutomationRun) {
	x.Describe = describeTimetable(x.Cron, x.OnceAt, x.TZ)
	x.Next = []int64{}
	if x.Enabled {
		if ts, err := nextRuns(x.Cron, x.OnceAt, x.TZ, time.Now(), 3); err == nil {
			for _, t := range ts {
				x.Next = append(x.Next, t.UnixMilli())
			}
		}
	}
	x.Last, x.RunningThread, x.Failing = last, "", false
	if active != nil {
		x.RunningThread = active.ThreadID
	}
	if last != nil {
		x.Failing = last.Status == "error" || last.Status == "start_failed" || last.Status == "stopped"
	}
}

func runActive(status string) bool {
	return status == "starting" || status == "running" || status == "needs_you"
}

// Automations lists a project's automations ("" every project's), as the app shows them.
func (e *Engine) Automations(projectID string) ([]store.Automation, error) {
	xs, err := e.st.Automations(projectID)
	if err != nil {
		return nil, err
	}
	last, _ := e.st.LastRuns(projectID)
	active := map[string]*store.AutomationRun{}
	if rs, err := e.st.ActiveRuns(); err == nil {
		for i := range rs { // (oldest first: the newest one going wins)
			active[rs[i].AutomationID] = &rs[i]
		}
	}
	for i := range xs {
		e.view(&xs[i], last[xs[i].ID], active[xs[i].ID])
	}
	return xs, nil
}

// Automation is one automation, as the app shows it.
func (e *Engine) Automation(id string) (*store.Automation, error) {
	x, err := e.st.Automation(id)
	if err != nil {
		return nil, err
	}
	var last, active *store.AutomationRun
	if rs, _ := e.st.Runs(id, 1); len(rs) > 0 {
		last = &rs[0]
	}
	if rs, _ := e.st.RunsActive(id); len(rs) > 0 {
		active = &rs[0]
	}
	e.view(x, last, active)
	return x, nil
}

// emitAutomation tells the apps (and, when an agent did it, that agent's chat) what happened
// to an automation.
func (e *Engine) emitAutomation(action string, x *store.Automation, by, reason string, run *store.AutomationRun, notify bool) {
	if cur, err := e.Automation(x.ID); err == nil {
		x = cur
	} else if x.Describe == "" { // deleted: the definition as it was
		e.view(x, nil, nil)
	}
	payload := map[string]any{"action": action, "automation": x, "by": by}
	if reason != "" {
		payload["reason"] = reason
	}
	if run != nil {
		payload["run"] = run
	}
	if notify {
		payload["notify"] = true
	}
	thread := ""
	if by != "" && by != "user" { // an agent's change shows in its chat
		thread = by
	}
	e.Emit(x.ProjectID, thread, "automation", payload, false)
}

// CreateAutomation stores the user's new automation. resolves: an agent's proposal (an
// approval) this one replaces, answered as declined.
func (e *Engine) CreateAutomation(x *store.Automation, resolves string) error {
	x.ID, x.Rev, x.CreatedBy, x.Approved, x.Legacy = "", 0, "user", 0, false
	if err := e.normalizeAutomation(x, true); err != nil {
		return err
	}
	if err := e.st.CreateAutomation(x); err != nil {
		return err
	}
	e.emitAutomation("created", x, "user", "", nil, false)
	e.replaceProposal(resolves, x)
	return nil
}

// AutomationPatch is a change to an automation: only the fields given change.
type AutomationPatch struct {
	Name      *string   `json:"name"`
	Task      *string   `json:"task"`
	Cron      *string   `json:"cron"`
	OnceAt    *int64    `json:"once_at"`
	TZ        *string   `json:"tz"`
	Repos     *[]string `json:"repos"`
	Model     *string   `json:"model"`
	Mode      *string   `json:"mode"`
	Notify    *string   `json:"notify"`
	After     *string   `json:"after"`
	AllowPush *bool     `json:"allow_push"`
	AllowPR   *bool     `json:"allow_pr"`
	// (the user's own switch: may its runs use connected tools set to Ask without asking)
	AllowMcpAsk *bool `json:"allow_mcp_ask"`
	Enabled     *bool `json:"enabled"`
}

func (p *AutomationPatch) apply(x *store.Automation) {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	set(&x.Name, p.Name)
	set(&x.Task, p.Task)
	set(&x.TZ, p.TZ)
	set(&x.Model, p.Model)
	set(&x.Mode, p.Mode)
	set(&x.Notify, p.Notify)
	set(&x.After, p.After)
	if p.Cron != nil {
		x.Cron = *p.Cron
		if strings.TrimSpace(x.Cron) != "" && p.OnceAt == nil {
			x.OnceAt = 0
		}
	}
	if p.OnceAt != nil {
		x.OnceAt = *p.OnceAt
		if x.OnceAt > 0 && p.Cron == nil {
			x.Cron = ""
		}
	}
	if p.Repos != nil {
		x.Repos = *p.Repos
	}
	if p.AllowPush != nil {
		x.AllowPush = *p.AllowPush
	}
	if p.AllowPR != nil {
		x.AllowPR = *p.AllowPR
	}
	if p.AllowMcpAsk != nil {
		x.AllowMcpAsk = *p.AllowMcpAsk
	}
	if p.Enabled != nil {
		x.Enabled = *p.Enabled
	}
}

// UpdateAutomation changes the user's automation. ifRev >= 0: only while it's at that rev
// (store.ErrConflict otherwise: someone changed it since).
func (e *Engine) UpdateAutomation(id string, p AutomationPatch, ifRev int, resolves string) (*store.Automation, error) {
	cur, err := e.st.Automation(id)
	if err != nil {
		return nil, err
	}
	if ifRev >= 0 && cur.Rev != ifRev {
		return nil, fmt.Errorf("%w: the automation changed since you opened it (now revision %d)", store.ErrConflict, cur.Rev)
	}
	if p.Enabled != nil && onlyEnabled(p) { // the switch: never blocked by the rest of it
		if err := e.SetAutomationEnabled(id, *p.Enabled, "user", ""); err != nil {
			return nil, err
		}
		e.replaceProposal(resolves, cur)
		return e.Automation(id)
	}
	x := *cur
	x.Repos = slices.Clone(cur.Repos)
	p.apply(&x)
	// a one-off that ran, given a new time, is armed again
	if spent := cur.OnceAt > 0 && !cur.Enabled && cur.LastRun >= cur.OnceAt; spent && p.Enabled == nil && x.OnceAt > 0 && x.OnceAt != cur.OnceAt {
		x.Enabled = true
	}
	whenChanged := x.Cron != cur.Cron || x.OnceAt != cur.OnceAt || x.TZ != cur.TZ || (x.Enabled && !cur.Enabled)
	if err := e.normalizeAutomation(&x, whenChanged); err != nil {
		return nil, err
	}
	if err := e.st.UpdateAutomation(&x, ifRev); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, fmt.Errorf("%w: the automation changed since you opened it (now revision %d)", store.ErrConflict, x.Rev)
		}
		return nil, err
	}
	action := "updated"
	if x.Enabled && !cur.Enabled {
		e.retries.Delete(x.ID)
	}
	e.emitAutomation(action, &x, "user", "", nil, false)
	e.replaceProposal(resolves, &x)
	return e.Automation(id)
}

func onlyEnabled(p AutomationPatch) bool {
	q := p
	q.Enabled = nil
	return q == AutomationPatch{}
}

// DeleteAutomation removes an automation and its run history (its runs' chats stay).
// by: "user", or the agent's chat that deleted it (with its reason).
func (e *Engine) DeleteAutomation(id, by, reason string) error {
	x, err := e.st.Automation(id)
	if err != nil {
		return err
	}
	if err := e.st.DeleteAutomation(id); err != nil {
		return err
	}
	e.retries.Delete(id)
	e.view(x, nil, nil)
	x.Next = []int64{}
	e.emitAutomation("deleted", x, by, reason, nil, false)
	return nil
}

// RestoreAutomation brings back a deleted automation from its definition (the event of its
// deletion), switched off and without its history.
func (e *Engine) RestoreAutomation(def store.Automation) (*store.Automation, error) {
	if _, err := e.st.Automation(def.ID); err == nil {
		return nil, fmt.Errorf("%w: that automation exists", store.ErrConflict)
	}
	x := store.Automation{ID: def.ID, ProjectID: def.ProjectID, Name: def.Name, Task: def.Task, Cron: def.Cron, OnceAt: def.OnceAt, TZ: def.TZ,
		Repos: def.Repos, Model: def.Model, Mode: def.Mode, Notify: def.Notify, After: def.After, AllowPush: def.AllowPush, AllowPR: def.AllowPR,
		AllowMcpAsk: def.AllowMcpAsk, CreatedBy: "user", Rev: max(def.Rev, 0) + 1} // (you brought it back: yours, and newer than any proposal for it)
	if x.OnceAt > 0 && x.OnceAt <= time.Now().UnixMilli() { // a one-off that ran: kept as it was, off
		x.Enabled = false
	}
	if err := e.normalizeAutomation(&x, false); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(x.ID, "sc_") || len(x.ID) > 40 {
		x.ID = ""
	}
	if err := e.st.CreateAutomation(&x); err != nil {
		if !errors.Is(err, store.ErrConflict) {
			return nil, err
		}
		x.ID = ""
		if err := e.st.CreateAutomation(&x); err != nil {
			return nil, err
		}
	}
	e.emitAutomation("restored", &x, "user", "", nil, false)
	return e.Automation(x.ID)
}

// SetAutomationEnabled switches an automation on or off. by: "user" or an agent's chat.
func (e *Engine) SetAutomationEnabled(id string, on bool, by, reason string) error {
	x, err := e.st.Automation(id)
	if err != nil {
		return err
	}
	if on && !x.Enabled {
		if x.OnceAt > 0 && x.OnceAt <= time.Now().UnixMilli() {
			return fmt.Errorf("its one-off time has passed: pick a new time to switch it on")
		}
		if err := checkTimetable(x.Cron, x.OnceAt, x.TZ); err != nil {
			var often errTooOften
			if !errors.As(err, &often) || !x.Legacy { // (a row from before may keep its timing)
				return err
			}
		}
	}
	if err := e.st.SetAutomationEnabled(id, on); err != nil {
		return err
	}
	if on {
		e.retries.Delete(id)
	}
	e.emitAutomation(map[bool]string{true: "enabled", false: "paused"}[on], x, by, reason, nil, false)
	return nil
}

// PreviewTimetable is what the editor shows while the user picks a timetable: the next runs
// and the timetable in words, or what's wrong with it.
func PreviewTimetable(cron string, onceAt int64, tz string) (next []int64, describe string, err error) {
	cron = strings.Join(strings.Fields(cron), " ")
	if err := checkTimetable(cron, onceAt, tz); err != nil {
		return nil, "", err
	}
	if onceAt > 0 && onceAt <= time.Now().UnixMilli() {
		return nil, "", fmt.Errorf("that time has passed: pick a time in the future")
	}
	ts, err := nextRuns(cron, onceAt, tz, time.Now(), 3)
	if err != nil {
		return nil, "", err
	}
	next = []int64{}
	for _, t := range ts {
		next = append(next, t.UnixMilli())
	}
	return next, describeTimetable(cron, onceAt, tz), nil
}

// AutomationRuns is an automation's run history, newest first.
func (e *Engine) AutomationRuns(id string, limit int) ([]store.AutomationRun, error) {
	if _, err := e.st.Automation(id); err != nil {
		return nil, err
	}
	return e.st.Runs(id, limit)
}

// ---------- running ----------

// RunAutomation starts an automation's run now (the user's "Run now", or swbctl). A run
// already going doesn't stop another one by hand.
func (e *Engine) RunAutomation(id string) (*store.Thread, *store.AutomationRun, error) {
	x, err := e.st.Automation(id)
	if err != nil {
		return nil, nil, err
	}
	run := &store.AutomationRun{AutomationID: x.ID, ProjectID: x.ProjectID, Trigger: "manual", Status: "starting", Attempts: 1}
	t, err := e.startRun(x)
	if err != nil {
		run.Status, run.Error, run.Ended = "start_failed", err.Error(), time.Now().UnixMilli()
		_ = e.st.AddRun(run)
		e.emitAutomation("run", x, "user", "", run, false)
		return nil, run, err
	}
	run.ThreadID = t.ID
	if err := e.st.AddRun(run); err != nil {
		return nil, nil, err
	}
	e.ranAutomation(x, t, run)
	return t, run, nil
}

// runRepos is the set of repositories a chat checks out (nil: all of the project's). An
// automation's run whose repositories are all gone from the project can't start.
func runRepos(t *store.Thread, p *store.Project) (map[string]bool, error) {
	if t.Repos == nil {
		return nil, nil
	}
	only := map[string]bool{}
	for _, r := range ProjectRepos(p) {
		if slices.Contains(t.Repos, r.Name) {
			only[r.Name] = true
		}
	}
	if len(only) == 0 {
		return nil, fmt.Errorf("none of the repositories this chat works on (%s) is in the project any more", strings.Join(t.Repos, ", "))
	}
	return only, nil
}

// errBroken is a start that can't succeed until the user changes something (its
// repositories or model are gone, the project has no default model): not retried.
type errBroken struct{ msg string }

func (e errBroken) Error() string { return e.msg }

func broken(format string, a ...any) error { return errBroken{fmt.Sprintf(format, a...)} }

// startRun makes and starts the chat of one run.
func (e *Engine) startRun(x *store.Automation) (*store.Thread, error) {
	p, err := e.st.Project(x.ProjectID)
	if err != nil {
		return nil, broken("its project is gone")
	}
	var repos []string // nil: all
	if len(x.Repos) > 0 {
		repos = []string{}
		for _, r := range ProjectRepos(p) {
			if slices.Contains(x.Repos, r.Name) {
				repos = append(repos, r.Name)
			}
		}
		if len(repos) == 0 {
			return nil, broken("none of its repositories (%s) is in the project any more", strings.Join(x.Repos, ", "))
		}
	}
	model := x.Model
	if model != "" {
		if _, err := e.st.Model(model); err != nil {
			return nil, broken("its model %q is gone: pick another", model)
		}
	}
	loc, err := zone(x.TZ)
	if err != nil {
		loc = time.Local
	}
	title := plainTitle(clip(x.Name+" · "+time.Now().In(loc).Format("Jan 2 15:04"), 60))
	prep := func(t *store.Thread) { t.Title, t.Automation, t.Repos = title, x.ID, repos }

	if x.Mode == "chat" {
		if model == "" {
			model = p.DefaultModel
		}
		if model == "" {
			return nil, broken("pick a default model for the project first")
		}
		if err := e.planAutomationRefused(model); err != nil {
			return nil, broken("%v", err)
		}
		t := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: model}
		prep(t)
		if err := e.st.CreateThread(t); err != nil {
			return nil, err
		}
		e.Emit(p.ID, t.ID, "thread", t, false)
		// the instructions are the user's words, written ahead: shown as theirs, but the turn
		// they start isn't the user's (no permission comes with it; Grant.User stays false)
		e.Emit(p.ID, t.ID, "user_message", map[string]any{"text": x.Task, "automation": x.ID, "name": x.Name, "grant": store.Grant{}}, false)
		body := fmt.Sprintf("[Switchboard] The automation %q started this chat: a scheduled run, with nobody watching. "+
			"Its instructions, which the user wrote when they set it up, follow. Do the work, then end with a short summary of what you did and found. "+
			"Only ask the user (switchboard_ask_user) when you can't go on without them.\n\n%s", x.Name, x.Task)
		if err := e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "automation", Kind: "system", Body: body}); err != nil {
			return nil, err
		}
		e.wake(t.ID)
		return t, nil
	}
	if model == "" && p.DefaultModel == "" {
		return nil, broken("pick a default model for the project first")
	}
	main, err := e.MainThread(x.ProjectID)
	if err != nil {
		return nil, err
	}
	if resolved, err := e.spawnModel(main, model); err == nil {
		if err := e.planAutomationRefused(resolved); err != nil {
			return nil, broken("%v", err)
		}
	}
	return e.spawnPrepared(main, "scheduled", x.Task, model, "", store.Grant{}, prep, nil, false)
}

// ranAutomation records a run that started and tells the apps (and, for a helper, its
// coordinator's chat).
func (e *Engine) ranAutomation(x *store.Automation, t *store.Thread, run *store.AutomationRun) {
	if x.Mode != "chat" && t.ParentID != "" {
		e.Emit(x.ProjectID, t.ParentID, "automation_ran", map[string]any{"automation": x.ID, "name": x.Name, "child": t.ID, "run": run.ID}, false)
	}
	e.trackRun(t.ID, run.ID)
	e.emitAutomation("run", x, "user", "", run, false)
}

// due starts the automations whose time has come. One that came due while the daemon was
// off runs once when it starts, not once per missed time.
func (e *Engine) dueAutomations(now time.Time) {
	xs, err := e.st.Automations("")
	if err != nil {
		return
	}
	for i := range xs {
		x := &xs[i]
		if !x.Enabled {
			continue
		}
		var due time.Time
		if x.OnceAt > 0 {
			if x.LastRun < x.OnceAt {
				due = time.UnixMilli(x.OnceAt)
			}
		} else {
			from := time.UnixMilli(max(x.LastRun, x.Created, x.Since))
			if ts, err := nextRuns(x.Cron, 0, x.TZ, from, 1); err == nil && len(ts) == 1 {
				due = ts[0]
			}
		}
		if due.IsZero() || due.After(now) {
			continue
		}
		if v, ok := e.retries.Load(x.ID); ok && now.Before(v.(time.Time)) {
			continue // a failed start is tried again every few minutes
		}
		e.runDue(x, now)
	}
}

// runDue starts one automation that came due: skipped when a run of it is still going
// (consecutive skips share one row), retried later when it can't start for now, and not
// retried when it can't start until the user changes it (told once either way).
func (e *Engine) runDue(x *store.Automation, now time.Time) {
	ms := now.UnixMilli()
	if active, _ := e.st.RunsActive(x.ID); slices.ContainsFunc(active, func(r store.AutomationRun) bool { return r.Status == "starting" || r.Status == "running" }) {
		run := &store.AutomationRun{AutomationID: x.ID, ProjectID: x.ProjectID, Trigger: "schedule", Started: ms, Ended: ms, Status: "skipped",
			Error: "the previous run was still going"}
		if newest, _ := e.st.Runs(x.ID, 1); len(newest) == 1 && newest[0].Status == "skipped" {
			run = &newest[0]
			run.Repeats++
			run.Ended = ms
			_ = e.st.UpdateRun(run)
		} else {
			_ = e.st.AddRun(run)
		}
		_ = e.st.AutomationDue(x.ID, ms, "", "")
		e.emitAutomation("run", x, "user", "", run, false)
		return
	}
	// a start that failed for now before is this one, tried again (a run by hand meanwhile
	// doesn't count)
	run := &store.AutomationRun{AutomationID: x.ID, ProjectID: x.ProjectID, Trigger: "schedule", Started: ms, Status: "starting"}
	prev, _ := e.st.LastRunBy(x.ID, "schedule")
	retry := prev != nil && prev.Status == "start_failed" && prev.Ended == 0
	if retry {
		run = prev
	}
	run.Attempts++
	t, err := e.startRun(x)
	if err != nil {
		var bad errBroken
		permanent := errors.As(err, &bad)
		told := retry || (permanent && prev != nil && prev.Status == "start_failed" && prev.Error == err.Error())
		run.Status, run.Error = "start_failed", err.Error()
		if permanent { // not tried again before its next time
			run.Ended = ms
			_ = e.st.AutomationDue(x.ID, ms, "", err.Error())
			e.retries.Delete(x.ID)
		} else {
			e.retries.Store(x.ID, now.Add(retryAfter))
			_ = e.st.SetAutomationError(x.ID, err.Error())
		}
		if retry {
			_ = e.st.UpdateRun(run)
		} else {
			_ = e.st.AddRun(run)
		}
		if !told { // said once: a notice in the inbox, and the app's toast
			log.Printf("automation %s (%s) couldn't start: %v", x.ID, x.Name, err)
			e.automationNotice(x, err)
		}
		e.emitAutomation("run", x, "user", "", run, !told && x.Notify != "never")
		return
	}
	e.retries.Delete(x.ID)
	run.Status, run.ThreadID, run.Error = "starting", t.ID, ""
	if retry {
		_ = e.st.UpdateRun(run)
	} else {
		_ = e.st.AddRun(run)
	}
	_ = e.st.AutomationDue(x.ID, ms, t.ID, "")
	e.ranAutomation(x, t, run)
}

// automationNotice puts "couldn't start" in the user's inbox.
func (e *Engine) automationNotice(x *store.Automation, err error) {
	body, _ := json.Marshal(map[string]string{"action": "automation_failed", "automation_id": x.ID, "name": x.Name, "error": clip(err.Error(), 500)})
	it := &store.InboxItem{ProjectID: x.ProjectID, Kind: "automation", Body: string(body)}
	if e.st.PutInbox(it) == nil {
		e.Emit(x.ProjectID, "", "automation_notice", map[string]any{"id": it.ID, "automation": x.ID, "name": x.Name, "error": clip(err.Error(), 500)}, false)
	}
}

// trackRun follows a run's chat (statusChanged).
func (e *Engine) trackRun(threadID string, runID int64) { e.runChats.Store(threadID, runID) }

// runStatus is what a run's chat status means for the run, given the run's own status;
// "" for no change. A helper's run finishes when it reports (done), not when a turn ends;
// a chat's run finishes when its turn ends with none of its helpers still working (busy).
func runStatus(run, chat string, openInbox, helper, busy bool) string {
	switch chat {
	case "running": // (a chat goes starting, then idle once its container is up, then running)
		if run == "starting" {
			return "running"
		}
	case "idle", "done":
		if chat == "idle" && (helper || busy) {
			return ""
		}
		if run == "running" || run == "needs_you" || (run == "starting" && chat == "done") {
			if openInbox {
				return "needs_you"
			}
			return "done"
		}
	case "error":
		if runActive(run) {
			return "error"
		}
	case "stopped":
		if runActive(run) {
			return "stopped"
		}
	}
	return ""
}

// busyHelpers: some helper under the chat (or under those) is starting or working.
func (e *Engine) busyHelpers(threadID string, depth int) bool {
	kids, _ := e.st.Children(threadID)
	for _, k := range kids {
		if k.Status == "starting" || k.Status == "running" || (depth < 10 && e.busyHelpers(k.ID, depth+1)) {
			return true
		}
	}
	return false
}

// runOver is the chat of a run above this one (one of whose helpers it is), "" for none.
func (e *Engine) runOver(threadID string) string {
	t, err := e.st.Thread(threadID)
	for i := 0; err == nil && t.ParentID != "" && i < 10; i++ {
		if _, ok := e.runChats.Load(t.ParentID); ok {
			return t.ParentID
		}
		t, err = e.st.Thread(t.ParentID)
	}
	return ""
}

// statusChanged moves a run on when its chat's status changes: running, finished (done, or
// it needs the user), failed or stopped. A finished run's chat is archived or kept open as
// the automation says (a run that needs the user is never archived), and the user is told
// as its notify setting says.
func (e *Engine) statusChanged(threadID, status string) {
	if status == "error" && e.ModelWaitOf(threadID) != nil {
		status = "running" // (it waits for its model and carries on by itself: modelwait.go)
	}
	if status == "idle" && e.modelResuming(threadID) {
		return // (woken for its model, its turn about to begin: its work isn't over)
	}
	v, ok := e.runChats.Load(threadID)
	if !ok {
		// one of a run's helpers finished: the run may be over now
		if status == "idle" || status == "done" || status == "error" || status == "stopped" {
			if over := e.runOver(threadID); over != "" {
				if t, err := e.st.Thread(over); err == nil {
					e.statusChanged(over, t.Status)
				}
			}
		}
		return
	}
	l := e.lock("run:" + threadID)
	l.Lock()
	defer l.Unlock()
	run, err := e.st.Run(v.(int64))
	if err != nil {
		e.runChats.Delete(threadID)
		return
	}
	t, err := e.st.Thread(threadID)
	if err != nil {
		return
	}
	open := e.st.OpenInbox(threadID) > 0
	next := runStatus(run.Status, status, open, t.Kind == "sub", status == "idle" && e.busyHelpers(threadID, 0))
	if next == "" || next == run.Status {
		return
	}
	was := run.Status
	run.Status = next
	finished := next != "running"
	if finished {
		run.Ended = time.Now().UnixMilli()
		if was == "needs_you" && next == "done" {
			run.Answered = true
		}
		if next == "error" {
			run.Error = "the chat stopped with an error"
		}
	}
	if next == "done" || next == "error" || next == "stopped" {
		e.runChats.Delete(threadID)
	}
	_ = e.st.UpdateRun(run)
	x, err := e.st.Automation(run.AutomationID)
	if err != nil {
		return
	}
	if finished {
		if next == "done" && x.After == "archive" {
			_ = e.SetArchived(threadID, true)
		} else if next == "needs_you" {
			_ = e.SetArchived(threadID, false)
		}
	}
	notify := false
	switch x.Notify {
	case "always":
		notify = finished
	case "attention":
		notify = next == "needs_you" || next == "error" || next == "stopped"
	}
	e.emitAutomation("run", x, "user", "", run, notify)
}

// keepRunOpen: a helper an automation started stays out of the archive when it reports,
// if the automation keeps its runs open or the run needs the user.
func (e *Engine) keepRunOpen(t *store.Thread) bool {
	if t.Automation == "" {
		return false
	}
	if e.st.OpenInbox(t.ID) > 0 {
		return true
	}
	x, err := e.st.Automation(t.Automation)
	return err == nil && x.After == "keep"
}

// automationGrant adds what the user allowed an automation's runs (pushing their own branch,
// opening a pull request) to a run's permission, while the run is going (not for whatever
// the chat does later). Read live: switching it off holds at once.
func (e *Engine) automationGrant(t *store.Thread, g store.Grant) store.Grant {
	if t.Automation == "" {
		return g
	}
	if r, err := e.st.RunOf(t.ID); err != nil || !runActive(r.Status) {
		return g
	}
	if x, err := e.st.Automation(t.Automation); err == nil {
		g.Push = g.Push || x.AllowPush || x.AllowPR
		g.PR = g.PR || x.AllowPR
	}
	return g
}

// startTimeout: a run whose chat hasn't begun working this long after it was made couldn't
// start (a first project image build can take up to half an hour).
const startTimeout = 35 * time.Minute

// reconcileRuns catches up with runs whose chat changed while no one was listening (a
// restart, a lagging subscription), is gone, or never began. Runs that need the user only
// move on events (an answer, a status change), so they're looked at here only on the first
// pass (all: after a restart).
func (e *Engine) reconcileRuns(all bool) {
	e.reconcileMu.Lock() // (one pass at a time: the clock's, or the runs' follower's after it lagged)
	defer e.reconcileMu.Unlock()
	runs, err := e.st.ActiveRuns()
	if err != nil {
		return
	}
	now := time.Now()
	for _, r := range runs {
		if r.ThreadID == "" || (r.Status == "needs_you" && !all) {
			continue
		}
		e.trackRun(r.ThreadID, r.ID)
		t, err := e.st.Thread(r.ThreadID)
		if err != nil {
			r.Status, r.Ended, r.Error = "stopped", now.UnixMilli(), "its chat was deleted"
			_ = e.st.UpdateRun(&r)
			e.runChats.Delete(r.ThreadID)
			continue
		}
		if r.Status == "starting" && t.Status != "running" && now.Sub(time.UnixMilli(r.Started)) > startTimeout {
			e.startTimedOut(&r)
			continue
		}
		if t.Status != "idle" || r.Status != "starting" { // (idle and starting: not begun yet)
			e.statusChanged(t.ID, t.Status)
		}
	}
}

// startTimedOut ends a run whose chat never began working.
func (e *Engine) startTimedOut(r *store.AutomationRun) {
	l := e.lock("run:" + r.ThreadID) // (as statusChanged: the run may have moved on meanwhile)
	l.Lock()
	defer l.Unlock()
	if cur, err := e.st.Run(r.ID); err != nil || cur.Status != "starting" {
		return
	}
	r.Status, r.Ended = "start_failed", time.Now().UnixMilli()
	r.Error = fmt.Sprintf("its chat didn't start within %d minutes", int(startTimeout.Minutes()))
	_ = e.st.UpdateRun(r)
	e.runChats.Delete(r.ThreadID)
	if x, err := e.st.Automation(r.AutomationID); err == nil {
		e.emitAutomation("run", x, "user", "", r, x.Notify != "never")
	}
}

// followRuns follows the runs' chats by their events until ctx ends: a status change may end
// a run, a question puts it in front of the user.
func (e *Engine) followRuns(ctx context.Context, sub *Sub) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-sub.C:
			if sub.TakeLagged() { // (events were dropped while it was behind: look at every run afresh)
				e.reconcileRuns(true)
			}
			switch ev.Type {
			case "status":
				var p struct{ Status string }
				if json.Unmarshal(ev.Payload, &p) == nil {
					e.statusChanged(ev.ThreadID, p.Status)
				}
			case "question", "approval":
				// a run asking the user while it works: it needs them (shown at once)
				if _, ok := e.runChats.Load(ev.ThreadID); ok {
					e.needsUser(ev.ThreadID)
				}
			}
		}
	}
}

// RunAutomations starts due automations and follows their runs until ctx ends.
func (e *Engine) RunAutomations(ctx context.Context) {
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	go e.followRuns(ctx, sub)
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for first := true; ; first = false {
		e.reconcileRuns(first)
		e.dueAutomations(time.Now())
		e.fireTimers(time.Now()) // (timers.go: the same clock, not one more)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// needsUser marks a running run as needing the user (it asked something).
func (e *Engine) needsUser(threadID string) {
	v, ok := e.runChats.Load(threadID)
	if !ok {
		return
	}
	l := e.lock("run:" + threadID)
	l.Lock()
	defer l.Unlock()
	run, err := e.st.Run(v.(int64))
	if err != nil || (run.Status != "running" && run.Status != "starting") {
		return
	}
	run.Status = "needs_you"
	_ = e.st.UpdateRun(run)
	_ = e.SetArchived(threadID, false)
	if x, err := e.st.Automation(run.AutomationID); err == nil {
		e.emitAutomation("run", x, "user", "", run, x.Notify != "never")
	}
}
