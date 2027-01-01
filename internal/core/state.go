package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The coordinator's state note. A small model keeps the project's state in its own narrative,
// and it drifts: it told the user finished agents were "still working", waited on answers
// already in its input, and forgot spawns refused at the agent limit. So every turn of a
// project's coordinator (a user's message, an agent's report or message: whatever starts it)
// opens with a note built right then from the database alone: its agents (what each was asked,
// its status, its report, its pull request), the questions waiting for the user, and the
// spawns refused at the limit that are still pending. It comes in the chat's keyed frame
// (notekey.go): Switchboard's word, which the prompt says to trust over memory.
//
// It goes into the context every turn and stays in its history, so it's kept to a few hundred
// tokens: one line per item, text clipped, rows capped (each cap says how many it left out).
// A realistic project (6 agents, 3 pull requests, a consult, a question, a pending spawn) measures about
// 1,900 characters, some 470 tokens (TestStateBlockSize; it fails past 2,400). Finished
// agents stay listed for finishedFull (an hour, as in team status) so a report that just came
// in reads as done; older ones are only counted, and an agent with an open request is listed
// whatever its age.

// Bounds of the state note.
const (
	stateAgents       = 8   // agents listed (at work first); the rest counted
	stateQuestions    = 4   // questions waiting for the user listed; the rest counted
	statePending      = 6   // pending spawns listed; the rest counted
	stateTaskClip     = 80  // the first line of an agent's task, or a pending spawn's
	stateCheckClip    = 120 // the verification line of a report
	stateAskClip      = 140 // a question
	stateSibling      = 5   // open requests listed per repository, the rest counted
	stateSiblingClip  = 100 // a request's title
	stateSiblingRepos = 4   // repositories listed, the rest counted
	stateClosedRows   = 6   // requests merged or closed lately listed, the rest counted
	stateClosedLately = 24 * time.Hour
	stateConsults     = 2  // consult agents named on an agent's line, the rest counted
	stateConsultClip  = 60 // the first line of what one was asked
	// how many of the coordinator's newest subagent_started and agent_message events are
	// read, in one query, for the agents' tasks and reports (a listed agent is recent)
	stateEventScan = 400
)

// maxPendingSpawns: a coordinator's pending spawns are refused past this many (it should
// start or drop some first).
const maxPendingSpawns = 20

// endingTurnFor: an agent that reported during its turn counts as ending it (its slot free,
// its status what the report set) only this long after the report. One that goes on working
// for longer (messages that came mid-turn) is at work again: it holds its slot.
const endingTurnFor = 60 * time.Second

// errAgentLimit: a spawn refused because the project has its limit of agents at work.
var errAgentLimit = errors.New("agent limit")

type agentLimitError struct{ active, limit int }

func (e *agentLimitError) Error() string {
	return fmt.Sprintf("%d agents are already active in this project (limit %d); wait for one to report", e.active, e.limit)
}
func (e *agentLimitError) Is(target error) bool { return target == errAgentLimit }

// activeAgents: the project's agents at work right now (running or starting), which the
// agent limit counts. Idle and finished ones don't, nor one that has reported and is only
// ending its turn (its status follows when the turn ends: reportStatus), for endingTurnFor
// after its report. Its report wakes the coordinator at once, so that turn's note, and a
// spawn in it, already see the slot free.
func (e *Engine) activeAgents(projectID string) (int, error) {
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return 0, err
	}
	return e.activeAmong(threads), nil
}

// activeAmong is activeAgents over the project's chats, already read.
func (e *Engine) activeAmong(threads []store.Thread) int {
	n := 0
	for _, x := range threads {
		if x.Kind == "sub" && x.Consult == "" && (x.Status == "running" || x.Status == "starting" || e.ModelWaitOf(x.ID) != nil) && e.endingTurnAs(x.ID) == "" { // (consult agents don't count: D11, consult.go; one waiting for its model does: modelwait.go)
			n++
		}
	}
	return n
}

