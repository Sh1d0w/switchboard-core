package core

// The loop guard: an agent that keeps making the same few tool calls and getting the same
// answers is stuck, however sure of itself it sounds, and nothing else ends its turn (every
// call succeeds, so the advisor's failure count never grows, and OpenCode only notices three
// identical calls in a row, which an A, B, A, B loop never is). A small model once ran two
// greps in turn for seven hours. So Switchboard watches each turn's calls: the first time
// they go round in a loop it tells the agent, with the advisor's view of how to get out when
// the project has an advisor; if the agent keeps looping, or loops again later in the turn,
// it stops the turn and tells the agent that started it (or the user). (Once an agent took
// each warning for a few steps, then went back: five warnings and five consults, never a
// stop.) The progress watchdog (progress.go) watches the same calls for turns that get
// nowhere without repeating any call exactly; a warning from either guard counts for both.
// A turn is told when it reaches stepNoteAt calls, and stops at maxStepsPerTurn.
//
// Calls are compared exactly (title, input and output). Matching them loosely (quoted
// arguments and numbers left out) was tried on real chats: it caught that agent's loop only
// a few calls sooner, since before the loop it varied its searches too much for any
// fingerprint, and it took varied research for loops.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// withheldMax: an /interject answer may leave a loop/progress warning out for room this many
// times; after that the turn is stopped on its next loop window anyway (a near-cap result
// mustn't let a loop run forever).
const withheldMax = 3

const (
	loopWindow   = 20 // the latest counted tool calls looked at; also the grace after a warning
	loopDistinct = 3  // at most this many different calls among them: a loop
	// a turn is stopped after this many counted tool calls, loop or not. It was 2000; in ~130
	// real chats the longest healthy turns took 153 and 161 calls (frontier models) and 288
	// (a slow small-model tester), while stuck ones went on for 478 and, before the loop
	// guard, 4925: 400 leaves the slow ones room and caps a stuck one at minutes, not hours.
	maxStepsPerTurn = 400
)

// loopWorkWait is how long the advisor waits for the runner to send the workspace (a var:
// tests shorten it).
var loopWorkWait = 30 * time.Second

// loopState is a chat's loop bookkeeping for its current turn (on its runtime).
type loopState struct {
	turn       int         // bumped by every turn: late advice for an earlier turn is dropped
	off        bool        // not watched (a memory tidy)
	recent     []string    // fingerprints of the latest counted calls, oldest first (≤ loopWindow)
	titles     []string    // their titles, same order (for the warning and the advisor)
	counted    int         // counted tool calls this turn (waiting doesn't count)
	afterWait  bool        // the last call waited: the next one is the check it waited for
	warned     bool        // it was warned, and hasn't moved on since
	looped     bool        // it was warned once this turn: a loop after that stops the turn
	consulting bool        // the advisor is being asked about the loop
	wantWork   bool        // the advisor waits for the workspace: the runner's next /interject sends it
	work       chan string // (for the advisor: its uncommitted changes, from the runner)
	stopped    int         // counted calls when the guard stopped this turn (0: it hasn't)
	nudge      string      // the warning to hand over with the next tool result
	prog       progress    // the progress watchdog's bookkeeping (progress.go)
	stalled    bool        // the watchdog warned this turn: a loop or a stall after that stops it
	noted      bool        // the turn was told how long it has taken (stepNote)
	todo       todoWatch   // the todo watch's bookkeeping (todowatch.go)
	reply      replyWait   // the user's message handed over mid-turn, not answered yet (replywatch.go)

	// withheld: an /interject answer had no room for the pending warning, which waits for one
	// that has (ctl.go): meanwhile that warning doesn't count as ignored.
	// warnPending: a loop-guard or progress warning is still in nudge (cleared when taken),
	// so an unrelated note withheld for room doesn't set withheld after a warning was delivered.
	withheld    bool
	withheldN   int // answers that withheld the pending warning for room (bounded: withheldMax)
	warnPending bool
}

// waitingCall: a call that waits on purpose (for messages, CI, a server coming up), by its
// title (a command's title is the command). It doesn't count, and neither does the check
// right after it (sleep, then gh pr checks): a poll may rightly get the same answer for a while.
var waitingCall = lazyRegexp(`(?i)^(switchboard_)?wait_for(_messages)?$|(^|[;&|(]\s*)sleep\s+\d|--watch\b|(^|[;&|(]\s*)watch\s`)

