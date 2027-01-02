package core

// Stage agents: a project may set a model for its planner, tester and reviewer (the advisor is
// advisor.go's). An agent starts one with request_consult's stage: a consult agent (consult.go)
// on the setting's model and effort, with the stage's standing instructions, whose report says
// pass or fail (tester, reviewer).
//
// A started agent's report and its request's "ready for review" are refused until the stages its
// change needs have passed. One check says how each stands (stageStates); the two refusals and
// the request's gates in the apps all read it, so they can't disagree. A stage is left out only
// for what Switchboard saw itself (no code changed, the setting is off); one that can't run
// blocks. Plain chats are told of the stages and never refused; the coordinator has none.
//
// The runs are kept with the chat that asked (setting stages:<chat>), not read back from its
// consults: an ended consult's chat can be deleted, its verdict must not go with it.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	stagePlanner  = "planner"
	stageTester   = "tester"
	stageReviewer = "reviewer"

	verdictPass = "pass"
	verdictFail = "fail"

	maxStageRuns  = 3 // runs of a stage since its last pass, a task
	maxStageFails = 2 // runs in a row that ended without a verdict
)

// How a stage stands.
const (
	stagePassed    = "passed"
	stageNotNeeded = "not_needed" // no code changed
	stageSkipped   = "skipped"    // the planner, never called
	stageMissing   = "missing"
	stageRunning   = "running"
	stageUnread    = "unread" // it passed; its report isn't acknowledged
	stageFailed    = "failed"
	stageStale     = "stale"   // the tester passed, then code changed before the review
	stageWaiting   = "waiting" // the reviewer, before the tester's pass
	stageBlocked   = "blocked" // it can't run, or used up its runs
)

var consultStages = []string{stagePlanner, stageTester, stageReviewer}

// isStageRole: a consult's role names the stage it runs (request_consult's stage).
func isStageRole(role string) bool { return slices.Contains(consultStages, role) }

// consultStage is the stage a consult runs ("" none).
func consultStage(t *store.Thread) string {
	if isConsult(t) && isStageRole(t.Role) {
		return t.Role
	}
	return ""
}

// stageModel is the model a project sets for a stage ("" none).
func stageModel(p *store.Project, stage string) string { return p.Stages.Slot(stage).Model }

