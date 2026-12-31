package core

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// @model mentions: the user picks a model (and so its account) in the message they write.
// In the coordinator a mention means "run that work on exactly this model"; a new chat's
// first message starts the chat on it; in any other chat it asks a consult agent on it
// (consult.go), and the chat keeps its own model. Either way the transcript keeps the text
// as typed, with a snapshot of each mention, and the agent gets each token replaced by what
// it names (never a bare "@x" OpenCode could take for a file). What a token is, and where it
// counts, the apps and this file read off one table: docs/site/reference/fixtures/mentions.json.

// Mention is a model the user mentioned: its id and the token as it is in the message
// ("@Opus 5.5 · Work"). An empty Text (swbctl) has the server write the token and append it.
type Mention struct {
	ModelID string `json:"model_id"`
	Text    string `json:"text"`
}

// MentionSnap is what the user_message event keeps of a mention, so the transcript can show
// it after the model or its account is gone.
type MentionSnap struct {
	ModelID    string `json:"model_id"`
	Text       string `json:"text"`
	Label      string `json:"label"`
	ProviderID string `json:"provider_id"`
	Provider   string `json:"provider"`
}

const (
	maxMentions    = 10
	maxMentionText = 120
	mentionHint    = "To run work on a model the user mentioned, pass its id as spawn_agent's `model` (left out, the first agent you start runs the one model mentioned)."
)

// mentionPlan is a message's checked mentions: the text (with tokens the server wrote) and
// the model a non-coordinator chat asks as a consult agent, or a new one starts on ("" none).
type mentionPlan struct {
	text     string
	snaps    []MentionSnap
	switchTo string
}

// planMentions checks a message's mentions for chat t (which may not be stored yet) before
// anything happens: at most ten, tokens starting with @ (120 characters at most), models
// that exist and can run an agent, one model per token, and in a chat other than the
// coordinator one model at most. A mention whose token isn't in the message is dropped.
func (e *Engine) planMentions(t *store.Thread, text string, ms []Mention) (*mentionPlan, error) {
	plan := &mentionPlan{text: text}
	if len(ms) == 0 {
		return plan, nil
	}
	if len(ms) > maxMentions {
		return nil, fmt.Errorf("at most %d mentions in a message", maxMentions)
	}
	choices, err := e.modelChoices()
	if err != nil {
		return nil, err
	}
	byID := map[string]modelChoice{}
	for _, c := range choices {
		byID[c.ID] = c
	}
	tokenOf := map[string]string{} // token → model id
	for _, m := range ms {
		id := strings.TrimSpace(m.ModelID)
		if !modelIDRe.MatchString(id) { // (ids reach the agent's instructions)
			return nil, fmt.Errorf("%q isn't a model id", m.ModelID)
		}
		c, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("the mentioned model %q is no longer available; pick another", m.ModelID)
		}
		if c.noTools() || c.embedding() {
			return nil, fmt.Errorf("%s can't run an agent (no tools, or an embedding model); pick another", c.label())
		}
		tok := m.Text
		if tok == "" { // the server writes it, as the apps do
			tok = mentionToken(c, choices)
			if !hasToken(plan.text, tok) {
				plan.text = strings.TrimLeft(strings.TrimRight(plan.text, " ")+" "+tok, " ")
			}
		}
		if !strings.HasPrefix(tok, "@") || len([]rune(tok)) > maxMentionText || len([]rune(tok)) < 2 {
			return nil, fmt.Errorf("a mention is the token as typed: it starts with @ and has at most %d characters", maxMentionText)
		}
		if prev, ok := tokenOf[tok]; ok {
			if prev != c.ID {
				return nil, fmt.Errorf("%q is mentioned as two different models", tok)
			}
			continue
		}
		if !hasToken(plan.text, tok) { // edited away in the composer: not a mention any more
			continue
		}
		tokenOf[tok] = c.ID
		plan.snaps = append(plan.snaps, MentionSnap{ModelID: c.ID, Text: tok, Label: c.label(), ProviderID: c.ProviderID, Provider: c.provider})
	}
	if !leanChat(t) {
		for _, s := range plan.snaps {
			if plan.switchTo != "" && plan.switchTo != s.ModelID {
				return nil, fmt.Errorf("mention one model: outside the coordinator, @ asks one model at a time")
			}
			plan.switchTo = s.ModelID
		}
	}
	return plan, nil
}

// How a mention reads to the agent.
type mentionForm int

const (
	mentionCoordinator mentionForm = iota // the model, its account and id: start work on it
	mentionNamed                          // the model and its account (the chat was on it already; a handoff brief)
	mentionConsult                        // a consult agent asked on it (consult.go)
)

