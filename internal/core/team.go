package core

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// finishedListed: how many older finished agents team status names (the rest are counted);
// finishedFull: how long a finished one is still shown in full (its report, its last steps).
const finishedListed = 5

var finishedFull = time.Hour

// teamStatus describes the helpers an agent started (and theirs): what each is doing right
// now, from what they report as they work (status, todo list, latest step). It answers "how
// is it going?" at once, without interrupting anyone.
func (e *Engine) teamStatus(t *store.Thread) (string, error) {
	var team []store.Thread
	queue := []string{t.ID}
	recent := time.Now().Add(-finishedFull).UnixMilli()
	shown := 0 // (only the agents shown in full count toward the 50: old finished ones are only counted)
	for len(queue) > 0 && shown < 50 {
		kids, err := e.st.Children(queue[0])
		if err != nil {
			return "", err
		}
		queue = queue[1:]
		for _, k := range kids {
			team = append(team, k)
			queue = append(queue, k.ID)
			if !k.Archived || k.Updated >= recent {
				shown++
			}
		}
	}
	if len(team) == 0 {
		return "You have no agents.", nil
	}
	// agents at work, and ones that finished in the last finishedFull, in full; older finished
	// ones only counted (a long-lived coordinator has had a hundred, and their todo lists and
	// last steps are history), the latest named
	var active, archived []store.Thread
	for _, h := range team {
		if h.Archived && h.Updated < recent {
			archived = append(archived, h)
		} else {
			active = append(active, h)
		}
	}
	var b strings.Builder
	if len(active) == 0 {
		b.WriteString("No agent is at work.\n\n")
	}
	for _, h := range active {
		status := h.Status
		if e.ModelWaitOf(h.ID) != nil {
			status = "waiting for its model (it couldn't be reached: the agent carries on by itself when it answers; don't start another for its work)"
		}
		fmt.Fprintf(&b, "## %s%s: %s, for %s", h.ID, roleTag(firstNonEmpty(h.Role, h.Kind)), status, since(h.Updated))
		if h.ParentID != t.ID {
			fmt.Fprintf(&b, " (started by %s)", h.ParentID)
		}
		b.WriteString("\n")
		if h.Title != "" {
			fmt.Fprintf(&b, "Task: %s\n", h.Title)
		}
		if items := e.todosOf(&h); len(items) > 0 {
			open, done := openTodoLines(items, "  ")
			fmt.Fprintf(&b, "Todos (%d of %d done; the open ones):\n%s", done, len(items), open)
		}
		if latest := e.latestSteps(h.ID, 3); len(latest) > 0 {
			b.WriteString("Latest:\n")
			b.WriteString(strings.Join(latest, ""))
		}
		b.WriteString("\n")
	}
	if len(archived) > 0 {
		sort.SliceStable(archived, func(i, j int) bool { return archived[i].Updated > archived[j].Updated })
		fmt.Fprintf(&b, "Finished and archived over an hour ago: %d agent(s). The latest:\n", len(archived))
		for _, h := range archived[:min(len(archived), finishedListed)] {
			fmt.Fprintf(&b, "- %s%s, %s ago: %s\n", h.ID, roleTag(firstNonEmpty(h.Role, h.Kind)), since(h.Updated), clip(firstNonEmpty(h.Title, "(untitled)"), 120))
		}
		b.WriteString("\n")
	}
	b.WriteString("To tell an agent something, or ask it, use switchboard_send_message: it reaches it after its current step, even mid-task.")
	return b.String(), nil
}

