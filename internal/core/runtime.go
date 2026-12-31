package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/claudecode"
	"github.com/Sh1d0w/switchboard-core/internal/hostlimit"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Command is something the runner should do (delivered by long-poll on ctl.sock).
type Command struct {
	Type    string       `json:"type"`               // prompt | cancel | restart | reload (new config, same session) | compact | clear | consult_start | consult_end
	Text    string       `json:"text,omitempty"`     // prompt text
	Preface string       `json:"preface,omitempty"`  // restart: handoff brief prepended to the next prompt
	Seconds int          `json:"seconds,omitempty"`  // compact: how long the summary may take (compactDeadline)
	MailIDs []int64      `json:"mail_ids,omitempty"` // prompt: mailbox ids to confirm in run_started
	Files   []PromptFile `json:"files,omitempty"`    // prompt: files to write into /work first
	// Turn: a Send now's cancel names the turn it stops (threadRT.turn); given out in a later
	// turn it is dropped (popControl). 0: any turn (Stop's). The runner ignores it.
	Turn int `json:"turn,omitempty"`
	// Consult: consult_start / consult_end: the consult agent whose runner the host's runner
	// starts in its container, or ends (consult.go)
	Consult string `json:"consult,omitempty"`
}

// threadRT is the live side of a chat: its three unix sockets and wake-up signal.
type threadRT struct {
	id            string
	mu            sync.Mutex
	ch            chan struct{} // closed and replaced on every signal (broadcast)
	control       []Command
	cancelGen     int // bumped by Stop; blocking tools return when it changes
	servers       []*http.Server
	busy          bool
	afterTurn     string      // the status a report set during the turn: taken when the turn ends (reportStatus)
	reportRefused string      // why its last report was refused ("" once one went): endedSilently tells its coordinator
	reportedAt    time.Time   // when it set it
	lastWork      time.Time   // last prompt start/finish
	working       time.Time   // a job the runner works on past its turn runs until then, as far as it said (POST /working)
	lastLimit     time.Time   // last rate-limit notice shown
	limits        []time.Time // recent rate-limited responses (usage.go, rateLimited)
	startMu       sync.Mutex
	prepared      atomic.Bool // its workspace is ready: a setup-failed comes too late (setupfailed.go)

	machine string       // where the container runs: store.LocalMachine or a machine id
	started time.Time    // when its runtime was made (a machine may take a while to report it)
	ctl, gw http.Handler // the chat's control and model APIs (served on local sockets, or for a machine)
	egress  http.Handler // its egress proxy here (local chats: its container's and its Docker VM's)

	oldRunner, renewing bool   // its container runs an older runner; a restart for that is due (runnerrenew.go)
	image               string // its container's image (its switchboard.image label: staleImage)
	imageKnown          bool   // image was read from its container (or set by its start)
	compacting          bool   // the runner is compacting the context on its own turn (contextactions.go)
	refreshRestarts     int    // restarts asked again for a pending refresh (refresh.go)
	compactFrom         string // the status the chat had before it (given back after)

	toldIdle time.Time    // wait_for_messages last said at once that no helper is at work (tools.go)
	advisor  advisorState // this turn's consultations and reminders (advisor.go)
	// agentConsults: consult agents this chat asked itself this turn (consult.go's
	// request_consult, its per-turn cap; reset at run_started)
	agentConsults int
	stage         stageNudges // the planner's reminder (stages.go)
	loop          loopState   // this turn's tool calls, watched for a loop (loopguard.go)
	calls         *seenCalls  // the tool calls it has had (replayed.go)
	spoke         bool        // the agent wrote to the user in this turn (spawn_agent reminds a coordinator that hasn't)
	// toldParent: in this turn the agent wrote to the agent that started it (endedSilently)
	toldParent bool
	turnReply  string // the user's message that starts the turn being handed out (replywatch.go: armed at run_started)
	// noteTurn: this turn was started by the turn-end note about the user's open questions
	// alone (askclose.go): what it writes isn't shown to the user
	noteTurn bool
	// interrupting: the user's Send now cancelled this turn for their queued messages, which
	// wait for the next one (interrupt.go)
	interrupting bool
	// cmds: the shell commands its agent runs now, by call (runcmd.go); turnError: the runner's
	// first error in this turn (a failed turn's, told to its coordinator: endedSilently);
	// heldError: the runner's error event held back while its model couldn't be reached (the
	// wait says it, modelwait.go; emitted after all when the turn doesn't wait: ctl.go)
	cmds      map[string]*RunningCommand
	turnError string
	heldError json.RawMessage
	// longNotified: long mail already pointed at in this turn (it stays pending for the next
	// turn's prompt, so the notice isn't repeated after every tool call); reset at run_started
	longNotified map[int64]bool
	// promptNoticed: the mail a turn's prompt listed as waiting (TakeMailBudget's left over):
	// pointed at already when its turn starts (run_started makes it longNotified)
	promptNoticed map[int64]bool
	// readOf: how far read_mail has read a message waiting for this chat, from its start
	// (bytes; -1: whole), so the prompt that delivers it says it was read (readWholeNote)
	readOf map[int64]int
	// handMu: handing the user's mail over mid-turn (/interject, wait_for_messages) and Send
	// now's check that some waits, one at a time: a message taken meanwhile isn't left behind
	// by a turn cancelled for it
	handMu sync.Mutex
	turn   int  // turns started (run_started): a Send now's cancel names its turn (Command.Turn)
	handed bool // a prompt was handed out and its turn hasn't started: a message now waits too

	// host: a consult agent's (consult.go): the chat whose container its runner runs in ("" for
	// a chat with a container of its own); seen: when its runner last called in; quiet: since
	// when its host's machine has been offline (zero: it isn't)
	host  string
	seen  time.Time
	quiet time.Time
}

func (rt *threadRT) wait() <-chan struct{} {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.ch
}

// awaitingReport: a chat's container started on its machine (or this control plane just
// restarted) and the machine hasn't reported in since; two minutes at most.
func (e *Engine) awaitingReport(rt *threadRT) bool {
	rt.mu.Lock()
	started := rt.started
	rt.mu.Unlock()
	return time.Since(started) < 2*time.Minute && !e.conn(rt.machine).polledSince(started)
}

// machineHold: the Reconcile tick leaves a machine's chat alone this tick: the machine
// hasn't reported its container, but the chat started too recently for it to have reported
// it (awaitingReport), or the machine is offline within its grace (machineGrace): its
// container, status and mail wait for the machine, and nothing is taken as dead.
func (e *Engine) machineHold(rt *threadRT) bool {
	return e.awaitingReport(rt) || e.conn(rt.machine).inGrace()
}

// moreWorkMidTurn: its coordinator handed it more (a message, not a note) during the turn, so
// a report or a word to it made earlier in this turn no longer ends it: the turn ends as any
// other, and the coordinator hears if it ends without a new report (endedSilently).
func (rt *threadRT) moreWorkMidTurn(t *store.Thread, mails []store.Mail) {
	if t.Kind != "sub" || t.ParentID == "" {
		return
	}
	for _, m := range mails {
		if m.FromThread == t.ParentID && m.Kind != store.NoteMail {
			rt.mu.Lock()
			rt.afterTurn, rt.toldParent = "", false // (what it told the coordinator before was about the earlier work)
			rt.mu.Unlock()
			return
		}
	}
}

// unnotifiedLong returns the deferred mail not yet pointed at in this turn; nil rt (a test
// without a running chat) sees every one. markLongNotified records only what a notice listed.
func (rt *threadRT) unnotifiedLong(mails []store.Mail) []store.Mail {
	if len(mails) == 0 {
		return nil
	}
	if rt == nil {
		return mails
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out []store.Mail
	for _, m := range mails {
		if !rt.longNotified[m.ID] {
			out = append(out, m)
		}
	}
	return out
}

// mailRead records a read_mail page [start, end) of a message of total bytes waiting for this
// chat: read from its start up to its end, it was read whole.
func (rt *threadRT) mailRead(id int64, start, end, total int) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.readOf == nil || len(rt.readOf) > 500 { // (mail delivered otherwise is never taken out)
		rt.readOf = map[int64]int{}
	}
	upTo, ok := rt.readOf[id]
	if upTo < 0 || start > upTo || (!ok && start > 0) {
		return // (whole already, or a page past what was read in order)
	}
	if end >= total {
		rt.readOf[id] = -1
	} else if end > upTo {
		rt.readOf[id] = end
	}
}

// readNoteFor says which of mails read_mail read whole before they are delivered, without
// clearing the record (for an answer that may yet be discarded).
func (rt *threadRT) readNoteFor(mails []store.Mail) string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var ids []string
	for _, m := range mails {
		if rt.readOf[m.ID] < 0 {
			ids = append(ids, fmt.Sprintf("#%d", m.ID))
		}
	}
	if len(ids) == 0 {
		return ""
	}
	return "[Switchboard] You already read mail " + strings.Join(ids, ", ") + " in full with switchboard_read_mail before it was delivered, " +
		"and may have acted on it. It is below because it is delivered only now: don't do again what you already did about it."
}

// forgetRead drops the read record of mails that are now delivered.
func (rt *threadRT) forgetRead(mails []store.Mail) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, m := range mails {
		delete(rt.readOf, m.ID)
	}
}

// readWholeNote takes the messages of mails that read_mail read whole before they were
// delivered, and says so: the prompt carries them anyway (the session may not hold the read
// any more), but they aren't news to act on a second time.
func (rt *threadRT) readWholeNote(mails []store.Mail) string {
	note := rt.readNoteFor(mails)
	rt.forgetRead(mails)
	return note
}

