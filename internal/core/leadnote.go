package core

// What the user does to an agent directly in an app: deletes it, marks it done, stops it,
// archives it or brings it back. Its coordinator didn't do it and the agent doesn't say so,
// and a coordinator keeps the project's state in its own narrative: on 2026-12-06 the user
// deleted a bootstrap agent and its coordinator's todo list said "agent confirming" for 13
// minutes, until an unrelated report woke it.
//
// So the agent that started it (the nearest one left: a deleted agent's own agents go with
// it) gets a note, with changes made within leadNoteDelay in one. It's woken when it could be
// waiting on the agent (no report on its task yet) or keeps a todo list with open items;
// otherwise the note comes with its next turn. A turn the note started that ends with items
// still open and no update to the list gets one reminder. A deleted agent is also remembered
// for removedFor: the state note lists it, and a message to it says why it's gone.
//
// Not told here: what the coordinator did itself (its tools), what's told elsewhere (a dropped
// pending spawn, a crash, a merge, a loop stopped), and retention's deletes of chats archived
// long ago.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	changeDeleted  = "deleted"
	changeDone     = "marked done"
	changeStopped  = "stopped"
	changeArchived = "archived"
	changeRestored = "brought back"
)

// leadNoteDelay: changes the user makes with less than this between them go in one note
// (deleting three agents in a row costs the coordinator one turn, not three), held for at
// most leadNoteMax.
var (
	leadNoteDelay = 2 * time.Second
	leadNoteMax   = 10 * time.Second
)

// removedFor: how long a deleted agent is remembered (state note, messages to it).
const removedFor = time.Hour

// changeArchivedWorking: archived in the middle of a turn (archiving doesn't stop it).
const changeArchivedWorking = "archived while working"

// userChange is one thing the user did to an agent, as its coordinator is told.
type userChange struct {
	lead, id, label, title, what string
	helpers                      int  // its own agents that went with it (a delete, Done)
	waiting                      bool // it hadn't reported on its task: the coordinator may be waiting on it
	quiet                        bool // news only (brought back, put away already): never wakes
}

type removedAgent struct {
	lead, label, title string
	at                 time.Time
}

// leadNotes: changes not told yet, notes whose turn is checked for a todo update, and the
// agents deleted lately.
type leadNotes struct {
	mu      sync.Mutex
	pending map[string]*leadBatch // coordinator → changes
	noted   sync.Map              // coordinator → id of the note mail that woke it
	removed sync.Map              // agent → removedAgent
}

type leadBatch struct {
	changes     []userChange
	first, last time.Time
}

// changeOf is what t's coordinator is told of a change the user makes to it, read before the
// change is made (a deleted agent's records go with it); false when there's no one to tell.
func (e *Engine) changeOf(t *store.Thread, what string, quiet bool) (userChange, bool) {
	if t.Kind != "sub" || t.ParentID == "" || e.isTidy(t) || isConsult(t) { // (a consult's asker hears of its end itself: consult.go)
		return userChange{}, false
	}
	lead, err := e.st.Thread(t.ParentID)
	if err != nil || lead.DoneBy != "" {
		return userChange{}, false
	}
	c := userChange{lead: lead.ID, id: t.ID, label: e.agentLabel(t.ID), title: t.Title, what: what, quiet: quiet,
		waiting: t.DoneBy == "" && !e.reportedSinceTask(t)}
	if !c.waiting && (t.Archived || t.DoneBy != "") {
		c.quiet = true // put away already, after its report: tidying up, nothing it waits on
	}
	if what == changeDeleted || what == changeDone {
		if all, err := e.subtree(t); err == nil {
			c.helpers = len(all) - 1
		}
	}
	return c, true
}

