package core

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Timers: an agent waiting on something Switchboard can't see (an external deploy, a job on
// another system, a page that should change) asks to be woken later instead of staying in its
// turn or being forgotten. When a timer is due, a message with the agent's note starts the
// chat's next turn; a repeating one does so again until it's cancelled, reaches its fire cap or
// its lifetime. What Switchboard knows of itself wakes the agent without one (tellOutcome,
// pulls.go, an agent's report), and a wait of minutes on something in its own container is
// wait_for's. No heartbeat: nothing wakes a chat that didn't ask, but for the one deliberate
// exception: a coordinator whose todo list a new fact contradicts (sweepTodos).
//
// A chat's timers go with it: when it's deleted (store.DeleteThreads), stopped by the user
// (Stop), or finished or archived (dropped at the next look, never fired: a timer doesn't
// bring a chat back). The limits keep a forgotten one cheap: at most timerMaxLive per chat,
// a repeat at least every timerMinRepeat, timerMaxFires fires, timerLifetime.

const (
	timerMaxLive   = 3
	timerMinDelay  = time.Minute
	timerMaxDelay  = 24 * time.Hour
	timerMinRepeat = 5 * time.Minute
	timerMaxFires  = 12
	timerLifetime  = 24 * time.Hour
	timerNoteMax   = 300 // characters
)

var timerTools = []ToolDef{
	{"set_timer", "Have Switchboard wake you later to check on something it can't tell you about: an external deploy, a job on another system, a page that should change. " +
		"At the time, a message with your note starts your next turn, so end your turn after setting it if nothing else is left. " +
		"Don't set one for what wakes you anyway: the outcome of your approval cards (an image build too), your pull request's checks, conflicts, reviews and merge, and your agents' reports and messages. " +
		"For a wait of a few minutes on something in your own container, use wait_for. " +
		"Once (in_minutes), or again every repeat_every_minutes (at least 5) after that: at most 12 fires, and for 24 hours at most. At most 3 per chat. " +
		"Cancel it with cancel_timer as soon as you no longer need it.",
		obj(map[string]any{
			"note":                 str("What to check when it fires, for your future self: the thing, where to look, and what to do with the result (at most 300 characters)"),
			"in_minutes":           map[string]any{"type": "integer", "description": "Minutes until it fires, 1 to 1440"},
			"repeat_every_minutes": map[string]any{"type": "integer", "description": "To check again after that: minutes between fires, 5 to 1440. Leave out for once"},
		}, "note", "in_minutes")},
	{"cancel_timer", "Cancel one of your timers (its id is in the message it sent, and in the list at the start of your turn) once you no longer need it.",
		obj(map[string]any{"id": str("The timer's id (tm_…)")}, "id")},
}

func init() { allTools = append(allTools, timerTools...) }

// timersFor: who may set timers. Not a memory tidy (it has tools of its own: tidyTools) nor an
// automation's run or one of its agents, whose end its automation decides (runOver): a timer
// would outlive the run and bring a finished one back.
func (e *Engine) timersFor(t *store.Thread) bool {
	return t.Automation == "" && !e.isTidy(t) && e.runOver(t.ID) == ""
}