// setStages: the stages a project has a model for.
func setStages(p *store.Project) []string {
	var out []string
	for _, s := range consultStages {
		if stageModel(p, s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// stageRun is one run of a stage. Start and End are ids in the asking chat's events: the newest
// when it started and when it ended.
type stageRun struct {
	Stage   string `json:"stage"`
	Consult string `json:"consult,omitempty"` // "" when it couldn't even start
	Model   string `json:"model"`
	Start   int64  `json:"start"`
	End     int64  `json:"end,omitempty"`
	Tested  string `json:"tested,omitempty"` // a reviewer's: the tester's run it followed
	Was     string `json:"was,omitempty"`    // the branch's code (branchCode) when it started
	Is      string `json:"is,omitempty"`     // ... and when it reported
	// Files: the code files a reviewer had before it (nil not known): its pass is for these
	Files   []string `json:"files,omitempty"`
	Verdict string   `json:"verdict,omitempty"`
	Acked   bool     `json:"acked,omitempty"`
	Outcome string   `json:"outcome,omitempty"`
	Why     string   `json:"why,omitempty"`
	Cut     bool     `json:"cut,omitempty"` // its container or the server stopped: not the stage's failure
}

func (r stageRun) over() bool     { return r.Outcome != "" || r.reported() }
func (r stageRun) reported() bool { return r.Verdict != "" }

// stageRecord is what's kept of a chat's stages. Code, Base and Delivered are the branch's code
// as branchCode names it ("" not known).
type stageRecord struct {
	Slots     []string   `json:"slots"` // set when its task (or the follow-up it is on) came: one set later waits for the next
	Since     int64      `json:"since,omitempty"`
	Base      string     `json:"base,omitempty"` // the code that follow-up started from (a first task starts from none)
	Runs      []stageRun `json:"runs,omitempty"`
	Changed   int64      `json:"changed,omitempty"` // its newest code change among its steps
	Code      string     `json:"code,omitempty"`    // the code when its runner last told, at CodeAt
	CodeAt    int64      `json:"code_at,omitempty"`
	Partial   bool       `json:"partial,omitempty"`   // Code is without what wasn't committed then
	Reported  int64      `json:"reported,omitempty"`  // its newest event when it last reported
	Delivered string     `json:"delivered,omitempty"` // the code it reported, with the fixes for its request since, up to DeliveredAt
	Kept      string     `json:"kept,omitempty"`      // ... without what it left uncommitted then ("": nothing, or not known)
	FollowUp  bool       `json:"follow_up,omitempty"` // more work was asked for: waiting for it then, or a review's comments since
	Reminded  bool       `json:"reminded,omitempty"`  // of the planner, in this task

	Files       []string `json:"files,omitempty"` // the code files, with Code
	DeliveredAt int64    `json:"delivered_at,omitempty"`
	// Fix: per repository, when its request was first seen with a failing check or a conflict
	// (gone once it's well again). Reviewed: the mail that last brought a review's comments.
	Fix      map[string]int64 `json:"fix,omitempty"`
	Reviewed int64            `json:"reviewed,omitempty"`
}

const noCode = "none"

// branchCode names the code a chat's branch changed, as its runner lists it (branch_files, each
// file with its change's id), a line per repository: the same line, the same code. noCode when it
// changed none; "" when the runner couldn't tell (or is an older one).
func branchCode(a map[string]any) string {
	code, _ := branchCodeFiles(a)
	return code
}

// branchCodeFiles is branchCode with the files' paths, sorted.
func branchCodeFiles(a map[string]any) (string, []string) {
	files, ok := a["branch_files"].(map[string]any)
	if unread, _ := a["branch_unread"].([]any); !ok || len(unread) > 0 {
		return "", nil
	}
	var names []string
	for f := range files {
		if changesCode(f) {
			names = append(names, f)
		}
	}
	if len(names) == 0 {
		return noCode, nil
	}
	slices.Sort(names)
	var lines []string
	for i := 0; i < len(names); {
		repo, h := repoOf(names[i]), sha256.New()
		for ; i < len(names) && repoOf(names[i]) == repo; i++ {
			fmt.Fprintf(h, "%s\x00%v\x00", names[i], files[names[i]])
		}
		lines = append(lines, fmt.Sprintf("%s=%x", repo, h.Sum(nil)))
	}
	return strings.Join(lines, "\n"), names
}

func repoOf(file string) string {
	repo, _, _ := strings.Cut(file, "/")
	return repo
}

// stageState is how one stage stands, as the refusals, the report's line and the apps say it.
type stageState struct {
	Stage   string `json:"stage"`
	State   string `json:"state"`
	Detail  string `json:"detail,omitempty"`
	Consult string `json:"thread_id,omitempty"` // its latest run's chat
}

func (s stageState) ok() bool {
	return s.State == stagePassed || s.State == stageNotNeeded || s.Stage == stagePlanner
}

func stagesKey(id string) string { return "stages:" + id }

func (e *Engine) stageRec(id string) (r stageRecord, there bool, err error) {
	v, err := e.st.SettingErr(stagesKey(id))
	if err != nil || v == "" {
		return r, false, err
	}
	return r, true, json.Unmarshal([]byte(v), &r)
}

// updateStages changes a chat's stage record (one change at a time).
func (e *Engine) updateStages(id string, f func(*stageRecord)) (stageRecord, error) {
	l := e.lock("stages:" + id)
	l.Lock()
	defer l.Unlock()
	r, _, err := e.stageRec(id)
	if err != nil {
		return r, err
	}
	if _, err := e.st.Thread(id); err != nil { // (deleted meanwhile: its record isn't written back)
		return r, err
	}
	f(&r)
	b, _ := json.Marshal(r)
	return r, e.st.SetSetting(stagesKey(id), string(b))
}

// stageGated: a started agent, whose report and request wait for its stages.
func (e *Engine) stageGated(t *store.Thread) bool {
	return t.Kind == "sub" && t.ParentID != "" && t.Automation == "" && !isConsult(t) && !e.isTidy(t)
}

// stagesAtStart records the stages set as an agent gets its task: those are the ones it is held
// to (one set later is for the tasks after it).
func (e *Engine) stagesAtStart(t *store.Thread) error {
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return err
	}
	set := setStages(p)
	if len(set) == 0 || !e.stageGated(t) {
		return nil
	}
	_, err = e.updateStages(t.ID, func(r *stageRecord) { r.Slots = set })
	return err
}

// lastEvent is the chat's newest event that orders its stages: a step, a message, a consult's.
func (e *Engine) lastEvent(id string) (int64, error) {
	evs, err := e.st.RecentEvents(id, []string{"tool_call", "run_started", "user_message", "agent_message", "consult", "consult_changes"}, 1)
	if err != nil || len(evs) == 0 {
		return 0, err
	}
	return evs[len(evs)-1].ID, nil
}

// syncStages takes the consults' word on the runs that aren't settled into the chat's record.
func (e *Engine) syncStages(id string) (stageRecord, error) {
	rec, there, err := e.stageRec(id)
	if err != nil || !there {
		return rec, err
	}
	open := func(r stageRun) bool {
		return r.Consult != "" && (!r.over() || r.reported() && !r.Acked)
	}
	if !slices.ContainsFunc(rec.Runs, open) {
		return rec, nil
	}
	at, err := e.lastEvent(id)
	if err != nil {
		return rec, err
	}
	now := map[string]stageRun{}
	for _, r := range rec.Runs {
		if !open(r) {
			continue
		}
		c, err := e.threadFor(r.Consult)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return rec, err
		}
		if err != nil {
			r.Acked = true
			if !r.over() {
				r.Outcome, r.Why, r.End = outcomeCancelled, "its chat was deleted", at
			}
			now[r.Consult] = r
			continue
		}
		cr, err := e.consultRecErr(r.Consult)
		if err != nil {
			return rec, err
		}
		was := r.over()
		if cr.Report != 0 {
			r.Verdict, r.Is = cr.Verdict, cr.Is
			if r.Verdict == "" { // (a planner's report has none)
				r.Verdict = verdictPass
			}
		} else if c.Consult == consultEnded && cr.Outcome != "" { // (its end is being written: next time)
			r.Outcome, r.Why, r.Cut = consultOutcome(c.Status), cr.Why, cr.Cut
		}
		r.Acked = cr.Acked
		if !was && r.over() {
			r.End = at
		}
		now[r.Consult] = r
	}
	return e.updateStages(id, func(rec *stageRecord) {
		for i, r := range rec.Runs {
			if n, ok := now[r.Consult]; ok && r.Consult != "" && open(r) && (n.over() || !r.over()) { // (never back: another reader may have been first)
				rec.Runs[i] = n
			}
		}
	})
}

func (e *Engine) stageMsgs(t *store.Thread) ([]stageMsg, error) {
	evs, err := e.st.RecentEvents(t.ID, []string{"user_message", "agent_message"}, 200)
	var out []stageMsg
	for _, ev := range evs {
		var p struct{ From, To string }
		if ev.Type == "user_message" {
			out = append(out, stageMsg{ev.ID, true})
		} else if json.Unmarshal(ev.Payload, &p) == nil && p.To == t.ID && p.From == t.ParentID {
			out = append(out, stageMsg{ev.ID, false})
		}
	}
	return out, err
}

// stageView is all that decides how a chat's stages stand, read once.
type stageView struct {
	rec   stageRecord
	slots map[string]string // the stages set now → their model
	led   runLedger
	code  bool       // its task changed code
	said  []stageMsg // the messages to it, oldest first
	gated bool
	held  bool // it merged the base since it handed over: taken as no change until its runner lists the branch's files
}

// stageMsg is a message to the chat from the user, or from the agent that started it.
type stageMsg struct {
	id   int64
	user bool
}

// stagesOf reads a chat's stages. a: the call that asks, with the branch's files as its runner
// tells them (nil none); without them what was last told holds until the next change (baseMerged aside).
func (e *Engine) stagesOf(t *store.Thread, a map[string]any) (*stageView, error) {
	code, files := branchCodeFiles(a)
	left := a["branch_left"] == true
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return nil, err
	}
	rec, err := e.syncStages(t.ID)
	if err != nil {
		return nil, err
	}
	v := &stageView{rec: rec, slots: map[string]string{}, gated: e.stageGated(t)}
	for _, s := range setStages(p) {
		v.slots[s] = stageModel(p, s)
	}
	if len(v.slots) == 0 && rec.Reported == 0 {
		return v, nil
	}
	if v.said, err = e.stageMsgs(t); err != nil {
		return nil, err
	}
	if v.led, err = e.ledgerRead(t, e.taskStart(t)); err != nil {
		return nil, err
	}
	at, err := e.lastEvent(t.ID)
	if err != nil {
		return nil, err
	}
	open := map[string]bool{} // the repositories with a request of its under way
	if len(rec.Fix) > 0 {
		prs, err := e.st.OpenPullRequests(t.ID)
		if err != nil {
			return nil, err
		}
		for _, pr := range prs {
			open[pr.Repo] = true
		}
	}
	turn := func(r *stageRecord) {
		if n := len(v.led.changes); n > 0 {
			r.Changed = max(r.Changed, v.led.changes[n-1].id)
		}
		code := code
		if left && r.Reported > 0 && r.Kept != "" && v.same(code, r.Kept, max(r.Reported, r.DeliveredAt)) {
			code = r.Delivered // (it has committed nothing since: what it reported is as it was)
		}
		if code != "" && at >= r.CodeAt {
			r.Code, r.Files, r.CodeAt, r.Partial = code, files, max(at, 1), left
		}
		if r.Reported == 0 {
			return
		}
		// code it changes after its report is a task of its own, which the passes from before
		// don't cover, but for what its request's checks or a conflict had it fix
		since := max(r.Reported, r.DeliveredAt)
		if r.Partial { // (what wasn't committed then may be now)
			r.Changed = max(r.Changed, v.led.headID)
		}
		if a == nil && r.Delivered != "" && !r.codeKnown() && !r.Partial && v.led.baseMerged(max(since, r.CodeAt), p.Repos) {
			r.Code, r.CodeAt, v.held = r.Delivered, r.Changed, true
			return
		}
		if !v.changed(r, r.Delivered, since) {
			if code != "" && !left { // (left: once committed it counts from its first step)
				r.DeliveredAt = at
			}
			return
		}
		if !r.asked(v.said) && v.fixing(r, open, since) {
			r.DeliveredAt = at
			if r.codeKnown() {
				r.Delivered, r.Kept = r.Code, ""
			}
			return
		}
		r.Since, r.Base, r.Slots = since, r.Delivered, setStages(p)
		r.Reported, r.Delivered, r.Kept, r.DeliveredAt, r.FollowUp = 0, "", "", 0, false
	}
	next := rec
	turn(&next)
	// (kept only from the agent's own calls: a look at its request in between sees its steps, not its files)
	if a != nil && v.gated && (next.Changed != rec.Changed || next.Code != rec.Code || next.CodeAt != rec.CodeAt || next.Partial != rec.Partial || next.Since != rec.Since || next.Delivered != rec.Delivered || next.DeliveredAt != rec.DeliveredAt) {
		if next, err = e.updateStages(t.ID, turn); err != nil {
			return nil, err
		}
	}
	v.rec = next
	base := next.Base
	if next.Since == 0 {
		base = noCode
	}
	v.code = v.changed(&next, base, next.Since)
	return v, nil
}

