package core

// Consult agents. In any chat but the coordinator, the user's @model doesn't switch the chat's
// model: it asks that model, once, as a consult agent (D1: plain chats too). The coordinator
// still starts agents on the model it's given (mentions.go).
//
//   - Handover. The chat that asked (the asker) is told and hands over a summary of its work
//     (hand_over). Switchboard always adds the facts from its record: the user's words as they
//     wrote them, the chat's branch, artifacts, recent conversation, and its latest steps or
//     (fullRecord) its task, what it was told, its todos and calls. An asker that doesn't hand over
//     (consultHandoverWait, its turn ended without it, it failed or the user stopped it) is
//     passed by: the consult starts on the record alone, and both chats say so (D4).
//   - Same container. The consult runs as a second runner (a "guest") in the container of the
//     chat it works for (its host: the nearest chat up its line that isn't a consult), on the
//     same workspace, with the same tools, memory, skills and network. It has a chat of its
//     own (Kind "sub", Consult set) with its own runtime (control and gateway handlers: its
//     events, approvals and tokens are its own), but no sockets: the guest reaches its handlers
//     through the host's, under /consult/<id> (consultRoute). Its config is the host's cfg dir's
//     consult/<id>/oc (read-only in the container), its OpenCode store under
//     /home/sb/.sbg/<id>. The host's runner starts and ends it (consult_start, consult_end).
//   - Side by side (D3). The asker keeps working and taking the user's messages while any
//     number of consults work (D10: no limit; the host's runner refuses one when the container
//     is near its memory limit). Consults don't count toward the agent limit (D11).
//   - Back. The consult reports (switchboard_report) to the asker, with Switchboard's line on
//     the files it edited. The asker must acknowledge it (ack_consult: adopted, partly or
//     declined, and why): a turn of its that ends without that is reminded (consultAckCheck),
//     and so is its own report. The consult's changes re-arm the asker's verify gate (a
//     consult_changes event: runledger.go); its runs don't count for it (D7).
//   - Freed. After its report's turn (or when it fails, the user ends or stops it, its container
//     stops), the consult ends for good: its runner, processes, config, OpenCode store and
//     runtime go, its waiting mail, approvals, questions and timers with them; its chat stays
//     as a read-only archive and its artifacts move to the asker (D8). Nothing reopens it.
//   - Its workspace. The consult never stages, commits or pushes (D2), nor runs destructive git
//     (D6): the runner's git wrapper refuses them in a guest (runner/bin/git).
//   - Levels. Coordinator, agent, consult: three at most. A consult may ask a consult when that
//     stays within three levels (a plain chat's consult can; an agent's can't).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	consultHandover = "handover"
	consultWorking  = "working"
	consultEnded    = "ended"

	// maxLevels: a chat's level is its depth + 1 (the coordinator or a plain chat 1, an agent 2)
	maxLevels = 3

	outcomeFinished  = "finished"  // it reported
	outcomeFailed    = "failed"    // its model or runner failed, its container stopped, or it was refused
	outcomeCancelled = "cancelled" // the user ended or stopped it, or the chat that asked it ended

	// maxAckReminders: turns of the asker's reminded of a report it hasn't acknowledged; then the
	// user is told instead (a model that never does would otherwise be woken forever)
	maxAckReminders = 3
)

// The consult's times (tunable: tests shorten them while the engine's goroutines read them).
var (
	consultHandoverWait = newTunable(3 * time.Minute)  // the asker's time to hand over
	consultStartWait    = newTunable(2 * time.Minute)  // its runner's time to say hello
	consultEndWait      = newTunable(15 * time.Second) // the host's runner's time to confirm it ended it
	consultGoneAfter    = newTunable(2 * time.Minute)  // a guest that hasn't called in this long is gone (it long-polls every 25 s)
	consultIdleEnd      = newTunable(15 * time.Minute) // idle this long, with nothing for it and nothing asked of the user, it ends (it holds its host's container up)
	consultMachineGrace = newTunable(10 * time.Minute) // its host's machine offline this long, it ends (confirmed when the machine is back: retryEnds)
)

// tunable: a duration read and set from any goroutine.
type tunable struct{ v atomic.Int64 }

func newTunable(d time.Duration) *tunable { t := &tunable{}; t.v.Store(int64(d)); return t }
func (t *tunable) get() time.Duration     { return time.Duration(t.v.Load()) }
func (t *tunable) set(d time.Duration)    { t.v.Store(int64(d)) }

// setFor: d until the test ends.
func (t *tunable) setFor(tb interface{ Cleanup(func()) }, d time.Duration) {
	was := t.get()
	t.set(d)
	tb.Cleanup(func() { t.set(was) })
}

var (
	consultIDRe     = lazyRegexp(`^[A-Za-z0-9_-]{1,64}$`)
	errConsultEnded = errors.New("this consult agent has ended: its chat is a read-only archive")
	errHostGone     = errors.New("the chat it works for is gone")
)

// consultRecord is what's kept of a consult beyond its chat (settings, consult:<id>).
type consultRecord struct {
	Asker     string    `json:"asker"`
	Task      string    `json:"task"`                // the request, as the consult reads it (the user's words, or the agent's instructions)
	Asked     int64     `json:"asked"`               // when (ms)
	Initiator string    `json:"initiator,omitempty"` // "agent" when the asker's agent asked it (request_consult); "advisor" its advice (advisorguest.go); "" the user (@model)
	Advice    string    `json:"advice,omitempty"`    // an advisor's guest: its answer
	Mail      int64     `json:"mail"`                // the user's message to the asker (its request to hand over)
	Summary   bool      `json:"summary"`             // the asker handed over
	Launched  int64     `json:"launched"`            // when its runner was asked to start (ms; 0: not yet)
	Seen      bool      `json:"seen"`                // its runner called in
	Report    int64     `json:"report"`              // its report's mail to the asker (0: none yet)
	Acked     bool      `json:"acked"`
	Reminded  int       `json:"reminded"` // the asker's turns reminded to acknowledge it
	Outcome   string    `json:"outcome,omitempty"`
	Why       string    `json:"why,omitempty"`
	Stage     string    `json:"stage,omitempty"`    // the project's stage it runs (stages.go)
	Verdict   string    `json:"verdict,omitempty"`  // a stage's: pass or fail
	Run       *stageRun `json:"run,omitempty"`      // a stage's: its run as the asker's record starts it
	Is        string    `json:"is,omitempty"`       // a stage's: the branch's code as it reported (branchCode)
	Cut       bool      `json:"cut,omitempty"`      // its container or this server stopped under it
	Prompted  bool      `json:"prompted,omitempty"` // a stage's: asked for the report it ended its turn without
	Left      int       `json:"left,omitempty"`     // processes its end had to kill after its runner (-1: not confirmed)
}

// The caps on consults an agent asks for itself (request_consult): at most 3 a turn and 2 at a
// time, per chat. A user's @model consults stay unlimited (D10).
const (
	maxAgentConsultsPerTurn    = 3
	maxAgentConsultsConcurrent = 2
)

// agentInitiated: the consult an agent asked for with request_consult (consult.go). Its guest
// doesn't comment on pull requests (decision 5) and the asker's report waits for it
// (consultLiveGate). False for every other chat: a plain thread check first, so reading the
// record costs nothing elsewhere.
func (e *Engine) agentInitiated(t *store.Thread) bool {
	if !isConsult(t) {
		return false
	}
	rec, err := e.consultRecErr(t.ID)
	if err != nil { // (the store failing: fail closed, the guest keeps losing comment_pull_request)
		return true
	}
	return rec.Initiator == "agent"
}

func consultKey(id string) string { return "consult:" + id }

func (e *Engine) consultRec(id string) consultRecord {
	var r consultRecord
	_ = json.Unmarshal([]byte(e.st.Setting(consultKey(id))), &r)
	return r
}

// consultRecErr is consultRec telling the store failing (err) from no record (a zero one).
func (e *Engine) consultRecErr(id string) (consultRecord, error) {
	var r consultRecord
	read := e.st.SettingErr
	if s := e.consultSeams; s != nil && s.record != nil {
		read = s.record
	}
	v, err := read(consultKey(id))
	if err != nil {
		return r, err
	}
	_ = json.Unmarshal([]byte(v), &r)
	return r, nil
}

// threadFor reads a chat from the store (in tests consultSeams.lookup stands in: a store failing).
func (e *Engine) threadFor(id string) (*store.Thread, error) {
	if s := e.consultSeams; s != nil && s.lookup != nil {
		return s.lookup(id)
	}
	return e.st.Thread(id)
}

// updateConsult changes a consult's record (one change at a time) and returns it.
func (e *Engine) updateConsult(id string, f func(*consultRecord)) consultRecord {
	l := e.lock("consultrec:" + id)
	l.Lock()
	defer l.Unlock()
	r := e.consultRec(id)
	f(&r)
	b, _ := json.Marshal(r)
	_ = e.st.SetSetting(consultKey(id), string(b))
	return r
}

func isConsult(t *store.Thread) bool { return t != nil && t.Consult != "" }

// openConsult: a consult that hasn't ended.
func openConsult(t *store.Thread) bool { return isConsult(t) && t.Consult != consultEnded }

// hostOf is the chat whose container a consult runs in: the nearest chat up its line that
// isn't a consult (a chat that isn't one is its own). errHostGone when there's none; another
// error when the store failed (it may well be there).
func (e *Engine) hostOf(t *store.Thread) (*store.Thread, error) {
	cur := t
	for i := 0; isConsult(cur); i++ {
		if i >= 10 || cur.ParentID == "" {
			return nil, errHostGone
		}
		p, err := e.threadFor(cur.ParentID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, errHostGone
		}
		if err != nil {
			return nil, fmt.Errorf("the chat it works for couldn't be read: %w", err)
		}
		cur = p
	}
	return cur, nil
}

// level: the coordinator or a plain chat 1, an agent 2, a consult of an agent 3.
func (e *Engine) level(t *store.Thread) int { return e.depth(t) + 1 }

// hostedConsults: the consults that run in a host's container and haven't ended.
func (e *Engine) hostedConsults(hostID string) []store.Thread {
	var out []store.Thread
	var walk func(id string, d int)
	walk = func(id string, d int) {
		kids, _ := e.st.Children(id)
		for _, k := range kids {
			if !isConsult(&k) {
				continue
			}
			if k.Consult != consultEnded {
				out = append(out, k)
			}
			if d < maxLevels {
				walk(k.ID, d+1)
			}
		}
	}
	walk(hostID, 0)
	return out
}

// runningConsults: hostedConsults whose runner was started (a restart of the host's
// container would end them).
func (e *Engine) runningConsults(hostID string) []store.Thread {
	var out []store.Thread
	for _, c := range e.hostedConsults(hostID) {
		if e.consultRec(c.ID).Launched > 0 {
			out = append(out, c)
		}
	}
	return out
}

// openConsultsOf: the consults a chat asked that haven't ended.
func (e *Engine) openConsultsOf(id string) []store.Thread {
	kids, _ := e.st.Children(id)
	var out []store.Thread
	for _, k := range kids {
		if openConsult(&k) {
			out = append(out, k)
		}
	}
	return out
}