// noteLead queues a change for its coordinator's note, sent once leadNoteDelay passes with no
// other change (or leadNoteMax after the first).
func (e *Engine) noteLead(c userChange) {
	now := time.Now()
	if c.what == changeDeleted {
		e.leads.removed.Store(c.id, removedAgent{lead: c.lead, label: c.label, title: c.title, at: e.now()})
	}
	e.leads.removed.Range(func(k, _ any) bool { _, _ = e.removedAgentOf(k.(string)); return true }) // (forgets old ones)
	e.leads.mu.Lock()
	if e.leads.pending == nil {
		e.leads.pending = map[string]*leadBatch{}
	}
	b := e.leads.pending[c.lead]
	start := b == nil
	if start {
		b = &leadBatch{first: now}
		e.leads.pending[c.lead] = b
	}
	b.changes, b.last = append(b.changes, c), now
	e.leads.mu.Unlock()
	if !start {
		return
	}
	e.goBG(func() {
		for {
			e.leads.mu.Lock()
			wait := min(leadNoteDelay-time.Since(b.last), leadNoteMax-time.Since(b.first))
			e.leads.mu.Unlock()
			if wait <= 0 {
				e.tellLead(c.lead)
				return
			}
			select {
			case <-time.After(wait):
			case <-e.bgCtx.Done():
				return
			}
		}
	})
}

// coalesce keeps one change per agent, the last, in the order they came: an agent archived
// and then deleted is told as deleted; one put away and brought back again isn't told at all.
func coalesce(cs []userChange) []userChange {
	var out []userChange
	at := map[string]int{}
	for _, c := range cs {
		i, ok := at[c.id]
		if !ok {
			at[c.id] = len(out)
			out = append(out, c)
			continue
		}
		prev := out[i]
		if c.what == changeRestored && prev.what != changeDeleted && prev.what != changeStopped {
			out[i].what = "" // (no net change)
			delete(at, c.id)
			continue
		}
		c.waiting = c.waiting || prev.waiting
		out[i] = c
	}
	return slices.DeleteFunc(out, func(c userChange) bool { return c.what == "" })
}

// tellLead sends a coordinator its note of the user's changes. It's woken when it may be
// waiting on one of the agents, or keeps open todos the news may settle; never one the user
// stopped or archived, or an automation's run (its run is over): those read it with their
// next turn.
func (e *Engine) tellLead(leadID string) {
	e.leads.mu.Lock()
	b := e.leads.pending[leadID]
	delete(e.leads.pending, leadID)
	e.leads.mu.Unlock()
	lead, err := e.st.Thread(leadID)
	if b == nil || err != nil || lead.DoneBy != "" {
		return
	}
	cs := coalesce(b.changes)
	if len(cs) == 0 {
		return
	}
	waiting, news := false, false
	var lines []string
	for _, c := range cs {
		waiting = waiting || c.waiting && !c.quiet
		news = news || !c.quiet
		lines = append(lines, "- "+changeLine(c))
	}
	open := e.openTodoLines(lead)
	canWake := !e.userStopped(lead) && !lead.Archived && lead.Automation == "" // (an idle pause is no reason to stay asleep)
	wake := canWake && (waiting || news && len(open) > 0)
	body := "[Switchboard] The user changed your agents themselves, in the app (not through you):\n" + strings.Join(lines, "\n") + "\n"
	if news {
		if len(open) > 0 {
			body += "Update your todo list now (your todo tool) for anything that waited on them: mark it completed or cancelled, " +
				"or keep it open with what's really left (save it as it is if nothing changes). "
		} else {
			body += "Don't wait on them for anything. "
		}
		body += "Don't redo their work, and start another agent for it only if the user asks. "
		if wake {
			body += "Tell the user in a line only if this changes your plan."
		}
	}
	kind := store.NoteMail
	if wake {
		kind = "system"
	}
	m := &store.Mail{ThreadID: lead.ID, FromThread: "system", Kind: kind, Body: strings.TrimSpace(body)}
	if err := e.st.PutMail(m); err != nil {
		return
	}
	if !wake {
		if rt := e.liveRuntime(lead.ID); rt != nil && news && canWake {
			rt.signal() // (ends a wait_for_messages; a note starts no turn)
		}
		return
	}
	if waiting && len(open) > 0 {
		e.leads.noted.Store(lead.ID, m.ID) // its turn is checked for a todo update (leadTodosLeftOpen)
	}
	e.wake(lead.ID)
}