// codeKnown: what the runner last told of the branch's code still holds.
func (r *stageRecord) codeKnown() bool { return r.Code != "" && r.CodeAt >= r.Changed }

// asked: more work was asked of it since its report.
func (r *stageRecord) asked(said []stageMsg) bool {
	return r.FollowUp || slices.ContainsFunc(said, func(m stageMsg) bool { return m.id > r.Reported })
}

// changed: the code isn't base any more; where that isn't known, a step changed code after the
// event since.
func (v *stageView) changed(r *stageRecord, base string, since int64) bool {
	if r.codeKnown() && (base != "" || r.Code == noCode) {
		return !v.same(r.Code, base, since)
	}
	return r.Changed > since
}

// same: the code is what it was at the event since. A repository that lists none any more is
// too (its request was merged), unless a step took its changes back.
func (v *stageView) same(code, was string, since int64) bool {
	if code == noCode {
		return true
	}
	now := strings.Split(code, "\n")
	left := map[string]bool{}
	for _, l := range now {
		if !slices.Contains(strings.Split(was, "\n"), l) {
			return false
		}
		left[l[:strings.LastIndex(l, "=")]] = true
	}
	for _, l := range strings.Split(was, "\n") {
		repo := l[:max(strings.LastIndex(l, "="), 0)]
		if left[repo] {
			continue
		}
		if slices.ContainsFunc(v.led.changes, func(c ledgerChange) bool {
			return c.id > since && !c.merge && (len(c.files) == 0 || slices.ContainsFunc(c.files, func(f string) bool { return repoOf(f) == repo }))
		}) {
			return false
		}
	}
	return true
}

// stagesTold takes the branch's committed files as the chat's runner lists them at a turn's end, so
// that what the turn's steps did is known and not guessed.
func (e *Engine) stagesTold(t *store.Thread, list map[string]any) error {
	if branchCode(list) == "" || !e.stageGated(t) { // (git couldn't tell: the next call that can does)
		return nil
	}
	if list["branch_left"] == true {
		rec, _, err := e.stageRec(t.ID)
		if err != nil || rec.Reported == 0 { // (work under way: its stages look at all of it, the gates' calls list it)
			return err
		}
	}
	_, err := e.stagesOf(t, list)
	return err
}

// baseMerged: all that changed after the event since is merges of the base, and nothing else was committed.
func (led *runLedger) baseMerged(since int64, repos []store.Repo) bool {
	isBase := func(c ledgerChange) bool {
		for _, r := range repos {
			if len(c.files) > 0 && !slices.ContainsFunc(c.files, func(f string) bool { return repoOf(f) == r.Name }) {
				continue // (another repository's base may have another name)
			}
			if c.base != r.Branch && (r.Branch != "" || c.base != "main" && c.base != "master" && c.base != "HEAD") {
				return false
			}
		}
		return c.base != "" && len(repos) > 0
	}
	merged := false
	for _, c := range led.changes {
		if c.id > since {
			if !isBase(c) {
				return false
			}
			merged = true
		}
	}
	return merged && led.headID <= since && !(led.cut && led.oldest > since)
}

// fixing: a request of its is to be fixed, and it had changed nothing of its own accord since
// its report (or the last fix) when that was seen.
func (v *stageView) fixing(r *stageRecord, open map[string]bool, since int64) bool {
	var seen int64
	for repo, at := range r.Fix {
		if open[repo] && (seen == 0 || at < seen) {
			seen = at
		}
	}
	return seen > 0 && !slices.ContainsFunc(v.led.changes, func(c ledgerChange) bool { return c.id > since && c.id <= seen })
}

