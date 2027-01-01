package core

// A todo list is text its agent rewrites; Switchboard's records say what became of the work.
// Here the two are compared, without a model: an open item whose agent stopped, finished or
// never was says so beside it, in the coordinator's state note and in the apps (a coordinator's
// list holds the work of agents at work or with a request open: the user's rule, 2026-12-31).
//
// A coordinator that leaves such an item as it was is told once: at the end of a turn that
// was shown the fact, or by a sweep every 5 minutes when it sits idle. Only a new fact wakes
// it, at most once an hour, and never while it waits for the user, a timer or a message.
//
// Switchboard changes one thing itself: an item linked to its agents (spawn_agent's todo) is
// completed once their requests are merged and they're done. Nothing is ever cancelled.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	todoFactAge   = 10 * time.Minute // the sweep leaves a new fact to the events that follow it
	todoWakeEvery = time.Hour
	todoSweepFor  = 7 * 24 * time.Hour // chats quiet for longer aren't woken
	todoSeen      = 1                  // told: it saw the fact itself and updated its list (no wake)
)

const (
	todoWaiting  = "waiting"
	todoPaused   = "paused"
	todoOutdated = "outdated"
)

// todoCheck is what the records say of an open item (nil: at work, or nothing to say).
type todoCheck struct {
	State string `json:"state"`
	Why   string `json:"why"`

	rec   string   // the same for the coordinator, naming the agent
	facts []string // what it can be told of; none when the item is rightly open
	none  bool     // no agent at all
}

// checkedTodo is an item as the apps get it.
type checkedTodo struct {
	todoItem
	Check *todoCheck `json:"check,omitempty"`
}

// todoRecords is a project's records, read once for all its lists.
type todoRecords struct {
	threads map[string]*store.Thread
	kids    map[string][]*store.Thread
	prs     []store.PullRequest // newest first
	asking  map[string]bool
	timers  map[string]bool
	mail    map[string]int
}

func (e *Engine) todoRecordsOf(projectID string) (*todoRecords, error) {
	r := &todoRecords{threads: map[string]*store.Thread{}, kids: map[string][]*store.Thread{}, asking: map[string]bool{}, timers: map[string]bool{}}
	ts, err := e.st.Threads(projectID)
	if err != nil {
		return nil, err
	}
	for i := range ts {
		r.threads[ts[i].ID] = &ts[i]
		r.kids[ts[i].ParentID] = append(r.kids[ts[i].ParentID], &ts[i])
	}
	if r.prs, err = e.st.PullRequests(projectID, ""); err != nil {
		return nil, err
	}
	asked, err := e.st.Inbox(true)
	if err != nil {
		return nil, err
	}
	for i := range asked {
		if !isRuleQuestion(&asked[i]) {
			r.asking[asked[i].ThreadID] = true
		}
	}
	tms, err := e.st.ProjectTimers(projectID)
	if err != nil {
		return nil, err
	}
	for _, tm := range tms {
		r.timers[tm.ThreadID] = true
	}
	r.mail, err = e.st.PendingMailCounts()
	return r, err
}

// under: any of a chat's agents, and theirs, is so.
func (r *todoRecords) under(id string, is func(*store.Thread) bool) bool {
	for _, k := range r.kids[id] {
		if is(k) || r.under(k.ID, is) {
			return true
		}
	}
	return false
}

func (e *Engine) todoWorking(r *todoRecords, t *store.Thread) bool {
	return working(t) || e.busy(t.ID) || r.mail[t.ID] > 0 && t.Status != "error" && !e.userStopped(t)
}

// todoWaits is what a chat that isn't in a turn waits for ("" nothing), its request aside.
func (e *Engine) todoWaits(r *todoRecords, t *store.Thread) string {
	asking := func(k *store.Thread) bool { return r.asking[k.ID] }
	switch {
	case asking(t) || r.under(t.ID, asking):
		return "Waiting for your answer"
	case e.ModelWaitOf(t.ID) != nil:
		return "Waiting for its model"
	case r.timers[t.ID]:
		return "Waiting on a timer"
	}
	return ""
}

func (r *todoRecords) openPR(id string) *store.PullRequest {
	for i := range r.prs {
		if r.prs[i].ThreadID == id && r.prs[i].State == "open" {
			return &r.prs[i]
		}
	}
	return nil
}