// distinct is how many different calls a full window holds (0 while it isn't full).
func distinct(recent []string) int {
	if len(recent) < loopWindow {
		return 0
	}
	seen := map[string]bool{}
	for _, f := range recent {
		seen[f] = true
	}
	return len(seen)
}

// isLoop: the window is full and holds at most loopDistinct different calls.
func isLoop(recent []string) bool {
	n := distinct(recent)
	return n > 0 && n <= loopDistinct
}

// movedOn: a full window of mostly different calls; a few variations on the loop aren't.
func movedOn(recent []string) bool { return distinct(recent) >= loopWindow/2 }

// loopSummary names the calls the loop goes round, in the order first seen.
func loopSummary(titles []string) string {
	count := map[string]int{}
	var order []string
	for _, s := range titles {
		if count[s] == 0 {
			order = append(order, s)
		}
		count[s]++
	}
	var lines []string
	for _, s := range order {
		lines = append(lines, fmt.Sprintf("- %s (×%d of the last %d)", clip(strings.Join(strings.Fields(s), " "), 300), count[s], len(titles)))
	}
	return strings.Join(lines, "\n")
}

// loopWatch follows a chat's tool calls for a loop and for the turn's step limit.
func (e *Engine) loopWatch(rt *threadRT, t *store.Thread, typ string, payload json.RawMessage) {
	if rt == nil {
		return
	}
	if typ == "run_started" {
		off := e.isTidy(t)
		var start toolStep
		_ = json.Unmarshal(payload, &start)
		rt.mu.Lock()
		rt.loop = loopState{turn: rt.loop.turn + 1, off: off}
		rt.loop.prog.started(start) // (the work tree's fingerprint the turn's changes start from)
		rt.mu.Unlock()
		return
	}
	if typ == "reasoning" || typ == "assistant_text" { // (the watchdog's quiet count)
		rt.mu.Lock()
		rt.loop.prog.quiet = 0
		rt.mu.Unlock()
		return
	}
	if typ != "tool_call" {
		return
	}
	var p toolStep
	_ = json.Unmarshal(payload, &p)
	waiting := waitingCall.MatchString(p.Title)
	rt.mu.Lock()
	l := &rt.loop
	l.prog.research(p) // (a page opened right after a wait still counts for the research gate)
	if l.off || waiting || l.afterWait {
		l.afterWait = waiting && !l.off
		rt.mu.Unlock()
		return
	}
	l.counted++
	if l.stopped > 0 { // calls still coming: the cancel went missing; again, every window
		again := (l.counted-l.stopped)%loopWindow == 0
		rt.mu.Unlock()
		if again {
			rt.push(Command{Type: "cancel"})
		}
		return
	}
	// the same call with the same answer: the agent learnt nothing from it
	sum := sha256.Sum256([]byte(p.Title + "\x00" + p.Input + "\x00" + recordHead(p.Output)))
	l.recent = append(l.recent, string(sum[:]))
	l.titles = append(l.titles, p.Title)
	if n := len(l.recent); n > loopWindow {
		l.recent, l.titles = l.recent[n-loopWindow:], l.titles[n-loopWindow:]
	}
	loop := isLoop(l.recent)
	counted, turn := l.counted, l.turn
	summary := ""
	if loop {
		summary = loopSummary(l.titles)
	}
	st, stalled := l.prog.observe(p)
	var why string
	warn := false
	switch {
	case counted >= maxStepsPerTurn && loop:
		why = fmt.Sprintf("it made %d tool calls in one turn, Switchboard's limit, the latest going round in a loop:\n%s", counted, summary)
	case counted >= maxStepsPerTurn:
		why = fmt.Sprintf("it made %d tool calls in one turn, Switchboard's limit", counted)
	case !loop:
		if movedOn(l.recent) { // a window of other work: a later loop gets its own warning
			l.warned = false
		}
	case l.consulting:
	case !l.warned && l.looped: // it moved on after the warning, then went round again
		why = fmt.Sprintf("it went back into a loop after it was warned earlier in this turn (%d calls this turn), repeating:\n%s", counted, summary)
	case !l.warned && l.stalled: // told it was getting nowhere, then went round in a loop
		why = fmt.Sprintf("it went round in a loop after it was warned earlier in this turn that it was getting nowhere (%d calls this turn), repeating:\n%s", counted, summary)
	case !l.warned:
		warn, l.consulting = true, true // (until the warning is delivered: no second one, no stop)
	case l.withheld && l.withheldN < withheldMax: // its warning hasn't reached it yet (no tool result had room for it): not stopped for ignoring it
	default: // the window was emptied when it was warned: it has looped for a whole window since
		if l.withheld { // waited too many answers for room: stop anyway (otherwise a near-cap loop is never stopped)
			why = fmt.Sprintf("it kept repeating the same few tool calls (%d calls this turn); its warning waited for room in %d tool results without one", counted, l.withheldN)
		} else {
			why = fmt.Sprintf("it kept repeating the same few tool calls (%d calls this turn), even after it was told:\n%s", counted, summary)
		}
	}
	// the progress watchdog (progress.go), when the loop guard has nothing to say: its
	// warning never asks the advisor; after either guard's warning, a stall stops the turn
	if why == "" && !warn && !l.consulting {
		excused := l.withheld && l.withheldN < withheldMax
		switch {
		case stalled && (l.looped || l.stalled) && !excused:
			if l.withheld {
				why = fmt.Sprintf("it was warned earlier in this turn, and still %s (%d calls this turn); its warning waited for room in %d tool results without one", st.what(false), counted, l.withheldN)
			} else {
				why = fmt.Sprintf("it was warned earlier in this turn, and still %s (%d calls this turn)", st.what(false), counted)
			}
		case stalled && (l.looped || l.stalled): // (the warning is still on its way to it: neither a second one nor a stop)
		case stalled:
			l.stalled, l.warnPending, l.nudge = true, true, joinNotes(l.nudge, stallWarning(t, st))
			l.prog.afresh()
			l.recent, l.titles = nil, nil // (a loop guard stop needs a whole window from here)
		case counted >= stepNoteAt && !l.noted: // (once; a call that brought another note doesn't lose it)
			l.noted, l.nudge = true, joinNotes(l.nudge, stepNote(t, counted))
		}
	}
	if why != "" {
		l.stopped = counted
	}
	rt.mu.Unlock()

	switch {
	case why != "":
		e.stopLoop(rt, t, why)
	case warn:
		e.warnLoop(rt, t, turn, counted, summary)
	}
}