// stagePullState notes whether a request of the chat's is to be fixed (a failing check, a
// conflict), as it's read from its host: that fix belongs to the work handed over, until the
// request is well again or gone.
func (e *Engine) stagePullState(t *store.Thread, before, pr *store.PullRequest) error {
	if !e.stageGated(t) {
		return nil
	}
	rec, _, err := e.stageRec(t.ID)
	if err != nil {
		return err
	}
	if pr.State != "open" || !pr.Conflict && (pr.Checks == "passing" ||
		// (no checks at all: a new commit has none either until its first one registers)
		pr.Checks == "none" && before.Checks == "none" && !before.Conflict && before.HeadSHA == pr.HeadSHA) {
		if rec.Fix[pr.Repo] == 0 {
			return nil
		}
		_, err = e.updateStages(t.ID, func(r *stageRecord) { delete(r.Fix, pr.Repo) })
		return err
	}
	if !pr.Conflict && pr.Checks != "failing" {
		return nil
	}
	// idle, with what it was asked since done and passed: that is handed over too, though an agent
	// reports only once
	if t.Status == "idle" && (rec.Reported > 0 || rec.Since > 0) {
		v, err := e.stagesOf(t, nil)
		if err != nil {
			return err
		}
		if !v.held && !v.rec.Partial && (v.rec.Reported == 0 || v.rec.asked(v.said)) && !slices.ContainsFunc(v.states(), func(s stageState) bool { return !s.ok() }) {
			if err := e.stagesHandedOver(t, ""); err != nil {
				return err
			}
		}
	}
	if rec.Fix[pr.Repo] != 0 {
		return nil
	}
	at, err := e.lastEvent(t.ID)
	if err != nil {
		return err
	}
	_, err = e.updateStages(t.ID, func(r *stageRecord) {
		if r.Fix == nil {
			r.Fix = map[string]int64{}
		}
		r.Fix[pr.Repo] = max(at, 1)
	})
	return err
}

// stageReviewNews: a review's comments on its request came (in mail): what it changes for them
// is new work.
func (e *Engine) stageReviewNews(t *store.Thread, mail int64) error {
	if !e.stageGated(t) {
		return nil
	}
	_, err := e.updateStages(t.ID, func(r *stageRecord) { r.Reviewed, r.FollowUp = mail, true })
	return err
}

// runs: a stage's runs in the task the chat is on.
func (v *stageView) runs(stage string) []stageRun {
	var out []stageRun
	for _, r := range v.rec.Runs {
		if r.Stage == stage && r.Start >= v.rec.Since {
			out = append(out, r)
		}
	}
	return out
}

// spent: a stage's runs without a pass and the latest ones without a verdict, on its model now.
// A pass, or a message from the user after a run, starts both counts afresh.
func (v *stageView) spent(stage string) (runs, fails int, last stageRun) {
	for _, r := range v.runs(stage) {
		if r.Model != v.slots[stage] || r.Cut || !r.over() {
			continue
		}
		if last.End > 0 && slices.ContainsFunc(v.said, func(m stageMsg) bool { return m.user && m.id > last.End && m.id <= r.Start }) {
			runs, fails = 0, 0
		}
		last = r
		switch {
		case r.Verdict == verdictPass:
			runs, fails = 0, 0
			continue
		case r.Outcome == outcomeCancelled:
			continue
		case !r.reported():
			fails++
		default:
			fails = 0
		}
		runs++
	}
	return runs, fails, last
}

// blocked: why a stage may not run again ("" it may), and whether a message since lets it try.
func (v *stageView) blocked(stage string) (why string, again bool) {
	runs, fails, last := v.spent(stage)
	switch {
	case last.Outcome == outcomeCancelled && !last.reported():
		why = "it was ended: " + strings.TrimSuffix(last.Why, ".")
	case fails >= maxStageFails:
		why = fmt.Sprintf("it failed to run %d times: %s", fails, strings.TrimSuffix(last.Why, "."))
	case runs >= maxStageRuns:
		why = fmt.Sprintf("it ran %d times without settling this work", runs)
	default:
		return "", true
	}
	return why, slices.ContainsFunc(v.said, func(m stageMsg) bool { return m.id > last.End })
}

// stale: code changed after the tester's run began and no review has begun on it since. What
// the tester's own commands left, and the chat's reads that noticed files move while it ran, are
// not the chat's change.
func (v *stageView) stale(r stageRun) bool {
	if v.rec.Reported > 0 { // (reported on this pass: what changes since is a fix for its request, or a new task)
		return false
	}
	if v.led.oldest > r.Start && v.led.cut { // (steps since are out of reach)
		return true
	}
	known := r.Is != "" && r.End > 0 && v.rec.codeKnown()
	for _, c := range v.led.changes {
		if c.id <= r.Start || c.by == r.Consult {
			continue
		}
		if meanwhile := r.End == 0 || c.id <= r.End; meanwhile && c.idle || !meanwhile && known {
			continue
		}
		return true
	}
	return known && !v.same(v.rec.Code, r.Is, r.End) && !v.same(v.rec.Code, r.Was, r.End)
}

// reviewed: a review has begun on what the tester's run passed, and no code came after it that it
// didn't see.
func (v *stageView) reviewed(tester string) bool {
	return slices.ContainsFunc(v.runs(stageReviewer), func(r stageRun) bool {
		return r.Tested == tester && (!r.over() || r.reported() && v.unseen(r) == "")
	})
}

// unseen: a code file changed since a review that it didn't have before it ("" none): its pass
// is for the files it saw, fixes in them included.
func (v *stageView) unseen(r stageRun) string {
	if v.rec.Reported > 0 { // (as stale)
		return ""
	}
	seen := map[string]bool{}
	for _, f := range r.Files {
		seen[f] = true
	}
	for _, c := range v.led.changes {
		if c.id <= r.Start || c.by == r.Consult {
			for _, f := range c.files {
				seen[f] = true
			}
		}
	}
	if len(r.Files) > 0 && v.rec.codeKnown() {
		for _, f := range v.rec.Files {
			if !seen[f] {
				return f
			}
		}
		return ""
	}
	if v.led.oldest > r.Start && v.led.cut {
		return "a file changed too long ago to tell"
	}
	for _, c := range v.led.changes {
		if c.id <= r.Start || c.by == r.Consult || c.idle && (r.End == 0 || c.id <= r.End) {
			continue
		}
		if len(c.files) == 0 {
			return "a file its steps don't name"
		}
		for _, f := range c.files {
			if !seen[f] {
				return f
			}
		}
	}
	return ""
}

