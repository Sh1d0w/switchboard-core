package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
	"github.com/Sh1d0w/switchboard-core/internal/trajectory"
	"github.com/Sh1d0w/switchboard-core/internal/trajectory/glimmer"
)

type payload = map[string]any

// chatLog is a made-up chat's events, with ids and times as the store gives them.
type chatLog struct{ evs []store.Event }

func (l *chatLog) add(typ string, p payload) int64 {
	b, err := json.Marshal(p)
	if err != nil {
		panic(err)
	}
	id := int64(len(l.evs) + 1)
	l.evs = append(l.evs, store.Event{ID: id, TS: 1798000000000 + id*1000, Type: typ, Payload: b})
	return id
}

func (l *chatLog) ask(text string) { l.add("user_message", payload{"text": text}) }
func (l *chatLog) start()          { l.add("run_started", payload{"mail_ids": []int{1}, "queued": []int{}}) }
func (l *chatLog) say(text string) { l.add("assistant_text", payload{"text": text}) }
func (l *chatLog) stop(why string) { l.add("run_finished", payload{"stop_reason": why}) }

func (l *chatLog) call(id, title, kind, input, output string) {
	l.add("tool_call", payload{"id": id, "title": title, "kind": kind, "status": "completed", "input": input, "output": output})
}

func (l *chatLog) turn(ask, answer string) {
	l.ask(ask)
	l.start()
	l.say(answer)
	l.stop("end_turn")
}

var trainingEntry = ExportEntry{ID: "t00000000c1", ProjectID: "pj_0000000001", Project: "Shop", ModelID: "pv_0123456789/model-a", Effort: "high"}

func buildRows(l *chatLog, opts TrainingOptions) ([]*trainingRow, *TrainingStats) {
	st := newTrainingStats(opts)
	return trainingRows(l.evs, trainingEntry, trainingEntry.ID, opts, st), st
}

func roles(t trajectory.Trajectory) string {
	var out []string
	for _, m := range t.Messages {
		r := m.Role
		for _, c := range m.ToolCalls {
			r += "(" + c.ID + " " + c.Name + ")"
		}
		if m.ToolCallID != "" {
			r += "(" + m.ToolCallID + ")"
		}
		out = append(out, r)
	}
	return strings.Join(out, " ")
}

func hasGap(t trajectory.Trajectory, g trajectory.Gap) bool {
	return slices.Contains(t.Fidelity.Gaps, g)
}

// A tool-using conversation: the old export dropped it whole.
func TestTrainingToolConversation(t *testing.T) {
	l := &chatLog{}
	l.ask("List the open pull requests and sum them up")
	l.start()
	l.add("reasoning", payload{"text": "PRIVATE-THOUGHT"})
	l.say("I'll look.")
	l.call("toolu_1", "switchboard_list_pull_requests", "other", `{"state":"open","limit":5}`, "#7 Fix the cart")
	l.call("toolu_2", "switchboard_read_pull_request", "other", `{"number":7}`, "Fixes the total")
	l.call("toolu_2", "switchboard_read_pull_request", "other", `{"number":7}`, "sent again")
	l.say("One is open: the cart's total.")
	l.stop("end_turn")
	l.turn("Thanks", "You're welcome.")
	rows, st := buildRows(l, DefaultTrainingOptions())
	if len(rows) != 1 {
		t.Fatalf("%d rows, skipped %v", len(rows), st.TurnsSkipped)
	}
	r := rows[0].t
	if got := roles(r); got != "user assistant(call_1 switchboard_list_pull_requests) tool(call_1) assistant(call_2 switchboard_read_pull_request) tool(call_2) assistant user assistant" {
		t.Errorf("messages: %s", got)
	}
	if r.Messages[1].Content != "I'll look." || string(r.Messages[1].ToolCalls[0].Arguments) != `{"state":"open","limit":5}` || r.Messages[2].Content != "#7 Fix the cart" ||
		r.Messages[4].Content != "Fixes the total" || r.Messages[5].Content != "One is open: the cart's total." {
		t.Errorf("messages: %+v", r.Messages)
	}
	if r.Model != "model-a" || r.Effort != "high" || len(r.Turns) != 2 || r.Turns[1].First != 6 || !r.Outcome.Completed {
		t.Errorf("row: %+v", r)
	}
	// (nothing the model wrote is missing, so it's partial, and says what the events don't have)
	if r.Fidelity.Level != trajectory.Partial || fmt.Sprint(r.Fidelity.Gaps) != "[call_grouping_unknown injected_context_missing reasoning_omitted system_prompt_missing tool_schemas_missing]" {
		t.Errorf("fidelity: %+v", r.Fidelity)
	}
	line, _ := r.Marshal()
	for _, leak := range []string{"PRIVATE-THOUGHT", "toolu_", trainingEntry.ID, trainingEntry.ProjectID, "pv_0123456789"} {
		if bytes.Contains(line, []byte(leak)) {
			t.Errorf("%s is in the row", leak)
		}
	}
	opts := DefaultTrainingOptions()
	opts.IncludeReasoning = true
	rows, _ = buildRows(l, opts)
	if rows[0].t.Messages[1].Reasoning != "PRIVATE-THOUGHT" || hasGap(rows[0].t, trajectory.ReasoningOmitted) {
		t.Errorf("with reasoning: %+v", rows[0].t.Messages[1])
	}
	if again, _ := buildRows(l, opts); again[0].t.TaskID != r.TaskID || again[0].t.AttemptID != r.AttemptID || r.TaskID == r.AttemptID {
		t.Errorf("ids: %s %s", r.TaskID, r.AttemptID)
	}
}

