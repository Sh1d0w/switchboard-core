package core

// A chat whose turn ends with its todo list still open. The todo watch (todowatch.go) reminds
// mid-turn, and an agent can't report with open items (reportGate), but a plain chat has no
// report: on a live check inkling-2-mini got the mid-turn note, made two more calls, answered
// "Done." and left "Write and run test scripts" in progress and "Write risk summary" pending,
// both done; the user's plan panel showed the work unfinished for good. So when a plain
// chat's turn ends normally with open items, and it isn't waiting for the user (an open
// question, or its last words end in a question mark), Switchboard sends it one note: update
// the list, nothing else. Once per message of the user's: a chat that still leaves it open
// isn't asked again until the user writes.
//
// The same note asks a chat that changed code this turn to verify it, when it didn't
// (unverifiedAtEnd): an agent's report is refused for that (verifyGate, proofGate), but a plain
// chat hands its work over by ending its turn. Once per message of the user's too, and in the
// one note with the list's, so the chat is woken once.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// todoEndSettle: how long a user message newer than the turn gets for its mail to be queued
// (SendMessage emits the event, then puts the mail).
var todoEndSettle = time.Second

// todoNote opens the note that asks for nothing but the list.
const todoNote = "[Switchboard] Your turn ended with your todo list still showing open items: "

// todoNoteTurn: only that note began this turn (its run_started): its words aren't the work's result.
func (e *Engine) todoNoteTurn(start *store.Event) bool {
	var p struct {
		MailIDs []int64 `json:"mail_ids"`
	}
	if json.Unmarshal(start.Payload, &p) != nil || len(p.MailIDs) != 1 {
		return false
	}
	m, err := e.st.MailByID(p.MailIDs[0])
	return err == nil && m.FromThread == "system" && strings.HasPrefix(m.Body, todoNote)
}

func (e *Engine) todosLeftOpen(t *store.Thread, stopReason string) {
	// (not an automation's chat: its run is over and nobody watches it; not one the user
	// stopped or archived as the turn ended)
	if t.Kind != "chat" || stopReason != "end_turn" || e.isTidy(t) || t.DoneBy != "" || t.Automation != "" ||
		t.Archived || t.Status != "idle" {
		return
	}
	// (first what holds every note back: it costs less than reading the work)
	if n, _ := e.st.PendingMail(t.ID); n > 0 { // (a new turn comes anyway)
		return
	}
	if qs, _ := e.st.OpenQuestions(t.ID); len(qs) > 0 {
		return
	}
	if e.hasTimers(t.ID) { // (it waits on its timer: the open items are what it waits for)
		return
	}
	var turn int64 // (this turn's start)
	if evs, _ := e.st.RecentEvents(t.ID, []string{"run_started"}, 1); len(evs) > 0 {
		turn = evs[len(evs)-1].ID
	}
	// Its last words this turn. A turn the note about the user's open questions alone started
	// (askclose.go) is told to say nothing: the words that count are those of the turn before
	// it, the one that answered the user.
	said, upTo, texts := turn, int64(0), 1
	if e.questionNoteTurn(t.ID) {
		if evs, _ := e.st.RecentEvents(t.ID, []string{"run_started"}, 2); len(evs) == 2 {
			said, upTo, texts = evs[0].ID, turn, 8
		}
	}
	evs, _ := e.st.RecentEvents(t.ID, []string{"assistant_text"}, texts)
	for i := len(evs) - 1; i >= 0 && evs[i].ID > said; i-- {
		if upTo > 0 && evs[i].ID > upTo {
			continue // (the note's turn's own words, if it wrote any)
		}
		var p struct{ Text string }
		if json.Unmarshal(evs[i].Payload, &p) == nil && strings.HasSuffix(strings.TrimSpace(p.Text), "?") {
			return // (it asked the user something: the open items, and its unchecked work, wait for the answer)
		}
		break
	}
	var userMsg int64 // (the user's latest message: each note goes once per message)
	if evs, _ := e.st.RecentEvents(t.ID, []string{"user_message"}, 1); len(evs) > 0 {
		userMsg = evs[len(evs)-1].ID
	}
	if userMsg > turn && turn > 0 && e.userMailComing(t.ID, turn) {
		return // (the user wrote as the turn ended: their message starts the next one)
	}
	open := e.openTodoLines(t)
	if last, ok := e.todoEndAsked.Load(t.ID); ok && last.(int64) == userMsg {
		open = nil
	}
	verify, upto := "", int64(0)
	if last, ok := e.verifyEndAsked.Load(t.ID); !ok || last.(int64) != userMsg {
		verify, upto = e.unverifiedAtEnd(t, turn)
		if verify == "" && upto > 0 {
			e.verifyChecked.Store(t.ID, upto) // (checked, and fine: the next check starts after it)
		}
	}
	if len(open) == 0 && verify == "" {
		return
	}
	var parts []string
	if verify != "" {
		parts = append(parts, verify)
	}
	if len(open) > 0 {
		todo := fmt.Sprintf("%s%s. "+
			"The user sees that list as your progress. Update it now with your todo tool: mark what you finished completed and "+
			"what you dropped cancelled, and leave open only what's really still to do.", strings.TrimPrefix(todoNote, "[Switchboard] "), strings.Join(open, "; "))
		if verify == "" {
			todo += " Don't redo any work or repeat your answer: just update the list (one short line to the user if something is really left)."
		} else {
			todo += " Update it after the checks."
		}
		parts = append(parts, todo)
	}
	body := "[Switchboard] " + strings.Join(parts, "\n\n")
	if err := e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: "system", Body: body}); err != nil { // ("system": a context clear drops it)
		return
	}
	if verify != "" {
		e.verifyEndAsked.Store(t.ID, userMsg)
		e.verifyChecked.Store(t.ID, upto)
	}
	if len(open) > 0 {
		e.todoEndAsked.Store(t.ID, userMsg)
	}
	e.wake(t.ID)
}

