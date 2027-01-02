package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type workBench struct {
	*testing.T
	e     *Engine
	p     *store.Project
	coord *store.Thread
}

func newWorkBench(t *testing.T) *workBench {
	e := newTestEngine(t)
	p := &store.Project{Name: "Storefront"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	b := &workBench{t, e, p, nil}
	b.coord = b.thread("", "orchestrator", "", "Storefront")
	return b
}

func (b *workBench) thread(parent, kind, role, title string) *store.Thread {
	b.Helper()
	th := &store.Thread{ProjectID: b.p.ID, ParentID: parent, Kind: kind, Role: role, Title: title, Status: "idle"}
	if err := b.e.st.CreateThread(th); err != nil {
		b.Fatal(err)
	}
	return th
}

// agent: one the coordinator started with a task.
func (b *workBench) agent(role, title, task string) *store.Thread {
	b.Helper()
	th := b.thread(b.coord.ID, "sub", role, title)
	b.e.Emit(b.p.ID, b.coord.ID, "subagent_started", map[string]string{"child": th.ID, "task": task}, false)
	return th
}

func (b *workBench) report(th *store.Thread, text, outcome string) {
	for _, id := range []string{th.ID, b.coord.ID} {
		b.e.Emit(b.p.ID, id, "agent_message", map[string]string{"from": th.ID, "to": b.coord.ID, "kind": "report", "text": text, "outcome": outcome}, false)
	}
	b.e.Emit(b.p.ID, b.coord.ID, "subagent_finished", map[string]string{"child": th.ID}, false)
}

func (b *workBench) pull(th *store.Thread, n int, set func(*store.PullRequest)) *store.PullRequest {
	b.Helper()
	pr := &store.PullRequest{ThreadID: th.ID, Repo: "storefront", ProjectID: b.p.ID, Kind: "pull_request", Number: n, Title: th.Title,
		URL: "https://github.com/acme/storefront/pull/" + strconv.Itoa(n), State: "open", Checks: "passing"}
	if err := b.e.st.PutPullRequest(pr); err != nil {
		b.Fatal(err)
	}
	b.move(th, pr, set)
	return pr
}

func (b *workBench) move(th *store.Thread, pr *store.PullRequest, set func(*store.PullRequest)) {
	b.Helper()
	pr.State, pr.Checks = "open", "passing"
	if set != nil {
		set(pr)
	}
	if err := b.e.st.UpdatePullRequest(pr); err != nil {
		b.Fatal(err)
	}
	b.e.emitPullStatus(th, pr)
}

func (b *workBench) ask(th *store.Thread, q string) *store.InboxItem {
	b.Helper()
	it := &store.InboxItem{ProjectID: b.p.ID, ThreadID: th.ID, Kind: "question", Body: q}
	if err := b.e.st.PutInbox(it); err != nil {
		b.Fatal(err)
	}
	b.e.Emit(b.p.ID, th.ID, "question", map[string]string{"id": it.ID, "text": q}, false)
	return it
}

// answer answers a question. Its chat doesn't start on it: with no model here, that fails at some
// moment during the test.
func (b *workBench) answer(it *store.InboxItem, text string) {
	b.Helper()
	start := b.e.lock("start:" + it.ThreadID)
	start.Lock()
	b.Cleanup(start.Unlock)
	if err := b.e.AnswerInbox(it.ID, text); err != nil {
		b.Fatal(err)
	}
}

func (b *workBench) view() *WorkView {
	b.Helper()
	v, err := b.e.Work(b.p.ID, b.coord.ID)
	if err != nil {
		b.Fatal(err)
	}
	return v
}

func (b *workBench) card(id string) WorkCard {
	b.Helper()
	for _, c := range b.view().Cards {
		if c.ID == id {
			return c
		}
	}
	b.Fatalf("no card for %s", id)
	return WorkCard{}
}

func (b *workBench) see(id string) {
	b.Helper()
	if _, err := b.e.MarkWorkSeen(b.p.ID, b.coord.ID, map[string]int64{id: b.card(id).Through}); err != nil {
		b.Fatal(err)
	}
}

// Each group, in the order the apps list them, and the counts above them.
func TestWorkGroups(t *testing.T) {
	b := newWorkBench(t)
	busy := b.agent("implementer", "Tests", "Write tests")
	_ = b.e.st.SetThreadStatus(busy.ID, "running")
	_ = b.e.st.SetTodos(busy.ID, json.RawMessage(`[{"content":"Pay","status":"completed"},{"content":"Decline a payment","status":"in_progress"}]`))
	seen := b.agent("implementer", "Dates", "Show dates")
	b.report(seen, "Each item says when it arrives.", "")
	b.see(seen.ID)
	fresh := b.agent("implementer", "Promo", "Cut a promo")
	b.report(fresh, "Twelve seconds, silent.", "12 s cut, silent, ready to post")
	ready := b.agent("implementer", "API", "Speed it up")
	b.report(ready, "It is fast.", "")
	b.pull(ready, 214, nil)
	asks := b.agent("implementer", "Coupon", "Fix it")
	b.ask(asks, "Should codes ignore case?")

	v := b.view()
	var got []string
	for _, c := range v.Cards {
		got = append(got, c.Title+":"+c.Group)
	}
	if want := "Coupon:needs API:ready Promo:new Tests:working Dates:earlier"; strings.Join(got, " ") != want {
		t.Errorf("cards = %v\nwant %s", got, want)
	}
	if v.Counts != (WorkCounts{Needs: 1, Ready: 1, New: 3, Working: 1}) {
		t.Errorf("counts = %+v", v.Counts)
	}
	if c := b.card(fresh.ID); c.Outcome != "12 s cut, silent, ready to post" || c.NewKind != "report" {
		t.Errorf("promo: outcome %q, new for %q", c.Outcome, c.NewKind)
	}
	if s := b.card(busy.ID).Steps; s == nil || s.Done != 1 || s.Total != 2 || s.Now != "Decline a payment" {
		t.Errorf("steps = %+v", s)
	}
	if c := b.card(asks.ID); len(c.Asks) != 1 || c.NewKind != "question" {
		t.Errorf("coupon: %d questions, new for %q", len(c.Asks), c.NewKind)
	}
}

// News after the list was read stays new when that list is marked seen.
func TestWorkSeenKeepsLaterNews(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	b.report(a, "First result is in.", "")
	read := b.card(a.ID).Through
	b.report(a, "Second result is in.", "")
	if _, err := b.e.MarkWorkSeen(b.p.ID, b.coord.ID, map[string]int64{a.ID: read}); err != nil {
		t.Fatal(err)
	}
	c := b.card(a.ID)
	if !c.New || c.Group != workNew || c.Outcome != "Second result is in" {
		t.Errorf("after marking the first list: new %v, %s, %q", c.New, c.Group, c.Outcome)
	}
	if b.see(a.ID); b.card(a.ID).New {
		t.Error("still new once seen")
	}
	if _, err := b.e.MarkWorkSeen(b.p.ID, b.coord.ID, map[string]int64{b.thread(a.ID, "sub", "helper", "Its own agent").ID: 1}); err == nil {
		t.Error("marked a chat that isn't a card")
	}
	b.report(a, "Third result is in.", "")
	if n, err := b.e.MarkWorkSeen(b.p.ID, b.coord.ID, map[string]int64{"t_deleted": 1, a.ID: b.card(a.ID).Through}); err != nil || n != 1 {
		t.Errorf("a card deleted since the list was read: %d marked, %v, want the other one marked", n, err)
	}
}

// What makes a card new, and what doesn't.
func TestWorkNews(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	media := func(sha string) {
		b.e.Emit(b.p.ID, a.ID, "media", map[string]string{"sha": sha, "mime": "image/png", "name": sha + ".png", "caption": "The cart"}, false)
	}
	expect := func(what string, isNew bool, kind string) {
		t.Helper()
		if c := b.card(a.ID); c.New != isNew || c.NewKind != kind {
			t.Errorf("%s: new %v for %q, want %v for %q", what, c.New, c.NewKind, isNew, kind)
		}
		b.see(a.ID)
	}
	expect("just started", false, "")
	_ = b.e.st.SetThreadStatus(a.ID, "running")
	media("a")
	expect("a picture while it works", false, "")
	_ = b.e.st.SetThreadStatus(a.ID, "idle")
	media("b")
	expect("a picture afterwards", true, "proof")
	pr := b.pull(a, 7, func(p *store.PullRequest) { p.Draft = true })
	expect("a draft", false, "")
	b.move(a, pr, func(p *store.PullRequest) { p.Draft, p.Checks = true, "failing" })
	expect("checks turned failing", true, "checks_failing")
	b.move(a, pr, func(p *store.PullRequest) { p.Draft, p.Checks, p.Reviews = true, "failing", 1 })
	expect("still failing", false, "")
	b.move(a, pr, func(p *store.PullRequest) { p.Draft = false })
	expect("ready", true, "pull_ready")
	b.move(a, pr, func(p *store.PullRequest) { p.State = "merged" })
	expect("merged", true, "pull_merged")
	it := b.ask(a, "Which one?")
	b.answer(it, "This one")
	if c := b.card(a.ID); c.New || c.Group == workNeeds {
		t.Errorf("an answered question: new %v, %s", c.New, c.Group)
	}
	b.e.Emit(b.p.ID, a.ID, "error", map[string]string{"message": "The model refused\nmore"}, false)
	_ = b.e.st.SetThreadStatus(a.ID, "error")
	if c := b.card(a.ID); c.NewKind != "stopped" || c.Error != "The model refused" || c.Outcome != c.Error {
		t.Errorf("stopped: new for %q, error %q, outcome %q", c.NewKind, c.Error, c.Outcome)
	}
}

// A request is ready only when nothing stored stands in the way of merging it.
func TestWorkPullReady(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*store.PullRequest)
		want bool
	}{
		"in order":          {func(*store.PullRequest) {}, true},
		"no checks":         {func(p *store.PullRequest) { p.Checks = "none" }, true},
		"draft":             {func(p *store.PullRequest) { p.Draft = true }, false},
		"conflict":          {func(p *store.PullRequest) { p.Conflict = true }, false},
		"changes requested": {func(p *store.PullRequest) { p.ChangesRequested = true }, false},
		"checks running":    {func(p *store.PullRequest) { p.Checks = "pending" }, false},
		"checks unknown":    {func(p *store.PullRequest) { p.Checks = "unknown" }, false},
		"merged":            {func(p *store.PullRequest) { p.State = "merged" }, false},
	} {
		pr := &store.PullRequest{State: "open", Checks: "passing"}
		tc.set(pr)
		if got := pullReady(pr); got != tc.want {
			t.Errorf("%s: ready %v, want %v", name, got, tc.want)
		}
	}
}

