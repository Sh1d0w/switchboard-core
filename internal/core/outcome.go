package core

import (
	"fmt"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// tellOutcome tells an agent the outcome of something it asked for and was told to expect
// (the user's answer to its approval card, and what came of it: a build, a saved skill, a
// connected tool's call). The agent may have ended its turn waiting for exactly this, with
// work still open, so it always starts a turn: the outcome is "system" mail and the chat is
// woken, a success too (a note starts no turn: on 2026-12-06 a build's success went as one,
// and the agent and its coordinator sat idle until the user asked).
//
// A lean coordinator above the agent told the user to answer the card, so it hears a one-line
// summary (leadSummary, "" for none): one that starts a turn when there's something to act on
// (actionable: a decline, a failure), otherwise a note, which the agent's own report brings.
// It's signalled either way: a note ends a wait_for_messages it may be in.
func (e *Engine) tellOutcome(threadID, body, leadSummary string, actionable bool) {
	_ = e.st.PutMail(&store.Mail{ThreadID: threadID, FromThread: "user", Kind: "system", Body: body})
	e.wake(threadID)
	if leadSummary == "" {
		return
	}
	t, err := e.st.Thread(threadID)
	if err != nil || t.ParentID == "" {
		return
	}
	lead, err := e.st.Thread(t.ParentID)
	if err != nil || !leanChat(lead) {
		return
	}
	kind := store.NoteMail
	if actionable {
		kind = "system"
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: "user", Kind: kind, Body: fmt.Sprintf("[Agent %s: %s]", t.ID, leadSummary)})
	e.wake(lead.ID)
}
