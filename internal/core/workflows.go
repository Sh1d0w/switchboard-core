package core

// Workflow runs. A run has a host: a chat of its own (Kind "sub", Role "workflow", under the
// project's main chat) whose container and branch every block shares; it runs no turns itself.
// Each pass of an agent block is a guest in that container (consult.go, Initiator "workflow"):
// its own chat, its prompt built from the block, its report checked here (hard, structural
// checks: an outcome the block has, its outputs, its done checks). A gate asks the user. Edges
// carry outcomes forward; a back edge starts a new generation (capped), outdating what came
// after its target. One write block runs at a time (the writer: it commits, runner/bin/git).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const workflowInitiator = "workflow" // consultRecord.Initiator of a block's guest

// caps on a block's refused reports before the user is asked
const (
	wfOutcomeRefusals = 2
	wfDoDRefusals     = 3
	wfNudges          = 2
)

type wfState struct {
	Gen      int                          `json:"gen"`
	Loops    map[string]int               `json:"loops,omitempty"`    // back edge → times taken
	Extra    map[string]int               `json:"extra,omitempty"`    // back edge → passes the user allowed past its cap
	Arrivals map[string]map[string]string `json:"arrivals,omitempty"` // join → predecessor → its step
	Writer   string                       `json:"writer,omitempty"`   // the write step running
	Bad      map[string]int               `json:"bad,omitempty"`      // step → reports refused for their outcome
	Nudges   map[string]int               `json:"nudges,omitempty"`   // step → turns ended without a report
	Asks     map[string]wfAsk             `json:"asks,omitempty"`     // open question → what its answer does
	Feedback map[string]string            `json:"feedback,omitempty"` // block → what its next pass should know
	Services string                       `json:"services,omitempty"` // what runs in the run's container, as the last block to say so left it
	SvcBy    string                       `json:"svc_by,omitempty"`   // that block's title and pass
}

// wfAsk: what an answer to a needs-you question acts on.
type wfAsk struct {
	What string `json:"what"` // loop (a back edge at its cap) | retry (a block that needs the user)
	Edge string `json:"edge,omitempty"`
	Step string `json:"step,omitempty"`
}

type wfRun struct {
	run   *store.WorkflowRun
	g     *wfGraph
	st    *wfState
	steps []store.WorkflowStep
	name  string
	host  *store.Thread
	after []func() // what runs once the run's lock is released (guests' ends, end actions)
}

type wfOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func terminalRun(status string) bool {
	return status == "done" || status == "failed" || status == "cancelled"
}

// agentModels: the models a block may run on.
func (e *Engine) agentModels() map[string]bool {
	ms, err := e.st.Models()
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, m := range ms {
		if CanRunAgents(m) {
			out[m.ID] = true
		}
	}
	return out
}

// ValidateWorkflow parses a graph and lists what keeps it from running.
func (e *Engine) ValidateWorkflow(raw json.RawMessage) ([]wfProblem, error) {
	g, err := parseGraph(raw)
	if err != nil {
		return nil, err
	}
	return g.validate(e.agentModels()), nil
}

// StartWorkflowRun starts a run of the workflow's current rev on the task. starter: the chat
// that started it ("" the user), told when it ends.
func (e *Engine) StartWorkflowRun(workflowID, task, starter, by string) (*store.WorkflowRun, error) {
	w, err := e.st.Workflow(workflowID)
	if err != nil {
		return nil, err
	}
	g, err := parseGraph(w.Graph)
	if err != nil {
		return nil, err
	}
	if ps := g.validate(e.agentModels()); len(ps) > 0 {
		return nil, fmt.Errorf("the workflow can't run yet: %s", ps[0].Message)
	}
	if strings.TrimSpace(task) == "" {
		return nil, errors.New("give the run its task")
	}
	main, err := e.MainThread(w.ProjectID)
	if err != nil {
		return nil, err
	}
	model := ""
	for _, b := range g.Blocks {
		if b.Kind == blockAgent {
			model = b.Model
			break
		}
	}
	host := &store.Thread{ProjectID: w.ProjectID, ParentID: main.ID, Kind: "sub", Role: "workflow", Title: plainTitle(clip(w.Name+": "+stateLine(task, 60), 80)),
		ModelID: model, Status: "idle"}
	if err := e.st.CreateThread(host); err != nil {
		return nil, err
	}
	e.Emit(host.ProjectID, host.ID, "thread", host, false)
	r := &store.WorkflowRun{WorkflowID: w.ID, Rev: w.Rev, ProjectID: w.ProjectID, Name: w.Name, HostThread: host.ID, Starter: starter,
		StartedBy: cmp.Or(by, "user"), Task: task, Status: "running"}
	if err := e.st.CreateWorkflowRun(r); err != nil {
		return nil, err
	}
	err = e.withRun(r.ID, func(x *wfRun) error {
		st := &store.WorkflowStep{RunID: r.ID, BlockID: g.start().ID, Generation: 0, Pass: 1, Status: "done", Outcome: "start", Ended: time.Now().UnixMilli()}
		if err := x.putStep(e, st); err != nil {
			return err
		}
		x.event(e, "started", map[string]any{"task": task, "by": r.StartedBy})
		return e.fire(x, st)
	})
	if err != nil {
		return nil, err
	}
	return e.st.WorkflowRun(r.ID)
}

// withRun loads the run under its lock, applies f, saves it and tells the apps.
func (e *Engine) withRun(id string, f func(x *wfRun) error) error {
	l := e.lock("wfrun:" + id)
	l.Lock()
	x, err := e.loadRun(id)
	if err != nil {
		l.Unlock()
		return err
	}
	ferr := f(x)
	serr := e.saveRun(x)
	l.Unlock()
	for _, a := range x.after {
		e.goBG(a)
	}
	return cmp.Or(ferr, serr)
}

func (e *Engine) loadRun(id string) (*wfRun, error) {
	r, err := e.st.WorkflowRun(id)
	if err != nil {
		return nil, err
	}
	raw, err := e.st.WorkflowAt(r.WorkflowID, r.Rev)
	if err != nil {
		return nil, fmt.Errorf("its workflow's version %d is gone", r.Rev)
	}
	g, err := parseGraph(raw)
	if err != nil {
		return nil, err
	}
	st := &wfState{}
	_ = json.Unmarshal(r.State, st)
	if st.Loops == nil {
		st.Loops = map[string]int{}
	}
	for _, m := range []*map[string]int{&st.Extra, &st.Bad, &st.Nudges} {
		if *m == nil {
			*m = map[string]int{}
		}
	}
	if st.Arrivals == nil {
		st.Arrivals = map[string]map[string]string{}
	}
	if st.Asks == nil {
		st.Asks = map[string]wfAsk{}
	}
	if st.Feedback == nil {
		st.Feedback = map[string]string{}
	}
	steps, err := e.st.WorkflowSteps(id)
	if err != nil {
		return nil, err
	}
	host, _ := e.st.Thread(r.HostThread)
	return &wfRun{run: r, g: g, st: st, steps: steps, name: r.Name, host: host}, nil
}

