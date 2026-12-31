package core

import (
	"encoding/json"
	"log"
	"slices"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The composer's actions on a chat's context (the apps' /compact and /clear):
//
//   - Compact summarises the conversation now, the same compaction OpenCode does on its own
//     as the context fills: the runner sends the agent a prompt that is only "/compact",
//     which OpenCode's ACP agent takes for its built-in command (session.summarize). It runs
//     as a turn of its own (run_started/run_finished with compact: true), so the apps show
//     the chat working; it runs to its end (Stop marks the chat stopped: runner/main.ts
//     watchControl), within compactDeadline. The gateway reports it as context_compacted.
//   - Clear starts the agent's next turn from a fresh session: the system prompt (project
//     memory, skills, role) and nothing of the conversation. The transcript stays on the server
//     (it is the record) with a context_cleared line where the agent's context begins again;
//     the apps show the chat from that line on, and the handoff brief (a model switch, a
//     session that can't be restored) starts there too. The todo list goes with the context
//     (clearTodos): it was the cleared conversation's plan, the new session's own list starts
//     empty in OpenCode, and a list left showing is one nobody can tick any more. The branch,
//     workspace, artifacts and memory are untouched. Until the line is written, the clear is
//     pending, durably (clearingKey): no handoff brief carries the old conversation
//     meanwhile, a compaction is refused, and a server restart doesn't lose it.
//
// A chat at work does either when its turn ends (the runner holds the command until then):
// cutting the turn short would lose its work, and messages sent meanwhile come after it.

const (
	contextCleared = "context_cleared"
	handoffLead    = "[Switchboard handoff]"
)

// compactDeadline is how long a compaction may take: past it the runner gives it up and
// the agent continues from a summary of the chat in a fresh session (runner/main.ts).
var compactDeadline = 10 * time.Minute

// composerActions are the apps' built-in /commands: a skill can't take their names (the
// composer runs the action for them).
var composerActions = []string{"compact", "clear"}

// ContextAction is what the apps hear back: whether it waits for the turn to end.
type ContextAction struct {
	AfterTurn bool `json:"after_turn"`
}

// CompactContext asks the chat's agent to compact its context now (after its turn, if it
// is at work). A chat whose agent isn't running is started for it.
func (e *Engine) CompactContext(threadID string) (ContextAction, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return ContextAction{}, err
	}
	if t.SessionID == "" && e.liveRuntime(t.ID) == nil {
		return ContextAction{}, conflict("Nothing to compact yet: the agent has no conversation.")
	}
	// (OpenCode would summarise an empty conversation, or one about to be thrown away)
	if s, ok := e.Stats(t.ID); ok && s.cleared {
		return ContextAction{}, conflict("Nothing to compact: the context was just cleared.")
	}
	if e.clearing(t.ID) {
		return ContextAction{}, conflict("Nothing to compact: the context is being cleared.")
	}
	if t.DoneBy != "" || t.Archived { // (its container and workspace may be freed: not brought back for this)
		return ContextAction{}, conflict("Nothing to compact: the chat is done or archived.")
	}
	rt := e.queueControl(t.ID, Command{Type: "compact", Seconds: int(compactDeadline / time.Second)}, true)
	// started when it isn't running (a runtime can outlive its container until the next sweep)
	e.wake(t.ID)
	if rt == nil {
		return ContextAction{}, nil
	}
	if rt.isOld() { // (an older runner doesn't know the command: renewed first, runnerrenew.go)
		e.renewForControl(rt)
	}
	return ContextAction{AfterTurn: rt.isBusy()}, nil
}

// ClearContext frees the chat's context: its agent's next turn starts a fresh session.
func (e *Engine) ClearContext(threadID string) (ContextAction, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return ContextAction{}, err
	}
	// pending first (handoff briefs stop carrying the conversation), then what would carry it
	// on: the session to resume, and a handoff brief still waiting to be read
	if err := e.st.SetSetting(clearingKey(t.ID), "1"); err != nil {
		return ContextAction{}, err
	}
	_ = e.st.SetSetting(refreshKey(t.ID), "") // (cleared means nothing before it: no refresh brief either)
	if err := e.st.SetThreadField(t.ID, "session_id", ""); err != nil {
		return ContextAction{}, err
	}
	_ = e.st.DropSystemMail(t.ID, handoffLead)
	// A runtime: its runner says when the session was started afresh (finishClearing), even
	// when its container seems down (a machine briefly offline still runs the old session).
	// None: the next start is a fresh session already. Either way a compaction not taken
	// yet would summarise what is being thrown away: it goes.
	e.mu.Lock()
	rt := e.rts[t.ID]
	if rt != nil {
		rt.dropControl("compact")
		rt.pushOnce(Command{Type: "clear"})
	}
	if q := e.queued[t.ID]; len(q) > 0 {
		e.queued[t.ID] = slices.DeleteFunc(q, func(c Command) bool { return c.Type == "compact" })
	}
	e.mu.Unlock()
	if rt == nil {
		e.finishClearing(t.ID)
		return ContextAction{}, nil
	}
	if rt.isOld() {
		e.renewForControl(rt)
	}
	return ContextAction{AfterTurn: rt.isBusy()}, nil
}

// clearingKey is the setting that holds a pending clear ("1") until its line is written.
func clearingKey(threadID string) string { return "clearing:" + threadID }

// clearing: the chat's context is being cleared (the agent may still have the old session).
func (e *Engine) clearing(threadID string) bool { return e.st.Setting(clearingKey(threadID)) == "1" }

