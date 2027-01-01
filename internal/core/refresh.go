package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Context refresh: a project's coordinator lives for days, and its agents' reports, status
// checks and relayed notes pile up in its context long after the work they're about is done
// (a summary carries the last summary's finished work forward too). When its context passes
// refreshThreshold, its next turn starts a fresh session instead, and that turn's prompt
// begins with a brief made from the project's state right then: the state note every
// coordinator turn opens with (state.go: agents at work, pull requests, questions waiting for
// the user, pending spawns), then its open todos and the recent conversation with the user,
// word for word, so it still reads as one chat. Finished work drops out on its own. It's done at the start of a turn (never in the middle of one, never while a clear,
// compaction or restart is under way), before any mail is taken, so a failure strands
// nothing; the refresh stays pending (refreshKey) until a turn has started with the brief,
// through a runner, container or server restart.

const contextRefreshed = "context_refreshed"

// refreshCeiling: past it (or refreshShare of a smaller window) the coordinator's next turn
// starts afresh. A fresh coordinator session measures about 31k tokens (its prompt, tools and
// memory) plus a brief of a few thousand; refreshFloor keeps the trigger well above that, so
// a small window is left to the agent's own compaction instead of refreshing every turn.
const (
	refreshCeiling = 150_000
	refreshShare   = 0.6
	refreshFloor   = 75_000
)

// refreshThreshold is where a chat with this context size refreshes, or 0 for never.
func refreshThreshold(limit int) int64 {
	if limit <= 0 {
		return 0
	}
	at := min(int64(refreshCeiling), int64(float64(limit)*refreshShare))
	if at < refreshFloor {
		return 0
	}
	return at
}

func refreshKey(threadID string) string { return "refreshing:" + threadID }

// refreshing: the chat's next turn starts with a state brief (its session was started afresh).
func (e *Engine) refreshing(threadID string) bool { return e.st.Setting(refreshKey(threadID)) == "1" }

// maybeRefresh starts a coordinator's session afresh before its next turn when its context
// has grown past the threshold. It's called with mail waiting to start that turn and none
// taken yet; true when it queued the restart (the runner takes it before the mail).
func (e *Engine) maybeRefresh(rt *threadRT, t *store.Thread) bool {
	if !leanChat(t) || e.clearing(t.ID) || e.refreshing(t.ID) {
		return false
	}
	s, ok := e.Stats(t.ID)
	at := refreshThreshold(s.Limit)
	if !ok || at == 0 || s.Context < at || s.cleared {
		return false
	}
	rt.mu.Lock()
	busy := rt.compacting || slices.ContainsFunc(rt.control, func(c Command) bool {
		return c.Type == "restart" || c.Type == "clear" || c.Type == "compact" || c.Type == "reload"
	})
	rt.mu.Unlock()
	if busy {
		return false
	}
	// pending first (a crash from here on still starts afresh, with the brief), then what
	// would carry the old conversation on: the session to resume, a handoff brief waiting
	if err := e.st.SetSetting(refreshKey(t.ID), "1"); err != nil {
		return false
	}
	_ = e.st.SetThreadField(t.ID, "session_id", "")
	_ = e.st.DropSystemMail(t.ID, handoffLead)
	e.statsMu.Lock()
	st := e.stats[t.ID]
	st.Context, st.Output, st.cleared = 0, 0, true // (until the agent's next step: no second refresh meanwhile)
	st.Breakdown = nil
	e.stats[t.ID] = st
	e.statsMu.Unlock()
	e.Emit(t.ProjectID, t.ID, contextRefreshed, map[string]any{"from": s.Context, "limit": s.Limit}, false)
	e.Emit(t.ProjectID, t.ID, "chat_stats", st, true)
	rt.push(Command{Type: "restart"}) // (a fresh session; the brief comes with the turn's prompt)
	return true
}

// refreshRestarted: the restart a pending refresh asked for has happened (the runner told the
// new session: the old one's id was blanked). If not (lost on the way), it's asked again,
// a few times at most, so the brief never goes into the old session.
func (e *Engine) refreshRestarted(rt *threadRT, t *store.Thread) bool {
	if !e.refreshing(t.ID) || t.SessionID != "" {
		return true
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.refreshRestarts >= 3 { // (a runner that can't start an agent: the brief goes as it is)
		return true
	}
	if !slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == "restart" }) {
		rt.refreshRestarts++
		rt.control = append(rt.control, Command{Type: "restart"})
	}
	return false
}

// refreshDone: a turn started with the brief (run_started confirmed its mail).
func (e *Engine) refreshDone(threadID string) {
	if e.refreshing(threadID) {
		_ = e.st.SetSetting(refreshKey(threadID), "")
	}
}

