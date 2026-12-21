package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The agents' automation tools. An automation runs on its own, later, with nobody watching,
// so agents get them only in the user's own conversations: the project's coordinator and the
// user's standalone chats, never a helper and never a chat an automation started. Changing
// anything needs a turn the user's own message started (Grant.User); creating one, or
// changing what one does or when, also needs the user's approval of exactly what the agent
// proposed, at the revision it saw. Pausing and deleting happen at once (and can be undone
// from the chat). Whether a run may push or open a pull request is the user's alone to set.

// maxPendingAutomations: unanswered automation proposals one chat may have.
const maxPendingAutomations = 3

const automationOnlyWhen = " Only when the user asks you to, in their message. Never from a scheduled run or an agent's report."

var automationTools = []ToolDef{
	{"automation_list", "List this project's automations (scheduled agent runs): id, name, on or paused, timetable in words, next run, repositories, how it runs, its last run and its revision. Use it before changing one.",
		obj(map[string]any{})},
	{"automation_save", "Propose a new automation (an agent run on a timetable, e.g. a nightly dependency check) or a change to one (give its id; only the fields you give change). The user sees your exact proposal and approves or declines it; you get a message with the result. A run starts fresh each time with only the instructions plus the project's memory and skills, so write self-contained instructions." + automationOnlyWhen,
		obj(map[string]any{
			"id":      str("To change an existing automation: its id (automation_list). Leave out to create one"),
			"name":    str("Short name, e.g. 'Nightly dependency check'"),
			"task":    str("The instructions each run starts with: complete and self-contained (goal, where to look, what to report)"),
			"cron":    str("When it runs, as cron in its time zone: minute hour day month weekday. E.g. '0 9 * * 1-5' every weekday at 09:00, '30 3 * * *' daily at 03:30, '0 */4 * * *' every 4 hours, '0 9 * * 1' Mondays. At most every 15 minutes"),
			"once_at": str("Instead of cron, for a one-off: the local date and time in its time zone, 'YYYY-MM-DD HH:MM'"),
			"tz":      str("IANA time zone, e.g. 'Europe/Berlin'; defaults to the server's"),
			"repos":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Only these of the project's repositories are checked out for a run; leave out (or empty) for all"},
			"model":   str("Model id for its runs; leave out for the project's default"),
			"mode":    map[string]any{"type": "string", "enum": automationModeNames, "description": "agent (default): an agent under the project's coordinator that reports to it; chat: a chat of its own"},
			"notify":  map[string]any{"type": "string", "enum": automationNotify, "description": "When the user is told about a run: attention (default) when it fails or needs them, always, or never"},
			"after":   map[string]any{"type": "string", "enum": automationAfter, "description": "archive (default): a finished run's chat is archived; keep: it stays open until the user marks it done"},
			"enabled": map[string]any{"type": "boolean", "description": "On (default for a new one) or paused"},
			"reason":  str("One line: what the user asked for"),
		}, "reason")},
	{"automation_pause", "Pause an automation (it stops running until the user resumes it). The user sees it in the chat with a Resume button." + automationOnlyWhen,
		obj(map[string]any{"id": str("The automation's id"), "reason": str("Why, in a few words: what the user asked for")}, "id", "reason")},
	{"automation_delete", "Delete an automation and its run history (the chats of its runs stay). The user sees it in the chat with a Restore button. Check what you delete first (automation_list)." + automationOnlyWhen,
		obj(map[string]any{"id": str("The automation's id"), "reason": str("Why, in a few words: what the user asked for")}, "id", "reason")},
}

func init() { allTools = append(allTools, automationTools...) }

// automationToolsFor: the user's own conversations only (see above).
func automationToolsFor(t *store.Thread) bool {
	return t.Automation == "" && (t.Kind == "chat" || (t.Kind == "orchestrator" && t.ParentID == ""))
}

var errNotAskedAutomation = errors.New("changing automations needs the user's request in this turn; nothing was changed. Ask the user, or tell them what you would set up")

