package core

import (
	"archive/zip"
	"encoding/json"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
	"github.com/Sh1d0w/switchboard-core/internal/trajectory"
)

// The training export: the chats as trajectories (internal/trajectory), one file for every model.
// Built from the stored events alone, so what they leave out is a gap the row names, never a
// guess. docs/site/reference/training-export.md has the format and the rules below.
//
// A row is a stretch of turns in one context of the model. A turn is taken only when all its
// stored input can be placed; any other is skipped and ends the row, and the next row says its
// history is missing. A turn that didn't complete ends its row too, and stays in it.

type TrainingOptions struct {
	Enabled          bool     `json:"enabled"`
	EvalFrac         float64  `json:"eval_frac"`
	Seed             int64    `json:"seed"`
	IncludeInternal  bool     `json:"include_internal"`
	IncludeReasoning bool     `json:"include_reasoning"`
	IncludeModels    []string `json:"include_models,omitempty"` // nil: all models
	ExcludeModels    []string `json:"exclude_models,omitempty"`
}

func DefaultTrainingOptions() TrainingOptions {
	return TrainingOptions{Enabled: true, EvalFrac: 0.1, Seed: 42}
}

// TrainingStats is training/stats.json: what was read, why it was left out, and what stayed.
type TrainingStats struct {
	Schema        string          `json:"schema"`
	Version       int             `json:"version"`
	Conversations int             `json:"conversations"`
	Events        int             `json:"events"`
	EventCensus   map[string]int  `json:"event_census"`
	TurnsSeen     int             `json:"turns_seen"`
	TurnsSkipped  map[string]int  `json:"turns_skipped"` // reason -> turns
	RowsBuilt     int             `json:"rows_built"`
	RowsDropped   map[string]int  `json:"rows_dropped"` // reason -> rows
	Rows          int             `json:"rows"`
	Turns         int             `json:"turns"`
	Completed     int             `json:"completed_rows"`
	Families      int             `json:"families"`
	LargestFamily int             `json:"largest_family_rows"`
	Fidelity      map[string]int  `json:"fidelity"`      // level -> rows
	TurnFidelity  map[string]int  `json:"turn_fidelity"` // level -> turns, by their own gaps
	Gaps          map[string]int  `json:"gaps"`          // gap -> rows
	ToolCalls     TrainingCalls   `json:"tool_calls"`
	ByModel       map[string]int  `json:"by_model"`
	ByProject     map[string]int  `json:"by_project"`
	TokensHist    map[string]int  `json:"tokens_hist"`
	TokenEstimate string          `json:"token_estimate"`
	Options       TrainingOptions `json:"options"`
}

type TrainingCalls struct {
	Total         int `json:"total"`
	WithName      int `json:"with_name"`
	WithArguments int `json:"with_arguments"`
	WithBoth      int `json:"with_both"`
}

func newTrainingStats(opts TrainingOptions) *TrainingStats {
	opts.IncludeModels, opts.ExcludeModels = cleanModelIDs(opts.IncludeModels), cleanModelIDs(opts.ExcludeModels)
	return &TrainingStats{Schema: trajectory.Schema, Version: trajectory.Version,
		EventCensus: map[string]int{}, TurnsSkipped: map[string]int{}, RowsDropped: map[string]int{},
		Fidelity: map[string]int{}, TurnFidelity: map[string]int{}, Gaps: map[string]int{}, ByModel: map[string]int{}, ByProject: map[string]int{},
		TokensHist: map[string]int{}, TokenEstimate: "ceil(runes/4)", Options: opts}
}

