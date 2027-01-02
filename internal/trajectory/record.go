// Package trajectory is the training export's stored record: what a model was given, said and
// called in one stretch of a chat, independent of any model's own format. A renderer for one
// model (glimmer) reads it; nothing here knows of one.
// The format is specified in docs/site/reference/training-export.md.
package trajectory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	Schema  = "switchboard.trajectory"
	Version = 1
)

// Splits. Unassigned: the export couldn't be split (Split.Error says why).
const (
	Train      = "train"
	Validation = "validation"
	Unassigned = "unassigned"
)

type Trajectory struct {
	Schema     string     `json:"schema"`
	Version    int        `json:"version"`
	TaskID     string     `json:"task_id"`
	AttemptID  string     `json:"attempt_id"`
	FamilyID   string     `json:"family_id"`
	Split      string     `json:"split"`
	Model      string     `json:"model"`
	Effort     string     `json:"effort,omitempty"`
	Tools      []Tool     `json:"tools,omitempty"`
	Messages   []Message  `json:"messages"`
	Turns      []Turn     `json:"turns"`
	Fidelity   Fidelity   `json:"fidelity"`
	Provenance Provenance `json:"provenance"`
	Outcome    Outcome    `json:"outcome"`
}

// Tool is a function the model could call. Parameters is its JSON schema.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Message roles: system (first only), user, assistant, tool.
type Message struct {
	Role       string     `json:"role"`
	Origin     string     `json:"origin,omitempty"` // a user message's: user | agent
	Reasoning  string     `json:"reasoning,omitempty"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	IsError    bool       `json:"is_error,omitempty"`
}

// ToolCall's Name is empty and its Arguments null when they aren't known: the turn then has the
// gap that says so. Arguments is otherwise an object, its keys in the order the model wrote them.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Kind      string          `json:"kind,omitempty"`
	Arguments json.RawMessage `json:"arguments"`
}

// Turn is one run over Messages[First:End].
type Turn struct {
	First      int    `json:"first"`
	End        int    `json:"end"`
	StopReason string `json:"stop_reason"`
	Gaps       []Gap  `json:"gaps,omitempty"`
}

func (t Turn) Completed() bool { return t.StopReason == "end_turn" }

type Provenance struct {
	Source       string   `json:"source"` // switchboard_chat
	Conversation string   `json:"conversation"`
	Parent       string   `json:"parent,omitempty"`
	Project      string   `json:"project"`
	Day          string   `json:"day"` // yyyy-mm-dd (UTC)
	ContextStart string   `json:"context_start"`
	Harness      *Harness `json:"harness,omitempty"` // never stored with a chat: for records made elsewhere
}

type Harness struct {
	Name              string `json:"name"`
	Version           string `json:"version,omitempty"`
	ToolSchemaVersion string `json:"tool_schema_version,omitempty"`
}

// Outcome is evidence of how it went: for choosing and grading rows, never for a model's input.
// It holds only fixed words, counts and hashes, so no text can leak through it.
type Outcome struct {
	Completed       bool           `json:"completed"`
	StopReason      string         `json:"stop_reason"`
	Errors          map[string]int `json:"errors,omitempty"`
	ToolFailures    int            `json:"tool_failures"`
	CommandFailures int            `json:"command_failures"`
	CommandTimeouts int            `json:"command_timeouts"`
	Stages          []Stage        `json:"stages,omitempty"`
	PullRequests    []PullRequest  `json:"pull_requests,omitempty"`
}

type Stage struct {
	Stage   string `json:"stage"`   // planner | tester | reviewer
	Verdict string `json:"verdict"` // pass | fail | none
}

type PullRequest struct {
	ID               string `json:"id"`
	State            string `json:"state"`
	Checks           string `json:"checks"`
	Draft            bool   `json:"draft"`
	Conflict         bool   `json:"conflict"`
	ChangesRequested bool   `json:"changes_requested"`
}

// Gap is something the record lacks against what the model saw or wrote.
type Gap string

const (
	SystemPromptMissing    Gap = "system_prompt_missing"
	ToolSchemasMissing     Gap = "tool_schemas_missing"
	InjectedContextMissing Gap = "injected_context_missing" // what Switchboard put around the prompts
	HistoryMissing         Gap = "history_missing"
	ReasoningOmitted       Gap = "reasoning_omitted"
	ToolOutputIncomplete   Gap = "tool_output_incomplete"
	CallGroupingUnknown    Gap = "call_grouping_unknown" // parallel calls are stored one by one
	EffortChanged          Gap = "effort_changed"

	ToolNameUnknown      Gap = "tool_name_unknown"
	ArgumentsUnavailable Gap = "arguments_unavailable"
	TargetRedacted       Gap = "target_redacted"
	FinalAnswerMissing   Gap = "final_answer_missing"
)

// targetGaps: gaps in what the model itself wrote, which a renderer would teach.
var targetGaps = []Gap{ToolNameUnknown, ArgumentsUnavailable, TargetRedacted, FinalAnswerMissing}

var inputGaps = []Gap{SystemPromptMissing, ToolSchemasMissing, InjectedContextMissing, HistoryMissing, ReasoningOmitted,
	ToolOutputIncomplete, CallGroupingUnknown, EffortChanged}

func (g Gap) Target() bool { return slices.Contains(targetGaps, g) }

// Fidelity levels: full (no gap), partial (only the input has gaps), degraded (so has what the
// model wrote).
const (
	Full     = "full"
	Partial  = "partial"
	Degraded = "degraded"
)

type Fidelity struct {
	Level string `json:"level"`
	Gaps  []Gap  `json:"gaps"` // the row's own and every turn's
}

// SetFidelity works out the level from the row's own gaps and its turns'.
func (t *Trajectory) SetFidelity(own ...Gap) {
	gaps := slices.Clone(own)
	for _, turn := range t.Turns {
		gaps = append(gaps, turn.Gaps...)
	}
	t.Fidelity = fidelityOf(gaps)
}

func fidelityOf(gaps []Gap) Fidelity {
	f := Fidelity{Level: Full, Gaps: SortGaps(gaps)}
	if len(f.Gaps) > 0 {
		f.Level = Partial
	}
	if slices.ContainsFunc(f.Gaps, Gap.Target) {
		f.Level = Degraded
	}
	return f
}

func SortGaps(gaps []Gap) []Gap {
	gaps = append([]Gap{}, gaps...)
	slices.Sort(gaps)
	return slices.Compact(gaps)
}

// ID is a stable id made from parts. It isn't anonymous: a chat's id is short enough to guess.
func ID(prefix string, parts ...string) string {
	h := sha256.Sum256([]byte(prefix + "\x00" + strings.Join(parts, "\x00")))
	return prefix + "_" + hex.EncodeToString(h[:8])
}

// Marshal is the row's line in the file, without its newline.
func (t *Trajectory) Marshal() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(t); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// Validate checks the record's shape: the turns cover the messages, calls and results pair up by
// id and in order, arguments are objects, and a gap stands for everything missing.
func (t *Trajectory) Validate() error {
	if t.Schema != Schema || t.Version != Version {
		return fmt.Errorf("schema %q version %d: want %s version %d", t.Schema, t.Version, Schema, Version)
	}
	if t.TaskID == "" || t.AttemptID == "" || t.FamilyID == "" || t.Model == "" {
		return errors.New("an id or the model is missing")
	}
	if t.Split != Train && t.Split != Validation && t.Split != Unassigned {
		return fmt.Errorf("split %q", t.Split)
	}
	for _, tool := range t.Tools {
		if tool.Name == "" {
			return errors.New("a tool has no name")
		}
		if len(tool.Parameters) > 0 {
			if _, err := ParseObject(tool.Parameters); err != nil {
				return fmt.Errorf("tool %s: parameters: %w", tool.Name, err)
			}
		}
	}
	if len(t.Turns) == 0 {
		return errors.New("no turns")
	}
	at := 0
	if len(t.Messages) > 0 && t.Messages[0].Role == "system" {
		at = 1
	}
	ids := map[string]bool{}
	for i, turn := range t.Turns {
		if turn.First != at || turn.End <= turn.First || turn.End > len(t.Messages) {
			return fmt.Errorf("turn %d covers messages %d to %d: want them to start at %d, of %d", i, turn.First, turn.End, at, len(t.Messages))
		}
		if !turn.Completed() && i != len(t.Turns)-1 {
			return fmt.Errorf("turn %d didn't complete, and others follow it", i)
		}
		if err := validateTurn(turn, t.Messages[turn.First:turn.End], ids); err != nil {
			return fmt.Errorf("turn %d: %w", i, err)
		}
		at = turn.End
	}
	if at != len(t.Messages) {
		return fmt.Errorf("%d messages are in no turn", len(t.Messages)-at)
	}
	last := t.Turns[len(t.Turns)-1]
	if t.Outcome.Completed != last.Completed() || t.Outcome.StopReason != last.StopReason {
		return errors.New("the outcome isn't the last turn's")
	}
	return t.validateFidelity()
}

func (t *Trajectory) validateFidelity() error {
	var turns []Gap
	for _, turn := range t.Turns {
		turns = append(turns, turn.Gaps...)
	}
	for _, g := range append(turns, t.Fidelity.Gaps...) {
		if !g.Target() && !slices.Contains(inputGaps, g) {
			return fmt.Errorf("unknown gap %q", g)
		}
		if !slices.Contains(t.Fidelity.Gaps, g) {
			return fmt.Errorf("fidelity leaves out the gap %s", g)
		}
	}
	if want := fidelityOf(t.Fidelity.Gaps).Level; t.Fidelity.Level != want {
		return fmt.Errorf("fidelity %q with gaps %v: want %s", t.Fidelity.Level, t.Fidelity.Gaps, want)
	}
	return nil
}

func validateTurn(turn Turn, msgs []Message, ids map[string]bool) error {
	has := func(g Gap) bool { return slices.Contains(turn.Gaps, g) }
	if msgs[0].Role != "user" {
		return fmt.Errorf("it starts with a %s message", msgs[0].Role)
	}
	var open []string // calls waiting for their results, in order
	for i, m := range msgs {
		if m.Role != "tool" && len(open) > 0 {
			return fmt.Errorf("message %d: call %s has no result before it", i, open[0])
		}
		if m.Role != "assistant" && (m.Reasoning != "" || len(m.ToolCalls) > 0) || m.Role != "tool" && m.ToolCallID != "" {
			return fmt.Errorf("message %d: a %s message has another role's fields", i, m.Role)
		}
		switch m.Role {
		case "user":
			if i > 0 && msgs[i-1].Role != "user" {
				return fmt.Errorf("message %d: a user message inside the turn", i)
			}
			if strings.TrimSpace(m.Content) == "" {
				return fmt.Errorf("message %d: an empty user message", i)
			}
		case "assistant":
			if len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) == "" {
				return fmt.Errorf("message %d: an empty assistant message", i)
			}
			if len(m.ToolCalls) == 0 && i != len(msgs)-1 {
				return fmt.Errorf("message %d: an answer before the turn's end", i)
			}
			for _, c := range m.ToolCalls {
				if c.ID == "" || ids[c.ID] {
					return fmt.Errorf("message %d: call id %q is empty or repeated", i, c.ID)
				}
				ids[c.ID] = true
				open = append(open, c.ID)
				if c.Name == "" && !has(ToolNameUnknown) {
					return fmt.Errorf("call %s has no name and no gap says so", c.ID)
				}
				if isNull(c.Arguments) {
					if !has(ArgumentsUnavailable) {
						return fmt.Errorf("call %s has no arguments and no gap says so", c.ID)
					}
				} else if _, err := ParseObject(c.Arguments); err != nil {
					return fmt.Errorf("call %s: arguments: %w", c.ID, err)
				}
			}
		case "tool":
			if len(open) == 0 || open[0] != m.ToolCallID {
				return fmt.Errorf("message %d: a result for %q, which isn't the next open call", i, m.ToolCallID)
			}
			open = open[1:]
		default:
			return fmt.Errorf("message %d: role %q", i, m.Role)
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("call %s has no result", open[0])
	}
	if last := msgs[len(msgs)-1]; turn.Completed() && (last.Role != "assistant" || len(last.ToolCalls) > 0) && !has(FinalAnswerMissing) {
		return errors.New("it completed without a final answer and no gap says so")
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	s := bytes.TrimSpace(raw)
	return len(s) == 0 || bytes.Equal(s, []byte("null"))
}