// ---------- asking ----------

// handoverHeadings: what a planner or a consult the user asked needs from the asker, wherever
// it's asked for.
const handoverHeadings = "Goal · Constraints and non-goals · Findings (file:line, verified or assumed) · Files read and changed · " +
	"Decisions and rejected options · Open questions · Remaining work · Already verified, don't redo (write \"none\" where a heading is empty)"

// consultNote is what the asker reads after the user's message that asked a consult.
const consultNoteHead = "[Switchboard] The user's message above asked model "

func consultNote(c *store.Thread, label string) string {
	return fmt.Sprintf(consultNoteHead+"%q, as consult agent `%s`: it works in your container and workspace, "+
		"alongside you, and reports back to you. Hand it over now: call switchboard_hand_over with consult `%s` and a summary for it "+
		"under these headings: "+handoverHeadings+". For a review or an investigation, name the target the user asked it to work on — the pull request, branch or diff — and what to look at. Switchboard adds the user's words and this chat's facts. "+
		"Then carry on with your own work: you don't wait for it. Until it reports, don't stage or commit the files it changes (`git add -A` and "+
		"`git commit -a` take them too). Its report comes to you as a message: act on it, then call switchboard_ack_consult.", label, c.ID, c.ID)
}

// consultChecks: the gates every consult asks of its asker (both triggers): not ended, a level
// below the last, not a memory tidy, and a host chat with a workspace on a machine that knows
// consults. The host it found, for the consult's MachineID.
func (e *Engine) consultChecks(asker *store.Thread) (*store.Thread, error) {
	if asker.Consult == consultEnded {
		return nil, errConsultEnded
	}
	if e.level(asker)+1 > maxLevels {
		return nil, fmt.Errorf("a consult agent can't be asked from here: at most %d levels (coordinator, agent, consult); ask from the chat above", maxLevels)
	}
	if e.isTidy(asker) {
		return nil, errors.New("a memory tidy can't ask a consult agent")
	}
	host, err := e.hostOf(asker)
	if err != nil {
		return nil, err
	}
	if leanChat(host) {
		return nil, errors.New("this chat has no workspace for a consult agent to work in")
	}
	if err := e.consultsSupported(host); err != nil {
		return nil, err
	}
	return host, nil
}

// askConsult: the user's message in asker mentions one model (in a chat other than the
// coordinator): a consult agent on it is asked. The message goes to the asker as usual, with
// the request to hand over; the consult starts once it does (launchConsult).
func (e *Engine) askConsult(asker *store.Thread, plan *mentionPlan, grant store.Grant, atts []store.Attachment) error {
	host, err := e.consultChecks(asker)
	if err != nil {
		return err
	}
	if err := e.claudeForConsult(host, plan.switchTo); err != nil {
		return err
	}
	var snap MentionSnap
	for _, s := range plan.snaps {
		if s.ModelID == plan.switchTo {
			snap = s
		}
	}
	said := rewriteMentions(plan.text, plan.snaps, mentionConsult)
	c := &store.Thread{ProjectID: asker.ProjectID, ParentID: asker.ID, Kind: "sub", Role: "consult", Title: fallbackTitle("consult", said),
		ModelID: plan.switchTo, Repos: asker.Repos, Status: "starting", Consult: consultHandover, MachineID: host.MachineID} // (no branch of its own: it works on its host's, which deleting its chat must not take: ownBranchRefs)
	if err := e.st.CreateThread(c); err != nil {
		return err
	}
	e.autoTitle(c, said)
	e.Emit(c.ProjectID, c.ID, "thread", c, false)
	body, skill := e.expandSlash(asker.ProjectID, said)
	if s, err := e.Skill(asker.ProjectID, skill, ""); skill != "" && err == nil {
		e.unlockSkillTools(c, s) // (the consult does the work: its tools, not the asker's)
	}
	body = e.withArtifactRefs(asker.ProjectID, body, said)
	payload := map[string]any{"text": plan.text, "grant": grant, "mentions": plan.snaps, "consult": c.ID}
	if len(atts) > 0 {
		payload["attachments"] = atts
	}
	if skill != "" {
		payload["skill"] = skill
	}
	m := &store.Mail{ThreadID: asker.ID, FromThread: "user", Kind: "user", Body: body + "\n\n" + consultNote(c, snap.Label), Grant: grant, Attachments: atts}
	if err := e.putUserMail(asker, payload, m); err != nil {
		e.updateConsult(c.ID, func(r *consultRecord) { r.Asker, r.Task, r.Asked = asker.ID, said, time.Now().UnixMilli() })
		e.endConsult(c.ID, outcomeFailed, "the message couldn't be delivered to the chat that asked it")
		return err
	}
	e.updateConsult(c.ID, func(r *consultRecord) {
		r.Asker, r.Task, r.Asked, r.Mail = asker.ID, said, time.Now().UnixMilli(), m.ID
	})
	if len(atts) > 0 { // (the message went: the consult goes on whatever this says)
		shas := make([]string, len(atts))
		for i, a := range atts {
			shas[i] = a.SHA
		}
		if err := e.st.MarkSent(asker.ID, shas); err != nil {
			log.Printf("consult %s: marking the user's files sent to %s: %v", c.ID, asker.ID, err)
		}
		e.recheckPreviews(sentPreviews(atts))
	}
	e.emitConsult(asker, c, consultHandover, nil)
	e.goBG(func() { e.awaitHandover(c.ID) })
	e.wakeForUser(asker)
	e.relayToCoordinator(asker, said, len(atts),
		fmt.Sprintf("[Switchboard] Consult agent %s was asked to do this in that chat. Don't start an agent for it.", c.ID))
	return nil
}

// ---------- the consult an agent asks for itself (request_consult) ----------

// requestConsult is switchboard_request_consult (consult.go's agent path): an agent (or a plain
// chat) starts a consult agent in its own container and workspace, with instructions of its
// own. No handover to wait for — it launches at once — capped (maxAgentConsults*), on the
// consult model chain (consultModel), and its guest writes nothing outside the workspace
// (toolsFor's strip). The asker's report waits for it (consultLiveGate).
func (e *Engine) requestConsult(rt *threadRT, t *store.Thread, task, model string) (string, error) {
	task = strings.TrimSpace(task)
	if task == "" {
		return "", errors.New("task is required: what the consult agent should do — for a review, its target (the branch, the diff, the files) " +
			"and that it should load the code-review skill and go wide, not just your diff")
	}
	host, err := e.consultChecks(t)
	if err != nil {
		return "", err
	}
	// (parallel tool calls in one turn: the cap check, the create and the record write are one
	// step, or two callers in the same breath both see room — the advisor review, 2026-12-17)
	l := e.lock("consultreq:" + t.ID)
	l.Lock()
	defer l.Unlock()
	if err := e.agentConsultCap(t, rt); err != nil {
		return "", err
	}
	id, effort, err := e.consultModel(t, model)
	if err != nil {
		return "", err
	}
	if err := e.claudeForConsult(host, id); err != nil {
		return "", err
	}
	c := &store.Thread{ProjectID: t.ProjectID, ParentID: t.ID, Kind: "sub", Role: "consult", Title: fallbackTitle("consult", task),
		ModelID: id, Effort: effort, Repos: t.Repos, Status: "starting", Consult: consultHandover, MachineID: host.MachineID} // (no branch of its own: it works on its host's)
	if err := e.st.CreateThread(c); err != nil {
		return "", err
	}
	// (the record before anything else that could stop the world: a restart then finds what this
	// consult is and starts it again, not a handover for one that was never asked for)
	e.updateConsult(c.ID, func(r *consultRecord) {
		r.Asker, r.Task, r.Asked, r.Initiator = t.ID, task, time.Now().UnixMilli(), "agent"
	})
	e.autoTitle(c, task)
	e.Emit(c.ProjectID, c.ID, "thread", c, false)
	if !e.launchConsult(c.ID, "", "") {
		e.endConsult(c.ID, outcomeFailed, "its start didn't go through")
		return "", fmt.Errorf("consult agent %s couldn't start (the store failed): try again", c.ID)
	}
	// (what is true of each asker: an agent's report is refused while its consult works; a plain
	// chat has no report tool, so it is told to act on the report before it finishes)
	until := "Until it reports, hold edits to the files it changes and don't finish without acting on its report " +
		"(wait for the report with switchboard_wait_for_messages, or end your turn: it wakes you)."
	if t.Kind == "sub" {
		until = "Until it reports, hold edits to the files it changes and don't report yet — switchboard_report is refused while it works " +
			"(wait for the report with switchboard_wait_for_messages, or end your turn: it wakes you)."
	}
	return fmt.Sprintf("Started consult agent %s on %s: it works in your container and workspace (read-only git), alongside you, and reports back to you. "+
		"Its report comes to you as a message: act on it, then call switchboard_ack_consult. %s",
		c.ID, e.modelName(id), until), nil
}

// agentConsultCap: whether t may start another consult agent of its own (request_consult): at
// most maxAgentConsultsConcurrent of its own open, and maxAgentConsultsPerTurn of its own this
// turn (rt's count; a nil rt — a test's direct call — has no turn). User-@-mention consults are
// never counted (D10).
func (e *Engine) agentConsultCap(t *store.Thread, rt *threadRT) error {
	live := 0
	for _, c := range e.openConsultsOf(t.ID) {
		rec, err := e.consultRecErr(c.ID)
		if err != nil { // (fail closed: a cap that can't be read is a cap not raised)
			return fmt.Errorf("not started: Switchboard couldn't read this chat's consult records (%v): retry", err)
		}
		if rec.Initiator == "agent" && rec.Stage == "" { // (a stage has a budget of its own: stages.go)
			live++
		}
	}
	if live >= maxAgentConsultsConcurrent {
		return fmt.Errorf("not started: %d consult agents you asked are still working (the cap is %d at a time): wait for one's report "+
			"(switchboard_wait_for_messages, or end your turn — it comes to you as a message and wakes you) before asking another", live, maxAgentConsultsConcurrent)
	}
	if rt == nil {
		return nil
	}
	rt.mu.Lock()
	over := rt.agentConsults >= maxAgentConsultsPerTurn
	if !over {
		rt.agentConsults++
	}
	rt.mu.Unlock()
	if over {
		return fmt.Errorf("not started: you asked %d consult agents this turn (the cap is %d): carry on with what you have, or ask the user", maxAgentConsultsPerTurn, maxAgentConsultsPerTurn)
	}
	return nil
}

// consultModel is the model an agent-requested consult runs on: the one named, else the
// project's advisor when it can run agents, else the project's default agent model, else the
// asker's own model — spawnModel's chain (modelres.go), with the advisor in between. A
// no-tools advisor falls through to the next link instead of failing. With it, the agent
// model's effort when it runs on that model, except as the advisor.
func (e *Engine) consultModel(t *store.Thread, requested string) (id, effort string, err error) {
	if s := strings.TrimSpace(requested); s != "" {
		if id, err = e.resolveForChat(t, s); err != nil {
			return "", "", err
		}
		return id, e.agentEffort(t.ProjectID, id), nil
	}
	if m, _, ok := e.advisorFor(t); ok && CanRunAgents(*m) {
		return m.ID, "", nil
	}
	if id = e.agentModel(t.ProjectID); id == "" {
		id = t.ModelID
	}
	return id, e.agentEffort(t.ProjectID, id), nil
}

