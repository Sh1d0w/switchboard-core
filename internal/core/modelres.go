package core

import (
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Resolving a model the way people and agents name it: an exact id
// ("pv_x/anthropic/claude-opus-5.5"), a model name ("anthropic/claude-opus-5.5"), or a
// human name ("Opus 5.5", "fable 5.2", "inkling mini"). Matching runs in tiers, and the
// first tier with any match decides:
//
//  1. the exact id;
//  2. the exact name or vendor label (case aside);
//  3. the same words as the name, its last part, or the label ("claude opus 5.5");
//  4. every word of the query among the model's words (its name, label and provider's
//     name): the model with the fewest words left over wins ("fable 5.2" picks
//     claude-fable-5.2 over claude-fable-5.2:batch).
//
// Within a tier one match wins; when several tie, one on the spawning chat's provider
// wins (the same model through two providers); otherwise it is refused with the
// candidates, and so is no match at all. Versions are whole words: "opus 5" never
// matches opus-5.5. Tier 4 takes its winner only when the query names it well enough
// (namesEnough). Models known not to call tools, and embedding models, never run helpers.

// modelChoice is a model with its provider's name, for matching and messages.
type modelChoice struct {
	store.Model
	provider string
}

func (c modelChoice) label() string {
	if c.Caps.Label != "" {
		return c.Caps.Label
	}
	return c.Name
}

func (c modelChoice) describe() string {
	return fmt.Sprintf("%s (`%s`, %s)", c.label(), c.ID, c.provider)
}

// noTools: the model is known not to call tools (untested self-hosted models may).
func (c modelChoice) noTools() bool { return c.Caps.Tools != nil && !*c.Caps.Tools }

// embedding models serve memory search, not chats.
func (c modelChoice) embedding() bool { return strings.Contains(strings.ToLower(c.Name), "embed") }

var stopWords = map[string]bool{"via": true, "on": true, "from": true, "the": true, "model": true,
	"with": true, "use": true, "using": true, "a": true, "an": true, "through": true}

// modelWords splits a model name into lowercase words, keeping versions whole: separators
// split, a letters-then-number word splits ("opus5.5" → opus 5.5), and short numbers in a
// row join as one version ("claude-opus-5-5" → claude opus 5.5; a date stays a word).
func modelWords(s string) []string {
	s = strings.ToLower(s)
	var raw []string
	var cur strings.Builder
	flush := func() {
		if w := strings.Trim(cur.String(), "."); w != "" {
			raw = append(raw, w)
		}
		cur.Reset()
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case r == '.':
			// a dot only inside a number ("5.2"); elsewhere it separates
			if i > 0 && i+1 < len(rs) && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]) {
				cur.WriteRune(r)
			} else {
				flush()
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	var words []string
	for _, w := range raw { // letters then a number: two words ("opus5.5", "gpt5"), not "o3"
		i := strings.IndexFunc(w, unicode.IsDigit)
		if i >= 3 && strings.IndexFunc(w[:i], unicode.IsDigit) < 0 && strings.Trim(w[i:], "0123456789.") == "" {
			words = append(words, w[:i], w[i:])
			continue
		}
		words = append(words, w)
	}
	short := func(w string) bool { return len(w) <= 2 && strings.Trim(w, "0123456789") == "" }
	var out []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if short(w) {
			for i+1 < len(words) && short(words[i+1]) {
				w += "." + words[i+1]
				i++
			}
		}
		out = append(out, w)
	}
	return out
}

