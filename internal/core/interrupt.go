package core

import (
	"encoding/json"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Queued messages and Send now (CHAT-014).
//
// A message the user sends while the agent works waits until the agent's current step ends:
// the plugin hands it over with the next tool result (/interject), or wait_for_messages
// returns with it, or it starts the next turn. Until then the apps show its bubble "Queued":
// the user_message event carries `queued` when the chat was busy, the chat record lists the
// events still waiting (Thread.Queued) and `interjected` names the ones the agent took.
//
// Send now (Interrupt) doesn't wait for the step: the turn is cancelled (as Stop's cancel, so
// the running command is ended and the work so far stays), nothing more is handed over in
// it, and the waiting messages start the next turn at once. The interrupted turn's end says
// nothing to the coordinator (it didn't end silently: the user redirected it).

// userEvents: the user_message events of the user's own messages, and Operator's, among mails.
func userEvents(mails []store.Mail) []int64 {
	var out []int64
	for _, m := range mails {
		if (m.Kind == "user" && m.FromThread == "user" || m.Kind == store.OperatorMail) && m.EventID > 0 {
			out = append(out, m.EventID)
		}
	}
	return out
}

func (rt *threadRT) isInterrupting() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.interrupting
}

// endInterrupt is the interrupted turn's end: whether the user's Send now ended it. A cancel
// the runner never took (the turn ended first) goes, so it can't end the turn the messages start.
func (rt *threadRT) endInterrupt() bool {
	rt.mu.Lock()
	was := rt.interrupting
	rt.interrupting = false
	rt.mu.Unlock()
	if was {
		rt.dropControl("cancel")
	}
	return was
}

// putUserMail shows the user's words in the chat (payload, a user_message event) and queues
// them for its agent as mail (m) that names that event. Sent while the agent is in a turn
// (or one is being handed out), the event says queued: the apps show it "Queued".
func (e *Engine) putUserMail(t *store.Thread, payload map[string]any, m *store.Mail) error {
	if rt := e.liveRuntime(t.ID); rt != nil {
		rt.mu.Lock()
		busy := (rt.busy || rt.handed) && !rt.compacting
		rt.mu.Unlock()
		if busy {
			payload["queued"] = true
		}
	}
	if ev := e.Emit(t.ProjectID, t.ID, "user_message", payload, false); ev != nil {
		m.EventID = ev.ID
	}
	return e.st.PutMail(m)
}

func nonNilEvents(evs []int64) []int64 {
	if evs == nil {
		return []int64{}
	}
	return evs
}

// handOver is what a busy agent may take of its mail now: short mail delivered with a tool
// result (InterjectMailInline), and long mail left pending as deferred, for a notice only —
// its full text comes as a prompt on the next turn. Nothing after a Send now, whose messages
// start the next turn. Under handMu, so a Send now can't cancel a turn for a message that is
// being handed to it.
func (e *Engine) handOver(rt *threadRT, threadID string) (delivered, deferred []store.Mail, err error) {
	return e.handOverBudget(rt, threadID, inlineMailTotal, inlineMailLines)
}

func (e *Engine) handOverBudget(rt *threadRT, threadID string, maxTotal, maxLines int) (delivered, deferred []store.Mail, err error) {
	rt.handMu.Lock()
	defer rt.handMu.Unlock()
	if rt.isInterrupting() {
		return nil, nil, nil
	}
	return e.st.InterjectMailInline(threadID, 20, inlineMailMax, maxTotal, maxLines)
}

// Interrupt is Send now: the chat's turn is cancelled so the user's queued messages start the
// next one at once. It does nothing (false) when the chat isn't in a turn or has none of the
// user's messages waiting (they were taken meanwhile: the agent has them already).
func (e *Engine) Interrupt(threadID string) (bool, error) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return false, err
	}
	rt := e.liveRuntime(t.ID)
	if rt == nil {
		return false, nil
	}
	rt.handMu.Lock()
	queued, err := e.st.QueuedEvents(t.ID)
	if err != nil {
		rt.handMu.Unlock()
		return false, err
	}
	rt.mu.Lock()
	ok := rt.busy && !rt.compacting && !rt.interrupting && len(queued[t.ID]) > 0
	turn := rt.turn
	if ok {
		rt.interrupting = true // nothing more is handed over in this turn (handOver)
	}
	rt.mu.Unlock()
	rt.handMu.Unlock()
	if !ok {
		return false, nil
	}
	// as Stop does for the turn (not for the messages, which stay): what the turn waits on
	// from the user ends with it. Its open questions stay: no turn waits on those, and the
	// message starting the next one reminds of them (openQuestionNote)
	e.denyPermissions(t.ID)
	e.declineMcpApprovals(t.ID)
	rt.push(Command{Type: "cancel", Turn: turn})
	e.Emit(t.ProjectID, t.ID, "interrupted", map[string]any{"by": "user", "events": queued[t.ID]}, false)
	return true, nil
}

// withQueued adds the chat's still-queued user_message events to a stored event's payload
// (run_started: the apps set their "Queued" bubbles from it).
func withQueued(payload json.RawMessage, st *store.Store, threadID string) json.RawMessage {
	q, err := st.QueuedEvents(threadID)
	if err != nil {
		return payload
	}
	var m map[string]any
	if json.Unmarshal(payload, &m) != nil || m == nil {
		m = map[string]any{}
	}
	m["queued"] = nonNilEvents(q[threadID])
	b, err := json.Marshal(m)
	if err != nil {
		return payload
	}
	return b
}
