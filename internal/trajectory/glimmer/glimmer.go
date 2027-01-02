// Package glimmer renders trajectories for Muse Glimmer 1.5: a Go port of the parts of its chat
// template they need (meta-models/Muse-Glimmer-1.5-30B, chat_template.jinja at revision 4bc2b40,
// Apache-2.0). testdata/golden.json is that template's own output for the same rows.
package glimmer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/trajectory"
)

// Format names the output: the template and its revision.
const Format = "muse-glimmer-1.5@4bc2b40"

type Options struct {
	// Effort is used for a row that names none, or one the template doesn't have ("": such a row
	// is refused; the template itself would take xhigh).
	Effort string
	// CutoffDate is the template's default when "".
	CutoffDate string
}

// Rendered is a row as the model reads it. Spans are the parts to train on, [from, to) in
// characters (code points) of Text: the template's own mask.
type Rendered struct {
	Format    string           `json:"format"`
	AttemptID string           `json:"attempt_id"`
	FamilyID  string           `json:"family_id"`
	Split     string           `json:"split"`
	Text      string           `json:"text"`
	Spans     [][2]int         `json:"train_spans"`
	Turns     int              `json:"turns"`    // rendered
	OfTurns   int              `json:"of_turns"` // ... of the row's
	InputGaps []trajectory.Gap `json:"input_gaps"`
}

var strength = map[string]string{"low": "8", "medium": "32", "high": "256", "xhigh": "512"}

// Render renders the row's turns up to the first that didn't complete or whose calls or answers
// aren't whole: nothing damaged is ever taught. It refuses a row with no turn before that, and
// checks its own result (Check).
func Render(t *trajectory.Trajectory, opts Options) (*Rendered, error) {
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("malformed: %w", err)
	}
	effort := t.Effort
	if strength[effort] == "" {
		effort = opts.Effort
	}
	if strength[effort] == "" {
		return nil, fmt.Errorf("effort %q: the template has low, medium, high and xhigh", t.Effort)
	}
	msgs, turns, why := usable(t)
	if turns == 0 {
		return nil, errors.New("its first turn can't be trained on: " + why)
	}
	known := map[string]bool{}
	for _, tool := range t.Tools {
		known[tool.Name] = true
	}
	for _, m := range msgs {
		for _, c := range m.ToolCalls {
			if len(known) > 0 && !known[c.Name] {
				return nil, fmt.Errorf("call %s: %s isn't one of the row's tools", c.ID, c.Name)
			}
		}
	}

	w := &writer{}
	w.add("<|begin_of_text|>", false)
	instructions := ""
	if msgs[0].Role == "system" {
		instructions, msgs = msgs[0].Content, msgs[1:]
	}
	system, err := systemText(instructions, t.Tools, strength[effort], t.Provenance.Day, opts.CutoffDate)
	if err != nil {
		return nil, err
	}
	w.add("<|start|>system<|message|>"+system+"<|eot|>", false)
	names := map[string]string{}
	for i, m := range msgs {
		switch m.Role {
		case "user":
			w.add("<|start|>user<|message|>"+esc(m.Content)+"<|eot|>", false)
		case "tool":
			name := names[m.ToolCallID]
			w.add("<|start|>tool "+escHeader(name)+`<|message|><tool_output name="`+escAttr(name)+"\">\n"+esc(m.Content)+"\n</tool_output><|eot|>", false)
		case "assistant":
			end := "<|eot|>"
			if i+1 < len(msgs) && msgs[i+1].Role == "assistant" {
				end = "<|eom|>"
			}
			if m.Reasoning != "" {
				w.add("<|start|>assistant to=self<|message|>"+esc(m.Reasoning)+"<|eom|>", true)
			}
			if len(m.ToolCalls) == 0 {
				w.add("<|start|>assistant to=user<|message|>"+esc(m.Content)+"<|eot|>", true)
				continue
			}
			if m.Content != "" {
				w.add("<|start|>assistant to=commentary<|message|>"+esc(m.Content)+"<|eom|>", true)
			}
			for j, c := range m.ToolCalls {
				names[c.ID] = c.Name
				call, err := atem(c)
				if err != nil {
					return nil, fmt.Errorf("call %s: %w", c.ID, err)
				}
				w.add("<|start|>assistant to="+escHeader(c.Name)+"<|message|>"+call, true)
				if j < len(m.ToolCalls)-1 {
					w.add("<|eom|>", true)
				} else {
					w.add(end, true)
				}
			}
		}
	}
	r := &Rendered{Format: Format, AttemptID: t.AttemptID, FamilyID: t.FamilyID, Split: t.Split, Text: w.text.String(), Spans: w.spans,
		Turns: turns, OfTurns: len(t.Turns), InputGaps: []trajectory.Gap{}}
	for _, g := range t.Fidelity.Gaps {
		if !g.Target() {
			r.InputGaps = append(r.InputGaps, g)
		}
	}
	if err := Check(t, r); err != nil {
		return nil, err
	}
	return r, nil
}