// latestSteps is a helper's last n steps, oldest first: the commands it ran, what it said,
// and its report. A report is the agent_message (kind "report") the report tool sends on the
// helper's own chat as well as its parent's; messages the helper received are left out.
func (e *Engine) latestSteps(id string, n int) []string {
	evs, err := e.st.RecentEvents(id, []string{"tool_call", "assistant_text"}, n)
	if err != nil {
		return nil
	}
	// its report: among its last few messages (most it received; a helper reports once)
	if msgs, err := e.st.RecentEvents(id, []string{"agent_message"}, 10); err == nil {
		evs = append(evs, msgs...)
		sort.Slice(evs, func(i, j int) bool { return evs[i].ID < evs[j].ID })
	}
	var out []string
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		str := func(k string) string { v, _ := p[k].(string); return v }
		what := ""
		switch ev.Type {
		case "tool_call":
			what = "ran: " + str("title")
		case "assistant_text":
			what = "said: " + str("text")
		case "agent_message":
			if str("kind") != "report" || str("from") != id {
				continue
			}
			what = "reported: " + str("text")
			if rl := str("run_line"); rl != "" { // (Switchboard's line first: the clip keeps it)
				what = "reported (" + rl + "): " + str("text")
			}
		}
		out = append(out, fmt.Sprintf("  (%s ago) %s\n", since(ev.TS), clip(strings.Join(strings.Fields(what), " "), 200)))
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

func since(ms int64) string {
	d := time.Since(time.UnixMilli(ms))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// backToArchive files a helper away again after a turn another agent woke it for: one that
// has reported is finished, and a question from its coordinator, or a stray message, would
// otherwise leave it open in the sidebar for good. A turn the user spoke in keeps it open:
// they're working with it; so does a question it has open to them. More work from its parent
// that ended with neither a new report nor a word to the parent (told) isn't finished: it
// stays, and endedSilently tells the parent.
// (A message brought it out of the archive: deliver.)
func (e *Engine) backToArchive(t *store.Thread, userTurn, told bool) {
	if t.Kind != "sub" || t.ParentID == "" || userTurn || t.Archived || e.keepRunOpen(t) || !e.reported(t) || e.hasOpenPR(t) || len(e.stoppableQuestions(t.ID)) > 0 {
		return
	}
	if !told && !e.reportedSinceTask(t) {
		return
	}
	if n, _ := e.st.PendingMail(t.ID); n > 0 {
		return // more is on its way: the next turn decides
	}
	e.setStatus(t, "done")
	_ = e.SetArchived(t.ID, true)
}

// reported: the helper delivered a report to its parent (it's finished, unless given more).
func (e *Engine) reported(t *store.Thread) bool { return e.lastReport(t) > 0 }

// reportedSinceTask: its latest report came after the latest message from its parent (its
// task, or more work on it): what it was last given is done. Event ids are one sequence.
func (e *Engine) reportedSinceTask(t *store.Thread) bool {
	last := e.lastReport(t)
	return last > 0 && last > e.lastFromParent(t)
}

// lastReport is the event id of the helper's newest report to its parent (0: none).
func (e *Engine) lastReport(t *store.Thread) int64 {
	evs, err := e.st.RecentEvents(t.ParentID, []string{"subagent_finished"}, 200)
	if err != nil {
		return 0
	}
	var last int64
	for _, ev := range evs {
		var p struct{ Child string }
		if json.Unmarshal(ev.Payload, &p) == nil && p.Child == t.ID {
			last = max(last, ev.ID)
		}
	}
	if last == 0 && len(evs) >= 200 { // (its report may be older than those: look it up)
		if ev, err := e.st.LatestEventWith(t.ParentID, "subagent_finished", map[string]string{"child": t.ID}); err == nil {
			last = ev.ID
		}
	}
	return last
}

// tellParent leaves Switchboard's note for the agent that started t, and wakes it; a
// coordinator the user stopped reads it with its next turn instead (userStopped).
func (e *Engine) tellParent(t *store.Thread, body string) {
	if t.ParentID == "" {
		return
	}
	if p, err := e.st.Thread(t.ParentID); err == nil && e.userStopped(p) {
		_ = e.st.PutMail(&store.Mail{ThreadID: p.ID, Kind: store.NoteMail, Body: body})
		return
	}
	if err := e.st.PutMail(&store.Mail{ThreadID: t.ParentID, Kind: "system", Body: body}); err == nil {
		e.wake(t.ParentID)
	}
}

// endedSilently: an agent's turn ended without a word to the agent that started it and
// before it reported on what it was last given (its model stopped, or it forgot). The
// coordinator doesn't wait in a loop any more, so without this it would never hear of it and
// the user would be left waiting. (A report, a word to it, more mail on the way, a turn the
// user spoke in, a question or approval waiting for the user, or a timer of its own says the
// agent isn't stuck.) failure: the turn failed, with this error: the coordinator hears it, even
// after a turn the user spoke in (a failed turn answered nobody: on 2026-12-10 an agent the user
// had nudged failed on its model, and its coordinator never heard of it).
func (e *Engine) endedSilently(rt *threadRT, t *store.Thread, userTurn bool, failure string) {
	if t.Kind != "sub" || t.ParentID == "" || t.DoneBy != "" || userTurn && failure == "" || e.isTidy(t) || e.reportedSinceTask(t) {
		return
	}
	if waiting, _ := e.st.WaitingForUser(t.ID); waiting {
		return
	}
	if e.hasTimers(t.ID) { // it waits on purpose: its timer wakes it (timers.go)
		return
	}
	rt.mu.Lock()
	told := rt.toldParent
	rt.mu.Unlock()
	if told {
		return
	}
	if n, _ := e.st.PendingMail(t.ID); n > 0 {
		return
	}
	last := "(nothing)"
	if evs, err := e.st.RecentEvents(t.ID, []string{"assistant_text"}, 1); err == nil && len(evs) > 0 {
		var p struct{ Text string }
		if json.Unmarshal(evs[len(evs)-1].Payload, &p) == nil && strings.TrimSpace(p.Text) != "" {
			last = "«" + stateLine(p.Text, 400) + "»" // (its words, never Switchboard's)
		}
	}
	rt.mu.Lock()
	why := rt.reportRefused
	rt.reportRefused = ""
	rt.mu.Unlock()
	if why != "" {
		why = " It tried to report, and Switchboard refused it: «" + stateLine(why, 400) + "»."
	}
	if isConsult(t) { // (it works until it reports or is ended: consult.go)
		e.tellParent(t, fmt.Sprintf("[Switchboard] Your consult agent %s ended its turn without reporting to you or writing to you.%s Its last words: %s. "+
			"Ask it what's left or to report (switchboard_send_message); if it's stuck, tell the user, who can end it. Left idle for %d minutes without reporting, it ends by itself.",
			e.agentLabel(t.ID), why, last, int(consultIdleEnd.get().Minutes())))
		return
	}
	if failure != "" {
		e.tellParent(t, fmt.Sprintf("[Switchboard] Your agent %s's turn failed before it reported to you: «%s».%s Its last words: %s. "+
			"Send it a message to start it again and carry on (switchboard_send_message), or tell the user if it keeps failing.",
			e.agentLabel(t.ID), stateLine(failure, 300), why, last))
		return
	}
	e.tellParent(t, fmt.Sprintf("[Switchboard] Your agent %s ended its turn without reporting to you or writing to you.%s Its last words: %s. "+
		"Ask it what's left (switchboard_send_message), or check on it (switchboard_team_status), and tell the user if it's stuck.", e.agentLabel(t.ID), why, last))
}

// openTodoLines lists a chat's open todos, one per line ("[>]" in progress), and counts the done
// ones: finished ones are only counted, what's left is the news (and the tokens worth paying).
func openTodoLines(items []todoItem, indent string) (open string, done int) {
	var b strings.Builder
	for _, it := range items {
		switch it.Status {
		case "completed":
			done++
		case "cancelled":
		default:
			mark := "[ ]"
			if it.Status == "in_progress" {
				mark = "[>]"
			}
			fmt.Fprintf(&b, "%s%s %s\n", indent, mark, clip(it.Content, 160)+it.note)
		}
	}
	return b.String(), done
}
