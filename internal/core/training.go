package core

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Training dataset: a clean single-turn chat set (training/{train,eval}.jsonl,
// training/stats.json) written into the same zip as the raw export, loadable by
// TRL SFTTrainer as {"messages":[{"role":"user",...},{"role":"assistant",...}],
// "source":{...}}.
//
// Reconstruction (audited against the store, not guessed): events arrive in id
// order (store.Events). Deltas (assistant_delta/reasoning_delta/tool_progress)
// are ephemeral and never stored, so stored assistant_text events are whole
// messages: one per streamed buffer (runner/main.ts closeBuf). A user_message
// (or, with IncludeInternal, an agent_message) opens a prompt; following
// assistant_text events accumulate until run_finished. Only a run_finished with
// stop_reason "end_turn" is a complete turn — the codebase's own clean-completion
// test everywhere. Turns with tool calls are dropped: their text is narration
// around tool calls, not a single-turn answer. Everything else (tool_call,
// reasoning, status, usage, container, handoff, todos, ...) is ignored, never
// used as text. No event type stores a system prompt, so none is invented.

type TrainingOptions struct {
	Enabled         bool     `json:"enabled"`
	EvalFrac        float64  `json:"eval_frac"`
	Seed            int64    `json:"seed"`
	IncludeInternal bool     `json:"include_internal"`
	IncludeModels   []string `json:"include_models,omitempty"` // nil: all models
	ExcludeModels   []string `json:"exclude_models,omitempty"`
	MinPromptTokens int      `json:"min_prompt_tokens"`
	MaxPromptTokens int      `json:"max_prompt_tokens"`
	MinRespTokens   int      `json:"min_response_tokens"`
	MaxRespTokens   int      `json:"max_response_tokens"`
}

func DefaultTrainingOptions() TrainingOptions {
	return TrainingOptions{Enabled: true, EvalFrac: 0.1, Seed: 42,
		MinPromptTokens: 20, MaxPromptTokens: 4000, MinRespTokens: 20, MaxRespTokens: 8000}
}

type trainingMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type trainingSource struct {
	ConversationID string `json:"conversation_id"`
	Model          string `json:"model"`
	SourceKind     string `json:"source_kind"` // user_chat | agent_message
}

type trainingExample struct {
	Messages []trainingMessage `json:"messages"`
	Source   trainingSource    `json:"source"`
	// split keys, not serialized
	convID    string
	project   string
	promptTok int
	respTok   int
}

type TrainingStats struct {
	Conversations int             `json:"conversations"`
	Events        int             `json:"events"`
	EventCensus   map[string]int  `json:"event_census"`
	PromptsSeen   int             `json:"prompts_seen"`
	Dropped       map[string]int  `json:"dropped"` // reason -> count, in funnel order below
	Surviving     int             `json:"surviving"`
	Train         int             `json:"train"`
	Eval          int             `json:"eval"`
	ByModel       map[string]int  `json:"by_model"`
	BySourceKind  map[string]int  `json:"by_source_kind"`
	ByProject     map[string]int  `json:"by_project"`
	PromptHist    map[string]int  `json:"prompt_tokens_hist"`
	ResponseHist  map[string]int  `json:"response_tokens_hist"`
	Options       TrainingOptions `json:"options"`
	TokenEstimate string          `json:"token_estimate"` // "ceil(runes/4)"
	Format        string          `json:"format"`         // "sft_messages_v1"
}

var dropOrder = []string{
	"internal_excluded", "not_this_chat", "held_note", "queued_dropped",
	"superseded_prompt", "compacted_turn", "attachment_turn", "tool_turn", "no_response", "bad_stop_reason",
	"missing_run_finished", "empty_text", "tool_call_text", "model_excluded",
	"prompt_too_short", "prompt_too_long", "response_too_short",
	"response_too_long", "secret_survived", "exact_duplicate", "near_duplicate",
}

func trainingTokens(s string) int { return int(math.Ceil(float64(len([]rune(s))) / 4)) }

func tokenHist(t int) string {
	switch {
	case t <= 50:
		return "0-50"
	case t <= 100:
		return "51-100"
	case t <= 200:
		return "101-200"
	case t <= 500:
		return "201-500"
	case t <= 1000:
		return "501-1000"
	case t <= 2000:
		return "1001-2000"
	case t <= 4000:
		return "2001-4000"
	default:
		return "4001+"
	}
}

// ---- redaction ----

var (
	rePrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|.*)`)
	reBearer     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]{8,}`)
	reAuth       = regexp.MustCompile(`(?i)\b(authorization["']?\s*[:=]\s*["']?(?:basic|token|bot|digest)\s+)([^\s"',;]{4,})`)
	reURLPass    = regexp.MustCompile(`(\b[A-Za-z][A-Za-z0-9+.\-]*://[^\s/:@]*:)([^\s]+)@`)
	reFlag       = regexp.MustCompile(`(?i)(--(?:[a-z0-9_-]*(?:password|passwd|passphrase|secret|token|api[_-]?key)))\s+([^\s"',;]{4,})`)
	reProse      = regexp.MustCompile(`(?i)\b(password|passwd|passphrase|secret|token|api[_-]?key)\s+is\s+([^\s"',;]{4,})`)
	reAssignment = regexp.MustCompile(`(?i)\b([a-z0-9_.\-]*(?:password|passwd|passphrase|pwd|secret|token|session|cookie|(?:api|access|private|secret|signing|encryption)[_-]?key))(["']?\s*[:=]\s*)("[^"\n]*"?|'[^'\n]*'?|[^\s"']+)`)
	reKeyShapes  = regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_\-]{8,}|sk-[A-Za-z0-9_\-]{8,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_\-]{8,}|(?:AKIA|ASIA)[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{8,}|AIza[A-Za-z0-9_\-]{20,}|hf_[A-Za-z0-9]{30,}|npm_[A-Za-z0-9]{36,}|SBO-[0-9A-HJ-KM-NP-TV-Z]{4}(?:-[0-9A-HJ-KM-NP-TV-Z]{4}){3}|(?:sbd_|sbm_)[0-9a-f]{64}|(?i:sbvk1-)[A-Z2-7]{5}(?:-[A-Z2-7]{5}){10}|eyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,})\b`)
	reHomePath   = regexp.MustCompile(`(?i)(?:/home|/Users|/root)/[^\s"'` + "`" + `<>]+|[A-Za-z]:[\\/]Users[\\/][^\s"'` + "`" + `<>]+|\$HOME(?:/[^\s"'` + "`" + `<>]*)?`)
	reUUID       = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	// store.NewID: a prefix plus 10 lowercase hex digits (threads: bare "t").
	reInternalID    = regexp.MustCompile(`\b(?:ap|ar|ba|cn|fi|ib|mc|ms|ng|op|opp|pj|ps|pv|rc|rr|rv|sc|tm)_[0-9a-f]{10}\b|\b(?:t|cf|dev)[0-9a-f]{10}\b`)
	reHexHash       = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
	reProviderModel = regexp.MustCompile(`^pv_[0-9a-f]{10}/`) // Model.ID is provider_id + "/" + name
)

// redactText replaces secrets, home paths and internal ids/hashes with
// placeholders. Never log the input: it may hold the values being removed.
func redactText(s string) string {
	s = rePrivateKey.ReplaceAllString(s, "<SECRET>")
	s = reBearer.ReplaceAllString(s, "Bearer <SECRET>")
	s = reAuth.ReplaceAllString(s, `${1}<SECRET>`)
	s = reURLPass.ReplaceAllString(s, `${1}<SECRET>@`)
	s = reFlag.ReplaceAllString(s, `${1} <SECRET>`)
	s = reProse.ReplaceAllString(s, `${1} is <SECRET>`)
	s = reAssignment.ReplaceAllString(s, `${1}${2}"<SECRET>"`)
	s = reKeyShapes.ReplaceAllString(s, "<SECRET>")
	s = reHomePath.ReplaceAllString(s, "<PATH>")
	s = reUUID.ReplaceAllString(s, "<ID>")
	s = reInternalID.ReplaceAllString(s, "<ID>")
	s = reHexHash.ReplaceAllString(s, "<ID>")
	return s
}

func isPlaceholder(v string) bool {
	return v == "<SECRET>" || v == "<PATH>" || v == "<ID>"
}

// secretSurvives reports whether a value-bearing secret pattern is still
// present after redaction (a missed shape, not a placeholder).
func secretSurvives(s string) bool {
	if rePrivateKey.MatchString(s) || reKeyShapes.MatchString(s) {
		return true
	}
	for _, m := range reBearer.FindAllStringSubmatch(s, -1) {
		fields := strings.Fields(m[0])
		if len(fields) > 1 && !isPlaceholder(fields[len(fields)-1]) {
			return true
		}
	}
	for _, m := range reAuth.FindAllStringSubmatch(s, -1) {
		if len(m) > 2 && !isPlaceholder(strings.Trim(m[2], `"'`)) {
			return true
		}
	}
	for _, m := range reURLPass.FindAllStringSubmatch(s, -1) {
		if len(m) > 2 && !isPlaceholder(m[2]) {
			return true
		}
	}
	for _, re := range []*regexp.Regexp{reFlag, reProse} {
		for _, m := range re.FindAllStringSubmatch(s, -1) {
			if len(m) > 2 && !isPlaceholder(strings.Trim(m[2], `"'`)) {
				return true
			}
		}
	}
	for _, m := range reAssignment.FindAllStringSubmatch(s, -1) {
		if len(m) > 3 {
			v := strings.Trim(m[3], `"'`)
			if !isPlaceholder(v) {
				return true
			}
		}
	}
	return false
}