func (e *Engine) saveRun(x *wfRun) error {
	if !terminalRun(x.run.Status) {
		x.run.Status = "running"
		if len(x.st.Asks) > 0 || slices.ContainsFunc(x.steps, func(s store.WorkflowStep) bool { return s.Status == "needs_you" }) {
			x.run.Status = "needs_you"
		}
	}
	b, _ := json.Marshal(x.st)
	x.run.State = b
	if err := e.st.SaveWorkflowRun(x.run); err != nil {
		return err
	}
	e.Emit(x.run.ProjectID, x.run.HostThread, "workflow_run", map[string]any{"run": x.run.ID, "workflow": x.run.WorkflowID, "status": x.run.Status,
		"gen": x.st.Gen, "error": x.run.Error}, false)
	return nil
}

func (x *wfRun) putStep(e *Engine, s *store.WorkflowStep) error {
	if err := e.st.PutWorkflowStep(s); err != nil {
		return err
	}
	if i := slices.IndexFunc(x.steps, func(o store.WorkflowStep) bool { return o.ID == s.ID }); i >= 0 {
		x.steps[i] = *s
	} else {
		x.steps = append(x.steps, *s)
	}
	e.Emit(x.run.ProjectID, x.run.HostThread, "workflow_step", s, false)
	return nil
}

func (x *wfRun) step(id string) *store.WorkflowStep {
	for i := range x.steps {
		if x.steps[i].ID == id {
			s := x.steps[i]
			return &s
		}
	}
	return nil
}

func (x *wfRun) event(e *Engine, kind string, payload any) {
	if _, err := e.st.WorkflowEvent(x.run.ID, kind, "", payload); err != nil {
		log.Printf("workflow run %s: %s: %v", x.run.ID, kind, err)
	}
}

// latest: the block's newest step that holds (done in this generation's line, not outdated).
func (x *wfRun) latest(block string) *store.WorkflowStep {
	for i := len(x.steps) - 1; i >= 0; i-- {
		s := x.steps[i]
		if s.BlockID == block && s.Status == "done" && s.StaleBy == "" {
			return &s
		}
	}
	return nil
}

func (x *wfRun) passes(block string) int {
	n := 0
	for _, s := range x.steps {
		if s.BlockID == block {
			n++
		}
	}
	return n
}

