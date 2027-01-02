package core

// Work cards: a coordinator's work, one card for each agent it started, with everything done
// for that agent's task folded in (its tester, reviewer, planner and own agents). A project's
// main one has the standalone chats too: nobody else lists what Operator started. A card is
// put together on every read from what's stored already (chats, events, inbox, requests,
// artifacts); only the read mark is its own (store/work.go). Nothing here merges or asks the
// host: a request's preview decides whether it can be merged (prpreview.go).

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	workLive        = 60                  // cards of agents not archived, at most
	workEarlierFor  = 7 * 24 * time.Hour  // finished work the user has seen stays listed this long
	workEarlierMax  = 20                  // ... and this many
	workFinishedFor = 30 * 24 * time.Hour // finished work the user hasn't seen
	workEvents      = 4000
	workNews        = 20
	workProof       = 12
	workReport      = 6000
	workOutcome     = 160
	workTurnsBack   = 200 // of a standalone chat, looking for the last that said something
	workNotifyAfter = 300 * time.Millisecond
	workStagesFor   = 10 * time.Second // a chat at work: how long what was read of its stages holds
)

// A card's group, in the order the apps list them.
const (
	workNeeds   = "needs"
	workReady   = "ready"
	workNew     = "new" // ... or seen, with a request still open
	workWorking = "working"
	workEarlier = "earlier"
)

var workGroups = []string{workNeeds, workReady, workNew, workWorking, workEarlier}

// WorkView is what GET /projects/{id}/work answers.
type WorkView struct {
	Chat   string     `json:"chat"`
	SeenAt int64      `json:"seen_at"` // when the user last marked any of these cards (ms, 0 never)
	Counts WorkCounts `json:"counts"`
	Cards  []WorkCard `json:"cards"`
}

// WorkCounts: Ready counts requests, the others cards.
type WorkCounts struct {
	Needs   int `json:"needs"`
	Ready   int `json:"ready"`
	New     int `json:"new"`
	Working int `json:"working"`
}

type WorkCard struct {
	ID         string            `json:"id"` // the agent's chat; the coordinator's own when Kind is "coordinator"
	Kind       string            `json:"kind"`
	Title      string            `json:"title"`
	Role       string            `json:"role,omitempty"`
	Status     string            `json:"status"`
	ModelID    string            `json:"model_id"`
	Started    int64             `json:"started"`
	Updated    int64             `json:"updated"` // its latest news
	Group      string            `json:"group"`
	New        bool              `json:"new"`
	NewKind    string            `json:"new_kind,omitempty"` // the kind of the news that matters most
	Outcome    string            `json:"outcome"`            // one line of plain text
	Report     string            `json:"report,omitempty"`   // markdown
	ReportCut  bool              `json:"report_cut,omitempty"`
	ReportAt   int64             `json:"report_at,omitempty"`
	Error      string            `json:"error,omitempty"`
	Steps      *WorkSteps        `json:"steps,omitempty"`
	Proof      []WorkMedia       `json:"proof"` // the newest first
	ProofTotal int               `json:"proof_total"`
	Artifacts  []store.Artifact  `json:"artifacts"`
	Pulls      []WorkPull        `json:"pulls"`
	Asks       []store.InboxItem `json:"asks"`
	CheckedBy  []stageState      `json:"checked_by"`
	News       []WorkItem        `json:"news"` // the newest first
	Seen       int64             `json:"seen"` // the event it's seen up to: newer news is new
	SeenAt     int64             `json:"seen_at"`
	Through    int64             `json:"through"` // what marking it seen sends back

	members map[string]*store.Thread // its chats
}

type WorkSteps struct {
	Done  int    `json:"done"`
	Total int    `json:"total"`
	Now   string `json:"now,omitempty"`
}

// WorkMedia is a picture, video or document an agent showed, as its media event has it.
type WorkMedia struct {
	SHA     string          `json:"sha"`
	Mime    string          `json:"mime"`
	Name    string          `json:"name"`
	Size    int64           `json:"size,omitempty"`
	Caption string          `json:"caption,omitempty"`
	W       int             `json:"w,omitempty"`
	H       int             `json:"h,omitempty"`
	Poster  json.RawMessage `json:"poster,omitempty"`
	Preview json.RawMessage `json:"preview,omitempty"`
	TS      int64           `json:"ts"`
}

// WorkPull is a request with Ready: nothing Switchboard has stored stands in the way of
// merging it. Its preview reads the host and has the last word.
type WorkPull struct {
	store.PullRequest
	Ready bool `json:"ready"`
}

// WorkItem is one thing that happened. Marks: it makes the card new.
type WorkItem struct {
	ID    int64  `json:"id"`
	TS    int64  `json:"ts"`
	Kind  string `json:"kind"`
	Text  string `json:"text"`
	State string `json:"state,omitempty"` // check: its verdict; proof: image, video or application
	Marks bool   `json:"marks"`
}

// workKinds: the news that makes a card new, the most important first.
var workKinds = []string{"question", "approval", "stopped", "checks_failing", "check", "report", "pull_ready", "pull_merged", "proof"}

// ErrNotCoordinator: Work cards are a coordinator's.
var ErrNotCoordinator = errors.New("work cards belong to a project's coordinator chat")

// workPiece is one card's chats and what was read of them.
type workPiece struct {
	root    store.Thread
	members map[string]*store.Thread // the root's tree, with the chats folded into it
	folded  []*store.Thread          // agents the coordinator started to check this one
	open    bool                     // a request of it is open: it's listed until that is merged or closed
	evs     []store.Event
}

// Work puts together a coordinator's cards.
func (e *Engine) Work(projectID, chatID string) (*WorkView, error) {
	chat, err := e.workChat(projectID, chatID)
	if err != nil {
		return nil, err
	}
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return nil, err
	}
	pulls, err := e.st.PullRequests(projectID, "")
	if err != nil {
		return nil, err
	}
	v, _, err := e.work(chat, threads, pulls)
	return v, err
}