// ---- reconstruction ----

type pendingTurn struct {
	kind          string // user_chat | agent_message
	model         string
	sawText       bool
	sawTool       bool
	sawAttachment bool
	parts         []string // assistant_text chunks
	partTexts     []string // joined prompt parts, parallel with partIDs
	partIDs       []int64  // event id of each prompt part (run_started.queued filters them)
}

// cleanModelID drops the internal provider id (pv_<hex>/) from a model id, so
// source.model and stats carry only the model name.
func cleanModelID(s string) string { return reProviderModel.ReplaceAllString(s, "") }

// reconstructTurns returns candidate single-turn examples (before filtering)
// and drop counts for turns that never completed. evs must be in id order.
//
// Runs are tracked independently of prompts (inRun/runCompact): a run can
// start with no stored prompt (mail delivered without a user_message), and a
// prompt can arrive while a run is in progress. Pairing is only trusted when
// exactly one prompt precedes the run it answers; anything ambiguous is
// dropped rather than guessed. Turns with tool calls are dropped: their
// assistant_text segments are narration around tool calls, not a single-turn
// answer.
func reconstructTurns(evs []store.Event, entry ExportEntry, opts TrainingOptions, dropped map[string]int) []trainingExample {
	var out []trainingExample
	model := cleanModelID(entry.ModelID)
	// the chat's current model is the final one; seed from the first handoff
	for _, ev := range evs {
		if ev.Type == "handoff" {
			var payload struct{ From string }
			if json.Unmarshal(ev.Payload, &payload) == nil && payload.From != "" {
				model = cleanModelID(payload.From)
			}
			break
		}
	}
	var p *pendingTurn // a prompt waiting for, or inside, its run
	inRun, runCompact := false, false
	flushBad := func(reason string) {
		if p != nil {
			dropped[reason]++
			p = nil
		}
	}
	for _, ev := range evs {
		var payload map[string]any
		switch ev.Type { // only handled types read payload (skips tool_call output blobs)
		case "user_message", "agent_message", "handoff", "run_started", "run_finished", "assistant_text":
			var m map[string]any
			if err := json.Unmarshal(ev.Payload, &m); err == nil {
				payload = m
			}
		}
		str := func(k string) string { v, _ := payload[k].(string); return v }
		switch ev.Type {
		case "user_message", "agent_message":
			if ev.Type == "agent_message" {
				// stored on both threads: only the recipient's copy is its prompt
				if to := str("to"); to != "" && to != entry.ID {
					dropped["not_this_chat"]++
					continue
				}
				if payload["starts_turn"] == false {
					dropped["held_note"]++
					continue
				}
				if !opts.IncludeInternal {
					dropped["internal_excluded"]++
					continue
				}
			}
			if inRun {
				// queued into the current run (or into a compaction): stored
				// events cannot tell interjection from a next-turn prompt, so
				// it is dropped and the running turn keeps its own prompt
				dropped["queued_dropped"]++
				continue
			}
			kind := "user_chat"
			if ev.Type == "agent_message" {
				kind = "agent_message"
			}
			if p != nil && kind != p.kind {
				flushBad("superseded_prompt")
			}
			if p == nil {
				p = &pendingTurn{kind: kind, model: model}
			}
			// several prompts batched into one run: joined as the run receives them
			p.partTexts = append(p.partTexts, str("text"))
			p.partIDs = append(p.partIDs, ev.ID)
			// a text-only example cannot show what the model saw (attachments or handed files)
			if atts, ok := payload["attachments"].([]any); ok && len(atts) > 0 {
				p.sawAttachment = true
			}
			if files, ok := payload["files"].([]any); ok && len(files) > 0 {
				p.sawAttachment = true
			}
		case "handoff":
			if to := str("to"); to != "" {
				model = cleanModelID(to)
				if p != nil {
					p.model = model
				}
			}
		case "run_started":
			if inRun {
				flushBad("missing_run_finished")
			}
			inRun, runCompact = true, payload["compact"] == true
			if runCompact {
				flushBad("compacted_turn")
			} else if p != nil {
				// prompts still queued when this run started were not
				// delivered to it (withQueued, interrupt.go): unjoin them
				if queued, ok := payload["queued"].([]any); ok && len(queued) > 0 {
					stillQueued := map[int64]bool{}
					for _, q := range queued {
						if id, ok := q.(float64); ok {
							stillQueued[int64(id)] = true
						}
					}
					var keepTexts []string
					var keepIDs []int64
					for i, id := range p.partIDs {
						if stillQueued[id] {
							continue
						}
						keepTexts = append(keepTexts, p.partTexts[i])
						keepIDs = append(keepIDs, id)
					}
					if removed := len(p.partIDs) - len(keepIDs); removed > 0 {
						dropped["queued_dropped"] += removed
					}
					if len(keepTexts) == 0 {
						p = nil
					} else {
						p.partTexts = keepTexts
						p.partIDs = keepIDs
					}
				}
			}
		case "tool_call":
			if p != nil && inRun {
				p.sawTool = true
			}
		case "assistant_text":
			if p != nil && inRun && !runCompact && str("text") != "" {
				p.parts = append(p.parts, str("text"))
				p.sawText = true
			}
		// an "error" event alone does not taint a turn: the server emits them
		// for recoverable tool outcomes too. The runner's stop_reason is the
		// clean-completion test (ctl.go), so only run_finished decides.
		case "run_finished":
			if runCompact {
				p = nil
			} else if p == nil {
				// a run with no stored prompt: nothing to pair
			} else if !inRun {
				dropped["missing_run_finished"]++
			} else if payload["compact"] == true {
				dropped["compacted_turn"]++
			} else {
				reason := str("stop_reason")
				if reason == "" {
					reason = str("reason") // operator turns
				}
				switch {
				case p.sawAttachment:
					dropped["attachment_turn"]++
				case p.sawTool:
					dropped["tool_turn"]++
				case !p.sawText:
					dropped["no_response"]++
				case reason != "end_turn":
					dropped["bad_stop_reason"]++
				default:
					out = append(out, trainingExample{
						Messages: []trainingMessage{
							{Role: "user", Content: strings.Join(p.partTexts, "\n\n---\n\n")},
							{Role: "assistant", Content: strings.Join(p.parts, "\n\n")},
						},
						Source: trainingSource{ConversationID: entry.ID, Model: p.model, SourceKind: p.kind},
						convID: entry.ID, project: entry.Project,
					})
				}
			}
			p = nil
			inRun, runCompact = false, false
		}
	}
	if p != nil {
		dropped["missing_run_finished"]++
	}
	return out
}