// fire follows the edges out of a finished step's outcome.
func (e *Engine) fire(x *wfRun, from *store.WorkflowStep) error {
	for _, ed := range x.g.out(from.BlockID, from.Outcome) {
		if terminalRun(x.run.Status) {
			return nil
		}
		var err error
		if ed.Back {
			err = e.loopBack(x, ed, from)
		} else {
			err = e.arrive(x, ed.To, from)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// arrive: a forward edge from a finished step reaches block id.
func (e *Engine) arrive(x *wfRun, id string, from *store.WorkflowStep) error {
	b := x.g.block(id)
	now := time.Now().UnixMilli()
	switch b.Kind {
	case blockJoin:
		arr := x.st.Arrivals[id]
		if arr == nil {
			arr = map[string]string{}
			x.st.Arrivals[id] = arr
		}
		if b.Join == "any" && len(arr) > 0 {
			return nil // (the first one went on)
		}
		arr[from.BlockID] = from.ID
		if b.Join == "all" {
			for _, p := range x.g.preds(id) {
				if arr[p] == "" {
					return nil
				}
			}
		} else {
			e.cancelRunning(x, func(s store.WorkflowStep) bool { return slices.Contains(x.g.preds(id), s.BlockID) }, "another branch reached "+b.Title+" first")
		}
		st := &store.WorkflowStep{RunID: x.run.ID, BlockID: id, Generation: x.st.Gen, Pass: x.passes(id) + 1, Status: "done", Outcome: "done", Started: now, Ended: now}
		if err := x.putStep(e, st); err != nil {
			return err
		}
		delete(x.st.Arrivals, id)
		return e.fire(x, st)
	case blockEnd:
		st := &store.WorkflowStep{RunID: x.run.ID, BlockID: id, Generation: x.st.Gen, Pass: x.passes(id) + 1, Status: "running", Started: now}
		if err := x.putStep(e, st); err != nil {
			return err
		}
		e.cancelRunning(x, func(s store.WorkflowStep) bool { return s.ID != st.ID }, "the run reached its end")
		e.outdateAll(x)
		runID, stepID := x.run.ID, st.ID
		x.after = append(x.after, func() { e.runEnd(runID, stepID) })
		return nil
	case blockGate:
		st := &store.WorkflowStep{RunID: x.run.ID, BlockID: id, Generation: x.st.Gen, Pass: x.passes(id) + 1, Status: "needs_you", Started: now}
		if err := x.putStep(e, st); err != nil {
			return err
		}
		opts := []wfOption{}
		for _, o := range b.Outcomes {
			opts = append(opts, wfOption{ID: o.ID, Label: cmp.Or(strings.TrimSpace(o.Label), o.ID)})
		}
		prompt := b.Prompt
		if src := x.step(from.ID); src != nil && src.Headline != "" {
			prompt += "\n\n" + x.g.block(src.BlockID).Title + ": " + src.Headline
		}
		return e.ask(x, st, "gate", prompt, opts, wfAsk{})
	case blockAgent:
		st := &store.WorkflowStep{RunID: x.run.ID, BlockID: id, Generation: x.st.Gen, Pass: x.passes(id) + 1, Status: "waiting", Started: now}
		if err := x.putStep(e, st); err != nil {
			return err
		}
		return e.launchWaiting(x)
	}
	return nil
}

// ask puts a question to the user for step st.
func (e *Engine) ask(x *wfRun, st *store.WorkflowStep, kind, prompt string, opts []wfOption, what wfAsk) error {
	ob, _ := json.Marshal(opts)
	q := &store.WorkflowQuestion{RunID: x.run.ID, StepID: st.ID, BlockID: st.BlockID, Kind: kind, Prompt: prompt, Options: ob}
	if err := e.st.PutWorkflowQuestion(q); err != nil {
		return err
	}
	if kind != "gate" {
		x.st.Asks[q.ID] = what
	}
	e.Emit(x.run.ProjectID, x.run.HostThread, "workflow_question", q, false)
	ask := Ask{Kind: "choice", WorkflowQuestion: q.ID}
	for _, l := range optionLabels(opts) {
		ask.Options = append(ask.Options, AskOption{Label: l})
	}
	ab, _ := json.Marshal(ask)
	it := &store.InboxItem{ProjectID: x.run.ProjectID, ThreadID: x.run.HostThread, Kind: "question", Body: x.cardBody(q), Ask: ab}
	if err := e.st.PutInbox(it); err != nil { // the Control Room still has the question
		log.Printf("workflow %s: question %s: no inbox card: %v", x.run.ID, q.ID, err)
		return nil
	}
	e.Emit(x.run.ProjectID, x.run.HostThread, "question", map[string]any{"id": it.ID, "text": it.Body, "ask": ask}, false)
	return nil
}

// settleCards closes a run question's inbox cards: with the answer's label, or none (outdated).
func (e *Engine) settleCards(x *wfRun, q *store.WorkflowQuestion, label string) {
	ids, _ := e.st.SettleRunQuestion(q.ID, label)
	for _, id := range ids {
		if label == "" {
			e.Emit("", "", "inbox_resolved", map[string]string{"id": id}, true)
		} else {
			e.Emit(x.run.ProjectID, x.run.HostThread, "answer", map[string]string{"id": id, "question": x.cardBody(q), "text": label}, false)
		}
	}
}

func (x *wfRun) cardBody(q *store.WorkflowQuestion) string {
	return cmp.Or(q.Prompt, x.g.block(q.BlockID).Title)
}

// answerRunCard: the user answered a run question's inbox card (its option's label).
func (e *Engine) answerRunCard(it *store.InboxItem, qid, label string) error {
	q, err := e.st.WorkflowQuestion(qid)
	if err != nil {
		return err
	}
	var opts []wfOption
	_ = json.Unmarshal(q.Options, &opts)
	labels := optionLabels(opts)
	i := slices.Index(labels, strings.TrimSpace(label))
	if i < 0 {
		return fmt.Errorf("answer one of: %s", strings.Join(labels, ", "))
	}
	err = e.AnswerWorkflowQuestion(qid, opts[i].ID, "", "user")
	var c wfConflict
	if errors.As(err, &c) { // answered in the Control Room, or out of date: the card closes too
		if _, cerr := e.st.CloseQuestion(it.ID); cerr == nil {
			e.Emit("", "", "inbox_resolved", map[string]string{"id": it.ID}, true)
		}
	}
	return err
}

// needsYou: a block can't go on without the user: its step waits on a question.
func (e *Engine) needsYou(x *wfRun, st *store.WorkflowStep, why string) error {
	st.Status, st.Note = "needs_you", why
	if err := x.putStep(e, st); err != nil {
		return err
	}
	b := x.g.block(st.BlockID)
	return e.ask(x, st, "needs_you", b.Title+": "+why, []wfOption{{ID: "retry", Label: "Run it again"}, {ID: "stop", Label: "Stop the run"}},
		wfAsk{What: "retry", Step: st.ID})
}

// loopBack: a back edge was taken from step from: a new generation from its target.
func (e *Engine) loopBack(x *wfRun, ed wfEdge, from *store.WorkflowStep) error {
	if x.st.Loops[ed.ID] >= ed.loopCap()+x.st.Extra[ed.ID] {
		b := x.g.block(from.BlockID)
		return e.ask(x, from, "needs_you", fmt.Sprintf("%s sent the work back to %s %d times, its limit. Allow one more pass, or stop the run?",
			b.Title, x.g.block(ed.To).Title, x.st.Loops[ed.ID]),
			[]wfOption{{ID: "one_more", Label: "One more pass"}, {ID: "stop", Label: "Stop the run"}}, wfAsk{What: "loop", Edge: ed.ID, Step: from.ID})
	}
	x.st.Loops[ed.ID]++
	x.st.Gen++
	down := x.g.downstream(ed.To)
	e.cancelRunning(x, func(s store.WorkflowStep) bool { return down[s.BlockID] }, "the work went back to "+x.g.block(ed.To).Title)
	for i := range x.steps {
		s := &x.steps[i]
		if down[s.BlockID] && s.Status == "done" && s.StaleBy == "" {
			s.StaleBy = from.ID
			if err := x.putStep(e, s); err != nil {
				return err
			}
		}
	}
	for qid := range x.st.Asks {
		if q, err := e.st.WorkflowQuestion(qid); err == nil && down[q.BlockID] {
			e.outdate(x, q)
		}
	}
	if qs, err := e.st.WorkflowQuestions(x.run.ID, true); err == nil {
		for i := range qs {
			if down[qs[i].BlockID] && qs[i].Kind == "gate" {
				e.outdate(x, &qs[i])
			}
		}
	}
	for j := range x.st.Arrivals {
		if down[j] {
			delete(x.st.Arrivals, j)
		}
	}
	src := x.step(from.ID)
	fb := fmt.Sprintf("Pass %d of %s came back from %s (%s)", x.passes(ed.To), x.g.block(ed.To).Title, x.g.block(from.BlockID).Title, cmp.Or(from.Outcome, "changes"))
	if src != nil {
		if src.Headline != "" {
			fb += ": " + src.Headline
		}
		if src.Note != "" {
			fb += "\n\nThe user's note: " + src.Note
		}
		var issues []string
		if json.Unmarshal(src.Issues, &issues) == nil && len(issues) > 0 {
			fb += "\n\nIssues to fix:\n- " + strings.Join(issues, "\n- ")
		}
		if src.Summary != "" {
			fb += "\n\nIts report:\n" + clip(src.Summary, 4000)
		}
	}
	if prev := x.latestAny(ed.To); prev != nil && prev.Headline != "" {
		fb += "\n\nWhat your last pass reported: " + prev.Headline
	}
	x.st.Feedback[ed.To] = fb
	x.event(e, "loop", map[string]any{"edge": ed.ID, "from": from.BlockID, "to": ed.To, "gen": x.st.Gen, "times": x.st.Loops[ed.ID]})
	return e.arrive(x, ed.To, from)
}

// latestAny: the block's newest step that ended done, outdated or not.
func (x *wfRun) latestAny(block string) *store.WorkflowStep {
	for i := len(x.steps) - 1; i >= 0; i-- {
		if x.steps[i].BlockID == block && x.steps[i].Status == "done" {
			s := x.steps[i]
			return &s
		}
	}
	return nil
}

func (e *Engine) outdate(x *wfRun, q *store.WorkflowQuestion) {
	q.Outdated = true
	if err := e.st.PutWorkflowQuestion(q); err == nil {
		delete(x.st.Asks, q.ID)
		e.Emit(x.run.ProjectID, x.run.HostThread, "workflow_question", q, false)
	}
	e.settleCards(x, q, "")
	if s := x.step(q.StepID); s != nil && s.Status == "needs_you" {
		s.Status = "cancelled"
		_ = x.putStep(e, s)
	}
}

// cancelRunning ends the steps that match and haven't finished (their guests end after the
// run's lock is released).
func (e *Engine) cancelRunning(x *wfRun, match func(store.WorkflowStep) bool, why string) {
	for i := range x.steps {
		s := &x.steps[i]
		if !match(*s) || (s.Status != "running" && s.Status != "waiting" && s.Status != "needs_you") {
			continue
		}
		if s.Status == "needs_you" {
			for qid, a := range x.st.Asks {
				if a.Step == s.ID {
					if q, err := e.st.WorkflowQuestion(qid); err == nil {
						e.outdate(x, q)
					}
				}
			}
			if qs, err := e.st.WorkflowQuestions(x.run.ID, true); err == nil {
				for j := range qs {
					if qs[j].StepID == s.ID {
						e.outdate(x, &qs[j])
					}
				}
			}
		}
		s.Status, s.Note, s.Ended = "cancelled", why, time.Now().UnixMilli()
		_ = x.putStep(e, s)
		if x.st.Writer == s.ID {
			x.st.Writer = ""
		}
		if s.ThreadID != "" {
			tid := s.ThreadID
			x.after = append(x.after, func() { e.endWorkflowGuest(tid, outcomeCancelled, why) })
		}
	}
}

func (e *Engine) endWorkflowGuest(threadID, outcome, why string) {
	if e.wfSeam != nil {
		return
	}
	if c, err := e.st.Thread(threadID); err == nil && c.Consult != consultEnded {
		e.endConsult(threadID, outcome, why)
	}
}

// launchWaiting starts the waiting steps that may run: every read-only one, and a write one
// when no other writes (first come, first served).
func (e *Engine) launchWaiting(x *wfRun) error {
	for i := range x.steps {
		s := &x.steps[i]
		if s.Status != "waiting" {
			continue
		}
		b := x.g.block(s.BlockID)
		if b.writes() {
			if x.st.Writer != "" && x.st.Writer != s.ID {
				continue
			}
			x.st.Writer = s.ID
		}
		s.Status, s.Started = "running", time.Now().UnixMilli()
		prompt := e.blockPrompt(x, b, s)
		delete(x.st.Feedback, b.ID)
		if e.wfSeam != nil {
			if err := x.putStep(e, s); err != nil {
				return err
			}
			step := *s
			x.after = append(x.after, func() { e.wfSeam(&step, prompt) })
			continue
		}
		tid, err := e.startBlockGuest(x, b, s, prompt)
		if err != nil {
			s.Status, s.Note = "waiting", err.Error()
			if x.st.Writer == s.ID {
				x.st.Writer = ""
			}
			if err := e.needsYou(x, s, "its chat couldn't start: "+err.Error()); err != nil {
				return err
			}
			continue
		}
		s.ThreadID = tid
		if err := x.putStep(e, s); err != nil {
			return err
		}
		x.after = append(x.after, func() {
			if !e.launchConsult(tid, "", "") {
				e.endConsult(tid, outcomeFailed, "its start didn't go through")
			}
		})
	}
	return nil
}

// startBlockGuest makes the chat of a block's pass, a guest in the run's container.
func (e *Engine) startBlockGuest(x *wfRun, b *wfBlock, s *store.WorkflowStep, prompt string) (string, error) {
	if x.host == nil {
		return "", errHostGone
	}
	if err := e.consultsSupported(x.host); err != nil {
		return "", err
	}
	if err := e.claudeForConsult(x.host, b.Model); err != nil {
		return "", err
	}
	title := b.Title
	if s.Pass > 1 {
		title = fmt.Sprintf("%s · pass %d", b.Title, s.Pass)
	}
	c := &store.Thread{ID: store.NewID("t"), ProjectID: x.run.ProjectID, ParentID: x.host.ID, Kind: "sub", Role: "consult", Title: title,
		ModelID: b.Model, Repos: x.host.Repos, Status: "starting", Consult: consultHandover, MachineID: x.host.MachineID}
	e.updateConsult(c.ID, func(r *consultRecord) {
		r.Asker, r.Task, r.Asked, r.Initiator = x.host.ID, prompt, time.Now().UnixMilli(), workflowInitiator
		r.Step, r.Block, r.Pass, r.Writer = s.ID, b.ID, s.Pass, b.writes()
	})
	if err := e.st.CreateThread(c); err != nil {
		return "", err
	}
	e.Emit(c.ProjectID, c.ID, "thread", c, false)
	return c.ID, nil
}

// blockPrompt: a block pass's first message.
func (e *Engine) blockPrompt(x *wfRun, b *wfBlock, s *store.WorkflowStep) string {
	var p strings.Builder
	fmt.Fprintf(&p, "[Switchboard] You are the block %q (`%s`, pass %d) of the workflow %q: one step of a run Switchboard drives, block by block.\n\n", b.Title, b.ID, s.Pass, x.name)
	fmt.Fprintf(&p, "## The run's task\n\n%s\n\n", strings.TrimSpace(x.run.Task))
	ins := wfRefRe.ReplaceAllStringFunc(b.Instructions, func(m string) string {
		sub := wfRefRe.FindStringSubmatch(m)
		src := x.latest(sub[1])
		if src == nil {
			return "(nothing from " + sub[1] + " yet)"
		}
		switch sub[2] {
		case "headline":
			return src.Headline
		case "summary":
			return src.Summary
		}
		var outs map[string]string
		_ = json.Unmarshal(src.Outputs, &outs)
		return cmp.Or(outs[sub[2]], "(empty)")
	})
	fmt.Fprintf(&p, "## Your instructions\n\n%s\n\n", strings.TrimSpace(ins))
	var before []string
	for _, pid := range x.g.preds(b.ID) {
		pb := x.g.block(pid)
		if src := x.latest(pid); src != nil && pb.Kind == blockAgent && src.Headline != "" {
			before = append(before, fmt.Sprintf("- %s: %s", pb.Title, src.Headline))
		}
		if src := x.latest(pid); src != nil && pb.Kind == blockGate && src.Note != "" {
			before = append(before, fmt.Sprintf("- %s (the user): %s", pb.Title, src.Note))
		}
	}
	if len(before) > 0 {
		p.WriteString("## Before you\n\n" + strings.Join(before, "\n") + "\n\n")
	}
	if fb := x.st.Feedback[b.ID]; fb != "" {
		p.WriteString("## This pass\n\n" + fb + "\n\n")
	}
	if len(b.Satisfies) > 0 {
		fmt.Fprintf(&p, "Your pass stands for: %s.\n\n", strings.Join(b.Satisfies, "; "))
	}
	p.WriteString("## Your workspace\n\n")
	branch := ""
	if x.host != nil && x.host.Branch != "" {
		branch = " (`" + x.host.Branch + "`)"
	}
	switch b.Workspace {
	case "write":
		fmt.Fprintf(&p, "You are the run's writer: change the code in /work and commit on the checked-out branch%s as you go (small commits, clear messages). "+
			"Don't push, switch branches or open pull requests: the workflow's end does that. Everything must be committed before you report.\n\n", branch)
	default:
		p.WriteString("Read-only: read the code in /work, run commands and tests, but don't change, stage or commit any file there (another block writes). " +
			"Scratch files go in /tmp.\n\n")
	}
	p.WriteString("## The run's services\n\n")
	if x.st.Services != "" && !strings.EqualFold(x.st.Services, "none") {
		fmt.Fprintf(&p, "As %s left them:\n\n%s\n\n", x.st.SvcBy, x.st.Services)
	} else {
		p.WriteString("None reported yet.\n\n")
	}
	p.WriteString(wfServicesRule + "\n\n")
	p.WriteString("## Your report\n\nWhen you're done, call `switchboard_report` once, with:\n")
	var outs []string
	for _, o := range b.Outcomes {
		line := fmt.Sprintf("`%s` (%s)", o.ID, cmp.Or(o.Label, o.ID))
		switch o.Guard {
		case "tests_passed":
			line += ": only once your last check after your last change passed"
		case "outputs":
			line += ": only with every output filled"
		}
		outs = append(outs, line)
	}
	fmt.Fprintf(&p, "- `outcome`: one of %s.\n", strings.Join(outs, "; "))
	p.WriteString("- `headline`: one line, what you did or found.\n- `result`: your report in full.\n")
	if len(b.Outputs.Slots) > 0 {
		var ss []string
		for _, sl := range b.Outputs.Slots {
			req := ""
			if sl.Required {
				req = ", required"
			}
			ss = append(ss, fmt.Sprintf("`%s` (%s%s)", sl.ID, cmp.Or(sl.Label, sl.ID), req))
		}
		fmt.Fprintf(&p, "- `outputs`: an object with %s, each a string; later blocks read them.\n", strings.Join(ss, ", "))
	}
	p.WriteString("- `issues`: the problems the next pass must fix, when you send the work back.\n")
	p.WriteString("- `services`: only when you started, stopped or changed services: how you left them.\n")
	if len(b.DoD) > 0 {
		names := map[string]string{"headline": "a headline", "outputs": "every output filled", "tests_passed": "a check that passed after your last change",
			"committed": "everything committed"}
		var ds []string
		for _, d := range b.DoD {
			ds = append(ds, names[d])
		}
		fmt.Fprintf(&p, "\nSwitchboard refuses the report until it has %s.", strings.Join(ds, ", "))
	}
	p.WriteString(" Then end your turn: this chat stays as the pass's record.")
	return p.String()
}

// ---------- a block's guest ----------

// workflowGuest: t is a workflow block's chat.
func (e *Engine) workflowGuest(t *store.Thread) bool {
	return isConsult(t) && e.consultRec(t.ID).Initiator == workflowInitiator
}

// wfServicesRule: how blocks share what runs in the run's container (Docker, its volumes, the
// browser, the device stay between blocks: they're the run host's).
const wfServicesRule = "The run's blocks share one container, with its Docker (images, containers, volumes), browser and Android device: " +
	"what a block starts is there for the next. Before you start a stack, check the services above (`docker compose ps`, its health check) " +
	"and reuse it, with its data. You may stop it when that helps (to free memory for a test run, say) and start it again: keep data in " +
	"named volumes, stop with `docker compose stop` or `down` without `-v`, and start again with `up -d` and no new seed. Reset or re-seed " +
	"only when your task needs fresh data, and say why. When you started, stopped or changed services, say in your report's `services`: " +
	"the Compose project and file, the services and their URLs or ports, where the data lives (volumes) and how it was seeded, the " +
	"credentials (test ones, never real secrets), how to check it's healthy, and how to start it again on the same data."

// wfConflict: a refusal the API answers 409 (the state moved under the caller).
type wfConflict string

func (c wfConflict) Error() string      { return string(c) }
func (wfConflict) Is(target error) bool { return target == store.ErrConflict }

// workflowOn: tools consultOff withholds that a block keeps (it can tell the user on the feed).
var workflowOn = setOf("feed_post", "feed_dismiss")

// runWorking: t hosts a run that is working (not waiting on the user, not ended): its
// container, Docker, browser and device aren't idled under its blocks.
func (e *Engine) runWorking(t *store.Thread) bool {
	if t == nil || t.Role != "workflow" {
		return false
	}
	r, err := e.st.WorkflowRunByHost(t.ID)
	return err == nil && r.Status == "running"
}

// resourceChat: the chat whose container's Docker, browser and device t uses: a workflow
// block's is its run's (they live on for the run's next blocks); any other chat's is its own.
func (e *Engine) resourceChat(t *store.Thread) *store.Thread {
	if !e.workflowGuest(t) {
		return t
	}
	if h, err := e.hostOf(t); err == nil {
		return h
	}
	return t
}

// resourceRT is resourceChat with the runtime the tools act on.
func (e *Engine) resourceRT(t *store.Thread, rt *threadRT) (*store.Thread, *threadRT) {
	h := e.resourceChat(t)
	if h == t {
		return t, rt
	}
	return h, e.liveRuntime(h.ID)
}

// workflowBlockOf: the block t's pass runs (nil: t isn't a block's chat).
func (e *Engine) workflowBlockOf(t *store.Thread) *wfBlock {
	if !e.workflowGuest(t) {
		return nil
	}
	s, err := e.st.WorkflowStep(e.consultRec(t.ID).Step)
	if err != nil {
		return &wfBlock{}
	}
	r, err := e.st.WorkflowRun(s.RunID)
	if err != nil {
		return &wfBlock{}
	}
	raw, err := e.st.WorkflowAt(r.WorkflowID, r.Rev)
	if err != nil {
		return &wfBlock{}
	}
	g, err := parseGraph(raw)
	if err != nil || g.block(s.BlockID) == nil {
		return &wfBlock{}
	}
	return g.block(s.BlockID)
}

// wfReport: what a block reports.
type wfReport struct {
	Outcome  string            `json:"outcome"`
	Headline string            `json:"headline"`
	Result   string            `json:"result"`
	Outputs  map[string]string `json:"outputs"`
	Issues   []string          `json:"issues"`
	Services string            `json:"services"`
}

var wfReportTool = ToolDef{"report", "Report your pass to the workflow: its outcome picks where the run goes next. Switchboard checks it before it's taken (the outcome is one of yours, your outputs, your done checks) and says what's missing.",
	obj(map[string]any{
		"outcome":  str("One of your block's outcomes (your first message lists them)"),
		"headline": str("One line: what you did or found"),
		"result":   str("Your report in full: what you did, found and verified"),
		"outputs":  map[string]any{"type": "object", "description": "Your declared outputs, by id, each a string", "additionalProperties": map[string]any{"type": "string"}},
		"issues":   map[string]any{"type": "array", "description": "What the next pass must fix, when you send the work back", "items": map[string]any{"type": "string"}},
		"services": str("Only when you started, stopped or changed services the next blocks use (a Compose stack, a dev server, a database, a device): how you left them, as the run's services section describes. \"none\" when you took them all down"),
	}, "outcome", "headline", "result")}

// workflowReported: a block's report tool. Refusals are counted; past their cap the user is asked.
func (e *Engine) workflowReported(t *store.Thread, a map[string]any) (string, error) {
	rec := e.consultRec(t.ID)
	s, err := e.st.WorkflowStep(rec.Step)
	if err != nil {
		return "", errors.New("this block's step is gone")
	}
	b, _ := json.Marshal(a)
	var rp wfReport
	_ = json.Unmarshal(b, &rp)
	led := e.ledgerOf(t)
	passed := led.unverified() == "" && slices.ContainsFunc(led.Runs, func(r ledgerRun) bool { return r.verdict() == "pass" }) && !led.builtOnly()
	dirty := strings.TrimSpace(fmt.Sprint(a["workspace_changes"])) != "" && a["workspace_changes"] != nil
	return e.blockReported(s.RunID, s.ID, rp, wfChecks{passed: passed, dirty: dirty})
}

// wfChecks: what the runner and the ledger say of a pass. passed: its last check after its last
// change passed; dirty: it left changes uncommitted.
type wfChecks struct{ passed, dirty bool }

// blockReported takes a block's report (the guest's tool; tests call it directly).
func (e *Engine) blockReported(runID, stepID string, rp wfReport, chk wfChecks) (string, error) {
	var out string
	var refuse error
	err := e.withRun(runID, func(x *wfRun) error {
		s := x.step(stepID)
		if s == nil {
			return errors.New("this block's step is gone")
		}
		if s.Status != "running" {
			out = "This pass isn't waited on any more (" + cmp.Or(s.Note, s.Status) + "): nothing was taken. End your turn now."
			return nil
		}
		b := x.g.block(s.BlockID)
		rp.Outcome = strings.TrimSpace(rp.Outcome)
		o := b.outcome(rp.Outcome)
		if o == nil {
			x.st.Bad[s.ID]++
			why := fmt.Sprintf("outcome %q isn't one of this block's: %s", rp.Outcome, strings.Join(b.outcomeIDs(), ", "))
			if x.st.Bad[s.ID] >= wfOutcomeRefusals {
				out = "Your report was refused again (" + why + "): Switchboard asked the user what to do. End your turn now."
				return e.needsYou(x, s, "its report named no outcome it has, twice ("+why+")")
			}
			refuse = errors.New(why + ". Report again with one of them.")
			return nil
		}
		var missing []string
		need := func(what string) bool { return slices.Contains(b.DoD, what) || o.Guard == what }
		if (need("headline") || b.Outputs.Headline) && strings.TrimSpace(rp.Headline) == "" {
			missing = append(missing, "a headline")
		}
		for _, sl := range b.Outputs.Slots {
			if (sl.Required || need("outputs")) && strings.TrimSpace(rp.Outputs[sl.ID]) == "" {
				missing = append(missing, "output `"+sl.ID+"`")
			}
		}
		if need("tests_passed") && !chk.passed {
			missing = append(missing, "a check that passed after your last change (run the tests now and look at the result)")
		}
		if need("committed") && chk.dirty {
			missing = append(missing, "your changes committed (commit them, then report without uncommitted)")
		}
		if len(missing) > 0 {
			s.Refusals++
			_ = x.putStep(e, s)
			why := "missing " + strings.Join(missing, ", ")
			if s.Refusals >= wfDoDRefusals {
				out = "Your report was refused " + fmt.Sprint(s.Refusals) + " times (" + why + "): Switchboard asked the user what to do. End your turn now."
				return e.needsYou(x, s, fmt.Sprintf("its report was refused %d times: %s", s.Refusals, why))
			}
			refuse = fmt.Errorf("not taken yet: %s. Fix that, then report again", why)
			return nil
		}
		if rp.Outputs == nil {
			rp.Outputs = map[string]string{}
		}
		if rp.Issues == nil {
			rp.Issues = []string{}
		}
		outs, _ := json.Marshal(rp.Outputs)
		iss, _ := json.Marshal(rp.Issues)
		s.Status, s.Outcome, s.Headline, s.Summary, s.Outputs, s.Issues, s.Ended = "done", o.ID, clip(strings.TrimSpace(rp.Headline), 300), rp.Result, outs, iss, time.Now().UnixMilli()
		if err := x.putStep(e, s); err != nil {
			return err
		}
		if x.st.Writer == s.ID {
			x.st.Writer = ""
		}
		delete(x.st.Bad, s.ID)
		delete(x.st.Nudges, s.ID)
		if sv := strings.TrimSpace(rp.Services); sv != "" {
			x.st.Services, x.st.SvcBy = clip(sv, 4000), fmt.Sprintf("%s, pass %d", x.g.block(s.BlockID).Title, s.Pass)
		}
		out = "Taken: the run goes on from your outcome `" + o.ID + "`. You're done: end your turn now, without another message."
		if err := e.fire(x, s); err != nil {
			return err
		}
		return e.launchWaiting(x)
	})
	if err != nil {
		return "", err
	}
	if refuse != nil {
		return "", refuse
	}
	return out, nil
}

// workflowTurnEnded: a block's turn ended. Reported: its chat ends. Without a report: it's
// asked again (twice), then the user is.
func (e *Engine) workflowTurnEnded(c *store.Thread, stopReason string) {
	rec := e.consultRec(c.ID)
	s, err := e.st.WorkflowStep(rec.Step)
	if err != nil || s.Status != "running" {
		e.goBG(func() { e.endConsult(c.ID, outcomeFinished, "") })
		return
	}
	e.goBG(func() {
		_ = e.withRun(s.RunID, func(x *wfRun) error {
			s := x.step(rec.Step)
			if s == nil || s.Status != "running" {
				return nil
			}
			if stopReason == "error" || stopReason == "refusal" {
				return e.needsYou(x, s, "its turn ended in an error (the model or the runner failed): see its chat")
			}
			x.st.Nudges[s.ID]++
			if x.st.Nudges[s.ID] > wfNudges {
				return e.needsYou(x, s, "its turn ended without a report, three times")
			}
			body := "[Switchboard] Your turn ended without your report. Finish the work if anything is left, then call switchboard_report (outcome, headline, result, outputs): the run waits for it."
			if err := e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: "system", Kind: store.NoteMail, Body: body}); err == nil {
				e.wake(c.ID)
			}
			return nil
		})
	})
}

// workflowGuestEnded: a block's chat ended (finishEnd). One still running ended before it
// reported (the user's End, its runner gone): the user is asked.
func (e *Engine) workflowGuestEnded(rec consultRecord, why string) {
	s, err := e.st.WorkflowStep(rec.Step)
	if err != nil || s.Status != "running" {
		return
	}
	_ = e.withRun(s.RunID, func(x *wfRun) error {
		s := x.step(rec.Step)
		if s == nil || s.Status != "running" {
			return nil
		}
		return e.needsYou(x, s, "its chat ended before it reported"+cmp.Or(": "+why, ""))
	})
}

// ---------- the user's part ----------

// AnswerWorkflowQuestion: the user's answer (an option's id) to a run's question, with a note.
func (e *Engine) AnswerWorkflowQuestion(qid, answer, note, by string) error {
	q, err := e.st.WorkflowQuestion(qid)
	if err != nil {
		return err
	}
	var opts []wfOption
	_ = json.Unmarshal(q.Options, &opts)
	if !slices.ContainsFunc(opts, func(o wfOption) bool { return o.ID == answer }) {
		return fmt.Errorf("answer one of: %s", strings.Join(optionIDs(opts), ", "))
	}
	return e.withRun(q.RunID, func(x *wfRun) error {
		if terminalRun(x.run.Status) {
			return wfConflict("the run has ended")
		}
		ok, err := e.st.AnswerWorkflowQuestion(qid, answer, note, cmp.Or(by, "user"))
		if err != nil {
			return err
		}
		if !ok {
			return wfConflict("that question was answered already, or is out of date")
		}
		if nq, err := e.st.WorkflowQuestion(qid); err == nil {
			e.Emit(x.run.ProjectID, x.run.HostThread, "workflow_question", nq, false)
		}
		if i := slices.IndexFunc(opts, func(o wfOption) bool { return o.ID == answer }); i >= 0 {
			e.settleCards(x, q, optionLabels(opts)[i])
		}
		what := x.st.Asks[qid]
		delete(x.st.Asks, qid)
		s := x.step(q.StepID)
		if s == nil {
			return nil
		}
		switch {
		case q.Kind == "gate":
			s.Status, s.Outcome, s.Note, s.Ended = "done", answer, strings.TrimSpace(note), time.Now().UnixMilli()
			if err := x.putStep(e, s); err != nil {
				return err
			}
			if err := e.fire(x, s); err != nil {
				return err
			}
			return e.launchWaiting(x)
		case answer == "stop":
			return e.stopRun(x, "cancelled", "stopped by "+cmp.Or(by, "the user"))
		case what.What == "loop":
			x.st.Extra[what.Edge]++
			for _, ed := range x.g.Edges {
				if ed.ID == what.Edge {
					if strings.TrimSpace(note) != "" {
						s.Note = strings.TrimSpace(note)
						_ = x.putStep(e, s)
					}
					if err := e.loopBack(x, ed, s); err != nil {
						return err
					}
				}
			}
			return e.launchWaiting(x)
		case what.What == "retry":
			if s.Status == "needs_you" {
				s.Status, s.Ended = "failed", time.Now().UnixMilli()
				_ = x.putStep(e, s)
			}
			if x.st.Writer == s.ID {
				x.st.Writer = ""
			}
			fb := "The last pass stopped: " + s.Note
			if strings.TrimSpace(note) != "" {
				fb += "\n\nThe user's note: " + strings.TrimSpace(note)
			}
			x.st.Feedback[s.BlockID] = fb
			ns := &store.WorkflowStep{RunID: x.run.ID, BlockID: s.BlockID, Generation: x.st.Gen, Pass: x.passes(s.BlockID) + 1, Status: "waiting"}
			if err := x.putStep(e, ns); err != nil {
				return err
			}
			if old := s.ThreadID; old != "" {
				x.after = append(x.after, func() { e.endWorkflowGuest(old, outcomeCancelled, "the user ran the block again") })
			}
			return e.launchWaiting(x)
		}
		return nil
	})
}

// optionLabels: the options as an inbox card shows them, one line each; a label two options
// share gets its id.
func optionLabels(opts []wfOption) []string {
	ls := make([]string, len(opts))
	n := map[string]int{}
	for i, o := range opts {
		ls[i] = cmp.Or(oneLine(o.Label, 80), o.ID)
		n[ls[i]]++
	}
	for i, o := range opts {
		if n[ls[i]] > 1 {
			ls[i] = oneLine(ls[i], 60) + " (" + o.ID + ")"
		}
	}
	return ls
}

func optionIDs(opts []wfOption) []string {
	ids := make([]string, len(opts))
	for i, o := range opts {
		ids[i] = o.ID
	}
	return ids
}

// CancelWorkflowRun stops a run: its blocks' chats end, its questions are outdated.
func (e *Engine) CancelWorkflowRun(id, by string) error {
	return e.withRun(id, func(x *wfRun) error {
		if terminalRun(x.run.Status) {
			return nil
		}
		return e.stopRun(x, "cancelled", "stopped by "+cmp.Or(by, "the user"))
	})
}

// outdateAll: the run is over: no question of it waits any more (a loop's cap asked on a done step too).
func (e *Engine) outdateAll(x *wfRun) {
	if qs, err := e.st.WorkflowQuestions(x.run.ID, true); err == nil {
		for i := range qs {
			e.outdate(x, &qs[i])
		}
	}
	x.st.Asks = map[string]wfAsk{}
}

func (e *Engine) stopRun(x *wfRun, status, why string) error {
	e.cancelRunning(x, func(store.WorkflowStep) bool { return true }, why)
	e.outdateAll(x)
	x.st.Writer = ""
	x.run.Status, x.run.Error, x.run.Ended = status, why, time.Now().UnixMilli()
	x.event(e, status, map[string]any{"why": why})
	runID := x.run.ID
	x.after = append(x.after, func() { e.tellStarter(runID) })
	return nil
}

// ---------- the end ----------

// runEnd does an end block's actions (each once: the outbox), then ends the run.
func (e *Engine) runEnd(runID, stepID string) {
	x, err := e.loadRun(runID)
	if err != nil {
		return
	}
	s := x.step(stepID)
	if s == nil {
		return
	}
	b := x.g.block(s.BlockID)
	report := e.runReport(x)
	var notes []string
	if slices.Contains(b.Actions, "pr") && x.host != nil {
		notes = append(notes, e.endPRs(x, report)...)
	}
	_ = e.withRun(runID, func(x *wfRun) error {
		s := x.step(stepID)
		if s == nil || s.Status != "running" {
			return nil
		}
		s.Status, s.Outcome, s.Ended = "done", "done", time.Now().UnixMilli()
		s.Headline = "The run is done"
		if len(notes) > 0 {
			s.Headline = strings.Join(notes, "; ")
		}
		s.Summary = report
		if err := x.putStep(e, s); err != nil {
			return err
		}
		x.run.Status, x.run.Ended = "done", time.Now().UnixMilli()
		x.event(e, "done", map[string]any{"report": report, "notes": notes})
		x.after = append(x.after, func() { e.tellStarter(runID) })
		return nil
	})
}

// endPRs opens the run's draft pull requests: one per repository its branch changed.
func (e *Engine) endPRs(x *wfRun, report string) []string {
	if e.wfSeam != nil {
		return []string{"pull request: (tests)"}
	}
	p, err := e.st.Project(x.run.ProjectID)
	if err != nil {
		return nil
	}
	var notes []string
	title := clip(stateLine(x.run.Task, 68), 68)
	for _, r := range ProjectRepos(p) {
		if len(x.host.Repos) > 0 && !slices.Contains(x.host.Repos, r.Name) || r.Conn == "" {
			continue
		}
		key := "end:pr:" + r.Name
		if e.st.WorkflowActionDone(x.run.ID, key) {
			continue
		}
		ctx, cancel := context.WithTimeout(e.bgCtx, 3*time.Minute)
		res, err := e.OpenPR(ctx, x.host, r.Name, title, report, "", "", true)
		cancel()
		if err != nil {
			if strings.Contains(err.Error(), "no commits") || strings.Contains(err.Error(), "nothing to") {
				continue
			}
			notes = append(notes, r.Name+": no pull request ("+clip(err.Error(), 160)+")")
			continue
		}
		_, _ = e.st.WorkflowEvent(x.run.ID, "pr", key, map[string]any{"repo": r.Name, "number": res.Number, "url": res.URL})
		notes = append(notes, fmt.Sprintf("%s #%d: %s", r.Name, res.Number, res.URL))
	}
	return notes
}

// runReport: the run's account, block by block (its latest passes).
func (e *Engine) runReport(x *wfRun) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Summary\n\nWorkflow %q on: %s\n\n## Blocks\n\n", x.name, stateLine(x.run.Task, 200))
	for _, bl := range x.g.Blocks {
		if bl.Kind != blockAgent && bl.Kind != blockGate {
			continue
		}
		s := x.latest(bl.ID)
		if s == nil {
			continue
		}
		line := cmp.Or(s.Headline, s.Note, s.Outcome)
		fmt.Fprintf(&b, "- **%s** (pass %d, %s): %s\n", bl.Title, s.Pass, s.Outcome, line)
	}
	loops := 0
	for _, n := range x.st.Loops {
		loops += n
	}
	if loops > 0 {
		fmt.Fprintf(&b, "\nThe work went back %d time(s) before it held.\n", loops)
	}
	return b.String()
}