// endingTurnAs: the status a chat reported its way to during the turn it's still in (done, or
// idle with an open request), "" when none, or when it reported over endingTurnFor ago and
// is still at it.
func (e *Engine) endingTurnAs(id string) string {
	rt := e.liveRuntime(id)
	if rt == nil {
		return ""
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if !rt.busy || time.Since(rt.reportedAt) > endingTurnFor {
		return ""
	}
	return rt.afterTurn
}

// stateLine is text Switchboard didn't write (a task, a title, a question), made one line
// that can't close the note's frame, open another, or pass for one of Switchboard's lines.
func stateLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = unframed(agentFrames.Replace(s)) // ("[switchboard", "[ Switchboard" too)
	return clip(s, n)
}

// firstLine: the first non-empty line of a text.
func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			return ln
		}
	}
	return ""
}

// shortModel: a model's label, or its name, without the price (the note stays short).
func (e *Engine) shortModel(id string) string {
	if id == "" {
		return ""
	}
	m, err := e.st.Model(id)
	if err != nil {
		return id
	}
	return cmp.Or(m.Caps.Label, m.Name, id)
}

type stateAgent struct {
	t        store.Thread
	rank     int // 0 at work, 1 with an open request, 2 waiting (idle, stopped, error), 3 finished
	task     string
	reported int64              // when it last reported (0 never)
	wrote    int64              // when it last wrote to the coordinator with a message, not a report (0 never)
	waiting  bool               // idle with messages waiting to start its next turn
	runLine  string             // its latest report's run line (runledger.go)
	runBrief string             // ... in short, verdict first
	pr       *store.PullRequest // its newest request
	timer    *store.Timer       // its next timer (timers.go)
	consults []stateConsult     // its consult agents at work
}

// stateBlock is the coordinator's state note for the turn about to start, framed. When the
// records can't be read, it says the state is unavailable this turn (a note of zeros and
// "none" under "trust it over your memory" would mislead it).
func (e *Engine) stateBlock(t *store.Thread) string {
	b, err := e.stateNote(t)
	if err != nil {
		log.Printf("chat %s: state note: %v", t.ID, err)
		b = "[Switchboard] Project state unavailable this turn: Switchboard couldn't read its records. " +
			"Check with switchboard_team_status and list_agents before you tell the user where things stand.\n"
	}
	return strings.TrimPrefix(e.noteFrame(t.ID, b), "\n\n")
}