// ---- filtering ----

func normalizeText(s string) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		} else {
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimSuffix(b.String(), " ")
}

func wordShingles(s string, n int) map[string]struct{} {
	words := strings.Fields(normalizeText(s))
	out := map[string]struct{}{}
	if len(words) < n {
		if len(words) > 0 {
			out[strings.Join(words, " ")] = struct{}{}
		}
		return out
	}
	for i := 0; i+n <= len(words); i++ {
		out[strings.Join(words[i:i+n], " ")] = struct{}{}
	}
	return out
}

func jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

// exampleFilter keeps the dataset-wide dedup state, so chats can be filtered as
// they are read instead of holding every chat's candidates at once. keptByShingle
// indexes kept prompts by word shingle: a near-duplicate (Jaccard ≥ 0.9) must
// share a shingle, so only those kept prompts are compared.
type exampleFilter struct {
	opts          TrainingOptions
	dropped       map[string]int
	seenExact     map[string]struct{}
	keptShingle   []map[string]struct{}
	keptByShingle map[string][]int
	kept          []trainingExample
}

func newExampleFilter(opts TrainingOptions, dropped map[string]int) *exampleFilter {
	return &exampleFilter{opts: opts, dropped: dropped, seenExact: map[string]struct{}{}, keptByShingle: map[string][]int{}}
}