// userMailComing: a user message newer than this turn's start (turn) starts a turn of its
// own: its mail is waiting, or a new turn has begun. A message the agent was handed during
// the turn (/interject) leaves neither, and doesn't hold the check back. The event comes a
// moment before its mail, so this looks again after todoEndSettle.
func (e *Engine) userMailComing(threadID string, turn int64) bool {
	for i := 0; i < 2; i++ {
		if i > 0 {
			time.Sleep(todoEndSettle)
		}
		if n, _ := e.st.PendingMail(threadID); n > 0 {
			return true
		}
		if evs, _ := e.st.RecentEvents(threadID, []string{"run_started"}, 1); len(evs) > 0 && evs[len(evs)-1].ID > turn {
			return true
		}
	}
	return false
}

// openTodoLines: the open items, "«item» (in progress)", at most five.
func (e *Engine) openTodoLines(t *store.Thread) []string {
	var open []string
	for _, it := range e.todosOf(t) {
		switch it.Status {
		case "in_progress":
			open = append(open, fmt.Sprintf("%q (in progress)", clip(it.Content, 80)))
		case "pending":
			open = append(open, fmt.Sprintf("%q", clip(it.Content, 80)))
		}
	}
	if len(open) > 5 {
		open = append(open[:5], fmt.Sprintf("and %d more", len(open)-5))
	}
	return open
}

// noRunAsked: the user's words say not to run it ("don't run it", "do not actually run the
// tests", "no need to test this", "without running anything", "don't bother testing"). The
// verb needs its object or the clause's end: "don't run into this again", "no tests exist, add
// some", "don't build a new abstraction" aren't it; "don't skip running the tests" is the opposite.
var (
	noRunAsked = lazyRegexp(`(?i)(\b(do\s*n[o']?t|don[’']t|no\s+need\s+to|never)\s+((you|actually|even|bother|bothering|to|please)\s+){0,3}` +
		`|\bwithout\s+)(run(ning)?|test(ing)?|execut(e|ing)|verify(ing)?|try(ing)?)\s*(it|this|that|them|anything|the\s+(tests?|app|code|script|server))?\s*([.,;!:)]|\b(and|but|just|yet|for\s+now|i|i'll|i\s+will)\b|$)`)
	runAskedAnyway = lazyRegexp(`(?i)\b(do\s*n[o']?t|don[’']t|never)\s+(skip|forget|omit|stop)\w*`)
)