// state says how a stage stands.
func (v *stageView) state(stage string) stageState {
	s := stageState{Stage: stage}
	runs := v.runs(stage)
	set := func(state, detail string) stageState { s.State, s.Detail = state, detail; return s }
	if len(runs) > 0 {
		s.Consult = runs[len(runs)-1].Consult
	}
	if n := len(runs); n > 0 && !runs[n-1].over() {
		return set(stageRunning, "still working")
	}
	if stage == stagePlanner {
		if slices.ContainsFunc(runs, stageRun.reported) {
			return set(stagePassed, "")
		}
		if len(runs) > 0 {
			return set(stageSkipped, "it couldn't run: "+strings.TrimSuffix(runs[len(runs)-1].Why, "."))
		}
		return set(stageSkipped, "the agent didn't call it")
	}
	if !v.code {
		return set(stageNotNeeded, "no code changed")
	}
	var last stageRun // the latest that gave a verdict
	for _, r := range runs {
		if r.reported() {
			last = r
		}
	}
	testerOK := true
	if stage == stageReviewer && v.needs(stageTester) {
		testerOK = v.state(stageTester).State == stagePassed
	}
	outdated := "" // why its pass no longer covers the work
	if last.Verdict == verdictPass {
		if stage == stageReviewer {
			if f := v.unseen(last); f != "" {
				outdated = "code changed in a file it didn't see: " + f
			}
		} else if !v.reviewed(last.Consult) && v.stale(last) {
			outdated = "code changed after it began"
		}
	}
	if last.Verdict == verdictPass && testerOK && outdated == "" {
		s.Consult = last.Consult
		if !last.Acked {
			return set(stageUnread, "its report isn't acknowledged")
		}
		return set(stagePassed, "")
	}
	if why, again := v.blocked(stage); !again {
		return set(stageBlocked, why)
	}
	switch {
	case !testerOK:
		return set(stageWaiting, "the tester hasn't passed")
	case last.Verdict == verdictPass:
		return set(stageStale, outdated)
	case last.Verdict == verdictFail:
		return set(stageFailed, "it found something to fix")
	case len(runs) > 0:
		return set(stageMissing, "it didn't finish: "+strings.TrimSuffix(runs[len(runs)-1].Why, "."))
	}
	return set(stageMissing, "it hasn't run")
}

// needs: the chat is held to a stage: set when its task came, and still.
func (v *stageView) needs(stage string) bool {
	return v.gated && v.slots[stage] != "" && slices.Contains(v.rec.Slots, stage)
}

// states: how each stage the chat is held to stands, in order (none for a chat that has none).
func (v *stageView) states() []stageState {
	var out []stageState
	for _, s := range consultStages {
		if v.needs(s) {
			out = append(out, v.state(s))
		}
	}
	return out
}

// stageStates is the one answer to how a chat's stages stand: report, ready for review and the
// request's gates all read it. a: the call that asks (stagesOf).
func (e *Engine) stageStates(t *store.Thread, a map[string]any) ([]stageState, error) {
	if !e.stageGated(t) {
		return nil, nil
	}
	v, err := e.stagesOf(t, a)
	if err != nil {
		return nil, err
	}
	out := v.states()
	if e.level(t)+1 > maxLevels { // (no consult can be asked from here)
		for i := range out {
			out[i] = stageState{Stage: out[i].Stage, State: stageNotNeeded, Detail: "the agent that started this one runs it on what it takes over"}
		}
	}
	return out, nil
}

// stageGate refuses what hands a change over (then: "report", "mark it ready") while a stage it
// needs hasn't passed. There's no way round it, and no count after which it gives way.
func (e *Engine) stageGate(t *store.Thread, a map[string]any, then string) ([]stageState, error) {
	states, err := e.stageStates(t, a)
	if err != nil {
		return nil, fmt.Errorf("Switchboard couldn't read how this chat's stages stand (%v): try again", err)
	}
	for _, s := range states {
		if !s.ok() {
			return states, errors.New(stageAsk(s, then))
		}
	}
	return states, nil
}

// stageAsk: what's missing, and what to do about it.
func stageAsk(s stageState, then string) string {
	start := fmt.Sprintf("start it with switchboard_request_consult (stage %q, and what to look at as the task)", s.Stage)
	switch s.State {
	case stageRunning:
		return fmt.Sprintf("not yet: the %s (%s) is still working. Wait for its report (switchboard_wait_for_messages, or end your turn: it wakes you), act on it, then %s.", s.Stage, s.Consult, then)
	case stageUnread:
		return fmt.Sprintf("not yet: the %s's report (%s) isn't acknowledged. Act on it, call switchboard_ack_consult, then %s.", s.Stage, s.Consult, then)
	case stageFailed:
		return fmt.Sprintf("not yet: the %s failed this work. Fix what its report says, commit, run your checks again, then %s again, and %s once it passes.", s.Stage, start, then)
	case stageStale:
		return fmt.Sprintf("not yet: the %s's pass doesn't cover this work (%s). Commit, run your checks, then %s again, and %s once it passes.", s.Stage, s.Detail, start, then)
	case stageBlocked:
		return fmt.Sprintf("blocked: this project requires its %s, and %s. This can't be skipped. Tell the agent that started you in a message "+
			"(switchboard_send_message, urgent) what is blocked and why, so the user can fix the model or change the setting, then end your turn. Don't try to %s again until you hear back.", s.Stage, s.Detail, then)
	}
	return fmt.Sprintf("not yet: this project requires its %s on every code change, and %s. Commit your work, run your checks, then %s; %s once it passes.", s.Stage, s.Detail, start, then)
}