func (f *exampleFilter) add(ex trainingExample) {
	opts, dropped := f.opts, f.dropped
	prompt, resp := ex.Messages[0].Content, ex.Messages[1].Content
	if strings.TrimSpace(prompt) == "" || strings.TrimSpace(resp) == "" {
		dropped["empty_text"]++
		return
	}
	// a tool call written as text ends end_turn without a tool_call event (textcall.go)
	if isToolCallJSON(prompt) || isToolCallJSON(resp) {
		dropped["tool_call_text"]++
		return
	}
	prompt, resp = redactText(prompt), redactText(resp)
	if secretSurvives(prompt) || secretSurvives(resp) {
		dropped["secret_survived"]++
		return
	}
	ex.Messages[0].Content, ex.Messages[1].Content = prompt, resp
	ex.promptTok, ex.respTok = trainingTokens(prompt), trainingTokens(resp)
	if opts.IncludeModels != nil && !modelInList(opts.IncludeModels, ex.Source.Model) {
		dropped["model_excluded"]++
		return
	}
	if modelInList(opts.ExcludeModels, ex.Source.Model) {
		dropped["model_excluded"]++
		return
	}
	switch {
	case ex.promptTok < opts.MinPromptTokens:
		dropped["prompt_too_short"]++
	case ex.promptTok > opts.MaxPromptTokens:
		dropped["prompt_too_long"]++
	case ex.respTok < opts.MinRespTokens:
		dropped["response_too_short"]++
	case ex.respTok > opts.MaxRespTokens:
		dropped["response_too_long"]++
	default:
		key := normalizeText(prompt) + "\x00" + normalizeText(resp)
		if _, dup := f.seenExact[key]; dup {
			dropped["exact_duplicate"]++
			return
		}
		sh := wordShingles(prompt, 5)
		cands := map[int]bool{}
		for k := range sh {
			for _, idx := range f.keptByShingle[k] {
				cands[idx] = true
			}
		}
		for idx := range cands {
			prev := f.keptShingle[idx]
			// Jaccard ≥ 0.9 needs |prev| and |sh| within 10% of each other
			if len(prev)*10 < len(sh)*9 || len(prev)*9 > len(sh)*10 {
				continue
			}
			if jaccard(sh, prev) >= 0.9 {
				dropped["near_duplicate"]++
				return
			}
		}
		f.seenExact[key] = struct{}{}
		idx := len(f.keptShingle)
		f.keptShingle = append(f.keptShingle, sh)
		for k := range sh {
			f.keptByShingle[k] = append(f.keptByShingle[k], idx)
		}
		f.kept = append(f.kept, ex)
	}
}

