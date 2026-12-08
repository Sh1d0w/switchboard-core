package core

// A question an agent asked with ask_user waits in the inbox until the user answers on its
// card. When the user answers in a plain message instead, the agent closes it with
// close_question (a coordinator may close its agents' questions too, once the user answered
// one in the main chat), so it stops waiting in "Needs you" and the card says so. Questions
// still open when their chat is stopped or marked done are closed by Switchboard.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

var closeQuestionTool = ToolDef{"close_question", "Close one of your open questions to the user (the ib_… id ask_user returned) without an answer: when the user answered it in a plain message, or it no longer matters. " +
	"Its card then says it's no longer waiting. A coordinator may also close a question one of its agents asked (after the user answered it in the main chat): tell that agent the answer.",
	obj(map[string]any{
		"id":     str("The question's id (ib_…)"),
		"reason": str("Optional, one line: why, e.g. 'answered in chat'"),
	}, "id")}

// maxQuestionNotes: open questions a user message's reminder names at most.
const maxQuestionNotes = 3

// closeQuestion is the close_question tool.
func (e *Engine) closeQuestion(t *store.Thread, id, reason string) (string, error) {
	it, err := e.st.InboxItem(id)
	if err != nil || it.Kind != "question" {
		return "", fmt.Errorf("%q isn't a question of yours: give the ib_… id ask_user returned", cut(id, 40))
	}
	owner := t
	if it.ThreadID != t.ID {
		o, err := e.st.Thread(it.ThreadID)
		if err != nil || !e.isDescendant(o, t.ID) {
			return "", fmt.Errorf("%s isn't your question or one of your agents' questions: you can't close it", it.ID)
		}
		owner = o
	}
	if isRuleQuestion(it) {
		return "", fmt.Errorf("%s is a question about one of the user's rules: only the user answers it", it.ID)
	}
	it, err = e.st.CloseQuestion(it.ID)
	if errors.Is(err, store.ErrConflict) {
		if it.Answer == "" {
			return "Question " + it.ID + " was already closed.", nil
		}
		return "The user already answered " + it.ID + " on its card: " + it.Answer, nil
	} else if err != nil {
		return "", err
	}
	e.Emit("", "", "inbox_resolved", map[string]string{"id": it.ID}, true)
	if owner != t { // the agent that asked is told (with its next messages; it doesn't start a turn)
		why := ""
		if r := strings.TrimSpace(reason); r != "" {
			why = " (" + cut(r, 200) + ")"
		}
		if e.st.PutMail(&store.Mail{ThreadID: owner.ID, FromThread: t.ID, Kind: store.NoteMail,
			Body: fmt.Sprintf("[Switchboard] %s closed your question %s to the user%s: don't wait for its answer on the card.", e.agentLabel(t.ID), it.ID, why)}) == nil {
			if ort := e.liveRuntime(owner.ID); ort != nil {
				ort.signal() // (ends its wait_for_messages now; a note starts no turn)
			}
		}
	}
	return "Closed question " + it.ID + "; its card now says it's no longer waiting for an answer.", nil
}

func isRuleQuestion(it *store.InboxItem) bool {
	var ask Ask
	return len(it.Ask) > 0 && json.Unmarshal(it.Ask, &ask) == nil && ask.Rule != ""
}

// closeOpenQuestions closes a chat's questions still waiting for the user (it was stopped or
// marked done: no one waits for the answer any more). A memory tidy's questions about rules
// stay: Switchboard applies their answer itself, after the tidy is done.
func (e *Engine) closeOpenQuestions(threadID string) {
	open, _ := e.st.OpenQuestions(threadID)
	for i := range open {
		if isRuleQuestion(&open[i]) {
			continue
		}
		if _, err := e.st.CloseQuestion(open[i].ID); err == nil {
			e.Emit("", "", "inbox_resolved", map[string]string{"id": open[i].ID}, true)
		}
	}
}

// openQuestionNote reminds an agent, when the user writes to it, of the questions it (or,
// for a coordinator, one of its agents) still has open: the message may answer one.
func (e *Engine) openQuestionNote(threadID string) string {
	if threadID == "" {
		return ""
	}
	ids := []string{threadID}
	for i := 0; i < len(ids) && len(ids) < 200; i++ { // its agents, and theirs
		kids, _ := e.st.Children(ids[i])
		for _, k := range kids {
			ids = append(ids, k.ID)
		}
	}
	all, _ := e.st.OpenQuestions(ids...)
	var open []store.InboxItem
	for i := range all {
		if !isRuleQuestion(&all[i]) { // (only the user answers those: nothing for the agent to close)
			open = append(open, all[i])
		}
	}
	var lines []string
	for i := range open {
		if i == maxQuestionNotes {
			lines = append(lines, fmt.Sprintf("[Switchboard] …and %d more open questions.", len(open)-i))
			break
		}
		whose := "You still have an open question to the user"
		if open[i].ThreadID != threadID {
			whose = "Your agent " + e.agentLabel(open[i].ThreadID) + " still has an open question to the user"
		}
		// the question is the agent's text: it can't close a frame or pose as Switchboard's note
		text, _, _ := strings.Cut(strings.TrimSpace(open[i].Body), "\n")
		text = strings.ReplaceAll(agentFrames.Replace(strconv.Quote(cut(text, 80))), "[Switchboard]", "[Switchboard?]")
		lines = append(lines, fmt.Sprintf("[Switchboard] %s (%s: %s). If this message answers it or makes it moot, close it with switchboard_close_question.",
			whose, open[i].ID, text))
	}
	return strings.Join(lines, "\n")
}