// consultLiveGate refuses the asker's report while a consult agent it asked itself
// (request_consult) is still working: the review lands before the handover, and the agent's
// fixes are what its report then tells (decision 6). One that reported, failed or ended clears
// it — a consult that died with its container can't block report forever.
func (e *Engine) consultLiveGate(t *store.Thread) error {
	var live []string
	for _, c := range e.openConsultsOf(t.ID) {
		rec, err := e.consultRecErr(c.ID)
		if err != nil { // (fail closed: a gate that can't be read is a gate held, retryable)
			return fmt.Errorf("Switchboard couldn't read this chat's consult records (%v): retry the report", err)
		}
		if rec.Initiator == "agent" && rec.Report == 0 {
			live = append(live, c.ID)
		}
	}
	if len(live) == 0 {
		return nil
	}
	are := "are"
	if len(live) == 1 {
		are = "is"
	}
	return fmt.Errorf("consult agent %s %s still working: hold further edits to what it changes and wait for its report — "+
		"switchboard_wait_for_messages, or end your turn (the report comes to you as a message and wakes you). Act on it, "+
		"acknowledge it with switchboard_ack_consult, then report", strings.Join(live, ", "), are)
}

// consultTurnStarted: a turn of the chat started (advisorWatch's run_started): the consult
// agents this chat asked itself start counting afresh (request_consult's per-turn cap).
func (rt *threadRT) consultTurnStarted() {
	rt.mu.Lock()
	rt.agentConsults = 0
	rt.mu.Unlock()
}

// emitConsult tells the apps how a consult stands, in the chat that asked it (its card).
func (e *Engine) emitConsult(asker, c *store.Thread, state string, extra map[string]any) {
	if i := e.consultRec(c.ID).Initiator; i == advisorInitiator || i == workflowInitiator { // (its advice card is the asker's: advisorguest.go; a removed workflow's: workflowremoval.go)
		return
	}
	p := map[string]any{"child": c.ID, "model": c.ModelID, "label": e.modelName(c.ModelID), "title": c.Title, "state": state}
	if s := consultStage(c); s != "" {
		p["stage"] = s
		if v := e.consultRec(c.ID).Verdict; v != "" {
			p["verdict"] = v
		}
	}
	for k, v := range extra {
		p[k] = v
	}
	e.Emit(asker.ProjectID, asker.ID, "consult", p, false)
}

// consultsSupported: a host on another machine needs it online. (A machine runs this control
// plane's build or doesn't connect at all: one that connects knows consults, protocol 3.)
func (e *Engine) consultsSupported(host *store.Thread) error {
	if host.MachineID == "" || host.MachineID == store.LocalMachine {
		return nil
	}
	if !e.machineReady(e.bgCtx, host.MachineID) { // (restarting: back within seconds)
		return errors.New("this chat's machine is offline: a consult agent runs in its container, there")
	}
	return nil
}

// handOverTool is the asker's hand_over: its summary for the consult, which starts with it.
func (e *Engine) handOverTool(asker *store.Thread, id, summary string) (string, error) {
	c, err := e.st.Thread(id)
	if err != nil || c.ParentID != asker.ID || !isConsult(c) {
		return "", fmt.Errorf("%q isn't a consult agent you asked", id)
	}
	if strings.TrimSpace(summary) == "" {
		return "", errors.New("summary is required, under these headings: " + handoverHeadings)
	}
	if c.Consult != consultHandover || !e.launchConsult(id, summary, "") {
		return "", fmt.Errorf("consult agent %s has its handover already (it started on Switchboard's record, or has ended): carry on; its report comes to you", id)
	}
	return fmt.Sprintf("Handed over: consult agent %s on %s starts now in your container and workspace, alongside you. Carry on with your own work; don't wait for it. "+
		"Until it reports, don't stage or commit the files it changes. Its report comes to you as a message: act on it, then call switchboard_ack_consult.", id, e.modelName(c.ModelID)), nil
}

// awaitHandover passes the asker by (D4) when it doesn't hand over in time, fails, or the user
// stopped it; its turn ending without a handover does too (handoverTurnEnded).
func (e *Engine) awaitHandover(id string) {
	if _, on := e.consultWatch.LoadOrStore("await:"+id, true); on {
		return // (one already waits: restore ran again)
	}
	defer e.consultWatch.Delete("await:" + id)
	rec := e.consultRec(id)
	deadline := time.UnixMilli(rec.Asked).Add(consultHandoverWait.get())
	for {
		select {
		case <-e.bgCtx.Done():
			return
		case <-time.After(min(5*time.Second, max(time.Until(deadline), 100*time.Millisecond))):
		}
		c, err := e.st.Thread(id)
		if err != nil || c.Consult != consultHandover {
			return
		}
		asker, err := e.st.Thread(c.ParentID)
		why := ""
		switch {
		case err != nil:
			e.endConsult(id, outcomeCancelled, "the chat that asked it is gone")
			return
		case time.Now().After(deadline):
			why = fmt.Sprintf("it didn't hand over within %d minutes", int(consultHandoverWait.get().Minutes()))
		case asker.Status == "error" && e.ModelWaitOf(asker.ID) == nil: // (waiting for its model, it carries on: modelwait.go)
			why = "its chat failed"
		case e.userStopped(asker): // (the user's Stop, or its coordinator's stop_agent)
			why = "its chat was stopped"
		case rec.Mail != 0 && e.mailDropped(rec.Mail):
			why = "the user's message didn't reach it"
		}
		if why != "" {
			e.launchConsult(id, "", why)
			return
		}
	}
}

func (e *Engine) mailDropped(id int64) bool {
	d, err := e.st.MailState(id)
	return err == nil && d < 0 && d != store.MailInFlight
}

// handoverTurnEnded: the asker's turn ended; a consult still waiting for its handover, whose
// request that turn (or an earlier one) was handed, starts on the record alone.
func (e *Engine) handoverTurnEnded(asker *store.Thread) {
	for _, c := range e.openConsultsOf(asker.ID) {
		if c.Consult != consultHandover {
			continue
		}
		rec := e.consultRec(c.ID)
		if d, err := e.st.MailState(rec.Mail); err == nil && d > 0 {
			e.launchConsult(c.ID, "", "it ended its turn without handing over")
		}
	}
}

// launchConsult gives the consult its task (the user's words, the asker's summary and the
// record's facts) and starts its runner; false when it was launched already (or ended).
// why: the asker didn't hand over, and why ("" it did).
func (e *Engine) launchConsult(id, summary, why string) bool {
	l := e.lock("consult:" + id)
	l.Lock()
	defer l.Unlock()
	c, err := e.st.Thread(id)
	if err != nil || c.Consult != consultHandover {
		return false
	}
	asker, err := e.st.Thread(c.ParentID)
	if err != nil {
		return false
	}
	rec := e.consultRec(id)
	task := e.consultTask(c, asker, rec, summary, why)
	if err := e.st.SetThreadField(id, "consult", consultWorking); err != nil {
		return false
	}
	c.Consult = consultWorking
	e.updateConsult(id, func(r *consultRecord) { r.Summary = summary != "" })
	handed := e.handFiles(asker, c, rec.Task, true)
	taskEv := map[string]any{"from": asker.ID, "to": c.ID, "text": task, "kind": "task"}
	if len(handed) > 0 {
		taskEv["files"] = fileNames(handed)
	}
	e.Emit(c.ProjectID, c.ID, "agent_message", taskEv, false)
	if err := e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: asker.ID, Kind: "task", Body: task, Attachments: handed}); err != nil {
		log.Printf("consult %s: its task: %v", id, err)
	}
	extra := map[string]any{"handover": "agent"}
	if why != "" {
		extra = map[string]any{"handover": "record", "why": why}
		_ = e.st.PutMail(&store.Mail{ThreadID: asker.ID, FromThread: "system", Kind: store.NoteMail,
			Body: fmt.Sprintf("[Switchboard] Consult agent `%s` started without your handover (%s), on Switchboard's record of this chat alone. Its report comes to you as a message: act on it, then call switchboard_ack_consult.", id, why)})
	}
	e.emitConsult(asker, c, consultWorking, extra)
	if nt, err := e.st.Thread(id); err == nil {
		e.Emit(nt.ProjectID, nt.ID, "thread", nt, false)
	}
	e.goBG(func() { e.startGuest(id) })
	return true
}

// consultTask is the consult's first message.
func (e *Engine) consultTask(c, asker *store.Thread, rec consultRecord, summary, why string) string {
	if rec.Initiator == advisorInitiator { // (the advisor's frame and the plane's brief: advisorguest.go)
		return rec.Task
	}
	var b strings.Builder
	agent := rec.Initiator == "agent" // (an agent asked it with request_consult: its instructions are the task, no handover to wait for)
	if rec.Stage != "" {
		b.WriteString(strings.TrimSpace(prompt("stage-"+rec.Stage)) + "\n\n")
	}
	if agent {
		fmt.Fprintf(&b, "Agent %s asked you to do this in its chat (%q), which you work for as a consult agent:\n\n%s\n\n", e.agentLabel(asker.ID), stateLine(asker.Title, 80), rec.Task)
	} else {
		fmt.Fprintf(&b, "The user asked you this in the chat of %s (%q), which you work for as a consult agent:\n\n%s\n\n", e.agentLabel(asker.ID), stateLine(asker.Title, 80), rec.Task)
	}
	if note := e.artifactRefNote(c.ProjectID, rec.Task); note != "" {
		b.WriteString(note + "\n\n")
	}
	switch {
	case summary != "":
		fmt.Fprintf(&b, "## Handover from %s\n\n%s\n\n", asker.ID, strings.TrimSpace(summary))
	case agent:
		// (its instructions above are the whole task: it asked you itself, there is no handover)
	default:
		fmt.Fprintf(&b, "## Handover\n\n%s didn't hand over (%s): what follows is Switchboard's record of its chat alone.\n\n", asker.ID, why)
	}
	b.WriteString("## From Switchboard's record of that chat\n\n")
	full := fullRecord(rec)
	var since, sinceTS int64 // (the full record's start: nothing from before a context clear)
	if full {
		if since, sinceTS = e.contextStart(asker); since > 0 {
			b.WriteString("- Its context was cleared: only what came after that is here.\n")
		}
	}
	if host, err := e.hostOf(c); err == nil && host.Branch != "" {
		fmt.Fprintf(&b, "- Branch: `%s` (checked out in /work; leave it so).\n", host.Branch)
	}
	if !full {
		if open := e.openTodoLines(asker); len(open) > 0 {
			fmt.Fprintf(&b, "- Its open todos: %s.\n", strings.Join(open, "; "))
		}
	}
	if arts, _, err := e.st.ListArtifacts(asker.ProjectID, store.ArtifactFilter{ThreadID: asker.ID, Limit: 8, UpdatedAfter: sinceTS}); err == nil && len(arts) > 0 {
		var names []string
		for _, a := range arts {
			names = append(names, fmt.Sprintf("[%s](artifact:%s)", a.Title, a.ID))
		}
		fmt.Fprintf(&b, "- Its artifacts: %s.\n", strings.Join(names, ", "))
	}
	if !full {
		if evs, err := e.st.RecentEvents(asker.ID, []string{"tool_call"}, 12); err == nil && len(evs) > 0 {
			b.WriteString("- Its latest steps:\n")
			for _, ev := range evs {
				var s toolStep
				if json.Unmarshal(ev.Payload, &s) == nil && s.Title != "" {
					fmt.Fprintf(&b, "  - %s (%s)\n", stateLine(s.Title, 120), s.Status)
				}
			}
		}
	}
	cut := clip
	if full {
		b.WriteString(e.priorWork(asker, since))
		mask := e.masker(asker.ProjectID)
		cut = func(s string, n int) string { return clipKeep(mask(s), n) }
	}
	if evs, err := e.st.RecentEvents(asker.ID, []string{"user_message", "assistant_text", "agent_message", contextCleared}, 10); err == nil && len(evs) > 0 {
		var lines []string
		for _, ev := range evs {
			if ev.ID <= since {
				continue
			}
			var p map[string]any
			_ = json.Unmarshal(ev.Payload, &p)
			text, _ := p["text"].(string)
			switch ev.Type {
			case contextCleared:
				lines = nil
				continue
			case "user_message":
				lines = append(lines, "USER: "+cut(mentionedText(ev.Payload, false), 1500))
			case "assistant_text":
				lines = append(lines, "ASSISTANT: "+cut(text, 1500))
			case "agent_message":
				from, _ := p["from"].(string)
				lines = append(lines, "AGENT "+from+": "+cut(text, 1500))
			}
		}
		if len(lines) > 0 {
			conv := strings.Join(lines, "\n\n")
			if full {
				conv = fitLines(lines, "\n\n", recordConversation, "messages")
			} else if len(conv) > 9000 {
				conv = strings.ToValidUTF8(conv[len(conv)-9000:], "")
			}
			b.WriteString("\n## Its recent conversation\n\n" + conv + "\n")
		}
	}
	onWhat, fromWhat := "the user's request", "the handover alone"
	if agent {
		onWhat, fromWhat = "it", "the instructions alone"
	}
	b.WriteString("\nWork on " + onWhat + " in /work, the same workspace as that chat (it keeps working there too). It holds the whole checkout with its " +
		"git history: read across the codebase rather than working from " + fromWhat + ". Don't stage, commit, stash, reset or " +
		"switch branches: leave your changes uncommitted for it. When you're done, report with switchboard_report: what you found and did, the files you changed, " +
		"how you verified it.")
	return b.String()
}