// readStateOf is the read_mail progress of mails, for an answer that may be lost on its way
// (a machine relay: undeliveredCall puts it back).
func (rt *threadRT) readStateOf(mails []store.Mail) map[int64]int {
	if rt == nil || len(mails) == 0 {
		return nil
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out map[int64]int
	for _, m := range mails {
		if v, ok := rt.readOf[m.ID]; ok {
			if out == nil {
				out = map[int64]int{}
			}
			out[m.ID] = v
		}
	}
	return out
}

func (rt *threadRT) restoreReadState(state map[int64]int) {
	if rt == nil || len(state) == 0 {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.readOf == nil {
		rt.readOf = map[int64]int{}
	}
	for id, v := range state {
		if cur, ok := rt.readOf[id]; !ok || v < 0 || (cur >= 0 && v > cur) {
			rt.readOf[id] = v
		}
	}
}

func (rt *threadRT) unmarkLongNotified(ids []int64) {
	if rt == nil || len(ids) == 0 {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, id := range ids {
		delete(rt.longNotified, id)
	}
}

func (rt *threadRT) hasWarnPending() bool {
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.loop.warnPending
}

// restoreNudge puts a nudge back when the answer that took it never reached the runner (a
// machine relay's undelivered call); a loop/progress warning in it waits again (and counts as
// withheld for the bounded wait).
func (rt *threadRT) restoreNudge(n string, warn bool) {
	if rt == nil || n == "" {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.advisor.nudge == "" && rt.loop.nudge == "" {
		rt.advisor.nudge = n
	} else {
		rt.advisor.nudge = joinNotes(rt.advisor.nudge, n)
	}
	if warn {
		rt.loop.warnPending = true
		rt.loop.withheld = true
		rt.loop.withheldN++
	}
}

// setPromptNoticed records the mail a prompt's notice listed (promptNoticed).
func (rt *threadRT) setPromptNoticed(mails []store.Mail) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.promptNoticed = nil
	for _, m := range mails {
		if rt.promptNoticed == nil {
			rt.promptNoticed = map[int64]bool{}
		}
		rt.promptNoticed[m.ID] = true
	}
}

func (rt *threadRT) markLongNotified(mails []store.Mail) {
	if rt == nil || len(mails) == 0 {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.longNotified == nil {
		rt.longNotified = map[int64]bool{}
	}
	for _, m := range mails {
		rt.longNotified[m.ID] = true
	}
}

func (rt *threadRT) setLastWork(t time.Time) {
	rt.mu.Lock()
	rt.lastWork = t
	rt.mu.Unlock()
}

func (rt *threadRT) signal() {
	rt.mu.Lock()
	close(rt.ch)
	rt.ch = make(chan struct{})
	rt.mu.Unlock()
}

func (rt *threadRT) push(c Command) {
	rt.mu.Lock()
	rt.control = append(rt.control, c)
	if c.Type == "cancel" {
		rt.cancelGen++
	}
	rt.mu.Unlock()
	rt.signal()
}

// pushOnce queues a command unless the same kind is already waiting.
func (rt *threadRT) pushOnce(c Command) {
	rt.mu.Lock()
	for _, q := range rt.control {
		if q.Type == c.Type {
			rt.mu.Unlock()
			return
		}
	}
	rt.mu.Unlock()
	rt.push(c)
}

func (rt *threadRT) popControl() (Command, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.popControlLocked()
}

func (rt *threadRT) popControlLocked() (Command, bool) {
	for i, c := range rt.control {
		if rt.oldRunner && newControl(c) { // it would drop it: kept for the renewed runner (runnerrenew.go)
			continue
		}
		rt.control = slices.Delete(slices.Clone(rt.control), i, i+1)
		if c.Type == "cancel" && c.Turn != 0 && c.Turn != rt.turn {
			return rt.popControlLocked() // a Send now's cancel for a turn that is over (given back late by a machine)
		}
		return c, true
	}
	return Command{}, false
}

func (rt *threadRT) generation() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.cancelGen
}

func containerName(threadID string) string { return "sb-" + threadID }

// runtime returns (creating if needed) the live side of a chat on this machine: its
// handlers served on the three unix sockets mounted into the container.
func (e *Engine) runtime(threadID string) (*threadRT, error) {
	return e.runtimeOn(threadID, store.LocalMachine)
}

// runtimeOn returns the live side of a chat running on machine. A chat on another machine
// has no local sockets: that machine serves them and forwards to the handlers here (and
// runs the egress proxy itself).
func (e *Engine) runtimeOn(threadID, machine string) (*threadRT, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rt, ok := e.rts[threadID]; ok {
		if rt.machine == machine {
			return rt, nil
		}
		return nil, fmt.Errorf("chat %s is still running on another machine", threadID)
	}
	if e.bgCtx.Err() != nil { // closed: Close closed the servers it found (under e.mu)
		return nil, errors.New("switchboard is shutting down")
	}
	e.machineStops.Delete(threadID)
	rt := &threadRT{id: threadID, ch: make(chan struct{}), lastWork: time.Now(), machine: machine, started: time.Now()}
	rt.control = e.queued[threadID] // asked for before it ran (contextactions.go)
	delete(e.queued, threadID)
	if e.st.Setting(clearingKey(threadID)) == "1" && !slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == "clear" }) {
		rt.control = append(rt.control, Command{Type: "clear"}) // pending through a restart of the server: an adopted runner still has the old session
	}
	if e.st.Setting(refreshKey(threadID)) == "1" && !slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == "restart" }) {
		rt.control = append(rt.control, Command{Type: "restart"}) // (the same, for a refresh: refresh.go)
	}
	// (a consult agent's runner reaches its own handlers through these, under /consult/<id>)
	rt.ctl, rt.gw = e.consultRoute(rt, e.ctlHandler(rt), false), e.consultRoute(rt, newGateway(e, threadID), true)
	if machine != store.LocalMachine {
		e.rts[threadID] = rt
		e.goBG(e.machinesChanged) // its machine's load
		return rt, nil
	}
	dir := e.sockDir(threadID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// (the chat connects to them: as whoever its container runs as, chatuser.go; a start
	// hands them over again, ownSockets)
	owner := threadOwner(filepath.Join(e.threadDir(threadID), "work"))
	if err := chatOwns(owner, dir); err != nil {
		return nil, err
	}
	rt.egress = e.egressFor(threadID)
	handlers := map[string]http.Handler{
		"gw.sock":     rt.gw,
		"ctl.sock":    rt.ctl,
		"egress.sock": rt.egress,
	}
	for name, h := range handlers {
		path := filepath.Join(dir, name)
		_ = os.Remove(path)
		ln, err := net.Listen("unix", path)
		if err != nil {
			for _, s := range rt.servers {
				s.Close()
			}
			return nil, fmt.Errorf("listen %s: %w", path, err)
		}
		_ = os.Chmod(path, 0o600)
		if err := chatOwns(owner, path); err != nil {
			ln.Close()
			for _, s := range rt.servers {
				s.Close()
			}
			return nil, err
		}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
		rt.servers = append(rt.servers, srv)
		e.srvWG.Add(1) // (under e.mu, which Close takes before it waits)
		go func() {
			defer e.srvWG.Done()
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("socket %s: %v", path, err)
			}
		}()
	}
	e.serveResourceSockets(threadID, dir, owner, false)
	e.rts[threadID] = rt
	e.goBG(e.machinesChanged) // its machine's load
	return rt, nil
}

// serveResourceSockets serves a chat's sockets for Docker for agents (resources.go), its
// Android device (devices.go) and its browser (browser.go) in dir, each by its project's switch
// as it is now: a chat whose switch went off and on again gets its socket back with its next
// start (dockerChats and the rest still say "off" until chatSpec, which runs after this).
// missing: only those not served now (a runtime kept from the chat's last container).
func (e *Engine) serveResourceSockets(threadID, dir string, owner Owner, missing bool) {
	t, err := e.st.Thread(threadID)
	if err != nil || leanChat(t) || isConsult(t) {
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return
	}
	if e.vms != nil && dockerOn(p) && !(missing && e.vms.Serves(threadID)) {
		if err := e.vms.Attach(threadID, p.ID, dir, filepath.Join(e.threadDir(threadID), "work"), chatvm.Owner(owner)); err != nil {
			log.Printf("chat %s: docker.sock: %v", threadID, err)
		}
		e.goBG(func() { e.syncRegistryLogins(store.LocalMachine) }) // (its project's registry logins for the image cache, once e.mu is let go)
	}
	if e.devs != nil && androidOn(p) && !(missing && e.devs.Serves(threadID)) {
		if err := e.devs.Attach(threadID, p.ID, dir, chatdev.Owner(owner)); err != nil {
			log.Printf("chat %s: adb.sock: %v", threadID, err)
		}
	}
	if e.webs != nil && browserOn(p) && !(missing && e.webs.Serves(threadID)) {
		if err := e.webs.Attach(threadID, p.ID, dir, chatweb.Owner(owner)); err != nil {
			log.Printf("chat %s: cdp.sock: %v", threadID, err)
		}
	}
}

// startRuntime is runtime for a start of the chat's container. A runtime kept from its last
// container (one that died, or was renewed, while the chat went on) was made while a switch
// may have been off, which took that socket away: the start serves it again.
func (e *Engine) startRuntime(threadID string) (*threadRT, error) {
	e.mu.Lock()
	_, kept := e.rts[threadID]
	e.mu.Unlock()
	rt, err := e.runtime(threadID)
	if err != nil || !kept {
		return rt, err
	}
	e.serveResourceSockets(threadID, e.sockDir(threadID), threadOwner(filepath.Join(e.threadDir(threadID), "work")), true)
	return rt, nil
}

func (e *Engine) liveRuntime(threadID string) *threadRT {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rt, ok := e.rts[threadID]; ok {
		return rt
	}
	return e.guests[threadID] // (a consult agent's: consult.go)
}

func (e *Engine) dropRuntime(threadID string) {
	e.midTurnDropped.Delete(threadID) // (a start, a stop or an idle stop supersedes what a machine's drop remembered; the death path stores its own after this)
	startSpans.Delete(threadID)       // (stopped before its "ready")
	prepareTook.Delete(threadID)
	e.mu.Lock()
	if g, ok := e.guests[threadID]; ok { // a consult agent's: no sockets, no container (consult.go)
		delete(e.guests, threadID)
		e.mu.Unlock()
		g.signal()
		return
	}
	rt := e.rts[threadID]
	delete(e.rts, threadID)
	if rt != nil { // the user's /compact or /clear not taken yet waits for its next start (contextactions.go)
		rt.mu.Lock()
		for _, c := range rt.control {
			if newControl(c) {
				e.keepQueued(threadID, c)
			}
		}
		rt.mu.Unlock()
	}
	e.mu.Unlock()
	defer func() {
		if rt != nil {
			e.machinesChanged() // its machine's load
		}
		if rt != nil && rt.machine != store.LocalMachine { // a drained machine may now be empty
			e.goBG(e.reapMachines)
		}
	}()
	if rt != nil {
		for _, s := range rt.servers {
			s.Close()
		}
		rt.signal()
	}
	_ = os.RemoveAll(e.sockDir(threadID))
}

func (e *Engine) setStatus(t *store.Thread, status string) {
	if t.Status == status {
		return
	}
	loadChanged := over(t.Status) != over(status)
	t.Status = status
	_ = e.st.SetThreadStatus(t.ID, status)
	if loadChanged {
		e.machinesChanged()
	}
	if status != "starting" {
		e.endStartPhase(t)
	}
	if working(t) { // a turn or a start: a user's Stop is over (userStopped)
		_ = e.st.DeleteSettings(userStoppedKey(t.ID))
	}
	e.emitStatus(t)
}

// emitStatus tells the apps a chat's status, with its messages still waiting when it isn't
// working (they show it queued): theirs is only a count of what they saw.
func (e *Engine) emitStatus(t *store.Thread) {
	p := map[string]any{"status": t.Status}
	if !working(t) {
		if n, err := e.st.PendingMail(t.ID); err == nil {
			p["pending"] = n
		}
	}
	if q, err := e.st.QueuedEvents(t.ID); err == nil { // (the apps' "Queued" bubbles, set again: interrupt.go)
		p["queued"] = nonNilEvents(q[t.ID])
	}
	if t.Status == "error" {
		if w := e.ModelWaitOf(t.ID); w != nil {
			p["model_wait"] = w // (it waits for its model: modelwait.go)
		}
	}
	e.Emit(t.ProjectID, t.ID, "status", p, false)
}

// reportStatus is the status a report leaves a helper in (done, or idle with its request
// open). During a turn it's kept for the turn's end: the agent may go on working (messages
// that arrive mid-turn), and the apps show it working until then, not finished or queued.
func (e *Engine) reportStatus(t *store.Thread, status string) {
	if rt := e.liveRuntime(t.ID); rt != nil {
		rt.mu.Lock()
		busy := rt.busy
		if busy {
			rt.afterTurn, rt.reportedAt = status, time.Now()
		}
		rt.mu.Unlock()
		if busy {
			return
		}
	}
	e.setStatus(t, status)
}

// ensureRunning makes sure the chat's container is up, placing it on a machine first if it
// isn't running anywhere. Safe to call concurrently: while one start is under way, others
// return (its runner takes every waiting message once it's up).
func (e *Engine) ensureRunning(threadID string) { e.startChat(threadID, false) }

// startChat is ensureRunning; warm: ahead of any message (WarmUp), so a failure is only logged
// and the chat's status doesn't change.
func (e *Engine) startChat(threadID string, warm bool) { e.startChatIn(e.bgCtx, threadID, warm) }

// startChatIn is startChat, given up with ctx too.
func (e *Engine) startChatIn(ctx context.Context, threadID string, warm bool) {
	if t, err := e.st.Thread(threadID); err == nil && isConsult(t) {
		return // its runner runs in its host's container, started once (startGuest): nothing starts it again
	}
	fail := e.fail
	if warm {
		fail = func(id string, err error) {
			if n, _ := e.st.PendingMail(id); n > 0 { // a message came meanwhile (its wake found this start under way): it can't be delivered
				e.fail(id, err)
				return
			}
			log.Printf("warming chat %s: %v", id, err)
		}
	}
	l := e.lock("start:" + threadID)
	if !l.TryLock() {
		return
	}
	defer l.Unlock()
	// A delete, the user's Stop or Done give the start up (e.starts): they'd wait for all of it
	// otherwise, image builds and an offline machine included. Then it fails silently.
	ctx, end := e.starts.begin(ctx, threadID)
	defer end()
	defer e.dropStaleStart(threadID)
	if ctx.Err() != nil {
		return // (being deleted)
	}
	failed := fail
	fail = func(id string, err error) {
		if c := context.Cause(ctx); errors.Is(c, errChatDeleted) || errors.Is(c, errStartGivenUp) {
			log.Printf("chat %s: start given up: %v", id, c)
			if errors.Is(c, errStartGivenUp) {
				e.StopContainer(id)                                                  // (whatever it got as far as: the chat stays stopped)
				if t, err := e.st.Thread(id); err == nil && t.Status == "starting" { // (a Done or a skipped delete gave it up: nothing starts it now)
					e.setStatus(t, "stopped")
				}
			}
			return
		}
		failed(id, err)
	}
	if rt := e.liveRuntime(threadID); rt != nil && e.containerRunning(rt) && !rt.renewDue() {
		return
	}
	t, err := e.st.Thread(threadID)
	if err != nil {
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		fail(threadID, err)
		return
	}
	waitedFrom := "" // the status before it waited for its machine (shown as its start's first step)
	if !warm {
		ctx = WithStartPhase(ctx, func(phase string, edit func(*StartPhase)) {
			if t.Status != "starting" {
				waitedFrom = t.Status
				e.setStatus(t, "starting")
			}
			e.setStartPhase(t.ID, phase, edit)
		})
	}
	machine, err := e.placeChat(ctx, t, p)
	if err != nil {
		fail(threadID, err)
		return
	}
	if rt := e.liveRuntime(threadID); rt != nil {
		if rt.machine == machine && e.containerRunning(rt) && !rt.renewDue() {
			if waitedFrom != "" && t.Status == "starting" {
				e.setStatus(t, waitedFrom) // (as it was: nothing started)
			}
			return // its machine came back with it
		}
		if rt.machine != machine { // left over from elsewhere
			e.StopContainer(threadID)
		}
	}
	if machine != t.MachineID {
		if err := e.st.SetThreadMachine(t.ID, machine); err != nil {
			fail(threadID, err)
			return
		}
		if home := e.homeMachine(t); home != machine {
			// A move: the chat starts fresh from its branch there (until a start succeeds),
			// the agent session stays behind (the hand-off brief carries on), and the old
			// machine's copy goes.
			if home != "" { // (a new chat has nothing stale anywhere)
				_ = e.st.SetSetting("fresh:"+t.ID, "1")
			}
			if t.SessionID != "" {
				_ = e.st.SetThreadField(t.ID, "session_id", "")
			}
			switch _, err := e.st.Machine(home); {
			case home == store.LocalMachine:
				if e.vms != nil { // (its Docker's disk stays with the work it was for)
					_ = e.vms.Forget(ctx, t.ID)
				}
				if e.devs != nil { // (and its Android device's)
					_ = e.devs.Forget(ctx, t.ID)
				}
				if e.webs != nil { // (and its browser's profile)
					_ = e.webs.Forget(ctx, t.ID)
				}
				td := e.threadDir(t.ID)
				_ = RemoveTree(filepath.Join(td, "work"), e.images.BaseTag())
				_ = RemoveTree(filepath.Join(td, "home"), e.images.BaseTag())
			case home != "" && err == nil:
				_ = e.post(home, "forget", map[string]string{"thread_id": t.ID})
			}
		}
		if nt, err := e.st.Thread(t.ID); err == nil { // apps show where a chat runs
			e.Emit(nt.ProjectID, nt.ID, "thread", nt, false)
		}
	}
	rt, err := e.runtimeOn(threadID, machine)
	if err != nil {
		fail(threadID, err)
		return
	}
	rt.startMu.Lock()
	defer rt.startMu.Unlock()
	if err := e.startContainer(ctx, threadID, warm); err != nil {
		fail(threadID, err)
	} else if errors.Is(context.Cause(ctx), errStartGivenUp) { // (given up as it ended: still the user's Stop)
		e.StopContainer(threadID)
	}
}