func (e *Engine) timerTool(t *store.Thread, name string, a map[string]any) (string, error) {
	num := func(k string) (int, bool) {
		v, ok := a[k].(float64)
		return int(v), ok && v == float64(int(v))
	}
	switch name {
	case "set_timer":
		note, _ := a["note"].(string)
		note = strings.Join(strings.Fields(note), " ")
		if note == "" {
			return "", fmt.Errorf("note is required: what to check when it fires")
		}
		if n := utf8.RuneCountInString(note); n > timerNoteMax {
			return "", fmt.Errorf("the note has %d characters; at most %d", n, timerNoteMax)
		}
		in, ok := num("in_minutes")
		if !ok || in < int(timerMinDelay/time.Minute) || in > int(timerMaxDelay/time.Minute) {
			return "", fmt.Errorf("in_minutes must be a whole number from %d to %d (shorter, for something in your container: wait_for; longer or every day: ask the user for an automation)",
				int(timerMinDelay/time.Minute), int(timerMaxDelay/time.Minute))
		}
		every := 0
		if v, given := a["repeat_every_minutes"]; given && v != nil && v != float64(0) { // (models send null or 0 for "once")
			if every, ok = num("repeat_every_minutes"); !ok || every < int(timerMinRepeat/time.Minute) || every > int(timerMaxDelay/time.Minute) {
				return "", fmt.Errorf("repeat_every_minutes must be a whole number from %d to %d, or left out for once",
					int(timerMinRepeat/time.Minute), int(timerMaxDelay/time.Minute))
			}
		}
		now := time.Now()
		tm := &store.Timer{ProjectID: t.ProjectID, ThreadID: t.ID, Note: note, Due: now.Add(time.Duration(in) * time.Minute).UnixMilli(),
			EverySec: every * 60, MaxFires: 1, Expires: now.Add(timerLifetime).UnixMilli()}
		if every > 0 {
			tm.MaxFires = timerMaxFires
		}
		if err := e.st.AddTimer(tm, timerMaxLive); errors.Is(err, store.ErrConflict) {
			return "", fmt.Errorf("you have %d timers already (the most a chat may have): cancel one you no longer need first (cancel_timer)", timerMaxLive)
		} else if errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("no timer set: this chat was stopped or finished")
		} else if err != nil {
			return "", err
		}
		e.emitTimer(tm, "set", "")
		how := "once"
		if every > 0 {
			how = fmt.Sprintf("then every %d minutes, at most %d times in all and for 24 hours at most", every, timerMaxFires)
		}
		return fmt.Sprintf("Timer %s set: it wakes you in %d minutes, %s, with your note. End your turn if nothing else is left; cancel it (cancel_timer) once you no longer need it.", tm.ID, in, how), nil

	case "cancel_timer":
		id, _ := a["id"].(string)
		tm, err := e.st.Timer(strings.TrimSpace(id))
		if err != nil || tm.ThreadID != t.ID {
			return "", fmt.Errorf("you have no timer %q (your timers are listed at the start of your turn)", id)
		}
		if err := e.st.DeleteTimer(tm.ID); err != nil {
			return "", fmt.Errorf("timer %s was already gone", tm.ID)
		}
		e.emitTimer(tm, "cancelled", "agent")
		return "Cancelled timer " + tm.ID + ".", nil
	}
	return "", fmt.Errorf("unknown timer tool %q", name)
}

// emitTimer tells the apps (and the chat's transcript) what became of a timer: set, fired,
// cancelled (by: agent, user or stop), moved (due while its last fire still waited: its next
// time moved on), or ended (fired its last, expired, or its chat finished).
func (e *Engine) emitTimer(tm *store.Timer, action, by string) {
	p := map[string]any{"action": action, "timer": tm}
	if by != "" {
		p["by"] = by
	}
	e.Emit(tm.ProjectID, tm.ThreadID, "timer", p, false)
}

// fireTimers fires the timers that are due and drops those whose chat is gone, finished or
// archived (the automations loop, every 20 seconds: there are a few per chat at most).
func (e *Engine) fireTimers(now time.Time) {
	tms, err := e.st.AllTimers()
	if err != nil {
		return
	}
	for i := range tms {
		e.fireTimer(&tms[i], now)
	}
}

func (e *Engine) fireTimer(tm *store.Timer, now time.Time) {
	t, err := e.st.Thread(tm.ThreadID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		_ = e.st.DeleteTimer(tm.ID) // (DeleteThreads takes them along: one left by a race)
		return
	case err != nil:
		return
	case t.Archived || t.DoneBy != "" || t.Status == "done": // never fired: a timer doesn't bring a finished chat back
		if e.st.DeleteTimer(tm.ID) == nil {
			e.emitTimer(tm, "ended", "")
		}
		return
	case tm.Due > now.UnixMilli():
		return
	}
	from := "timer:" + tm.ID
	// a fire the chat hasn't taken yet (busy, or not started): this one is the same news
	waiting, err := e.st.WaitingMailFrom(t.ID, from, "system")
	if err != nil {
		return // (the next look tries again)
	}
	fire := waiting == 0
	if fire {
		tm.Fires++
	}
	last := tm.EverySec == 0 || tm.Fires >= tm.MaxFires || now.Add(time.Duration(tm.EverySec)*time.Second).UnixMilli() > tm.Expires
	// claim the fire before telling the chat: a cancel, a stop or a delete since the list was
	// read wins, and its timer doesn't fire
	if last {
		if e.st.DeleteTimer(tm.ID) != nil {
			return
		}
	} else {
		tm.Due = now.Add(time.Duration(tm.EverySec) * time.Second).UnixMilli() // (from now: no burst after a restart)
		if e.st.RescheduleTimer(tm.ID, tm.Due, tm.Fires) != nil {
			return
		}
	}
	if fire {
		what := "once"
		if tm.EverySec > 0 {
			what = fmt.Sprintf("fire %d of at most %d, every %d minutes", tm.Fires, tm.MaxFires, tm.EverySec/60)
		}
		then := "It's done: it won't fire again."
		if !last {
			then = "It fires again in " + fmtMinutes(tm.EverySec) + ": cancel it (cancel_timer) as soon as you no longer need it."
		}
		body := fmt.Sprintf("[Switchboard] Your timer %s (%s) is due. Your note: «%s»\n%s", tm.ID, what, stateLine(tm.Note, timerNoteMax), then)
		if err := e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: from, Kind: "system", Body: body}); err == nil {
			if t.Status == "stopped" || t.Status == "error" { // an idle-paused container (a stop by the user took its timers); error: the wake tries its start again
				e.setStatus(t, "idle")
			}
			e.wake(t.ID)
			e.emitTimer(tm, "fired", "")
		}
	}
	switch {
	case last:
		e.emitTimer(tm, "ended", "")
	case !fire: // (the same news still waits: its next time moved on all the same, for the apps' chip)
		e.emitTimer(tm, "moved", "")
	}
}