// What the events cut or never had is a gap, not a guess.
func TestTrainingGapsOfStoredCalls(t *testing.T) {
	for name, c := range map[string]struct {
		title, kind, input, output string
		gap                        trajectory.Gap
		tool                       string
		args                       bool
	}{
		"a command's title":     {"go test ./...", "execute", `{"command":"go test ./..."}`, "ok", trajectory.ToolNameUnknown, "", true},
		"a command like a tool": {"make_all", "execute", `{"command":"make_all"}`, "ok", trajectory.ToolNameUnknown, "", true},
		"a file's title":        {"cart.go", "read", `{"filePath":"cart.go"}`, "package cart", trajectory.ToolNameUnknown, "", true},
		"cut arguments":         {"write", "edit", `{"content":"aaaa` + "\n…(900 more chars)", "ok", trajectory.ArgumentsUnavailable, "write", false},
		"a cut result":          {"read", "read", `{"filePath":"a"}`, "head\n…(900 more chars)…\ntail", trajectory.ToolOutputIncomplete, "read", true},
		"a diff for a result":   {"edit", "edit", `{"filePath":"a"}`, "diff /work/a", trajectory.ToolOutputIncomplete, "edit", true},
		"a connected tool":      {"context7_query-docs", "other", `{"q":"x"}`, "docs", "", "context7_query-docs", true},
	} {
		l := &chatLog{}
		l.ask("Do it")
		l.start()
		l.call("c", c.title, c.kind, c.input, c.output)
		l.say("Done.")
		l.stop("end_turn")
		rows, _ := buildRows(l, DefaultTrainingOptions())
		r := rows[0].t
		got := r.Messages[1].ToolCalls[0]
		if got.Name != c.tool || (got.Arguments != nil) != c.args || got.Kind != c.kind {
			t.Errorf("%s: %+v", name, got)
		}
		if c.gap != "" && !hasGap(r, c.gap) {
			t.Errorf("%s: gaps %v", name, r.Fidelity.Gaps)
		}
		if want := c.gap.Target(); (r.Fidelity.Level == trajectory.Degraded) != want {
			t.Errorf("%s: %s", name, r.Fidelity.Level)
		}
	}
}