// containerRunning tells whether a chat's container is up, wherever it runs.
func (e *Engine) containerRunning(rt *threadRT) bool {
	if rt.machine != store.LocalMachine {
		// a machine reports its containers when it polls, which can lag a fresh start
		c := e.conn(rt.machine)
		return c.online() && (c.isRunning(rt.id) || e.awaitingReport(rt))
	}
	return chatRunning(e.bgCtx, rt.id, e.hostLabel(), filepath.Join(e.threadDir(rt.id), "work"))
}

// diedMidTurn: a helper's container went away in a turn (out of memory, docker or the server
// restarted). Nothing restarts it by itself (a crash would only repeat), so the agent that
// started it hears of it (woken, or with its next turn), unless it had already reported on
// what it was given.
func (e *Engine) diedMidTurn(t *store.Thread, wake bool) {
	if wake { // (what it said before it died goes now, not after heldMailMax; at a start, the sweep takes it)
		e.releaseHeld(t.ID)
	}
	if t.Kind != "sub" || t.ParentID == "" || t.DoneBy != "" || e.isTidy(t) || e.reportedSinceTask(t) {
		return
	}
	tell := e.tellParent
	if !wake {
		tell = func(t *store.Thread, body string) {
			kind := "system" // (the stranded sweep starts it in a moment: sweepStranded)
			if p, err := e.st.Thread(t.ParentID); err == nil && e.userStopped(p) {
				kind = store.NoteMail // (the user stopped it: it reads it with its next turn)
			}
			_ = e.st.PutMail(&store.Mail{ThreadID: t.ParentID, Kind: kind, Body: body})
		}
	}
	tell(t, fmt.Sprintf("[Switchboard] Your agent %s stopped in the middle of its work: its container exited (out of memory, or docker or the server restarted). "+
		"Its workspace and branch are as it left them. Send it a message to start it again and carry on (switchboard_send_message), or tell the user.", e.agentLabel(t.ID)))
}

func (e *Engine) fail(threadID string, err error) {
	e.failWith(threadID, err, map[string]any{"message": err.Error()})
}

// failWith is fail with the error event's payload.
func (e *Engine) failWith(threadID string, err error, payload map[string]any) {
	if e.bgCtx.Err() != nil {
		return // cut short by Close: the chat didn't fail
	}
	log.Printf("chat %s: %v", threadID, err)
	t, terr := e.st.Thread(threadID)
	if terr != nil {
		return
	}
	e.Emit(t.ProjectID, t.ID, "error", payload, false)
	e.setStatus(t, "error")
	if t.ParentID != "" && !e.isTidy(t) && !e.reportedSinceTask(t) { // its coordinator no longer waits in a loop: it must hear of it
		e.tellParent(t, fmt.Sprintf("[Switchboard] Your agent %s couldn't run: %s. Tell the user, and start it again or another one if the work still needs doing.",
			e.agentLabel(t.ID), stateLine(err.Error(), 300)))
	}
}

// repoSpec is what the runner needs to prepare /work inside the container.
type repoSpec struct {
	Name     string `json:"name"`
	Base     string `json:"base,omitempty"`     // parent's branch to start from (helpers)
	Upstream bool   `json:"upstream,omitempty"` // a read-only upstream copy is mounted
	// who the agent's commits are by (commitIdentity: a GitHub App's bot); empty, the runner
	// uses the chat's own identity
	GitName  string `json:"git_name,omitempty"`
	GitEmail string `json:"git_email,omitempty"`
}

// ChatSpec is everything a machine needs to start a chat's container.
type ChatSpec struct {
	ThreadID     string            `json:"thread_id"`
	ProjectID    string            `json:"project_id"`
	Branch       string            `json:"branch"`
	Image        ImageRequest      `json:"image"`
	Env          []string          `json:"env"`           // KEY=VALUE (chat-scope secrets included)
	StartSecrets map[string]string `json:"start_secrets"` // for the start hook only, removed before the agent runs
	Config       map[string]string `json:"config"`        // the cfg dir (agentFiles)
	Repos        []string          `json:"repos"`         // repository names
	Policy       NetPolicy         `json:"policy"`
	// Fresh: the chat moved here; any workspace and home left from an earlier stay are stale
	Fresh bool `json:"fresh,omitempty"`
	// Docker: its agents may run Docker (Docker for agents, internal/chatvm): the machine
	// serves docker.sock and mounts the Docker command (an older control plane sends none)
	Docker bool `json:"docker,omitempty"`
	// Android: its agents may start an Android device (internal/chatdev): the machine serves
	// adb.sock and mounts adb at /sb/android
	Android bool `json:"android,omitempty"`
	// Claude: a Claude subscription is set up (claudesub.go): the machine mounts Claude Code at
	// /sb/claude (internal/claudecode), downloading it first when it hasn't it
	Claude bool `json:"claude,omitempty"`
	// ClaudeModel: the chat's own model is the subscription's: it doesn't start without Claude
	// Code (any other chat starts without it when it can't be had: MountClaude)
	ClaudeModel bool `json:"claude_model,omitempty"`
	// Browser: its agents have a browser (internal/chatweb), with these options: the machine
	// serves cdp.sock, mounts the browser's files at /sb/browser and starts it on the agent's
	// first debugging request (nil: the project's browser is off)
	Browser *BrowserOpts `json:"browser,omitempty"`
	// Lean: a project's orchestrator: no repositories, no checkout (leanChat)
	Lean bool `json:"lean,omitempty"`
	// Only: the chat sees just Repos (an automation's choice), and only their upstream copies
	// (every chat's mirrors are mounted one by one)
	Only bool `json:"only,omitempty"`
	// Base: the base image, from the control plane's registry (imageshare.go): the machine
	// builds the chat's image (Image) on it, and its git work and clean-ups run in it. nil on a
	// machine that builds its own base image too (another kind of CPU).
	Base *ImagePull `json:"base,omitempty"`
	// ImageID labels the container (switchboard.image): what the image it runs was built from,
	// as the control plane knows it (buildMark; staleImage), with Claude Code's version when it
	// has it (withClaudeMark)
	ImageID string `json:"image_id,omitempty"`
}

// chatSpec prepares what a chat's container needs: its branch, agent config, environment
// and secrets. Where it runs (and with which paths) is up to the machine.
func (e *Engine) chatSpec(ctx context.Context, t *store.Thread, p *store.Project) (*ChatSpec, error) {
	if t.Branch == "" {
		t.Branch = "sb/" + t.ID
		if err := e.st.SetThreadField(t.ID, "branch", t.Branch); err != nil {
			return nil, err
		}
	}
	docker := dockerOn(p) && !leanChat(t) && !isConsult(t) // (the machine checks what it can run)
	e.dockerChats.Store(t.ID, docker)                      // (before its config: the preamble says so)
	android := androidOn(p) && !leanChat(t) && !isConsult(t)
	e.androidChats.Store(t.ID, android)
	// (on a machine that can't run one too: its tools and prompt line say why, plan §9.2)
	browser := browserOn(p) && !leanChat(t) && !isConsult(t)
	e.browserChats.Store(t.ID, browser)
	files, err := e.agentFiles(p, t)
	if err != nil {
		return nil, err
	}
	spec := &ChatSpec{ThreadID: t.ID, ProjectID: p.ID, Branch: t.Branch, Config: files, StartSecrets: map[string]string{},
		Image:  ImageRequest{ProjectID: p.ID, Bootstrap: p.Bootstrap, BuildSecrets: map[string]string{}},
		Policy: e.policyFor(t, p)} // the project's policy with this chat's network grants (netask.go)
	lean := leanChat(t) // the base image, no repositories, no start hook (nor its secrets)
	if lean {
		spec.Image.Bootstrap, spec.Lean = "", true
	}
	spec.Docker = docker
	spec.Android = android
	if browser {
		o, err := e.browserOpts(p, cmp.Or(t.MachineID, store.LocalMachine), "")
		if err != nil {
			return nil, err
		}
		spec.Browser = &o
	}
	secs, _ := e.st.Secrets(p.ID)
	// Every chat's: a browser library never downloads one (the agent's browser is the one at
	// 127.0.0.1:9222; a downloaded Chrome wouldn't run in the container anyway)
	spec.Env = append(spec.Env, browserSkipEnv...)
	if !browser { // (the runner's web tools say why there is none: runner/browser.ts)
		spec.Env = append(spec.Env, "SB_BROWSER_NONE="+e.noBrowserWhy(t))
	}
	if !lean { // (first: the project's own variables override them)
		spec.Env = append(spec.Env, cacheEnv()...)
	}
	for k, v := range p.Env {
		spec.Env = append(spec.Env, k+"="+v)
	}
	for _, s := range secs {
		switch s.Scope {
		case "chat":
			spec.Env = append(spec.Env, s.Name+"="+s.Value)
		case "start":
			if !lean {
				spec.StartSecrets[s.Name] = s.Value
			}
		case "build":
			if !lean {
				spec.Image.BuildSecrets[s.Name] = s.Value
			}
		}
	}
	if !lean { // (the values and the Rebuild count, keyed: workerbuilds.go)
		spec.Image.Mark = imageMarkOf(e.imageMarkKey(), spec.Image.BuildSecrets, e.rebuildCount(p.ID))
	}
	repos := []repoSpec{}
	if !lean {
		base := e.parentBranch(t)
		only, err := runRepos(t, p) // (an automation's run: the repositories it chose)
		if err != nil {
			return nil, err
		}
		spec.Only = only != nil
		for _, r := range ProjectRepos(p) {
			if only != nil && !only[r.Name] {
				continue
			}
			spec.Repos = append(spec.Repos, r.Name)
			b := base
			if b == mainBranch && e.prBased(t, r) { // its work goes out as a request: it starts from upstream's latest
				b = "" // (upstream/HEAD: the default branch, unless the project sets one below)
			}
			if pin := pinnedBranch(r); b == "" && pin != "" { // (the repository's branch, as the project sets it)
				if r.URL != "" {
					b = "upstream/" + pin
				} else {
					b = pin // (the mirror's: origin/<branch>)
				}
			}
			name, email := e.commitIdentity(ctx, r)
			repos = append(repos, repoSpec{Name: r.Name, Base: b, Upstream: r.URL != "", GitName: name, GitEmail: email})
		}
	}
	reposJSON, _ := json.Marshal(repos)
	// While a Claude subscription is set up, every chat gets Claude Code and its environment
	// (none of it secret), whatever its own model: a switch to a subscription's model, or a
	// consult agent on one in this container, then needs no restart (claudesub.go). After the
	// project's variables: these win.
	claude, err := e.claudeWanted()
	if err != nil {
		return nil, err // (not a start on a guess: it's tried again)
	}
	if claude {
		spec.Claude, spec.ClaudeModel = true, isClaudeSub(e.st, t.ModelID)
		spec.Env = append(spec.Env, claudeSubEnv()...)
	}
	spec.Env = append(spec.Env, "HOME=/home/sb", "SB_THREAD="+t.ID, "SB_KIND="+t.Kind, "SB_BRANCH="+t.Branch, "SB_REPOS="+string(reposJSON))
	if p.Network != "none" {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			spec.Env = append(spec.Env, k+"=http://127.0.0.1:3128")
		}
		spec.Env = append(spec.Env, "NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost")
	}
	for _, l := range spec.Env {
		if strings.ContainsAny(l, "\n\r") {
			return nil, fmt.Errorf("environment values cannot contain newlines (%s)", strings.SplitN(l, "=", 2)[0])
		}
	}
	return spec, nil
}