func sameWords(a, b []string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// lastPart is a name without its vendor path ("anthropic/claude-opus-5.5" → claude-opus-5.5).
func lastPart(name string) string { return name[strings.LastIndex(name, "/")+1:] }

// resolveModel picks the model query names among choices (see the rules above).
func resolveModel(query string, choices []modelChoice, preferProvider string) (*modelChoice, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("no model named")
	}
	// only models that can run a helper take part; naming another exactly says why not
	var usable []modelChoice
	for _, c := range choices {
		if !c.noTools() && !c.embedding() {
			usable = append(usable, c)
		}
	}
	unusable := func(c modelChoice) error {
		if c.embedding() {
			return fmt.Errorf("%s is an embedding model; it can't run an agent. Pick another model", c.label())
		}
		return fmt.Errorf("%s can't call tools, and agents work through tools; pick another model", c.label())
	}
	pick := func(matches []modelChoice) (*modelChoice, error) {
		if len(matches) == 1 {
			return &matches[0], nil
		}
		var same []modelChoice
		for _, c := range matches {
			if c.ProviderID == preferProvider {
				same = append(same, c)
			}
		}
		if len(same) == 1 {
			return &same[0], nil
		}
		return nil, fmt.Errorf("%q could be any of: %s. Pass one of these ids, or a more exact name", q, describeAll(matches))
	}
	// 1. the exact id; 2. the exact name or label
	var exact, exactUsable []modelChoice
	for _, c := range choices {
		if c.ID == q {
			if c.noTools() || c.embedding() {
				return nil, unusable(c)
			}
			return &c, nil
		}
		if strings.EqualFold(c.Name, q) || (c.Caps.Label != "" && strings.EqualFold(c.Caps.Label, q)) {
			exact = append(exact, c)
			if !c.noTools() && !c.embedding() {
				exactUsable = append(exactUsable, c)
			}
		}
	}
	if len(exactUsable) > 0 {
		return pick(exactUsable)
	}
	// a model id ("pv_x/name") that's gone: the user picked that model; no other one is guessed
	if strings.HasPrefix(q, "pv_") && strings.Contains(q, "/") && len(exact) == 0 {
		return nil, fmt.Errorf("the model %s was removed (or its account was); ask the user which model to use instead", q)
	}
	if len(exact) > 0 {
		return nil, unusable(exact[0])
	}
	qw := []string{}
	for _, w := range modelWords(q) {
		if !stopWords[w] {
			qw = append(qw, w)
		}
	}
	if len(qw) == 0 {
		return nil, noModel(q, usable)
	}
	// 3. the same words as its name, the name's last part, or its label
	var matches []modelChoice
	for _, c := range usable {
		if sameWords(qw, modelWords(c.Name)) || sameWords(qw, modelWords(lastPart(c.Name))) ||
			sameWords(qw, modelWords(c.Caps.Label)) || sameWords(qw, modelWords(stripVendor(c.Caps.Label))) {
			matches = append(matches, c)
		}
	}
	if len(matches) > 0 {
		return pick(matches)
	}
	// 4. every word present; fewest words of its own left over
	asked := map[string]bool{}
	for _, w := range qw {
		asked[w] = true
	}
	best := -1
	for _, c := range usable {
		have := map[string]bool{}
		for _, s := range []string{c.Name, c.Caps.Label, c.provider} {
			for _, w := range modelWords(s) {
				have[w] = true
			}
		}
		all := true
		for _, w := range qw {
			all = all && have[w]
		}
		if !all {
			continue
		}
		extra := 0
		for _, w := range modelWords(lastPart(c.Name)) {
			if !asked[w] {
				extra++
			}
		}
		switch {
		case best < 0 || extra < best:
			best, matches = extra, []modelChoice{c}
		case extra == best:
			matches = append(matches, c)
		}
	}
	if len(matches) == 0 {
		return nil, noModel(q, usable)
	}
	c, err := pick(matches)
	if err != nil {
		return nil, err
	}
	// a winner by leftovers alone is taken only when the query says enough about it: a
	// family and a version ("opus 5.5"), or all but one of its name's words ("inkling
	// mini"). "pro", "o3", "5", "gpt" or "mini" alone never pick a model.
	if !namesEnough(qw, *c) {
		return nil, fmt.Errorf("%q is too vague; did you mean %s? Pass its id or a fuller name", q, describeAll(matches))
	}
	return c, nil
}

func isVersion(w string) bool {
	return w != "" && strings.Trim(w, "0123456789.") == "" && strings.Trim(w, ".") != ""
}

// namesEnough: the query's words cover a family word and a version of the model's name,
// or at least two of its words and all but one.
func namesEnough(qw []string, c modelChoice) bool {
	core := modelWords(lastPart(c.Name))
	in := map[string]bool{}
	for _, w := range core {
		in[w] = true
	}
	family, version, covered := false, false, 0
	for _, w := range qw {
		if !in[w] {
			continue
		}
		covered++
		if isVersion(w) {
			version = true
		} else if len(w) >= 3 {
			family = true
		}
	}
	return (family && version) || (covered >= 2 && covered >= len(core)-1)
}

func describeAll(cs []modelChoice) string {
	var names []string
	for _, c := range cs {
		names = append(names, c.describe())
	}
	sort.Strings(names)
	if len(names) > 10 {
		names = append(names[:10], fmt.Sprintf("and %d more", len(names)-10))
	}
	return strings.Join(names, "; ")
}

func noModel(q string, usable []modelChoice) error {
	if len(usable) == 0 {
		return fmt.Errorf("no model matches %q, and none is set up for agents; add one in Settings → Models", q)
	}
	return fmt.Errorf("no model matches %q. Models you can use: %s", q, describeAll(usable))
}