// A turn whose input can't be placed is skipped, and what follows it is a row that says its
// history is missing.
func TestTrainingSkippedTurns(t *testing.T) {
	for reason, turn := range map[string]func(*chatLog){
		"message_mid_turn": func(l *chatLog) {
			l.ask("Second")
			l.start()
			l.ask("And this")
			l.say("Both done.")
			l.stop("end_turn")
		},
		"attachments": func(l *chatLog) {
			l.add("user_message", payload{"text": "Look", "attachments": []any{payload{"name": "a.png"}}})
			l.start()
			l.say("A cat.")
			l.stop("end_turn")
		},
		"review_comments": func(l *chatLog) {
			l.add("user_message", payload{"text": "See my comments", "review": payload{"id": "rv", "comments": []any{payload{"body": "No"}}}})
			l.start()
			l.say("Fixed.")
			l.stop("end_turn")
		},
		"internal_excluded": func(l *chatLog) {
			l.add("agent_message", payload{"from": "t00000000c2", "to": trainingEntry.ID, "text": "A report", "kind": "report"})
			l.start()
			l.say("Noted.")
			l.stop("end_turn")
		},
		"no_stored_prompt": func(l *chatLog) {
			l.start()
			l.say("A timer woke me.")
			l.stop("end_turn")
		},
		"input_not_stored": func(l *chatLog) {
			l.ask("Second")
			l.add("run_started", payload{"mail_ids": []int{2, 3}})
			l.say("Done.")
			l.stop("end_turn")
		},
		"compacted": func(l *chatLog) {
			l.ask("Second")
			l.start()
			l.add("context_compacted", payload{"from": 100000, "limit": 128000, "summary": "so far"})
			l.say("Done.")
			l.stop("end_turn")
		},
		"model_changed": func(l *chatLog) {
			l.ask("Second")
			l.start()
			l.add("handoff", payload{"from": "pv_0123456789/model-a", "to": "pv_0123456789/model-a"})
			l.say("Done.")
			l.stop("end_turn")
		},
		"tool_call_as_text": func(l *chatLog) { l.turn("Second", `{"name":"bash","args":{"command":"ls"}}`) },
		"no_output": func(l *chatLog) {
			l.ask("Second")
			l.start()
			l.stop("error")
		},
	} {
		l := &chatLog{}
		l.turn("First", "One.")
		turn(l)
		l.turn("Third", "Three.")
		rows, st := buildRows(l, DefaultTrainingOptions())
		if len(rows) != 2 || st.TurnsSkipped[reason] != 1 || st.TurnsSeen != 3 {
			t.Errorf("%s: %d rows, %d turns, skipped %v", reason, len(rows), st.TurnsSeen, st.TurnsSkipped)
			continue
		}
		if a, b := rows[0].t, rows[1].t; a.Messages[0].Content != "First" || len(a.Turns) != 1 || hasGap(a, trajectory.HistoryMissing) ||
			b.Messages[0].Content != "Third" || !hasGap(b, trajectory.HistoryMissing) {
			t.Errorf("%s: %+v then %+v", reason, a, b)
		}
	}
}

// A run without its end (the server stopped in it): the next one's start ends it.
func TestTrainingUnfinishedRun(t *testing.T) {
	l := &chatLog{}
	l.turn("First", "One.")
	l.ask("Second")
	l.start()
	l.say("Half")
	l.start()
	l.say("Again.")
	l.stop("end_turn")
	l.turn("Third", "Three.")
	rows, st := buildRows(l, DefaultTrainingOptions())
	if len(rows) != 2 || st.TurnsSkipped["run_unfinished"] != 1 || st.TurnsSkipped["no_stored_prompt"] != 1 || !hasGap(rows[1].t, trajectory.HistoryMissing) {
		t.Errorf("%d rows, skipped %v", len(rows), st.TurnsSkipped)
	}
}