// ChatPaths is where a chat's files are on the machine that runs it.
type ChatPaths struct {
	Work, Home, Cfg, Sock, Runner, Memory, Repos, Upstream, Secrets, EnvFile string
	Skills                                                                   string // the project's skills as chats read them (skillfiles.go; "": none)
	Identity                                                                 string // the host's machine-id file (HostIdentity)
	Cleaner                                                                  string // an image to remove root-owned leftovers with (RemoveTree)
	Container                                                                string // the container's name (chatContainerName; "": sb-<thread>)
	Cache                                                                    string // the project's package caches (caches.go; "": none)
	Slice                                                                    string // the slice its container joins (ChatSlice; "": Docker's own)
	Owner                                                                    Owner  // who the chat runs as (projectOwner: chatuser.go; unset: this process's user)
	Docker                                                                   string // the Docker command's folder (chatvm's pub, mounted at /sb/docker; "": Docker is off)
	Android                                                                  string // adb's folder (chatdev's pub, mounted at /sb/android; "": Android devices are off)
	Claude                                                                   string // Claude Code's folder (claudecode.Installer.Dir, mounted at /sb/claude; "": none)
	Browser                                                                  string // the browser's files (chatweb's share, mounted at /sb/browser; "": no browser)
}

// owner is who the chat runs as: Owner, or this process's user when it isn't set (a zero
// Owner is root only where this process is root).
func (p ChatPaths) owner() Owner {
	if p.Owner == (Owner{}) {
		return procOwner()
	}
	return p.Owner
}

// HostIdentity is a machine-id shared by every chat container on a host (with a fixed
// hostname), so tools that license per machine, like Unity, see one machine rather than a
// new one per chat. Made once in dataDir.
func HostIdentity(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "machine-id")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return path, nil // made concurrently
	}
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(hex.EncodeToString(id) + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return path, err
}

// chatCPUs is how many CPUs one chat may use: 4, or all of a smaller machine's (Docker refuses
// a limit above what the machine has). It runs where the container starts.
func chatCPUs() string { return strconv.Itoa(min(4, runtime.NumCPU())) }

// containerArgs is the docker run command line of a chat.
func containerArgs(spec *ChatSpec, paths ChatPaths, host, image string, uid, gid int) []string {
	args := []string{"run", "-d", "--pull=never", "--name", firstNonEmpty(paths.Container, containerName(spec.ThreadID)), "--init",
		"--label", "switchboard=1", "--label", "switchboard.thread=" + spec.ThreadID, "--label", "switchboard.project=" + spec.ProjectID,
		"--label", "switchboard.host=" + host,
		"--label", "switchboard.runner=" + RunnerVersion, // (an older one is restarted: ctl.go)
		"--label", "switchboard.image=" + spec.ImageID, // (one on an older image too: staleImage)
		"--label", "switchboard.user=" + fmt.Sprintf("%d:%d", uid, gid), // (a project's older chats keep its files: ClaimProject)
		"--network", "none", "--user", Owner{uid, gid}.RunAs(),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--pids-limit", "2048", "--memory", "8g", "--memory-swap", "10g", "--cpus", chatCPUs(), // (swap: 2 GB; left out, Docker gives as much again as the memory)
		"--oom-score-adj", strconv.Itoa(hostlimit.ChatScore),
		// No core dumps unless the agent asks (ulimit -c unlimited: the hard limit stays
		// open). On a host whose kernel writes them to the working directory (core_pattern
		// "core"), a crashing test binary left core.<pid> in /work, which isn't the chat's
		// work but kept its workspace from being freed (cleanup.go).
		"--ulimit", "core=0:-1",
		"--env-file", paths.EnvFile,
		"-v", paths.Work + ":/work",
		"-v", paths.Home + ":/home/sb",
		"-v", paths.Cfg + ":/sb/cfg:ro",
		"-v", paths.Sock + ":/sb/sock:ro", // (sockets connect read-only; nothing in there is the agent's to write: the host's runtime tmpfs)
		"-v", paths.Runner + ":/sb/runner:ro",
		"-v", paths.Memory + ":/sb/memory:ro"}
	if paths.Slice != "" {
		args = append(args, "--cgroup-parent", paths.Slice)
	}
	if paths.Docker != "" { // Docker for agents: the command, and the chat's Docker at /sb/sock/docker.sock (internal/chatvm)
		args = append(args, "-v", paths.Docker+":/sb/docker:ro", "-e", "DOCKER_HOST=unix:///sb/sock/docker.sock",
			"-e", "DOCKER_CONFIG=/home/sb/.docker", // (the chat's own: its logins stay with it; the shim sets the VM's settings in it)
			"-e", "SB_REGISTRY_MIRROR="+chatvm.ContainerMirrorURL) // (the registry cache, for what runs in its containers: /sb/docker/registry)
	}
	if paths.Android != "" { // Android devices: adb (the runner relays 127.0.0.1:5555 to /sb/sock/adb.sock: internal/chatdev)
		args = append(args, "-v", paths.Android+":/sb/android:ro")
	}
	if paths.Claude != "" { // a Claude subscription's model: Claude Code, read-only (claudesub.go)
		args = append(args, "-v", paths.Claude+":"+claudecode.MountPath+":ro")
	}
	if paths.Browser != "" { // agents' browser: its downloads and uploads (the runner relays 127.0.0.1:9222 to /sb/sock/cdp.sock: internal/chatweb)
		args = append(args, "-v", paths.Browser+":/sb/browser")
	}
	if paths.Skills != "" { // (the folder, not each skill: a skill added later shows up in running chats)
		if err := os.MkdirAll(paths.Skills, 0o755); err == nil {
			args = append(args, "-v", paths.Skills+":/sb/skills:ro")
		}
	}
	// OpenCode's config: Switchboard's, read-only (shadow.go)
	args = append(args, shadowArgs(paths)...)
	// Each repository's mirror is mounted on its own, never their parent read-write: a chat
	// that could write the parent could put a link in place of a mirror, which Docker would
	// follow on the host when it mounts that mirror for the next chat. The upstream copies are
	// mounted on their own too, read-only — never their parent: a repository leaving the
	// project has its upstream copy deleted, and a chat that mounted the parent would keep
	// seeing it (repocleanup.go). A chat limited to some repositories sees only theirs.
	// (A copy not there at the start is not mounted: Docker would make an empty directory
	// for it.)
	if !spec.Lean { // (a lean chat has no checkout and sees no repositories)
		for _, r := range spec.Repos {
			args = append(args, "-v", filepath.Join(paths.Repos, r+".git")+":/sb/repos/"+r+".git")
			if fi, err := os.Stat(filepath.Join(paths.Upstream, r+".git")); err == nil && fi.IsDir() {
				args = append(args, "-v", filepath.Join(paths.Upstream, r+".git")+":/sb/upstream/"+r+".git:ro")
			}
		}
	}
	if !spec.Lean {
		args = append(args, cacheArgs(paths)...) // (caches.go)
	}
	// start secrets read-only (on the host's runtime tmpfs: the agent can't fill it); the host
	// empties them once the start hook has read them (/secrets-read)
	return append(args, "-v", paths.Secrets+":/sb/secrets:ro",
		"--hostname", "switchboard", "-v", paths.Identity+":/etc/machine-id:ro",
		"-w", "/work", image, "node", "/sb/runner/main.ts")
}

// EmptyDir removes what a directory holds and keeps it (a mount point): a chat's start secrets
// once read.
func EmptyDir(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, ent := range ents {
		_ = os.RemoveAll(filepath.Join(dir, ent.Name()))
	}
}

// writeChatFiles prepares a chat's directories, config, start secrets and env file.
func writeChatFiles(spec *ChatSpec, paths ChatPaths) error {
	if spec.Fresh { // an old copy would publish its stale branch over the chat's newer one
		for _, d := range []string{paths.Work, paths.Home} {
			if err := RemoveTree(d, paths.Cleaner); err != nil {
				return err
			}
		}
	}
	for _, d := range []string{paths.Work, paths.Home, paths.Upstream} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	// Where chats run as their own user (Switchboard runs as root: chatuser.go), their
	// workspace and home are theirs, once handed over (they were root's before), and what
	// they only read is opened to them.
	if err := chatOwns(paths.owner(), paths.Work, paths.Home); err != nil {
		return err
	}
	for _, d := range []string{paths.Work, paths.Home} {
		if err := chatOwnsTree(paths.owner(), d, d+".owner"); err != nil {
			return fmt.Errorf("handing %s to the chat's user: %v", d, err)
		}
	}
	if err := chatReads(paths.Upstream); err != nil {
		return err
	}
	if !spec.Lean {
		if err := cacheDirs(paths); err != nil {
			return err
		}
	}
	aside := "" // checkouts from before the chat was lean, with work not committed or published
	if spec.Lean {
		dirty, err := setAsideCheckouts(paths.Work, paths.Cleaner)
		if err != nil {
			return err
		}
		if len(dirty) > 0 { // (the runner says so once: it remembers in the chat's home)
			aside = strings.Join(dirty, ", ") + " (in " + paths.Work + "-before-lean)"
		}
	}
	// The config files are mounted over these. Made here (as this user), or Docker makes them
	// as root and the chat's home can't be removed later. Through os.Root: the agent writes
	// this home, and a link it left must not lead the host elsewhere.
	home, err := os.OpenRoot(paths.Home)
	if err != nil {
		return err
	}
	defer home.Close()
	if err := home.MkdirAll(".config/opencode", 0o700); err != nil {
		// a link the agent made that leads out of its home: it goes (once), the real dirs come
		for _, p := range []string{".config/opencode", ".config"} {
			if fi, lerr := home.Lstat(p); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
				_ = home.Remove(p)
			}
		}
		if err := home.MkdirAll(".config/opencode", 0o700); err != nil {
			return fmt.Errorf("the chat's home: %v", err)
		}
	}
	if paths.owner() != procOwner() { // (made here as this process's user: the chat's to write in)
		for _, p := range []string{".config", ".config/opencode"} {
			if err := home.Lchown(p, paths.owner().UID, paths.owner().GID); err != nil {
				return fmt.Errorf("the chat's home: %v", err)
			}
		}
	}
	if err := writeConfigFiles(paths.Cfg, spec.Config); err != nil {
		return err
	}
	if err := chatReads(paths.Cfg); err != nil {
		return err
	}
	if err := prepareShadows(paths); err != nil {
		return err
	}
	if aside == "" { // the runner tells the user, on this start only
		_ = os.Remove(filepath.Join(paths.Cfg, "set-aside"))
	} else if err := os.WriteFile(filepath.Join(paths.Cfg, "set-aside"), []byte(aside), 0o644); err != nil {
		return err
	}
	_ = os.RemoveAll(paths.Secrets)
	if err := os.MkdirAll(paths.Secrets, 0o700); err != nil {
		return err
	}
	if err := chatOwns(paths.owner(), paths.Secrets); err != nil {
		return err
	}
	for name, v := range spec.StartSecrets {
		if strings.ContainsAny(name, "/\\") || name == "" || name[0] == '.' {
			return fmt.Errorf("bad secret name %q", name)
		}
		if err := os.WriteFile(filepath.Join(paths.Secrets, name), []byte(v), 0o600); err != nil {
			return err
		}
		if err := chatOwns(paths.owner(), filepath.Join(paths.Secrets, name)); err != nil {
			return err
		}
	}
	return os.WriteFile(paths.EnvFile, []byte(strings.Join(spec.Env, "\n")+"\n"), 0o600)
}