// finishClearing: the agent's session was started afresh (the runner's ack, or a runner that
// started with no session to resume). A pending clear is marked in the transcript, once:
// a second ack (two clears the runner had already merged, a start and the queued command)
// writes nothing.
func (e *Engine) finishClearing(threadID string) bool {
	l := e.lock(clearingKey(threadID))
	l.Lock()
	defer l.Unlock()
	if !e.clearing(threadID) {
		return false
	}
	_ = e.st.SetSetting(clearingKey(threadID), "")
	if t, err := e.st.Thread(threadID); err == nil {
		e.contextWasCleared(t)
	}
	return true
}

// contextWasCleared marks the transcript where the agent's context begins again, and empties
// the context gauge.
func (e *Engine) contextWasCleared(t *store.Thread) {
	e.statsMu.Lock()
	s, had := e.stats[t.ID]
	s.Context, s.Output, s.cleared = 0, 0, true // (until the agent's next step: modelStats)
	s.Breakdown = nil                           // (the old context's split goes with it)
	e.stats[t.ID] = s
	e.statsMu.Unlock()
	e.clearTodos(t)
	e.forgetSkillTools(t) // (the skills it had loaded went with the context: skilltools.go)
	e.Emit(t.ProjectID, t.ID, contextCleared, map[string]any{}, false)
	e.recallForgetChat(t.ID) // (what it was given is gone with its context)
	if had {
		e.Emit(t.ProjectID, t.ID, "chat_stats", s, true)
	}
}

// clearTodos empties a chat's todo list as its context is cleared, for every app (a
// todo_update with no items) and for the agent: the state note and its instructions ("Your
// open todos", read again with every request) stop listing the items. It runs as the runner
// acks the fresh session (or at once when no agent runs), after the turn a busy chat finished:
// a list that turn wrote goes too. The instructions are rewritten before the runner asks for
// its next prompt (the ack is handled before the events call returns), so the new session's
// first request doesn't carry the old items.
func (e *Engine) clearTodos(t *store.Thread) {
	l := e.lock("todos:" + t.ID)
	l.Lock()
	defer l.Unlock()
	if prev, _ := e.st.Todos(t.ID); len(prev) <= 2 { // (none: "[]" or nothing)
		return
	}
	e.keepTicks(t, nil) // (its items' links go)
	if err := e.st.SetTodos(t.ID, []byte("[]")); err != nil {
		log.Printf("clear %s: todos: %v", t.ID, err)
		return
	}
	payload, _ := json.Marshal(map[string]any{"items": []todoItem{}})
	e.Emit(t.ProjectID, t.ID, "todo_update", json.RawMessage(payload), false)
	rt := e.liveRuntime(t.ID)
	if rt == nil { // (the next start writes the instructions afresh)
		return
	}
	e.watchTodos(rt, t, "todo_update", payload) // (the stale-list watch follows the empty list)
	if p, err := e.st.Project(t.ProjectID); err == nil {
		if err := e.writeChatConfig(rt, p, t); err != nil {
			log.Printf("clear %s: instructions: %v", t.ID, err)
		}
	}
}

// dropControl removes the commands of a kind still waiting for the runner.
func (rt *threadRT) dropControl(typ string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.control = slices.DeleteFunc(slices.Clone(rt.control), func(c Command) bool { return c.Type == typ })
}

// queueControl gives a command to the chat's runtime, or (keep) keeps it for the runtime its
// next start makes (nil: there is none). Under e.mu, so a runtime dropped meanwhile hands it
// on (dropRuntime). One of a kind waits at a time.
func (e *Engine) queueControl(threadID string, c Command, keep bool) *threadRT {
	e.mu.Lock()
	defer e.mu.Unlock()
	rt := e.rts[threadID]
	if rt != nil {
		rt.pushOnce(c)
	} else if keep {
		e.keepQueued(threadID, c)
	}
	return rt
}

// keepQueued keeps a command for the chat's next runtime (under e.mu).
func (e *Engine) keepQueued(threadID string, c Command) {
	if e.queued == nil {
		e.queued = map[string][]Command{}
	}
	if !slices.ContainsFunc(e.queued[threadID], func(q Command) bool { return q.Type == c.Type }) {
		e.queued[threadID] = append(e.queued[threadID], c)
	}
}

// conflictError is a 409 that says only why (store.ErrConflict's own words are a storage
// matter's).
type conflictError string

func (c conflictError) Error() string { return string(c) }
func (c conflictError) Unwrap() error { return store.ErrConflict }

func conflict(msg string) error { return conflictError(msg) }

// runnerState is a runner event's state.
func runnerState(payload []byte) string {
	var p struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(payload, &p)
	return p.State
}

// newControl: commands an older runner ignores (it would take them from the queue and do
// nothing). They wait for the runner that knows them.
func newControl(c Command) bool { return c.Type == "compact" || c.Type == "clear" }

// compacting: the chat's runner is on its compaction turn (/compact).
func (e *Engine) compacting(id string) bool {
	rt := e.liveRuntime(id)
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.compacting
}

func (rt *threadRT) isOld() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.oldRunner
}

func (rt *threadRT) isBusy() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.busy || rt.compacting
}

// hasNewControl: a command waits that an older runner doesn't know.
func (rt *threadRT) hasNewControl() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return slices.ContainsFunc(rt.control, newControl)
}