// The full record's budgets, in characters. (A line is at most a third of its part's: fitLines.)
const (
	recordTask         = 12000
	recordMessages     = 12000
	recordMessage      = 3000
	recordTodos        = 8000
	recordTodo         = 300
	recordCalls        = 8000
	recordCall         = 160
	recordFiles        = 2000 // (of one folder)
	recordConversation = 9000
)

// fullRecord: the planner and a consult the user asked carry on from the asker's work, so they
// get all of it; a tester, a reviewer or a consult an agent asked gets its latest only.
func fullRecord(rec consultRecord) bool { return rec.Initiator == "" || rec.Stage == stagePlanner }

// contextStart is the event a chat's context begins after, and its time: its last clear (0: none).
// While a clear is pending, everything so far is before it.
func (e *Engine) contextStart(t *store.Thread) (id, ts int64) {
	if e.clearing(t.ID) {
		return math.MaxInt64, math.MaxInt64
	}
	evs, err := e.st.RecentEvents(t.ID, []string{contextCleared}, 1)
	if err != nil || len(evs) == 0 {
		return 0, 0
	}
	return evs[0].ID, evs[0].TS
}

// masker masks the project's secrets: before a cut, since a cut secret wouldn't match.
func (e *Engine) masker(projectID string) func(string) string {
	secrets := e.secretValues(projectID)
	return func(s string) string { return maskString(s, secrets) }
}

// priorWork is the full record's own part: the chat's task, what it was told, its todos and its
// calls, from after the event since.
func (e *Engine) priorWork(t *store.Thread, since int64) string {
	mask := e.masker(t.ProjectID)
	line := func(s string, n int) string { return stateLine(clipKeep(mask(s), n), 2*n) }
	var task string
	var told, todos []string
	calls := workCalls{mask: mask, files: map[string]*folderFiles{}}
	err := e.eachEvent(t.ID, since, func(ev store.Event) {
		switch ev.Type {
		case "user_message", "agent_message":
			var p struct{ Text, To, Kind string }
			_ = json.Unmarshal(ev.Payload, &p)
			who, text := toldBy(t, ev)
			switch {
			case p.Kind == "task" && p.To == t.ID && task == "":
				if task = p.Text; isConsult(t) { // (its event has the whole first message)
					task = e.consultRec(t.ID).Task
				}
			case who == "User":
				told = append(told, clipKeep(who+": "+mask(mentionedText(ev.Payload, false)), recordMessage))
			case who != "":
				told = append(told, clipKeep(who+": "+mask(text), recordMessage))
			}
		case "tool_call":
			var s toolStep
			_ = json.Unmarshal(ev.Payload, &s)
			calls.add(s)
		}
	})
	if !e.clearing(t.ID) {
		for _, it := range e.todosOf(t) {
			todos = append(todos, "- "+todoMark(it.Status)+" "+line(it.Content, recordTodo))
		}
	}
	var b strings.Builder
	section := func(title, body string) {
		if body != "" {
			fmt.Fprintf(&b, "\n## %s\n\n%s\n", title, body)
		}
	}
	if err != nil {
		b.WriteString("- Its record couldn't be read whole: parts of what follows are missing.\n")
	}
	section("Its task, as given", clipKeep(mask(task), recordTask))
	section("What the user and its coordinator told it (oldest first)", fitLines(told, "\n\n", recordMessages, "messages"))
	section("Its todos ([x] done, [>] in progress, [ ] open, [-] cancelled)", fitLines(todos, "\n", recordTodos, "todos"))
	section("What it read, searched, ran and changed (each call once, by its latest use; without the output)", fitLines(calls.lines(), "\n", recordCalls, "calls"))
	return b.String()
}

// workCalls are a chat's calls for its record: the files it read or edited by folder, and its
// searches and commands, each once.
type workCalls struct {
	mask    func(string) string
	calls   callList
	files   map[string]*folderFiles // by their line in calls: the call and the whole folder, not cut
	unnamed int                     // edits with files the record doesn't name
}

type folderFiles struct {
	head string // "read /work/app/:"
	callList
}

func (w *workCalls) add(s toolStep) {
	in, on := callOn(s.Input)
	failed := ""
	if s.Exit != nil && *s.Exit != 0 {
		failed = fmt.Sprintf(" (exit %d)", *s.Exit)
	} else if s.Status == "failed" {
		failed = " (failed)"
	}
	if input := parseInput(s.Input); input.isEdit(s.Kind) {
		paths, whole := editedFiles(s, input.ok)
		for _, p := range paths {
			w.file("edit", p, failed)
		}
		if !whole {
			w.unnamed++
		}
		return
	} else if on == "" && (input.ok || !strings.Contains(s.Input, `"command"`)) { // (a command the record cut: its title has it)
		return
	}
	if s.Kind == "read" {
		w.file("read", on, failed)
		return
	}
	if p, _ := in["pattern"].(string); p != on { // (a search in a path)
		on = strings.TrimSpace(p + " " + on)
	}
	if strings.Contains(s.Title, on) { // (a shell call's title is its command)
		on = ""
	}
	if l := w.line(s.Title + " " + on); l != "" {
		w.calls.add(l + failed)
	}
}

func (w *workCalls) line(s string) string {
	return stateLine(clipKeep(w.mask(s), recordCall), 2*recordCall)
}

func (w *workCalls) file(verb, path, failed string) {
	if !filepath.IsAbs(path) { // (a patch's, the work tree's)
		path = "/work/" + path
	}
	dir, name := filepath.Split(w.mask(path)) // (whole: a secret may have a slash)
	if name == "" {
		name = map[string]string{"read": "(the folder)", "edit": "(many)"}[verb]
	}
	folder := verb + " " + dir + failed
	if w.files[folder] == nil {
		w.files[folder] = &folderFiles{head: w.line(verb+" "+dir) + failed + ":"}
	}
	w.files[folder].add(w.line(name))
	w.calls.add(folder)
}

func (w *workCalls) lines() []string {
	lines := w.calls.lines()
	for i, c := range w.calls.calls {
		if fs := w.files[c.line]; fs != nil {
			lines[i] = "- " + fs.head + " " + fitLines(fs.names(), ", ", recordFiles, "files")
		}
	}
	if w.unnamed > 0 {
		lines = append(lines, fmt.Sprintf("- …(edits with files not named here: %d)…", w.unnamed))
	}
	return lines
}

var (
	patchArg    = lazyRegexp(`"(?:patchText|input)"\s*:\s*"((?:[^"\\[:cntrl:]]|\\["\\/bfnrt]|\\u[0-9a-fA-F]{4})*)`) // (its end may be cut)
	patchedFile = lazyRegexp(`(?m)^\*\*\* (?:(?:Add|Update|Delete) File|Move to): ([^\r\n]+)\r?\n`)                 // (a whole line)
)

// patchedFiles are the files a patch names, as far as its call's recorded input goes.
func patchedFiles(input string, inputWhole bool) (paths []string) {
	var patch string
	if m := patchArg.FindStringSubmatch(input); m == nil || json.Unmarshal([]byte(`"`+m[1]+`"`), &patch) != nil {
		return nil
	}
	if inputWhole {
		patch += "\n"
	}
	for _, m := range patchedFile.FindAllStringSubmatch(patch, -1) {
		paths = append(paths, m[1])
	}
	return paths
}

// editedFiles are the files an edit changed, and whether that's all of them. The record cuts a
// long input (inputWhole false), maybe before its path or a patch's later files: then they're the
// files the work tree says changed.
func editedFiles(s toolStep, inputWhole bool) (paths []string, whole bool) {
	if p := argOf(s.Input, "filePath", "file_path", "path"); p != "" {
		return []string{p}, true
	}
	if inputWhole || len(s.TreeChanged) == 0 {
		if paths = patchedFiles(s.Input, inputWhole); len(paths) > 0 {
			return paths, inputWhole
		}
	}
	return s.TreeChanged, len(s.TreeChanged) > 0 && s.TreeMore == 0
}

// eachEvent visits a chat's events after since, oldest first, without tool calls' output.
func (e *Engine) eachEvent(id string, since int64, visit func(store.Event)) error {
	for {
		last := since
		err := e.st.ThreadEvents(id, store.EventsQuery{Since: since, Lean: true}, func(evs []store.Event) error {
			for _, ev := range evs {
				visit(ev)
				last = ev.ID
			}
			return nil
		})
		if err != nil || last == since { // (ThreadEvents stops at 5000)
			return err
		}
		since = last
	}
}