// work is Work from its project's chats and requests, with the requests (pullKey) its cards took in, those it then left out included.
func (e *Engine) work(chat *store.Thread, threads []store.Thread, pulls []store.PullRequest) (*WorkView, map[string]bool, error) {
	projectID, now := chat.ProjectID, time.Now()
	pieces, err := e.workPieces(chat, threads, pulls, now, false)
	if err != nil {
		return nil, nil, err
	}
	asked := []string{chat.ID}
	for _, p := range pieces {
		asked = slices.AppendSeq(asked, maps.Keys(p.members))
	}
	asks, err := e.st.OpenInboxOf(asked)
	if err != nil {
		return nil, nil, err
	}
	pieces = newestPieces(pieces, asks)
	marks, baseline, err := e.st.WorkMarks(projectID)
	if err != nil {
		return nil, nil, err
	}
	of := map[string]*workPiece{}
	var ids []string
	for _, p := range pieces {
		for id := range p.members {
			of[id] = p
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	evs, err := e.st.WorkEvents(ids, []string{"agent_message", "media", "pull_request", "pr_status", "question", "approval", "artifact", "consult", "consult_ack", "error"}, workEvents)
	if err != nil {
		return nil, nil, err
	}
	for _, ev := range evs {
		p := of[ev.ThreadID]
		p.evs = append(p.evs, ev)
	}
	arts, err := e.st.ArtifactsOf(ids)
	if err != nil {
		return nil, nil, err
	}
	timers := map[string]bool{}
	if tms, err := e.st.ProjectTimers(projectID); err == nil {
		for _, tm := range tms {
			timers[tm.ThreadID] = true
		}
	}

	v, carried := &WorkView{Chat: chat.ID, Cards: []WorkCard{}}, map[string]bool{}
	for _, p := range pieces {
		c := WorkCard{ID: p.root.ID, Kind: "agent", Title: p.root.Title, Role: p.root.Role, Status: p.root.Status, ModelID: p.root.ModelID, Started: p.root.Created}
		for _, it := range asks {
			if of[it.ThreadID] == p {
				c.Asks = append(c.Asks, it)
			}
		}
		if len(c.Asks) == 0 && e.isTidy(&p.root) {
			continue // (the memory tidy's own work isn't the user's: only what it asks)
		}
		for _, a := range arts {
			if of[a.ThreadID] == p {
				c.Artifacts = append(c.Artifacts, a)
			}
		}
		for i := range pulls {
			if of[pulls[i].ThreadID] == p {
				c.Pulls = append(c.Pulls, WorkPull{PullRequest: pulls[i]})
				carried[pullKey(pulls[i].Repo, pulls[i].Number)] = true
			}
		}
		busy := e.workBusy(p, timers)
		e.fillCard(&c, p, chat.ID, busy, len(evs) >= workEvents)
		setSeen(&c, marks, baseline)
		c.Group, c.members = groupOf(&c, busy), p.members
		v.Cards = append(v.Cards, c)
	}
	c, err := e.coordinatorCard(chat, asks)
	if err != nil {
		return nil, nil, err
	}
	if c != nil {
		setSeen(c, marks, baseline)
		c.Group = workNeeds
		v.Cards = append(v.Cards, *c)
	}
	v.Cards = arrangeWork(v.Cards, threads, now)
	for i := range v.Cards {
		c := &v.Cards[i]
		v.SeenAt = max(v.SeenAt, c.SeenAt)
		switch c.Group {
		case workNeeds:
			v.Counts.Needs++
		case workWorking:
			v.Counts.Working++
		}
		if c.New {
			v.Counts.New++
		}
		for _, pr := range c.Pulls {
			if pr.Ready {
				v.Counts.Ready++
			}
		}
	}
	return v, carried, nil
}

func (e *Engine) workChat(projectID, chatID string) (*store.Thread, error) {
	t, err := e.st.Thread(chatID)
	if err != nil {
		return nil, err
	}
	if t.ProjectID != projectID {
		return nil, store.ErrNotFound
	}
	if !isMainChat(t) {
		return nil, ErrNotCoordinator
	}
	return t, nil
}

// mainChatOf: the project's coordinator, the oldest when it has several (nil: none).
func mainChatOf(threads []store.Thread) *store.Thread {
	var main *store.Thread
	for i := range threads {
		if t := &threads[i]; isMainChat(t) && (main == nil || t.Created < main.Created) {
			main = t
		}
	}
	return main
}

// standalone: a chat with no coordinator over it, such as one Operator started.
func standalone(t *store.Thread) bool { return t.Kind == "chat" && t.ParentID == "" }

// workPieces: the coordinator's agents and the main one's standalone chats, each with the chats
// that are part of its work. gone: archived standalone chats too (no card, but checks still hold).
func (e *Engine) workPieces(chat *store.Thread, threads []store.Thread, pulls []store.PullRequest, now time.Time, gone bool) ([]*workPiece, error) {
	kids := map[string][]*store.Thread{}
	for i := range threads {
		if t := &threads[i]; t.ParentID != "" {
			kids[t.ParentID] = append(kids[t.ParentID], t)
		}
	}
	old := now.Add(-workFinishedFor).UnixMilli()
	var roots []*store.Thread
	for _, t := range kids[chat.ID] {
		if isConsult(t) { // (the coordinator's own second opinion)
			continue
		}
		if t.Archived && t.Updated < old && checkerStage(t.Role) != "" { // (its word is too old to count)
			continue
		}
		roots = append(roots, t)
	}
	if main := mainChatOf(threads); main != nil && main.ID == chat.ID {
		for i := range threads {
			if t := &threads[i]; standalone(t) && (gone || !t.Archived) {
				roots = append(roots, t)
			}
		}
	}
	slices.SortFunc(roots, func(a, b *store.Thread) int { // (a card names its checks in this order)
		return cmp.Or(b2n(a.Archived)-b2n(b.Archived), cmp.Compare(b.Updated, a.Updated), strings.Compare(a.ID, b.ID))
	})

	into, err := e.checkersOf(chat, roots, kids, pulls, old)
	if err != nil {
		return nil, err
	}
	var out []*workPiece
	at := map[string]*workPiece{}
	for _, t := range roots {
		if into[t.ID] == "" {
			p := &workPiece{root: *t, members: map[string]*store.Thread{}}
			addTree(p.members, t, kids)
			at[t.ID] = p
			out = append(out, p)
		}
	}
	for _, t := range roots {
		if p := at[into[t.ID]]; p != nil {
			addTree(p.members, t, kids)
			p.folded = append(p.folded, t)
		}
	}
	opened := map[string]bool{}
	for i := range pulls {
		opened[pulls[i].ThreadID] = opened[pulls[i].ThreadID] || pulls[i].State == "open"
	}
	for _, p := range out {
		for id := range p.members {
			p.open = p.open || opened[id]
		}
	}
	// (finished work goes with time, but not while a check of it is newer or still open, or a request of it is)
	return slices.DeleteFunc(out, func(p *workPiece) bool {
		at, live := p.latest()
		return !live && at < old && !p.open
	}), nil
}

// latest: when the work or a check of it last changed, and whether any of them isn't archived.
func (p *workPiece) latest() (at int64, live bool) {
	at, live = p.root.Updated, !p.root.Archived
	for _, t := range p.folded {
		at, live = max(at, t.Updated), live || !t.Archived
	}
	return at, live
}

// newestPieces: as many as there are cards for, the live and the finished counted apart, by the
// latest change of the work or a check of it; one that asks something or has a request open always has its
// card. (Cut only here: a check that found something holds its work's request however many agents
// came after it.)
func newestPieces(all []*workPiece, asks []store.InboxItem) []*workPiece {
	asking := map[string]bool{}
	for _, it := range asks {
		asking[it.ThreadID] = true
	}
	latest, live, needed := map[*workPiece]int64{}, map[*workPiece]bool{}, map[*workPiece]bool{}
	for _, p := range all {
		latest[p], live[p] = p.latest()
		needed[p] = p.open
		for id := range p.members {
			needed[p] = needed[p] || asking[id]
		}
	}
	slices.SortStableFunc(all, func(a, b *workPiece) int { return cmp.Compare(latest[b], latest[a]) })
	var n [2]int
	return slices.DeleteFunc(all, func(p *workPiece) bool {
		i := b2n(live[p])
		n[i]++
		return n[i] > workLive && !needed[p]
	})
}

func addTree(m map[string]*store.Thread, t *store.Thread, kids map[string][]*store.Thread) {
	if m[t.ID] != nil {
		return
	}
	m[t.ID] = t
	for _, k := range kids[t.ID] {
		addTree(m, k, kids)
	}
}

// checkerStage: the part an agent has in another's work, by its role ("" none).
func checkerStage(role string) string {
	switch r := strings.Join(strings.Fields(strings.ToLower(role)), "-"); {
	case r == "review" || r == stageReviewer || strings.HasSuffix(r, "-review") || strings.HasSuffix(r, "-reviewer"):
		return stageReviewer
	case r == stageTester || strings.HasSuffix(r, "-tester") || r == "qa":
		return stageTester
	case r == stagePlanner || strings.HasSuffix(r, "-planner"):
		return stagePlanner
	}
	return ""
}

// checkersOf: the coordinator's reviewers, testers and planners whose task names exactly one
// other agent of its (its chat, its branch or its request's address), and that agent. One that
// names none or several has a card of its own, as does one that names a bare #12: that could
// be another repository's. A standalone chat named beside an agent is background, as is work
// archived before old.
func (e *Engine) checkersOf(chat *store.Thread, roots []*store.Thread, kids map[string][]*store.Thread, pulls []store.PullRequest, old int64) (map[string]string, error) {
	into := map[string]string{}
	checkers := map[string]bool{}
	for _, t := range roots {
		if checkerStage(t.Role) != "" {
			checkers[t.ID] = true
		}
	}
	if len(checkers) == 0 {
		return into, nil
	}
	names := map[string]string{} // what names another agent in a task → the agent
	of := map[string]string{}    // a chat → the agent whose tree it's in
	// What gives way when a task names several: archived standalone chats (no card shows them), the
	// other ones (they never take a check from an agent), then agents archived long ago.
	gone, plain, past := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, t := range roots {
		if checkers[t.ID] {
			continue
		}
		names[t.ID] = t.ID
		gone[t.ID], plain[t.ID], past[t.ID] = t.Archived && standalone(t), standalone(t), t.Archived && t.Updated < old
		tree := map[string]*store.Thread{}
		addTree(tree, t, kids)
		for id := range tree {
			of[id] = t.ID
		}
	}
	for i := range pulls {
		if id := of[pulls[i].ThreadID]; id != "" && pulls[i].URL != "" {
			names[pulls[i].URL] = id
		}
	}
	evs, err := e.st.RecentEvents(chat.ID, []string{"subagent_started"}, 500)
	if err != nil {
		return nil, err
	}
	for _, ev := range evs {
		var p struct{ Child, Task string }
		if json.Unmarshal(ev.Payload, &p) != nil || !checkers[p.Child] {
			continue
		}
		hit := namedIn(p.Task, names)
		for _, background := range []map[string]bool{gone, plain, past} { // ("the follow-up of …")
			if len(hit) > 1 {
				hit = slices.DeleteFunc(hit, func(id string) bool { return background[id] })
			}
		}
		if len(hit) == 1 {
			into[p.Child] = hit[0]
		}
	}
	return into, nil
}

// namedIn: the agents text names, by a chat's id or a request's address, each a whole word:
// …/pull/21 isn't named by …/pull/214.
func namedIn(text string, names map[string]string) []string {
	word := func(i int) bool {
		if i < 0 || i >= len(text) {
			return false
		}
		c := text[i]
		return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	var hit []string
	for i := range len(text) {
		if !word(i) || word(i-1) {
			continue
		}
		address := strings.HasPrefix(text[i:], "http")
		for end := i + 1; end <= len(text) && end-i <= 300 && text[end-1] > ' '; end++ {
			if word(end) {
				continue
			}
			if id := names[text[i:end]]; id != "" && !slices.Contains(hit, id) {
				hit = append(hit, id)
			}
			if !address {
				break
			}
		}
	}
	return hit
}

// workBusy: the work goes on: a chat of it is at work, or will be by itself.
func (e *Engine) workBusy(p *workPiece, timers map[string]bool) bool {
	for id, t := range p.members {
		if t.Archived || t.Consult == consultEnded {
			continue
		}
		if working(t) {
			if after := e.endingTurnAs(id); after != "" && after != "running" && after != "starting" {
				continue // (reported, its turn ending)
			}
			return true
		}
		if timers[id] || e.ModelWaitOf(id) != nil {
			return true
		}
		if t.Status == "idle" {
			if n, _ := e.st.StartingMail(id); n > 0 {
				return true
			}
		}
	}
	return false
}

func setSeen(c *WorkCard, marks map[string]store.WorkMark, baseline int64) {
	c.Seen = baseline
	if m, ok := marks[c.ID]; ok {
		c.Seen, c.SeenAt = max(m.Event, baseline), m.TS
	}
	for _, n := range c.News {
		if n.Marks && n.ID > c.Seen {
			c.New = true
			if c.NewKind == "" || slices.Index(workKinds, n.Kind) < slices.Index(workKinds, c.NewKind) {
				c.NewKind = n.Kind
			}
		}
	}
	if len(c.News) > workNews {
		c.News = c.News[:workNews]
	}
}

func groupOf(c *WorkCard, busy bool) string {
	switch {
	case len(c.Asks) > 0:
		return workNeeds
	case slices.ContainsFunc(c.Pulls, func(p WorkPull) bool { return p.Ready }):
		return workReady
	case busy:
		return workWorking
	case c.New || slices.ContainsFunc(c.Pulls, func(p WorkPull) bool { return p.State == "open" }):
		return workNew // (an open request waits for someone: only merged or closed is it past)
	}
	return workEarlier
}

// arrangeWork sorts the cards into their groups, the latest news first, and drops the finished
// ones seen long ago.
func arrangeWork(cards []WorkCard, threads []store.Thread, now time.Time) []WorkCard {
	slices.SortStableFunc(cards, func(a, b WorkCard) int {
		return cmp.Or(cmp.Compare(slices.Index(workGroups, a.Group), slices.Index(workGroups, b.Group)),
			cmp.Compare(b.Updated, a.Updated), strings.Compare(a.ID, b.ID))
	})
	archived, live := map[string]int64{}, map[string]bool{}
	for i := range threads {
		if threads[i].Archived {
			archived[threads[i].ID] = threads[i].Updated
		} else {
			live[threads[i].ID] = true
		}
	}
	open := func(s stageState) bool { return live[s.Consult] && !s.startedOK() } // (a check that stopped, say)
	n, old := 0, now.Add(-workEarlierFor).UnixMilli()
	return slices.DeleteFunc(cards, func(c WorkCard) bool {
		at, done := archived[c.ID]
		if c.Group != workEarlier || !done || slices.ContainsFunc(c.CheckedBy, open) {
			return false
		}
		n++
		return n > workEarlierMax || at < old
	})
}

// coordinatorCard: the coordinator's own question, while it waits (nil otherwise).
func (e *Engine) coordinatorCard(chat *store.Thread, asks []store.InboxItem) (*WorkCard, error) {
	c := WorkCard{ID: chat.ID, Kind: "coordinator", Title: chat.Title, Status: chat.Status, ModelID: chat.ModelID, Started: chat.Created,
		Proof: []WorkMedia{}, Artifacts: []store.Artifact{}, Pulls: []WorkPull{}, CheckedBy: []stageState{}, News: []WorkItem{}}
	for _, it := range asks {
		if it.ThreadID == chat.ID {
			c.Asks = append(c.Asks, it)
			c.Updated = max(c.Updated, it.Created)
		}
	}
	if len(c.Asks) == 0 {
		return nil, nil
	}
	evs, err := e.st.WorkEvents([]string{chat.ID}, []string{"question", "approval"}, workNews)
	if err != nil {
		return nil, err
	}
	c.addAsks(evs)
	return &c, nil
}

func (c *WorkCard) add(ev store.Event, kind, text string, marks bool) {
	c.News = append(c.News, WorkItem{ID: ev.ID, TS: ev.TS, Kind: kind, Text: text, Marks: marks})
}

// addAsks: the questions and approvals asked, the newest first; one still waiting marks.
func (c *WorkCard) addAsks(evs []store.Event) {
	for _, ev := range slices.Backward(evs) {
		if ev.Type != "question" && ev.Type != "approval" {
			continue
		}
		var p struct{ ID string }
		_ = json.Unmarshal(ev.Payload, &p)
		open := slices.ContainsFunc(c.Asks, func(it store.InboxItem) bool { return it.ID == p.ID })
		c.add(ev, ev.Type, map[string]string{"question": "Asked you a question", "approval": "Asked for your approval"}[ev.Type], open)
		c.Through = max(c.Through, ev.ID)
	}
}

func (e *Engine) fillCard(c *WorkCard, p *workPiece, coordinator string, busy, cut bool) {
	c.Proof, c.CheckedBy, c.News = []WorkMedia{}, []stageState{}, []WorkItem{}
	c.Artifacts, c.Pulls = nonNilSlice(c.Artifacts), nonNilSlice(c.Pulls)
	c.Asks = nonNilSlice(c.Asks)
	if after := e.endingTurnAs(p.root.ID); after != "" && working(&p.root) {
		c.Status = after
	}
	items := e.todosOf(&p.root)
	if len(items) > 0 {
		s := &WorkSteps{Total: len(items)}
		for _, it := range items {
			switch it.Status {
			case "completed", "cancelled":
				s.Done++
			case "in_progress":
				s.Now = cmp.Or(s.Now, clip(firstLine(it.Content), workOutcome))
			}
		}
		c.Steps = s
	}

	c.addAsks(p.evs)
	byKey := map[string][]store.Event{} // each request's states, the newest first
	shown := map[string]bool{}
	var checked, lastErr store.Event
	for _, ev := range slices.Backward(p.evs) {
		c.Through = max(c.Through, ev.ID)
		switch ev.Type {
		case "agent_message":
			var m struct {
				From, To, Text, Outcome, Verdict string
			}
			if json.Unmarshal(ev.Payload, &m) != nil || m.From != ev.ThreadID || m.To != coordinator {
				continue // (what this chat received, or a report inside the piece)
			}
			if ev.ThreadID != p.root.ID {
				stage := checkerStage(p.members[ev.ThreadID].Role)
				if checked.ID == 0 && stage != stagePlanner {
					checked = ev
				}
				c.add(ev, "check", stageNews(cmp.Or(stage, "agent"), m.Verdict), stage != stagePlanner && m.Verdict != verdictPass)
				c.News[len(c.News)-1].State = m.Verdict
				continue
			}
			c.add(ev, "report", "Reported its result", true)
			if c.ReportAt == 0 {
				c.setReport(ev, m.Text, m.Outcome)
			}
		case "media":
			var m WorkMedia
			if json.Unmarshal(ev.Payload, &m) != nil || m.SHA == "" || shown[m.SHA] {
				continue
			}
			shown[m.SHA] = true
			m.TS = ev.TS
			c.ProofTotal++
			if len(c.Proof) < workProof {
				c.Proof = append(c.Proof, m)
			}
			// (an agent still at work shows more by the minute: its report is the news)
			c.add(ev, "proof", cmp.Or(clip(firstLine(m.Caption), workOutcome), m.Name), !busy)
			c.News[len(c.News)-1].State, _, _ = strings.Cut(m.Mime, "/")
		case "pull_request", "pr_status":
			var pr store.PullRequest
			if json.Unmarshal(ev.Payload, &pr) != nil {
				continue
			}
			k := pullKey(pr.Repo, pr.Number)
			byKey[k] = append(byKey[k], ev)
		case "artifact":
			var a struct{ Title, Action string }
			_ = json.Unmarshal(ev.Payload, &a)
			c.add(ev, "artifact", map[bool]string{true: "Wrote ", false: "Updated "}[a.Action == "created"]+a.Title, false)
		case "consult":
			var s struct{ State, Stage, Verdict string }
			if json.Unmarshal(ev.Payload, &s) != nil || s.Stage == "" || s.State != "reported" {
				continue
			}
			if checked.ID == 0 && s.Stage != stagePlanner {
				checked = ev
			}
			c.add(ev, "check", stageNews(s.Stage, s.Verdict), false)
			c.News[len(c.News)-1].State = s.Verdict
		case "consult_ack": // (a stage counts from here)
			var s struct{ Child string }
			_ = json.Unmarshal(ev.Payload, &s)
			if k := p.members[s.Child]; checked.ID == 0 && k != nil && (consultStage(k) == stageTester || consultStage(k) == stageReviewer) {
				checked = ev
			}
		case "error":
			if ev.ThreadID == p.root.ID && lastErr.ID == 0 {
				lastErr = ev
			}
		}
	}
	if standalone(&p.root) {
		e.lastAnswer(c, p.root.ID)
	} else if cut && c.ReportAt == 0 {
		e.lateReport(c, p, coordinator)
	}
	if c.Status == "error" && e.ModelWaitOf(p.root.ID) == nil {
		var m struct{ Message string }
		_ = json.Unmarshal(lastErr.Payload, &m)
		c.Error = clip(firstLine(m.Message), 300)
		if lastErr.ID != 0 {
			c.add(lastErr, "stopped", "Stopped on an error", true)
			if lastErr.TS > c.ReportAt {
				c.Outcome = clip(c.Error, workOutcome)
			}
		}
	}

	mayMerge := e.workChecks(c, p, coordinator)
	for i := range c.Pulls {
		pr := &c.Pulls[i]
		pr.Ready = mayMerge(pr.ThreadID) && pullReady(&pr.PullRequest)
		c.addPull(pr, byKey[pullKey(pr.Repo, pr.Number)], checked)
	}
	slices.SortStableFunc(c.Pulls, func(a, b WorkPull) int { // open ones first, the newest first in each
		return cmp.Or(cmp.Compare(b2n(b.State == "open"), b2n(a.State == "open")), cmp.Compare(b.Created, a.Created))
	})
	slices.SortStableFunc(c.News, func(a, b WorkItem) int { return cmp.Compare(b.ID, a.ID) })
	c.Updated = cmp.Or(c.ReportAt, p.root.Created)
	if len(c.News) > 0 {
		c.Updated = max(c.Updated, c.News[0].TS)
	}
}

func pullKey(repo string, n int) string { return fmt.Sprintf("%s#%d", repo, n) }

func b2n(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func titleCase(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

func stageNews(stage, verdict string) string {
	switch verdict {
	case verdictPass:
		return titleCase(stage) + " passed the work"
	case verdictFail:
		return titleCase(stage) + " found something to fix"
	}
	return titleCase(stage) + " reported"
}

func (c *WorkCard) setReport(ev store.Event, text, outcome string) {
	c.Report, c.ReportAt = text, ev.TS
	if r := []rune(text); len(r) > workReport {
		c.Report, c.ReportCut = string(r[:workReport]), true
	}
	c.Outcome = cmp.Or(outcomeLine(outcome), reportOutcome(text))
}

// lateReport finds a report older than the events that were read.
func (e *Engine) lateReport(c *WorkCard, p *workPiece, coordinator string) {
	ev, err := e.st.LatestEventWith(p.root.ID, "agent_message", map[string]string{"from": p.root.ID, "to": coordinator, "kind": "report"})
	if err != nil {
		return
	}
	var m struct{ Text, Outcome string }
	if json.Unmarshal(ev.Payload, &m) != nil {
		return
	}
	c.setReport(*ev, m.Text, m.Outcome)
	c.add(*ev, "report", "Reported its result", true)
	c.Through = max(c.Through, ev.ID)
}

// lastAnswer: a standalone chat reports to nobody: its last finished turn's words are its result.
func (e *Engine) lastAnswer(c *WorkCard, id string) {
	before := int64(math.MaxInt64)
	for range workTurnsBack { // (from its words back: silent turns cost nothing)
		said, err := e.st.EventBefore(id, "assistant_text", before)
		if err != nil {
			return
		}
		start, err := e.st.EventBefore(id, "run_started", said.ID)
		if err != nil {
			return
		}
		before = start.ID
		end, err := e.st.EventAfter(id, "run_finished", said.ID)
		if err != nil {
			continue // (the turn under way)
		}
		if next, err := e.st.EventAfter(id, "run_started", said.ID); err == nil && next.ID < end.ID {
			continue // (cut off, by a restart say: that end is a later turn's)
		}
		var fin struct {
			StopReason string `json:"stop_reason"`
			Compact    bool
		}
		_ = json.Unmarshal(end.Payload, &fin)
		var m struct{ Text string }
		if fin.Compact || slices.Contains([]string{"error", "cancelled", "refusal"}, fin.StopReason) ||
			json.Unmarshal(said.Payload, &m) != nil || strings.TrimSpace(m.Text) == "" || e.todoNoteTurn(start) {
			continue
		}
		c.setReport(*end, m.Text, "")
		c.add(*end, "report", "Finished its turn", true)
		c.Through = max(c.Through, end.ID)
		return
	}
}

// pullReady: what the stored request itself says for a merge; the gates in prGates that need no
// answer from the host, read the same way.
func pullReady(pr *store.PullRequest) bool {
	return pr.State == "open" && !pr.Draft && !pr.Conflict && !pr.ChangesRequested && (pr.Checks == "passing" || pr.Checks == "none")
}

// addPull adds a request's news: opened, its checks failing, ready to merge, merged or closed.
// states: its events, the newest first. checked: the latest word of a stage on this work.
func (c *WorkCard) addPull(pr *WorkPull, states []store.Event, checked store.Event) {
	name := fmt.Sprintf("%s #%d", pr.Repo, pr.Number)
	var opened, ready, failing, closed store.Event
	draft := false
	for _, ev := range slices.Backward(states) {
		if ev.Type == "pull_request" {
			var o struct{ Draft bool }
			if opened.ID == 0 {
				_ = json.Unmarshal(ev.Payload, &o)
				opened, draft = ev, o.Draft
			}
			continue
		}
		var s store.PullRequest
		if json.Unmarshal(ev.Payload, &s) != nil {
			continue
		}
		since := func(at *store.Event, now bool) {
			if !now {
				*at = store.Event{}
			} else if at.ID == 0 {
				*at = ev
			}
		}
		since(&ready, pullReady(&s))
		since(&failing, s.State == "open" && s.Checks == "failing")
		since(&closed, s.State != "open")
	}
	if opened.ID != 0 {
		c.add(opened, "pull_opened", "Opened "+name+map[bool]string{true: " as a draft", false: ""}[draft], false)
	}
	switch {
	case pr.State == "merged" && closed.ID != 0:
		c.add(closed, "pull_merged", name+" was merged", true)
	case pr.State == "closed" && closed.ID != 0:
		c.add(closed, "pull_closed", name+" was closed", false)
	case pr.Checks == "failing" && failing.ID != 0:
		c.add(failing, "checks_failing", "Checks fail on "+name, true)
	case pr.Ready && ready.ID != 0:
		if checked.ID > ready.ID { // (the request was in order before its reviewer passed it)
			ready = checked
		}
		c.add(ready, "pull_ready", name+" is ready to merge", true)
	}
}

// workChecks fills in who checked the work, and says whether a chat's request may be merged for
// them, as its preview's gates do (previewLocal): that chat's stages have passed, and no reviewer or
// tester the coordinator started for the work is still at it or found something. The stages are
// worked out only while a request is open (that reads the chat's steps); a finished card says what
// each last found.
func (e *Engine) workChecks(c *WorkCard, p *workPiece, coordinator string) func(threadID string) bool {
	held := map[string]bool{}
	if slices.ContainsFunc(c.Pulls, func(pr WorkPull) bool { return pr.State == "open" }) {
		seen := map[string]bool{}
		for _, pr := range c.Pulls {
			if pr.State != "open" || seen[pr.ThreadID] || p.members[pr.ThreadID] == nil {
				continue
			}
			seen[pr.ThreadID] = true
			states, err := e.workStages(p.members[pr.ThreadID])
			if err != nil { // (not known to have passed: not ready)
				log.Printf("work card %s: its stages: %v", p.root.ID, err)
				held[pr.ThreadID] = true
			}
			for _, s := range states {
				held[pr.ThreadID] = held[pr.ThreadID] || !s.ok()
				if s.Stage != stagePlanner && s.State != stageNotNeeded {
					c.CheckedBy = append(c.CheckedBy, s)
				}
			}
		}
	} else if rec, there, err := e.stageRec(p.root.ID); err != nil {
		log.Printf("work card %s: its stages: %v", p.root.ID, err)
	} else if there {
		for _, stage := range []string{stageTester, stageReviewer} {
			for _, r := range slices.Backward(rec.Runs) {
				if r.Stage == stage && r.reported() {
					c.CheckedBy = append(c.CheckedBy, stageState{Stage: stage, Consult: r.Consult,
						State: map[bool]string{true: stagePassed, false: stageFailed}[r.Verdict == verdictPass]})
					break
				}
			}
		}
	}
	ok := true
	for _, s := range e.foldedChecks(p.folded, coordinator) {
		ok = ok && s.startedOK()
		c.CheckedBy = append(c.CheckedBy, s)
	}
	return func(threadID string) bool { return ok && !held[threadID] }
}

// startedChecks: how the reviewers and testers the coordinator started for the work t is part of
// stand, as the work's card has it (none when it has no card).
func (e *Engine) startedChecks(t *store.Thread) ([]stageState, error) {
	chat := t
	for chat.ParentID != "" {
		up, err := e.st.Thread(chat.ParentID)
		if err != nil {
			return nil, err
		}
		chat = up
	}
	threads, err := e.st.Threads(t.ProjectID)
	if err != nil {
		return nil, err
	}
	if chat = cardsOf(chat, threads); chat == nil || chat.ID == t.ID {
		return nil, nil
	}
	pulls, err := e.st.PullRequests(t.ProjectID, "")
	if err != nil {
		return nil, err
	}
	pieces, err := e.workPieces(chat, threads, pulls, time.Now(), true)
	if err != nil {
		return nil, err
	}
	return e.checksIn(pieces, t, chat.ID), nil
}

// cardsOf: the coordinator whose cards hold the work under root, a top chat (nil: none).
func cardsOf(root *store.Thread, threads []store.Thread) *store.Thread {
	switch {
	case isMainChat(root):
		return root
	case standalone(root):
		return mainChatOf(threads)
	}
	return nil
}

// checksIn: the checks started for the piece of a coordinator's work that t is part of.
func (e *Engine) checksIn(pieces []*workPiece, t *store.Thread, coordinator string) []stageState {
	for _, p := range pieces {
		if p.members[t.ID] != nil {
			return e.foldedChecks(p.folded, coordinator)
		}
	}
	return nil
}

// checksPassed: no stage of a chat, and none of the checks started for its work, holds a merge.
func (e *Engine) checksPassed(t *store.Thread, started []stageState) (bool, error) {
	stages, err := e.workStages(t)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(stages, func(s stageState) bool { return !s.ok() }) &&
		!slices.ContainsFunc(started, func(s stageState) bool { return !s.startedOK() }), nil
}

// startedOK: a check the coordinator started doesn't hold a merge.
func (s stageState) startedOK() bool {
	return s.State == stagePassed || s.State == stageSkipped || s.State == checkReported
}

// startedGate is such a check's gate on a request. Its key is its stage's, which the apps know; one
// without a verdict goes without a state, which they'd show as failed.
func (e *Engine) startedGate(s stageState) PRGate {
	name := stageName(s.Stage)
	g := PRGate{Key: s.Stage, OK: s.startedOK(), State: s.State, Label: name + map[string]string{stagePassed: " passed", stageRunning: " running",
		stageWaiting: " hasn't reported yet", stageFailed: " failed", stageBlocked: " stopped on an error", checkReported: " reported"}[s.State]}
	if s.State == checkReported {
		g.State = ""
	}
	if c, err := e.st.Thread(s.Consult); err == nil && c.Title != "" {
		g.Detail = fmt.Sprintf("%s: “%s”, started by the coordinator", name, c.Title)
	}
	return g
}

// checkReported: a check that gave no verdict (an agent may leave it out).
const checkReported = "reported"

// foldedChecks: how the reviewers and testers the coordinator started stand. One that reported
// before another of its kind was started, and reported too, no longer counts.
func (e *Engine) foldedChecks(folded []*store.Thread, coordinator string) []stageState {
	type check struct {
		stageState
		started, reported int64
	}
	var all []check
	for _, t := range folded {
		stage := checkerStage(t.Role)
		if stage == stagePlanner {
			continue
		}
		k := check{stageState{Stage: stage, State: stageWaiting, Consult: t.ID}, t.Created, 0}
		var m struct{ Verdict string }
		ev, err := e.st.LatestEventWith(t.ID, "agent_message", map[string]string{"from": t.ID, "to": coordinator, "kind": "report"})
		switch {
		case err == nil:
			_ = json.Unmarshal(ev.Payload, &m)
			k.reported = ev.TS
		case !errors.Is(err, store.ErrNotFound): // (not known to have passed: not ready)
			log.Printf("work card: %s's report: %v", t.ID, err)
			all = append(all, k)
			continue
		}
		more, _ := e.st.StartingMail(t.ID)
		switch {
		case working(t):
			k.State = stageRunning
		case more > 0 && !t.Archived: // (asked again)
		case m.Verdict == verdictPass:
			k.State = stagePassed
		case m.Verdict == verdictFail:
			k.State = stageFailed
		case k.reported > 0:
			k.State = checkReported
		case t.Archived || t.Status == "stopped" || t.Status == "done": // (called off)
			k.State = stageSkipped
		case t.Status == "error":
			k.State = stageBlocked
		}
		all = append(all, k)
	}
	var out []stageState
	for _, k := range all {
		again := k.reported > 0 && k.State != stageRunning && k.State != stageWaiting && slices.ContainsFunc(all, func(o check) bool {
			return o.Stage == k.Stage && o.started > k.reported && o.reported > 0
		})
		if !again {
			out = append(out, k.stageState)
		}
	}
	return out
}

// workStageCache keeps what stageStates answered for the cards: it reads thousands of a chat's
// steps, and the cards are read again after every change in the project.
type workStageCache struct {
	mu sync.Mutex
	m  map[string]workStageEntry
}

type workStageEntry struct {
	last   int64 // the chat's newest event that orders its stages
	set    string
	at     time.Time
	states []stageState
}

// workStages is stageStates, read again only after something it depends on changed; for a chat
// at work, whose every step is such a change, at most every workStagesFor.
func (e *Engine) workStages(t *store.Thread) ([]stageState, error) {
	if !e.stageGated(t) {
		return nil, nil
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return nil, err
	}
	rec, err := e.syncStages(t.ID)
	if err != nil {
		return nil, err
	}
	last, err := e.lastEvent(t.ID) // (before the stages are read: what comes meanwhile isn't missed)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal([]any{p.Stages, rec, working(t)})
	if err != nil {
		return nil, err
	}
	c := &e.workStage
	c.mu.Lock()
	was, there := c.m[t.ID]
	c.mu.Unlock()
	if there && was.set == string(raw) && (was.last == last || working(t) && time.Since(was.at) < workStagesFor) {
		return was.states, nil
	}
	now := time.Now()
	states, err := e.stageStates(t, nil)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) > 1000 {
		c.m = map[string]workStageEntry{}
	}
	c.m[t.ID] = workStageEntry{last, string(raw), now, states}
	return states, nil
}

// outcomeLine is an agent's own one-line outcome, as plain text.
func outcomeLine(s string) string {
	return clip(unmarked(strings.Join(strings.Fields(s), " ")), workOutcome)
}

var (
	workMarks = lazyRegexp("^[#>*+\\-\\s]+|[*_`]{1,3}")
	workLink  = lazyRegexp(`\[([^\]]*)\]\([^)]*\)`)
	workLead  = lazyRegexp(`(?i)^(done|complete[d]?|finished|result|summary|outcome|changes|status)\s*([.:!—–-]+\s*|$)`)
)

func unmarked(s string) string {
	return strings.TrimSpace(workMarks.ReplaceAllString(workLink.ReplaceAllString(s, "$1"), ""))
}

// reportOutcome is the outcome of a report written without one: its first line that says
// something, up to the end of its first sentence.
func reportOutcome(text string) string {
	code := false
	for _, ln := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "```") {
			code = !code
			continue
		}
		if code || strings.HasPrefix(strings.TrimSpace(ln), "|") {
			continue
		}
		ln = unmarked(ln)
		ln = strings.TrimSpace(workLead.ReplaceAllString(ln, ""))
		if len(strings.Fields(ln)) < 3 { // (a heading: "Changes")
			continue
		}
		if i := strings.Index(ln, ". "); i > 20 {
			ln = ln[:i]
		}
		return clip(titleCase(strings.TrimSuffix(ln, ".")), workOutcome)
	}
	return ""
}

// ---------- read marks and live updates ----------

// MarkWorkSeen marks a coordinator's cards seen up to the events the user had before them, and
// tells their other devices.
func (e *Engine) MarkWorkSeen(projectID, chatID string, through map[string]int64) (int, error) {
	if _, err := e.workChat(projectID, chatID); err != nil {
		return 0, err
	}
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return 0, err
	}
	main := mainChatOf(threads)
	for id := range through {
		if id == chatID {
			continue
		}
		t, err := e.st.Thread(id)
		if errors.Is(err, store.ErrNotFound) {
			continue // (deleted since the list was read: the others are marked still)
		}
		if err != nil {
			return 0, err
		}
		if t.ParentID != chatID && !(standalone(t) && t.ProjectID == projectID && main != nil && main.ID == chatID) {
			return 0, fmt.Errorf("%q isn't a card of this chat", clip(id, 40))
		}
	}
	n, err := e.st.MarkWorkSeen(projectID, through)
	if err == nil && n > 0 {
		e.Emit(projectID, "", "work", map[string]string{"project": projectID}, true)
	}
	return n, err
}

// workChanges: the events after which a card may read differently.
var workChanges = map[string]bool{"status": true, "thread": true, "thread_deleted": true, "todo_update": true, "question": true, "question_closed": true, "answer": true,
	"approval": true, "approval_resolved": true, "agent_message": true, "media": true, "artifact": true, "artifacts_deleted": true, "pull_request": true,
	"pr_status": true, "consult": true, "consult_ack": true, "error": true, "subagent_started": true, "timer": true,
	"feed": true, "automation": true, "user_message": true, "run_started": true, "run_finished": true} // (these five: the Dashboard's rows and their order, worksummary.go)

// workNotifier gathers a burst of changes into one `work` event per project.
type workNotifier struct {
	mu  sync.Mutex
	due map[string]bool
}

// workChanged tells the apps, a moment later, that a project's cards changed.
func (e *Engine) workChanged(projectID, typ string) {
	if projectID == "" || !workChanges[typ] {
		return
	}
	n := &e.workNote
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.due[projectID] {
		return
	}
	if n.due == nil {
		n.due = map[string]bool{}
	}
	n.due[projectID] = true
	time.AfterFunc(workNotifyAfter, func() {
		n.mu.Lock()
		delete(n.due, projectID)
		n.mu.Unlock()
		if e.bgCtx.Err() == nil {
			e.Emit(projectID, "", "work", map[string]string{"project": projectID}, true)
			e.goBG(func() { e.emitTodoChecks(projectID) })
		}
	})
}