func TestTrainingContexts(t *testing.T) {
	for name, c := range map[string]struct {
		typ     string
		p       payload
		start   string
		missing bool
	}{
		"cleared":       {"context_cleared", payload{}, "cleared", false},
		"compacted":     {"context_compacted", payload{"from": 9, "summary": "s"}, "compacted", true},
		"refreshed":     {"context_refreshed", payload{"from": 9, "limit": 10}, "refreshed", true},
		"fresh session": {"runner", payload{"state": "fresh_session"}, "fresh_session", true},
		"another model": {"handoff", payload{"from": "pv_0123456789/model-0", "to": "pv_0123456789/model-a"}, "handoff", true},
	} {
		l := &chatLog{}
		l.turn("First", "One.")
		l.ask("Second")
		l.add(c.typ, c.p)
		l.start()
		l.say("Two.")
		l.stop("end_turn")
		rows, st := buildRows(l, DefaultTrainingOptions())
		if len(rows) != 2 || len(st.TurnsSkipped) != 0 {
			t.Errorf("%s: %d rows, skipped %v", name, len(rows), st.TurnsSkipped)
			continue
		}
		if r := rows[1].t; r.Provenance.ContextStart != c.start || hasGap(r, trajectory.HistoryMissing) != c.missing {
			t.Errorf("%s: %+v %v", name, r.Provenance, r.Fidelity.Gaps)
		}
		if c.typ == "handoff" && (rows[0].t.Model != "model-0" || rows[1].t.Model != "model-a") {
			t.Errorf("models %s, %s", rows[0].t.Model, rows[1].t.Model)
		}
	}
	// a compaction's own run is no turn
	l := &chatLog{}
	l.turn("First", "One.")
	l.add("run_started", payload{"compact": true})
	l.ask("Second")
	l.say("A summary")
	l.add("run_finished", payload{"stop_reason": "end_turn", "compact": true})
	l.start() // (with the prompt that waited for it)
	l.say("Two.")
	l.stop("end_turn")
	rows, st := buildRows(l, DefaultTrainingOptions())
	if len(rows) != 2 || st.TurnsSeen != 2 || rows[1].t.Provenance.ContextStart != "compacted" {
		t.Errorf("compaction: %d rows of %d turns", len(rows), st.TurnsSeen)
	}
}

// A turn that was stopped ends its row and stays in it: what came before is still usable.
func TestTrainingStoppedTurn(t *testing.T) {
	l := &chatLog{}
	l.turn("First", "One.")
	l.ask("Second")
	l.start()
	l.add("error", payload{"message": "boom at /home/ana", "kind": "model_unreachable"})
	l.say("I was about to")
	l.stop("cancelled")
	l.turn("Third", "Three.")
	rows, _ := buildRows(l, DefaultTrainingOptions())
	if len(rows) != 2 {
		t.Fatalf("%d rows", len(rows))
	}
	r := rows[0].t
	if len(r.Turns) != 2 || r.Outcome.Completed || r.Outcome.StopReason != "cancelled" || r.Outcome.Errors["model_unreachable"] != 1 || rows[1].t.Provenance.ContextStart != "after_incomplete_turn" {
		t.Errorf("row: %+v, then %+v", r, rows[1].t.Provenance)
	}
}

func TestTrainingPrompts(t *testing.T) {
	l := &chatLog{}
	l.ask("one")
	l.ask("two")
	l.add("run_started", payload{"mail_ids": []int{1, 2}, "queued": []int64{}})
	l.say("Done.")
	l.stop("end_turn")
	rows, st := buildRows(l, DefaultTrainingOptions())
	if len(rows) != 1 || rows[0].t.Messages[0].Content != "one\n\n---\n\ntwo" {
		t.Fatalf("%+v, skipped %v", rows, st.TurnsSkipped)
	}
	// internal messages: only the copy of the chat they're for, and only when asked for
	opts := DefaultTrainingOptions()
	opts.IncludeInternal = true
	l = &chatLog{}
	l.add("agent_message", payload{"from": "t00000000c2", "to": trainingEntry.ID, "text": "Your task"})
	l.start()
	l.add("agent_message", payload{"from": trainingEntry.ID, "to": "t00000000c2", "text": "my report", "kind": "report"})
	l.say("Done.")
	l.stop("end_turn")
	rows, _ = buildRows(l, opts)
	if len(rows) != 1 || rows[0].t.Messages[0].Origin != "agent" || len(rows[0].t.Messages) != 2 {
		t.Errorf("an agent's task: %+v", rows)
	}
}