// fitLines joins lines within budget characters: when they don't all fit, the first of them (a
// third of the room) and the latest, with how many were left out between.
func fitLines(lines []string, sep string, budget int, what string) string {
	size := func(s string) int { return utf8.RuneCountInString(s) + len(sep) }
	total := 0
	for _, l := range lines {
		total += size(l)
	}
	if total <= budget {
		return strings.Join(lines, sep)
	}
	budget -= 60 // (the line that says so)
	head, tail, room := 0, len(lines), budget/3
	for ; head < tail && size(lines[head]) <= room; head++ {
		room -= size(lines[head])
	}
	for room += budget - budget/3; tail > head && size(lines[tail-1]) <= room; tail-- {
		room -= size(lines[tail-1])
	}
	return strings.Join(slices.Concat(lines[:head], []string{fmt.Sprintf("…(%d %s left out)…", tail-head, what)}, lines[tail:]), sep)
}

// ---------- the guest runner ----------

// consultCfgDir is where a consult's OpenCode config is written on this machine (its host's
// cfg dir, read-only in the container as /sb/cfg/consult/<id>/oc).
func (e *Engine) consultCfgDir(hostID, id string) string {
	return filepath.Join(e.cfgDir(hostID), "consult", id, "oc")
}

// writeConsultConfig writes a consult's config where its host's container runs.
func (e *Engine) writeConsultConfig(c, host *store.Thread, machine string) error {
	if s := e.consultSeams; s != nil && s.config != nil {
		return s.config(c.ID, false)
	}
	p, err := e.st.Project(c.ProjectID)
	if err != nil {
		return err
	}
	files, err := e.agentFiles(p, c)
	if err != nil {
		return err
	}
	delete(files, "start.sh")
	if machine == "" || machine == store.LocalMachine {
		return writeConfigFiles(e.consultCfgDir(host.ID, c.ID), files)
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
	defer cancel()
	return e.command(ctx, machine, "consult_config", map[string]any{"thread_id": host.ID, "consult": c.ID, "files": files})
}

// removeConsultConfig removes a consult's config where its host's container runs.
func (e *Engine) removeConsultConfig(c *store.Thread, host *store.Thread, machine string) {
	if s := e.consultSeams; s != nil && s.config != nil {
		_ = s.config(c.ID, true)
		return
	}
	if machine == "" || machine == store.LocalMachine {
		_ = os.RemoveAll(filepath.Dir(e.consultCfgDir(host.ID, c.ID)))
		return
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
	defer cancel()
	_ = e.command(ctx, machine, "consult_config", map[string]any{"thread_id": host.ID, "consult": c.ID, "remove": true})
}

// guestRuntime is a consult's live side: its handlers, served through its host's sockets.
func (e *Engine) guestRuntime(id, hostID, machine string) *threadRT {
	e.mu.Lock()
	defer e.mu.Unlock()
	if g, ok := e.guests[id]; ok {
		return g
	}
	if e.guests == nil {
		e.guests = map[string]*threadRT{}
	}
	now := time.Now()
	g := &threadRT{id: id, ch: make(chan struct{}), lastWork: now, machine: machine, started: now, host: hostID, seen: now}
	g.ctl, g.gw = e.ctlHandler(g), newGateway(e, id)
	e.guests[id] = g
	e.goBG(e.machinesChanged) // (its host counts while it works: machineLoad)
	return g
}

// guestOf: the consult's runtime, if it runs in hostID's container.
func (e *Engine) guestOf(hostID, id string) *threadRT {
	e.mu.Lock()
	defer e.mu.Unlock()
	g := e.guests[id]
	if g == nil || g.host != hostID {
		return nil
	}
	return g
}

func (rt *threadRT) touch() {
	rt.mu.Lock()
	rt.seen = time.Now()
	rt.mu.Unlock()
}

// consultPath splits /consult/<id>/<rest>.
func consultPath(p string) (id, rest string, ok bool) {
	s, ok := strings.CutPrefix(p, "/consult/")
	if !ok {
		return "", "", false
	}
	id, rest, _ = strings.Cut(s, "/")
	if !consultIDRe.MatchString(id) {
		return "", "", false
	}
	return id, "/" + rest, true
}

// consultRoute serves a host's socket: its own calls, and a guest's under /consult/<id> (gw:
// the gateway's, else the control API's). A consult not running in this container is refused.
func (e *Engine) consultRoute(host *threadRT, own http.Handler, gw bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, rest, ok := consultPath(r.URL.Path)
		if !ok {
			own.ServeHTTP(w, r)
			return
		}
		g := e.guestOf(host.id, id)
		if g == nil {
			var err error
			if g, err = e.takeBackGuest(host, id); err != nil { // the store failing for now: asked again (runner/main.ts)
				http.Error(w, "can't tell yet whether this consult agent works here: "+err.Error(), http.StatusServiceUnavailable)
				return
			}
		}
		if g == nil { // ended, or never ran here: its runner exits on this 410, and only on it (runner/main.ts: a proxy's 404 isn't it)
			http.Error(w, "no such consult agent in this chat", http.StatusGone)
			return
		}
		g.touch()
		defer g.touch()
		r2 := r.Clone(r.Context())
		r2.URL.Path, r2.URL.RawPath = rest, ""
		if gw {
			g.gw.ServeHTTP(w, r2)
		} else {
			g.ctl.ServeHTTP(w, r2)
		}
	})
}