// keep counts a row that stays.
func (s *TrainingStats) keep(t *trajectory.Trajectory, project string) {
	s.Rows++
	s.Turns += len(t.Turns)
	if t.Outcome.Completed {
		s.Completed++
	}
	s.Fidelity[t.Fidelity.Level]++
	for _, g := range t.Fidelity.Gaps {
		s.Gaps[string(g)]++
	}
	for _, turn := range t.Turns {
		level := trajectory.Partial // (every stored row lacks its system prompt)
		if slices.ContainsFunc(turn.Gaps, trajectory.Gap.Target) {
			level = trajectory.Degraded
		}
		s.TurnFidelity[level]++
	}
	runes := 0
	for _, m := range t.Messages {
		runes += len([]rune(m.Content)) + len([]rune(m.Reasoning))
		for _, c := range m.ToolCalls {
			known := c.Arguments != nil && string(c.Arguments) != "null"
			s.ToolCalls.Total++
			if c.Name != "" {
				s.ToolCalls.WithName++
			}
			if known {
				s.ToolCalls.WithArguments++
				runes += len([]rune(string(c.Arguments)))
			}
			if known && c.Name != "" {
				s.ToolCalls.WithBoth++
			}
		}
	}
	s.ByModel[t.Model]++
	s.ByProject[project]++
	s.TokensHist[tokenHist(int(math.Ceil(float64(runes)/4)))]++
}

func tokenHist(t int) string {
	from := 0
	for _, to := range []int{500, 1000, 2000, 4000, 8000, 16000, 32000, 64000, 128000} {
		if t <= to {
			return strconv.Itoa(from) + "-" + strconv.Itoa(to)
		}
		from = to + 1
	}
	return "128001+"
}

var reProviderModel = regexp.MustCompile(`^pv_[0-9a-f]{10}/`) // Model.ID is provider_id + "/" + name

// cleanModelID drops the internal provider id (pv_<hex>/) from a model id.
func cleanModelID(s string) string { return reProviderModel.ReplaceAllString(s, "") }

func cleanModelIDs(xs []string) []string {
	var out []string
	for _, x := range xs {
		out = append(out, cleanModelID(x))
	}
	return out
}

func (o TrainingOptions) takesModel(model string) bool {
	return (o.IncludeModels == nil || slices.Contains(cleanModelIDs(o.IncludeModels), model)) &&
		!slices.Contains(cleanModelIDs(o.ExcludeModels), model)
}

// ---- from events to rows ----

type trainingRow struct {
	t        trajectory.Trajectory
	links    []string
	gaps     []trajectory.Gap // the row's own
	calls    int
	pulls    []string
	consults []string
}

type trainingPrompt struct {
	id     int64
	text   string
	origin string
	skip   string // why a turn with it is skipped ("": it isn't)
}