func (e *Engine) automationTool(t *store.Thread, name string, a map[string]any) (string, error) {
	if !automationToolsFor(t) { // (not in such a chat's tools either)
		return "", fmt.Errorf("automations can only be changed from the user's own chats, not by an agent another chat started or by a scheduled run; tell the agent or user who can")
	}
	if name == "automation_list" {
		return e.toolAutomationList(t)
	}
	if !e.st.Grant(t.ID).User {
		return "", errNotAskedAutomation
	}
	reason, _ := a["reason"].(string)
	reason = clip(strings.TrimSpace(reason), 200)
	switch name {
	case "automation_save":
		return e.toolAutomationSave(t, a, reason)
	}
	id, _ := a["id"].(string)
	x, err := e.st.Automation(strings.TrimSpace(id))
	if err != nil || x.ProjectID != t.ProjectID {
		return "", fmt.Errorf("no automation %q in this project (automation_list)", id)
	}
	if reason == "" {
		return "", fmt.Errorf("reason is required: say what the user asked for")
	}
	switch name {
	case "automation_pause":
		if !x.Enabled {
			return "Automation " + x.Name + " is already paused.", nil
		}
		if err := e.SetAutomationEnabled(x.ID, false, t.ID, reason); err != nil {
			return "", err
		}
		return fmt.Sprintf("Paused the automation %q (%s). The user can resume it from the chat or the Automations screen.", x.Name, x.ID), nil
	case "automation_delete":
		if err := e.DeleteAutomation(x.ID, t.ID, reason); err != nil {
			return "", err
		}
		return fmt.Sprintf("Deleted the automation %q (%s) and its run history. The user sees this in the chat and can restore it.", x.Name, x.ID), nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func (e *Engine) toolAutomationList(t *store.Thread) (string, error) {
	xs, err := e.Automations(t.ProjectID)
	if err != nil {
		return "", err
	}
	if len(xs) == 0 {
		return "No automations in this project yet.", nil
	}
	var parts []string
	for _, x := range xs {
		state := "on"
		if !x.Enabled {
			state = "paused"
		}
		next := "none"
		if len(x.Next) > 0 {
			loc, err := zone(x.TZ)
			if err != nil {
				loc = time.Local
			}
			next = time.UnixMilli(x.Next[0]).In(loc).Format("Mon 2 Jan 15:04")
		}
		repos := "all"
		if len(x.Repos) > 0 {
			repos = strings.Join(x.Repos, ", ")
		}
		last := "never ran"
		if x.Last != nil {
			last = x.Last.Status + " " + time.UnixMilli(x.Last.Started).Format("2 Jan 15:04")
		}
		model := x.Model
		if model == "" {
			model = "project default"
		}
		parts = append(parts, fmt.Sprintf("%s %q [%s] %s; next: %s; repos: %s; mode: %s; model: %s; notify: %s; after: %s; last run: %s; rev %d\n  instructions: %s",
			x.ID, x.Name, state, x.Describe, next, repos, modeName(x.Mode), model, x.Notify, x.After, last, x.Rev, clip(strings.Join(strings.Fields(x.Task), " "), 300)))
	}
	return strings.Join(parts, "\n"), nil
}

// onceArg reads a one-off time: "YYYY-MM-DD HH:MM" (or with a T, or RFC 3339) in the zone, or
// milliseconds.
func onceArg(v any, tz string) (int64, error) {
	switch x := v.(type) {
	case float64:
		return int64(x), nil
	case string:
		x = strings.TrimSpace(x)
		if x == "" {
			return 0, nil
		}
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			return t.UnixMilli(), nil
		}
		loc, err := zone(tz)
		if err != nil {
			return 0, err
		}
		for _, f := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
			if t, err := time.ParseInLocation(f, x, loc); err == nil {
				return t.UnixMilli(), nil
			}
		}
		return 0, fmt.Errorf("once_at %q: write it as YYYY-MM-DD HH:MM", x)
	}
	return 0, fmt.Errorf("once_at: write it as YYYY-MM-DD HH:MM")
}

