package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The Dashboard's one call: every project's top rows (its Work cards, cut down, and what no
// card shows), and what waits for the user on the server itself.

const (
	summaryRows   = 3
	summaryAsks   = 2
	summaryText   = 300
	summaryAtOnce = 3 // projects read at a time (the store has 4 connections)
)

// WorkSummary is what GET /work answers.
type WorkSummary struct {
	Projects []ProjectSummary `json:"projects"` // those that need the user first, then by being worked on, then the latest
	Server   ServerSummary    `json:"server"`
	Now      int64            `json:"now"`
}

type ProjectSummary struct {
	ProjectID string       `json:"project_id"`
	Chat      string       `json:"chat"` // its coordinator ("" none yet)
	Counts    WorkCounts   `json:"counts"`
	Rows      []SummaryRow `json:"rows"`
	More      int          `json:"more"` // rows left out
	Updated   int64        `json:"updated"`
	Error     string       `json:"error,omitempty"` // it couldn't be read; the others could
}

// SummaryRow is a Work card ("agent", "coordinator"), or a "chat" without a coordinator, a
// "pull" of no card, an "automation" that failed, an urgent "alert".
type SummaryRow struct {
	Kind      string            `json:"kind"`
	ID        string            `json:"id"`
	Group     string            `json:"group"`
	Title     string            `json:"title"`
	Role      string            `json:"role,omitempty"`
	Status    string            `json:"status,omitempty"`
	Outcome   string            `json:"outcome,omitempty"`
	Error     string            `json:"error,omitempty"`
	New       bool              `json:"new"`
	NewKind   string            `json:"new_kind,omitempty"`
	Updated   int64             `json:"updated"`
	Steps     *WorkSteps        `json:"steps,omitempty"`
	Asks      []store.InboxItem `json:"asks"`
	AsksTotal int               `json:"asks_total"`
	Pulls     []WorkPull        `json:"pulls"`
}

type ServerSummary struct {
	Items     []store.InboxItem `json:"items"`
	Approvals []ServerApproval  `json:"approvals"` // an Owner device's only
}

// ServerApproval is another device's request waiting for an Owner.
type ServerApproval struct {
	ID         string `json:"id"`
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name"`
	Purpose    string `json:"purpose"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	ExpiresAt  int64  `json:"expires_at"`
	Created    int64  `json:"created"`
}

// WorkSummary puts the Dashboard together, for one project or ("") all of them. device is
// the one asking (nil: none is known).
func (e *Engine) WorkSummary(projectID string, device *store.AuthDevice) (*WorkSummary, error) {
	var ids []string
	if projectID != "" {
		if _, err := e.st.Project(projectID); err != nil {
			return nil, err
		}
		ids = []string{projectID}
	} else {
		ps, err := e.st.Projects()
		if err != nil {
			return nil, err
		}
		for i := range ps {
			ids = append(ids, ps[i].ID)
		}
	}
	v := &WorkSummary{Projects: []ProjectSummary{}, Now: time.Now().UnixMilli()}
	// (side by side: a big project's events take tens of milliseconds to read)
	found, room := make([]*ProjectSummary, len(ids)), make(chan struct{}, summaryAtOnce)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			room <- struct{}{}
			defer func() { <-room }()
			p, err := e.projectSummary(id)
			if err != nil {
				if _, gone := e.st.Project(id); errors.Is(gone, store.ErrNotFound) {
					return // (deleted meanwhile)
				}
				log.Printf("project %s: its work for the dashboard: %v", id, err)
				p = &ProjectSummary{ProjectID: id, Rows: []SummaryRow{}, Error: clip(err.Error(), summaryText)}
			}
			found[i] = p
		})
	}
	wg.Wait()
	for _, p := range found {
		if p != nil {
			v.Projects = append(v.Projects, *p)
		}
	}
	slices.SortFunc(v.Projects, func(a, b ProjectSummary) int { // (the apps sort the same way after reading one again)
		return cmp.Or(cmp.Compare(b2n(b.Counts.Needs > 0), b2n(a.Counts.Needs > 0)),
			cmp.Compare(b2n(b.Counts.Working > 0), b2n(a.Counts.Working > 0)), cmp.Compare(b.Updated, a.Updated), strings.Compare(a.ProjectID, b.ProjectID))
	})
	var err error
	v.Server, err = e.serverSummary(device, v.Now)
	return v, err
}

func (e *Engine) projectSummary(projectID string) (*ProjectSummary, error) {
	threads, err := e.st.Threads(projectID)
	if err != nil {
		return nil, err
	}
	all, err := e.st.PullRequests(projectID, "")
	if err != nil {
		return nil, err
	}
	p := &ProjectSummary{ProjectID: projectID}
	var coord *store.Thread
	for i := range threads {
		if t := &threads[i]; isMainChat(t) && (coord == nil || t.Created < coord.Created) {
			coord = t
		}
	}
	active := map[string]int64{}
	for i := range threads {
		if t := &threads[i]; !t.Archived && !e.isTidy(t) {
			if active[t.ID], err = e.lastActivity(t); err != nil {
				return nil, err
			}
			p.Updated = max(p.Updated, active[t.ID])
		}
	}
	rows, carried := []SummaryRow{}, map[string]bool{}
	if coord != nil {
		p.Chat = coord.ID
		w, taken, err := e.work(coord, threads, all)
		if err != nil {
			return nil, err
		}
		carried = taken
		p.Counts = w.Counts
		for i := range w.Cards {
			c := &w.Cards[i]
			p.Updated = max(p.Updated, c.Updated)
			if c.Group == workEarlier {
				continue
			}
			r := cardRow(c)
			if c.Group == workWorking {
				for _, t := range c.members {
					r.Updated = max(r.Updated, active[t.ID])
				}
			}
			rows = append(rows, r)
		}
	}
	extra, err := e.extraRows(projectID, threads, all, carried, active)
	if err != nil {
		return nil, err
	}
	for _, r := range extra {
		switch r.Group {
		case workNeeds:
			p.Counts.Needs++
		case workReady:
			p.Counts.Ready++
		case workWorking:
			p.Counts.Working++
		}
		p.Updated = max(p.Updated, r.Updated)
	}
	rows = append(rows, extra...)
	sortRows(rows)
	n := min(len(rows), summaryRows)
	p.Rows, p.More = rows[:n], len(rows)-n
	return p, nil
}

// lastActivity: a chat's last message, or when a turn of it last started or ended. (Its updated also
// moves when it's renamed or its container starts or stops: opening the app would reorder the projects.)
func (e *Engine) lastActivity(t *store.Thread) (int64, error) {
	evs, err := e.st.RecentEvents(t.ID, []string{"user_message", "agent_message", "run_started", "run_finished"}, 1)
	if err != nil || len(evs) == 0 {
		return t.Created, err
	}
	return evs[0].TS, nil
}

// sortRows: what needs the user, then what is being worked on, then the rest, the latest
// activity first in each.
func sortRows(rows []SummaryRow) {
	rank := func(group string) int {
		switch group {
		case workNeeds:
			return 0
		case workWorking:
			return 1
		}
		return 2
	}
	slices.SortFunc(rows, func(a, b SummaryRow) int {
		return cmp.Or(cmp.Compare(rank(a.Group), rank(b.Group)), cmp.Compare(b.Updated, a.Updated), strings.Compare(a.Kind, b.Kind), strings.Compare(a.ID, b.ID))
	})
}

func cardRow(c *WorkCard) SummaryRow {
	r := SummaryRow{Kind: c.Kind, ID: c.ID, Group: c.Group, Title: c.Title, Role: c.Role, Status: c.Status, Outcome: clip(c.Outcome, summaryText),
		Error: clip(c.Error, summaryText), New: c.New, NewKind: c.NewKind, Updated: c.Updated, Steps: c.Steps, Pulls: []WorkPull{}}
	r.setAsks(c.Asks)
	// (what can be merged first: it's why the card is among the ready ones)
	pulls := slices.Clone(c.Pulls)
	slices.SortStableFunc(pulls, func(a, b WorkPull) int { return b2n(b.Ready) - b2n(a.Ready) })
	r.Pulls = append(r.Pulls, pulls[:min(len(pulls), 2)]...)
	return r
}

func (r *SummaryRow) setAsks(asks []store.InboxItem) {
	r.AsksTotal = len(asks)
	r.Asks = append([]store.InboxItem{}, asks[:min(len(asks), summaryAsks)]...)
}

// extraRows is what needs the user, or goes on, in a project and is on none of its cards.
func (e *Engine) extraRows(projectID string, threads []store.Thread, all []store.PullRequest, carried map[string]bool, active map[string]int64) ([]SummaryRow, error) {
	var out []SummaryRow
	row := func(r SummaryRow, asks ...store.InboxItem) {
		r.Pulls = nonNilSlice(r.Pulls)
		r.setAsks(asks)
		out = append(out, r)
	}
	byID := map[string]*store.Thread{}
	for i := range threads {
		byID[threads[i].ID] = &threads[i]
	}
	root := func(t *store.Thread) *store.Thread {
		for n := 0; n < 64 && byID[t.ParentID] != nil; n++ { // (a loop in the data ends)
			t = byID[t.ParentID]
		}
		return t
	}
	// (chats without a coordinator, their agents included)
	var ids []string
	busy, latest := map[string]bool{}, map[string]int64{}
	for i := range threads {
		if t := &threads[i]; root(t).Kind == "chat" && !t.Archived {
			ids = append(ids, t.ID)
			busy[root(t).ID] = busy[root(t).ID] || working(t)
			latest[root(t).ID] = max(latest[root(t).ID], active[t.ID])
		}
	}
	asks, err := e.st.OpenInboxOf(ids)
	if err != nil {
		return nil, err
	}
	of := map[string][]store.InboxItem{}
	for _, it := range asks {
		r := root(byID[it.ThreadID])
		of[r.ID] = append(of[r.ID], it)
	}
	for i := range threads {
		t := &threads[i]
		if t.Kind != "chat" || t.ParentID != "" || t.Archived {
			continue
		}
		r := SummaryRow{Kind: "chat", ID: t.ID, Title: t.Title, Status: t.Status, Updated: latest[t.ID]}
		switch {
		case len(of[t.ID]) > 0:
			r.Group = workNeeds
		case busy[t.ID]:
			r.Group = workWorking
		default:
			continue
		}
		row(r, of[t.ID]...)
	}
	pulls, err := e.st.CurrentPullRequests(projectID, 0, 0) // (the open ones)
	if err != nil {
		return nil, err
	}
	// (each coordinator's work is put together once, however many requests it has)
	pieces := map[string][]*workPiece{}
	passed := func(t *store.Thread) (bool, error) {
		chat := root(t)
		if chat.ParentID != "" {
			return false, store.ErrNotFound
		}
		if chat.ID == t.ID || chat.Kind != "orchestrator" {
			return e.checksPassed(t, nil)
		}
		if _, ok := pieces[chat.ID]; !ok {
			var err error
			if pieces[chat.ID], err = e.workPieces(chat, threads, all, time.Now()); err != nil {
				return false, err
			}
		}
		return e.checksPassed(t, e.checksIn(pieces[chat.ID], t, chat.ID))
	}
	for _, pr := range pulls {
		key, t := pullKey(pr.Repo, pr.Number), byID[pr.ThreadID]
		if carried[key] || t == nil || !pullReady(&pr) {
			continue
		}
		if ok, err := passed(t); err != nil { // (not known to have passed: not ready)
			log.Printf("request %s: its checks: %v", key, err)
			continue
		} else if !ok {
			continue
		}
		row(SummaryRow{Kind: "pull", ID: key, Group: workReady, Title: pr.Title, Updated: pr.Updated, Pulls: []WorkPull{{PullRequest: pr, Ready: true}}})
	}
	autos, err := e.Automations(projectID)
	if err != nil {
		return nil, err
	}
	for i := range autos {
		x := &autos[i]
		failed := x.LastError != "" || x.Last != nil && (x.Last.Status == "error" || x.Last.Status == "start_failed")
		if !x.Enabled || !failed {
			continue
		}
		r := SummaryRow{Kind: "automation", ID: x.ID, Group: workNeeds, Title: x.Name, Error: x.LastError, Updated: x.LastRun}
		if x.Last != nil {
			r.Error, r.Updated = cmp.Or(r.Error, x.Last.Error), max(r.Updated, x.Last.Started, x.Last.Ended)
		}
		r.Error = clip(r.Error, summaryText)
		row(r)
	}
	alerts, _, err := e.st.ListFeed(store.FeedFilter{Project: projectID, Kinds: []string{"alert"}, Unread: true, Limit: 100})
	if err != nil {
		return nil, err
	}
	for _, it := range alerts {
		if it.Severity == "urgent" {
			row(SummaryRow{Kind: "alert", ID: it.ID, Group: workNeeds, Title: it.Title, Updated: it.Updated})
		}
	}
	return out, nil
}

func (e *Engine) serverSummary(device *store.AuthDevice, now int64) (ServerSummary, error) {
	s := ServerSummary{Items: []store.InboxItem{}, Approvals: []ServerApproval{}}
	items, err := e.st.OpenInboxServer()
	if err != nil {
		return s, err
	}
	signIns := map[string]bool{}
	for _, it := range items {
		if it.Kind == "mcp_auth" { // (one per project whose agents use the tool: one sign-in settles them all)
			var b struct {
				Server string `json:"server_id"`
			}
			_ = json.Unmarshal([]byte(it.Body), &b)
			if signIns[b.Server] {
				continue
			}
			signIns[b.Server] = true
		}
		s.Items = append(s.Items, it)
	}
	if !device.IsOwner() {
		return s, nil
	}
	cs, err := e.st.AuthConfirmations("pending")
	if err != nil {
		return s, err
	}
	devices, err := e.st.AuthDevices()
	if err != nil {
		return s, err
	}
	names := map[string]string{}
	for i := range devices {
		names[devices[i].ID] = devices[i].Name
	}
	for _, c := range cs {
		if c.DeviceID != device.ID && c.ExpiresAt > now {
			s.Approvals = append(s.Approvals, ServerApproval{c.ID, c.DeviceID, names[c.DeviceID], c.Purpose, c.Method, c.Path, c.ExpiresAt, c.Created})
		}
	}
	slices.SortStableFunc(s.Approvals, func(a, b ServerApproval) int {
		return cmp.Or(cmp.Compare(a.ExpiresAt, b.ExpiresAt), strings.Compare(a.ID, b.ID))
	})
	return s, nil
}