// A message that waited while a turn ran may have reached it, or started the next one: neither is
// stored, so neither turn is taken, until one that surely has all its own.
func TestTrainingWaitingMessage(t *testing.T) {
	for name, next := range map[string]func(*chatLog){
		"it started the next turn":      func(l *chatLog) { l.start() },
		"with another":                  func(l *chatLog) { l.ask("And this"); l.add("run_started", payload{"mail_ids": []int{2, 3}}) },
		"something else did, unstored":  func(l *chatLog) { l.add("run_started", payload{"mail_ids": []int{9}}) },
		"something unstored came along": func(l *chatLog) { l.ask("And this"); l.add("run_started", payload{"mail_ids": []int{3, 9}}) },
	} {
		for _, early := range []bool{true, false} {
			l := &chatLog{}
			l.ask("Paint the fence")
			if early {
				id := l.add("user_message", payload{"text": "Blue please"})
				l.add("run_started", payload{"mail_ids": []int{1}, "queued": []int64{id}})
			} else {
				l.start()
				l.ask("Blue please")
			}
			l.say("It's blue.")
			l.stop("end_turn")
			next(l)
			l.say("Done.")
			l.stop("end_turn")
			l.turn("And the gate", "Blue too.")
			rows, st := buildRows(l, DefaultTrainingOptions())
			if len(rows) != 1 || rows[0].t.Messages[0].Content != "And the gate" || !hasGap(rows[0].t, trajectory.HistoryMissing) ||
				fmt.Sprint(st.TurnsSkipped) != "map[message_mid_turn:1 prompt_unplaced:1]" {
				t.Errorf("%s (early %v): %d rows, skipped %v", name, early, len(rows), st.TurnsSkipped)
			}
		}
	}
	// a turn that had only its own stored message is taken: the one that waited reached the turn before
	l := &chatLog{}
	l.ask("Paint the fence")
	l.start()
	l.ask("Blue please")
	l.say("It's blue.")
	l.stop("end_turn")
	l.turn("And the gate", "Blue too.")
	if rows, _ := buildRows(l, DefaultTrainingOptions()); len(rows) != 1 || rows[0].t.Messages[0].Content != "And the gate" {
		t.Errorf("%d rows", len(rows))
	}
}

// What came of a row is beside it, in fixed words: the last state of its requests and stages.
func TestTrainingOutcomeLabels(t *testing.T) {
	l := &chatLog{}
	l.ask("Fix the cart")
	l.start()
	exit := 1
	l.add("tool_call", payload{"id": "a", "title": "go test", "kind": "execute", "status": "completed", "input": `{"command":"go test"}`, "output": "FAIL", "exit": exit})
	l.add("tool_call", payload{"id": "b", "title": "switchboard_open_pull_request", "kind": "other", "status": "failed", "input": `{}`, "output": "refused"})
	l.add("pull_request", payload{"repo": "shop", "number": 7, "title": "LABEL-TITLE", "url": "https://LABEL-URL"})
	l.add("pull_request", payload{"repo": "shop", "number": 8, "title": "An agent's", "from": "t00000000c2"})
	l.add("consult", payload{"child": "t00000000c3", "stage": "tester", "state": "working"})
	l.say("It's fixed.")
	l.stop("end_turn")
	l.add("consult", payload{"child": "t00000000c3", "stage": "tester", "state": "reported", "verdict": "pass"})
	l.add("pr_status", payload{"repo": "shop", "number": 7, "state": "open", "checks": "failing", "changes_requested": true})
	l.add("context_cleared", payload{})
	l.turn("Next", "Done.")
	l.add("pr_status", payload{"repo": "shop", "number": 7, "state": "merged", "checks": "LABEL-CHECKS"})
	rows, _ := buildRows(l, DefaultTrainingOptions())
	o := rows[0].t.Outcome
	if len(o.PullRequests) != 1 || o.PullRequests[0].State != "merged" || o.PullRequests[0].Checks != "unknown" || o.PullRequests[0].ChangesRequested {
		t.Errorf("requests: %+v", o.PullRequests)
	}
	if fmt.Sprint(o.Stages) != "[{tester pass}]" || o.CommandFailures != 1 || o.ToolFailures != 1 {
		t.Errorf("outcome: %+v", o)
	}
	if n := rows[1].t.Outcome; n.PullRequests != nil || n.Stages != nil {
		t.Errorf("the next row has them too: %+v", n)
	}
	whole, _ := rows[0].t.Marshal()
	rows[0].t.Outcome = trajectory.Outcome{}
	input, _ := rows[0].t.Marshal()
	if bytes.Contains(whole, []byte("LABEL-")) {
		t.Errorf("a label's text is in the row: %s", whole)
	}
	for _, label := range []string{"merged", "tester", "pass"} {
		if bytes.Contains(input, []byte(label)) {
			t.Errorf("the label %q is outside outcome: %s", label, input)
		}
	}
}