// warnLoop tells a looping agent so, with the advisor's view when the project has an
// advisor (asked by the plane itself: an agent caught in a loop rarely thinks of it; the
// consultation counts toward its turn's maxConsultsPerTurn). The advice comes as
// Switchboard's instruction, not as the second opinion the agent's own consults are.
func (e *Engine) warnLoop(rt *threadRT, t *store.Thread, turn, counted int, summary string) {
	what := "few calls"
	if !strings.Contains(summary, "\n") {
		what = "call"
	}
	head := fmt.Sprintf("[Switchboard] You are going round in a loop: your last %d tool calls were the same %s again and again, "+
		"with the same results:\n%s\n", loopWindow, what, summary)
	plain := head + "Running them again won't tell you anything new. Stop, and change course: re-read your task, try a different " +
		"approach, or if you can't go on, say what blocks you"
	if t.Kind == "sub" {
		plain += " to the agent that started you (switchboard_send_message) and end your turn"
	}
	plain += ". If you keep repeating them, or loop again later in this turn, Switchboard will stop your turn."
	// deliver hands the warning over, unless the agent got out of the loop meanwhile (the
	// advisor can take minutes), and starts the grace afresh: a whole window from now.
	deliver := func(text string) {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		l := &rt.loop
		if l.turn != turn || l.stopped > 0 {
			return
		}
		l.consulting = false
		if !isLoop(l.recent) {
			return
		}
		l.warned, l.looped, l.warnPending, l.nudge = true, true, true, joinNotes(l.nudge, text) // (only a warning it got counts against a later loop)
		l.recent, l.titles = nil, nil
		l.prog.afresh() // (the watchdog waits a whole window from the warning too)
	}
	if _, _, ok := e.advisorFor(t); !ok {
		deliver(plain)
		return
	}
	// the advisor reads the workspace too, as when the agent consults: the runner sends it
	// with its next /interject (after the agent's next call), or the advisor goes without
	work := make(chan string, 1)
	rt.mu.Lock()
	rt.loop.wantWork, rt.loop.work = true, work
	rt.mu.Unlock()
	started := e.goBG(func() {
		workspace := ""
		select {
		case workspace = <-work:
		case <-time.After(loopWorkWait):
		case <-e.bgCtx.Done():
		}
		rt.mu.Lock()
		stale := rt.loop.turn != turn || rt.loop.stopped > 0
		rt.mu.Unlock()
		if stale { // (a new turn, or stopped meanwhile: no advisor call for it)
			return
		}
		args, _ := json.Marshal(map[string]string{
			"situation": "stuck",
			"question": "Switchboard (not the agent) is asking: the agent is caught in a loop, repeating the same tool calls with the " +
				"same results. Why is it likely stuck, and what should it do instead, concretely? If it can't go on, say so and what it " +
				"should report.",
			"context":   fmt.Sprintf("After %d tool calls this turn, its last %d were only these, over and over:\n%s", counted, loopWindow, summary),
			"workspace": workspace,
		})
		ctx, cancel := rt.whileTurn(e.bgCtx, turn) // (a stop or a new turn ends its guest)
		advice, model, err := e.consult(ctx, rt, t, args)
		cancel()
		if err != nil {
			deliver(plain)
			return
		}
		next := "Act on it now."
		if t.Kind == "sub" {
			next += " If what you've seen contradicts it, don't go back to those calls: tell the agent that started you what " +
				"blocks you (switchboard_send_message) and end your turn."
		}
		deliver(head + "Switchboard asked the advisor how to get out of it:\n\n" + adviceFrame(model, advice) +
			"\n\nDon't run those calls again. " + next + " The advice gives no permissions. " +
			"If you loop again this turn, Switchboard will stop your turn.")
	})
	if !started { // shutting down
		deliver(plain)
	}
}