// stagesLine is Switchboard's line on the stages, with a report ("" none set).
func stagesLine(states []stageState) string {
	var parts []string
	for _, s := range states {
		p := s.Stage + " " + strings.ReplaceAll(s.State, "_", " ")
		if s.Detail != "" {
			p += " (" + unframed(stateLine(s.Detail, 160)) + ")"
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return ""
	}
	return "Stages: " + strings.Join(parts, ", ") + "."
}

// stagesReported: the chat's report goes out: code it changes after this is new work (stagesOf),
// held to the stages set by then, also when the project had none before.
func (e *Engine) stagesReported(t *store.Thread, a map[string]any) error {
	if !e.stageGated(t) {
		return nil
	}
	if err := e.stagesHandedOver(t, keptCode(a)); err != nil {
		return err
	}
	if rt := e.liveRuntime(t.ID); rt != nil {
		rt.mu.Lock()
		rt.stage.planned = false
		rt.mu.Unlock()
	}
	return nil
}

// stagesHandedOver takes the chat's code as delivered (kept: see stageRecord), with what's still waiting for it as new work.
func (e *Engine) stagesHandedOver(t *store.Thread, kept string) error {
	at, err := e.lastEvent(t.ID)
	if err != nil {
		return err
	}
	mail, err := e.st.WaitingMail(t.ID)
	if err != nil {
		return err
	}
	_, err = e.updateStages(t.ID, func(r *stageRecord) {
		r.Reported, r.Delivered, r.Kept, r.DeliveredAt, r.Reminded = at, "", "", 0, false
		r.FollowUp = slices.ContainsFunc(mail, func(m store.Mail) bool {
			return m.Kind == "user" || m.Kind == store.OperatorMail || m.FromThread == t.ParentID || m.ID == r.Reviewed
		})
		if r.codeKnown() {
			r.Delivered, r.Kept = r.Code, kept
		}
	})
	return err
}

// keptCode is the code a list of the branch's files has committed, when the rest is only added to
// it ("" otherwise: a commit undone in the work tree isn't what the stages looked at).
func keptCode(a map[string]any) string {
	files, _ := a["branch_files"].(map[string]any)
	committed, ok := a["branch_committed"].(map[string]any)
	if !ok {
		return ""
	}
	for f, id := range committed {
		if changesCode(f) && files[f] != id {
			return ""
		}
	}
	return branchCode(map[string]any{"branch_files": committed})
}

// ---------- starting one ----------

// requestStage is request_consult with a stage.
func (e *Engine) requestStage(rt *threadRT, t *store.Thread, stage string, a map[string]any) (string, error) {
	str := func(k string) string { s, _ := a[k].(string); return strings.TrimSpace(s) }
	task := str("task")
	switch {
	case !isStageRole(stage):
		return "", fmt.Errorf("stage must be %s", strings.Join(consultStages, ", "))
	case str("model") != "":
		return "", fmt.Errorf("a stage runs on the model the project sets for it: call it again without model")
	case task == "":
		return "", errors.New("task is required: what this stage should look at (the goal, the branch, the files, how to run it)")
	case isConsult(t):
		return "", errors.New("a consult agent doesn't start stages: the chat that asked it does")
	case e.level(t)+1 > maxLevels:
		_, err := e.consultChecks(t)
		return "", err
	}
	l := e.lock("consultreq:" + t.ID)
	l.Lock()
	defer l.Unlock()
	code, files := branchCodeFiles(a)
	v, err := e.stagesOf(t, a)
	if err != nil {
		return "", fmt.Errorf("not started: Switchboard couldn't read how this chat's stages stand (%v): try again", err)
	}
	model := v.slots[stage]
	if model == "" {
		return "", fmt.Errorf("this project has no %s set: go on without it", stage)
	}
	tested, err := v.mayStart(stage)
	if err != nil {
		return "", err
	}
	at, err := e.lastEvent(t.ID)
	if err != nil {
		return "", fmt.Errorf("not started: %w", err)
	}
	run := stageRun{Stage: stage, Model: model, Start: at, Tested: tested, Was: code}
	if stage == stageReviewer {
		run.Files = files
	}
	host, m, err := e.stageHost(t, model)
	if err != nil { // (it counts as a run that failed: twice, and the stage is blocked)
		run.End, run.Outcome, run.Why = at, outcomeFailed, err.Error()
		if _, serr := e.updateStages(t.ID, func(r *stageRecord) { r.Runs = append(r.Runs, run) }); serr != nil {
			return "", serr
		}
		return "", fmt.Errorf("the %s couldn't start: %w", stage, err)
	}
	c := &store.Thread{ID: store.NewID("t"), ProjectID: t.ProjectID, ParentID: t.ID, Kind: "sub", Role: stage, Title: fallbackTitle(stage, task),
		ModelID: model, Effort: e.stageEffort(t.ProjectID, stage, m), Repos: t.Repos, Status: "starting", Consult: consultHandover, MachineID: host.MachineID}
	run.Consult = c.ID
	// its record, with the run, before its chat: a run a crash kept from the asker's record is
	// taken from there (keepStageRun)
	e.updateConsult(c.ID, func(r *consultRecord) {
		r.Asker, r.Task, r.Asked, r.Initiator, r.Stage, r.Run = t.ID, task, time.Now().UnixMilli(), "agent", stage, &run
	})
	if err := e.st.CreateThread(c); err != nil {
		return "", err
	}
	if err := e.keepStageRun(t.ID, run); err != nil {
		e.endConsult(c.ID, outcomeFailed, "its start didn't go through")
		return "", fmt.Errorf("the %s couldn't start (the store failed): try again", stage)
	}
	if rt != nil {
		rt.mu.Lock()
		if stage == stagePlanner {
			rt.stage.planned = true
			rt.advisor.nudge = strings.TrimSpace(strings.Replace(rt.advisor.nudge, plannerNudge, "", 1)) // (not told yet, and out of date)
		}
		rt.mu.Unlock()
	}
	e.autoTitle(c, task)
	e.Emit(c.ProjectID, c.ID, "thread", c, false)
	if !e.launchConsult(c.ID, "", "") {
		e.endConsult(c.ID, outcomeFailed, "its start didn't go through")
		return "", fmt.Errorf("the %s (%s) couldn't start (the store failed): try again", stage, c.ID)
	}
	return fmt.Sprintf("Started the %s, consult agent %s on %s, in your container and workspace. Don't change files while it works. "+
		"Wait for its report (switchboard_wait_for_messages, or end your turn: it wakes you), act on it, then call switchboard_ack_consult.",
		stage, c.ID, e.modelName(model)), nil
}

// keepStageRun adds a run to its asker's record, once.
func (e *Engine) keepStageRun(asker string, run stageRun) error {
	_, err := e.updateStages(asker, func(r *stageRecord) {
		if !slices.ContainsFunc(r.Runs, func(o stageRun) bool { return o.Consult == run.Consult }) {
			r.Runs = append(r.Runs, run)
		}
	})
	return err
}

// stageHost: the chat a stage's consult runs in, once its model can run there.
func (e *Engine) stageHost(t *store.Thread, model string) (*store.Thread, *store.Model, error) {
	m, err := e.st.Model(model)
	if err != nil {
		return nil, nil, fmt.Errorf("its model (%s) isn't there any more", model)
	}
	if !CanRunAgents(*m) {
		return nil, nil, fmt.Errorf("its model (%s) can't run agents", e.modelName(model))
	}
	host, err := e.consultChecks(t)
	if err != nil {
		return nil, nil, err
	}
	return host, m, e.claudeForConsult(host, model)
}

// mayStart: whether a stage may run now; for a reviewer, the tester's run it follows.
func (v *stageView) mayStart(stage string) (tested string, err error) {
	for _, s := range consultStages {
		if st := v.state(s); st.State == stageRunning {
			return "", fmt.Errorf("not started: the %s (%s) is still working. One stage at a time: wait for its report", s, st.Consult)
		}
	}
	s := v.state(stage)
	switch s.State {
	case stageNotNeeded:
		return "", fmt.Errorf("not started: you changed no code, so there's nothing for the %s. Switchboard records it as not needed", stage)
	case stageUnread:
		return "", errors.New(stageAsk(s, "go on"))
	case stagePassed:
		if last := v.lastPass(stage); stage != stagePlanner && !v.stale(last) {
			return "", fmt.Errorf("not started: the %s passed this work, and nothing since needs another run", stage)
		}
	case stageWaiting:
		if v.needs(stageTester) {
			return "", errors.New(stageAsk(v.state(stageTester), "start the reviewer") + " The reviewer runs after the tester.")
		}
	}
	if why, again := v.blocked(stage); !again {
		if !v.gated {
			return "", fmt.Errorf("not started: %s. Tell the user, who can fix or change the %s's model in the project's settings; you may go on without it, and say so", why, stage)
		}
		s.State, s.Detail = stageBlocked, why
		return "", errors.New(stageAsk(s, "start it"))
	}
	if stage == stageReviewer {
		tested = v.lastPass(stageTester).Consult
	}
	return tested, nil
}

func (v *stageView) lastPass(stage string) (last stageRun) {
	for _, r := range v.runs(stage) {
		if r.Verdict == verdictPass {
			last = r
		}
	}
	return last
}

// ---------- its report ----------

// stageVerdict reads and checks a stage's verdict as its consult reports ("" for a planner and
// for any other chat).
func (e *Engine) stageVerdict(t *store.Thread, a map[string]any) (string, error) {
	stage := consultStage(t)
	v, isText := a["verdict"].(string)
	v = strings.ToLower(strings.TrimSpace(v))
	if e.startedChecker(t) != "" {
		if (a["verdict"] != nil && !isText) || v != "" && v != verdictPass && v != verdictFail {
			return "", errors.New("verdict is \"pass\" or \"fail\", or left out when your task wasn't to review or test another agent's work")
		}
		return v, nil
	}
	if stage == "" || stage == stagePlanner {
		return "", nil
	}
	if v != verdictPass && v != verdictFail {
		return "", fmt.Errorf("verdict is required: \"pass\" or \"fail\". You're this project's %s", stage)
	}
	if stage == stageReviewer && !e.loadedCodeReview(t.ID) {
		return "", errors.New("load the code-review skill first (switchboard_skill, name \"code-review\"), review the change by it, then report your verdict")
	}
	if stage == stageTester && v == verdictPass {
		led, err := e.ledgerRead(t, 0)
		if err != nil {
			return "", fmt.Errorf("Switchboard couldn't read your steps (%v): report again", err)
		}
		if !led.exercised {
			return "", errors.New("a pass needs the change exercised: you ran nothing that does more than build or lint it. Run its tests and the change itself, then report")
		}
		wrote, err := e.testerWrote(t, led)
		if err != nil {
			return "", fmt.Errorf("Switchboard couldn't read the steps of the agent that asked you (%v): report again", err)
		}
		if len(wrote) > 0 && !e.stagePutBack(t, branchCode(a)) {
			if run := e.consultRec(t.ID).Run; branchCode(a) == "" || run == nil || run.Was == "" {
				return "", fmt.Errorf("you changed %s, and git can't tell Switchboard whether you put it back (a repository has no branch of the chat's or no base to compare with, or its diff is too large). "+
					"Report verdict \"fail\": say what you found, and that this is the reason if you found nothing wrong. The agent that asked you must get its repositories back on its branch and have it tested again", fileList(wrote))
			}
			return "", fmt.Errorf("a tester doesn't pass its own fix: you changed %s. Report verdict \"fail\" and say what was wrong and what you changed: "+
				"the agent takes the fix over and has it tested again", fileList(wrote))
		}
	}
	return v, nil
}

// testerWrote is the code a tester wrote itself, without what its asker edited as its commands ran (that makes the pass stale anyway).
func (e *Engine) testerWrote(t *store.Thread, led runLedger) ([]string, error) {
	rec := e.consultRec(t.ID)
	if len(led.wrote) == 0 || rec.Run == nil {
		return led.wrote, nil
	}
	asker, err := e.st.Thread(rec.Asker)
	if err != nil {
		return nil, err
	}
	its, err := e.ledgerRead(asker, rec.Run.Start)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(led.wrote), func(f string) bool {
		return !hasPath(led.edited, f) && hasPath(its.edited, f)
	}), nil
}