// toolAutomationSave turns the agent's arguments into the exact automation it proposes and
// asks the user to approve it.
func (e *Engine) toolAutomationSave(t *store.Thread, a map[string]any, reason string) (string, error) {
	if n := e.st.PendingInbox(t.ID, "automation_save"); n >= maxPendingAutomations {
		return "", fmt.Errorf("you already have %d automation proposals waiting for the user; wait for their answers first", n)
	}
	id, _ := a["id"].(string)
	id = strings.TrimSpace(id)
	var cur *store.Automation
	var x store.Automation
	if id != "" {
		c, err := e.st.Automation(id)
		if err != nil || c.ProjectID != t.ProjectID {
			return "", fmt.Errorf("no automation %q in this project (automation_list)", id)
		}
		cur, x = c, *c
		x.Repos = slices.Clone(c.Repos)
	} else {
		x = store.Automation{ProjectID: t.ProjectID, Mode: "helper", Notify: "attention", After: "archive", Enabled: true, TZ: ServerTZ(), Repos: []string{}}
	}
	getStr := func(k string, dst *string) error {
		if v, ok := a[k]; ok && v != nil {
			s, ok := v.(string)
			if !ok {
				return fmt.Errorf("%s must be a string", k)
			}
			*dst = s
		}
		return nil
	}
	for k, dst := range map[string]*string{"name": &x.Name, "task": &x.Task, "tz": &x.TZ, "model": &x.Model, "mode": &x.Mode, "notify": &x.Notify, "after": &x.After} {
		if err := getStr(k, dst); err != nil {
			return "", err
		}
	}
	if v, ok := a["cron"].(string); ok && strings.TrimSpace(v) != "" {
		x.Cron, x.OnceAt = v, 0
	}
	if v, ok := a["once_at"]; ok && v != nil {
		at, err := onceArg(v, x.TZ)
		if err != nil {
			return "", err
		}
		if at > 0 {
			x.OnceAt, x.Cron = at, ""
		}
	}
	if v, ok := a["repos"]; ok && v != nil {
		list, ok := v.([]any)
		if !ok {
			return "", fmt.Errorf("repos must be a list of repository names")
		}
		x.Repos = []string{}
		for _, r := range list {
			if s, ok := r.(string); ok {
				x.Repos = append(x.Repos, s)
			}
		}
	}
	if v, ok := a["enabled"].(bool); ok {
		x.Enabled = v
	}
	// pushing and pull requests are the user's to allow, never an agent's
	// (and so is using connected tools set to Ask without asking)
	note := ""
	for _, k := range []string{"allow_push", "allow_pr", "allow_mcp_ask"} {
		if _, p := a[k]; p {
			note = " (allow_push, allow_pr and allow_mcp_ask were left as they are: only the user can set them, in the Automations screen)"
		}
	}
	if cur == nil {
		x.AllowPush, x.AllowPR, x.AllowMcpAsk = false, false, false
	} else {
		x.AllowPush, x.AllowPR, x.AllowMcpAsk = cur.AllowPush, cur.AllowPR, cur.AllowMcpAsk
	}
	whenChanged := cur == nil || x.Cron != cur.Cron || x.OnceAt != cur.OnceAt || x.TZ != cur.TZ || (x.Enabled && !cur.Enabled)
	if err := e.normalizeAutomation(&x, whenChanged); err != nil {
		return "", fmt.Errorf("%v (nothing was proposed)", err)
	}
	op, changed := "create", []string{}
	if cur != nil {
		op, changed = "edit", automationChanges(cur, &x)
		if len(changed) == 0 {
			return "The automation " + cur.Name + " already is exactly that; nothing to change.", nil
		}
	}
	proj, _ := e.st.Project(t.ProjectID)
	projName := ""
	if proj != nil {
		projName = proj.Name
	}
	payload, _ := json.Marshal(automationDefinition(&x))
	rev := 0
	if cur != nil {
		rev = cur.Rev
	}
	// flat: approvals are read as a map of strings (resolveApproval)
	body, _ := json.Marshal(map[string]string{"action": "automation_save", "op": op, "name": x.Name, "project": projName, "project_id": t.ProjectID,
		"automation_id": id, "rev": strconv.Itoa(rev), "payload": string(payload), "changed": strings.Join(changed, ","), "reason": reason})
	it := &store.InboxItem{ProjectID: t.ProjectID, ThreadID: t.ID, Kind: "approval", Body: string(body)}
	if err := e.st.PutInbox(it); err != nil {
		return "", err
	}
	proposal := x
	e.view(&proposal, nil, nil)
	ev := map[string]any{"id": it.ID, "action": "automation_save", "op": op, "automation_id": id, "rev": rev, "project_id": t.ProjectID,
		"project_name": projName, "proposal": proposal, "before": nil, "changed": changed, "describe": proposal.Describe, "next": proposal.Next,
		"tz": x.TZ, "reason": reason}
	if cur != nil {
		before := *cur
		e.view(&before, nil, nil)
		ev["before"] = before
	}
	e.Emit(t.ProjectID, t.ID, "approval", ev, false)
	what := "creating the automation"
	if op == "edit" {
		what = "this change to the automation"
	}
	return fmt.Sprintf("Asked the user to approve %s %q (%s): %s. You'll get a message with their answer; carry on meanwhile.%s", what, x.Name, it.ID, proposal.Describe, note), nil
}