func prIs(pr *store.PullRequest) string {
	how := map[string]string{"open": "is open", "merged": "was merged", "closed": "was closed without merging"}[pr.State]
	return fmt.Sprintf("PR #%d %s", pr.Number, how)
}

func prFact(pr *store.PullRequest) string {
	return fmt.Sprintf("%s:%s#%d", pr.State, pr.Repo, pr.Number)
}

// agentTodo is what an agent makes of the item it's for; nil while it's at work.
func (e *Engine) agentTodo(r *todoRecords, id string) *todoCheck {
	t := r.threads[id]
	if t == nil {
		return &todoCheck{State: todoOutdated, Why: "Its agent was deleted", rec: "agent " + id + " was deleted", facts: []string{"deleted:" + id}}
	}
	if e.todoWorking(r, t) || r.under(id, func(k *store.Thread) bool { return e.todoWorking(r, k) }) {
		return nil
	}
	if why := e.todoWaits(r, t); why != "" {
		return &todoCheck{State: todoWaiting, Why: why, rec: "agent " + id + ": " + lowerFirst(why)}
	}
	turn := int64(0)
	if evs, _ := e.st.RecentEvents(id, []string{"run_started"}, 1); len(evs) > 0 {
		turn = evs[0].ID
	}
	open := r.openPR(id)
	halted := func(what, fact string) *todoCheck {
		c := &todoCheck{State: todoPaused, Why: "Its agent " + what, rec: "agent " + id + " " + what}
		if open == nil {
			c.facts = []string{fmt.Sprintf("%s:%s:%d", fact, id, turn)}
		}
		return c
	}
	finished := t.DoneBy != "" || doneRequestOf(t) != nil || t.Archived || t.Status == "done"
	switch {
	case finished && open == nil:
	case e.userStopped(t):
		return halted("was stopped", "stopped")
	case t.Status == "error":
		return halted("stopped on an error", "error")
	}
	if open != nil {
		return &todoCheck{State: todoWaiting, Why: prIs(open), rec: prIs(open)}
	}
	var last *store.PullRequest
	for i := range r.prs {
		if pr := &r.prs[i]; pr.ThreadID == id && (last == nil || pr.State == "closed" && last.State != "closed") { // (one closed needs a decision)
			last = pr
		}
	}
	if !finished && !e.reportedSinceTask(t) && (last == nil || last.State != "closed") {
		return halted("is idle", "idle")
	}
	if last != nil {
		return &todoCheck{State: todoOutdated, Why: prIs(last), rec: prIs(last), facts: []string{prFact(last)}}
	}
	return &todoCheck{State: todoOutdated, Why: "Its agent has finished", rec: "agent " + id + " has finished", facts: []string{fmt.Sprintf("finished:%s:%d", id, turn)}}
}

func lowerFirst(s string) string { return strings.ToLower(s[:1]) + s[1:] }

var (
	todoAgentRef = lazyRegexp(`\bt[0-9a-f]{10}\b`)
	todoPullRef  = lazyRegexp(`(?:/pull/|/merge_requests/|!|([\w.-]*)\s*#)(\d+)\b`)
	todoPullWord = lazyRegexp(`(?i)\b(?:prs?|(?-i:MRs?)|(?:pull|merge) requests?|(issues?))\b`)
	todoNumber   = lazyRegexp(`^\s*[#!]?\d`) // (the word belongs to this one)
)