// refreshPrompt puts the state brief in front of a turn's messages while a refresh is pending.
func (e *Engine) refreshPrompt(t *store.Thread, mails []store.Mail, text string) string {
	if !e.refreshing(t.ID) {
		return text
	}
	return e.stateBrief(t, mails) + "\n\n" + text
}

// Bounds of the brief: the recent conversation is the newest refreshTurns messages (the
// user's and the coordinator's replies), each cut to refreshMsg bytes, refreshHistory in all.
const (
	refreshTurns   = 24
	refreshMsg     = 2000
	refreshHistory = 16000
)

// stateBrief is what a refreshed coordinator starts from besides the state note every turn
// opens with (state.go: its agents, pull requests, questions waiting for the user, pending
// spawns): its open todos and the recent conversation. mails are the messages the turn is
// for: they follow the brief, so the history leaves them out (the request isn't read twice).
func (e *Engine) stateBrief(t *store.Thread, mails []store.Mail) string {
	var b strings.Builder
	b.WriteString("[Switchboard context refresh] Your earlier conversation was set aside to keep your context small. " +
		"Switchboard's state note above has the project's state now; this brief adds your open todos and your recent conversation with the user. " +
		"The history is for reference: it was handled already. The messages after the end of this brief are what this turn is for. " +
		"For anything not here, search memory or use switchboard_team_status.\n")

	// its open todos (the list itself stays: the todo tool still has it)
	if raw, err := e.st.Todos(t.ID); err == nil && len(raw) > 2 {
		var items []todoItem
		if json.Unmarshal(raw, &items) == nil {
			var open []string
			checks := e.todoChecks(t, items)
			for i, it := range items {
				if it.Status == "pending" || it.Status == "in_progress" {
					line := fmt.Sprintf("- [%s] %s", it.Status, clip(it.Content, 200))
					if c := checks[i]; c != nil && c.rec != "" {
						line += " (records: " + c.rec + ")"
					}
					open = append(open, line)
				}
			}
			if len(open) > 0 {
				b.WriteString("\n## Your open todos\n" + strings.Join(open, "\n") + "\n")
			}
		}
	}

	if h := e.recentHistory(t, mails); h != "" {
		b.WriteString("\n## Recent conversation (history, already handled)\n" + h + "\n")
	}
	b.WriteString("\n[End of the refresh brief.]")
	return b.String()
}

// recentHistory is the newest messages between the user and the chat, oldest first: what
// the user wrote and the chat's reply to it (the last of its messages before the user wrote
// again), since its context was last cleared, before the messages still waiting for it.
func (e *Engine) recentHistory(t *store.Thread, mails []store.Mail) string {
	// the user's messages not yet handled (this turn's and any still waiting) are the newest
	// user_message events: each mail of the user's own makes one (PostUserMessage, deliverUser)
	waiting := 0
	for _, m := range mails {
		if m.FromThread == "user" && m.Kind == "user" || m.Kind == store.OperatorMail && m.EventID > 0 { // (an answer is no user_message)
			waiting++
		}
	}
	more, _ := e.st.QueuedEvents(t.ID)
	waiting += len(more[t.ID])
	evs, err := e.st.RecentEvents(t.ID, []string{"user_message", "assistant_text", contextCleared}, 4*refreshTurns+waiting)
	if err != nil {
		return ""
	}
	for i := len(evs) - 1; i >= 0; i-- { // nothing from before a /clear
		if evs[i].Type == contextCleared {
			evs = evs[i+1:]
			break
		}
	}
	for i := len(evs) - 1; waiting > 0 && i >= 0; i-- { // (only those: a reply written meanwhile stays)
		if evs[i].Type == "user_message" {
			evs = slices.Delete(evs, i, i+1)
			waiting--
		}
	}
	var lines []string
	lastWasReply := false
	for _, ev := range evs {
		var p struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if ev.Type == "user_message" {
			if text := strings.TrimSpace(mentionedText(ev.Payload, true)); text != "" {
				lines = append(lines, "USER: "+clip(text, refreshMsg))
				lastWasReply = false
			}
			continue
		}
		text := strings.TrimSpace(p.Text)
		if text == "" {
			continue
		}
		line := "YOU: " + clip(text, refreshMsg)
		if lastWasReply { // (its narration between steps gives way to its last word)
			lines[len(lines)-1] = line
		} else {
			lines = append(lines, line)
		}
		lastWasReply = true
	}
	if len(lines) > refreshTurns {
		lines = lines[len(lines)-refreshTurns:]
	}
	out := strings.Join(lines, "\n\n")
	for len(out) > refreshHistory && len(lines) > 1 { // the newest stay
		lines = lines[1:]
		out = strings.Join(lines, "\n\n")
	}
	return out
}