// tellStarter: the chat that started the run hears how it ended.
func (e *Engine) tellStarter(runID string) {
	r, err := e.st.WorkflowRun(runID)
	if err != nil || r.Starter == "" {
		return
	}
	body := fmt.Sprintf("[Switchboard] The workflow run %s (%q) ended: %s.", r.ID, r.Name, r.Status)
	if r.Error != "" {
		body += " " + r.Error
	}
	if steps, err := e.st.WorkflowSteps(runID); err == nil {
		for i := len(steps) - 1; i >= 0; i-- {
			if steps[i].Summary != "" && steps[i].Status == "done" {
				body += "\n\n" + steps[i].Summary
				break
			}
		}
	}
	if err := e.st.PutMail(&store.Mail{ThreadID: r.Starter, FromThread: "system", Kind: store.NoteMail, Body: body}); err == nil {
		e.wake(r.Starter)
	}
}

// restoreWorkflowRuns: after a restart, a step whose chat is gone waits on the user.
func (e *Engine) restoreWorkflowRuns() {
	runs, err := e.st.WorkflowRuns(nil, []string{"running", "needs_you"}, 500)
	if err != nil {
		return
	}
	for _, r := range runs {
		_ = e.withRun(r.ID, func(x *wfRun) error {
			for i := range x.steps {
				s := &x.steps[i]
				if s.Status != "running" {
					continue
				}
				b := x.g.block(s.BlockID)
				if b.Kind == blockEnd {
					runID, stepID := x.run.ID, s.ID
					x.after = append(x.after, func() { e.runEnd(runID, stepID) })
					continue
				}
				if s.ThreadID == "" {
					continue
				}
				if c, err := e.st.Thread(s.ThreadID); err != nil || c.Consult == consultEnded {
					if err := e.needsYou(x, s, "Switchboard restarted after its chat ended"); err != nil {
						return err
					}
				}
			}
			return e.launchWaiting(x)
		})
	}
}