// pullsIn: the project's requests an item names, by link or number ("PR #9", "app#9"; not
// "issue #9"). A number several repositories have counts for the ones the item names; else
// it's unclear.
func (r *todoRecords) pullsIn(text string) (prs []*store.PullRequest, unclear bool) {
	says := func(at int) bool { // the last such word before a number is a request's, or else the next one ("#9 (PR)")
		if all := todoPullWord.get().FindAllStringSubmatch(text[:at], -1); len(all) > 0 {
			return all[len(all)-1][1] == ""
		}
		next := todoPullWord.get().FindStringSubmatchIndex(text[at:])
		return next != nil && next[2] < 0 && !todoNumber.get().MatchString(text[at+next[1]:])
	}
	names := map[string]bool{}
	for _, pr := range r.prs {
		if repo := strings.ToLower(pr.Repo); !names[repo] {
			names[repo] = hasWord(text, repo)
		}
	}
	for _, m := range todoPullRef.get().FindAllStringSubmatchIndex(text, -1) {
		num := text[m[4]:m[5]]
		if m[2] >= 0 && !names[strings.ToLower(text[m[2]:m[3]])] && !says(m[4]) {
			continue
		}
		n, _ := strconv.Atoi(num)
		var all, named []*store.PullRequest
		repos := map[string]bool{}
		for i := range r.prs {
			pr := &r.prs[i]
			if pr.Number != n {
				continue
			}
			all, repos[pr.Repo] = append(all, pr), true
			if pr.URL != "" && strings.Contains(text, pr.URL) || names[strings.ToLower(pr.Repo)] {
				named = append(named, pr)
			}
		}
		switch {
		case len(named) > 0:
			prs = append(prs, named...)
		case len(repos) > 1:
			unclear = true
		default:
			prs = append(prs, all...)
		}
	}
	return prs, unclear
}

// hasWord: text has this name, any case, not as part of a longer one.
func hasWord(text, name string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(text, func(c rune) bool {
		return c != '-' && c != '_' && c != '.' && !unicode.IsLetter(c) && !unicode.IsDigit(c)
	}), func(w string) bool { return strings.EqualFold(strings.Trim(w, "."), name) })
}

// joinTodo combines what an item's agents (or requests) say: one at work leaves the item
// alone, one that waits keeps it, then one that halted.
func joinTodo(cs []*todoCheck) *todoCheck {
	rank := map[string]int{todoWaiting: 0, todoPaused: 1, todoOutdated: 2}
	var out *todoCheck
	var facts, recs []string
	for _, c := range cs {
		if c == nil {
			return nil
		}
		facts = append(facts, c.facts...)
		if len(c.facts) > 0 && !slices.Contains(recs, c.rec) {
			recs = append(recs, c.rec)
		}
		if out == nil || rank[c.State] < rank[out.State] {
			out = c
		}
	}
	if out == nil {
		return nil
	}
	j := *out
	if j.facts = nil; len(out.facts) > 0 {
		j.facts, j.rec = facts, strings.Join(recs, "; ")
	}
	return &j
}