// startedChecker: the check a coordinator's own agent was started for, by its role: reviewer or
// tester ("" neither). Its verdict is what its work's card says of it (work.go).
func (e *Engine) startedChecker(t *store.Thread) string {
	if t.Kind != "sub" || isConsult(t) || e.level(t) != 2 {
		return ""
	}
	if s := checkerStage(t.Role); s != stagePlanner {
		return s
	}
	return ""
}

// stagePutBack: the code is what it was when the stage started: what it changed to try something
// is undone.
func (e *Engine) stagePutBack(c *store.Thread, code string) bool {
	run := e.consultRec(c.ID).Run
	return run != nil && run.Was != "" && run.Was == code
}

// stageEndHandled: consultTurnEnded asks this stage for its report or ends it, so its asker
// needn't chase it.
func stageEndHandled(c *store.Thread, stopReason string) bool {
	return consultStage(c) != "" && slices.Contains([]string{"end_turn", "error", "refusal"}, stopReason)
}

// stageTurnEnded: a stage's consult ended its turn without reporting: asked once more for its
// report, then it has failed.
func (e *Engine) stageTurnEnded(c *store.Thread, rec consultRecord) {
	if !e.consultIdle(c) {
		return
	}
	if rec.Prompted {
		e.goBG(func() { e.endConsult(c.ID, outcomeFailed, "it ended its turn twice without reporting") })
		return
	}
	e.updateConsult(c.ID, func(r *consultRecord) { r.Prompted = true })
	what := "your verdict (pass or fail) and what it rests on"
	if rec.Stage == stagePlanner {
		what = "your plan"
	}
	if err := e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: "system", Kind: "system",
		Body: "[Switchboard] You ended your turn without reporting, and the agent that asked you waits for it. Finish what's left, then call switchboard_report with " + what + "."}); err == nil {
		e.wake(c.ID)
	}
}

// ---------- telling the agent ----------

// stageNudges is a chat's planner reminder, for its current task (on its runtime; a started
// agent's outlives that in its record).
type stageNudges struct {
	planned bool // the planner ran, or the chat was reminded of it
}

const plannerNudge = "[Switchboard] This project has a planner, and you haven't called it. If this work is big or unclear, " +
	"finish your research, then have it plan before you go on (switchboard_request_consult, stage \"planner\"). If it's small and clear, carry on: Switchboard records the planner as skipped."

