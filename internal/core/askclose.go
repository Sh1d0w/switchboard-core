package core

// A question an agent asked with ask_user waits in the inbox until the user answers on its
// card. When the user answers in a plain message instead, the agent closes it with
// close_question (a coordinator may close its agents' questions too, once the user answered
// one in the main chat), so it stops waiting in "Needs you" and the card says so. An open
// question keeps its chat: Switchboard doesn't mark it done or file it away by itself, and
// agents can't mark it done, until it's answered or closed. The user's own Stop and Done (and
// a coordinator's stop) close what's still open. The card says who closed it (question_closed).

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

var closeQuestionTool = ToolDef{"close_question", "Close one of your open questions to the user (the ib_… id ask_user returned) without an answer: when the user answered it in a plain message, or it no longer matters (even if the user hasn't reacted to it yet). " +
	"If you still need the answer, leave it open: a closed card never reopens, so don't close a question just to ask it again. " +
	"Its card then says it's no longer waiting. A question asking the user's Yes for a pull request action (pull_request) is different: a plain message never gives that permission, so ask the user to answer on its card, and close it only when it no longer matters. A coordinator may also close a question one of its agents asked (after the user answered it in the main chat): tell that agent the answer.",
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
	by := closedByAgent
	if owner != t {
		by = closedByCoordinator
	}
	e.emitQuestionClosed(it, by, reason)
	e.questionClosed.Store(t.ID, it.Answered) // (it read the reminder: questionsLeftOpen)
	if owner != t {                           // the agent that asked is told (with its next messages; it doesn't start a turn)
		why := ""
		if r := e.closeReason(it.ProjectID, reason); r != "" {
			why = " (" + r + ")"
		}
		if e.st.PutMail(&store.Mail{ThreadID: owner.ID, FromThread: t.ID, Kind: store.NoteMail,
			Body: fmt.Sprintf("[Switchboard] %s closed your question %s to the user%s: don't wait for its answer on the card.", e.agentLabel(t.ID), it.ID, why)}) == nil {
			if ort := e.liveRuntime(owner.ID); ort != nil {
				ort.signal() // (ends its wait_for_messages now; a note starts no turn)
			}
		}
		e.nothingAskedNow(owner.ID)
	}
	return "Closed question " + it.ID + "; its card now says it's no longer waiting for an answer.", nil
}

func isRuleQuestion(it *store.InboxItem) bool {
	var ask Ask
	return len(it.Ask) > 0 && json.Unmarshal(it.Ask, &ask) == nil && ask.Rule != ""
}

// Who closed a question (question_closed's by).
const (
	closedByAgent       = "agent"       // the agent that asked withdrew it
	closedByCoordinator = "coordinator" // an agent above it did
	closedByStop        = "stopped"     // its chat was stopped
	closedByDone        = "done"        // its chat was marked done
	closedByEnd         = "ended"       // its consult agent ended
)

// closeReason: an agent's reason as one short line that can't pass for Switchboard's own, the
// project's secrets masked.
func (e *Engine) closeReason(projectID, reason string) string {
	return unframed(agentFrames.Replace(cut(e.maskText(projectID, strings.Join(strings.Fields(reason), " ")), 200)))
}

// emitQuestionClosed tells the apps a question was closed without an answer: stored in its
// chat, so its card says who closed it and why, and as the inbox item that's gone.
func (e *Engine) emitQuestionClosed(it *store.InboxItem, by, reason string) {
	p := map[string]string{"id": it.ID, "by": by}
	if r := e.closeReason(it.ProjectID, reason); r != "" {
		p["reason"] = r
	}
	e.Emit(it.ProjectID, it.ThreadID, "question_closed", p, false)
	e.Emit("", "", "inbox_resolved", map[string]string{"id": it.ID}, true)
}

// closeOpenQuestions closes a chat's questions still waiting for the user (no one waits for
// the answer any more; by: why). A memory tidy's questions about rules stay: Switchboard
// applies their answer itself, after the tidy is done.
func (e *Engine) closeOpenQuestions(threadID, by string) {
	for _, it := range e.stoppableQuestions(threadID) {
		if _, err := e.st.CloseQuestion(it.ID); err == nil {
			e.emitQuestionClosed(&it, by, "")
		}
	}
}

// questionsHoldDone refuses to mark chats done while one of them has a question open to the
// user: they'd find a dead card. Only their own Done closes it.
func (e *Engine) questionsHoldDone(chats []*store.Thread) error {
	for _, c := range chats {
		if open := e.stoppableQuestions(c.ID); len(open) > 0 {
			return &DoneRefusal{Reason: fmt.Sprintf("%s still has a question open to the user (%s): wait for the answer, or, if it no longer matters, close it first with switchboard_close_question.",
				e.agentLabel(c.ID), questionLabel(&open[0]))}
		}
	}
	return nil
}