// A project's reviewer that hasn't run keeps a request out of Ready to merge, as it keeps the
// preview's gate shut; its verdict is news from the moment it's acknowledged.
func TestWorkReadyWaitsForStages(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	b.e.Emit(b.p.ID, a.ID, "tool_call", map[string]any{"id": "1", "title": "edit", "kind": "edit", "status": "completed", "input": `{"path":"/work/storefront/a.go"}`}, false)
	if err := b.e.st.SetSetting(stagesKey(a.ID), `{"slots":["reviewer"]}`); err != nil {
		t.Fatal(err)
	}
	b.stagedProject()
	b.pull(a, 7, nil)
	c := b.card(a.ID)
	if c.Pulls[0].Ready || c.Group == workReady {
		t.Errorf("ready while its reviewer hasn't run: %+v", c.CheckedBy)
	}
	if len(c.CheckedBy) != 1 || c.CheckedBy[0].Stage != stageReviewer {
		t.Errorf("checked by %+v, want the reviewer", c.CheckedBy)
	}
}

// Work with an open request isn't put away in Earlier, seen or not, archived or not, whatever
// keeps the request from being merged: it goes there once the request is merged or closed.
func TestWorkOpenRequestStaysListed(t *testing.T) {
	for name, set := range map[string]func(*store.PullRequest){
		"failing": func(p *store.PullRequest) { p.Checks = "failing" },
		"draft":   func(p *store.PullRequest) { p.Draft = true },
	} {
		for _, end := range []string{"merged", "closed"} {
			b := newWorkBench(t)
			a := b.agent("implementer", "API", "x")
			helper := b.thread(a.ID, "sub", "implementer", "Client")
			b.report(a, "It is fast.", "")
			pr := b.pull(helper, 7, set)
			is := func(when, want string) {
				t.Helper()
				b.see(a.ID)
				if c := b.card(a.ID); c.Group != want || c.New {
					t.Errorf("%s, %s: %s, new %v; want %s, seen", name, when, c.Group, c.New, want)
				}
			}
			is("seen", workNew)
			if n := b.view().Counts.New; n != 0 {
				t.Errorf("%s: %d counted new once seen", name, n)
			}
			_ = b.e.st.SetThreadStatus(a.ID, "running")
			is("at work", workWorking)
			_ = b.e.st.SetThreadStatus(a.ID, "done")
			if err := b.e.st.SetArchived(a.ID, true); err != nil {
				t.Fatal(err)
			}
			(&doneTree{e: b.e}).age(t, a.ID)
			for range workLive + 2 {
				b.agent("implementer", "Later", "y")
			}
			is("archived long ago, with many after it", workNew)
			b.move(helper, pr, func(p *store.PullRequest) { p.State = end })
			for _, c := range b.view().Cards {
				if c.ID == a.ID {
					t.Errorf("%s: still listed (%s) once its request was %s", name, c.Group, end)
				}
			}
			if err := b.e.st.SetArchived(a.ID, false); err != nil {
				t.Fatal(err)
			}
			if err := b.e.st.SetThreadStatus(a.ID, "idle"); err != nil {
				t.Fatal(err)
			}
			is("unarchived after it was "+end, workEarlier)
		}
	}
}