func filterExamples(cands []trainingExample, opts TrainingOptions, dropped map[string]int) []trainingExample {
	f := newExampleFilter(opts, dropped)
	for _, ex := range cands {
		f.add(ex)
	}
	return f.kept
}

func modelInList(xs []string, v string) bool {
	for _, x := range xs {
		if x == v || cleanModelID(x) == v {
			return true
		}
	}
	return false
}

// ---- split ----

// splitExamples assigns whole conversations to train/eval, stratified by
// (source_kind, project). A conversation's stratum is decided once (a mixed
// conversation goes by its user_chat examples), so it can never land in both
// splits. Deterministic: conversations are sorted first and each stratum
// shuffles with a seed derived from opts.Seed.
func splitExamples(exs []trainingExample, opts TrainingOptions) (train, eval []trainingExample) {
	type stratumKey struct{ kind, project string }
	convStratum := map[string]stratumKey{}
	for _, ex := range exs {
		k := stratumKey{ex.Source.SourceKind, ex.project}
		if cur, ok := convStratum[ex.convID]; !ok || (k.kind == "user_chat" && cur.kind != "user_chat") {
			convStratum[ex.convID] = k
		}
	}
	byConv := map[stratumKey]map[string][]trainingExample{}
	for _, ex := range exs {
		k := convStratum[ex.convID]
		if byConv[k] == nil {
			byConv[k] = map[string][]trainingExample{}
		}
		byConv[k][ex.convID] = append(byConv[k][ex.convID], ex)
	}
	keys := make([]stratumKey, 0, len(byConv))
	for k := range byConv {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		return keys[i].project < keys[j].project
	})
	for _, k := range keys {
		convs := make([]string, 0, len(byConv[k]))
		for id := range byConv[k] {
			convs = append(convs, id)
		}
		sort.Strings(convs)
		h := fnv.New64a()
		fmt.Fprintf(h, "%s\x00%s", k.kind, k.project)
		rng := rand.New(rand.NewSource(opts.Seed ^ int64(h.Sum64())))
		rng.Shuffle(len(convs), func(i, j int) { convs[i], convs[j] = convs[j], convs[i] })
		nEval := int(math.Round(opts.EvalFrac * float64(len(convs))))
		if opts.EvalFrac > 0 && len(convs) >= 2 && nEval == 0 {
			nEval = 1
		}
		if nEval >= len(convs) {
			nEval = len(convs) - 1
		}
		if nEval < 0 {
			nEval = 0
		}
		evalSet := map[string]bool{}
		for _, id := range convs[:nEval] {
			evalSet[id] = true
		}
		for _, id := range convs {
			if evalSet[id] {
				eval = append(eval, byConv[k][id]...)
			} else {
				train = append(train, byConv[k][id]...)
			}
		}
	}
	// stable order inside each split: conversation id, then prompt text
	sortExamples := func(xs []trainingExample) {
		sort.SliceStable(xs, func(i, j int) bool {
			if xs[i].convID != xs[j].convID {
				return xs[i].convID < xs[j].convID
			}
			return xs[i].Messages[0].Content < xs[j].Messages[0].Content
		})
	}
	sortExamples(train)
	sortExamples(eval)
	return train, eval
}