func TestTrainingEffortAndModels(t *testing.T) {
	l := &chatLog{}
	l.turn("First", "One.")
	l.add("effort", payload{"from": "low", "to": "high"})
	l.turn("Second", "Two.")
	rows, _ := buildRows(l, DefaultTrainingOptions())
	if r := rows[0].t; r.Effort != "low" || !hasGap(r, trajectory.EffortChanged) {
		t.Errorf("effort %s, %v", r.Effort, r.Fidelity.Gaps)
	}
	for _, c := range []struct {
		in, out []string
		want    bool
	}{{nil, nil, true}, {[]string{"model-a"}, nil, true}, {[]string{"pv_0123456789/model-a"}, nil, true}, {[]string{"model-b"}, nil, false},
		{nil, []string{"model-a"}, false}, {[]string{"model-a"}, []string{"pv_0123456789/model-a"}, false}} {
		if got := (TrainingOptions{IncludeModels: c.in, ExcludeModels: c.out}).takesModel("model-a"); got != c.want {
			t.Errorf("include %v, exclude %v: %v", c.in, c.out, got)
		}
	}
}

func dataset(t *testing.T) (*trajectory.Dataset, *os.File) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return trajectory.NewDataset(f), f
}

// Secrets in the forms tools and code write them, each as it is and in JSON kept as a string, and
// what's near them left as it was.
func TestTrainingRedactsSecretForms(t *testing.T) {
	const known = `żółw/a"b\c<d`
	red := trajectory.Redactor{Scrub: ScrubSecrets, Secrets: []string{known}}
	python := func(s string) string { // (as Python's json.dumps writes it)
		var b strings.Builder
		for _, r := range strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) {
			switch {
			case r == '\n':
				b.WriteString(`\n`)
			case r > 126:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	goJSON := func(s string) string {
		b, _ := json.Marshal(s)
		return string(b[1 : len(b)-1])
	}
	php := func(s string) string { return strings.ReplaceAll(python(s), "/", `\/`) }
	for _, c := range [][2]string{ // (V7x is the secret's)
		{`{"Authorization":"V7x-9"}`, `{"Authorization":"<SECRET>"}`},
		{`{"Authorization": "Custom V7x-9"}`, `{"Authorization": "Custom <SECRET>"}`},
		{"{\"password\":\n  \"V7x\"}", "{\"password\":\n  \"<SECRET>\"}"},
		{"secret:\n  V7x\nnext: 1", "secret:\n  <SECRET>\nnext: 1"},
		{`DB_PASSWORD="V7x tail" run`, `DB_PASSWORD="<SECRET>" run`},
		{`{"token":["V7x","V7xb"],"n":1}`, `{"token":["<SECRET>","<SECRET>"],"n":1}`},
		{`{"password":{"current":"V7x","at":null}}`, `{"password":{"current":"<SECRET>","at":null}}`},
		{`["deploy","--token","V7x","ok"]`, `["deploy","--token","<SECRET>","ok"]`},
		{`{"name":"API_TOKEN","value":"V7x"}`, `{"name":"API_TOKEN","value":"<SECRET>"}`},
		{`{"value":"V7x","name":"API_TOKEN"}`, `{"value":"<SECRET>","name":"API_TOKEN"}`},
		{"- name: API_TOKEN\n  value: V7x\n", "- name: API_TOKEN\n  value: <SECRET>\n"},
		{`password := "V7x"`, `password := "<SECRET>"`},
		{`if password == "V7x" {`, `if password == "<SECRET>" {`},
		{`:password => "V7x",`, `:password => "<SECRET>",`},
		{`const token: Str = "V7x";`, `const token: Str = "<SECRET>";`},
		{`token: V7x=`, `token: <SECRET>`},
		{`SECRET_KEY = b'V7x'`, `SECRET_KEY = b'<SECRET>'`},
		{`jwtSecret := []byte("V7x")`, `jwtSecret := []byte("<SECRET>")`},
		{`const apiKey string = "V7x"`, `const apiKey string = "<SECRET>"`},
		{`const API_KEY: &str = "V7x";`, `const API_KEY: &str = "<SECRET>";`},
		{`Cookie: theme=dark; sid=V7x`, `Cookie: <SECRET>`},
		{`{"name":"API_TOKEN","type":"env","value":"V7x"}`, `{"name":"API_TOKEN","type":"env","value":"<SECRET>"}`},
		{"db:\n  password: |\n    V7x\n    V7x-2\n  user: mia", "db:\n  password: |\n    <SECRET>\n  user: mia"},
		{"password: | # note\r\n  V7x\r\nuser: mia", "password: | # note\r\n  <SECRET>\r\nuser: mia"},
		{"args:\n  - --token\n  - V7x\n  - --quiet", "args:\n  - --token\n  - <SECRET>\n  - --quiet"},
		{`**Password:** V7x`, `**Password:** <SECRET>`},
		{`<string name="api_key">V7x</string>`, `<string name="api_key"><SECRET></string>`},
		{`os.Setenv("API_TOKEN", "V7x")`, `os.Setenv("API_TOKEN", "<SECRET>")`},
		{`define('DB_PASSWORD', 'V7x');`, `define('DB_PASSWORD', '<SECRET>');`},
		{"FROM x\nENV DB_PASSWORD V7x\n", "FROM x\nENV DB_PASSWORD <SECRET>\n"},
		{`%7B%22password%22%3A+%22V7x%22%7D`, `%7B%22password%22%3A+%22<SECRET>%22%7D`},
		{`<token>V7x</token>`, `<token><SECRET></token>`},
		{"secret := \"V7x\"\nx := secret + \"</a>\"", "secret := \"<SECRET>\"\nx := secret + \"</a>\""},
		{`run --token --verbose`, ""},
		{`don't use password='V7x'`, `don't use password='<SECRET>'`},
		{"x = 1 \"\npassword=\"V7x\"", "x = 1 \"\npassword=\"<SECRET>\""},
		{`postgres://app:V7x@db:5432/shop`, `postgres://app:<SECRET>@db:5432/shop`},
		{`żółw/a&#34;b&#x5c;c&#60;d`, `<SECRET>`},
		{"Set `token:` to it.\n\nRun `make deploy` and", ""},
		{"body := `{\"password\":` + quote(pw) + `,\"user\":1}`", ""},
		{`body := "{\"token\":" + quote(t) + ",\"n\":1}"`, ""},
		{`const body = '{"token":"' + next() + '"}'`, ""},
		{`{"url":"http://localhost:3000/","email":"ann@example.com"}`, ""},
		{`http://localhost:5173/@vite/client`, ""},
		{`"password":"'"V7x"'"`, `"password":"<SECRET>"'"`},
		{`say ` + known + ` twice`, `say <SECRET> twice`},
		{`{&quot;password&quot;:&quot;V7x&quot;}`, `{&quot;password&quot;:&quot;<SECRET>&quot;}`},
		{`%7B%22password%22%3A%22V7x%22%7D`, `%7B%22password%22%3A%22<SECRET>%22%7D`},
		{`<db><password>V7x</password></db>`, `<db><password><SECRET></password></db>`},
		{`q=%C5%BC%C3%B3%C5%82w%2Fa%22b%5Cc%3Cd&n=1`, `q=<SECRET>&n=1`},
		{`żółw/a&quot;b\c&lt;d`, `<SECRET>`},
		{`{"password":null,"user":"mia"}`, ""},
		{`100%25 of it &amp; more`, ""},
		{`{"password":"","user":"mia"}`, ""},
		{`if password == "" {`, ""},
		{`token := next()`, ""},
		{`{"max_tokens":5,"name":"mia","value":"blue"}`, ""},
		{`a path C:\temp\new and a \"quote\"`, ""},
	} {
		in, want := c[0], c[1]
		if want == "" {
			want = in
		}
		for name, write := range map[string]func(string) string{"go": goJSON, "python": python, "php": php} {
			text, expected := in, want
			for depth := range 4 {
				got := red.Text(text)
				if got != expected && got != strings.NewReplacer(`\u003cSECRET\u003e`, "<SECRET>", `\\u003cSECRET\\u003e`, "<SECRET>", `\\\\u003cSECRET\\\\u003e`, "<SECRET>").Replace(expected) {
					t.Errorf("%s, %d strings deep in %s: %s\n got %s\nwant %s", in, depth, name, text, got, expected)
					break
				}
				text, expected = write(text), write(expected)
			}
		}
	}
}

// A secret is redacted where it can be; a row that still has one is left out whole.
func TestTrainingSecretsNeverGetOut(t *testing.T) {
	canary, shape := "canary"+"-7731", "dop_v1_"+strings.Repeat("b", 40)
	red := trajectory.Redactor{Scrub: ScrubSecrets, Secrets: []string{canary}}
	set, _ := dataset(t)
	l := &chatLog{}
	l.ask("Use " + canary + " and password=" + canary)
	l.start()
	l.call("a", "switchboard_x", "other", `{"token":"`+canary+`","note":"`+canary+` in /home/ana/app"}`, "signed in as "+canary)
	l.say("Done with " + canary)
	l.stop("end_turn")
	l.add("context_cleared", payload{})
	l.ask("Another")
	l.start()
	l.call("b", "switchboard_x", "other", `{"a":1}`, "key "+shape)
	l.say("Done.")
	l.stop("end_turn")
	rows, _ := buildRows(l, DefaultTrainingOptions())
	var got []string
	for _, r := range rows {
		dropped, err := addTrainingRow(set, r, red, DefaultTrainingOptions())
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, dropped)
	}
	if fmt.Sprintf("%q", got) != `["" "secret_survived"]` {
		t.Errorf("dropped %q", got)
	}
	var out bytes.Buffer
	if _, err := set.Finish(&out, 1, 0, func(r *trajectory.Trajectory) {
		if r.Fidelity.Level != trajectory.Degraded || !slices.Contains(r.Fidelity.Gaps, trajectory.TargetRedacted) {
			t.Errorf("fidelity %+v", r.Fidelity)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{canary, shape, "/home/ana", secretMark} {
		if strings.Contains(out.String(), leak) {
			t.Errorf("%s got out: %s", leak, out.String())
		}
	}
}

// A stored tool conversation goes all the way to Glimmer's text, its calls trained on.
func TestTrainingRowRendersForGlimmer(t *testing.T) {
	l := &chatLog{}
	l.ask("Which requests are open?")
	l.start()
	l.call("a", "switchboard_list_pull_requests", "other", `{"state":"open"}`, "#7 Fix the cart")
	l.say("One: the cart.")
	l.stop("end_turn")
	l.ask("Run the tests")
	l.start()
	l.call("b", "go test ./...", "execute", `{"command":"go test ./..."}`, "ok")
	l.say("They pass.")
	l.stop("end_turn")
	rows, _ := buildRows(l, DefaultTrainingOptions())
	r := &rows[0].t
	r.FamilyID, r.Split = "family_1", trajectory.Train
	got, err := glimmer.Render(r, glimmer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	text, trained := []rune(got.Text), ""
	for _, s := range got.Spans {
		trained += string(text[s[0]:s[1]])
	}
	if !strings.Contains(trained, `<atem:parameter name="state">open</atem:parameter>`) || !strings.Contains(trained, "One: the cart.") || strings.Contains(trained, "#7 Fix") {
		t.Errorf("trained on: %s", trained)
	}
	if got.Turns != 1 || got.OfTurns != 2 { // (the command's tool name isn't stored)
		t.Errorf("%d of %d turns", got.Turns, got.OfTurns)
	}
}

func TestTrainingOpenAIFunctionToolCallObject(t *testing.T) {
	obj := `{"type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}`
	for _, s := range []string{obj, "[" + obj + "]"} {
		if !isToolCallJSON(s) {
			t.Errorf("isToolCallJSON missed %s", s)
		}
	}
	if isToolCallJSON(`{"type":"function","function":{"description":"about functions"}}`) {
		t.Error("non-call function object flagged as tool call")
	}
}