func changeLine(c userChange) string {
	who := c.label
	if c.title != "" {
		who += fmt.Sprintf(" (%q)", stateLine(c.title, 80))
	}
	with := ""
	if c.helpers > 0 {
		with = fmt.Sprintf(" and its %d agent(s)", c.helpers)
	}
	switch c.what {
	case changeDeleted:
		return "deleted " + who + with + ", with branches and workspaces: it's gone, don't message it."
	case changeDone:
		return "marked " + who + with + " done: finished as far as the user is concerned; don't give it more work."
	case changeStopped:
		return "stopped " + who + ": its turn was cut short, and the messages, timers and questions it waited on were dropped. " +
			"Don't message it to carry on unless the user asks."
	case changeArchived:
		return "archived " + who + ": put away as finished; don't give it more work unless the user asks."
	case changeArchivedWorking:
		return "archived " + who + " while it was still working (that doesn't stop it): it may still report."
	case changeRestored:
		return "brought " + who + " back from the archive."
	}
	return c.what + " " + who + "."
}

// leadTodosLeftOpen: a coordinator's turn ended after the user's changes woke it. If the note
// was handed to it in that turn and its todo list still shows open items it didn't update
// since, it's reminded once (not when it's waiting for the user, or on a timer).
func (e *Engine) leadTodosLeftOpen(t *store.Thread, stopReason string) {
	v, ok := e.leads.noted.Load(t.ID)
	if !ok {
		return
	}
	note := v.(int64)
	cur, err := e.st.Thread(t.ID)
	if err != nil {
		e.leads.noted.Delete(t.ID)
		return
	}
	if e.busy(cur.ID) || working(cur) {
		return // a turn under way (the note's, maybe): its end looks
	}
	state, err := e.st.MailState(note)
	if err != nil || state == 0 || state == store.MailInFlight {
		return // not handed to it yet: a later turn has it
	}
	e.leads.noted.Delete(t.ID)
	if state < 0 || stopReason != "end_turn" || cur.Status != "idle" || cur.DoneBy != "" {
		return // dropped (the user stopped it), or the turn didn't end normally
	}
	if qs, _ := e.st.OpenQuestions(cur.ID); len(qs) > 0 || e.hasTimers(cur.ID) {
		return // its open items wait for the user's answer, or its timer
	}
	if n, _ := e.st.PendingMail(cur.ID); n > 0 {
		return // a turn comes anyway (a plain chat's own todo reminder, maybe: one is enough)
	}
	if evs, _ := e.st.RecentEvents(cur.ID, []string{"todo_update"}, 1); len(evs) > 0 && evs[len(evs)-1].ID > e.handedOver(cur.ID, note) {
		return // it updated the list after it read the note
	}
	open := e.openTodoLines(cur)
	if len(open) == 0 {
		return
	}
	body := fmt.Sprintf("[Switchboard] The user changed your agents (the note above), and your todo list still shows open items you "+
		"didn't update since: %s. Update it now with your todo tool for what those changes settled: completed, cancelled, or still "+
		"open with what's left (if nothing changed, save it as it is). Don't redo any work: just update the list.", strings.Join(open, "; "))
	if err := e.st.PutMail(&store.Mail{ThreadID: cur.ID, FromThread: "system", Kind: "system", Body: body}); err == nil {
		if v, ok := e.todoTold.LoadAndDelete(cur.ID); ok { // (one reminder is enough: todocheck.go)
			_ = e.st.TellTodoFacts(cur.ID, v.([]string), e.now().UnixMilli())
		}
		e.wake(cur.ID)
	}
}

// handedOver: the event that handed mail id to the chat (a turn started with it, or it was
// taken mid-turn); else the chat's latest turn start.
func (e *Engine) handedOver(threadID string, id int64) int64 {
	evs, _ := e.st.RecentEvents(threadID, []string{"run_started", "interjected"}, 40)
	var last int64
	for i := len(evs) - 1; i >= 0; i-- {
		var p struct {
			MailIDs []int64 `json:"mail_ids"`
		}
		if json.Unmarshal(evs[i].Payload, &p) == nil && slices.Contains(p.MailIDs, id) {
			return evs[i].ID
		}
		if last == 0 && evs[i].Type == "run_started" {
			last = evs[i].ID
		}
	}
	return last
}

// removedAgentOf: an agent deleted lately, if id is one.
func (e *Engine) removedAgentOf(id string) (removedAgent, bool) {
	v, ok := e.leads.removed.Load(id)
	if !ok {
		return removedAgent{}, false
	}
	r := v.(removedAgent)
	if e.now().Sub(r.at) > removedFor {
		e.leads.removed.Delete(id)
		return removedAgent{}, false
	}
	return r, true
}

