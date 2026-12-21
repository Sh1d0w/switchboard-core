package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Questions for the user come in a few shapes, so the apps can offer the right control:
// one of a few described options (click one), several of them (tick, then send), yes or no,
// or free text. Unless the agent says otherwise, the user can always answer in their own
// words instead.

type AskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

type Ask struct {
	Kind       string      `json:"kind"` // choice | multi | confirm | text
	Options    []AskOption `json:"options,omitempty"`
	AllowOther bool        `json:"allow_other"`
	// a memory tidy's question about one of the user's rules: the rule's exact line and the
	// proposed wording, which the server applies itself when the user answers (memtidy.go)
	Rule     string `json:"rule,omitempty"`
	UpdateTo string `json:"update_to,omitempty"`
	// PR: the question asks the user to let the agent take one pull request out of draft or
	// merge it. A plain Yes to it is the user's say-so for that request alone (askgrant.go).
	PR *store.AskedPR `json:"pull_request,omitempty"`
	// Network: the question asks the user to let this chat reach one host the project's
	// allowlist refused. The server builds the card from its own block record and applies the
	// answer itself (netask.go); the agent's question text and options never reach the card.
	Network *AskNetwork `json:"network,omitempty"`
	// WorkflowQuestion: a workflow run's question (wq_…), put by the server; its answer goes to
	// the run (workflows.go), not to an agent.
	WorkflowQuestion string `json:"workflow_question,omitempty"`
}

// AskNetwork is a network request's subject: the exact host the chat's proxy refused.
type AskNetwork struct {
	Host string `json:"host"`
}

var askSchema = obj(map[string]any{
	"question": str("The question, in one or two sentences. Put the choices in options, not here."),
	"kind": map[string]any{"type": "string", "enum": []string{"choice", "multi", "confirm", "text"},
		"description": "choice: pick one option; multi: pick any number; confirm: yes or no; text: a free answer. Default: choice when options are given, else text."},
	"options": map[string]any{"type": "array", "minItems": 2, "maxItems": 6,
		"description": "For choice and multi: 2 to 6 options, each a short label and a one-line description of what it means or costs; mark your recommendation.",
		"items": obj(map[string]any{
			"label":       str("A few words, e.g. 'PostgreSQL'"),
			"description": str("One line: what choosing it means"),
			"recommended": map[string]any{"type": "boolean", "description": "Your suggestion (at most one)"},
		}, "label")},
	"allow_other":  map[string]any{"type": "boolean", "description": "Let the user answer in their own words too (default true)"},
	"pull_request": prAskSchema(),
	"network": obj(map[string]any{
		"host": str("The exact host the project's allowlist refused, e.g. 'api.example.com'"),
	}, "host"),
}, "question")

// prAskSchema: the subject of a yes/no question that asks for one pull request action.
func prAskSchema() map[string]any {
	s := obj(map[string]any{
		"repo":   str("Repository name; optional if the project has one"),
		"number": map[string]any{"type": "integer", "description": "The pull request / merge request number"},
		"action": map[string]any{"type": "string", "enum": []string{"ready", "merge"},
			"description": "ready: take it out of draft (ready for review); merge: merge it (taking it out of draft first if it is one)"},
	}, "number", "action")
	s["description"] = "Only with kind confirm, to ask the user to let you act on one pull request you may not touch on your own: " +
		"their Yes then permits exactly this action on exactly this request, once, in the turn their answer starts (nothing else — no other request, no push). " +
		"Say the same thing in the question itself."
	return s
}