// trainingEvent is what's read of the events' payloads.
type trainingEvent struct {
	Text        string            `json:"text"`
	To          string            `json:"to"`
	From        string            `json:"from"`
	Effort      *string           `json:"effort"`
	Attachments []json.RawMessage `json:"attachments"`
	Files       []json.RawMessage `json:"files"`
	Review      json.RawMessage   `json:"review"`
	ReplyTo     json.RawMessage   `json:"reply_to"`
	Compact     bool              `json:"compact"`
	MailIDs     []int64           `json:"mail_ids"`
	Queued      []int64           `json:"queued"`
	StopReason  string            `json:"stop_reason"`
	State       string            `json:"state"`
	Kind        string            `json:"kind"`

	ID       string `json:"id"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	Input    string `json:"input"`
	Output   string `json:"output"`
	Exit     *int   `json:"exit"`
	TimedOut bool   `json:"timed_out"`

	Child            string `json:"child"`
	Stage            string `json:"stage"`
	Verdict          string `json:"verdict"`
	Repo             string `json:"repo"`
	Number           int    `json:"number"`
	Draft            bool   `json:"draft"`
	Checks           string `json:"checks"`
	Conflict         bool   `json:"conflict"`
	ChangesRequested bool   `json:"changes_requested"`
}

// trainingTypes are the events read.
var trainingTypes = setOf("user_message", "agent_message", "handoff", "effort", "thread", "run_started", "run_finished",
	"assistant_text", "reasoning", "tool_call", "context_compacted", "context_cleared", "context_refreshed", "runner", "error", "rate_limited",
	"consult", "pull_request", "pr_status")

type trainingBuilder struct {
	entry ExportEntry
	root  string // the chat its tree of agents starts from
	opts  TrainingOptions
	st    *TrainingStats

	rows          []*trainingRow
	open          bool // the last row takes more turns
	model, effort string
	context       string // how the context the next row starts in began
	prompts       []trainingPrompt
	unplaced      bool // a message waited during a turn: nothing stored says whether that turn got it or the next
	seenCalls     map[string]bool

	inRun, compact   bool
	skip             string // why the turn in progress is skipped
	runID, runTS     int64
	promptID         int64 // the turn's first
	turn             trajectory.Turn
	msgs             []trajectory.Message
	texts, reasoning []string
	apart            bool // text or reasoning stands between the last call and the next one
	errors           map[string]int
	toolFailures     int
	cmdFailures      int
	cmdTimeouts      int
	turnPulls        []string
	turnConsults     []string

	last   *trainingRow // the last turn's (nil: it was skipped)
	pulls  map[string]trajectory.PullRequest
	stages map[string]trajectory.Stage
}

// trainingRows builds one chat's rows from its events, in id order.
func trainingRows(evs []store.Event, entry ExportEntry, root string, opts TrainingOptions, st *TrainingStats) []*trainingRow {
	b := &trainingBuilder{entry: entry, root: root, opts: opts, st: st, context: "chat_start",
		model: cleanModelID(entry.ModelID), effort: entry.Effort, seenCalls: map[string]bool{},
		pulls: map[string]trajectory.PullRequest{}, stages: map[string]trajectory.Stage{}}
	st.Conversations++
	st.Events += len(evs)
	payloads := make([]trainingEvent, len(evs))
	for i, ev := range evs {
		st.EventCensus[ev.Type]++
		if trainingTypes[ev.Type] {
			_ = json.Unmarshal(ev.Payload, &payloads[i]) // (a field of another type is left out, the rest is read)
		}
	}
	b.startWith(evs, payloads)
	for i, ev := range evs {
		if trainingTypes[ev.Type] {
			b.event(ev, payloads[i])
		}
	}
	if b.inRun {
		b.skipTurn("run_unfinished")
	}
	for _, r := range b.rows {
		b.finish(r)
	}
	return b.rows
}

// startWith finds the model and effort the chat began with: its record has the last ones.
func (b *trainingBuilder) startWith(evs []store.Event, payloads []trainingEvent) {
	model, effort := false, false
	for i, ev := range evs {
		p := payloads[i]
		switch ev.Type {
		case "handoff":
			if !model && p.From != "" {
				b.model, model = cleanModelID(p.From), true
			}
		case "effort":
			if !effort {
				b.effort, effort = p.From, true
			}
		case "thread":
			if !effort && p.Effort != nil {
				b.effort, effort = *p.Effort, true
			}
		}
	}
}

func (b *trainingBuilder) event(ev store.Event, p trainingEvent) {
	switch ev.Type {
	case "user_message", "agent_message":
		b.prompt(ev, p)
	case "handoff":
		if p.To == "" {
			return
		}
		b.model = cleanModelID(p.To)
		b.newContext("handoff", "model_changed")
	case "effort":
		b.effort = p.To
	case "thread":
		if p.Effort != nil {
			b.effort = *p.Effort
		}
	case "context_compacted":
		b.newContext("compacted", "compacted")
	case "context_cleared":
		b.newContext("cleared", "context_cleared")
	case "context_refreshed":
		b.newContext("refreshed", "context_refreshed")
	case "runner":
		if p.State == "fresh_session" {
			b.newContext("fresh_session", "fresh_session")
		}
	case "run_started":
		b.start(ev, p)
	case "run_finished":
		b.end(p)
	case "pull_request", "pr_status":
		b.pull(ev, p)
	case "consult":
		b.consult(p)
	}
	if !b.inRun {
		return
	}
	switch ev.Type {
	case "assistant_text":
		if strings.TrimSpace(p.Text) != "" {
			b.texts, b.apart = append(b.texts, p.Text), true
		}
	case "reasoning":
		if strings.TrimSpace(p.Text) != "" {
			b.reasoning, b.apart = append(b.reasoning, p.Text), true
		}
	case "tool_call":
		b.call(p)
	case "error", "rate_limited":
		kind := p.Kind
		if ev.Type == "rate_limited" || !errorKind.MatchString(kind) {
			kind = ev.Type
		}
		b.errors[kind]++
	}
}

var errorKind = regexp.MustCompile(`^[a-z][a-z_-]{0,40}$`)

func (b *trainingBuilder) prompt(ev store.Event, p trainingEvent) {
	pr := trainingPrompt{id: ev.ID, text: p.Text, origin: "user"}
	if ev.Type == "agent_message" {
		if p.To != "" && p.To != b.entry.ID { // (stored on both chats: this is the sender's copy)
			return
		}
		pr.origin = "agent"
		if !b.opts.IncludeInternal {
			pr.skip = "internal_excluded"
		}
	}
	switch {
	case len(p.Attachments) > 0 || len(p.Files) > 0:
		pr.skip = "attachments"
	case len(p.Review) > 0 || len(p.ReplyTo) > 0: // (the comments came to the model in a text of their own)
		pr.skip = "review_comments"
	case strings.TrimSpace(p.Text) == "" && pr.skip == "":
		pr.skip = "empty_prompt"
	}
	if b.inRun && !b.compact {
		b.skip, b.unplaced = "message_mid_turn", true
		return
	}
	b.prompts = append(b.prompts, pr)
}

func (b *trainingBuilder) start(ev store.Event, p trainingEvent) {
	if b.inRun {
		b.skipTurn("run_unfinished")
	}
	b.inRun, b.compact, b.skip = true, p.Compact, ""
	b.runID, b.runTS = ev.ID, ev.TS
	b.turn, b.msgs, b.texts, b.reasoning, b.apart = trajectory.Turn{}, nil, nil, nil, true
	b.errors, b.toolFailures, b.cmdFailures, b.cmdTimeouts = map[string]int{}, 0, 0, 0
	b.turnPulls, b.turnConsults, b.last = nil, nil, nil
	if b.compact {
		return
	}
	b.st.TurnsSeen++
	given := slices.DeleteFunc(b.prompts, func(x trainingPrompt) bool { return slices.Contains(p.Queued, x.id) })
	b.prompts = nil
	maybeMore := b.unplaced
	b.unplaced = len(p.Queued) > 0
	if b.unplaced {
		b.skip = "message_mid_turn"
	}
	var texts []string
	origin := "agent"
	for _, x := range given {
		if x.skip != "" && b.skip == "" {
			b.skip = x.skip
		}
		if x.origin == "user" {
			origin = "user"
		}
		texts = append(texts, x.text)
	}
	// (several are handed over as one text, joined like this)
	b.msgs = []trajectory.Message{{Role: "user", Origin: origin, Content: strings.Join(texts, "\n\n---\n\n")}}
	switch {
	case b.skip != "":
	case maybeMore && len(p.MailIDs) != len(given):
		b.skip = "prompt_unplaced"
	case len(given) == 0:
		b.skip = "no_stored_prompt"
	case p.MailIDs != nil && len(p.MailIDs) != len(given):
		b.skip = "input_not_stored"
	}
	if len(given) > 0 {
		b.promptID = given[0].id
	}
}

var diffOnly = regexp.MustCompile(`(?m)^diff \S+$`)

func (b *trainingBuilder) call(p trainingEvent) {
	if p.ID != "" {
		if b.seenCalls[p.ID] { // (history sent again)
			return
		}
		b.seenCalls[p.ID] = true
	}
	c := trajectory.ToolCall{Name: storedToolName(p.Title, p.Kind), Kind: p.Kind}
	if !toolKinds[c.Kind] {
		c.Kind = "other"
	}
	if c.Name == "" {
		b.gap(trajectory.ToolNameUnknown)
	}
	if _, err := trajectory.ParseObject([]byte(p.Input)); err == nil {
		c.Arguments = json.RawMessage(p.Input)
	} else {
		b.gap(trajectory.ArgumentsUnavailable)
	}
	if !b.apart {
		b.gap(trajectory.CallGroupingUnknown)
	}
	if cutMark.MatchString(p.Output) || c.Kind == "edit" && diffOnly.MatchString(p.Output) {
		b.gap(trajectory.ToolOutputIncomplete)
	}
	failed := p.Status == "failed"
	if failed {
		b.toolFailures++
	}
	switch {
	case p.TimedOut:
		b.cmdTimeouts++
	case p.Exit != nil && *p.Exit != 0:
		b.cmdFailures++
	}
	b.say(c)
	b.msgs = append(b.msgs, trajectory.Message{Role: "tool", Content: p.Output, IsError: failed})
	b.apart = false
}

// say adds the assistant's message: what it wrote since the last one, and its call.
func (b *trainingBuilder) say(calls ...trajectory.ToolCall) {
	m := trajectory.Message{Role: "assistant", Content: strings.Join(b.texts, "\n\n"), ToolCalls: calls}
	if b.opts.IncludeReasoning {
		m.Reasoning = strings.Join(b.reasoning, "\n\n")
	} else if len(b.reasoning) > 0 {
		b.gap(trajectory.ReasoningOmitted)
	}
	b.msgs = append(b.msgs, m)
	b.texts, b.reasoning = nil, nil
}

func (b *trainingBuilder) gap(g trajectory.Gap) {
	b.turn.Gaps = trajectory.SortGaps(append(b.turn.Gaps, g))
}

func (b *trainingBuilder) end(p trainingEvent) {
	if !b.inRun {
		return
	}
	if b.compact || p.Compact {
		b.inRun = false
		b.newContext("compacted", "")
		return
	}
	b.turn.StopReason = p.StopReason
	if !errorKind.MatchString(p.StopReason) {
		b.turn.StopReason = "unknown"
	}
	answer := strings.Join(b.texts, "\n\n")
	switch {
	case b.skip != "":
	case b.turn.Completed() && isToolCallJSON(answer):
		b.skip = "tool_call_as_text"
	case answer != "":
		b.say()
	case b.msgs[len(b.msgs)-1].Role == "user":
		b.skip = "no_output"
	case b.turn.Completed():
		b.gap(trajectory.FinalAnswerMissing)
	}
	if b.skip != "" {
		b.skipTurn(b.skip)
		return
	}
	b.inRun = false
	r := b.row()
	b.turn.First = len(r.t.Messages)
	for _, m := range b.msgs {
		if len(m.ToolCalls) > 0 {
			r.calls++
			m.ToolCalls[0].ID = "call_" + strconv.Itoa(r.calls)
		}
		if m.Role == "tool" {
			m.ToolCallID = "call_" + strconv.Itoa(r.calls)
		}
		r.t.Messages = append(r.t.Messages, m)
	}
	b.turn.End = len(r.t.Messages)
	r.t.Turns = append(r.t.Turns, b.turn)
	o := &r.t.Outcome
	o.Completed, o.StopReason = b.turn.Completed(), b.turn.StopReason
	for k, n := range b.errors {
		if o.Errors == nil {
			o.Errors = map[string]int{}
		}
		o.Errors[k] += n
	}
	o.ToolFailures += b.toolFailures
	o.CommandFailures += b.cmdFailures
	o.CommandTimeouts += b.cmdTimeouts
	r.pulls, r.consults, b.last = append(r.pulls, b.turnPulls...), append(r.consults, b.turnConsults...), r
	if !b.turn.Completed() {
		b.newContext("after_incomplete_turn", "")
	}
}

// row is the open row, or a new one that starts with the turn in progress.
func (b *trainingBuilder) row() *trainingRow {
	if b.open {
		r := b.rows[len(b.rows)-1]
		if r.t.Effort != b.effort {
			r.gaps = append(r.gaps, trajectory.EffortChanged)
		}
		return r
	}
	first, run := strconv.FormatInt(b.promptID, 10), strconv.FormatInt(b.runID, 10)
	r := &trainingRow{links: []string{"chat:" + b.root, "chat:" + b.entry.ID},
		gaps: []trajectory.Gap{trajectory.SystemPromptMissing, trajectory.ToolSchemasMissing, trajectory.InjectedContextMissing}}
	if b.context != "chat_start" && b.context != "cleared" {
		r.gaps = append(r.gaps, trajectory.HistoryMissing)
	}
	r.t = trajectory.Trajectory{Schema: trajectory.Schema, Version: trajectory.Version,
		TaskID: trajectory.ID("task", b.entry.ID, first), AttemptID: trajectory.ID("attempt", b.entry.ID, first, run),
		Model: b.model, Effort: b.effort,
		Provenance: trajectory.Provenance{Source: "switchboard_chat", Conversation: trajectory.ID("chat", b.entry.ID),
			Project: trajectory.ID("project", b.entry.ProjectID), Day: time.UnixMilli(b.runTS).UTC().Format("2006-01-02"), ContextStart: b.context}}
	if b.entry.ParentID != "" {
		r.t.Provenance.Parent = trajectory.ID("chat", b.entry.ParentID)
	}
	b.rows, b.open = append(b.rows, r), true
	return r
}

// newContext ends the row: the model's context isn't the one before plus what follows. A turn in
// progress is skipped for the reason given: part of it was in either.
func (b *trainingBuilder) newContext(context, reason string) {
	if b.inRun && !b.compact {
		b.skip = reason
	}
	b.open, b.context = false, context
}

func (b *trainingBuilder) skipTurn(reason string) {
	b.inRun = false
	if b.compact {
		b.newContext("compacted", "")
		return
	}
	b.st.TurnsSkipped[reason]++
	if b.context == "chat_start" || b.context == "cleared" || b.open {
		b.newContext("after_skipped_turn", "")
	}
}

func (b *trainingBuilder) pull(ev store.Event, p trainingEvent) {
	if p.Number == 0 {
		return
	}
	key := p.Repo + "#" + strconv.Itoa(p.Number)
	if ev.Type == "pull_request" {
		if p.From != "" { // (an agent's request, told to its coordinator)
			return
		}
		if b.inRun {
			b.turnPulls = append(b.turnPulls, key)
		} else if b.last != nil {
			b.last.pulls = append(b.last.pulls, key)
		}
		return
	}
	word := func(s string, of ...string) string {
		if slices.Contains(of, s) {
			return s
		}
		return "unknown"
	}
	b.pulls[key] = trajectory.PullRequest{State: word(p.State, "open", "merged", "closed"), Checks: word(p.Checks, "passing", "failing", "pending", "none"),
		Draft: p.Draft, Conflict: p.Conflict, ChangesRequested: p.ChangesRequested}
}

func (b *trainingBuilder) consult(p trainingEvent) {
	if p.Child == "" || !isStageRole(p.Stage) {
		return
	}
	s, known := b.stages[p.Child]
	if !known {
		s = trajectory.Stage{Stage: p.Stage, Verdict: "none"}
		if b.inRun {
			b.turnConsults = append(b.turnConsults, p.Child)
		} else if b.last != nil {
			b.last.consults = append(b.last.consults, p.Child)
		}
	}
	if p.Verdict == "pass" || p.Verdict == "fail" {
		s.Verdict = p.Verdict
	}
	b.stages[p.Child] = s
}

// finish gives a row the last word on its requests and stages, and its gaps.
func (b *trainingBuilder) finish(r *trainingRow) {
	slices.Sort(r.pulls)
	for _, key := range slices.Compact(r.pulls) {
		_, number, _ := strings.Cut(key, "#")
		r.links = append(r.links, trajectory.IssueLink(r.t.Provenance.Project, number))
		pr, ok := b.pulls[key]
		if !ok {
			pr = trajectory.PullRequest{State: "unknown", Checks: "unknown"}
		}
		pr.ID = trajectory.ID("pull", b.entry.ProjectID, key)
		r.t.Outcome.PullRequests = append(r.t.Outcome.PullRequests, pr)
	}
	for _, child := range r.consults {
		r.t.Outcome.Stages = append(r.t.Outcome.Stages, b.stages[child])
	}
	r.t.SetFidelity(r.gaps...)
}

// toolKinds are OpenCode's (runner/main.ts).
var toolKinds = setOf("read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode", "other")

var builtinTools = map[string]map[string]bool{
	"read": setOf("read", "list"), "edit": setOf("edit", "write", "patch", "apply_patch"), "search": setOf("glob", "grep", "list"),
	"fetch": setOf("webfetch"), "other": setOf("todowrite", "todoread", "skill", "task"),
}

var mcpToolName = regexp.MustCompile(`^[a-z][a-z0-9-]*_[a-z0-9_-]+$`)

// storedToolName is the tool's name when the event has it. It stores the title the apps show,
// which for most of OpenCode's own tools is the command or the file: then it's "".
func storedToolName(title, kind string) string {
	if kind != "execute" && mcpToolName.MatchString(title) && (kind == "other" || strings.HasPrefix(title, "switchboard_")) || builtinTools[kind][title] {
		return title
	}
	return ""
}

// ---- the files ----

// writeTraining writes the exported chats' trajectories and what describes them into the zip. It
// reads each chat a second time, one chat's events in memory at once; the rows wait in a file.
func (e *Engine) writeTraining(zw *zip.Writer, entries []ExportEntry, opts TrainingOptions, m *ExportManifest) error {
	spool, err := os.CreateTemp(e.cfg.DataDir, "export-*.tmp")
	if err != nil {
		return err
	}
	defer spool.Close()
	if err := os.Remove(spool.Name()); err != nil { // (gone with its last handle, whatever happens)
		return err
	}
	st := newTrainingStats(opts)
	set := trajectory.NewDataset(spool)
	projects := map[string]string{}
	roots := map[string]string{}
	for _, entry := range entries {
		evs, err := e.allEvents(entry.ID)
		if err != nil {
			return err
		}
		known := escapedForms(e.secretValues(entry.ProjectID))
		red := trajectory.Redactor{Scrub: ScrubSecrets, Known: func(s string) string { return maskString(s, known) }}
		projects[trajectory.ID("project", entry.ProjectID)] = red.Text(entry.Project)
		for _, r := range trainingRows(evs, entry, e.rootChat(entry, roots), opts, st) {
			dropped, err := addTrainingRow(set, r, red, opts)
			if err != nil {
				return err
			}
			st.RowsBuilt++
			if dropped != "" {
				st.RowsDropped[dropped]++
			}
		}
	}
	fw, err := zw.Create(trajectory.RowsPath)
	if err != nil {
		return err
	}
	res, err := set.Finish(fw, opts.Seed, opts.EvalFrac, func(t *trajectory.Trajectory) { st.keep(t, projects[t.Provenance.Project]) })
	if err != nil {
		return err
	}
	if res.NearDuplicates > 0 {
		st.RowsDropped["near_duplicate"] = res.NearDuplicates
	}
	st.Families, st.LargestFamily = res.Families, res.LargestFamily
	if err := writeIndented(zw, trajectory.StatsPath, st); err != nil {
		return err
	}
	m.Training = &TrainingInfo{Schema: trajectory.Schema, Version: trajectory.Version,
		Trajectories: trajectory.RowsPath, Manifest: trajectory.ManifestPath, Stats: trajectory.StatsPath}
	return writeIndented(zw, trajectory.ManifestPath, trajectory.Manifest{Schema: trajectory.Schema, Version: trajectory.Version, Server: Build,
		Trajectories: trajectory.File{Path: trajectory.RowsPath, Rows: res.Rows, Bytes: res.Bytes, SHA256: res.SHA256}, Split: res.Split, Fidelity: st.Fidelity})
}

// escapedForms adds what the values look like in JSON kept as a string, up to three strings deep
// (each may write <, > and & as they are or as \u003c, \u003e and \u0026).
func escapedForms(vals []string) []string {
	out, last := slices.Clone(vals), vals
	for range 3 {
		var next []string
		for _, v := range last {
			for _, html := range []bool{false, true} {
				var b strings.Builder
				enc := json.NewEncoder(&b)
				enc.SetEscapeHTML(html)
				_ = enc.Encode(v) // (a string and a strings.Builder: it can't fail)
				if s := b.String(); s[1:len(s)-2] != v {
					next = append(next, s[1:len(s)-2])
				}
			}
		}
		last = sortForms(next)
		out = append(out, last...)
	}
	return sortForms(out)
}

// addTrainingRow redacts a row and gives it to the dataset; the reason when it isn't taken.
func addTrainingRow(set *trajectory.Dataset, r *trainingRow, red trajectory.Redactor, opts TrainingOptions) (string, error) {
	if !opts.takesModel(r.t.Model) {
		return "model_excluded", nil
	}
	red.Redact(&r.t)
	r.t.SetFidelity(r.gaps...)
	if red.SecretSurvives(&r.t) {
		return "secret_survived", nil
	}
	return set.Add(&r.t, r.links)
}

func (e *Engine) allEvents(threadID string) ([]store.Event, error) {
	var evs []store.Event
	var since int64
	for {
		page, err := e.st.Events("", threadID, since, exportPageSize)
		if err != nil {
			return nil, err
		}
		evs = append(evs, page...)
		if len(page) < exportPageSize {
			return evs, nil
		}
		since = page[len(page)-1].ID
	}
}

// rootChat is the chat at the top of an exported chat's tree, which may not be exported itself.
func (e *Engine) rootChat(entry ExportEntry, known map[string]string) string {
	id, parent := entry.ID, entry.ParentID
	path := []string{id}
	for parent != "" && !slices.Contains(path, parent) {
		if r, ok := known[parent]; ok {
			id = r
			break
		}
		id = parent
		path = append(path, id)
		t, err := e.st.Thread(id)
		if err != nil || t == nil {
			break
		}
		parent = t.ParentID
	}
	for _, x := range path {
		known[x] = id
	}
	return id
}

func writeIndented(zw *zip.Writer, name string, v any) error {
	fw, err := zw.Create(name)
	if err != nil {
		return err
	}
	return encodeIndented(fw, v)
}

func encodeIndented(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ---- a tool call written as text ----

// stripFence unwraps a reply that is only a Markdown code fence (single- or
// multi-line, with or without a language tag).
func stripFence(s string) string {
	rest, ok := strings.CutPrefix(s, "```")
	if !ok {
		return s
	}
	if i := strings.IndexByte(rest, '\n'); i >= 0 {
		rest = rest[i+1:]
	} else if i := strings.IndexAny(rest, "{["); i >= 0 {
		rest = rest[i:]
	}
	rest = strings.TrimSpace(rest)
	if strings.HasSuffix(rest, "```") {
		rest = strings.TrimSpace(strings.TrimSuffix(rest, "```"))
	}
	return rest
}