// The agent's own testers and agents are part of its card, and so is a reviewer the coordinator
// started for exactly this work; any other has a card of its own.
func TestWorkFolding(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	other := b.agent("implementer", "Coupon", "y")
	b.pull(a, 214, nil)
	b.pull(other, 21, nil)
	tester := b.thread(a.ID, "sub", "tester", "Tester")
	b.e.Emit(b.p.ID, tester.ID, "media", map[string]string{"sha": "s1", "mime": "video/mp4", "name": "cart.mp4"}, false)
	byURL := b.agent("reviewer", "Review 214", "Review https://github.com/acme/storefront/pull/214 in depth.")
	byBranch := b.agent("code-reviewer", "Review branch", "Review sb/"+a.ID+".")
	b.report(byURL, "Two small notes, nothing blocking.", "")
	bare := b.agent("reviewer", "Review #214", "Review PR #214")
	both := b.agent("reviewer", "Review both", "Review "+a.ID+" and "+other.ID)

	cards := map[string]WorkCard{}
	for _, c := range b.view().Cards {
		cards[c.ID] = c
	}
	if len(cards) != 4 || cards[bare.ID].ID == "" || cards[both.ID].ID == "" {
		t.Fatalf("cards = %d, want the two agents, and the reviewers that name none or both", len(cards))
	}
	c := cards[a.ID]
	if c.ProofTotal != 1 {
		t.Errorf("proof = %d, want its tester's video", c.ProofTotal)
	}
	if len(c.CheckedBy) != 2 || c.CheckedBy[0].Consult == c.CheckedBy[1].Consult {
		t.Fatalf("checked by %+v, want both reviewers", c.CheckedBy)
	}
	for _, s := range c.CheckedBy {
		if want := map[string]string{byURL.ID: checkReported, byBranch.ID: stageWaiting}[s.Consult]; s.State != want {
			t.Errorf("reviewer %s: %s, want %s", s.Consult, s.State, want)
		}
	}
	if len(cards[other.ID].CheckedBy) != 0 {
		t.Errorf("…/pull/214 was taken for …/pull/21")
	}
	if _, err := b.e.Work(b.p.ID, a.ID); !errors.Is(err, ErrNotCoordinator) {
		t.Errorf("an agent's own cards: %v", err)
	}
	if _, err := b.e.Work("p_other", b.coord.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("another project's chat: %v", err)
	}
}