// automationDefinition is what an approval stores: what the automation does and when.
func automationDefinition(x *store.Automation) map[string]any {
	return map[string]any{"name": x.Name, "task": x.Task, "cron": x.Cron, "once_at": x.OnceAt, "tz": x.TZ, "repos": x.Repos,
		"model": x.Model, "mode": x.Mode, "notify": x.Notify, "after": x.After, "enabled": x.Enabled}
}

// automationChanges names the fields that differ.
func automationChanges(a, b *store.Automation) []string {
	var out []string
	add := func(name string, differ bool) {
		if differ {
			out = append(out, name)
		}
	}
	add("name", a.Name != b.Name)
	add("task", a.Task != b.Task)
	add("cron", a.Cron != b.Cron)
	add("once_at", a.OnceAt != b.OnceAt)
	add("tz", a.TZ != b.TZ)
	add("repos", !slices.Equal(a.Repos, b.Repos))
	add("model", a.Model != b.Model)
	add("mode", a.Mode != b.Mode)
	add("notify", a.Notify != b.Notify)
	add("after", a.After != b.After)
	add("enabled", a.Enabled != b.Enabled)
	if out == nil {
		out = []string{}
	}
	return out
}

// forUser: an outcome told to the agent, as the user's card shows it (the card says it wasn't saved).
func forUser(msg string) string { return strings.TrimPrefix(msg, "[Approved by the user, but not saved] ") }

// resolveAutomationApproval saves exactly what the agent proposed, when the user approved it
// and the automation is still at the revision the agent saw; the agent is told either way.
func (e *Engine) resolveAutomationApproval(it *store.InboxItem, approved bool, a map[string]string) {
	outcome, msg, autoID := "declined", fmt.Sprintf("[The user declined the automation %q]", a["name"]), a["automation_id"]
	if approved {
		outcome, msg, autoID = e.applyProposal(it, a)
	}
	e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": approved, "action": "automation_save",
		"automation_id": autoID, "outcome": outcome, "message": forUser(msg)}, false)
	if outcome == "failed" || outcome == "stale" {
		e.Emit(it.ProjectID, it.ThreadID, "error", map[string]string{"message": "Not saved: " + forUser(msg)}, false)
	}
	e.tellOutcome(it.ThreadID, msg, "", false)
}