// lockAsks keeps the chats from asking the user anything until the returned func is called.
func (e *Engine) lockAsks(chats []*store.Thread) (unlock func()) { return e.lockChats("ask:", chats) }

// askingAgain: a chat that asks the user something isn't finished: a Done waiting for its turn
// to end, unless it's the user's, is taken back. The caller holds its ask lock.
func (e *Engine) askingAgain(threadID string) {
	if t, err := e.st.Thread(threadID); err == nil {
		if r := doneRequestOf(t); r != nil && !r.closesQuestions() {
			e.takeBackDone(t, r)
		}
	}
}

// takeBackDone drops a done request because its chat asks the user something, and says so to
// the agent that made it (with its next messages).
func (e *Engine) takeBackDone(t *store.Thread, r *doneRequest) {
	if e.SetArchived(t.ID, false) != nil || r.By == "merged" { // (Switchboard's own: it comes back to it)
		return
	}
	body := "You aren't marked done after all: you have a question open to the user. Mark yourself done again once that's answered or closed."
	if r.By != t.ID {
		body = e.agentLabel(t.ID) + " isn't marked done after all: it has a question open to the user. Mark it done again once that's answered or closed."
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: r.By, FromThread: "", Kind: store.NoteMail, Body: "[Switchboard] " + body})
}

// nothingAskedNow: a waiting agent's question was closed for it, so no turn follows whose end
// would file it away or mark it done, if that question was all that kept it.
func (e *Engine) nothingAskedNow(threadID string) {
	t, err := e.st.Thread(threadID)
	if err != nil || working(t) || e.busy(t.ID) || len(e.stoppableQuestions(t.ID)) > 0 {
		return
	}
	if n, _ := e.st.PendingMail(t.ID); n > 0 {
		return
	}
	e.backToArchive(t, false, false)
	e.finishHeld(t)
}

// finishHeld: t's question was closed, so it and the agents above it that only that question
// kept after their merge are marked done now: no turn follows whose end would do it.
func (e *Engine) finishHeld(t *store.Thread) {
	var ids []string
	for c, d := t, 0; d < 20; d++ { // (an agent above that was stopped stays stopped)
		n, err := e.st.PendingMail(c.ID)
		if err == nil && n == 0 && (c == t || !working(c) && c.Status != "stopped") && !e.busy(c.ID) && e.workMerged(c) {
			ids = append(ids, c.ID)
		}
		p, err := e.st.Thread(c.ParentID)
		if err != nil {
			break
		}
		c = p
	}
	if len(ids) == 0 {
		return
	}
	e.goBG(func() {
		for _, id := range ids {
			e.markMerged(id)
		}
	})
}

// stoppableQuestions: a chat's open questions that end with it (not those about rules).
func (e *Engine) stoppableQuestions(threadID string) []store.InboxItem {
	open, _ := e.st.OpenQuestions(threadID)
	return slices.DeleteFunc(open, func(it store.InboxItem) bool { return isRuleQuestion(&it) })
}

// openQuestionsFor: the questions still waiting for the user that a chat may close: its own
// and, for a coordinator, its agents' (and theirs). Not a memory tidy's questions about rules:
// only the user answers those.
func (e *Engine) openQuestionsFor(threadID string) []store.InboxItem {
	if threadID == "" {
		return nil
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
		if !isRuleQuestion(&all[i]) {
			open = append(open, all[i])
		}
	}
	return open
}

// askedPR: the pull request action a question asks the user's Yes for (askgrant.go), or nil.
// Only a Yes on its card permits that action: a plain message never does, so a message
// saying yes doesn't settle the question, and closing it would leave the agent without it.
func askedPR(it *store.InboxItem) *store.AskedPR {
	var ask Ask
	if len(it.Ask) == 0 || json.Unmarshal(it.Ask, &ask) != nil {
		return nil
	}
	return ask.PR
}

// questionLabel: how a note names an open question: its id and its first line, quoted (the
// question is the agent's text: it can't close a frame or pose as Switchboard's note).
func questionLabel(it *store.InboxItem) string {
	text, _, _ := strings.Cut(strings.TrimSpace(it.Body), "\n")
	text = strings.ReplaceAll(agentFrames.Replace(strconv.Quote(cut(text, 80))), "[Switchboard]", "[Switchboard?]")
	return it.ID + ": " + text
}