// takeBackGuest: a consult that works in this container but has no runtime here yet (this
// server restarted, and restoreConsults hasn't come to it) is taken back as its runner calls.
// (One that ends meanwhile leaves a runtime behind for a moment: sweepGuests drops it.) nil,
// nil only when it doesn't work here: its chat is gone, it isn't working, or it works in
// another chat's container (its runner exits on the 410 that becomes). err: the store failed,
// or its record says it was never started (a write that failed): it may well work here, and
// its runner asks again (503).
func (e *Engine) takeBackGuest(host *threadRT, id string) (*threadRT, error) {
	c, err := e.threadFor(id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if c.Consult != consultWorking {
		return nil, nil
	}
	rec, err := e.consultRecErr(id)
	if err != nil {
		return nil, err
	}
	if rec.Launched == 0 {
		// (bounded: the runner's 503s last only until restoreConsults reaches this consult,
		// which starts it again with its host running here, recording Launched, or ends it)
		return nil, errors.New("its start isn't recorded")
	}
	h, err := e.hostOf(c)
	if errors.Is(err, errHostGone) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if h.ID != host.id {
		return nil, nil
	}
	if g := e.guestRuntime(id, host.id, host.machine); g.host == host.id {
		return g, nil
	}
	return nil, nil
}

// consultSeams stand in, in tests, for what needs Docker or a machine.
type consultSeams struct {
	start         func(id string)                        // startGuest
	hostUp        func(hostID string) (bool, error)      // a local host's container runs (err: Docker couldn't tell)
	sweep         func(hostID, id string) (int, error)   // sweepGuest
	config        func(id string, remove bool) error     // writeConsultConfig, removeConsultConfig
	beforeLaunch  func(id string)                        // startGuest, between its looks and launchGuest
	lookup        func(id string) (*store.Thread, error) // reading a chat (threadFor: ctlHandler, hostOf, takeBackGuest): a store failing
	record        func(key string) (string, error)       // reading a consult's record (consultRecErr): a store failing
	beforeIdle    func()                                 // wait_for_messages, between its look at the mail and its look at who works
	beforeSummary func()                                 // wait_for_messages, between seeing nobody at work and saying so
}

// localHostUp: whether a local chat's container runs; err: Docker couldn't tell.
func (e *Engine) localHostUp(hostID string) (bool, error) {
	if s := e.consultSeams; s != nil && s.hostUp != nil {
		return s.hostUp(hostID)
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, 30*time.Second)
	defer cancel()
	boxes, err := ownChatBoxes(ctx, hostID, e.hostLabel(), filepath.Join(e.threadDir(hostID), "work"))
	if err != nil {
		return false, err
	}
	for _, b := range boxes {
		if b.State == "running" {
			return true, nil
		}
	}
	return false, nil
}

// hostRunning: the host's container is up (a look that fails says it isn't: the caller starts
// it, or gives up).
func (e *Engine) hostRunning(rt *threadRT) bool {
	if rt == nil {
		return false
	}
	if rt.machine == store.LocalMachine {
		up, err := e.localHostUp(rt.id)
		return up && err == nil
	}
	return e.containerRunning(rt)
}

// startGuest has the host's runner start the consult's: its container first (started if it
// isn't running), its config, then its runtime and consult_start (launchGuest). It must call
// in within consultStartWait.
func (e *Engine) startGuest(id string) {
	if s := e.consultSeams; s != nil && s.start != nil {
		s.start(id)
		return
	}
	if _, on := e.consultWatch.LoadOrStore("start:"+id, true); on {
		return // (one start at a time: restore ran again)
	}
	defer e.consultWatch.Delete("start:" + id)
	c, err := e.st.Thread(id)
	if err != nil || c.Consult != consultWorking {
		return
	}
	host, err := e.hostOf(c)
	if err != nil {
		e.endConsult(id, outcomeFailed, err.Error())
		return
	}
	rt := e.liveRuntime(host.ID)
	if !e.hostRunning(rt) {
		if host.Status == "stopped" || host.Status == "done" || host.Status == "error" {
			e.setStatus(host, "idle")
		}
		e.startChat(host.ID, false)
		rt = e.liveRuntime(host.ID)
	}
	if !e.hostRunning(rt) {
		e.endConsult(id, outcomeFailed, "the container of the chat it works for couldn't start")
		return
	}
	if rt.isOld() { // (an update since the container started: its runner may not know consults)
		const old = "the chat's container runs an older runner (Switchboard was updated since it started), and it can't be restarted "
		if len(e.runningConsults(host.ID)) > 0 {
			e.cutConsult(id, old+"while other consult agents work in it: ask again when they have ended", false)
			return
		}
		if rt.isBusy() {
			e.cutConsult(id, old+"while the chat works: ask again when its turn ends", false)
			return
		}
		e.startRenewal(rt, "a consult agent", "an older runner")
		for deadline := time.Now().Add(consultStartWait.get()); ; {
			if nrt := e.liveRuntime(host.ID); nrt != nil && !nrt.isOld() && !nrt.renewDue() && e.hostRunning(nrt) {
				rt = nrt
				break
			}
			if time.Now().After(deadline) {
				e.endConsult(id, outcomeFailed, "the chat's container (an older runner) couldn't be restarted")
				return
			}
			select {
			case <-e.bgCtx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
	if why := e.claudeMissingFor(c.ModelID, rt); why != "" { // (a subscription's model runs Claude Code, in this container)
		e.endConsult(id, outcomeFailed, why)
		return
	}
	if err := e.writeConsultConfig(c, host, rt.machine); err != nil {
		e.endConsult(id, outcomeFailed, "its config: "+err.Error())
		return
	}
	if !e.launchGuest(id, host, rt) {
		return
	}
	deadline := time.Now().Add(consultStartWait.get())
	for {
		select {
		case <-e.bgCtx.Done():
			return
		case <-time.After(time.Second):
		}
		cur, err := e.st.Thread(id)
		if err != nil || cur.Consult != consultWorking || e.consultRec(id).Seen {
			return
		}
		if time.Now().After(deadline) {
			e.endConsult(id, outcomeFailed, "its runner didn't start in the chat's container")
			return
		}
	}
}

// launchGuest registers the consult's runtime, records its launch and has the host's runner
// start it, under the consult's lock (endConsult takes it too): one that ended since startGuest
// looked gets nothing started, and the config written meanwhile goes.
func (e *Engine) launchGuest(id string, host *store.Thread, rt *threadRT) bool {
	if s := e.consultSeams; s != nil && s.beforeLaunch != nil {
		s.beforeLaunch(id)
	}
	l := e.lock("consult:" + id)
	l.Lock()
	defer l.Unlock()
	if c, err := e.st.Thread(id); err != nil || c.Consult != consultWorking {
		e.removeConsultConfig(&store.Thread{ID: id}, host, rt.machine)
		return false
	}
	e.guestRuntime(id, host.ID, rt.machine)
	e.updateConsult(id, func(r *consultRecord) { r.Launched = time.Now().UnixMilli() })
	rt.push(Command{Type: "consult_start", Consult: id})
	return true
}

// consultHello: the guest runner called in.
func (e *Engine) consultHello(id string) {
	e.updateConsult(id, func(r *consultRecord) { r.Seen = true })
}

// consultState is the host's runner's word on a guest: refused (the container is near its
// memory limit), exited (it ended by itself: left, the processes swept after it), ended
// (consult_end done: left is how many processes it had to kill after the runner). An answer
// stopGuest no longer waits for confirms the end (confirmEnd).
func (e *Engine) consultState(host *threadRT, id, state, why string, left int) {
	if v, open := e.consultOpenEnds.Load(id); open && v.(string) == host.id && state != "refused" {
		e.confirmEnd(id, left) // (first: its chat may have been deleted since, and nothing would stop asking)
		return
	}
	c, err := e.st.Thread(id)
	if err != nil || !isConsult(c) {
		return
	}
	if h, err := e.hostOf(c); err != nil || h.ID != host.id {
		return
	}
	switch state {
	case "ended":
		if v, ok := e.consultEnds.Load(id); ok {
			select {
			case v.(chan int) <- left:
				return
			default:
			}
		}
		e.confirmEnd(id, left)
	case "refused":
		e.goBG(func() { e.endConsult(id, outcomeFailed, "refused: "+stateLine(why, 300)) })
	case "exited":
		if c.Consult == consultWorking {
			e.goBG(func() { e.endConsult(id, outcomeFailed, "its runner stopped: "+stateLine(why, 300)) })
		} else {
			e.confirmEnd(id, left)
		}
	}
}

// stopGuest has the host's runner end a consult's runner. It returns how many processes were
// left after it (killed by the sweep), or -1 when that couldn't be confirmed: the end is then
// tried again (retryEnds) and its chat says so. gone: the host's container is known to be gone,
// or is being removed, and everything in it with it.
func (e *Engine) stopGuest(c, host *store.Thread, gone bool) int {
	if gone || e.consultRec(c.ID).Launched == 0 {
		return 0
	}
	remote := host.MachineID != "" && host.MachineID != store.LocalMachine
	if rt := e.liveRuntime(host.ID); rt != nil {
		remote = rt.machine != store.LocalMachine
		ch := make(chan int, 1)
		e.consultEnds.Store(c.ID, ch)
		defer e.consultEnds.Delete(c.ID)
		rt.dropConsultCommands(c.ID) // (a start its runner hasn't taken yet: nothing to start)
		rt.push(Command{Type: "consult_end", Consult: c.ID})
		select {
		case n := <-ch:
			return n
		case <-time.After(consultEndWait.get()):
		case <-e.bgCtx.Done():
			return e.openEnd(c.ID, host.ID)
		}
		if remote { // (its consult_end stays queued: the runner's answer, whenever it comes, confirms it)
			log.Printf("consult %s: the runner of %s on machine %s didn't confirm it ended", c.ID, host.ID, rt.machine)
			return e.openEnd(c.ID, host.ID)
		}
		rt.dropConsultCommands(c.ID) // (its runner didn't answer: swept from here, and nothing of it waits in the queue)
	} else if remote { // (its machine's container can't be reached from here: when it's back, retryEnds)
		return e.openEnd(c.ID, host.ID)
	}
	n, err := e.sweepGuestIn(host.ID, c.ID)
	if err != nil {
		log.Printf("consult %s: sweeping it in %s: %v", c.ID, host.ID, err)
		return e.openEnd(c.ID, host.ID)
	}
	return n
}

// openEnd: a consult's end that couldn't be confirmed is tried again (retryEnds); -1.
func (e *Engine) openEnd(id, hostID string) int {
	e.consultOpenEnds.Store(id, hostID)
	return -1
}

// confirmEnd: an end that wasn't confirmed now is (the host's runner answered late, the sweep
// reached it, or its container is gone): its record and its chat say so.
func (e *Engine) confirmEnd(id string, left int) {
	if _, ok := e.consultOpenEnds.LoadAndDelete(id); !ok {
		return
	}
	l := e.lock("consult:" + id) // (after endConsult, if it's still under way)
	l.Lock()
	defer l.Unlock()
	c, err := e.st.Thread(id)
	if err != nil {
		return // (its chat was deleted meanwhile, its record with it)
	}
	rec := e.updateConsult(id, func(r *consultRecord) { r.Left = max(left, 0) })
	e.Emit(c.ProjectID, c.ID, "consult_freed", map[string]any{"outcome": rec.Outcome, "why": rec.Why, "left": rec.Left, "confirmed": true}, false)
	if asker, err := e.st.Thread(c.ParentID); err == nil { // (its card in the chat that asked it)
		e.emitConsult(asker, c, consultEnded, map[string]any{"left": rec.Left})
	}
}

// dropConsultCommands: the consult's start and end leave the runtime's queue.
func (rt *threadRT) dropConsultCommands(id string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.control = slices.DeleteFunc(rt.control, func(c Command) bool {
		return (c.Type == "consult_end" || c.Type == "consult_start") && c.Consult == id
	})
}

// hasConsultEnd: a consult_end for id waits in the runtime's queue.
func (rt *threadRT) hasConsultEnd(id string) bool { return rt.hasCommand("consult_end", id) }

// hasCommand: a command of the type for the consult waits in the runtime's queue.
func (rt *threadRT) hasCommand(typ, id string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == typ && c.Consult == id })
}

// machineExists: the machine is still registered (a removed one took its containers with it).
func (e *Engine) machineExists(id string) bool {
	_, err := e.st.Machine(id)
	return err == nil
}

// sweepScript kills every process of a consult's (what the runner does itself, for one that
// didn't answer): those tagged with its id, and every other process in their sessions (one
// started with a cleared environment: the guest runner leads its own session, runner/guests.ts),
// never the container's own session; then removes its files.
const sweepScript = `g="$1"; n=0
sid() { s=$(cat "$1/stat" 2>/dev/null) || return 1; s=${s##*) }; set -- $s; echo "$4"; }
own=$(sid /proc/1); sids=" "
for p in /proc/[0-9]*; do
  if tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -qx "SB_GUEST=$g"; then
    s=$(sid "$p") && [ "$s" != "$own" ] && [ "$s" != 0 ] && sids="$sids$s "
    kill -KILL "${p#/proc/}" 2>/dev/null && n=$((n+1))
  fi
done
if [ "$sids" != " " ]; then
  for p in /proc/[0-9]*; do
    s=$(sid "$p") || continue
    case "$sids" in *" $s "*) kill -KILL "${p#/proc/}" 2>/dev/null && n=$((n+1)) ;; esac
  done
fi
rm -rf "/home/sb/.sbg/$g" "/tmp/sb-runner-flush-$g.sock"
echo $n`

// sweepGuestIn runs sweepScript in a local host's container (0: it isn't running).
func (e *Engine) sweepGuestIn(hostID, id string) (int, error) {
	if s := e.consultSeams; s != nil && s.sweep != nil {
		return s.sweep(hostID, id)
	}
	return e.sweepGuest(hostID, id)
}

// sweepGuest runs sweepScript in a local host's container.
func (e *Engine) sweepGuest(hostID, id string) (int, error) {
	ctx, cancel := context.WithTimeout(e.bgCtx, 30*time.Second)
	defer cancel()
	boxes, err := ownChatBoxes(ctx, hostID, e.hostLabel(), filepath.Join(e.threadDir(hostID), "work"))
	if err != nil {
		return -1, err
	}
	for _, b := range boxes {
		if b.State != "running" {
			continue
		}
		out, err := docker(ctx, "exec", "-u", threadOwner(filepath.Join(e.threadDir(hostID), "work")).RunAs(), b.ID, "sh", "-c", sweepScript, "sh", id)
		if err != nil {
			return -1, err
		}
		n, _ := strconv.Atoi(strings.TrimSpace(out))
		return n, nil
	}
	return 0, nil
}

// ---------- the end ----------

// consultTurnEnded: a consult's turn ended: after its report it ends (finished); a turn that
// failed ends it (failed).
func (e *Engine) consultTurnEnded(c *store.Thread, stopReason string) {
	if c.Consult != consultWorking {
		return
	}
	if e.consultRec(c.ID).Initiator == advisorInitiator {
		e.advisorTurnEnded(c, stopReason)
		return
	}
	switch rec := e.consultRec(c.ID); {
	case rec.Report != 0:
		e.goBG(func() { e.endConsult(c.ID, outcomeFinished, "") })
	case rec.Stage != "" && stopReason == "end_turn":
		e.stageTurnEnded(c, rec)
	case stopReason == "error" || stopReason == "refusal":
		e.goBG(func() {
			e.endConsult(c.ID, outcomeFailed, "its turn ended in an error (the model or the runner failed): see its chat")
		})
	}
}

// EndConsult is the user's End (or Stop) on a consult agent.
func (e *Engine) EndConsult(id string) error {
	c, err := e.st.Thread(id)
	if err != nil {
		return err
	}
	if !isConsult(c) {
		return errors.New("not a consult agent")
	}
	if c.Consult == consultEnded {
		return nil
	}
	e.endConsult(id, outcomeCancelled, "the user ended it")
	return nil
}

// endConsult ends a consult for good (once): its own consults first, then everything it had.
func (e *Engine) endConsult(id, outcome, why string) { e.endConsultIn(id, outcome, why, false, false) }

// cutConsult ends a consult whose container, machine or server stopped, or was due a restart: it
// failed, by no fault of its own (a stage's run cut off doesn't count: stages.go).
func (e *Engine) cutConsult(id, why string, gone bool) {
	e.endConsultIn(id, outcomeFailed, why, gone, true)
}

// endConsultIn is endConsult; gone: its host's container is known to be gone (or being
// removed), and its runner and processes with it. cut: cutConsult.
func (e *Engine) endConsultIn(id, outcome, why string, gone, cut bool) {
	l := e.lock("consult:" + id)
	l.Lock()
	defer l.Unlock()
	c, err := e.st.Thread(id)
	if err != nil || !openConsult(c) {
		return
	}
	for _, k := range e.openConsultsOf(id) {
		e.endConsultIn(k.ID, outcomeCancelled, "the consult agent that asked it ended", gone, cut)
	}
	if err := e.st.EndConsult(id, c.ParentID, consultStatus[outcome]); err != nil {
		log.Printf("consult %s: ending it: %v", id, err)
		return
	}
	e.finishEnd(c, outcome, why, gone, cut)
}

// whyAskerDone: the chat it worked for was marked done (MarkDone; its chat isn't told).
const whyAskerDone = "the chat it worked for was marked done"

// consultStatus: the chat's status for an end's outcome (and back: consultOutcome).
var consultStatus = map[string]string{outcomeFinished: "done", outcomeFailed: "error", outcomeCancelled: "stopped"}

func consultOutcome(status string) string {
	for o, s := range consultStatus {
		if s == status {
			return o
		}
	}
	return outcomeFailed
}

// finishEnd: what follows the chat's end (endConsultIn; restoreConsults, for an end a crash cut
// short), under the consult's lock: its runner stopped, its record and the chats told.
func (e *Engine) finishEnd(c *store.Thread, outcome, why string, gone, cut bool) {
	id := c.ID
	e.consultWatch.Store("ending:"+id, true)
	defer e.consultWatch.Delete("ending:" + id)
	// nothing reaches it any more, and nothing it waited on stays
	e.starts.giveUp(id)
	_ = e.st.DropMail(id)
	e.st.EndGrant(id)
	e.denyPermissions(id)
	e.declineMcpApprovals(id)
	e.closeOpenQuestions(id, closedByEnd)
	e.dropTimers(id)
	left := 0
	host, herr := e.hostOf(c)
	machine := c.MachineID
	if herr == nil {
		if g := e.liveRuntime(id); g != nil {
			machine = g.machine
		}
		left = e.stopGuest(c, host, gone)
	}
	e.dropRuntime(id)
	e.machinesChanged()
	if herr == nil {
		e.vmTurn(host.ID) // (it may have ended mid-turn)
		e.removeConsultConfig(c, host, machine)
	}
	edited, ran := e.consultChanges(c)
	rec := e.updateConsult(id, func(r *consultRecord) {
		r.Outcome, r.Why, r.Left, r.Cut = outcome, why, left, cut
	})
	asker, aerr := e.st.Thread(c.ParentID)
	if aerr == nil && rec.Stage != "" {
		_, _ = e.syncStages(asker.ID)
	}
	if aerr == nil {
		if moved, err := e.st.MoveArtifacts(id, asker.ID); err == nil {
			for _, a := range moved {
				e.Emit(asker.ProjectID, asker.ID, "artifact", map[string]any{"id": a.ID, "title": a.Title, "kind": a.Kind, "version": a.Version, "action": "moved", "by": id}, false)
			}
		}
		if rec.Report == 0 && rec.Initiator != advisorInitiator && rec.Initiator != workflowInitiator { // (its report told the asker of its changes: consultReported; an advisor's answer or failure is its call's result)
			e.consultChangesEvent(asker, c, edited, ran)
			if outcome != outcomeCancelled || !(e.userStopped(asker) || why == whyAskerDone) { // (the user's Stop or Done of the chat: nothing for it to act on)
				e.tellAskerEnded(asker, c, outcome, why, edited, ran)
			}
		}
		e.emitConsult(asker, c, consultEnded, map[string]any{"outcome": outcome, "why": why, "edited": nonNilStrings(edited), "ran": nonNilStrings(ran), "left": left})
	}
	if herr == nil && !gone {
		e.consultLeftRunning(c, host)
	}
	freed := map[string]any{"outcome": outcome, "why": why, "left": left}
	e.Emit(c.ProjectID, c.ID, "consult_freed", freed, false)
	if nt, err := e.st.Thread(id); err == nil {
		e.Emit(nt.ProjectID, nt.ID, "thread", nt, false)
	}
}

// tellAskerEnded: a consult ended without its report (failed, ended by the user): the asker
// hears it, with what it changed so far.
func (e *Engine) tellAskerEnded(asker, c *store.Thread, outcome, why string, edited, ran []string) {
	what := map[string]string{outcomeFailed: "stopped before it reported", outcomeCancelled: "was ended before it reported", outcomeFinished: "ended"}[outcome]
	body := fmt.Sprintf("[Switchboard] Consult agent %s (%s) %s", c.ID, e.modelName(c.ModelID), what)
	if why != "" {
		body += ": " + why
	}
	body += "."
	if files := changesLine(edited, ran); files != "" {
		body += " " + files + " Review them: keep what's right, undo what isn't."
	} else {
		body += " It changed no file."
	}
	if outcome == outcomeCancelled {
		body += " Don't ask it again unless the user does."
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: asker.ID, FromThread: "system", Kind: "system", Body: body})
	if asker.Consult != consultEnded && !e.userStopped(asker) && asker.DoneBy == "" {
		e.wake(asker.ID)
	}
}

// changesLine: Switchboard's words on a consult's changes ("" none).
func changesLine(edited, ran []string) string {
	var parts []string
	if len(edited) > 0 {
		parts = append(parts, "Files it edited (left uncommitted in your workspace): "+strings.Join(clipList(edited, 30), ", ")+".")
	}
	if len(ran) > 0 {
		parts = append(parts, "Files that changed while its commands ran (yours may be among them): "+strings.Join(clipList(ran, 20), ", ")+".")
	}
	return strings.Join(parts, " ")
}

// consultChanges: the files a consult edited (its edit tools' files: exact), and those that
// changed while its commands ran (the work tree's fingerprint: any writer's, since the asker
// works in the same tree).
func (e *Engine) consultChanges(c *store.Thread) (edited, ran []string) {
	evs, err := e.st.RecentEvents(c.ID, []string{"tool_call"}, 2000)
	if err != nil {
		return nil, nil
	}
	seen := map[string]bool{}
	var shell []string
	for _, ev := range evs {
		var s toolStep
		if json.Unmarshal(ev.Payload, &s) != nil || s.Status != "completed" {
			continue
		}
		if s.Kind != "execute" && parseInput(s.Input).isEdit(s.Kind) {
			if p := ownPath(editPath(s.Title, s.Input)); p != "" && !seen[p] {
				seen[p] = true
				edited = append(edited, p)
			}
			continue
		}
		if !changesNoFiles(s) {
			shell = append(shell, s.TreeChanged...)
		}
	}
	for _, p := range shell {
		if p != "" && !seen[p] {
			seen[p] = true
			ran = append(ran, p)
		}
	}
	sort.Strings(edited)
	sort.Strings(ran)
	return edited, ran
}

// consultChangesEvent: the asker's verify gate takes a consult's changes as a change of its
// own work (runledger.go); none, no event.
func (e *Engine) consultChangesEvent(asker, c *store.Thread, edited, ran []string) {
	if len(edited)+len(ran) == 0 {
		return
	}
	e.Emit(asker.ProjectID, asker.ID, "consult_changes", map[string]any{"consult": c.ID, "edited": nonNilStrings(edited), "ran": nonNilStrings(ran)}, false)
}

// consultReported: a consult's report reached its asker (mail id): it ends when its turn
// does; its changes count for the asker's verify gate now.
func (e *Engine) consultReported(c, asker *store.Thread, mail int64, verdict, code string, edited, ran []string) {
	rec := e.updateConsult(c.ID, func(r *consultRecord) { r.Report, r.Verdict, r.Is = mail, verdict, code })
	e.consultChangesEvent(asker, c, edited, ran)
	if rec.Stage != "" {
		_, _ = e.syncStages(asker.ID)
	}
	e.emitConsult(asker, c, "reported", map[string]any{"edited": nonNilStrings(edited), "ran": nonNilStrings(ran)})
}

// ---------- acknowledging ----------

// unackedConsults: reports of consults the asker was handed and hasn't acknowledged.
func (e *Engine) unackedConsults(asker *store.Thread, handedOnly bool) []store.Thread {
	kids, _ := e.st.Children(asker.ID)
	var out []store.Thread
	for _, k := range kids {
		if !isConsult(&k) {
			continue
		}
		rec := e.consultRec(k.ID)
		if rec.Report == 0 || rec.Acked {
			continue
		}
		if handedOnly {
			if d, err := e.st.MailState(rec.Report); err != nil || d <= 0 {
				continue // not handed to it yet: a later turn has it
			}
		}
		out = append(out, k)
	}
	return out
}

// ackConsult is the asker's ack_consult.
func (e *Engine) ackConsult(asker *store.Thread, id, outcome, note string) (string, error) {
	c, err := e.st.Thread(id)
	if err != nil || c.ParentID != asker.ID || !isConsult(c) {
		return "", fmt.Errorf("%q isn't a consult agent you asked", id)
	}
	switch outcome {
	case "adopted", "partly", "declined":
	default:
		return "", errors.New("outcome is adopted, partly or declined")
	}
	if strings.TrimSpace(note) == "" {
		return "", errors.New("note is required: what you did with its report, or why not")
	}
	was := consultRecord{} // (looked at and changed at once: two calls at the same time acknowledge it once)
	e.updateConsult(id, func(r *consultRecord) {
		was = *r
		if r.Report != 0 {
			r.Acked = true
		}
	})
	if was.Report == 0 {
		return "", fmt.Errorf("consult agent %s hasn't reported yet: acknowledge its report when it comes", id)
	}
	if was.Acked {
		return "Acknowledged already.", nil
	}
	if was.Stage != "" {
		_, _ = e.syncStages(asker.ID)
	}
	e.Emit(asker.ProjectID, asker.ID, "consult_ack", map[string]any{"child": id, "outcome": outcome, "note": e.maskText(asker.ProjectID, clip(note, 2000))}, false)
	return "Acknowledged.", nil
}

// consultAckGate: an agent's report waits for its consults' reports to be acknowledged.
func (e *Engine) consultAckGate(t *store.Thread) error {
	var ids []string
	for _, c := range e.unackedConsults(t, false) {
		ids = append(ids, c.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	return fmt.Errorf("first act on the report of consult agent(s) %s and acknowledge it with switchboard_ack_consult (adopted, partly or declined, and why); then report",
		strings.Join(ids, ", "))
}

// consultAckCheck: the asker's turn ended with a consult's report handed to it and not
// acknowledged: it's reminded and woken (at most maxAckReminders times a report; then the
// user is told).
func (e *Engine) consultAckCheck(t *store.Thread, stopReason string) {
	if stopReason != "end_turn" || t.Consult == consultEnded || t.DoneBy != "" || e.userStopped(t) || t.Archived && t.Kind != "sub" {
		return
	}
	pending := e.unackedConsults(t, true)
	if len(pending) == 0 {
		return
	}
	if n, _ := e.st.PendingMail(t.ID); n > 0 {
		return // (a turn comes anyway: its end looks again)
	}
	var remind []string
	for _, c := range pending {
		rec := e.updateConsult(c.ID, func(r *consultRecord) { r.Reminded++ })
		switch {
		case rec.Reminded <= maxAckReminders:
			remind = append(remind, fmt.Sprintf("%s (%s)", c.ID, e.modelName(c.ModelID)))
		case rec.Reminded == maxAckReminders+1:
			e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": fmt.Sprintf("This chat's agent hasn't acknowledged the report of consult agent %s (%s) after %d reminders: tell it what to do with it.",
				c.ID, e.modelName(c.ModelID), maxAckReminders)}, false)
		}
	}
	if len(remind) == 0 {
		return
	}
	body := fmt.Sprintf("[Switchboard] You haven't acknowledged the report of consult agent(s) %s. Act on it now: its changes are uncommitted in your workspace, "+
		"so review them and keep what's right (adopt it, test it), undo what isn't; then call switchboard_ack_consult with the consult's id, outcome adopted, partly or declined, "+
		"and a note saying what you did with it or why not. Tell the user in a line what you took from it.", strings.Join(remind, ", "))
	if err := e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: "system", Body: body}); err == nil {
		e.wake(t.ID)
	}
}