// removedLately: the state note's lines for a coordinator's agents the user deleted lately.
func (e *Engine) removedLately(leadID string) []string {
	var gone []removedAgent
	e.leads.removed.Range(func(k, _ any) bool {
		if r, ok := e.removedAgentOf(k.(string)); ok && r.lead == leadID {
			gone = append(gone, r)
		}
		return true
	})
	slices.SortFunc(gone, func(a, b removedAgent) int { return b.at.Compare(a.at) }) // (newest first)
	var rows []string
	for _, r := range gone {
		row := "- " + r.label
		if r.title != "" {
			row += fmt.Sprintf(" (%q)", stateLine(r.title, 60))
		}
		rows = append(rows, row+", "+since(r.at.UnixMilli())+" ago")
	}
	return rows
}

// UserStop is the user's Stop (an app's). The chat's coordinator is told when the stop takes
// something away: a turn, messages, a timer or a question it waited on, or an agent that hadn't
// reported on its task yet (its own agents may be at work). An idle agent that had reported
// changes nothing it counts on.
func (e *Engine) UserStop(id string, tree bool) error {
	t, err := e.st.Thread(id)
	if err != nil {
		return err
	}
	n, _ := e.st.PendingMail(t.ID)
	qs := e.stoppableQuestions(t.ID)
	c, tell := e.changeOf(t, changeStopped, false)
	busy := working(t) || e.busy(t.ID) || n > 0 || len(qs) > 0 || e.hasTimers(t.ID) || c.waiting && t.Status != "stopped"
	e.markUserStopped(t.ID, tree)
	if err := e.Stop(id, tree); err != nil {
		return err
	}
	if tell && busy {
		e.noteLead(c)
	}
	return nil
}

// UserMarkDone is the user's Done (an app's): the chat's coordinator is told, unless Done was
// refused or the chat was done already.
func (e *Engine) UserMarkDone(ctx context.Context, id string, discard bool) (*DoneResult, error) {
	var c userChange
	tell := false
	if t, err := e.st.Thread(id); err == nil && t.DoneBy == "" {
		c, tell = e.changeOf(t, changeDone, false)
	}
	res, err := e.MarkDone(ctx, id, "user", discard)
	if err == nil && tell && slices.Contains(append(res.Done, res.Later...), id) {
		e.noteLead(c)
	}
	return res, err
}

// UserSetArchived is the user's archive, or bring back (an app's): the chat's coordinator is
// told (of a chat brought back with its next turn).
func (e *Engine) UserSetArchived(id string, archived bool) error {
	t, err := e.st.Thread(id)
	if err != nil {
		return err
	}
	what, quiet := changeArchived, false
	if !archived {
		what, quiet = changeRestored, true
	} else if working(t) || e.busy(t.ID) {
		what = changeArchivedWorking
	}
	c, tell := e.changeOf(t, what, quiet)
	if what == changeArchivedWorking {
		c.waiting, c.quiet = false, true // (it goes on, and reports as usual: news for that turn)
	}
	if err := e.SetArchived(id, archived); err != nil {
		return err
	}
	if tell && t.Archived != archived {
		e.noteLead(c)
	}
	return nil
}

// The user's Stop is kept apart from an idle pause (both leave a chat "stopped"): Switchboard
// doesn't restart for its own notes a chat the user stopped, but does one it paused itself.
// It lasts until the chat's next turn starts (setStatus). A coordinator's stop_agent marks its
// agent the same way (stopped on purpose: spawnguard.go); readers word it as "stopped".
func userStoppedKey(id string) string { return "user_stopped:" + id }

func (e *Engine) markUserStopped(id string, tree bool) {
	_ = e.st.SetSetting(userStoppedKey(id), "1")
	if tree {
		kids, _ := e.st.Children(id)
		for _, k := range kids {
			e.markUserStopped(k.ID, true)
		}
	}
}

// userStopped: the chat is stopped, and the user stopped it.
func (e *Engine) userStopped(t *store.Thread) bool {
	return t.Status == "stopped" && e.st.Setting(userStoppedKey(t.ID)) == "1"
}