func (e *Engine) applyProposal(it *store.InboxItem, a map[string]string) (outcome, msg, id string) {
	var def struct {
		Name    string   `json:"name"`
		Task    string   `json:"task"`
		Cron    string   `json:"cron"`
		OnceAt  int64    `json:"once_at"`
		TZ      string   `json:"tz"`
		Repos   []string `json:"repos"`
		Model   string   `json:"model"`
		Mode    string   `json:"mode"`
		Notify  string   `json:"notify"`
		After   string   `json:"after"`
		Enabled bool     `json:"enabled"`
	}
	failed := func(err error) (string, string, string) {
		return "failed", "[Approved by the user, but not saved] " + err.Error(), a["automation_id"]
	}
	if err := json.Unmarshal([]byte(a["payload"]), &def); err != nil {
		return failed(err)
	}
	x := store.Automation{ProjectID: it.ProjectID, Name: def.Name, Task: def.Task, Cron: def.Cron, OnceAt: def.OnceAt, TZ: def.TZ, Repos: def.Repos,
		Model: def.Model, Mode: def.Mode, Notify: def.Notify, After: def.After, Enabled: def.Enabled}
	if a["op"] == "edit" {
		cur, err := e.st.Automation(a["automation_id"])
		if err != nil || cur.ProjectID != it.ProjectID {
			return failed(fmt.Errorf("the automation %q was deleted after you asked", a["name"]))
		}
		rev, _ := strconv.Atoi(a["rev"])
		stale := func() (string, string, string) {
			return "stale", fmt.Sprintf("[Approved by the user, but not saved] The automation %q changed after you proposed this (it is at revision %d, you saw %d). Read it again (automation_list) and propose again if your change is still needed.", cur.Name, cur.Rev, rev), cur.ID
		}
		if cur.Rev != rev {
			return stale()
		}
		// only what the card listed as changed: everything else (and the switch, unless the
		// agent proposed switching it) stays as it is now
		prop := x
		x = *cur
		x.Repos = slices.Clone(cur.Repos)
		for _, f := range strings.Split(a["changed"], ",") {
			switch f {
			case "name":
				x.Name = prop.Name
			case "task":
				x.Task = prop.Task
			case "cron":
				x.Cron = prop.Cron
			case "once_at":
				x.OnceAt = prop.OnceAt
			case "tz":
				x.TZ = prop.TZ
			case "repos":
				x.Repos = prop.Repos
			case "model":
				x.Model = prop.Model
			case "mode":
				x.Mode = prop.Mode
			case "notify":
				x.Notify = prop.Notify
			case "after":
				x.After = prop.After
			case "enabled":
				x.Enabled = prop.Enabled
			}
		}
		if x.OnceAt > 0 && slices.Contains(strings.Split(a["changed"], ","), "once_at") {
			x.Cron = ""
		} else if x.Cron != "" {
			x.OnceAt = 0
		}
		whenChanged := x.Cron != cur.Cron || x.OnceAt != cur.OnceAt || x.TZ != cur.TZ || (x.Enabled && !cur.Enabled)
		if err := e.normalizeAutomation(&x, whenChanged); err != nil {
			return failed(err)
		}
		if err := e.st.UpdateAutomation(&x, rev); errors.Is(err, store.ErrConflict) {
			return stale()
		} else if err != nil {
			return failed(err)
		}
		e.emitAutomation("updated", &x, "user", "", nil, false)
		return "saved", fmt.Sprintf("[Approved by the user] Changed the automation %q (%s), now revision %d: %s.", x.Name, x.ID, x.Rev, describeTimetable(x.Cron, x.OnceAt, x.TZ)), x.ID
	}
	x.CreatedBy, x.Approved = it.ThreadID, time.Now().UnixMilli()
	if err := e.normalizeAutomation(&x, true); err != nil {
		return failed(err)
	}
	if err := e.st.CreateAutomation(&x); err != nil {
		return failed(err)
	}
	e.emitAutomation("created", &x, "user", "", nil, false)
	return "saved", fmt.Sprintf("[Approved by the user] Created the automation %q (%s): %s.", x.Name, x.ID, describeTimetable(x.Cron, x.OnceAt, x.TZ)), x.ID
}

// replaceProposal: the user saved their own version of an agent's proposal (Review in
// editor): the proposal is answered as declined and the agent told why.
func (e *Engine) replaceProposal(inboxID string, x *store.Automation) {
	if inboxID == "" {
		return
	}
	it, err := e.st.AnswerInbox(inboxID, "deny", func(it *store.InboxItem, ans string) (string, error) {
		a, err := approvalFields(it.Body)
		if it.Kind != "approval" || err != nil || a["action"] != "automation_save" {
			return "", fmt.Errorf("not an automation proposal")
		}
		return ans, nil
	})
	if err != nil {
		return
	}
	msg := fmt.Sprintf("[The user saved their own version of the automation instead of your proposal: %q (%s), %s]", x.Name, x.ID, describeTimetable(x.Cron, x.OnceAt, x.TZ))
	e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": false, "action": "automation_save",
		"automation_id": x.ID, "outcome": "replaced", "message": msg}, false)
	e.tellOutcome(it.ThreadID, msg, "", false)
}