// plannerWatch reminds a chat of the planner at its first todo list or first file change, once a
// task. The planner is never forced: not called, it's recorded as skipped.
func (e *Engine) plannerWatch(rt *threadRT, t *store.Thread, typ string, payload json.RawMessage, prevTodos []byte) {
	rt.mu.Lock()
	done := rt.stage.planned
	rt.mu.Unlock()
	if done || isConsult(t) || leanChat(t) || e.isTidy(t) || t.Kind != "sub" && t.Kind != "chat" {
		return
	}
	switch typ {
	case "todo_update":
		var p struct {
			Items []todoItem `json:"items"`
		}
		var prev []todoItem
		_ = json.Unmarshal(payload, &p)
		_ = json.Unmarshal(prevTodos, &prev)
		if openTodos(prev) > 0 || openTodos(p.Items) < 3 {
			return
		}
	case "tool_call":
		var s toolStep
		if json.Unmarshal(payload, &s) != nil || s.Status != "completed" || !parseInput(s.Input).isEdit(s.Kind) || !changesCode(editPath(s.Title, s.Input)) {
			return
		}
	default:
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return
	}
	if stageModel(p, stagePlanner) == "" {
		return
	}
	rec, err := e.syncStages(t.ID)
	if err != nil {
		return
	}
	ran := rec.Reminded || slices.ContainsFunc(rec.Runs, func(r stageRun) bool { return r.Stage == stagePlanner && r.Start >= max(rec.Since, rec.Reported) })
	if !ran && e.stageGated(t) {
		_, _ = e.updateStages(t.ID, func(r *stageRecord) { r.Reminded = true })
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.stage.planned = true
	if !ran {
		rt.advisor.nudge = strings.TrimSpace(rt.advisor.nudge + "\n\n" + plannerNudge)
	}
}

// stageTools fits the definitions of request_consult and report to the chat: the stage argument
// where the project has stages, the verdict where a stage reports.
func (e *Engine) stageTools(t *store.Thread, defs []ToolDef) []ToolDef {
	stage := consultStage(t)
	var set []string
	if !isConsult(t) {
		if p, err := e.st.Project(t.ProjectID); err == nil {
			set = setStages(p)
		}
	}
	verdict := stage != "" && stage != stagePlanner
	checker := e.startedChecker(t)
	if len(set) == 0 && !verdict && checker == "" {
		return defs
	}
	planner := ""
	if slices.Contains(set, stagePlanner) {
		planner = ". For the planner, write task under these headings: " + handoverHeadings
	}
	for i, d := range defs {
		switch {
		case d.Name == "request_consult" && len(set) > 0:
			defs[i].InputSchema = withProp(d.InputSchema, "stage", map[string]any{"type": "string", "enum": set,
				"description": "Run one of the project's stage agents (\"Stage agents\" in your instructions says when): its model and instructions come from the project, so leave model out, and say in task what to look at" + planner}, false)
		case d.Name == "report" && verdict:
			defs[i].InputSchema = withProp(d.InputSchema, "verdict", map[string]any{"type": "string", "enum": []string{verdictPass, verdictFail},
				"description": "Your verdict as this project's " + stage + ": pass, or fail when something must be fixed first"}, true)
		case d.Name == "report" && checker != "":
			defs[i].InputSchema = withProp(d.InputSchema, "verdict", map[string]any{"type": "string", "enum": []string{verdictPass, verdictFail},
				"description": "When your task was to review or test another agent's work: pass, or fail when something must be fixed first (the user sees it on that work's card). Leave it out otherwise"}, false)
		}
	}
	return defs
}

// withProp is a copy of a tool's schema with one more property.
func withProp(schema map[string]any, name string, prop map[string]any, required bool) map[string]any {
	out, props := map[string]any{}, map[string]any{}
	for k, v := range schema {
		out[k] = v
	}
	if old, ok := schema["properties"].(map[string]any); ok {
		for k, v := range old {
			props[k] = v
		}
	}
	props[name] = prop
	out["properties"] = props
	if req, ok := schema["required"].([]string); ok && required {
		out["required"] = append(slices.Clone(req), name)
	}
	return out
}

// stagesSection tells a chat which stage agents its project has and when each applies.
func (e *Engine) stagesSection(p *store.Project, t *store.Thread) string {
	if isConsult(t) || leanChat(t) || e.isTidy(t) || e.level(t)+1 > maxLevels || t.Kind != "sub" && t.Kind != "chat" {
		return ""
	}
	set := setStages(p)
	if len(set) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Stage agents\n\nThis project has agents of its own for some stages of the work. Start one with `switchboard_request_consult` and its `stage` " +
		"(no `model`: the project sets it), with what to look at as the `task`. It works in your workspace and reports to you; act on its report, then acknowledge it with " +
		"`switchboard_ack_consult`. One at a time, and don't change files while it works.\n\n")
	for _, s := range set {
		fmt.Fprintf(&b, "- %s (%s). %s\n", map[string]string{stagePlanner: "**Planner**", stageTester: "**Tester**", stageReviewer: "**Reviewer**"}[s], e.modelName(stageModel(p, s)), stageWhen[s])
	}
	if t.Kind == "sub" && (slices.Contains(set, stageTester) || slices.Contains(set, stageReviewer)) {
		b.WriteString("\nYour report and marking your request ready are refused until the tester and reviewer this project sets have passed your code change. You can't skip them, and a change to " +
			"documentation alone doesn't need them. If one can't run, tell the agent that started you and end your turn.")
	}
	return strings.TrimRight(b.String(), "\n")
}

var stageWhen = map[string]string{
	stagePlanner: "For big or unclear work: after your research and before your first edit. Write its `task` under these headings: " + handoverHeadings + ". Then write your todo list from its plan. " +
		"Not for a question, a small fix or a change whose steps are clear.",
	stageTester: "When you changed code, committed it and your own checks pass. It runs and exercises the change. On a fail, fix what it found, commit and start it again. " +
		"Changing code after its pass and before the review means testing again.",
	stageReviewer: "When you changed code, after the tester's pass when there's a tester. It reviews the change against the whole codebase. Fix every finding and run your checks again; " +
		"on a fail, start it again after the fixes. Fixes after a pass, in the files it saw, need no second round; code in any other file does, tested again first when there's a tester.",
}

func stageName(stage string) string { return strings.ToUpper(stage[:1]) + stage[1:] }

// stageGateOf is a stage's gate on a request. Its detail stands alone: apps that don't know the
// key show it by itself.
func stageGateOf(s stageState) PRGate {
	g := PRGate{Key: s.Stage, OK: s.ok(), Label: stageLabel(s), State: s.State}
	if s.Detail != "" {
		g.Detail = stageName(s.Stage) + ": " + s.Detail
	}
	return g
}

func stageLabel(s stageState) string {
	return stageName(s.Stage) + map[string]string{stagePassed: " passed", stageNotNeeded: " not needed", stageRunning: " running", stageUnread: " passed, not taken in yet",
		stageFailed: " failed", stageStale: " pass is out of date", stageWaiting: " waits for the tester", stageBlocked: " can't run"}[s.State] +
		map[bool]string{true: " hasn't passed"}[s.State == stageMissing]
}
