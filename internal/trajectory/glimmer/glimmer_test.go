package glimmer

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/trajectory"
)

func rows(t *testing.T) map[string]*trajectory.Trajectory {
	t.Helper()
	b, err := os.ReadFile("testdata/rows.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*trajectory.Trajectory{}
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		var r trajectory.Trajectory
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		out[strings.TrimPrefix(r.AttemptID, "attempt_")] = &r
	}
	return out
}

func render(t *testing.T, r *trajectory.Trajectory) *Rendered {
	t.Helper()
	got, err := Render(r, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The port writes what the model's own template writes, and trains on what its mask says.
func TestRenderEqualsTheTemplate(t *testing.T) {
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden []struct {
		AttemptID string   `json:"attempt_id"`
		Text      string   `json:"text"`
		Spans     [][2]int `json:"train_spans"`
	}
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatal(err)
	}
	all := rows(t)
	if len(golden) != len(all) {
		t.Fatalf("%d goldens of %d rows: run testdata/golden.py", len(golden), len(all))
	}
	for _, want := range golden {
		got := render(t, all[strings.TrimPrefix(want.AttemptID, "attempt_")])
		if got.Text != want.Text {
			i := 0
			for i < min(len(got.Text), len(want.Text)) && got.Text[i] == want.Text[i] {
				i++
			}
			t.Errorf("%s differs at byte %d:\n got …%q\nwant …%q", want.AttemptID, i, clip(got.Text, i), clip(want.Text, i))
		}
		if !reflect.DeepEqual(got.Spans, want.Spans) {
			t.Errorf("%s: spans %v, want %v", want.AttemptID, got.Spans, want.Spans)
		}
	}
}

func clip(s string, at int) string { return s[max(0, at-40):min(len(s), at+80)] }

func TestMaskCoversCallsReasoningAndAnswers(t *testing.T) {
	r := rows(t)["tools"]
	got := render(t, r)
	text := []rune(got.Text)
	var trained strings.Builder
	last := 0
	var context strings.Builder
	for _, s := range got.Spans {
		context.WriteString(string(text[last:s[0]]))
		trained.WriteString(string(text[s[0]:s[1]]))
		last = s[1]
	}
	context.WriteString(string(text[last:]))
	for _, want := range []string{"assistant to=shell<|message|><atem:function_calls>", `<atem:parameter name="command">go test ./date/...</atem:parameter>`,
		"assistant to=edit", "assistant to=self<|message|>The test name says February.", "assistant to=commentary<|message|>I'll run the test first.",
		"assistant to=user<|message|>The leap year rule", "assistant to=user<|message|>No, the other tests pass."} {
		if !strings.Contains(trained.String(), want) {
			t.Errorf("not trained on: %s", want)
		}
	}
	for _, want := range []string{"Fix the failing date test.", "--- FAIL: TestLeap", "Edit applied.", "Work in the repository."} {
		if strings.Contains(trained.String(), want) || !strings.Contains(context.String(), want) {
			t.Errorf("should be context only: %s", want)
		}
	}
}

func TestCheckFindsABrokenRendering(t *testing.T) {
	r := rows(t)["tools"]
	for name, spoil := range map[string]func(*Rendered){
		"a call left out of the mask": func(x *Rendered) { x.Spans = x.Spans[1:] },
		"only final answers trained on": func(x *Rendered) {
			at := len([]rune(x.Text[:strings.Index(x.Text, "<|start|>assistant to=user")]))
			x.Spans = [][2]int{{at, x.Spans[len(x.Spans)-1][1]}}
		},
		"a tool result trained on": func(x *Rendered) { x.Spans[0][1] = x.Spans[1][0]; x.Spans = slices.Delete(x.Spans, 1, 2) },
		"another argument":         func(x *Rendered) { x.Text = strings.Replace(x.Text, "120000", "120001", 1) },
		"another answer":           func(x *Rendered) { x.Text = strings.Replace(x.Text, "the other tests pass", "the other tests fail", 1) },
		"another tool":             func(x *Rendered) { x.Text = strings.Replace(x.Text, `invoke name="edit"`, `invoke name="edix"`, 1) },
	} {
		got := render(t, r)
		spoil(got)
		if Check(r, got) == nil {
			t.Errorf("%s: not found", name)
		}
	}
}

func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*trajectory.Trajectory)
		want   string
	}{
		"arguments as a JSON string": {func(r *trajectory.Trajectory) {
			r.Messages[2].ToolCalls[0].Arguments = json.RawMessage(`"{\"command\":\"ls\"}"`)
		}, "not a JSON object"},
		"a result for another call": {func(r *trajectory.Trajectory) { r.Messages[3].ToolCallID = "call_9" }, "next open call"},
		"a call without its result": {func(r *trajectory.Trajectory) {
			r.Messages = slices.Delete(r.Messages, 3, 4)
			r.Turns[0].End--
			r.Turns[1].First--
			r.Turns[1].End--
		}, "no result"},
		"an unknown role":    {func(r *trajectory.Trajectory) { r.Messages[1].Role = "human" }, "human"},
		"an undeclared tool": {func(r *trajectory.Trajectory) { r.Messages[2].ToolCalls[0].Name = "bash" }, "isn't one of the row's tools"},
		"an effort it lacks": {func(r *trajectory.Trajectory) { r.Effort = "max" }, `effort "max"`},
		"no effort":          {func(r *trajectory.Trajectory) { r.Effort = "" }, `effort ""`},
		"the format's closing tag in an argument": {func(r *trajectory.Trajectory) {
			r.Messages[2].ToolCalls[0].Arguments = json.RawMessage(`{"command":"echo '</atem:parameter>'"}`)
		}, "closing tag"},
		"a first turn with an unknown tool name": {func(r *trajectory.Trajectory) {
			r.Messages[2].ToolCalls[0].Name = ""
			r.Turns[0].Gaps = []trajectory.Gap{trajectory.ToolNameUnknown}
			r.SetFidelity()
		}, "tool_name_unknown"},
		"a first turn that was stopped": {func(r *trajectory.Trajectory) {
			r.Messages, r.Turns = r.Messages[:7], r.Turns[:1]
			r.Turns[0].StopReason = "cancelled"
			r.Outcome.Completed, r.Outcome.StopReason = false, "cancelled"
		}, "cancelled"},
	} {
		r := rows(t)["tools"]
		c.change(r)
		if _, err := Render(r, Options{}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	r := rows(t)["tools"]
	r.Effort = "max"
	if _, err := Render(r, Options{Effort: "xhigh"}); err != nil {
		t.Errorf("with an effort given: %v", err)
	}
}

// A damaged turn costs itself and what follows, not the turns before it.
func TestRenderStopsBeforeADamagedTurn(t *testing.T) {
	r := rows(t)["tools"]
	r.Turns[1].Gaps = []trajectory.Gap{trajectory.TargetRedacted}
	r.SetFidelity(trajectory.SystemPromptMissing)
	got := render(t, r)
	if got.Turns != 1 || got.OfTurns != 2 || strings.Contains(got.Text, "Anything else?") || !strings.Contains(got.Text, "century case") {
		t.Errorf("rendered %d of %d turns: %s", got.Turns, got.OfTurns, got.Text)
	}
	if !slices.Equal(got.InputGaps, []trajectory.Gap{trajectory.SystemPromptMissing}) {
		t.Errorf("input gaps %v", got.InputGaps)
	}
}

// Labels, ids and provenance never reach the model's text.
func TestLabelsStayOutOfTheText(t *testing.T) {
	r := rows(t)["tools"]
	want := render(t, r)
	r.TaskID, r.AttemptID, r.FamilyID, r.Split = "task_other", "attempt_other", "family_other", "validation"
	r.Provenance = trajectory.Provenance{Source: "x", Conversation: "chat_other", Project: "project_other", Day: r.Provenance.Day, ContextStart: "compacted"}
	r.Outcome.Errors = map[string]int{"rate_limited": 3}
	r.Outcome.ToolFailures, r.Outcome.CommandFailures, r.Outcome.CommandTimeouts = 7, 8, 9
	r.Outcome.Stages = []trajectory.Stage{{Stage: "reviewer", Verdict: "fail"}}
	r.Outcome.PullRequests = []trajectory.PullRequest{{ID: "pull_x", State: "merged", Checks: "passing"}}
	got := render(t, r)
	if got.Text != want.Text || !reflect.DeepEqual(got.Spans, want.Spans) {
		t.Error("the labels changed the rendered text")
	}
}