// rewriteMentions replaces each mention's token with what it names, for the agent. A token
// counts only where it is whole (tokenWhole), and longer tokens go first.
func rewriteMentions(text string, snaps []MentionSnap, form mentionForm) string {
	if len(snaps) == 0 {
		return text
	}
	sorted := append([]MentionSnap(nil), snaps...)
	sort.SliceStable(sorted, func(i, j int) bool { return len(sorted[i].Text) > len(sorted[j].Text) })
	var b strings.Builder
	for i := 0; i < len(text); {
		matched := false
		if text[i] == '@' {
			for _, s := range sorted {
				if strings.HasPrefix(text[i:], s.Text) && tokenWhole(text, i, i+len(s.Text)) {
					switch form {
					case mentionCoordinator:
						fmt.Fprintf(&b, "[model %q on account %q, id %q]", s.Label, s.Provider, s.ModelID)
					case mentionConsult:
						fmt.Fprintf(&b, "[consult agent on model %q, account %q]", s.Label, s.Provider)
					default:
						fmt.Fprintf(&b, "[model %q on account %q]", s.Label, s.Provider)
					}
					i += len(s.Text)
					matched = true
					break
				}
			}
		}
		if !matched {
			b.WriteByte(text[i])
			i++
		}
	}
	return b.String()
}

// tokenWhole: the token at text[start:end] stands there as a word: no letter, digit or _
// right before or after it, nor after a . - / : behind it, nor a digit after a comma ("@Opus 5"
// isn't in "@Opus 5.5", "@Opus 5-mini" or "@Opus 5,5").
func tokenWhole(text string, start, end int) bool {
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }
	if r, _ := utf8.DecodeLastRuneInString(text[:start]); word(r) {
		return false
	}
	r, n := utf8.DecodeRuneInString(text[end:])
	if word(r) {
		return false
	}
	next, _ := utf8.DecodeRuneInString(text[end+n:])
	return !(strings.ContainsRune(".-/:", r) && word(next)) && !(r == ',' && unicode.IsDigit(next))
}

// mentionToken is the token of model c among all: "@" and its label, its name when its account
// has the label twice, its account when another has it too. Past a token's length the label is
// cut and the model's id, hashed, says which it is.
func mentionToken(c modelChoice, all []modelChoice) string {
	label := tokenLabel(c)
	name, account := "", ""
	for _, o := range all {
		if o.ID == c.ID || !strings.EqualFold(tokenLabel(o), label) {
			continue
		}
		if o.ProviderID == c.ProviderID {
			name = " (" + c.Name + ")"
		} else if c.provider != "" {
			account = " · "
		}
	}
	full := "@" + label + name
	if account != "" {
		full += account + c.provider
	}
	if utf8.RuneCountInString(full) <= maxMentionText {
		return full
	}
	h := fnv.New32a()
	h.Write([]byte(c.ID))
	tail := fmt.Sprintf(" (%08x)", h.Sum32())
	if account != "" {
		tail += account + clipToken(c.provider, 40)
	}
	return "@" + clipToken(label, maxMentionText-1-utf8.RuneCountInString(tail)) + tail
}

// tokenLabel is a model's name in a token: the user's own whole, else the vendor's without
// its "Vendor: " and spaced once, else the model's.
func tokenLabel(c modelChoice) string {
	if c.Caps.LabelUser != "" {
		return c.Caps.LabelUser
	}
	l := c.Caps.Label
	if i := strings.LastIndex(l, ": "); i >= 0 {
		l = l[i+2:]
	}
	return cmp.Or(strings.Join(strings.Fields(l), " "), c.Name)
}

// clipToken is s in at most n characters, "…" for what's cut.
func clipToken(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimRight(string(r[:n-1]), " ") + "…"
}

// hasToken: tok is whole somewhere in text.
func hasToken(text, tok string) bool {
	for from := 0; ; {
		i := strings.Index(text[from:], tok)
		if i < 0 {
			return false
		}
		if tokenWhole(text, from+i, from+i+len(tok)) {
			return true
		}
		from += i + 1
	}
}

// mentionedText is a user_message event's text as its agent got it (mentions rewritten),
// for a handoff brief: in a chat other than the coordinator, the models it names.
func mentionedText(payload json.RawMessage, coordinator bool) string {
	var p struct {
		Text     string        `json:"text"`
		Mentions []MentionSnap `json:"mentions"`
	}
	_ = json.Unmarshal(payload, &p)
	form := mentionNamed
	if coordinator {
		form = mentionCoordinator
	}
	return rewriteMentions(p.Text, p.Mentions, form)
}

// CheckMentions validates a new chat's first message's mentions before the chat is made. It
// answers the model a chat other than the coordinator starts on ("" its own) and the
// message's text (with tokens the server wrote: "" when there's nothing to send).
func (e *Engine) CheckMentions(t *store.Thread, text string, ms []Mention) (switchTo, message string, err error) {
	plan, err := e.planMentions(t, text, ms)
	if err != nil {
		return "", "", err
	}
	return plan.switchTo, plan.text, nil
}