// usable are the messages of the turns before the first one that can't be trained on, and why
// that one can't.
func usable(t *trajectory.Trajectory) (msgs []trajectory.Message, turns int, why string) {
	for i, turn := range t.Turns {
		if !turn.Completed() {
			return t.Messages[:turn.First], i, "it ended with " + turn.StopReason
		}
		for _, g := range turn.Gaps {
			if g.Target() {
				return t.Messages[:turn.First], i, string(g)
			}
		}
	}
	return t.Messages, len(t.Turns), ""
}

type writer struct {
	text  strings.Builder
	chars int
	spans [][2]int
}

func (w *writer) add(s string, train bool) {
	from := w.chars
	w.text.WriteString(s)
	w.chars += utf8.RuneCountInString(s)
	if !train {
		return
	}
	if n := len(w.spans); n > 0 && w.spans[n-1][1] == from {
		w.spans[n-1][1] = w.chars
		return
	}
	w.spans = append(w.spans, [2]int{from, w.chars})
}

var (
	escaper     = strings.NewReplacer("<|", "< |", "<image>", "< image>", "<video>", "< video>")
	attrEscaper = strings.NewReplacer("&", "&amp;", `"`, "&quot;", "'", "&#39;", "<", "&lt;", ">", "&gt;")
	effortWords = []string{"Reasoning effort", "Reasoning strength", "Reasoning Effort", "Reasoning Strength",
		"reasoning effort", "reasoning strength", "REASONING EFFORT", "REASONING STRENGTH"}
)

func esc(s string) string       { return escaper.Replace(s) }
func escHeader(s string) string { return strings.NewReplacer("\r", " ", "\n", " ").Replace(esc(s)) }
func escAttr(s string) string   { return attrEscaper.Replace(escHeader(s)) }

// atem is one call in the model's format.
func atem(c trajectory.ToolCall) (string, error) {
	args, err := trajectory.ParseObject(c.Arguments)
	if err != nil {
		return "", fmt.Errorf("arguments: %w", err)
	}
	var b strings.Builder
	b.WriteString("<atem:function_calls>\n<atem:invoke name=\"" + escAttr(c.Name) + "\">\n")
	for i, v := range args.Values {
		s, err := argument(v)
		if err != nil {
			return "", fmt.Errorf("argument %s: %w", args.Keys[i], err)
		}
		if strings.Contains(s, "</atem:") { // (not escaped by the template, and read with regular expressions)
			return "", fmt.Errorf("argument %s holds the format's own closing tag", args.Keys[i])
		}
		b.WriteString(`<atem:parameter name="` + escAttr(args.Keys[i]) + `">` + s + "</atem:parameter>\n")
	}
	b.WriteString("</atem:invoke>\n</atem:function_calls>")
	return b.String(), nil
}

func argument(v trajectory.Value) (string, error) {
	if v.Kind == trajectory.String {
		return esc(v.Text), nil
	}
	s, err := pyJSON(v)
	return esc(s), err
}

// pyJSON is v as Python's json.dumps(v, ensure_ascii=False) writes it. (A number, true, false
// and null on their own read the same in the template.)
func pyJSON(v trajectory.Value) (string, error) {
	var b strings.Builder
	err := writePy(&b, v)
	return b.String(), err
}

func writePy(b *strings.Builder, v trajectory.Value) error {
	switch v.Kind {
	case trajectory.Null:
		b.WriteString("null")
	case trajectory.Bool:
		b.WriteString(strconv.FormatBool(v.Bool))
	case trajectory.Number:
		s, err := pyNumber(v.Text)
		if err != nil {
			return err
		}
		b.WriteString(s)
	case trajectory.String:
		pyString(b, v.Text)
	case trajectory.Array, trajectory.Object:
		open, end := "[", "]"
		if v.Kind == trajectory.Object {
			open, end = "{", "}"
		}
		b.WriteString(open)
		for i, x := range v.Values {
			if i > 0 {
				b.WriteString(", ")
			}
			if v.Kind == trajectory.Object {
				pyString(b, v.Keys[i])
				b.WriteString(": ")
			}
			if err := writePy(b, x); err != nil {
				return err
			}
		}
		b.WriteString(end)
	}
	return nil
}

// pyNumber is a JSON number as Python prints it once read: an integer as it is, a float in its
// shortest form, with an exponent below 1e-4 and from 1e16 on.
func pyNumber(s string) (string, error) {
	if !strings.ContainsAny(s, ".eE") {
		if s == "-0" {
			return "0", nil
		}
		return s, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "", fmt.Errorf("the number %s is out of range", s)
	}
	if a := math.Abs(f); a != 0 && (a < 1e-4 || a >= 1e16) {
		return strconv.FormatFloat(f, 'e', -1, 64), nil
	}
	out := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(out, ".") {
		out += ".0"
	}
	return out, nil
}

func pyString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20:
			fmt.Fprintf(b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}