func fmtMinutes(sec int) string {
	switch m := sec / 60; {
	case m >= 60 && m%60 == 0:
		return fmt.Sprintf("%dh", m/60)
	case m > 60:
		return fmt.Sprintf("%dh%dm", m/60, m%60)
	default:
		return fmt.Sprintf("%dm", m)
	}
}

// dropTimers removes a chat's timers (it was stopped by the user), each told to the apps.
func (e *Engine) dropTimers(threadID string) {
	tms, _ := e.st.Timers(threadID)
	for i := range tms {
		if e.st.DeleteTimer(tms[i].ID) == nil {
			e.emitTimer(&tms[i], "cancelled", "stop")
		}
	}
}

// CancelTimer is the user's cancel (the chat's timer chip). The agent hears of it with its
// next turn; when that was the last timer it waited on, the news starts that turn: it decides
// what's next (report, or wait another way) instead of sitting idle with nothing to wake it.
func (e *Engine) CancelTimer(threadID, id string) error {
	tm, err := e.st.Timer(id)
	if err != nil || tm.ThreadID != threadID {
		return store.ErrNotFound
	}
	if err := e.st.DeleteTimer(tm.ID); err != nil {
		return err
	}
	e.emitTimer(tm, "cancelled", "user")
	kind := store.NoteMail
	if !e.hasTimers(threadID) {
		kind = "system"
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: threadID, FromThread: "user", Kind: kind,
		Body: fmt.Sprintf("[Switchboard] The user cancelled your timer %s («%s»).", tm.ID, stateLine(tm.Note, timerNoteMax))})
	if kind == "system" {
		e.wake(threadID)
	}
	return nil
}

// Timers lists a chat's timers, the next due first.
func (e *Engine) Timers(threadID string) ([]store.Timer, error) { return e.st.Timers(threadID) }

// hasTimers: the chat waits on a timer of its own (a deliberate wait, not a stall).
func (e *Engine) hasTimers(threadID string) bool {
	tms, err := e.st.Timers(threadID)
	return err == nil && len(tms) > 0
}

// timerLine is one timer as the agent and its coordinator see it: id, when next, how often.
func timerLine(tm store.Timer) string {
	s := fmt.Sprintf("%s in %s", tm.ID, until(tm.Due))
	if tm.EverySec > 0 {
		s += fmt.Sprintf(" (then every %s; fired %d of %d)", fmtMinutes(tm.EverySec), tm.Fires, tm.MaxFires)
	}
	return s + ": «" + stateLine(tm.Note, 120) + "»"
}

func until(ms int64) string {
	d := time.Until(time.UnixMilli(ms))
	if d < time.Minute {
		return "under a minute"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}

// timersNote is the chat's live timers, for the start of its turn ("" with none): it knows
// what it's waiting on and what to cancel.
func (e *Engine) timersNote(t *store.Thread) string {
	tms, err := e.st.Timers(t.ID)
	if err != nil || len(tms) == 0 {
		return ""
	}
	lines := make([]string, len(tms))
	for i, tm := range tms {
		lines[i] = "- " + timerLine(tm)
	}
	return "\n\n[Switchboard] Your timers (cancel_timer the ones you no longer need):\n" + strings.Join(lines, "\n")
}