// setAsideCheckouts moves the checkouts a lean chat's workspace still holds from before it
// was lean to a sibling directory its container doesn't see, so it doesn't work from stale
// copies. Once: a marker next to the workspace says it's done and keeps the checkouts that had
// work not committed or not published (looked at with image; without one, none), which it
// returns every time, so a first start that fails doesn't lose them. Nothing is deleted; the
// chat's session lives in its home and carries on.
func setAsideCheckouts(work, image string) ([]string, error) {
	aside, done := work+"-before-lean", work+".lean"
	if b, err := readSmall(done, 64<<10); err == nil {
		return strings.Fields(string(b)), nil
	} else if _, err := os.Lstat(done); err == nil {
		return nil, nil // (not a small regular file: done all the same)
	}
	entries, err := os.ReadDir(work)
	if err != nil {
		return nil, err
	}
	var moved []string
	for _, de := range entries {
		dir := filepath.Join(work, de.Name())
		if !de.IsDir() { // (a link the agent left isn't followed)
			continue
		}
		if fi, err := os.Lstat(filepath.Join(dir, ".git")); err != nil || !fi.IsDir() {
			continue
		}
		if err := os.MkdirAll(aside, 0o700); err != nil {
			return nil, err
		}
		if err := chatOwns(threadOwner(work), aside); err != nil { // (the check below runs as the chat's user, and reads it)
			return nil, err
		}
		name := de.Name()
		if _, err := os.Lstat(filepath.Join(aside, name)); err == nil { // (set aside before, without a marker)
			name = fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
		}
		if err := os.Rename(dir, filepath.Join(aside, name)); err != nil {
			return nil, err
		}
		moved = append(moved, name)
	}
	dirty := unsavedCheckouts(aside, moved, image, threadOwner(work)) // (they're the chat's files)
	return dirty, os.WriteFile(done, []byte(strings.Join(dirty, "\n")), 0o600)
}

// unsavedCheckouts lists the checkouts under dir with work that would be lost: changes not
// committed, or commits not on its published branch (origin/<branch>). One git can't look at
// counts too. Git runs in a throwaway container with no network that sees them read-only:
// they're agent-written.
func unsavedCheckouts(dir string, names []string, image string, o Owner) []string {
	if image == "" || len(names) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := docker(ctx, append([]string{"run", "--rm", "--pull=never", "--network", "none",
		"--user", o.RunAs(), "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--label", "switchboard=1", "-e", "HOME=/tmp", "-v", dir + ":/x:ro", image, "sh", "-c", unsavedScript, "sh"}, names...)...)
	if err != nil {
		log.Printf("looking at checkouts set aside in %s: %v", dir, err)
		return names // (can't tell: say so for all of them)
	}
	return strings.Fields(out)
}

// (the checkouts' own config is the agent's: checkoutGit keeps it from running anything)
const unsavedScript = checkoutGit + `
for c in "$@"; do
  cd "/x/$c" 2>/dev/null || { echo "$c"; continue; }
  neutralize
  out=$(G status --porcelain --ignore-submodules=all 2>/dev/null) || { echo "$c"; continue; }
  [ -z "$(submodules)" ] || { echo "$c"; continue; } # (not looked into: see checkoutGit)
  [ -n "$out" ] && { echo "$c"; continue; }
  b=$(G symbolic-ref -q --short HEAD 2>/dev/null) || { echo "$c"; continue; }
  G rev-parse -q --verify HEAD >/dev/null 2>&1 || continue
  G merge-base --is-ancestor HEAD "refs/remotes/origin/$b" 2>/dev/null || echo "$c"
done; true`

// The parts of a chat's start Switchboard times itself, until the runner reports "ready".
var (
	prepareTook sync.Map // thread id -> time.Duration: refreshing the project's repositories
	startSpans  sync.Map // thread id -> startSpan: the last start, until its "ready" arrives
)

type startSpan struct {
	server, prepare time.Duration
	warm            bool // ahead of any message (WarmUp): nobody waited for it
}

// withStartSpan adds Switchboard's part of the start to the runner's "ready" event:
// server_ms (from the start to the container running, the repositories' refresh included)
// and prepare_ms (that refresh). A ready without a start of this server's (one that came
// after the server restarted) is passed on as it is. show is false for a warm start's: an
// untouched chat keeps its welcome, and opening a project doesn't add a line each time.
func withStartSpan(threadID string, payload json.RawMessage) (out json.RawMessage, show bool) {
	v, ok := startSpans.LoadAndDelete(threadID)
	if !ok {
		return payload, true
	}
	s := v.(startSpan)
	if s.warm {
		return payload, false
	}
	var m map[string]any
	if json.Unmarshal(payload, &m) != nil || m == nil {
		return payload, true
	}
	m["server_ms"] = s.server.Milliseconds()
	m["prepare_ms"] = s.prepare.Milliseconds()
	b, err := json.Marshal(m)
	if err != nil {
		return payload, true
	}
	return b, true
}

// startContainer starts a chat's container on the machine it was placed on.
func (e *Engine) startContainer(ctx context.Context, threadID string, warm bool) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return err
	}
	// A model never tested is tested now; its chats are text-only until then. The test may
	// end while the chat starts, after its config was made: then it is made again.
	if m, _ := e.st.Model(t.ModelID); m != nil && m.Untested {
		e.testIfUntested(m)
		defer func() {
			if err == nil {
				e.configIfTested(t, p, m)
			}
		}()
	}
	if ctx.Err() != nil { // (given up before it began: a Stop's "stopped" stays)
		return context.Cause(ctx)
	}
	began := time.Now()
	prepareTook.Delete(t.ID)
	startSpans.Delete(t.ID)
	defer func() { // Switchboard's part of the start, added to the runner's "ready" line
		var prep time.Duration
		if v, ok := prepareTook.LoadAndDelete(t.ID); ok {
			prep = v.(time.Duration)
		}
		if err == nil {
			startSpans.Store(t.ID, startSpan{server: time.Since(began), prepare: prep, warm: warm})
		}
	}()
	if !warm {
		e.setStatus(t, "starting")
		e.placedStart(t)
		ctx = WithStartPhase(ctx, func(phase string, edit func(*StartPhase)) { e.setStartPhase(t.ID, phase, edit) })
		defer func() {
			if err == nil { // the container is up: the agent starts in it (until its hello: ctl.go)
				e.setStartPhase(t.ID, PhaseAgent, nil)
			}
		}()
	}
	ReportPhase(ctx, PhaseImage, nil)
	// a repository the policy doesn't allow (any more) stops every chat of the project
	if err := e.CheckProjectRepos(ctx, p); err != nil {
		return err
	}
	spec, err := e.chatSpec(ctx, t, p)
	if err != nil {
		return err
	}
	spec.Fresh = e.st.Setting("fresh:"+t.ID) == "1"
	if t.MachineID != "" && t.MachineID != store.LocalMachine {
		key := e.requestKey(spec.Image)         // (what the machine builds: the start's Image)
		if e.machineSharesImages(t.MachineID) { // the base image from here; the chat's image built there on it
			if err := e.shareBase(ctx, spec); err != nil {
				return err
			}
		} else {
			spec.ImageID = e.specMark(spec)
		}
		spec.ImageID = withClaudeMark(spec.ImageID, spec.Claude)
		res, err := e.startRemote(ctx, t, p, spec)
		e.endStartAttempt(t.ID, err) // (the machine flushed its build log before answering: the start's attempt ends here either way)
		if err != nil {
			return err
		}
		if !spec.Lean {
			e.settleStartBuild(p, key, t.MachineID, res) // (a project no machine was online to build is built by its first chat)
		}
		label := spec.ImageID
		if res != nil && res.ImageID != "" { // (the label it got: without Claude Code's mark when the machine couldn't have it)
			label = res.ImageID
		}
		e.noteClaudeStart(t.MachineID, label, spec.Claude)
		e.renewedRunner(t.ID, label)
		return e.st.SetSetting("fresh:"+t.ID, "")
	}
	image, err := e.chatImage(ctx, t, p)
	if err != nil {
		return err
	}
	spec.ImageID = withClaudeMark(e.cachedImageID(image), spec.Claude)
	ReportPhase(ctx, PhaseRepos, nil)
	_, claimed, err := e.claimProject(ctx, p, t.ID)
	if err != nil {
		return err
	}
	defer claimed() // (its container is made by then)
	if err := e.prepareProject(ctx, t, p); err != nil {
		return err
	}
	ReportPhase(ctx, PhaseWorkspace, nil)
	td := e.threadDir(t.ID)
	paths := ChatPaths{Work: filepath.Join(td, "work"), Home: filepath.Join(td, "home"), Cfg: e.cfgDir(t.ID), Sock: e.sockDir(t.ID),
		Runner: e.cfg.RunnerDir, Memory: e.memoryDir(p.ID), Repos: e.reposDir(p.ID), Upstream: e.upstreamDir(p.ID),
		Secrets: filepath.Join(e.cfg.RunDir, "s", t.ID), EnvFile: filepath.Join(e.cfg.RunDir, "s", t.ID+".env"),
		Skills: e.skillsLiveDir(p.ID)}
	if err := e.exportSkillsHere(p.ID); err != nil {
		log.Printf("skills of %s for chats: %v", p.ID, err)
	}
	if !spec.Lean {
		paths.Cache = filepath.Join(e.projectDir(p.ID), "cache")
	}
	paths.Cleaner = e.images.BaseTag()
	paths.Owner = projectOwner(e.reposDir(p.ID))
	if e.vms != nil && dockerOn(p) && !spec.Lean {
		paths.Docker = e.vms.PubDir()
	}
	if e.devs != nil && spec.Android {
		paths.Android = e.devs.PubDir()
	}
	if e.webs != nil && spec.Browser != nil {
		if paths.Browser, err = e.webs.ShareDir(t.ID, chatweb.Owner(paths.owner())); err != nil {
			log.Printf("chat %s: the browser's files: %v", t.ID, err) // (the browser runs; its downloads stay in it)
			paths.Browser = ""
		}
	}
	wantClaude := spec.Claude // (MountClaude turns it off when the download failed: noteClaudeStart below)
	if err := MountClaude(ctx, e.claude, spec, &paths); err != nil {
		// (its old container goes, as on a machine: left running, its runner would ask for this
		// start again at every poll, failing each time)
		_ = removeChatContainer(ctx, t.ID, e.hostLabel(), paths.Work)
		return err
	}
	if paths.Identity, err = HostIdentity(e.cfg.DataDir); err != nil {
		return err
	}
	// This server's container only (containers.go), and before the chat's files are made: a
	// container still running could otherwise change the home's mount points in between
	// (mountcheck.go).
	if err := removeChatContainer(ctx, t.ID, e.hostLabel(), paths.Work); err != nil {
		return err
	}
	if err := writeChatFiles(spec, paths); err != nil {
		return err
	}
	defer os.Remove(paths.EnvFile)
	if _, err := e.startRuntime(t.ID); err != nil {
		return err
	}
	if err := ownSockets(paths.Sock, paths.owner()); err != nil { // (a running chat's were its old container's)
		return err
	}
	_ = e.st.RequeueMail(t.ID) // anything handed to a previous runner was not confirmed
	want, err := ChatMountWants(spec, paths)
	if err != nil {
		return err
	}
	paths.Slice = ChatSlice(ctx)
	paths.Container = chatContainerName(ctx, t.ID, e.hostLabel()) // (a name another server's doesn't have)
	if _, err := docker(ctx, containerArgs(spec, paths, e.hostLabel(), image, paths.owner().UID, paths.owner().GID)...); err != nil {
		return err
	}
	if err := VerifyChatMounts(ctx, paths.Container, want); err != nil {
		return err
	}
	e.noteClaudeStart(store.LocalMachine, spec.ImageID, wantClaude)
	e.renewedRunner(t.ID, spec.ImageID)
	e.Emit(p.ID, t.ID, "container", map[string]string{"state": "started", "image": image}, false)
	return e.st.SetSetting("fresh:"+t.ID, "")
}

// chatImage is the image a chat runs on here: its project's (built first if needed), or the
// plain base image for a lean chat, which never waits for a project build.
func (e *Engine) chatImage(ctx context.Context, t *store.Thread, p *store.Project) (string, error) {
	if leanChat(t) {
		tag, _, err := e.EnsureBaseImage(ctx, func(string) {})
		return tag, err
	}
	return e.EnsureProjectImage(ctx, p.ID, false, t.ID)
}

// prepareProject readies what a chat's container mounts from its project: the repositories
// (mirrors, upstream copies fetched fresh so new chats start from the latest commits, and the
// project's base for the orchestrator's helpers) and memory. A lean chat mounts memory only.
func (e *Engine) prepareProject(ctx context.Context, t *store.Thread, p *store.Project) error {
	start := time.Now()
	defer func() { // (startup's slow part, when it is: the remotes' answers)
		d := time.Since(start)
		prepareTook.Store(t.ID, d) // (the chat's "ready" line)
		if d > 3*time.Second {
			log.Printf("chat %s: preparing the project's repositories took %v", t.ID, d.Round(10*time.Millisecond))
		}
	}()
	if leanChat(t) {
		e.goLean(ctx, t, p) // (once: an orchestrator from before hands over its branch)
	} else {
		if err := e.ensureMirrors(ctx, p); err != nil {
			return err
		}
		e.refreshUpstream(ctx, p, t.ID)
		e.warnMissingBranch(p, t.ID)
		if e.parentBranch(t) == mainBranch {
			// (sb/main on the branch's newest commit, unless it holds accepted work)
			e.followBase(ctx, p)
			if err := e.ensureBase(ctx, p); err != nil { // (without it, the default branch's head)
				log.Printf("chat %s: %v", t.ID, err)
			}
		}
		e.guardRefs(ctx, p) // (what another chat changed behind Switchboard's back goes back)
	}
	if err := e.ensureMemory(p.ID); err != nil {
		return err
	}
	return chatReadsTree(e.memoryDir(p.ID))
}