// ---------- the host ----------

// endHostedConsults: the host's container is stopping (or gone: gone) and its running consults
// end.
func (e *Engine) endHostedConsults(hostID, why string, gone bool) {
	for _, c := range e.runningConsults(hostID) {
		e.cutConsult(c.ID, why, gone)
	}
}

type hostState int

const (
	hostUp      hostState = iota
	hostGone              // its container is gone
	hostWait              // not known this tick: its machine is quiet or hasn't reported, or reconcileOne looks at it now
	hostOffline           // its machine has been offline for consultMachineGrace
)

// guestHost: how a consult's host container stands, as this tick sees it (running: the tick's
// look at this server's containers). A failed look never says it's gone.
func (e *Engine) guestHost(g, hrt *threadRT, running map[string]bool) hostState {
	if g.machine == "" || g.machine == store.LocalMachine {
		switch {
		case running[g.host]:
			return hostUp
		case hrt != nil: // (reconcileOne looks at it this tick: gone, what ran in it ends with it)
			return hostWait
		}
		return hostGone
	}
	c := e.conn(g.machine)
	if !c.online() {
		g.mu.Lock()
		if g.quiet.IsZero() {
			g.quiet = time.Now()
		}
		quiet := time.Since(g.quiet)
		g.seen = time.Now() // (time its machine is away doesn't count against its runner)
		g.mu.Unlock()
		if quiet > consultMachineGrace.get() {
			return hostOffline
		}
		return hostWait
	}
	g.mu.Lock()
	g.quiet = time.Time{}
	g.mu.Unlock()
	switch {
	case c.isRunning(g.host):
		return hostUp
	case hrt != nil && e.awaitingReport(hrt):
		return hostWait
	}
	return hostGone
}