// ---- building ----

func newStats(opts TrainingOptions) *TrainingStats {
	return &TrainingStats{
		EventCensus: map[string]int{}, Dropped: map[string]int{},
		ByModel: map[string]int{}, BySourceKind: map[string]int{}, ByProject: map[string]int{},
		PromptHist: map[string]int{}, ResponseHist: map[string]int{},
		Options: opts, TokenEstimate: "ceil(runes/4)", Format: "sft_messages_v1",
	}
}

func (s *TrainingStats) finish(dropped map[string]int, kept []trainingExample, train, eval []trainingExample) {
	s.Dropped = map[string]int{}
	known := map[string]bool{}
	for _, k := range dropOrder {
		known[k] = true
		if v, ok := dropped[k]; ok && v > 0 {
			s.Dropped[k] = v
		}
	}
	unknown := []string{}
	for k := range dropped {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	for _, k := range unknown {
		if dropped[k] > 0 {
			s.Dropped[k] = dropped[k]
		}
	}
	s.Surviving = len(kept)
	s.Train, s.Eval = len(train), len(eval)
	for _, ex := range kept {
		s.ByModel[ex.Source.Model]++
		s.BySourceKind[ex.Source.SourceKind]++
		s.ByProject[ex.project]++
		s.PromptHist[tokenHist(ex.promptTok)]++
		s.ResponseHist[tokenHist(ex.respTok)]++
	}
}

// trainingCandidates reconstructs one chat's candidate examples (id order).
// Filtering runs once over all chats' candidates (writeTraining), so dedup is
// dataset-wide and a duplicate can never land in both splits.
func trainingCandidates(evs []store.Event, entry ExportEntry, opts TrainingOptions, st *TrainingStats) ([]trainingExample, map[string]int) {
	dropped := map[string]int{}
	st.Events += len(evs)
	for _, ev := range evs {
		st.EventCensus[ev.Type]++
		if ev.Type == "user_message" || ev.Type == "agent_message" {
			st.PromptsSeen++
		}
	}
	return reconstructTurns(evs, entry, opts, dropped), dropped
}

func marshalExample(ex trainingExample) ([]byte, error) {
	b, err := json.Marshal(ex)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ValidateTrainingDataset checks generated files: valid JSONL, exactly
// user -> assistant, non-empty content, no tool-call JSON leakage, no secret
// patterns, no duplicate prompts, train/eval disjoint by prompt and by
// conversation. It reports the first problem found.
func ValidateTrainingDataset(train, eval []byte) error {
	seenPrompt := map[string]struct{}{}
	var seenShingles []map[string]struct{}
	validate := func(data []byte, name string) error {
		for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var ex trainingExample
			if err := json.Unmarshal([]byte(line), &ex); err != nil {
				return fmt.Errorf("%s line %d: invalid JSON: %v", name, i+1, err)
			}
			if len(ex.Messages) != 2 || ex.Messages[0].Role != "user" || ex.Messages[1].Role != "assistant" {
				return fmt.Errorf("%s line %d: messages must be exactly user -> assistant", name, i+1)
			}
			for _, m := range ex.Messages {
				if strings.TrimSpace(m.Content) == "" {
					return fmt.Errorf("%s line %d: empty %s content", name, i+1, m.Role)
				}
				if secretSurvives(m.Content) {
					return fmt.Errorf("%s line %d: secret pattern present", name, i+1)
				}
				if isToolCallJSON(m.Content) {
					return fmt.Errorf("%s line %d: tool-call JSON leakage", name, i+1)
				}
			}
			key := normalizeText(ex.Messages[0].Content)
			if _, dup := seenPrompt[key]; dup {
				return fmt.Errorf("%s line %d: duplicate prompt", name, i+1)
			}
			seenPrompt[key] = struct{}{}
			sh := wordShingles(ex.Messages[0].Content, 5)
			for _, prev := range seenShingles {
				if jaccard(sh, prev) >= 0.9 {
					return fmt.Errorf("%s line %d: near-duplicate prompt", name, i+1)
				}
			}
			seenShingles = append(seenShingles, sh)
		}
		return nil
	}
	if err := validate(train, "train"); err != nil {
		return err
	}
	trainConvs := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(string(train), "\n"), "\n") {
		var ex trainingExample
		if json.Unmarshal([]byte(line), &ex) == nil {
			trainConvs[ex.Source.ConversationID] = true
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(eval), "\n"), "\n") {
		var ex trainingExample
		if json.Unmarshal([]byte(line), &ex) == nil && trainConvs[ex.Source.ConversationID] {
			return fmt.Errorf("eval: conversation %s also in train", ex.Source.ConversationID)
		}
	}
	return validate(eval, "eval")
}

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