// parseAsk reads ask_user's arguments into the question and how it's answered.
func parseAsk(raw json.RawMessage) (string, Ask, error) {
	var in struct {
		Question   string         `json:"question"`
		Kind       string         `json:"kind"`
		Options    []AskOption    `json:"options"`
		AllowOther *bool          `json:"allow_other"`
		PR         *store.AskedPR `json:"pull_request"`
		Network    *AskNetwork    `json:"network"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", Ask{}, fmt.Errorf("bad arguments: %v", err)
	}
	if in.Network != nil { // a network request: the card is the server's, not the agent's (netask.go)
		host := strings.ToLower(strings.TrimSpace(in.Network.Host))
		host = strings.TrimSuffix(host, ".")
		if !netAskHostOK(host) {
			return "", Ask{}, fmt.Errorf("network needs an exact host name (no wildcards, presets, ports, paths or addresses)")
		}
		return "", Ask{Kind: "choice", AllowOther: false, Network: &AskNetwork{Host: host}}, nil
	}
	q := strings.TrimSpace(in.Question)
	if q == "" || len(q) > 2000 {
		return "", Ask{}, fmt.Errorf("the question must be 1 to 2000 characters")
	}
	a := Ask{Kind: in.Kind, AllowOther: in.AllowOther == nil || *in.AllowOther}
	if a.Kind == "" {
		a.Kind = "text"
		if len(in.Options) > 0 {
			a.Kind = "choice"
		}
		if in.PR != nil {
			a.Kind = "confirm"
		}
	}
	if in.PR != nil {
		if a.Kind != "confirm" {
			return "", Ask{}, fmt.Errorf("pull_request goes with kind confirm: the user's Yes is what permits the action")
		}
		if in.PR.Number <= 0 {
			return "", Ask{}, fmt.Errorf("pull_request needs the request's number")
		}
		if in.PR.Action != "ready" && in.PR.Action != "merge" {
			return "", Ask{}, fmt.Errorf("pull_request action is ready or merge")
		}
		a.PR = &store.AskedPR{Repo: strings.TrimSpace(in.PR.Repo), Number: in.PR.Number, Action: in.PR.Action}
	}
	switch a.Kind {
	case "text":
		a.AllowOther = true
	case "confirm":
		a.Options = nil
	case "choice", "multi":
		if len(in.Options) < 2 || len(in.Options) > 6 {
			return "", Ask{}, fmt.Errorf("%s needs 2 to 6 options", a.Kind)
		}
		seen, recommended := map[string]bool{}, false
		for _, o := range in.Options {
			o.Label = oneLine(o.Label, 80)
			o.Description = oneLine(o.Description, 300)
			if o.Label == "" || seen[strings.ToLower(o.Label)] {
				return "", Ask{}, fmt.Errorf("each option needs a label of its own")
			}
			if strings.Contains(o.Label, ";") { // it separates several choices in the answer
				return "", Ask{}, fmt.Errorf("option labels can't contain ';'")
			}
			seen[strings.ToLower(o.Label)] = true
			o.Recommended = o.Recommended && !recommended
			recommended = recommended || o.Recommended
			a.Options = append(a.Options, o)
		}
	default:
		return "", Ask{}, fmt.Errorf("kind is choice, multi, confirm or text")
	}
	return q, a, nil
}

// answer checks a user's answer against how the question asked for one and returns it as
// the agent reads it. Several choices arrive one per line.
func (a Ask) answer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("the answer is empty")
	}
	isOption := func(s string) bool {
		for _, o := range a.Options {
			if o.Label == s {
				return true
			}
		}
		return false
	}
	switch a.Kind {
	case "confirm":
		if raw == "Yes" || raw == "No" || a.AllowOther {
			return raw, nil
		}
	case "choice":
		if isOption(raw) || a.AllowOther {
			return raw, nil
		}
	case "multi":
		var picked []string
		for _, l := range strings.Split(raw, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				if !isOption(l) && !a.AllowOther {
					return "", fmt.Errorf("%q isn't one of the options", l)
				}
				picked = append(picked, l)
			}
		}
		return strings.Join(picked, "; "), nil
	default:
		return raw, nil
	}
	return "", fmt.Errorf("pick one of the options")
}

// oneLine makes s one line of at most n bytes (whole characters), without control
// characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)), " ")
	if len(s) > n {
		cut := n
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = strings.TrimSpace(s[:cut])
	}
	return s
}