// StopContainer removes a chat's container. Workspace, home and history are kept.
func (e *Engine) StopContainer(threadID string) {
	if t, err := e.st.Thread(threadID); err == nil && isConsult(t) { // it has no container: it ends (consult.go)
		if openConsult(t) {
			e.endConsult(threadID, outcomeCancelled, "it was stopped")
		}
		e.dropRuntime(threadID)
		return
	}
	e.endHostedConsults(threadID, "the container it ran in was stopped", true) // (the consults running in it go with it)
	if rt := e.liveRuntime(threadID); rt != nil && rt.machine != store.LocalMachine {
		e.stopOnMachine(rt.machine, threadID)
	} else {
		_ = removeChatContainer(context.Background(), threadID, e.hostLabel(), filepath.Join(e.threadDir(threadID), "work"))
		if e.vms != nil { // its Docker stops with it, its disk kept (resources.go)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			e.vms.Detach(ctx, threadID, chatvm.ByChat)
			cancel()
		}
		if e.devs != nil { // its Android device too (devices.go)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			e.devs.Detach(ctx, threadID, chatdev.ByChat)
			cancel()
		}
		if e.webs != nil { // and its browser (browser.go)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			e.webs.Detach(ctx, threadID, chatweb.ByChat)
			cancel()
		}
	}
	e.dropRuntime(threadID)
	_ = e.st.RequeueMail(threadID)
	e.st.EndGrant(threadID)
	_ = os.RemoveAll(filepath.Join(e.cfg.RunDir, "s", threadID))
}

// hostLabel marks this control plane's chat containers: another control plane or a machine
// agent may share the Docker (a test instance, a simulated machine).
func (e *Engine) hostLabel() string { return store.LocalMachine + "@" + e.instance }

// runningContainers lists the chat containers this control plane runs.
func (e *Engine) runningContainers(ctx context.Context) (map[string]bool, error) {
	return runningChats(ctx, e.hostLabel(), e.cfg.DataDir)
}

// runningChats lists the chat containers a host (a control plane, or a machine agent) runs;
// containers carry their host in a label. One from before hosts labelled them per instance
// counts as the host's only when it mounts its chat's workspace in dataDir (hostChats).
func runningChats(ctx context.Context, host, dataDir string) (map[string]bool, error) {
	boxes, err := hostChats(ctx, host, dataDir, false)
	if err != nil {
		return nil, err
	}
	running := map[string]bool{}
	for _, b := range boxes {
		running[b.Thread] = true
	}
	return running, nil
}

// Restore re-attaches sockets for containers that survived a daemon restart.
func (e *Engine) Restore() { e.restore(false) }

// restore; again: docker wasn't up the first time, and the server serves meanwhile: a chat
// started since (a runtime, or a start under way) is left to its start.
func (e *Engine) restore(again bool) {
	e.expireOrphanedPermissions()
	running, old, images, err := e.localChats(context.Background())
	if err != nil { // (docker isn't up yet at boot: try again, or chats stay "running" with nothing behind them)
		log.Printf("restore: %v (trying again in 10s)", err)
		e.goBG(func() {
			select {
			case <-e.bgCtx.Done():
			case <-time.After(10 * time.Second):
				e.restore(true)
			}
		})
		return
	}
	e.removeStrayContainers()
	threads, _ := e.st.Threads("")
	defer e.restoreConsults(threads) // (after their hosts: consult.go)
	for _, t := range threads {
		if isConsult(&t) {
			continue
		}
		if again && (e.liveRuntime(t.ID) != nil || !e.startFree(t.ID)) {
			continue
		}
		live := t.Status == "running" || t.Status == "starting" || t.Status == "idle"
		if t.MachineID != "" && t.MachineID != store.LocalMachine {
			// its machine reports it when it next polls (Reconcile gives it a while)
			if _, err := e.st.Machine(t.MachineID); err == nil && live {
				if rt, err := e.runtimeOn(t.ID, t.MachineID); err == nil {
					rt.setLastWork(time.UnixMilli(t.Updated)) // its last activity, near enough (warmChats)
					// A message its runner was being handed went with this process's calls. (If
					// the runner got it just before, it runs twice: better than never.)
					_ = e.st.RequeueMail(t.ID)
					continue
				}
			}
			if live { // (its machine is gone)
				midTurn := t.Status == "running" || t.Status == "starting"
				_ = e.st.RequeueMail(t.ID)
				e.setStatus(&t, "stopped")
				if midTurn {
					e.diedMidTurn(&t, false)
				}
			}
			continue
		}
		if running[t.ID] {
			if rt, err := e.runtime(t.ID); err != nil {
				log.Printf("restore %s: %v", t.ID, err)
			} else {
				rt.setLastWork(time.UnixMilli(t.Updated)) // its last activity, near enough (warmChats)
				rt.setOldRunner(old[t.ID])                // (restarted when it is next given work: runnerrenew.go)
				rt.setImage(images[t.ID])                 // (and one on an older image: staleImage)
			}
		} else if live {
			midTurn := t.Status == "running" || t.Status == "starting" // (an idle one died with nothing under way)
			_ = e.st.RequeueMail(t.ID)
			e.setStatus(&t, "stopped")
			if midTurn {
				e.diedMidTurn(&t, false) // (not woken at start: no burst of starts; the stranded sweep starts it a tick later)
			}
		}
	}
}

// Reconcile runs forever: notices dead containers and stops idle ones.
func (e *Engine) Reconcile(ctx context.Context, idleStop time.Duration) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if n == 0 {
			e.resumePreviews() // (documents' previews a restart stopped: previews.go)
		}
		e.sweepStranded()     // (before docker is asked: it needs only the database)
		e.sweepModelWaits()   // (chats waiting for a model that couldn't be reached: modelwait.go)
		e.opExpireProposals() // (Operator's proposals past their 24 hours: operatorproposals.go)
		e.sweepHeld()
		e.sweepFreeSlots()
		if n%20 == 0 { // every 5 minutes: todo lists the records contradict (todocheck.go)
			e.sweepTodos()
		}
		if n%8 == 0 { // every 2 minutes: how the open pull requests stand (pulls.go)
			e.watchPulls()
		}
		if n%4 == 0 {
			e.goBG(func() { e.keepPlanFresh(ctx) })
		}
		if n%240 == 0 { // every hour: images no project needs any more, caches grown too big
			e.opPruneEvents() // (and Operator's old events of no conversation: operator.go)
			e.sweepImages()
			e.goBG(e.sweepCaches)
		}
		if n%40 == 0 { // every 10 minutes: finished chats give their disk back, everywhere
			e.sweepFinished()
			e.sweepUploads()
			e.goBG(e.sweepBases) // (up to minutes a project: not in the way of noticing dead chats)
			e.goBG(func() {      // (removed repos' mirrors a running chat held: repocleanup.go)
				sweepCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				defer cancel()
				e.SweepRemovedRepos(sweepCtx)
			})
			e.machineConns.Range(func(k, _ any) bool {
				if id := k.(string); id != store.LocalMachine && e.machineOnline(id) {
					e.machineGC(id)
				}
				return true
			})
		}
		running, err := e.runningContainers(ctx)
		if err != nil {
			continue
		}
		e.sweepGuests(running) // (consults whose container stopped, whose runner went quiet or that sat idle: consult.go)
		e.mu.Lock()
		rts := make(map[string]*threadRT, len(e.rts))
		for id, rt := range e.rts {
			rts[id] = rt
		}
		e.mu.Unlock()
		removing, warm := map[string]bool{}, e.warmChats(rts)
		for id, rt := range rts {
			up, stopAfter := running[id], idleStop
			if warm[id] {
				stopAfter = max(idleStop, warmIdleStop)
			}
			if rt.machine != store.LocalMachine {
				// a machine reports its containers when it polls; one that's gone quiet has
				// lost them as far as its chats are concerned (they're taken back if it returns)
				up = e.conn(rt.machine).isRunning(id)
				if !up && e.machineHold(rt) {
					continue // started there, this control plane just restarted, or the machine is within its grace: nothing about the chat changes
				}
				if _, seen := removing[rt.machine]; !seen {
					removing[rt.machine] = e.removing(rt.machine)
				}
				if removing[rt.machine] {
					stopAfter = 0 // leaving the pool: idle chats stop now
				}
			}
			e.reconcileOne(ctx, id, rt, up, stopAfter)
		}
		e.reapMachines()
		e.machineConns.Range(func(_, v any) bool { // a machine went quiet: the apps show it
			c := v.(*machineConn)
			on := c.available()
			c.mu.Lock()
			flipped := on != c.shown
			c.shown = on
			c.mu.Unlock()
			if c.expireOutdated(time.Now()) { // an outdated machine gone quiet: offline again
				flipped = true
			}
			if flipped {
				e.machinesChanged()
			}
			return true
		})
	}
}

// A lean chat (a project's orchestrator) stays up unused for warmIdleStop, so the user's
// next message doesn't wait for its agent to start; an idle one holds about 600 MB, so only
// the warmKeep most recently used stay warm.
const (
	warmIdleStop = 2 * time.Hour
	warmKeep     = 3
)

// overIdleStop: a done or stopped chat's container stops after this long without work.
const overIdleStop = 2 * time.Minute

// warmChats are the chats kept up past the idle stop: lean ones started lean (one from before
// stops as usual, to come back lean), on a machine that takes chats, the warmKeep most
// recently used.
func (e *Engine) warmChats(rts map[string]*threadRT) map[string]bool {
	ms, _ := e.st.Machines()
	active := map[string]bool{}
	for _, m := range ms {
		active[m.ID] = m.State == "active" && !e.removing(m.ID)
	}
	type chat struct {
		id   string
		last time.Time
	}
	var lean []chat
	for id, rt := range rts {
		if !active[rt.machine] || e.st.Setting("lean:"+id) != "1" {
			continue
		}
		rt.mu.Lock()
		lean = append(lean, chat{id, rt.lastWork})
		rt.mu.Unlock()
	}
	slices.SortFunc(lean, func(a, b chat) int { return b.last.Compare(a.last) })
	warm := map[string]bool{}
	for _, c := range lean[:min(len(lean), warmKeep)] {
		warm[c.id] = true
	}
	return warm
}

func (e *Engine) reconcileOne(ctx context.Context, id string, rt *threadRT, running bool, idleStop time.Duration) {
	if !rt.startMu.TryLock() { // a start is in progress; look again next tick
		return
	}
	defer rt.startMu.Unlock()
	t, err := e.st.Thread(id)
	if err != nil {
		return
	}
	if !running {
		if rt.machine == store.LocalMachine {
			if up, err := e.localHostUp(id); err != nil || up {
				return // started since the tick's look (that look can be seconds old), or Docker can't tell now
			}
		}
		// the consults running in it go with it (one on a machine gone quiet waits for it: sweepGuests)
		if rt.machine == store.LocalMachine || e.conn(rt.machine).online() {
			e.goBG(func() { e.endHostedConsults(id, "the container it ran in stopped", true) })
		}
		midTurn := t.Status == "running" || t.Status == "starting"
		exited := map[string]string{"state": "exited"}
		work := filepath.Join(e.threadDir(id), "work")
		if rt.machine == store.LocalMachine { // why it ended, before its container goes (the server's log keeps its last lines)
			if code, oom, tail, ok := chatExit(ctx, id, e.hostLabel(), work); ok {
				exited["exit_code"], exited["oom"] = code, strconv.FormatBool(oom)
				log.Printf("chat %s: its container exited (code %s, out of memory: %v); its last lines:\n%s", id, code, oom, tail)
			}
		}
		if midTurn || t.Status == "idle" {
			e.Emit(t.ProjectID, t.ID, "container", exited, false)
			e.setStatus(t, "stopped")
		}
		if rt.machine == store.LocalMachine { // its exited container goes (a machine removes its own): its writable layer held disk until the next start
			_ = removeChatContainer(ctx, id, e.hostLabel(), work)
		}
		if rt.machine == store.LocalMachine && e.vms != nil { // its Docker stops with it, as with a chat that was stopped (resources.go)
			// (its socket goes now; the VM stops unless the chat, started again by a message
			// that came meanwhile, serves it by then)
			e.vms.Unserve(id)
			e.goBG(func() {
				vctx, cancel := context.WithTimeout(e.bgCtx, 30*time.Second)
				defer cancel()
				_ = e.vms.StopUnserved(vctx, id, chatvm.ByChat)
			})
		}
		e.dropRuntime(id)
		if midTurn && rt.machine != store.LocalMachine {
			// taken as gone while its machine was away: remembered until the machine reports
			// it running again, so its status comes back as it was (machines.go)
			e.midTurnDropped.Store(id, e.conn(rt.machine).currentBoot())
		}
		_ = e.st.RequeueMail(id)
		if midTurn {
			e.diedMidTurn(t, true)
		}
		return
	}
	rt.mu.Lock()
	idleFor, busy, working := time.Since(rt.lastWork), rt.busy, time.Now().Before(rt.working)
	rt.mu.Unlock()
	pending, _ := e.st.PendingMail(id)
	if busy || working || pending > 0 { // (working: a render that outlives its turn, ctl POST /working)
		return
	}
	if e.browserHeld(id) { // (a user in control of its browser: its container isn't idled under it)
		return
	}
	// (a stopped coordinator may be warmed up for the user's next message: WarmUp)
	soon := t.Status == "done" || t.Status == "stopped" && !leanChat(t)
	if (soon && idleFor > overIdleStop) || idleFor > idleStop {
		if len(e.hostedConsults(id)) > 0 { // (consult agents work in it: consult.go)
			return
		}
		e.StopContainer(id)
		e.Emit(t.ProjectID, t.ID, "container", map[string]string{"state": "paused", "reason": "idle"}, false)
		if t.Status != "done" && t.Status != "error" { // (an error stays one, and a chat waiting for its model waits on: modelwait.go)
			e.setStatus(t, "stopped")
		}
	}
}