// stripVendor drops OpenRouter's "Vendor: " from a label ("Anthropic: Claude Opus 5.5").
func stripVendor(label string) string {
	if _, rest, ok := strings.Cut(label, ": "); ok {
		return rest
	}
	return label
}

// modelChoices are every model set up, with their providers' names.
func (e *Engine) modelChoices() ([]modelChoice, error) {
	ms, err := e.st.Models()
	if err != nil {
		return nil, err
	}
	pvs, _ := e.st.Providers()
	names := map[string]string{}
	for _, p := range pvs {
		names[p.ID] = p.Name
	}
	out := make([]modelChoice, 0, len(ms))
	for _, m := range ms {
		out = append(out, modelChoice{Model: m, provider: names[m.ProviderID]})
	}
	return out, nil
}

// spawnModel is the model a new helper runs: the one named, else the project's default agent
// model, else its parent's.
func (e *Engine) spawnModel(parent *store.Thread, requested string) (string, error) {
	if strings.TrimSpace(requested) == "" {
		if m := e.agentModel(parent.ProjectID); m != "" {
			return m, nil
		}
		return parent.ModelID, nil
	}
	return e.resolveForChat(parent, requested)
}

// agentModel is the project's default agent model when it is set and can still run an agent
// (it exists and takes tools); "" otherwise, and agents then run their parent's model.
func (e *Engine) agentModel(projectID string) string {
	p, err := e.st.Project(projectID)
	if err != nil || p.DefaultAgentModel == "" {
		return ""
	}
	m, err := e.st.Model(p.DefaultAgentModel)
	if err != nil {
		log.Printf("project %s: its agent model %s is gone; agents run their parent's model", p.ID, p.DefaultAgentModel)
		return ""
	}
	if c := (modelChoice{Model: *m}); c.noTools() || c.embedding() {
		log.Printf("project %s: its agent model %s can't run agents; agents run their parent's model", p.ID, m.Name)
		return ""
	}
	return m.ID
}

// agentEffort is the project's effort for agents on its default agent model ("" when modelID
// isn't that model, or doesn't take the level).
func (e *Engine) agentEffort(projectID, modelID string) string {
	p, err := e.st.Project(projectID)
	if err != nil || p.DefaultAgentEffort == "" || p.DefaultAgentModel != modelID {
		return ""
	}
	if m, err := e.st.Model(modelID); err != nil || !m.Caps.HasEffort(p.DefaultAgentEffort) {
		return ""
	}
	return p.DefaultAgentEffort
}

