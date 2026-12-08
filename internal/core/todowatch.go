package core

// The todo watch, beside the loop guard (loopguard.go): the user follows an agent through
// its todo list and its words in the chat, and the prompts asking it to keep both current
// don't hold. A small model reviewing a pull request wrote six items at 0:30, made 124 tool
// calls without touching the list, ticked all six at 38:36 when the report gate made it, and
// said its first word at 40:18, though it had confirmed the bug it reported at 27:24. Small
// models' lists change two or three times in a long turn (written, ticked for the report,
// done); frontier models' four to seven, with gaps of up to 104 calls.
//
// So when a chat's list has an open item and hasn't changed for todoStaleCalls tool calls
// and todoStaleAge (both: twenty quick reads aren't a stale list, and neither is one long
// build), Switchboard hands it a note with its next tool result: bring the list up to date,
// and tell the user in a line what it has found that they should know. An agent with no list
// at all is asked to write one, and one working on past a list it finished (more work came by
// message) to put the new steps on it. Calls that wait on purpose don't count, the counts start
// afresh after each note, and a turn gets at most todoNudgesPerTurn of them.
//
// The numbers come from replaying the live server's 139 chats (627 turns): with 25 calls and
// 8 minutes, no coordinator turn is reminded (their lists follow agents, and waiting doesn't
// count); 12 small-model and 22 frontier turns would be, mostly once or twice, every one a
// long turn whose list had stood still; the PR review above at about 8 and 16 minutes.
// Voluntary updates come a median 12 calls apart (75th percentile 21-23 calls, 4-8 minutes).
// A note gets ticks, not truth: it asks the agent to set the step it's really on.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	todoStaleCalls    = 25              // tool calls since the list last changed,
	todoStaleAge      = 8 * time.Minute // ... and this long
	todoNudgesPerTurn = 4
)

// todoWatch is a turn's bookkeeping (in loopState, so a turn starts afresh).
type todoWatch struct {
	loaded    bool      // the list was read (at the turn's first call, or from an update)
	list      bool      // the chat has a todo list
	current   string    // its item in progress (else the first pending one); "" nothing open
	started   bool      // current is in progress (not only the next pending one)
	afterWait bool      // the last counted-or-not call waited: the next is the check it waited for
	calls     int       // counted calls since the list changed (or the turn started, or the last note)
	since     time.Time // when that was
	nudges    int       // notes this turn
}

// currentTodo is the item a list says the chat is on: the one in progress (started), else
// the first pending one ("" when nothing is open).
func currentTodo(items []todoItem) (item string, started bool) {
	first := ""
	for _, it := range items {
		switch it.Status {
		case "in_progress":
			return it.Content, true
		case "pending":
			if first == "" {
				first = it.Content
			}
		}
	}
	return first, false
}

// watchTodos follows a chat's tool calls and todo updates (ctl.go) and queues the note.
func (e *Engine) watchTodos(rt *threadRT, t *store.Thread, typ string, payload json.RawMessage) {
	if rt == nil || t.Kind == "orchestrator" { // (a coordinator's list follows its agents)
		return
	}
	switch typ {
	case "todo_update":
		var p struct {
			Items []todoItem `json:"items"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return
		}
		now := e.now()
		rt.mu.Lock()
		rt.loop.todo.load(p.Items, now)
		rt.mu.Unlock()
	case "tool_call":
		var p toolStep
		_ = json.Unmarshal(payload, &p)
		if p.Status != "completed" && p.Status != "failed" {
			return
		}
		if todoCall(p.Title) {
			return
		}
		waiting := waitingCall.MatchString(p.Title)
		rt.mu.Lock()
		w := &rt.loop.todo
		after := w.afterWait // (the check right after a wait doesn't count either, as for the loop guard)
		w.afterWait = waiting
		loaded, off := w.loaded, rt.loop.off
		rt.mu.Unlock()
		if off || waiting || after || e.isTidy(t) {
			return
		}
		var items []todoItem
		if !loaded {
			items = e.todosOf(t) // (the list it came into the turn with)
		}
		now := e.now()
		rt.mu.Lock()
		defer rt.mu.Unlock()
		w = &rt.loop.todo // (a new turn may have started meanwhile)
		if !w.loaded {
			w.load(items, now)
		}
		w.calls++
		if w.nudges >= todoNudgesPerTurn || w.calls < todoStaleCalls || now.Sub(w.since) < todoStaleAge {
			return
		}
		note := ""
		switch {
		case w.current != "":
			note = staleTodoNote(t, w.current, w.started, w.calls, now.Sub(w.since))
		case !w.list && t.Kind == "sub":
			note = noTodoNote(w.calls)
		case w.list: // a list all done while it works on (more work came by message)
			note = doneTodoNote(w.calls)
		default:
			return
		}
		w.nudges++
		w.calls, w.since = 0, now
		rt.loop.nudge = joinNotes(rt.loop.nudge, note)
	}
}

func (w *todoWatch) load(items []todoItem, now time.Time) {
	w.current, w.started = currentTodo(items)
	w.loaded, w.list = true, len(items) > 0
	w.calls, w.since = 0, now
}

// todoCall: the todo tool itself (OpenCode titles it "todowrite", or "6 todos" once it ran);
// its update resets the watch.
func todoCall(title string) bool {
	title = strings.ToLower(title)
	return strings.HasPrefix(title, "todo") || strings.HasSuffix(title, " todos") || strings.HasSuffix(title, " todo")
}

// staleTodoNote asks for the list to be brought up to date, and for what the user should
// know to be said in the chat.
func staleTodoNote(t *store.Thread, current string, started bool, calls int, age time.Duration) string {
	on := "In progress"
	if !started {
		on = "Nothing in progress; next"
	}
	text := fmt.Sprintf("[Switchboard] Your todo list hasn't changed in %d tool calls (%d min). %s: %q. "+
		"Bring it up to date now with your todo tool: mark what's done completed, set the step you're really on in_progress, "+
		"add steps you've found. If you really are still on that step, carry on. ", calls, int(age.Minutes()), on, clip(current, 120))
	who := "The user reads this chat while you work"
	if t.Kind == "sub" {
		who = "The user reads your chat while you work"
	}
	return text + who + ": if you've found something since your last message that they should know (a bug, a blocker, a " +
		"result that changes the picture, a decision you made), say it in a line or two of text alongside your next tool call, " +
		"and keep working: don't end your turn for it. Don't narrate routine steps."
}

// doneTodoNote: an agent working on with every item of its list done.
func doneTodoNote(calls int) string {
	return fmt.Sprintf("[Switchboard] Every item on your todo list is done, yet you've made %d tool calls since: put the "+
		"steps you're working on now on it with your todo tool (the one you're on in_progress): the user follows your progress only there.", calls)
}

// noTodoNote: an agent working without a list.
func noTodoNote(calls int) string {
	return fmt.Sprintf("[Switchboard] You have no todo list, and you've made %d tool calls. Write one now with your todo tool "+
		"(the steps left, the one you're on in_progress): the user follows your progress only there, and an agent without one looks stuck.", calls)
}