// noRunWanted: one of the user's messages says not to run the work.
func noRunWanted(texts []string) bool {
	for _, t := range texts {
		if noRunAsked.MatchString(t) && !runAskedAnyway.MatchString(t) {
			return true
		}
	}
	return false
}

// unverifiedAtEnd: what the chat's work left unverified since it was last checked (a turn's
// end: verifyChecked; at first, since the user's message that started this turn): a change to
// code with nothing run after it, a check failing last, only a build or a lint, or a change to
// the user interface not shown. "" when it's fine, no code changed, the change was git's own
// (an undo), or the user said not to run it. upto: how far it read (0: nothing).
func (e *Engine) unverifiedAtEnd(t *store.Thread, turn int64) (string, int64) {
	var since int64
	msgs, _ := e.st.RecentEvents(t.ID, []string{"user_message"}, 200)
	if v, ok := e.verifyChecked.Load(t.ID); ok {
		since = v.(int64)
	} else {
		for _, ev := range msgs { // (the message that started this turn: the latest before it)
			if turn == 0 || ev.ID < turn {
				since = ev.ID
			}
		}
		if since == 0 && len(msgs) > 0 {
			since = msgs[0].ID - 1
		}
	}
	var texts []string
	for _, ev := range msgs {
		if ev.ID >= since {
			var p struct{ Text string }
			_ = json.Unmarshal(ev.Payload, &p)
			texts = append(texts, p.Text)
		}
	}
	led := e.ledgerSince(t, since)
	upto := max(led.LastID, since)
	if led.ChangeStep == 0 || noRunWanted(texts) {
		return "", upto
	}
	var what string
	fixed := " Fix what fails."
	switch why := led.unverified(); {
	case why == "nothing" && led.ChangeByGit:
		// (git put files back or brought others in: the user's "undo that", not new code)
	case why == "nothing":
		what = "You changed code this turn and ran nothing after your last change, so nothing shows it works."
	case strings.HasSuffix(why, "(timed out)"), strings.HasSuffix(why, "(exit unknown)"), strings.HasSuffix(why, "(didn't finish)"):
		what = fmt.Sprintf("You changed code this turn, and your last run of %s after it was stopped before it finished: it shows neither a pass "+
			"nor a failure (run a narrower check, or give it a longer timeout; a server goes in the background).", why)
	case why != "":
		what = fmt.Sprintf("You changed code this turn, and your last run of %s after your last change failed and hasn't passed since.", why)
		fixed = " If that failure is expected (a test written to fail, one the user will fix), say so to the user; otherwise fix it."
	case led.builtOnly():
		what = fmt.Sprintf("You changed code this turn, and everything you ran after your last change only builds or lints it (%s): that shows it compiles, not that it works.", lastCmds(led.Runs))
	}
	ui := ""
	uiFiles, web, _ := e.showable(t, led.UIFiles) // (a chat without a browser isn't asked to show web pages)
	if len(uiFiles) > 0 && !e.shownSince(t, led.UIKnownID).any() {
		ui = fmt.Sprintf(" Your change touches the user interface (%s) and you haven't shown it as it is now. %s", fileList(uiFiles), showHow(web))
	}
	screen := "click through the screen; with no display: xvfb-run, QT_QPA_PLATFORM=offscreen, /sb/runner/browser.ts in the chat's browser"
	if !e.webProof(t) {
		screen = "click through the screen; with no display: xvfb-run, QT_QPA_PLATFORM=offscreen"
	}
	tell := " Then tell the user in a line or two what you ran and how it went (a failure named, with its error). If it really can't be run here, " +
		"tell the user exactly why instead. Don't repeat your earlier answer."
	switch {
	case what != "":
		return what + " Before the user relies on it, verify it now: run the tests that cover it, and exercise the change itself (run the app or the command, " +
			"hit the endpoint, " + screen + ") and look at the result." +
			ui + fixed + tell, upto
	case ui != "":
		return strings.TrimSpace(ui) + tell, upto
	}
	return "", upto
}