func isToolCallObject(v map[string]any) bool {
	_, hasName := v["name"]
	_, hasArgs := v["args"]
	_, hasInput := v["input"]
	if (hasName && hasArgs) || v["type"] == "tool_call" || (hasInput && hasName) {
		return true
	}
	// bare OpenAI tool-call object {"type":"function","function":{"name":…}}
	if fn, ok := v["function"].(map[string]any); ok {
		if _, ok := fn["name"]; ok {
			return true
		}
	}
	if calls, ok := v["tool_calls"].([]any); ok {
		for _, c := range calls {
			if call, ok := c.(map[string]any); ok && isToolCallObject(call) {
				return true
			}
		}
	}
	return false
}

func isToolCallJSON(s string) bool {
	t := stripFence(strings.TrimSpace(s))
	if _, ok := textToolCall(t); ok {
		return true
	}
	if strings.HasPrefix(t, "[") {
		var arr []any
		if json.Unmarshal([]byte(t), &arr) != nil {
			return false
		}
		for _, c := range arr {
			if v, ok := c.(map[string]any); ok && isToolCallObject(v) {
				return true
			}
		}
		return false
	}
	if !strings.HasPrefix(t, "{") {
		return false
	}
	var v map[string]any
	if json.Unmarshal([]byte(t), &v) != nil {
		return false
	}
	return isToolCallObject(v)
}