// checkTodos is what the records say of each item of a chat's list (nil: nothing).
func (e *Engine) checkTodos(r *todoRecords, t *store.Thread, items []todoItem) []*todoCheck {
	out := make([]*todoCheck, len(items))
	links, err := e.st.TodoLinks(t.ID)
	if err != nil {
		return out
	}
	agents := map[string][]string{}
	for _, l := range links {
		agents[l.Item] = append(agents[l.Item], l.Agent)
	}
	lead := t.Kind == "orchestrator"
	current, _ := currentTodo(items)
	own := false // (a chat's own state goes on the step it's on, once)
	for i, it := range items {
		if it.Status != "pending" && it.Status != "in_progress" {
			continue
		}
		ids := slices.Clone(agents[store.TodoKey(it.Content)])
		if !lead && len(ids) == 0 { // its own work, not an agent's
			if it.Content == current && !own {
				out[i], own = e.ownTodo(r, t), true
			}
			continue
		}
		for _, id := range todoAgentRef.get().FindAllString(it.Content, -1) {
			if k := r.threads[id]; k != nil && k.ID != t.ID && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if slices.ContainsFunc(ids, func(id string) bool { return !e.agentGone(id) }) {
			ids = slices.DeleteFunc(ids, e.agentGone)
		}
		var cs []*todoCheck
		for _, id := range ids {
			if strings.HasPrefix(id, "ps_") {
				if _, err := e.st.PendingSpawn(id); err == nil {
					cs = append(cs, &todoCheck{State: todoWaiting, Why: "Waiting for a free agent slot"})
				} else if !errors.Is(err, store.ErrNotFound) {
					cs = append(cs, nil)
				}
				continue // (dropped: no agent)
			}
			cs = append(cs, e.agentTodo(r, id))
		}
		if len(ids) == 0 {
			prs, unclear := r.pullsIn(it.Content)
			if unclear {
				continue
			}
			for _, pr := range prs {
				if pr.State != "open" {
					cs = append(cs, &todoCheck{State: todoOutdated, Why: prIs(pr), rec: prIs(pr), facts: []string{prFact(pr)}})
				} else if c := e.agentTodo(r, pr.ThreadID); c == nil || c.State != todoOutdated {
					cs = append(cs, c)
				} else { // (its agent is deleted, or finished: the request is still to land)
					cs = append(cs, &todoCheck{State: todoWaiting, Why: prIs(pr), rec: prIs(pr)})
				}
			}
		}
		if len(cs) == 0 {
			out[i] = &todoCheck{State: todoOutdated, Why: "No agent is working on this", rec: "no agent of yours is linked to it or named in it", none: true}
			continue
		}
		out[i] = joinTodo(cs)
	}
	return out
}

// ownTodo is why the step a chat is on itself stands still (nil: it's at work).
func (e *Engine) ownTodo(r *todoRecords, t *store.Thread) *todoCheck {
	if e.todoWorking(r, t) {
		return nil
	}
	c := &todoCheck{State: todoWaiting, Why: e.todoWaits(r, t)}
	switch pr := r.openPR(t.ID); {
	case c.Why != "":
	case t.DoneBy != "" || doneRequestOf(t) != nil:
		c.State, c.Why = todoOutdated, "The agent has finished"
	case r.under(t.ID, func(k *store.Thread) bool { return e.todoWorking(r, k) }):
		c.Why = "Waiting for its agents"
	case e.userStopped(t):
		c.State, c.Why = todoPaused, "Stopped"
	case t.Status == "error":
		c.State, c.Why = todoPaused, "Stopped on an error"
	case pr != nil:
		c.Why = prIs(pr)
	case e.askedInText(t.ID):
		c.Why = "Waiting for your reply"
	default:
		c.State, c.Why = todoPaused, "Nothing is running"
	}
	return c
}

// askedInText: the chat's last words asked the user something.
func (e *Engine) askedInText(threadID string) bool {
	evs, _ := e.st.RecentEvents(threadID, []string{"assistant_text"}, 1)
	var p struct{ Text string }
	return len(evs) > 0 && json.Unmarshal(evs[0].Payload, &p) == nil && strings.HasSuffix(strings.TrimSpace(p.Text), "?")
}

// todoChecks reads the records for one chat's list.
func (e *Engine) todoChecks(t *store.Thread, items []todoItem) []*todoCheck {
	if open, _ := currentTodo(items); open == "" {
		return make([]*todoCheck, len(items))
	}
	r, err := e.todoRecordsOf(t.ProjectID)
	if err != nil {
		log.Printf("chat %s: todo check: %v", t.ID, err)
		return make([]*todoCheck, len(items))
	}
	return e.checkTodos(r, t, items)
}

// ---------- the apps ----------

// CheckedTodos is a chat's list as the apps show it: each open item with what the records say.
func (e *Engine) CheckedTodos(t *store.Thread) (json.RawMessage, error) {
	raw, err := e.st.Todos(t.ID)
	items := e.todosOf(t)
	if err != nil || len(items) == 0 {
		return raw, err
	}
	return json.Marshal(shownTodos(t, items, e.todoChecks(t, items)))
}

func shownTodos(t *store.Thread, items []todoItem, checks []*todoCheck) []checkedTodo {
	out := make([]checkedTodo, len(items))
	for i, it := range items {
		c := checks[i]
		if c != nil && c.none && working(t) { // (it may be about to start the agent)
			c = nil
		}
		out[i] = checkedTodo{it, c}
	}
	return out
}

// emitTodoChecks tells the apps of the lists in a project that read differently now though
// nobody wrote them: a todo_update that isn't stored.
func (e *Engine) emitTodoChecks(projectID string) {
	ids, err := e.st.TodoChats(projectID, time.Now().Add(-time.Hour).UnixMilli())
	if err != nil || len(ids) == 0 {
		return
	}
	r, err := e.todoRecordsOf(projectID)
	if err != nil {
		return
	}
	for _, id := range ids {
		t := r.threads[id]
		if t == nil {
			continue
		}
		e.emitTodoCheck(r, t)
	}
}

func (e *Engine) emitTodoCheck(r *todoRecords, t *store.Thread) {
	l := e.lock("todos:" + t.ID) // (never an older list after a newer one)
	l.Lock()
	defer l.Unlock()
	items := e.todosOf(t)
	list := shownTodos(t, items, e.checkTodos(r, t, items))
	shown, _ := json.Marshal(map[string]any{"items": list})
	sent := e.mask(t.ProjectID, shown)
	e.emitMu.Lock() // (todoShown is always what went out last)
	defer e.emitMu.Unlock()
	prev, was := e.todoShown.Load(t.ID)
	if was && prev.(string) == string(shown) {
		return
	}
	e.todoShown.Store(t.ID, string(shown))
	if was || slices.ContainsFunc(list, func(it checkedTodo) bool { return it.Check != nil }) {
		e.hub.Publish(&store.Event{ProjectID: t.ProjectID, ThreadID: t.ID, Type: "todo_update", Payload: sent, Ephemeral: true})
	}
}

// liveTodos is what the apps get of a list its agent wrote: with the checks, which the stored
// event doesn't have (nil: nothing to add). Called before emitMu: it reads the records.
func (e *Engine) liveTodos(ev *store.Event) json.RawMessage {
	if ev.Type != "todo_update" {
		return nil
	}
	t, err := e.st.Thread(ev.ThreadID)
	var p struct{ Items []todoItem }
	if err != nil || json.Unmarshal(ev.Payload, &p) != nil {
		return nil
	}
	items := e.todosOf(t) // (the event's words may have a secret masked, and no longer match a link)
	if len(items) == 0 || len(items) != len(p.Items) {
		return nil
	}
	raw, err := json.Marshal(map[string]any{"items": shownTodos(t, p.Items, e.todoChecks(t, items))})
	if err != nil {
		return nil
	}
	return e.mask(ev.ProjectID, raw)
}

// publishList sends an event to the apps, live in place of its payload when there's one.
func (e *Engine) publishList(ev *store.Event, live json.RawMessage) {
	if live != nil {
		c := *ev
		c.Payload = live
		e.hub.Publish(&c)
	} else {
		e.hub.Publish(ev)
	}
	e.listPublished(ev, live)
}

// listPublished: a list went out; the checks are looked at again once things settle.
func (e *Engine) listPublished(ev *store.Event, live json.RawMessage) {
	if ev.Type == "todo_update" {
		e.todoShown.Delete(ev.ThreadID)
		if live != nil {
			e.todoShown.Store(ev.ThreadID, string(live))
		}
		e.workChanged(ev.ProjectID, ev.Type)
	}
}

// ---------- telling the coordinator ----------

// todoNews is an item the coordinator can be told of.
type todoNews struct {
	item  string
	check *todoCheck
}

// todoNewsOf: the items the records contradict, each with the facts that say so. That an item
// has no agent is one fact for the whole list, new again with the user's next message: an item
// is reworded too easily to count each wording.
func (e *Engine) todoNewsOf(r *todoRecords, t *store.Thread) []todoNews {
	items := e.todosOf(t)
	var out []todoNews
	for i, c := range e.checkTodos(r, t, items) {
		if c != nil && c.none {
			var msg int64
			if evs, _ := e.st.RecentEvents(t.ID, []string{"user_message"}, 1); len(evs) > 0 {
				msg = evs[0].ID
			}
			c.facts = []string{fmt.Sprintf("none:%d", msg)}
		}
		if c != nil && len(c.facts) > 0 {
			out = append(out, todoNews{items[i].Content, c})
		}
	}
	return out
}

func newsFacts(news []todoNews) []string {
	var out []string
	for _, n := range news {
		out = append(out, n.check.facts...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// stateTodos is the coordinator's list for its state note, each open item with the fact the
// records add. What it's shown is kept until its turn ends (todosIgnored).
func (e *Engine) stateTodos(t *store.Thread) string {
	items := e.todosOf(t)
	r, err := e.todoRecordsOf(t.ProjectID)
	if err != nil {
		return stateOwnTodos(items)
	}
	e.todoTold.Store(t.ID, newsFacts(e.todoNewsOf(r, t)))
	return stateOwnTodos(withRecords(items, e.checkTodos(r, t, items)))
}

func withRecords(items []todoItem, checks []*todoCheck) []todoItem {
	out := slices.Clone(items)
	for i, c := range checks {
		if c != nil && c.rec != "" {
			out[i].note = " (records: " + c.rec + ")"
		}
	}
	return out
}

// todosIgnored: a coordinator's turn ended. What it was shown and left as it was is told once;
// a list it updated is its own judgement of what it was shown.
func (e *Engine) todosIgnored(t *store.Thread, stopReason string) {
	v, ok := e.todoTold.LoadAndDelete(t.ID)
	if !ok || t.Kind != "orchestrator" || stopReason != "end_turn" {
		return
	}
	shown := v.([]string)
	if len(shown) == 0 {
		return
	}
	var turn int64
	if evs, _ := e.st.RecentEvents(t.ID, []string{"run_started"}, 1); len(evs) > 0 {
		turn = evs[0].ID
	}
	if e.updatedList(t.ID, turn) {
		_ = e.st.TellTodoFacts(t.ID, shown, todoSeen)
		return
	}
	r, err := e.todoRecordsOf(t.ProjectID)
	if err != nil {
		return
	}
	e.tellTodos(t.ID, r, func(fact string, _ store.TodoFact) bool { return slices.Contains(shown, fact) })
}

// updatedList: the chat wrote its list since that event (a tick made for it doesn't count).
func (e *Engine) updatedList(threadID string, since int64) bool {
	evs, _ := e.st.RecentEvents(threadID, []string{"todo_update"}, 20)
	links, _ := e.st.TodoLinks(threadID)
	return slices.ContainsFunc(evs, func(ev store.Event) bool {
		return ev.ID > since && !slices.ContainsFunc(links, func(l store.TodoLink) bool { return l.Ticked == ev.ID })
	})
}

// sweepTodos looks at every coordinator's list: a tick a merge still owes it, then what it
// hasn't been told.
func (e *Engine) sweepTodos() {
	now := e.now()
	ids, err := e.st.TodoChatsSince(now.Add(-todoSweepFor).UnixMilli())
	if err != nil {
		return
	}
	records := map[string]*todoRecords{}
	for _, id := range ids {
		e.tickMerged(id)
		t, err := e.st.Thread(id)
		if err != nil {
			continue
		}
		r := records[t.ProjectID]
		if r == nil {
			if r, err = e.todoRecordsOf(t.ProjectID); err != nil {
				continue
			}
			records[t.ProjectID] = r
		}
		e.tellTodos(id, r, func(_ string, f store.TodoFact) bool { return now.Sub(time.UnixMilli(f.Seen)) >= todoFactAge })
	}
}

// tellTodos wakes an idle coordinator for the facts it hasn't been told, all in one message.
func (e *Engine) tellTodos(id string, r *todoRecords, due func(string, store.TodoFact) bool) {
	l := e.lock("todotell:" + id)
	l.Lock()
	defer l.Unlock()
	t, err := e.st.Thread(id)
	if err != nil || t.Kind != "orchestrator" {
		return
	}
	news := e.todoNewsOf(r, t)
	seen, err := e.st.SeeTodoFacts(id, newsFacts(news), e.now().UnixMilli())
	if err != nil || !e.todoFree(r, t) {
		return
	}
	busy := r.under(id, func(k *store.Thread) bool {
		return e.todoWorking(r, k) || !k.Archived && e.todoWaits(r, k) != "" || r.openPR(k.ID) != nil
	})
	if ps, err := e.st.PendingSpawns(id); err != nil || len(ps) > 0 {
		busy = true
	}
	news = slices.DeleteFunc(news, func(n todoNews) bool {
		if n.check.none && busy { // (what's under way wakes it, and its state note shows the item)
			return true
		}
		return !slices.ContainsFunc(n.check.facts, func(f string) bool { return seen[f].Told == 0 && due(f, seen[f]) })
	})
	if len(news) == 0 {
		return
	}
	lines := make([]string, 0, len(news))
	for _, n := range news {
		lines = append(lines, fmt.Sprintf("- %q: %s", stateLine(n.item, 120), n.check.rec))
	}
	body := "[Switchboard] Your todo list still has open items that Switchboard's records contradict:\n" + strings.Join(clipList(lines, 10), "\n") +
		"\nThe list is for work an agent of yours is doing or has a request open for. Update it now with your todo tool: complete what's done, " +
		"cancel or drop the rest, and put the agent's id in an item one is still at work on. Don't redo any work for this, and write to the user only if your plan changes."
	// told first: a wake repeated is worse than one lost (the state note shows it anyway)
	if err := e.st.TellTodoFacts(id, newsFacts(news), e.now().UnixMilli()); err != nil {
		return
	}
	if err := e.st.PutMail(&store.Mail{ThreadID: id, FromThread: "system", Kind: "system", Body: body}); err == nil {
		log.Printf("chat %s: told of %d outdated todo item(s)", id, len(news))
		e.wake(id)
	}
}

// todoFree: the chat may be woken for its list: idle, waiting for nothing, and not woken for
// it within the hour.
func (e *Engine) todoFree(r *todoRecords, t *store.Thread) bool {
	if t.Status != "idle" && t.Status != "stopped" || e.userStopped(t) || e.busy(t.ID) || t.Archived || t.DoneBy != "" || t.Automation != "" {
		return false
	}
	if r.mail[t.ID] > 0 || r.asking[t.ID] || r.timers[t.ID] || e.ModelWaitOf(t.ID) != nil || e.askedInText(t.ID) {
		return false
	}
	last, err := e.st.TodoFactsTold(t.ID)
	return err == nil && e.now().Sub(time.UnixMilli(last)) >= todoWakeEvery
}

// ---------- links ----------

// linkTodo links a todo item to the agent (or pending spawn) started for it; it returns what
// to tell the chat ("" when its list has the item).
func (e *Engine) linkTodo(t *store.Thread, content, agent string) string {
	if content = strings.TrimSpace(content); content == "" {
		return ""
	}
	content = capTodos([]todoItem{{Content: content}})[0].Content
	l := e.lock("todos:" + t.ID)
	l.Lock()
	defer l.Unlock()
	if err := e.st.LinkTodo(t.ID, content, agent); err != nil {
		log.Printf("chat %s: link todo: %v", t.ID, err)
		return " Its todo item couldn't be linked: put its id in the item."
	}
	_, _ = e.todoLinks(t.ID) // (one it replaces goes)
	key := store.TodoKey(content)
	if slices.ContainsFunc(e.todosOf(t), func(it todoItem) bool { return store.TodoKey(it.Content) == key }) {
		return ""
	}
	return fmt.Sprintf(" Your todo list may not have the item %q: unless you just wrote it, add it in exactly these words, or the link has nothing to tick.", clip(content, 120))
}

// agentGone: a linked agent was deleted, or its pending spawn dropped.
func (e *Engine) agentGone(id string) bool {
	var err error
	if strings.HasPrefix(id, "ps_") {
		_, err = e.st.PendingSpawn(id)
	} else {
		_, err = e.st.Thread(id)
	}
	return errors.Is(err, store.ErrNotFound)
}

// todoLinks are a chat's links, without those to an agent that's gone (deleted, or a pending
// spawn dropped) when another has its item: those are removed. (Under the list's lock.)
func (e *Engine) todoLinks(id string) ([]store.TodoLink, error) {
	links, err := e.st.TodoLinks(id)
	if err != nil {
		return nil, err
	}
	gone, held := make([]bool, len(links)), map[string]bool{}
	for i, l := range links {
		gone[i] = e.agentGone(l.Agent)
		held[l.Item] = held[l.Item] || !gone[i]
	}
	var out []store.TodoLink
	for i, l := range links {
		if gone[i] && held[l.Item] && e.st.UnlinkTodoAgent(id, l.Item, l.Agent) == nil {
			continue
		}
		out = append(out, l)
	}
	return out, nil
}

// tickAbove looks at the lists of every chat above one whose request merged: an agent's own
// agents hold its tick.
func (e *Engine) tickAbove(t *store.Thread) {
	for id := t.ParentID; id != ""; {
		e.tickMerged(id)
		up, err := e.st.Thread(id)
		if err != nil {
			return
		}
		id = up.ParentID
	}
}

// tickMerged completes the items whose agents are all done with every request of theirs merged.
func (e *Engine) tickMerged(id string) {
	l := e.lock("todos:" + id)
	l.Lock()
	defer l.Unlock()
	links, err := e.todoLinks(id)
	if err != nil || !slices.ContainsFunc(links, func(l store.TodoLink) bool { return l.Ticked == 0 }) {
		return
	}
	landed, over, owed := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, l := range links {
		if _, seen := owed[l.Item]; !seen {
			landed[l.Item], over[l.Item] = true, true
		}
		lands, ends := e.agentLanded(l.Agent)
		landed[l.Item] = landed[l.Item] && lands
		over[l.Item] = over[l.Item] && ends
		owed[l.Item] = owed[l.Item] || l.Ticked == 0
	}
	t, err := e.st.Thread(id)
	if err != nil {
		return
	}
	items := e.todosOf(t)
	var ticked []string
	open := map[string]bool{}
	for i, it := range items {
		if it.Status != "pending" && it.Status != "in_progress" {
			continue
		}
		key := store.TodoKey(it.Content)
		open[key] = true
		if landed[key] && owed[key] {
			items[i].Status, ticked = "completed", append(ticked, key)
		}
	}
	for key := range over { // (settled without a tick: opened again, the item isn't this work)
		if over[key] && owed[key] && !open[key] {
			_ = e.st.UnlinkTodo(id, key)
		}
	}
	if len(ticked) == 0 {
		return
	}
	raw, _ := json.Marshal(items)
	if e.st.SetTodos(id, raw) != nil {
		return
	}
	ev := e.Emit(t.ProjectID, id, "todo_update", map[string]any{"items": items}, false)
	for _, key := range ticked {
		if err := e.st.TickTodoLinks(id, key, ev.ID); err != nil {
			log.Printf("chat %s: tick todo: %v", id, err)
		}
	}
}

// agentLanded: the agent is done, and every request it or its own agents opened is merged.
// over: it's done or gone with none open, so nothing more comes.
func (e *Engine) agentLanded(id string) (landed, over bool) {
	t, err := e.st.Thread(id)
	if err != nil {
		return false, e.agentGone(id)
	}
	if t.DoneBy == "" {
		return false, false
	}
	tree, err := e.subtree(t)
	if err != nil {
		return false, false
	}
	merged, closed := false, false
	for _, k := range tree {
		prs, err := e.st.PullRequests("", k.ID)
		if err != nil {
			return false, false
		}
		for _, pr := range prs {
			switch pr.State {
			case "merged":
				merged = true
			case "closed":
				closed = true
			default:
				return false, false
			}
		}
	}
	return merged && !closed, true
}

// keepTicks holds a list the chat wrote against the ticks made for it: one from a turn begun
// before the tick is an old copy, and the tick stays; a later one saw it, and wins. Links of
// items that left the list go. (Under the list's lock.)
func (e *Engine) keepTicks(t *store.Thread, items []todoItem) {
	links, err := e.st.TodoLinks(t.ID)
	if err != nil || len(links) == 0 {
		return
	}
	var turn int64
	if evs, _ := e.st.RecentEvents(t.ID, []string{"run_started"}, 1); len(evs) > 0 {
		turn = evs[0].ID
	}
	ticked := map[string]int64{}
	for _, l := range links {
		if at, ok := ticked[l.Item]; !ok {
			ticked[l.Item] = l.Ticked
		} else if at == 0 || l.Ticked == 0 { // (an agent linked since the tick: open again)
			ticked[l.Item] = 0
		} else {
			ticked[l.Item] = max(at, l.Ticked)
		}
	}
	has := func(list []todoItem, key string) bool {
		return slices.ContainsFunc(list, func(it todoItem) bool { return store.TodoKey(it.Content) == key })
	}
	for i, it := range items {
		if at := ticked[store.TodoKey(it.Content)]; at > turn && (it.Status == "pending" || it.Status == "in_progress") {
			items[i].Status = "completed"
		}
	}
	before := e.todosOf(t)
	for key := range ticked {
		if has(before, key) && !has(items, key) {
			_ = e.st.UnlinkTodo(t.ID, key)
		}
	}
}