// A reviewer the coordinator started holds its work's request back while it's at it and once it
// found something, until it or a later one of its kind reports again, with or without a verdict.
func TestWorkReadyWaitsForStartedReviewer(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	pr := b.pull(a, 214, nil)
	b.see(a.ID)
	is := func(when string, ready, fresh bool, states ...string) {
		t.Helper()
		c := b.card(a.ID)
		var got []string
		for _, s := range c.CheckedBy {
			got = append(got, s.State)
		}
		if c.Pulls[0].Ready != ready || (c.Group == workReady) != ready || c.New != fresh || !slices.Equal(got, states) {
			t.Errorf("%s: ready %v, group %s, new %v (%s), checked by %v; want ready %v, new %v, %v",
				when, c.Pulls[0].Ready, c.Group, c.New, c.NewKind, got, ready, fresh, states)
		}
		pv := b.preview(pr)
		var gates []string
		for _, g := range pv.Gates {
			if g.Key == stageReviewer {
				gates = append(gates, cmp.Or(g.State, checkReported))
			}
		}
		states = slices.DeleteFunc(slices.Clone(states), func(s string) bool { return s == stageSkipped })
		if pv.Mergeable != ready || !slices.Equal(gates, states) {
			t.Errorf("%s: the preview: mergeable %v (%s), reviewer gates %v; want %v, %v", when, pv.Mergeable, pv.Blocked, gates, ready, states)
		}
	}
	set := func(th *store.Thread, status string) {
		t.Helper()
		if err := b.e.st.SetThreadStatus(th.ID, status); err != nil {
			t.Fatal(err)
		}
	}
	verdict := func(th *store.Thread, v string) {
		for _, id := range []string{th.ID, b.coord.ID} {
			b.e.Emit(b.p.ID, id, "agent_message", map[string]string{"from": th.ID, "to": b.coord.ID, "kind": "report", "text": "Looked at it all.", "verdict": v}, false)
		}
		time.Sleep(2 * time.Millisecond) // (the next one starts later)
	}
	is("no reviewer", true, false)

	first := b.agent("reviewer", "Review", "Review "+pr.URL)
	set(first, "running")
	is("reviewing", false, false, stageRunning)
	set(first, "idle")
	verdict(first, verdictFail)
	is("found something", false, true, stageFailed)
	if c := b.card(a.ID); c.NewKind != "check" || c.News[0].Text != "Reviewer found something to fix" {
		t.Errorf("new kind %q, news %+v", c.NewKind, c.News[0])
	}
	b.see(a.ID)

	second := b.agent("reviewer", "Review again", "Review "+pr.URL)
	set(second, "stopped")
	is("the next one called off", false, false, stageSkipped, stageFailed)
	set(second, "idle")
	is("reviewing again", false, false, stageWaiting, stageFailed)
	verdict(second, "")
	is("any later report clears the fail", true, true, checkReported)
	verdict(second, verdictFail)
	is("failed again", false, true, stageFailed)
	verdict(second, "")
	is("its own later report clears it too", true, true, checkReported)
	verdict(second, verdictPass)
	is("passed", true, true, stagePassed)
}

// preview: a request's own side of its preview, the host having nothing against a merge.
func (b *workBench) preview(pr *store.PullRequest) *PullPreview {
	pv := &PullPreview{State: "open", Checks: PRChecks{State: "passing"}}
	b.e.previewLocal(pv, pr, b.p, b.p.ID)
	return pv
}

// One card's requests are held each by its own chat's stages, and all of them by a started check.
func TestWorkReadyMatchesThePreview(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	helper := b.thread(a.ID, "sub", "implementer", "Client")
	plain := b.thread("", "chat", "", "Plain")
	b.stagedProject()
	b.e.Emit(b.p.ID, a.ID, "tool_call", map[string]any{"id": "1", "title": "edit", "kind": "edit", "status": "completed", "input": `{"path":"/work/storefront/a.go"}`}, false)
	if err := b.e.st.SetSetting(stagesKey(a.ID), `{"slots":["reviewer"]}`); err != nil {
		t.Fatal(err)
	}
	own, helpers, other := b.pull(a, 7, nil), b.pull(helper, 8, nil), b.pull(plain, 9, nil)
	is := func(when string, want map[int]bool) {
		t.Helper()
		for _, pr := range b.card(a.ID).Pulls {
			if pr.Ready != want[pr.Number] {
				t.Errorf("%s: the card's #%d: ready %v", when, pr.Number, pr.Ready)
			}
		}
		for _, pr := range []*store.PullRequest{own, helpers, other} {
			if pv := b.preview(pr); pv.Mergeable != want[pr.Number] {
				t.Errorf("%s: the preview of #%d: mergeable %v (%s)", when, pr.Number, pv.Mergeable, pv.Blocked)
			}
		}
	}
	is("its own stage hasn't run", map[int]bool{8: true, 9: true})
	qa := b.agent("qa", "Try the API", "Test "+own.URL)
	is("a tester waits", map[int]bool{9: true})
	b.report(qa, "It works.", "")
	is("the tester reported", map[int]bool{8: true, 9: true})
	if err := b.e.st.SetThreadStatus(qa.ID, "error"); err != nil {
		t.Fatal(err)
	}
	b.agent("tester", "Try it again", "Test "+own.URL)
	if g := b.preview(helpers).Blocked; g != "Tester hasn't reported yet: Tester: “Try it again”, started by the coordinator" {
		t.Errorf("blocked: %q", g)
	}
}