// openQuestionNote reminds an agent, when the user writes to it, of the questions it (or,
// for a coordinator, one of its agents) still has open: the message may answer one. It goes
// last, after everything else the message carries, where a small model reads it before it
// replies; the turn's end checks again (questionsLeftOpen).
func (e *Engine) openQuestionNote(threadID string) string {
	open := e.openQuestionsFor(threadID)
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
		do := fmt.Sprintf("Its card still waits for an answer. If this message answers it or makes it moot, call switchboard_close_question with id %q before you reply; if it doesn't, leave it open.", open[i].ID)
		if pr := askedPR(&open[i]); pr != nil {
			act := "merge"
			if pr.Action != "merge" {
				act = "mark ready for review"
			}
			// (the repository is the project's own name for it: ask_user resolved it, tools.go)
			do = fmt.Sprintf("It asks the user's permission to %s pull request #%d in %s, which only a Yes on its card gives: if this message agrees, ask the user to answer Yes on the card; close it with switchboard_close_question only if the message makes it moot.",
				act, pr.Number, pr.Repo)
		}
		lines = append(lines, fmt.Sprintf("[Switchboard] %s (%s). %s", whose, questionLabel(&open[i]), do))
	}
	return strings.Join(lines, "\n")
}

// pendingApprovalNote reminds a chat, when the user writes to it, of its approvals still
// waiting for the user's click (a push, a pull request, a tool call…): a message in the chat
// never approves one. A small model took the user's "yes" in the chat for the approval, asked
// again (a second card) and went on as if it had been given.
func (e *Engine) pendingApprovalNote(threadID string) string {
	if threadID == "" {
		return ""
	}
	all, _ := e.st.Inbox(true) // (newest first)
	var lines []string
	n := 0
	for i := len(all) - 1; i >= 0; i-- {
		it := &all[i]
		if it.Kind != "approval" || it.ThreadID != threadID {
			continue
		}
		if n++; n > maxQuestionNotes {
			continue
		}
		var a struct{ Action, Repo, Branch, Commit string }
		_ = json.Unmarshal([]byte(it.Body), &a) // (other approvals' bodies have other fields: the action is enough)
		what := "an approval you asked for"
		switch a.Action {
		case "push_branch":
			what = "your push"
		case "open_pull_request":
			what = "your pull request"
		}
		if (a.Action == "push_branch" || a.Action == "open_pull_request") && a.Repo != "" {
			what += " in " + a.Repo
			if len(a.Commit) >= 12 {
				what += ", commit " + a.Commit[:12]
			}
		}
		lines = append(lines, fmt.Sprintf("[Switchboard] %s still waits for the user's click on its card (%s): nothing went out. A message in the chat never approves it, whatever it says: "+
			"don't ask for it again (no second card) and don't act as if it were approved. If this message reads like an approval, tell the user in one line to answer on the card.",
			strings.ToUpper(what[:1])+what[1:], it.ID))
	}
	if n > maxQuestionNotes {
		lines = append(lines, fmt.Sprintf("[Switchboard] …and %d more approvals waiting.", n-maxQuestionNotes))
	}
	return strings.Join(lines, "\n")
}