// resolveForChat resolves a model named for a helper of this chat; a tie between providers
// goes to that chat's own provider.
func (e *Engine) resolveForChat(parent *store.Thread, query string) (string, error) {
	prefer := ""
	if pm, err := e.st.Model(parent.ModelID); err == nil {
		prefer = pm.ProviderID
	}
	m, err := e.ResolveModel(query, prefer)
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

// CanRunAgents: the model can run an agent (it calls tools and isn't an embedding model).
func CanRunAgents(m store.Model) bool {
	c := modelChoice{Model: m}
	return !c.noTools() && !c.embedding()
}

// CanSpawn: the chat can start agents (its prompt lists the models it can give them).
func (e *Engine) CanSpawn(t *store.Thread) bool {
	for _, d := range e.toolsFor(t) {
		if d.Name == "spawn_agent" {
			return true
		}
	}
	return false
}

// modelLabel is a model's short label ("Opus 5.5"), or its id when it's gone.
func (e *Engine) modelLabel(id string) string {
	m, err := e.st.Model(id)
	if err != nil {
		return id
	}
	return stripVendor(modelChoice{Model: *m}.label())
}

// modelName is how a model is named to agents: its label, name and price.
func (e *Engine) modelName(id string) string {
	m, err := e.st.Model(id)
	if err != nil {
		return id
	}
	name := m.Name
	if m.Caps.Label != "" && !strings.EqualFold(m.Caps.Label, m.Name) {
		name = m.Caps.Label + " (" + m.Name + ")"
	}
	if p := modelPrice(*m); p != "" {
		name += ", " + p + " in/out"
	}
	return name
}

const maxHelperModels = 12

// helperModelsSection lists, for an agent that can start helpers, the models it can give
// them: short label, the id to pass, what each can do and costs. Capped; the model its agents
// get by default (the project's agent model, or its own) first.
func (e *Engine) helperModelsSection(t *store.Thread) string {
	const ownDefault = "your model (the project has no default agent model)"
	byDefault, first, override := ownDefault, t.ModelID, ""
	if m := e.agentModel(t.ProjectID); m != "" {
		first, byDefault = m, "**"+e.modelLabel(m)+"** (the project's default agent model"
		if eff := e.agentEffort(t.ProjectID, m); eff != "" {
			byDefault += ", at " + eff + " effort"
		}
		byDefault += ")"
		override = "The project's default agent model wins over memory rules: name another only when the user's own message names it. "
	}
	choices, err := e.modelChoices()
	if err != nil {
		return ""
	}
	pvs, _ := e.st.Providers()
	kindOfProvider := map[string]string{}
	for _, p := range pvs {
		kindOfProvider[p.ID] = p.Kind
	}
	count := map[string]int{}
	labels := map[string]map[string]bool{} // a short label → the providers that have it
	var list []modelChoice
	for _, c := range choices {
		count[strings.ToLower(c.Name)]++
		if !c.noTools() && !c.embedding() {
			list = append(list, c)
			l := strings.ToLower(stripVendor(c.label()))
			if labels[l] == nil {
				labels[l] = map[string]bool{}
			}
			labels[l][c.ProviderID] = true
		}
	}
	if len(list) < 2 { // nothing to choose between
		return ""
	}
	sort.SliceStable(list, func(i, j int) bool {
		if (list[i].ID == first) != (list[j].ID == first) {
			return list[i].ID == first
		}
		return strings.ToLower(list[i].label()) < strings.ToLower(list[j].label())
	})
	var b strings.Builder
	b.WriteString("\n\n## Models you can give agents\n\nAn agent runs on " + byDefault + " unless spawn_agent's `model` names another: its id or its name from this list (\"Opus 5.5\" works). " + override + "Pass `effort` only when the user asks for one, and only a level of that model's range (low, medium, high, xhigh, max…).\n\n")
	for i, c := range list {
		if i == maxHelperModels {
			fmt.Fprintf(&b, "- …and %d more: pass a name or id; if it fits several models or none, the error lists them\n", len(list)-i)
			break
		}
		id := c.Name
		if count[strings.ToLower(c.Name)] > 1 { // the same name on two providers
			id = c.ID
		}
		var what []string
		if c.Caps.Vision != nil && *c.Caps.Vision {
			what = append(what, "vision")
		}
		if c.Caps.Reason != nil && *c.Caps.Reason {
			what = append(what, "reasoning")
		}
		if r := effortRange(c.Caps); r != "" { // (spawn_agent's effort, when the user asks for one)
			what = append(what, "effort "+r)
		}
		if ctx, known := c.Caps.ContextLimit(); known {
			what = append(what, shortTokens(ctx)+" context")
		}
		switch price := modelPrice(c.Model); {
		case price != "":
			what = append(what, price+" in/out")
		case kindOfProvider[c.ProviderID] == KindCompatible:
			what = append(what, "self-hosted")
		}
		label := stripVendor(c.label())
		line := "- " + label
		if len(labels[strings.ToLower(label)]) > 1 { // the same model on two accounts: say whose
			line += " on account " + strconv.Quote(c.provider)
		}
		if !strings.EqualFold(label, id) {
			line += " · `" + id + "`"
		}
		if len(what) > 0 {
			line += " · " + strings.Join(what, ", ")
		}
		var tags []string
		if c.ID == t.ModelID {
			tags = append(tags, "yours")
		}
		if c.ID == first && byDefault != ownDefault {
			tags = append(tags, "the default agent model")
		}
		if len(tags) > 0 {
			line += " (" + strings.Join(tags, ", ") + ")"
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// modelPrice is a model's price for people and agents ("$4/$20 per M tokens"), "" when unknown.
func modelPrice(m store.Model) string {
	if m.Caps.PriceIn <= 0 && m.Caps.PriceOut <= 0 {
		return ""
	}
	return fmt.Sprintf("$%s/$%s per M tokens", shortPrice(m.Caps.PriceIn), shortPrice(m.Caps.PriceOut))
}

func shortTokens(n int) string {
	if n >= 1_000_000 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	}
	return fmt.Sprintf("%dk", (n+500)/1000)
}

func shortPrice(p float64) string {
	if p >= 10 {
		return fmt.Sprintf("%.0f", p)
	}
	return strconv.FormatFloat(math.Round(p*1000)/1000, 'f', -1, 64)
}

// ResolveModel finds the model a name refers to (see resolveModel); preferProvider breaks
// a tie between the same model on two providers.
func (e *Engine) ResolveModel(query, preferProvider string) (*store.Model, error) {
	choices, err := e.modelChoices()
	if err != nil {
		return nil, err
	}
	c, err := resolveModel(query, choices, preferProvider)
	if err != nil {
		return nil, err
	}
	m := c.Model
	return &m, nil
}