func systemText(instructions string, tools []trajectory.Tool, effort, day, cutoff string) (string, error) {
	if cutoff == "" {
		cutoff = "2026-02-28"
	}
	parts := []string{"You are an open source large language model trained by Meta Superintelligence Labs", "Knowledge cutoff: " + cutoff + "."}
	if day != "" {
		parts = append(parts, "Current date: "+day+".")
	}
	instructions = esc(instructions)
	for i := 0; i < len(effortWords); i += 2 {
		instructions = strings.ReplaceAll(instructions, effortWords[i], effortWords[i+1])
	}
	if instructions != "" {
		parts = append(parts, instructions)
	}
	if len(tools) > 0 {
		s, err := toolText(tools)
		if err != nil {
			return "", err
		}
		parts = append(parts, s)
	}
	if !strings.Contains(strings.ToLower(instructions), "reasoning strength:") {
		parts = append(parts, "Reasoning strength: "+effort+".")
	}
	recipients := "Use the appropriate recipient for each message:\n\n" +
		"- \"self\": private reasoning and tool planning.\n" +
		"- \"commentary\": user-visible intermediate updates while the assistant will continue working, including messages sent to the user before or between tool calls.\n"
	valid := []string{`"self"`, `"commentary"`}
	if len(tools) > 0 {
		recipients += "- \"tool\" or \"[tool name]\": the name of the tool to call.\n"
		valid = append(valid, `"`+escHeader("[func_name] (e.g., "+tools[0].Name+")")+`"`)
	}
	recipients += "- \"user\": messages that end the assistant turn, such as a completed response or clarification question that waits for the user's reply; do not use for pre-tool updates or partial responses.\n" +
		"\n# Valid recipients: " + strings.Join(append(valid, `"user"`), ", ") + "."
	return strings.Join(append(parts, recipients), "\n\n"), nil
}

const (
	toolsBefore = `In this environment you have access to a set of tools you can use to answer the user's question.

You can invoke a function by writing a "<atem:function_calls>" block like the following:
<atem:function_calls>
<atem:invoke name="$FUNCTION_NAME">
<atem:parameter name="$PARAMETER_NAME">$PARAMETER_VALUE</atem:parameter>
...
</atem:invoke>
</atem:function_calls>

String and scalar parameters should be specified as is, while lists and objects should use JSON format. Note that spaces for string values are not stripped. The output is not expected to be valid XML and is parsed with regular expressions.
Here are the functions available in JSONSchema format:
// Tool metadata
{"name": "", "description": ""}
// Function schemas`
	toolsAfter = `

Here are examples of how to call functions in the tool set. To make parallel tool calls, emit each call as its own message (one tool call per message) in consecutive messages, as shown below:
(If the tool namespace is not specified, invoke the function directly as ` + "`example_function_name_1` rather than `example_tool_name_1.example_function_name_1`" + `)

to=example_tool_name_1.example_function_name_1

<atem:function_calls>
<atem:invoke name="example_tool_name_1.example_function_name_1">
<atem:parameter name="example_parameter_1">value_1</atem:parameter>
</atem:invoke>
</atem:function_calls>

to=example_tool_name_2.example_function_name_2

<atem:function_calls>
<atem:invoke name="example_tool_name_2.example_function_name_2">
<atem:parameter name="example_parameter_2">This is the value for the second parameter
that can span
"multiple" lines
</atem:parameter>
<atem:parameter name="example_parameter_3">value_3</atem:parameter>
</atem:invoke>
</atem:function_calls>

Tool Use Constraints:
You can only invoke one tool call in a single message. To invoke multiple tools in parallel, emit them across separate messages in the same assistant turn, one per message.`
)

func toolText(tools []trajectory.Tool) (string, error) {
	var b strings.Builder
	b.WriteString(toolsBefore)
	for _, t := range tools {
		params := `{"type": "object", "properties": {}, "additionalProperties": false}`
		if raw := bytes.TrimSpace(t.Parameters); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			v, err := trajectory.ParseObject(raw)
			if err != nil {
				return "", fmt.Errorf("tool %s: parameters: %w", t.Name, err)
			}
			if len(v.Keys) > 0 {
				if !slices.Contains(v.Keys, "additionalProperties") {
					v.Keys = append(v.Keys, "additionalProperties")
					v.Values = append(v.Values, trajectory.Value{Kind: trajectory.Bool})
				}
				if params, err = pyJSON(v); err != nil {
					return "", fmt.Errorf("tool %s: parameters: %w", t.Name, err)
				}
			}
		}
		var name, desc strings.Builder
		pyString(&name, t.Name)
		pyString(&desc, t.Description)
		b.WriteString("\n{\"name\": " + esc(name.String()) + ", \"description\": " + esc(desc.String()) + ", \"parameters\": " + esc(params) + "}")
	}
	b.WriteString(toolsAfter)
	return b.String(), nil
}

// Marshal is the line of a rendered row.
func (r *Rendered) Marshal() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(r)
	return b.Bytes(), err
}