// questionsLeftOpen: the turn that read the user's message ends with questions still open
// that were asked before that message, and the message may have answered them. The note
// under the message says to close such a question, but a model can answer the user and
// forget it (the card then waits in Needs you for an answer already given). So Switchboard
// asks once more, now, in a note of its own: close what the message settled, leave the rest,
// say nothing else. Once per message of the user's, for every kind of chat (a coordinator for
// its agents' questions too); a question asking the Yes that permits a pull request action
// isn't named (only its card gives that Yes). When another turn comes first (an agent's
// report already waits, or a turn is under way), the check waits for that turn's end: the
// mail that starts it isn't the user's, so it carries no reminder. True when it sent the note.
func (e *Engine) questionsLeftOpen(t *store.Thread, stopReason string) bool {
	if stopReason != "end_turn" || e.isTidy(t) || t.DoneBy != "" || t.Automation != "" || t.Archived ||
		t.Status == "stopped" || t.Status == "error" {
		return false
	}
	starts, _ := e.st.RecentEvents(t.ID, []string{"run_started"}, 2)
	if len(starts) == 0 {
		return false
	}
	turn, prev := starts[len(starts)-1].ID, int64(0)
	if len(starts) == 2 {
		prev = starts[0].ID
	}
	msgs, _ := e.st.RecentEvents(t.ID, []string{"user_message"}, 1)
	if len(msgs) == 0 {
		return false
	}
	msg := msgs[0]
	var asked questionAsk
	if v, ok := e.questionEndAsked.Load(t.ID); ok {
		asked = v.(questionAsk)
	}
	waits := asked.msg == msg.ID && asked.waits // (an earlier turn's end left this message's check to this one)
	if asked.msg == msg.ID && !waits {          // (asked, or checked with nothing to ask)
		return false
	}
	if msg.ID < prev && !waits { // (an earlier turn read it, and its end checked)
		return false
	}
	if msg.ID > turn {
		if e.userMailComing(t.ID, turn) {
			return false // (the user wrote as the turn ended: their message starts the next one, with the reminder)
		}
		// (that took a moment: the user may have stopped it, archived it or marked it done meanwhile)
		cur, err := e.st.Thread(t.ID)
		if err != nil || cur.DoneBy != "" || cur.Archived || cur.Status == "stopped" || cur.Status == "error" {
			return false
		}
		t = cur
	}
	if v, ok := e.questionClosed.Load(t.ID); ok && v.(int64) >= max(msg.TS, starts[len(starts)-1].TS) {
		// It closed a question in this turn, after the user's message: it read the reminder,
		// and what it left open it left on purpose.
		e.questionEndAsked.Store(t.ID, questionAsk{msg: msg.ID})
		return false
	}
	if n, _ := e.st.PendingMail(t.ID); n > 0 || working(t) || e.busy(t.ID) {
		// Another turn comes first, or is under way. Its mail isn't the user's (userMailComing
		// above), so nothing in it reminds of the questions: its end checks for this message.
		e.questionEndAsked.Store(t.ID, questionAsk{msg: msg.ID, waits: true})
		return false
	}
	var lines []string
	for _, q := range e.openQuestionsFor(t.ID) {
		if q.Created > msg.TS || askedPR(&q) != nil { // (asked after the message, maybe about it; or only its card answers it)
			continue
		}
		whose := "yours"
		if q.ThreadID != t.ID {
			whose = "your agent " + e.agentLabel(q.ThreadID) + "'s"
		}
		lines = append(lines, fmt.Sprintf("%s (%s)", questionLabel(&q), whose))
	}
	if len(lines) == 0 {
		if waits { // (checked now: nothing to ask about this message)
			e.questionEndAsked.Store(t.ID, questionAsk{msg: msg.ID})
		}
		return false
	}
	if len(lines) > maxQuestionNotes {
		lines = append(lines[:maxQuestionNotes], fmt.Sprintf("and %d more", len(lines)-maxQuestionNotes))
	}
	body := "[Switchboard] The user wrote to you while these questions to them were open, and they're still open: their cards wait in the user's Needs you: " +
		strings.Join(lines, "; ") + ". If the user's message answered one or made it moot, close it now: switchboard_close_question with its id, one call each " +
		"(a question of one of your agents: then tell that agent the answer with switchboard_send_message). If it didn't, leave it open. " +
		"Either way, that's all: don't repeat or add to your answer, and write nothing more to the user (nothing you write in this turn is shown to them)."
	m := &store.Mail{ThreadID: t.ID, FromThread: "system", Kind: "system", Body: body} // ("system": a context clear drops it)
	if err := e.st.PutMail(m); err != nil {
		return false
	}
	e.questionEndAsked.Store(t.ID, questionAsk{msg: msg.ID, mail: m.ID})
	e.wake(t.ID)
	return true
}

// questionAsk: the user's message a chat was asked about at a turn's end, and the note's mail
// (0: nothing was asked); waits: not asked yet, the end of the turn that came first checks.
type questionAsk struct {
	msg, mail int64
	waits     bool
}

// questionNoteMail: these mails, a turn's own, are the turn-end note alone.
func (e *Engine) questionNoteMail(threadID string, mailIDs []int64) bool {
	v, ok := e.questionEndAsked.Load(threadID)
	if !ok {
		return false
	}
	mail := v.(questionAsk).mail
	return mail != 0 && len(mailIDs) == 1 && mailIDs[0] == mail
}

// inNoteTurn: the turn under way is the one the turn-end note about the user's open questions
// alone started. Its words aren't for the user (ctl.go drops them): a small model told to
// write nothing more still said again that the question was open, under the answer it had
// just given.
func (rt *threadRT) inNoteTurn() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.noteTurn
}

// questionNoteTurn: the turn that just ended was the one the turn-end note alone started. It
// belongs with the user's turn before it: an agent the user is talking to isn't filed back
// into the archive after it (backToArchive), nor reported to its coordinator as having ended
// without a word (endedSilently), any more than after the user's own turn.
func (e *Engine) questionNoteTurn(threadID string) bool {
	evs, _ := e.st.RecentEvents(threadID, []string{"run_started"}, 1)
	if len(evs) == 0 {
		return false
	}
	var p struct {
		MailIDs []int64 `json:"mail_ids"`
	}
	_ = json.Unmarshal(evs[0].Payload, &p)
	return e.questionNoteMail(threadID, p.MailIDs)
}