// stateNote is the state note's text; an error when a record it needs can't be read.
func (e *Engine) stateNote(t *store.Thread) (string, error) {
	var b strings.Builder
	b.WriteString("[Switchboard] Project state now, from Switchboard's records (it replaces earlier state notes; trust it over your memory).\n")

	// slots: the same count the limit refuses by
	threads, err := e.st.Threads(t.ProjectID)
	if err != nil {
		return "", err
	}
	active := e.activeAmong(threads)
	free := max(e.cfg.MaxActive-active, 0)
	fmt.Fprintf(&b, "Agents at work in the project: %d of %d (%d free).\n", active, e.cfg.MaxActive, free)

	// its agents
	kids, err := e.st.Children(t.ID)
	if err != nil {
		return "", err
	}
	tasks, reports, wrote := map[string]string{}, map[string]struct {
		ts             int64
		runLine, brief string
	}{}, map[string]int64{}
	evs, err := e.st.RecentEvents(t.ID, []string{"subagent_started", "agent_message"}, stateEventScan)
	if err != nil {
		return "", err
	}
	for _, ev := range evs { // (oldest first: the latest report wins)
		var p struct {
			Child, Task, From, Kind string
			RunLine                 string `json:"run_line"`
			RunBrief                string `json:"run_brief"`
		}
		if json.Unmarshal(ev.Payload, &p) != nil {
			continue
		}
		switch {
		case ev.Type == "subagent_started":
			tasks[p.Child] = p.Task
		case p.Kind == "report" && p.From != t.ID:
			reports[p.From] = struct {
				ts             int64
				runLine, brief string
			}{ev.TS, p.RunLine, p.RunBrief}
		case p.Kind == "agent" && p.From != t.ID:
			wrote[p.From] = ev.TS
		}
	}
	prs := map[string]*store.PullRequest{} // each chat's newest
	all, err := e.st.PullRequests(t.ProjectID, "")
	if err != nil {
		return "", err
	}
	for i := range all { // (newest first)
		if _, ok := prs[all[i].ThreadID]; !ok || (all[i].State == "open" && prs[all[i].ThreadID].State != "open") {
			prs[all[i].ThreadID] = &all[i]
		}
	}
	timers := map[string]*store.Timer{} // each chat's next
	tms, _ := e.st.ProjectTimers(t.ProjectID)
	for i := range tms { // (next due first)
		if _, ok := timers[tms[i].ThreadID]; !ok {
			timers[tms[i].ThreadID] = &tms[i]
		}
	}
	consults, err := e.stateConsultsOf(threads)
	if err != nil {
		return "", err
	}
	recent := time.Now().Add(-finishedFull).UnixMilli()
	var listed []stateAgent
	oldFinished := 0
	for _, k := range kids {
		if k.Status == "running" || k.Status == "starting" { // reported, its turn ending: as it will be
			if after := e.endingTurnAs(k.ID); after != "" {
				k.Status = after
			}
		}
		full := len(evs) >= stateEventScan // (the read stopped short of the start: older ones may be further back)
		task, ok := tasks[k.ID]
		if !ok && full { // (started before the events read above)
			if ev, err := e.st.LatestEventWith(t.ID, "subagent_started", map[string]string{"child": k.ID}); err == nil {
				var p struct{ Task string }
				_ = json.Unmarshal(ev.Payload, &p)
				task = p.Task
			}
		}
		a := stateAgent{t: k, task: firstNonEmpty(firstLine(task), k.Title), pr: prs[k.ID], timer: timers[k.ID], wrote: wrote[k.ID], consults: consults[k.ID]}
		if r, ok := reports[k.ID]; ok {
			a.reported, a.runLine, a.runBrief = r.ts, r.runLine, r.brief
		} else if !full {
		} else if ev, err := e.st.LatestEventWith(t.ID, "agent_message", map[string]string{"from": k.ID, "kind": "report"}); err == nil {
			// (older than the events read above: an agent kept open long, with its request)
			var p struct {
				RunLine  string `json:"run_line"`
				RunBrief string `json:"run_brief"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			a.reported, a.runLine, a.runBrief = ev.TS, p.RunLine, p.RunBrief
		}
		if k.Status == "idle" {
			n, _ := e.st.StartingMail(k.ID)
			a.waiting = n > 0
		}
		openPR := a.pr != nil && a.pr.State == "open"
		finished := k.Archived || k.Status == "done"
		switch {
		case k.Status == "running" || k.Status == "starting" || len(a.consults) > 0: // (its consult is at work: never cut by the cap for waiting ones)
			a.rank = 0
		case openPR:
			a.rank = 1
		case !finished:
			a.rank = 2
		default:
			a.rank = 3
		}
		if a.rank == 3 && k.Updated < recent { // finished over an hour ago: counted only
			oldFinished++
			continue
		}
		listed = append(listed, a)
	}
	slices.SortStableFunc(listed, func(x, y stateAgent) int {
		return cmp.Or(cmp.Compare(x.rank, y.rank), cmp.Compare(y.t.Updated, x.t.Updated), strings.Compare(x.t.ID, y.t.ID))
	})
	b.WriteString("\nYour agents:")
	if len(listed) == 0 {
		b.WriteString(" none")
		if oldFinished == 0 {
			b.WriteString(".")
		}
	}
	b.WriteString("\n")
	for _, a := range listed[:min(len(listed), stateAgents)] {
		b.WriteString(e.stateAgentRow(a) + "\n")
	}
	if n := len(listed) - stateAgents; n > 0 {
		fmt.Fprintf(&b, "(+%d more not listed: switchboard_team_status has them all)\n", n)
	}
	if oldFinished > 0 {
		fmt.Fprintf(&b, "(%d finished agents archived over an hour ago, not listed)\n", oldFinished)
	}
	// agents the user deleted lately: gone from the records above, which says nothing of them
	if rows := e.removedLately(t.ID); len(rows) > 0 {
		b.WriteString("Deleted by the user lately (gone, with their branches; don't message them):\n")
		b.WriteString(strings.Join(clipList(rows, stateAgents), "\n") + "\n")
	}

	// the project's other open requests, not on an agent's line above: the sibling work the
	// coordinator should see at a glance
	if rows := e.stateSiblingRows(all, listed[:min(len(listed), stateAgents)]); len(rows) > 0 {
		b.WriteString("\nOther open requests in this project (not on an agent's line above), by repo:\n")
		b.WriteString(strings.Join(rows, "\n") + "\n")
	}
	// and where the rest stand when no line above says: none open at all, and the ones that
	// merged or closed lately. Without it a note listing no agents said nothing of requests,
	// and a small model answered "are all the PRs merged?" from what it remembered.
	b.WriteString(stateRequestsLine(all, listed[:min(len(listed), stateAgents)]))

	// questions waiting for the user (theirs or an agent's)
	var qs []string
	items, err := e.st.Inbox(true)
	if err != nil {
		return "", err
	}
	for _, it := range items { // (newest first)
		if it.Kind != "question" || it.ProjectID != t.ProjectID {
			continue
		}
		who := it.ThreadID
		if who == t.ID {
			who = "you"
		}
		qs = append(qs, fmt.Sprintf("- %s, asked by %s %s ago: %s", it.ID, who, since(it.Created), stateLine(it.Body, stateAskClip)))
	}
	b.WriteString("\nQuestions waiting for the user:")
	if len(qs) == 0 {
		b.WriteString(" none.\n")
	} else {
		b.WriteString("\n" + strings.Join(clipList(qs, stateQuestions), "\n") + "\n")
	}

	// its own todo list: OpenCode doesn't show it again, so after a context clear or a
	// compaction a small model didn't know it had one, called the user's "clear the todos"
	// impossible and made up a rule that only the user may tick items
	b.WriteString(e.stateTodos(t))

	// spawns refused at the limit, still pending
	pend, err := e.st.PendingSpawns(t.ID)
	if err != nil {
		return "", err
	}
	if len(pend) > 0 {
		b.WriteString("\nPending spawns (refused at the agent limit; nothing starts them: spawn_agent when a slot is free, or drop_pending with a reason):\n")
		var rows []string
		for _, p := range pend {
			row := fmt.Sprintf("- %s%s, waiting %s", p.ID, roleTag(p.Role), since(p.Created))
			if p.Model != "" {
				row += ", model " + stateLine(p.Model, 40)
			}
			if p.Refusals > 1 {
				row += fmt.Sprintf(", refused %d times", p.Refusals)
			}
			rows = append(rows, row+": "+stateLine(firstLine(p.Task), stateTaskClip))
		}
		b.WriteString(strings.Join(clipList(rows, statePending), "\n") + "\n")
	}
	b.WriteString(e.mentionsLine(t)) // (the models the user mentioned for work not started yet: spawnguard.go)
	return b.String(), nil
}

// stateOwnTodos: the coordinator's own todo list as the user sees it, "" when it has none.
func stateOwnTodos(items []todoItem) string {
	if len(items) == 0 {
		return ""
	}
	open, done := openTodoLines(items, "  ")
	head := "\nYour todo list, as the user sees it in the plan panel. It is yours: keep it true with todowrite " +
		"(tick what's done completed, cancel what's no longer wanted, or write it again; write it empty when the user asks to clear it)."
	if open == "" {
		return fmt.Sprintf("%s %d done, nothing open.\n", head, done)
	}
	return fmt.Sprintf("%s %d done; open:\n%s", head, done, open)
}

// followUpHint is on the status of an agent that more work on its task should go back to
// (orchestrator.md, rule 2, names it word for word).
const followUpHint = "more work on its task goes to it by message"

// takesFollowUps: more work on what the agent did goes to it by message rather than to a new
// agent. A message wakes an idle agent, and brings back one that reported and was archived,
// in the same session, workspace and branch, as long as those are still there: not when it
// was marked done (its request merged, its work accepted, or the user's word, even while that's
// still finishing) or its disk was
// freed (then it would start a fresh session that doesn't know its task). Not one at work or
// with a message already waiting (it has its next turn), nor one stopped or failed.
func takesFollowUps(k store.Thread, waiting bool) bool {
	if k.DoneBy != "" || doneRequestOf(&k) != nil || k.Disk == diskFreed || waiting { // (a Mark done still finishing: a message would undo it)
		return false
	}
	return k.Status == "idle" || k.Status == "done"
}

// stateAgentRow is one agent's line: id and role, model, status, its request, its report,
// what it was asked.
func (e *Engine) stateAgentRow(a stateAgent) string {
	k := a.t
	parts := []string{"- " + k.ID + roleTag(stateLine(k.Role, 40))}
	if m := e.shortModel(k.ModelID); m != "" {
		parts[0] += " [" + stateLine(m, 40) + "]"
	}
	status := k.Status
	switch {
	case k.Status == "running" || k.Status == "starting":
		status += " " + since(k.Updated)
	case k.Archived || k.Status == "done":
		status = "done " + since(k.Updated) + " ago"
	case k.Status == "idle" && a.waiting:
		status = "idle, a message waiting to start its turn"
	case (k.Status == "idle" || k.Status == "stopped") && a.timer != nil: // (stopped: its container paused while it waits)
		status = "idle, waiting on its timer " + timerLine(*a.timer)
	case k.Status == "idle" && a.reported == 0 && a.wrote > 0:
		status = "idle, wrote to you " + since(a.wrote) + " ago (a message, no report)"
	case k.Status == "idle" && a.reported == 0:
		status = "idle, turn ended without a report"
	default:
		status += " " + since(k.Updated)
	}
	if takesFollowUps(k, a.waiting) {
		status += ", " + followUpHint
	}
	parts = append(parts, status)
	if s := e.stateConsultPart(k.ProjectID, a.consults); s != "" {
		parts = append(parts, s)
	}
	if pr := a.pr; pr != nil {
		s := fmt.Sprintf("PR #%d %s", pr.Number, pr.State)
		if pr.State == "open" {
			var bits []string
			if pr.Draft {
				bits = append(bits, "draft")
			}
			if pr.Checks != "" && pr.Checks != "unknown" && pr.Checks != "none" {
				bits = append(bits, "checks "+pr.Checks)
			}
			if pr.Conflict {
				bits = append(bits, "conflicts")
			}
			if pr.ChangesRequested {
				bits = append(bits, "changes requested")
			}
			if len(bits) > 0 {
				s += " (" + strings.Join(bits, ", ") + ")"
			}
		}
		parts = append(parts, s)
	}
	if a.reported > 0 {
		r := "reported " + since(a.reported) + " ago"
		switch { // (Switchboard's own line, from the event's field: stateLine only shortens it)
		case a.runBrief != "": // (verdict first: a clip can't cut off the result that matters)
			r += " (" + stateLine(a.runBrief, 2*stateCheckClip) + ")"
		case a.runLine != "": // (a report from before the short form)
			r += " (" + stateLine(a.runLine, stateCheckClip) + ")"
		}
		parts = append(parts, r)
	} else if k.Status != "idle" && k.Status != "running" && k.Status != "starting" {
		parts = append(parts, "no report")
	}
	if a.task != "" {
		parts = append(parts, "asked: "+stateLine(a.task, stateTaskClip))
	}
	return strings.Join(parts, "; ")
}

// stateConsult is a consult agent at work, as its asker's line names it.
type stateConsult struct {
	t    store.Thread
	task string
}

// stateConsultsOf: the consult agents at work among a project's chats, by the chat that asked
// them. Not an advisor's call (its asker waits for the answer), nor one that has reported: its
// asker has the report.
func (e *Engine) stateConsultsOf(threads []store.Thread) (map[string][]stateConsult, error) {
	out := map[string][]stateConsult{}
	for _, c := range threads {
		if !openConsult(&c) {
			continue
		}
		rec, err := e.consultRecErr(c.ID)
		if err != nil {
			return nil, err
		}
		if rec.Asked == 0 || rec.Report != 0 || rec.Initiator == advisorInitiator || rec.Initiator == workflowInitiator { // (Asked 0: being created)
			continue
		}
		out[c.ParentID] = append(out[c.ParentID], stateConsult{t: c, task: rec.Task})
	}
	return out, nil
}

// consultLabelRe: the label a user's @model leaves in the consult's task (rewriteMentions); the
// line names the model already.
var consultLabelRe = lazyRegexp(`\[consult agent on model "(?:[^"\\]|\\.)*", account "(?:[^"\\]|\\.)*"\]`)

// stateConsultPart: an agent's consults on its line ("" none).
func (e *Engine) stateConsultPart(projectID string, cs []stateConsult) string {
	var parts []string
	for _, c := range cs[:min(len(cs), stateConsults)] {
		s := "its consult agent " + c.t.ID + roleTag(consultStage(&c.t))
		if m := e.shortModel(c.t.ModelID); m != "" {
			s += " [" + stateLine(m, 40) + "]"
		}
		what := "this agent's work"
		if task := firstLine(consultLabelRe.get().ReplaceAllString(c.task, "")); task != "" {
			what = stateLine(e.maskText(projectID, task), stateConsultClip)
		}
		parts = append(parts, s+" is working on: "+what)
	}
	if n := len(cs) - len(parts); n > 0 {
		parts = append(parts, fmt.Sprintf("+%d more of its consult agents at work", n))
	}
	return strings.Join(parts, "; ")
}

// stateSiblingRows renders the project's open requests that no agent's line in the note
// shows (shown: the agents listed; a line has its agent's newest request only) — in-flight
// work in a sibling repository, an agent's request in a second repository, one of an agent
// past the note's cap — one line per repository, with at most stateSiblingRepos listed (the
// rest counted) and at most stateSibling requests in each line (the rest counted). `all` is
// the project's requests, newest first.
// stateRequestsLine: "none open" when the project has no open request, and the requests that
// merged or closed in the last day and aren't on an agent's line.
func stateRequestsLine(all []store.PullRequest, shown []stateAgent) string {
	onLine := map[[2]string]bool{}
	for _, a := range shown {
		if a.pr != nil {
			onLine[[2]string{a.pr.Repo, fmt.Sprint(a.pr.Number)}] = true
		}
	}
	open := 0
	var lately []string
	since := time.Now().Add(-stateClosedLately).UnixMilli()
	for _, pr := range all {
		switch {
		case pr.State == "open":
			open++
		case pr.Updated >= since && !onLine[[2]string{pr.Repo, fmt.Sprint(pr.Number)}]:
			lately = append(lately, fmt.Sprintf("%s#%d %s", stateLine(pr.Repo, 40), pr.Number, pr.State))
		}
	}
	out := ""
	if open == 0 {
		out = "\nOpen pull requests in this project: none.\n"
	}
	if len(lately) > 0 {
		out += "Merged or closed in the last day: " + strings.Join(clipList(lately, stateClosedRows), "; ") + "\n"
		if open > 0 {
			out = "\n" + out
		}
	}
	return out
}

func (e *Engine) stateSiblingRows(all []store.PullRequest, shown []stateAgent) []string {
	onLine := map[[2]string]bool{} // repo, number
	for _, a := range shown {
		if a.pr != nil {
			onLine[[2]string{a.pr.Repo, fmt.Sprint(a.pr.Number)}] = true
		}
	}
	type group struct {
		repo string
		rows []string
		open int
	}
	var gs []group
	byRepo := map[string]int{}
	for _, pr := range all { // (newest first)
		if pr.State != "open" || onLine[[2]string{pr.Repo, fmt.Sprint(pr.Number)}] {
			continue
		}
		n, ok := byRepo[pr.Repo]
		if !ok {
			n = len(gs)
			byRepo[pr.Repo] = n
			gs = append(gs, group{repo: pr.Repo})
		}
		gs[n].open++
		if len(gs[n].rows) < stateSibling {
			gs[n].rows = append(gs[n].rows, fmt.Sprintf("#%d %s", pr.Number, stateLine(pr.Title, stateSiblingClip)))
		}
	}
	rows := []string{}
	for i, g := range gs {
		if i >= stateSiblingRepos {
			break
		}
		row := "- " + stateLine(g.repo, 40) + ": " + strings.Join(g.rows, "; ")
		if n := g.open - len(g.rows); n > 0 {
			row += fmt.Sprintf(" (+%d more)", n)
		}
		rows = append(rows, row)
	}
	if n := len(gs) - len(rows); n > 0 {
		rows = append(rows, fmt.Sprintf("(+%d more repos not listed)", n))
	}
	return rows
}

// turnPrompt is a turn's prompt: for a project's coordinator, the state note first (and the
// refresh brief, when its session was just started afresh), then the messages.
func (e *Engine) turnPrompt(t *store.Thread, mails []store.Mail, text string) string {
	if !leanChat(t) {
		return text + e.followUpTodoNote(t, mails) + e.timersNote(t)
	}
	return e.stateBlock(t) + "\n\n" + e.refreshPrompt(t, mails, text) + e.followUpTodoNote(t, mails) + e.timersNote(t)
}

// ---------- pending spawns ----------

// trackRefusedSpawn records a coordinator's spawn refused at the agent limit as pending (or
// counts a retry of one), and is the refusal it's told.
func (e *Engine) trackRefusedSpawn(t *store.Thread, role, task, model, effort, todo string, refusal error) error {
	if role = store.CleanRole(role); role == "" {
		role = "agent"
	}
	p := &store.PendingSpawn{ProjectID: t.ProjectID, ThreadID: t.ID, Role: role, Model: model, Effort: effort, Task: task}
	created, err := e.st.AddPendingSpawn(p, maxPendingSpawns)
	if errors.Is(err, store.ErrConflict) {
		return fmt.Errorf("%v. Not started, and not tracked either: %d spawns are pending already. Start or drop those first (Switchboard's state note lists them)", refusal, maxPendingSpawns)
	}
	if err != nil {
		return refusal
	}
	e.linkTodo(t, todo, p.ID)
	if created {
		e.Emit(t.ProjectID, t.ID, "pending_spawn", map[string]any{"action": "added", "id": p.ID, "role": p.Role, "model": p.Model, "task": clip(task, 500)}, false)
		return fmt.Errorf("%v. Not started: Switchboard tracks it as pending spawn %s%s and lists it in its state note at the start of each of your turns, "+
			"until you start it (switchboard_spawn_agent again once a slot is free: an agent reports or stops) or drop it (switchboard_drop_pending, with a reason). "+
			"Nothing starts it by itself. Tell the user it waits for a free slot", refusal, p.ID, roleTag(p.Role))
	}
	return fmt.Errorf("%v. Still not started: it is pending spawn %s%s (refused %d times). Don't retry until the state note shows a free slot; "+
		"meanwhile tell the user it waits, or drop it (switchboard_drop_pending)", refusal, p.ID, roleTag(p.Role), p.Refusals)
}

// pendingStarted: the coordinator started an agent; the pending spawn it is for is no longer
// pending. At most one goes: the one spawn_agent named (pending: its id), else the oldest
// whose task is the same (case and spacing aside). Nothing else: an agent of the same role
// may be for other work, and a pending spawn cleared by mistake is work forgotten, while one
// left listed only asks to be dropped. It returns the one cleared.
func (e *Engine) pendingStarted(t *store.Thread, child *store.Thread, task, id string) *store.PendingSpawn {
	pend, err := e.st.PendingSpawns(t.ID)
	if err != nil || len(pend) == 0 {
		return nil
	}
	i := -1
	if id = strings.TrimSpace(id); id != "" {
		i = slices.IndexFunc(pend, func(p store.PendingSpawn) bool { return p.ID == id })
	}
	if i < 0 {
		i = slices.IndexFunc(pend, func(p store.PendingSpawn) bool { return store.SameTask(p.Task, task) })
	}
	if i < 0 {
		return nil
	}
	p := pend[i]
	l := e.lock("todos:" + t.ID) // (its links never point at nobody meanwhile)
	l.Lock()
	err = e.st.DeletePendingSpawn(p.ID)
	if err == nil {
		_ = e.st.MoveTodoLinks(t.ID, p.ID, child.ID)
	}
	l.Unlock()
	if err != nil {
		return nil
	}
	e.Emit(t.ProjectID, t.ID, "pending_spawn", map[string]any{"action": "started", "id": p.ID, "role": p.Role, "child": child.ID}, false)
	return &p
}

// dropPending: the coordinator drops one of its pending spawns, with a reason.
func (e *Engine) dropPending(t *store.Thread, id, reason string) (string, error) {
	p, err := e.st.PendingSpawn(id)
	if err != nil || p.ThreadID != t.ID {
		return "", fmt.Errorf("no pending spawn %q of yours (Switchboard's state note lists them)", id)
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return "", fmt.Errorf("reason is required: say why it's no longer wanted")
	}
	if err := e.st.DeletePendingSpawn(p.ID); err != nil {
		return "", fmt.Errorf("no pending spawn %q of yours", id)
	}
	e.Emit(t.ProjectID, t.ID, "pending_spawn", map[string]any{"action": "dropped", "id": p.ID, "role": p.Role, "reason": clip(reason, 500), "by": t.ID}, false)
	return fmt.Sprintf("Dropped pending spawn %s%s: it's no longer listed. Tell the user, if they asked for that work.", p.ID, roleTag(p.Role)), nil
}

// DropPendingSpawn: the user drops a pending spawn from an app (DELETE /pending-spawns/{id}),
// with an optional reason. The coordinator's next state note no longer lists it. ErrNotFound
// when it was started or dropped already.
func (e *Engine) DropPendingSpawn(id, reason string) error {
	p, err := e.st.PendingSpawn(id)
	if err != nil {
		return err
	}
	if err := e.st.DeletePendingSpawn(p.ID); err != nil {
		return err
	}
	e.Emit(p.ProjectID, p.ThreadID, "pending_spawn", map[string]any{"action": "dropped", "id": p.ID, "role": p.Role,
		"reason": clip(strings.TrimSpace(reason), 500), "by": "user"}, false)
	// the coordinator is told with its next turn (a note doesn't start one): its state note just
	// stops listing it, and it might otherwise ask for the same work again from memory
	why := ""
	if r := strings.TrimSpace(reason); r != "" {
		why = " (" + stateLine(r, 200) + ")"
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: p.ThreadID, FromThread: "user", Kind: store.NoteMail,
		Body: fmt.Sprintf("[Switchboard] The user dropped pending spawn %s (%s) from the app%s: %s. Don't start that work again unless they ask for it.",
			p.ID, stateLine(p.Role, 40), why, stateLine(p.Task, 160))})
	return nil
}

// followUpTodoNote: a message from an agent's coordinator or the user (not its first task,
// which has its own reminder) may add work or change its scope; so may the user's next message
// in a plain chat or a coordinator that keeps a list (a coordinator's agents' messages are
// their work, not new work: only the user's count there). The list is how the user
// follows it, and the todo watch only notices a list that stands still with something open:
// a list left all done, or with steps the message made wrong, would go unnoticed.
func (e *Engine) followUpTodoNote(t *store.Thread, mails []store.Mail) string {
	work := false
	for _, m := range mails {
		switch m.Kind {
		case "task":
			return ""
		case "user", store.OperatorMail:
			work = true
		case "agent":
			work = work || t.Kind == "sub"
		}
	}
	if !work || t.Automation != "" { // (an automation's run: nobody follows it live)
		return ""
	}
	items := e.todosOf(t)
	if len(items) == 0 && t.Kind != "sub" { // (a plain chat or coordinator keeps one only for work of several steps)
		return ""
	}
	if open, _ := openTodoLines(items, ""); open == "" {
		return "\n\n[Switchboard] Your todo list has nothing open. If this message gives you more work, put its steps on " +
			"the list with your todo tool before anything else (the one you start in_progress): the user follows your progress there."
	}
	return "\n\n[Switchboard] If this message adds work or changes your task, adjust your todo list first (add, drop or " +
		"reorder steps, the one you're on in_progress): the user follows your progress there."
}