// ---------- user-facing operations ----------

// NewChat is a chat to start: its kind ("" a chat), title and model ("" the project's), and
// the user's first message, if any.
type NewChat struct {
	Kind, Title, ModelID, Text string
	Grant                      store.Grant
	Mentions                   []Mention
}

// CreateChat starts a chat in a project. Nothing is made when its first message can't be sent.
func (e *Engine) CreateChat(projectID string, n NewChat) (*store.Thread, error) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return nil, err
	}
	t := &store.Thread{ProjectID: p.ID, Kind: cmp.Or(n.Kind, "chat"), Title: n.Title, ModelID: cmp.Or(n.ModelID, p.DefaultModel)}
	if t.Kind != "chat" && t.Kind != "orchestrator" {
		return nil, fmt.Errorf("kind must be chat or orchestrator")
	}
	if _, err := e.st.Model(t.ModelID); err != nil {
		return nil, fmt.Errorf("pick a model (add a provider first): %q is unknown", t.ModelID)
	}
	if t.Title == "" {
		t.Title = map[string]string{"orchestrator": "Orchestrator", "chat": "New chat"}[t.Kind]
	}
	// (one that mentions a model starts on it, and mentions without a token have the server
	// write it into the text)
	switchTo, first, err := e.CheckMentions(t, n.Text, n.Mentions)
	if err != nil {
		return nil, err
	}
	if switchTo != "" {
		t.ModelID = switchTo
	}
	if err := e.st.CreateThread(t); err != nil {
		return nil, err
	}
	e.Emit(p.ID, t.ID, "thread", t, false)
	if strings.TrimSpace(first) != "" {
		if err := e.PostUserMessageWith(t.ID, n.Text, n.Grant, nil, n.Mentions); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// PostUserMessage appends the user's message and wakes (or starts) the chat. grant is the
// permission the message itself gives (e.g. "push it and open a PR"); attachments are files
// uploaded with UploadAttachment.
func (e *Engine) PostUserMessage(threadID, text string, grant store.Grant, attachments []store.Attachment) error {
	return e.PostUserMessageWith(threadID, text, grant, attachments, nil)
}

// PostUserMessageWith is PostUserMessage with the models the message mentions (mentions.go):
// everything is checked first; in a chat other than the coordinator the message then asks a
// consult agent on the mentioned model (consult.go).
func (e *Engine) PostUserMessageWith(threadID, text string, grant store.Grant, attachments []store.Attachment, mentions []Mention) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	atts, err := e.resolveAttachments(t.ID, attachments)
	if err != nil {
		return err
	}
	if t.Consult == consultEnded { // (a read-only archive: nothing reopens it)
		return errConsultEnded
	}
	plan, err := e.planMentions(t, text, mentions)
	if err != nil {
		return err
	}
	text = plan.text
	if strings.TrimSpace(text) == "" && len(atts) == 0 {
		return fmt.Errorf("empty message")
	}
	form := mentionNamed
	if leanChat(t) {
		form = mentionCoordinator
	} else if plan.switchTo != "" && plan.switchTo != t.ModelID { // anywhere but the coordinator, @model asks a consult agent (consult.go; its own model is only named)
		return e.askConsult(t, plan, grant, atts)
	}
	// what the agent reads: mentions rewritten, then "/name …" runs a skill (the agent gets
	// the message with the skill's instructions, expanded here, so every app and swbctl get
	// it), and the artifacts it links are named for it to read; the transcript keeps it as typed.
	said := rewriteMentions(text, plan.snaps, form)
	body, skill := e.expandSlash(t.ProjectID, said)
	if leanChat(t) && len(plan.snaps) > 0 {
		body += "\n\n" + mentionHint
	}
	body = e.withArtifactRefs(t.ProjectID, body, text) // the artifacts it links, to read (artifacts.go)
	payload := map[string]any{"text": text, "grant": grant}
	if len(atts) > 0 {
		payload["attachments"] = atts
	}
	if skill != "" {
		payload["skill"] = skill
	}
	if len(plan.snaps) > 0 {
		payload["mentions"] = plan.snaps
	}
	m := &store.Mail{ThreadID: t.ID, FromThread: "user", Kind: "user", Body: body, Grant: grant, Attachments: atts}
	if leanChat(t) { // (the turn it starts gives them to a spawn_agent without `model`: spawnguard.go)
		for _, s := range plan.snaps {
			m.Mentions = append(m.Mentions, s.ModelID)
		}
	}
	if err := e.putUserMail(t, payload, m); err != nil {
		return err
	}
	if len(atts) > 0 {
		shas := make([]string, len(atts))
		for i, a := range atts {
			shas[i] = a.SHA
		}
		if err := e.st.MarkSent(t.ID, shas); err != nil {
			return err
		}
		e.recheckPreviews(sentPreviews(atts))
	}
	e.wakeForUser(t)
	e.relayToCoordinator(t, said, len(atts))
	return nil
}

// fromOperator is who Operator's messages are from: the mail's sender, and the `via` of the
// events the apps show them by.
const fromOperator = "operator"

// postOperatorMessage sends a chat a message Operator wrote and the user approved on its card.
// The apps show it as a user_message event marked `via`; the agent reads it as Operator's
// (operatorMessage), so its turn is never the user's own. grant: the push or pull request
// permission the card showed; files: those of the conversation it passes on.
func (e *Engine) postOperatorMessage(threadID, text string, grant store.Grant, files []opCardFile) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	switch {
	case t.Consult == consultEnded:
		return errConsultEnded
	case strings.TrimSpace(text) == "":
		return fmt.Errorf("empty message")
	}
	grant = store.Grant{Push: grant.Push || grant.PR, PR: grant.PR}
	atts, err := e.opGrantFiles(t.ID, files)
	if err != nil {
		return err
	}
	m := &store.Mail{ThreadID: t.ID, FromThread: fromOperator, Kind: store.OperatorMail, Body: e.withArtifactRefs(t.ProjectID, text, text), Grant: grant, Attachments: atts}
	payload := map[string]any{"text": text, "grant": grant, "via": fromOperator}
	if len(atts) > 0 {
		payload["attachments"] = atts
	}
	if err := e.putUserMail(t, payload, m); err != nil {
		return err
	}
	e.recheckPreviews(sentPreviews(atts))
	e.wakeForUser(t)
	said := text
	if len(said) > maxRelay {
		said = strings.ToValidUTF8(said[:maxRelay], "") + "… (cut: the agent has all of it)"
	}
	e.relayMail(t, store.NoteMail, fmt.Sprintf("[Switchboard] Operator sent this to your agent %s, approved by the user. That agent has it and acts on it; this is for your information:\n<operator-message>\n%s\n</operator-message>",
		e.agentLabel(t.ID), agentFrames.Replace(said)))
	return nil
}

// wakeForUser brings a chat back for the user's message: out of a stopped, done or failed
// state and out of the archive, and woken (or started).
func (e *Engine) wakeForUser(t *store.Thread) {
	if t.Status == "stopped" || t.Status == "done" || t.Status == "error" {
		e.setStatus(t, "idle")
	}
	_ = e.SetArchived(t.ID, false)
	e.wake(t.ID)
}

// relayToCoordinator keeps the chat that runs a helper's work in the loop when the user talks
// to the helper directly: it gets the user's words (never a grant, and its turn isn't the
// user's) with its next turn, so it knows what changed when it plans or answers. It isn't
// woken for them: the helper the user told acts on them, saves their decisions to memory
// (that turn is the user's) and messages its coordinator itself when it needs something from
// it. Nothing but wording keeps the coordinator from starting an agent for them too: the copy
// says who has the request (askConsult's names the consult agent), and so does the state note.
// maxRelay: a relay's length (the agent has the message whole); maxWaitingRelays: how many
// wait for the coordinator's next turn at most.
const (
	maxRelay         = 4000
	maxWaitingRelays = 10
)

func (e *Engine) relayToCoordinator(t *store.Thread, text string, files int, notes ...string) {
	body := text
	if len(body) > maxRelay { // (context for the coordinator, not the request: the agent has it whole)
		body = strings.ToValidUTF8(body[:maxRelay], "") + "… (cut: the agent has all of it)"
	}
	if files > 0 {
		body = strings.TrimSpace(body + fmt.Sprintf("\n\n(with %d attached file(s), which went to that agent)", files))
	}
	for _, n := range notes { // (Switchboard's own lines: after the cut, so a long message never loses them)
		body += "\n\n" + n
	}
	e.relayMail(t, store.RelayMail, body)
}

// relayMail puts mail from a helper's chat in the chat that runs its work, its top-level
// ancestor (the project's main chat for its helpers, the user's own chat for that chat's),
// where it waits for that chat's next turn (kind is store.RelayMail, the user's words, or
// store.NoteMail, a summary such as a code review's: neither starts a turn). A helper of a
// helper relays to the same top-level chat, and one whose chain of parents is broken to none.
func (e *Engine) relayMail(t *store.Thread, kind, body string) {
	if t.ParentID == "" {
		return
	}
	c := t
	for i := 0; c.ParentID != ""; i++ {
		p, err := e.st.Thread(c.ParentID)
		if err != nil || i >= 10 || p.ProjectID != t.ProjectID {
			return
		}
		c = p
	}
	if c.Kind == "sub" { // (a helper without a parent runs nobody's work)
		return
	}
	if err := e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: t.ID, Kind: kind, Body: body}); err != nil {
		log.Printf("relay to %s: %v", c.ID, err)
	}
	if kind == store.RelayMail { // (only the newest wait: the agents have the rest, and act on it)
		_ = e.st.KeepNewestWaiting(c.ID, store.RelayMail, maxWaitingRelays)
	}
}

// startFree: no start (or workspace check) of the chat is under way: nothing holds its start lock.
func (e *Engine) startFree(id string) bool {
	l := e.lock("start:" + id)
	if !l.TryLock() {
		return false
	}
	l.Unlock()
	return true
}

// wake signals a live runtime and starts the container if needed.
func (e *Engine) wake(threadID string) {
	if rt := e.liveRuntime(threadID); rt != nil {
		rt.signal()
	}
	e.goBG(func() { e.ensureRunning(threadID) })
}

// Stop interrupts a chat (and optionally all its descendants) and drops what the user queued
// for it (StopMail).
func (e *Engine) Stop(threadID string, tree bool) error { return e.stop(threadID, tree, "") }

// stop is Stop; by: "" the user's (or Switchboard's), else the chat that started it
// (stop_agent: spawnguard.go), which keeps what the user queued for it, and says who stopped it.
func (e *Engine) stop(threadID string, tree bool, by string) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	if isConsult(t) { // a consult agent stopped is ended (consult.go)
		if openConsult(t) {
			why := "the user stopped it"
			if by != "" {
				why = "its chat was stopped by " + e.agentLabel(by)
			}
			e.endConsult(t.ID, outcomeCancelled, why)
		}
		return nil
	}
	_ = e.stopMail(t, by != "") // (its agents' reports and messages stay, for its next turn)
	e.starts.giveUp(t.ID)       // (a start under way: the user stopped it)
	e.endWait(t.ID, false)      // (no longer waiting for its model: modelwait.go; "stopped" follows)
	e.st.EndGrant(t.ID)
	e.denyPermissions(t.ID)
	e.declineMcpApprovals(t.ID) // its connected-tool calls waiting for the user (mcp.go)
	closes := e.stoppableQuestions(t.ID)
	if tree {
		closes = e.openQuestionsFor(t.ID) // (its agents' go too)
	}
	asking := !working(t) && !e.busy(t.ID) && len(closes) > 0
	e.closeOpenQuestions(t.ID, closedByStop) // its questions to the user (askclose.go)
	if rt := e.liveRuntime(t.ID); rt != nil {
		rt.push(Command{Type: "cancel"})
		if !leanChat(t) { // (its container waits overIdleStop for a next message)
			rt.setLastWork(time.Now())
		}
	}
	if t.Status == "stopped" { // (no change of status, but its waiting messages went: the apps hear the count)
		e.emitStatus(t)
	} else {
		e.setStatus(t, "stopped")
	}
	e.dropTimers(t.ID)          // (after "stopped": a set_timer still in flight is refused. A stop by the user takes what the chat waited for; an idle pause keeps them)
	e.stopDeviceWithChat(t.ID)  // (its Android device stops at once, its disk kept: devicequiet.go)
	e.stopBrowserWithChat(t.ID) // (its browser too, its profile kept: browser.go)
	if tree {
		kids, _ := e.st.Children(t.ID)
		for _, k := range kids {
			_ = e.stop(k.ID, true, by)
		}
	}
	if asking { // (its question may be all that kept it after its merge)
		if t, err := e.st.Thread(t.ID); err == nil {
			e.finishHeld(t)
		}
	}
	return nil
}