// consultIdle: nothing for the consult to do and nothing it waits on (no mail, nothing asked of
// the user, no consult of its own working or with a report it hasn't acknowledged).
func (e *Engine) consultIdle(c *store.Thread) bool {
	if n, _ := e.st.PendingMail(c.ID); n > 0 {
		return false
	}
	kids, _ := e.st.Children(c.ID)
	for i := range kids {
		if !isConsult(&kids[i]) {
			continue
		}
		if openConsult(&kids[i]) {
			return false
		}
		if r := e.consultRec(kids[i].ID); r.Report != 0 && !r.Acked && r.Reminded < maxAckReminders { // (past its reminders the user was told: it no longer waits)
			return false
		}
	}
	waiting, _ := e.st.WaitingForUser(c.ID)
	return !waiting
}

// sweepGuests (Reconcile, every tick, after a look at this server's containers that worked):
// a consult whose host's container is gone, whose runner stopped calling in, or that sat idle
// consultIdleEnd ends; one whose host's machine is away waits for it a while; the ends not
// confirmed are tried again.
func (e *Engine) sweepGuests(running map[string]bool) {
	e.mu.Lock()
	gs := make([]*threadRT, 0, len(e.guests))
	for _, g := range e.guests {
		gs = append(gs, g)
	}
	e.mu.Unlock()
	for _, g := range gs {
		c, err := e.st.Thread(g.id)
		if err != nil || !openConsult(c) {
			e.dropRuntime(g.id) // (taken back as it ended: takeBackGuest)
			continue
		}
		switch e.guestHost(g, e.liveRuntime(g.host), running) {
		case hostGone:
			e.goBG(func() { e.cutConsult(g.id, "the container it ran in stopped", true) })
			continue
		case hostOffline:
			e.goBG(func() {
				e.cutConsult(g.id, fmt.Sprintf("its machine was offline for %d minutes", int(consultMachineGrace.get().Minutes())), false)
			})
			continue
		case hostWait:
			continue
		}
		g.mu.Lock()
		seen, busy, last := g.seen, g.busy, g.lastWork
		g.mu.Unlock()
		switch {
		case time.Since(seen) > consultGoneAfter.get():
			e.goBG(func() { e.endConsult(g.id, outcomeFailed, "its runner stopped calling in") })
		case !busy && time.Since(last) > consultIdleEnd.get() && e.consultIdle(c):
			if e.consultRec(g.id).Report != 0 { // (it reported: its turn's end would have ended it)
				e.goBG(func() { e.endConsult(g.id, outcomeFinished, "") })
				continue
			}
			e.goBG(func() {
				e.endConsult(g.id, outcomeFailed, fmt.Sprintf("it sat idle for %d minutes without reporting", int(consultIdleEnd.get().Minutes())))
			})
		}
	}
	e.goBG(func() { e.retryEnds(running) })
}

// retryEnds tries again the ends that weren't confirmed (one pass at a time): a local host's
// container is swept from here, or is gone; a machine's gets the consult_end its runtime lost,
// or has reported the container gone.
func (e *Engine) retryEnds(running map[string]bool) {
	if !e.consultRetrying.CompareAndSwap(false, true) {
		return
	}
	defer e.consultRetrying.Store(false)
	e.consultOpenEnds.Range(func(k, v any) bool {
		id, hostID := k.(string), v.(string)
		host, err := e.st.Thread(hostID)
		if err != nil { // (its chat was deleted: its container went with it)
			e.confirmEnd(id, 0)
			return true
		}
		if host.MachineID == "" || host.MachineID == store.LocalMachine {
			// (a fresh look: the tick's may be older than a start since)
			if up, err := e.localHostUp(hostID); err == nil && !up {
				e.confirmEnd(id, 0)
			} else if err == nil {
				if n, err := e.sweepGuestIn(hostID, id); err == nil {
					e.confirmEnd(id, n)
				}
			}
			return true
		}
		if _, err := e.st.Machine(host.MachineID); err != nil { // (the machine was removed, its containers with it)
			e.confirmEnd(id, 0)
			return true
		}
		c, hrt := e.conn(host.MachineID), e.liveRuntime(hostID)
		switch {
		case c.online() && !c.isRunning(hostID) && (hrt == nil || !e.awaitingReport(hrt)):
			e.confirmEnd(id, 0)
		case hrt != nil && !hrt.hasConsultEnd(id): // (its runtime came back without it)
			hrt.push(Command{Type: "consult_end", Consult: id})
		}
		return true
	})
}

// restoreConsults: after a restart of the server, a consult whose host still runs is taken
// back (its runner calls in, or the sweep ends it), with the message it was being handed given
// back; any other open one ends; one waiting for its handover waits again; an end that wasn't
// confirmed is tried again. (Run again by a second restore, it starts nothing twice.)
func (e *Engine) restoreConsults(threads []store.Thread) {
	for _, t := range threads {
		if !isConsult(&t) {
			continue
		}
		if rec := e.consultRec(t.ID); t.Consult != consultEnded && rec.Run != nil { // (the crash may have come before its asker's record had it)
			_ = e.keepStageRun(rec.Asker, *rec.Run)
		}
		if t.Consult != consultEnded && e.consultRec(t.ID).Initiator == advisorInitiator { // (the call that waited for its advice ended with the server)
			e.goBG(func() {
				e.endConsult(t.ID, outcomeCancelled, "Switchboard restarted: nothing waits for its advice any more")
			})
			continue
		}
		switch t.Consult {
		case consultEnded:
			rec := e.consultRec(t.ID)
			if rec.Outcome == "" && rec.Asked > 0 { // (the server stopped between its chat's end and the rest of it)
				e.goBG(func() {
					l := e.lock("consult:" + t.ID)
					l.Lock()
					defer l.Unlock()
					if c, err := e.st.Thread(t.ID); err == nil && e.consultRec(t.ID).Outcome == "" {
						why := "Switchboard restarted while it ended"
						if rec.Initiator == workflowInitiator { // (workflowremoval.go)
							why = "workflows were removed from Switchboard"
						}
						e.finishEnd(c, consultOutcome(c.Status), why, false, c.Status == consultStatus[outcomeFailed])
					}
				})
				continue
			}
			if rec.Left < 0 && rec.Launched > 0 {
				if host, err := e.hostOf(&t); err == nil {
					e.openEnd(t.ID, host.ID)
				}
			}
		case consultHandover:
			rec, rerr := e.consultRecErr(t.ID)
			switch {
			case rerr != nil: // (can't tell what it is: leave it — the next restore decides)
			case rec.Initiator == "agent": // (one the agent asked itself: no handover to wait for — start it again, don't hold it for minutes)
				e.goBG(func() {
					if !e.launchConsult(t.ID, "", "") {
						if c, err := e.st.Thread(t.ID); err == nil && c.Consult == consultHandover {
							e.cutConsult(t.ID, "the server restarted before its start went through", false)
						}
					}
				})
			case rec.Task == "" && rec.Asked == 0: // (no record at all: the restart cut the start before it was written — no task to start it with and no handover can come: end it, so nothing waits on it)
				e.goBG(func() {
					if c, err := e.st.Thread(t.ID); err == nil && c.Consult == consultHandover {
						e.cutConsult(t.ID, "the server restarted before its start went through", false)
					}
				})
			default:
				e.goBG(func() { e.awaitHandover(t.ID) })
			}
		case consultWorking:
			host, err := e.hostOf(&t)
			var hrt *threadRT
			if err == nil {
				hrt = e.liveRuntime(host.ID)
			}
			rec := e.consultRec(t.ID)
			remote := err == nil && host.MachineID != "" && host.MachineID != store.LocalMachine
			switch {
			case hrt != nil && rec.Launched > 0:
				e.guestRuntime(t.ID, host.ID, hrt.machine)
				_ = e.st.RequeueMail(t.ID)                               // (as for any chat: its runner never confirmed what it was being handed)
				if !rec.Seen && !hrt.hasCommand("consult_start", t.ID) { // (asked to start just before the restart: the runner may never have taken it; it starts one runner per consult)
					hrt.push(Command{Type: "consult_start", Consult: t.ID})
				}
			case hrt != nil:
				e.goBG(func() { e.startGuest(t.ID) })
			case remote && rec.Launched > 0 && e.machineExists(host.MachineID):
				// its host's machine hasn't called in yet (or its chat isn't running here): the
				// machine's report decides (sweepGuests), with the grace an offline machine gets
				e.guestRuntime(t.ID, host.ID, host.MachineID)
				_ = e.st.RequeueMail(t.ID)
			default:
				gone := err != nil || !remote // (restore found no container of its host's here)
				e.goBG(func() {
					e.cutConsult(t.ID, "the container it ran in stopped while Switchboard restarted", gone)
				})
			}
		}
	}
}