// A failed check holds its work's request however many agents came after both.
func TestWorkFailedCheckOutlastsTheCards(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	pr := b.pull(a, 214, nil)
	rev := b.agent("reviewer", "Review", "Review "+pr.URL)
	b.e.Emit(b.p.ID, rev.ID, "agent_message", map[string]string{"from": rev.ID, "to": b.coord.ID, "kind": "report", "text": "It breaks.", "verdict": verdictFail}, false)
	time.Sleep(2 * time.Millisecond)
	for range workLive + 5 {
		b.agent("implementer", "Later", "y")
	}
	if n := len(b.view().Cards); n != workLive+1 { // (its request is open)
		t.Errorf("%d cards, want %d", n, workLive+1)
	}
	if pv := b.preview(pr); pv.Mergeable {
		t.Error("the preview forgot the failed review")
	}
	b.e.Emit(b.p.ID, a.ID, "status", map[string]string{"status": "idle"}, false)
	if err := b.e.st.SetThreadStatus(a.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	if c := b.card(a.ID); c.Pulls[0].Ready || len(c.CheckedBy) != 1 {
		t.Errorf("the card forgot the failed review: %+v", c.CheckedBy)
	}
}

// Older work keeps its card while a check of it is new, or while any of its chats asks something,
// however many agents came later; the cards are capped all the same.
func TestWorkNewsOnOldWorkKeepsItsCard(t *testing.T) {
	for _, archived := range []bool{false, true} {
		for name, tc := range map[string]struct {
			act  func(b *workBench, a, rev *store.Thread)
			late bool // the reviewer comes after the many
			want func(c WorkCard) bool
		}{
			"a reviewer asks": {func(b *workBench, _, rev *store.Thread) { b.ask(rev, "Is this in scope?") }, true,
				func(c WorkCard) bool { return c.Group == workNeeds && len(c.Asks) == 1 }},
			"a reviewer works": {func(b *workBench, _, rev *store.Thread) { _ = b.e.st.SetThreadStatus(rev.ID, "running") }, true,
				func(c WorkCard) bool { return c.Group == workWorking }},
			"a reviewer failed it": {func(b *workBench, _, rev *store.Thread) {
				b.e.Emit(b.p.ID, rev.ID, "agent_message", map[string]string{"from": rev.ID, "to": b.coord.ID, "kind": "report", "text": "It breaks.", "verdict": verdictFail}, false)
			}, true, func(c WorkCard) bool { return c.NewKind == "check" && !c.Pulls[0].Ready }},
			"a reviewer stopped": {func(b *workBench, _, rev *store.Thread) { _ = b.e.st.SetThreadStatus(rev.ID, "error") }, true,
				func(c WorkCard) bool { return c.CheckedBy[0].State == stageBlocked }},
			"an old reviewer asked": {func(b *workBench, _, rev *store.Thread) { b.ask(rev, "Is this in scope?") }, false,
				func(c WorkCard) bool { return c.Group == workNeeds && len(c.Asks) == 1 }},
			"the work itself asked": {func(b *workBench, a, _ *store.Thread) { b.ask(a, "Which one?") }, false,
				func(c WorkCard) bool { return c.Group == workNeeds && len(c.Asks) == 1 }},
		} {
			t.Run(fmt.Sprintf("%s, the work archived %v", name, archived), func(t *testing.T) {
				b := newWorkBench(t)
				archive := func(th *store.Thread) {
					if archived {
						if err := b.e.st.SetArchived(th.ID, true); err != nil {
							t.Fatal(err)
						}
					}
				}
				many := func() {
					time.Sleep(2 * time.Millisecond)
					for range workLive + 7 {
						archive(b.agent("implementer", "Later", "y"))
					}
					time.Sleep(2 * time.Millisecond)
				}
				a := b.agent("implementer", "API", "x")
				pr := b.pull(a, 214, nil)
				archive(a)
				if tc.late {
					many()
				}
				rev := b.agent("reviewer", "Review", "Review "+pr.URL)
				tc.act(b, a, rev)
				if !tc.late {
					many()
				}
				v := b.view()
				i := slices.IndexFunc(v.Cards, func(c WorkCard) bool { return c.ID == a.ID })
				if i < 0 {
					t.Fatalf("no card among %d (needs %d)", len(v.Cards), v.Counts.Needs)
				}
				if !tc.want(v.Cards[i]) {
					t.Errorf("card: group %s, new %s, asks %d, checked by %+v", v.Cards[i].Group, v.Cards[i].NewKind, len(v.Cards[i].Asks), v.Cards[i].CheckedBy)
				}
				if n := len(v.Cards); n > workLive+1 {
					t.Errorf("%d cards", n)
				}
			})
		}
	}
}

// Work archived long ago has a card only while its request is open or a check of it is new, and
// that check holds the request.
func TestWorkCheckedAgainLongAfter(t *testing.T) {
	b := newWorkBench(t)
	a := b.agent("implementer", "API", "x")
	pr := b.pull(a, 214, nil)
	age := func(th *store.Thread) {
		t.Helper()
		if err := b.e.st.SetArchived(th.ID, true); err != nil {
			t.Fatal(err)
		}
		(&doneTree{e: b.e}).age(t, th.ID)
	}
	age(a)
	if c := b.card(a.ID); c.Group != workReady {
		t.Errorf("its open request: %s", c.Group)
	}
	rev := b.agent("reviewer", "Review", "Review "+pr.URL)
	b.e.Emit(b.p.ID, rev.ID, "agent_message", map[string]string{"from": rev.ID, "to": b.coord.ID, "kind": "report", "text": "It breaks.", "verdict": verdictFail}, false)
	if c := b.card(a.ID); c.Pulls[0].Ready || len(c.CheckedBy) != 1 {
		t.Errorf("the card: ready %v, checked by %+v", c.Pulls[0].Ready, c.CheckedBy)
	}
	if b.preview(pr).Mergeable {
		t.Error("the preview may merge what the review failed")
	}
	next := b.agent("implementer", "API again", "y")
	later := b.pull(next, 215, nil)
	both := b.agent("reviewer", "Review", "Review "+later.URL+", the follow-up of sb/"+a.ID)
	if c := b.card(next.ID); c.Pulls[0].Ready || len(c.CheckedBy) != 1 || b.preview(later).Mergeable {
		t.Errorf("past work named beside it drops the check: %+v", c.CheckedBy)
	}
	age(both)
	age(next)
	age(rev)
	if !b.preview(pr).Mergeable || len(b.card(a.ID).CheckedBy) != 0 {
		t.Error("a check archived long ago still holds it")
	}
	for _, r := range []struct {
		th *store.Thread
		pr *store.PullRequest
	}{{a, pr}, {next, later}} {
		b.move(r.th, r.pr, func(p *store.PullRequest) { p.State = "merged" })
	}
	if n := len(b.view().Cards); n != 0 {
		t.Errorf("%d cards of work archived long ago and merged", n)
	}
}

func TestNamedIn(t *testing.T) {
	names := map[string]string{"t0123456789": "a", "https://h/o/r/pull/21": "a", "https://h/o/r/pull/214": "b"}
	for text, want := range map[string][]string{
		"": nil, "Review PR #21": nil, "sb/t0123456789.": {"a"}, "xt0123456789": nil, "t01234567890": nil,
		"See https://h/o/r/pull/214/files": {"b"}, "(https://h/o/r/pull/21)": {"a"}, "https://h/o/r/pull/2145": nil,
		"„https://h/o/r/pull/21“ and t0123456789": {"a"}, "t0123456789, then https://h/o/r/pull/214": {"a", "b"},
	} {
		if got := namedIn(text, names); !slices.Equal(got, want) {
			t.Errorf("%q names %v, want %v", text, got, want)
		}
	}
}

// Only an agent the coordinator started to review or test is offered a verdict, and may leave it out.
func TestStartedCheckersVerdict(t *testing.T) {
	b := newWorkBench(t)
	offered := func(th *store.Thread) bool {
		for _, d := range b.e.stageTools(th, []ToolDef{{Name: "report", InputSchema: obj(map[string]any{"result": str("x")}, "result")}}) {
			if props := d.InputSchema["properties"].(map[string]any); props["verdict"] != nil {
				return !slices.Contains(d.InputSchema["required"].([]string), "verdict")
			}
		}
		return false
	}
	rev, impl := b.agent("code-reviewer", "Review", "x"), b.agent("implementer", "API", "y")
	if !offered(rev) || offered(impl) {
		t.Errorf("offered to the reviewer %v, to the implementer %v", offered(rev), offered(impl))
	}
	for in, want := range map[string]string{"": "", "Fail": verdictFail, "pass": verdictPass} {
		if v, err := b.e.stageVerdict(rev, map[string]any{"verdict": in}); v != want || err != nil {
			t.Errorf("verdict %q = %q, %v", in, v, err)
		}
	}
	for _, in := range []any{"maybe", true} {
		if _, err := b.e.stageVerdict(rev, map[string]any{"verdict": in}); err == nil {
			t.Errorf("verdict %v was taken", in)
		}
	}
	if v, err := b.e.stageVerdict(impl, map[string]any{"verdict": "fail"}); v != "" || err != nil {
		t.Errorf("an implementer's verdict = %q, %v", v, err)
	}
}

func TestCheckerStage(t *testing.T) {
	for role, want := range map[string]string{"reviewer": stageReviewer, "Code Reviewer": stageReviewer, "security-review": stageReviewer,
		"qa": stageTester, "web-tester": stageTester, "planner": stagePlanner, "preview-builder": "", "review-tooling": "", "implementer": "", "": ""} {
		if got := checkerStage(role); got != want {
			t.Errorf("role %q = %q, want %q", role, got, want)
		}
	}
}

// stagedProject sets a reviewer stage.
func (b *workBench) stagedProject() {
	b.Helper()
	p, err := b.e.st.Project(b.p.ID)
	if err != nil {
		b.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"reviewer": map[string]any{"model": "m1"}})
	if err := json.Unmarshal(raw, &p.Stages); err != nil {
		b.Fatal(err)
	}
	if err := b.e.st.UpdateProject(p); err != nil {
		b.Fatal(err)
	}
}