// stopMail: what a Stop keeps of a chat's waiting messages, as notes for its next turn: what
// its agents sent (reports, messages: framed as before) and Switchboard's news about them
// (from no chat: tellParent, pull requests, a container that exited), and a model switch's
// handoff brief. What the user queued goes, and so do Switchboard's nudges to carry on (a
// timer, a todo or rate-limit continue, a free slot, an automation's task): the user stopped
// that. keepUser: what the user queued stays too (its coordinator stopped it, not the user).
func (e *Engine) stopMail(t *store.Thread, keepUser bool) error {
	ms, err := e.st.WaitingMail(t.ID)
	if err != nil || len(ms) == 0 {
		return err
	}
	keep := map[int64]string{}
	var upTo int64
	var kept []store.Mail
	for _, m := range ms {
		upTo = max(upTo, m.ID)
		if e.keptOnStop(t, m) || keepUser && (m.Kind == "user" || m.Kind == store.OperatorMail) {
			kept = append(kept, m)
		}
	}
	// (their files go on with them: each note says which the next turn shows as images, counted
	// over all of them, as that turn counts)
	_, shown := e.mailFiles(t, kept, true)
	for _, m := range kept {
		keep[m.ID] = e.formatMailOnly([]store.Mail{m}, shown)
	}
	return e.st.StopMail(t.ID, keep, upTo)
}

func (e *Engine) keptOnStop(t *store.Thread, m store.Mail) bool {
	switch m.Kind {
	case "report":
		return true
	case "agent", store.HeldMail:
		c, err := e.st.Thread(m.FromThread)
		return err == nil && c.ParentID == t.ID
	case "system":
		return m.FromThread == "" || strings.HasPrefix(m.Body, handoffLead)
	}
	return false
}

// SetModel switches a chat to another model. The workspace stays; the agent session
// restarts with a handoff brief made from the recent transcript. A chat switched mid-turn
// carries on by itself on the new model (the switch stops the turn; nothing else would start
// the next), as a rate-limited one does (fallBack).
func (e *Engine) SetModel(threadID, modelID string) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	working := t.Status == "running" && t.ModelID != modelID
	if err := e.setModel(threadID, modelID, ""); err != nil {
		return err
	}
	if rt := e.liveRuntime(threadID); working && rt != nil {
		_ = e.st.PutMail(&store.Mail{ThreadID: threadID, FromThread: "system", Kind: "system",
			Body: "The user switched you to another model while you were working. Continue the task you were working on from where it stopped."})
		rt.signal()
	}
	return nil
}

// setModel switches models; reason says why when it wasn't the user ("rate_limited").
func (e *Engine) setModel(threadID, modelID, reason string) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	nm, err := e.st.Model(modelID)
	if err != nil {
		return fmt.Errorf("unknown model %q", modelID)
	}
	if t.ModelID == modelID {
		return nil
	}
	if isConsult(t) { // (it is the model it was asked of; its runner's config is its host's: consult.go)
		return fmt.Errorf("a consult agent stays on the model it was asked of: to ask another model, mention it in the chat that asked this one")
	}
	old := t.ModelID
	brief := e.handoffBrief(t.ID)
	rt := e.liveRuntime(t.ID)
	if rt != nil { // the running agent's config first: on failure nothing has changed
		p, err := e.st.Project(t.ProjectID)
		if err != nil {
			return err
		}
		nt := *t
		nt.ModelID = modelID
		if err := e.writeChatConfig(rt, p, &nt); err != nil {
			return err
		}
	}
	if err := e.st.SetThreadField(t.ID, "model_id", modelID); err != nil {
		return err
	}
	_ = e.st.SetThreadField(t.ID, "session_id", "")
	e.statsMu.Lock() // the old session's size is gone with it (no refresh of a fresh session: refresh.go)
	if st, ok := e.stats[t.ID]; ok {
		st.Context, st.cleared = 0, true
		st.Breakdown = nil // (the old session's split goes with it)
		e.stats[t.ID] = st
	}
	e.statsMu.Unlock()
	e.Emit(t.ProjectID, t.ID, "handoff", map[string]string{"from": old, "to": modelID, "reason": reason}, false)
	if t.Effort != "" && !nm.Caps.HasEffort(t.Effort) { // the chat's effort goes with a model that can't take it
		_ = e.st.SetThreadField(t.ID, "effort", "")
	}
	if nt, err := e.st.Thread(t.ID); err == nil { // (the apps show the new model from this, not from the handoff)
		e.Emit(nt.ProjectID, nt.ID, "thread", nt, false)
	}
	if rt != nil {
		rt.push(Command{Type: "restart", Preface: brief})
	} else if brief != "" { // (a note: it goes with the user's next message, and starts nothing by itself)
		_ = e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: store.NoteMail, Body: brief})
	}
	return nil
}

func (e *Engine) handoffBrief(threadID string) string {
	t, err := e.st.Thread(threadID)
	// (a clear not marked yet: nothing before it carries on; a refresh pending: its state brief,
	// with the recent conversation, comes with the next turn instead)
	if err != nil || e.clearing(threadID) || e.refreshing(threadID) {
		return ""
	}
	evs, err := e.st.RecentEvents(threadID, []string{"user_message", "assistant_text", "agent_message", contextCleared}, 17)
	for i := len(evs) - 1; i >= 0; i-- { // only what was said since the context was last cleared
		if evs[i].Type == contextCleared {
			evs = evs[i+1:]
			break
		}
	}
	if len(evs) > 16 {
		evs = evs[1:]
	}
	if err != nil || len(evs) == 0 {
		return ""
	}
	var lines []string
	for _, ev := range evs {
		var p map[string]string
		_ = json.Unmarshal(ev.Payload, &p)
		switch ev.Type {
		case "user_message":
			var a struct {
				Attachments []store.Attachment `json:"attachments"`
			}
			_ = json.Unmarshal(ev.Payload, &a)
			lines = append(lines, strings.TrimSpace("USER: "+mentionedText(ev.Payload, leanChat(t))+"\n"+attachmentNote(a.Attachments, nil)))
		case "assistant_text":
			lines = append(lines, "ASSISTANT: "+p["text"])
		case "agent_message":
			if p["run_line"] != "" {
				lines = append(lines, "SWITCHBOARD on the report below: "+p["run_line"])
			}
			lines = append(lines, "AGENT "+p["from"]+": "+p["text"])
		}
	}
	b := strings.Join(lines, "\n\n")
	if len(b) > 16000 {
		b = b[len(b)-16000:]
	}
	return handoffLead + " This chat was moved to you from another model. Your files and branch are unchanged. Recent conversation:\n\n" + b + "\n\n[End of handoff. Continue from here.]"
}

// ReloadAgents rewrites the agent config of every running chat that matches and has its
// agent restart on it, keeping the conversation (after the current turn, if one runs).
// Settings that live in the config, like a model's context size or the project's
// permission mode, take effect this way without waiting for a new container. The consults
// in those containers likewise.
func (e *Engine) ReloadAgents(match func(*store.Thread) bool) {
	e.mu.Lock()
	ids := make([]string, 0, len(e.rts)+len(e.guests))
	for id := range e.rts {
		ids = append(ids, id)
	}
	for id := range e.guests {
		ids = append(ids, id)
	}
	e.mu.Unlock()
	var wg sync.WaitGroup // chats on other machines answer at their pace: all at once
	for _, id := range ids {
		t, err := e.st.Thread(id)
		if err != nil || !match(t) {
			continue
		}
		p, err := e.st.Project(t.ProjectID)
		rt := e.liveRuntime(id)
		// (an older runner's container is renewed before its next work, on the config then;
		// its agent may not read this one: OpenCode 1.x and 2.x configs differ)
		if err != nil || rt == nil || rt.isOld() {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.writeChatConfig(rt, p, t); err != nil {
				log.Printf("reload %s: %v", t.ID, err)
				return
			}
			rt.pushOnce(Command{Type: "reload"})
		}()
	}
	wg.Wait()
}

// writeChatConfig rewrites a running chat's agent config where its container runs.
func (e *Engine) writeChatConfig(rt *threadRT, p *store.Project, t *store.Thread) error {
	if isConsult(t) { // (in its host's cfg dir, where that runs: consult.go)
		host, err := e.hostOf(t)
		if err != nil {
			return err
		}
		if err := e.writeConsultConfig(t, host, rt.machine); err != nil {
			return err
		}
		if e.liveRuntime(t.ID) == nil { // (it ended meanwhile, its config removed)
			e.removeConsultConfig(t, host, rt.machine)
		}
		return nil
	}
	if rt.machine == store.LocalMachine {
		return e.writeAgentConfig(p, t)
	}
	files, err := e.agentFiles(p, t)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return e.command(ctx, rt.machine, "config", map[string]any{"thread_id": t.ID, "files": files})
}

// Exported for the machine agent, which starts chats the same way.

func Docker(ctx context.Context, args ...string) (string, error) { return docker(ctx, args...) }
func RunningChats(ctx context.Context, host, dataDir string) (map[string]bool, error) {
	return runningChats(ctx, host, dataDir)
}

// HostContainers lists host's chat containers, stopped ones too (hostChats): container id ->
// chat id.
func HostContainers(ctx context.Context, host, dataDir string) (map[string]string, error) {
	boxes, err := hostChats(ctx, host, dataDir, true)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, b := range boxes {
		out[b.ID] = b.Thread
	}
	return out, nil
}
func ContainerArgs(spec *ChatSpec, paths ChatPaths, host, image string, uid, gid int) []string {
	return containerArgs(spec, paths, host, image, uid, gid)
}
func WriteChatFiles(spec *ChatSpec, paths ChatPaths) error       { return writeChatFiles(spec, paths) }
func WriteConfigFiles(dir string, files map[string]string) error { return writeConfigFiles(dir, files) }

// PruneImages removes a repository's images except keep ("": all of them), only owner's
// when it's set.
func PruneImages(repo, keep, owner string) { pruneImages(repo, keep, owner) }

// TidyProjectImages keeps a project's newest image on a machine and removes its others and
// the machine's untagged leftovers (the machine's periodic gc).
func TidyProjectImages(projectID, owner string) {
	pruneAllButNewest("switchboard/p-"+projectID, owner)
	pruneDangling(owner)
}

// Git runs git in dir (no dir: the current one), with a timeout from ctx.
func Git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitEnvCtx(ctx, dir, nil, args...)
}

// ownSockets hands a chat's socket directory and its sockets to o (the chat connects to them).
// Unlike chatOwns, it hands them back to this process's user too: they may have been made
// for the chats' user before the start found that the project's older chats still run as
// this process's (ClaimProject).
func ownSockets(dir string, o Owner) error {
	if !chatIsOther() {
		return nil // (everything here is this process's, as the chats are)
	}
	names, err := filepath.Glob(filepath.Join(dir, "*.sock"))
	if err != nil {
		return err
	}
	for _, p := range append([]string{dir}, names...) {
		if err := os.Lchown(p, o.UID, o.GID); err != nil {
			return err
		}
	}
	return nil
}

// claimProject hands the project's files here to the chats' user once none of its older
// containers runs here (ClaimProject; except: the chat starting, whose own older container
// goes first: retireOlder).
func (e *Engine) claimProject(ctx context.Context, p *store.Project, except string) (Owner, func(), error) {
	return ClaimProject(e.reposDir(p.ID), []string{filepath.Join(e.projectDir(p.ID), "cache")}, func() (bool, error) {
		busy, err := projectRunsOther(ctx, e.hostLabel(), e.cfg.DataDir, p.ID, except, chatTarget())
		if err != nil || busy || except == "" {
			return busy, err
		}
		return false, retireOlder(ctx, e.hostLabel(), e.cfg.DataDir, except, chatTarget())
	})
}