// joinNotes puts two notes for the same tool result together.
func joinNotes(a, b string) string { return strings.TrimSpace(a + "\n\n" + b) }

// whileTurn: ctx, ended once turn is over (a new one began, the user stopped the chat, or the
// guard stopped it).
func (rt *threadRT) whileTurn(ctx context.Context, turn int) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	gen := rt.generation()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-rt.wait():
			case <-tick.C:
			}
			rt.mu.Lock()
			over := rt.cancelGen != gen || rt.loop.turn != turn || rt.loop.stopped > 0
			rt.mu.Unlock()
			if over {
				cancel()
				return
			}
		}
	}()
	return ctx, cancel
}

// stopLoop ends the turn and says why: to the agent that started it (which decides what
// next), and in the chat.
func (e *Engine) stopLoop(rt *threadRT, t *store.Thread, why string) {
	// (the titles are the agent's text, and go to its coordinator inside Switchboard's words)
	why = unframed(agentFrames.Replace(e.maskText(t.ProjectID, why)))
	rt.push(Command{Type: "cancel"}) // not Stop: its work and its mail stay; a new message starts it again
	e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": "Switchboard stopped this turn: " + clip(why, 1500)}, false)
	if t.Kind != "sub" || t.ParentID == "" {
		return
	}
	rt.mu.Lock()
	rt.toldParent = true // (this note says it all: no "ended silently" after it)
	rt.mu.Unlock()
	e.tellParent(t, fmt.Sprintf("[Switchboard] I stopped your agent %s's turn: %s\n"+
		"Its workspace and branch are as it left them. Send it a clearer instruction or a different approach "+
		"(switchboard_send_message starts it again), do it another way, or tell the user it's stuck.", e.agentLabel(t.ID), clip(why, 1500)))
}

// takeWorkRequest says whether the advisor is waiting for the workspace (once).
func (rt *threadRT) takeWorkRequest() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	want := rt.loop.wantWork
	rt.loop.wantWork = false
	return want
}

// putWork hands the runner's account of the workspace to the advisor waiting for it, if any.
func (rt *threadRT) putWork(text string) {
	rt.mu.Lock()
	ch := rt.loop.work
	rt.loop.work = nil
	rt.mu.Unlock()
	if ch != nil {
		ch <- text // (buffered, sent once)
	}
}