// The stages are read again only after something they depend on changed: always at rest, a while
// later for a chat at work.
func TestWorkStagesAreKept(t *testing.T) {
	b := newWorkBench(t)
	b.stagedProject()
	a := b.agent("implementer", "API", "x")
	if err := b.e.st.SetSetting(stagesKey(a.ID), `{"slots":["reviewer"]}`); err != nil {
		t.Fatal(err)
	}
	edit := func() {
		b.e.Emit(b.p.ID, a.ID, "tool_call", map[string]any{"id": "1", "title": "edit", "kind": "edit", "status": "completed", "input": `{"path":"/work/storefront/a.go"}`}, false)
	}
	read := func() (string, time.Time) {
		t.Helper()
		th, err := b.e.st.Thread(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		s, err := b.e.workStages(th)
		if err != nil || len(s) != 1 {
			t.Fatalf("stages %+v, %v", s, err)
		}
		return s[0].State, b.e.workStage.m[a.ID].at
	}
	s, at := read()
	if s != stageNotNeeded {
		t.Fatalf("state %s before any change", s)
	}
	if _, again := read(); again != at {
		t.Error("read again though nothing changed")
	}
	edit()
	if s, at = read(); s != stageMissing {
		t.Errorf("state %s after a change of code", s)
	}
	if err := b.e.st.SetThreadStatus(a.ID, "running"); err != nil {
		t.Fatal(err)
	}
	if _, now := read(); now == at {
		t.Error("kept over a change of status")
	}
	_, at = read()
	edit()
	if _, now := read(); now != at {
		t.Error("read again at once for a chat at work")
	}
}

// The coordinator has a card only while its own question waits.
func TestWorkCoordinatorQuestion(t *testing.T) {
	b := newWorkBench(t)
	if v := b.view(); len(v.Cards) != 0 {
		t.Fatalf("cards = %v, want none", v.Cards)
	}
	it := b.ask(b.coord, "Which one first?")
	c := b.card(b.coord.ID)
	if c.Kind != "coordinator" || c.Group != workNeeds || !c.New {
		t.Errorf("card = %+v", c)
	}
	if b.see(c.ID); b.card(c.ID).New {
		t.Error("still new once seen")
	}
	b.answer(it, "The API")
	if v := b.view(); len(v.Cards) != 0 {
		t.Errorf("cards after the answer = %v", v.Cards)
	}
}

// Finished work stays in Earlier for a while, unseen work longer; open agents always.
func TestArrangeWork(t *testing.T) {
	now := time.Now()
	ago := func(days int) int64 { return now.AddDate(0, 0, -days).UnixMilli() }
	var threads []store.Thread
	var cards []WorkCard
	add := func(id, group string, archived bool, days int) {
		threads = append(threads, store.Thread{ID: id, Archived: archived, Updated: ago(days)})
		cards = append(cards, WorkCard{ID: id, Group: group, Updated: ago(days)})
	}
	add("open", workEarlier, false, 40)
	add("unseen", workNew, true, 9)
	add("old", workEarlier, true, 8)
	for i := range workEarlierMax + 3 {
		add("done"+strconv.Itoa(i), workEarlier, true, 1)
	}
	got := map[string]bool{}
	for _, c := range arrangeWork(cards, threads, now) {
		got[c.ID] = true
	}
	if !got["open"] || !got["unseen"] || got["old"] || len(got) != workEarlierMax+2 {
		t.Errorf("kept %d: %v", len(got), got)
	}
}

func TestReportOutcome(t *testing.T) {
	for text, want := range map[string]string{
		"Done: checkout answers in 240 ms. The cart loads in one query.":    "Checkout answers in 240 ms",
		"**Done.**\n\n## Changes\n- The field reads `e.data` too":           "The field reads e.data too",
		"## Summary\n\nSee [the plan](artifact:ar_1) for the steps left.\n": "See the plan for the steps left",
		"```\ngo test ./... all of it\n```\nEvery test passes now":          "Every test passes now",
		"Done":            "",
		"élan is back on": "Élan is back on",
	} {
		if got := reportOutcome(text); got != want {
			t.Errorf("reportOutcome(%q) = %q, want %q", text, got, want)
		}
	}
	if got := outcomeLine("  **12 s cut**,\n silent "); got != "12 s cut, silent" {
		t.Errorf("outcomeLine = %q", got)
	}
}

// A burst of changes is one `work` event for the project.
func TestWorkChangedGathers(t *testing.T) {
	b := newWorkBench(t)
	sub := b.e.hub.Subscribe(b.p.ID)
	defer b.e.hub.Unsubscribe(sub)
	for range 5 {
		b.e.workChanged(b.p.ID, "media")
	}
	b.e.workChanged(b.p.ID, "assistant_delta") // (no card shows it)
	n := &b.e.workNote
	pending := func() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.due) }
	if pending() != 1 {
		t.Fatalf("%d events due, want 1", pending())
	}
	select {
	case ev := <-sub.C:
		if ev.Type != "work" || !ev.Ephemeral {
			t.Errorf("event = %+v, want an ephemeral work", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no work event")
	}
	if pending() != 0 {
		t.Error("another is due without a change")
	}
}

// turn: one turn of a chat, begun by mail (0: none), that said text and ended for a reason.
func (b *workBench) turn(th *store.Thread, mail int64, text, stop string) {
	b.Helper()
	b.e.Emit(b.p.ID, th.ID, "run_started", map[string]any{"mail_ids": []int64{mail}}, false)
	if text != "" {
		b.e.Emit(b.p.ID, th.ID, "assistant_text", map[string]string{"text": text}, false)
	}
	b.e.Emit(b.p.ID, th.ID, "run_finished", map[string]string{"stop_reason": stop}, false)
}

// A chat with no coordinator over it (one Operator started) has a card as an agent has: its last
// finished turn is its result.
func TestWorkStandaloneChat(t *testing.T) {
	b := newWorkBench(t)
	chat := b.thread("", "chat", "", "Settings page")
	status := func(s string) {
		t.Helper()
		if err := b.e.st.SetThreadStatus(chat.ID, s); err != nil {
			t.Fatal(err)
		}
	}
	is := func(when, group string, fresh bool, outcome string) {
		t.Helper()
		if c := b.card(chat.ID); c.Kind != "agent" || c.Group != group || c.New != fresh || c.Outcome != outcome {
			t.Errorf("%s: %s, group %s, new %v (%s), outcome %q; want group %s, new %v, %q", when, c.Kind, c.Group, c.New, c.NewKind, c.Outcome, group, fresh, outcome)
		}
	}
	status("running")
	is("at work", workWorking, false, "")
	it := b.ask(chat, "Tabs or a list?")
	is("asking", workNeeds, true, "")
	b.answer(it, "Tabs")
	_ = b.e.st.DropMail(chat.ID) // (its turn took the answer)
	b.turn(chat, 0, "The settings page has tabs now.\n\nTests pass.", "end_turn")
	status("idle")
	is("finished", workNew, true, "The settings page has tabs now")
	if c := b.card(chat.ID); c.NewKind != "report" || c.Report != "The settings page has tabs now.\n\nTests pass." || c.ReportAt == 0 {
		t.Errorf("its result: %q (%s) at %d", c.Report, c.NewKind, c.ReportAt)
	}
	b.see(chat.ID)
	is("seen", workEarlier, false, "The settings page has tabs now")

	note := &store.Mail{ThreadID: chat.ID, FromThread: "system", Kind: "system", Body: "[Switchboard] " + todoNote + `"Ship it".`}
	if err := b.e.st.PutMail(note); err != nil {
		t.Fatal(err)
	}
	_, _ = b.e.st.TakeMail(chat.ID, 1, true)
	if _, err := b.e.st.ConfirmMail(chat.ID, []int64{note.ID}); err != nil {
		t.Fatal(err)
	}
	b.turn(chat, note.ID, "Updated the list.", "end_turn")
	b.turn(chat, 0, "", "end_turn")
	b.turn(chat, 0, "Half a thought", "cancelled")
	b.turn(chat, 0, "I can't help with that", "refusal")
	b.e.Emit(b.p.ID, chat.ID, "run_finished", map[string]any{"stop_reason": "end_turn", "compact": true}, false)
	for range 12 {
		b.turn(chat, 0, "", "error")
	}
	b.e.Emit(b.p.ID, chat.ID, "run_started", map[string]any{"mail_ids": []int64{0}}, false)
	b.e.Emit(b.p.ID, chat.ID, "assistant_text", map[string]string{"text": "Cut off by a restart"}, false)
	b.turn(chat, 0, "", "end_turn")
	is("turns that bring no result", workEarlier, false, "The settings page has tabs now")
	b.turn(chat, 0, "The tabs keep their place too.", "end_turn")
	is("another turn", workNew, true, "The tabs keep their place too")

	if err := b.e.st.SetArchived(chat.ID, true); err != nil {
		t.Fatal(err)
	}
	if v := b.view(); len(v.Cards) != 0 {
		t.Errorf("archived: %+v", v.Cards)
	}
}

// Its agents and their questions are part of its card, only the main coordinator lists it, and
// the reviewers that one starts for it hold its request in the card and the preview alike.
func TestWorkStandaloneChatFolds(t *testing.T) {
	b := newWorkBench(t)
	chat := b.thread("", "chat", "", "Settings page")
	helper := b.thread(chat.ID, "sub", "implementer", "Icons")
	it := b.ask(helper, "Which set?")
	if c := b.card(chat.ID); len(b.view().Cards) != 1 || len(c.Asks) != 1 || c.Asks[0].ID != it.ID {
		t.Errorf("cards %+v, want the chat's alone with its agent's question", b.view().Cards)
	}
	b.answer(it, "Lucide")

	second := b.thread("", "orchestrator", "", "Second")
	if v, err := b.e.Work(b.p.ID, second.ID); err != nil || len(v.Cards) != 0 {
		t.Errorf("another coordinator's cards: %+v %v", v, err)
	}

	pr := b.pull(chat, 9, nil)
	is := func(when string, ready bool) {
		t.Helper()
		if c, pv := b.card(chat.ID), b.preview(pr); c.Pulls[0].Ready != ready || pv.Mergeable != ready {
			t.Errorf("%s: the card's ready %v, the preview's %v (%s), want %v", when, c.Pulls[0].Ready, pv.Mergeable, pv.Blocked, ready)
		}
	}
	is("no reviewer", true)
	review := b.agent("reviewer", "Review", "Review "+pr.URL)
	is("a reviewer waits", false)
	b.report(review, "All good here.", "")
	is("it reported", true)

	b.e.Emit(b.p.ID, review.ID, "agent_message", map[string]string{"from": review.ID, "to": b.coord.ID, "kind": "report", "text": "It breaks.", "verdict": verdictFail}, false)
	is("it found something", false)
	check(t, b.e.st.SetArchived(chat.ID, true))
	if pv := b.preview(pr); pv.Mergeable {
		t.Error("archiving the chat lifted a failed review's hold")
	}
	for _, r := range b.summary(b.p.ID, nil).Projects[0].Rows {
		if r.Kind == "pull" {
			t.Errorf("a request a failed review holds is ready: %+v", r)
		}
	}
	check(t, b.e.st.SetArchived(chat.ID, false))

	if _, err := b.e.MarkWorkSeen(b.p.ID, second.ID, map[string]int64{chat.ID: 1}); err == nil {
		t.Error("another coordinator marked the chat seen")
	}
	other := b.project("Docs")
	if _, err := b.e.MarkWorkSeen(other.p.ID, other.coord.ID, map[string]int64{chat.ID: 1}); err == nil {
		t.Error("marked another project's chat seen")
	}
}

// A review that names an archived plain chat as background holds the work it's of, in the card and
// the preview alike.
func TestWorkReviewNamesAnArchivedChat(t *testing.T) {
	for _, kind := range []string{"chat", "sub", "old"} { // (old: an agent archived long ago)
		b := newWorkBench(t)
		first := b.thread("", "chat", "", "First")
		b.pull(first, 8, func(p *store.PullRequest) { p.State = "merged" })
		next := b.agent("", "Follow-up", "Keep each tab's place")
		if kind == "chat" {
			next = b.thread("", "chat", "", "Follow-up")
		}
		pr := b.pull(next, 9, nil)
		check(t, b.e.st.SetArchived(first.ID, true))
		if kind == "old" {
			check(t, b.e.st.SetArchived(next.ID, true))
			(&doneTree{e: b.e}).age(t, next.ID)
		}
		rev := b.agent("reviewer", "Review", "Review https://github.com/acme/storefront/pull/9, the follow-up of https://github.com/acme/storefront/pull/8")
		b.e.Emit(b.p.ID, rev.ID, "agent_message", map[string]string{"from": rev.ID, "to": b.coord.ID, "kind": "report", "text": "It breaks.", "verdict": verdictFail}, false)
		if c, pv := b.card(next.ID), b.preview(pr); c.Pulls[0].Ready || pv.Mergeable {
			t.Errorf("%s: the card's ready %v, the preview's %v, want neither", kind, c.Pulls[0].Ready, pv.Mergeable)
		}
	}
}

// Nor does a plain chat that isn't archived, named by its request or by itself, take the review.
func TestWorkReviewNamesALiveChat(t *testing.T) {
	for _, by := range []string{"request", "chat"} {
		b := newWorkBench(t)
		first := b.thread("", "chat", "", "First")
		old := b.pull(first, 8, func(p *store.PullRequest) { p.State = "merged" })
		next := b.agent("", "Follow-up", "Keep each tab's place")
		pr := b.pull(next, 9, nil)
		task := "Review " + pr.URL + ", the follow-up of " + old.URL
		if by == "chat" {
			task = "Review sb/" + next.ID + ", which builds on sb/" + first.ID
		}
		rev := b.agent("reviewer", "Review", task)
		b.e.Emit(b.p.ID, rev.ID, "agent_message", map[string]string{"from": rev.ID, "to": b.coord.ID, "kind": "report", "text": "It breaks.", "verdict": verdictFail}, false)
		if c, pv := b.card(next.ID), b.preview(pr); c.Pulls[0].Ready || pv.Mergeable {
			t.Errorf("by its %s: the card's ready %v, the preview's %v, want neither", by, c.Pulls[0].Ready, pv.Mergeable)
		}
	}
}
