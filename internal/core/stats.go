package core

import (
	"slices"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ChatStats is what the chat shows about its model: how full the context is, and how fast
// the model answers. Measured by the gateway on every agent step.
type ChatStats struct {
	Model   string  `json:"model"`
	Context int64   `json:"context"` // tokens in the conversation after the last step
	Limit   int     `json:"limit"`   // the model's context size
	Known   bool    `json:"known"`   // false: Limit is the default, not the model's
	Output  int64   `json:"output"`  // tokens the last step wrote
	TPS     float64 `json:"tps"`     // decode speed over the recent steps (decodeSpeed)
	TTFT    int64   `json:"ttft_ms"` // the last step's time to its first token
	Compact int     `json:"compactions"`
	// Breakdown is where the step's input went: per-category ≈-estimates scaled to the
	// vendor's reported input, plus the vendor's exact cache split (contextbreakdown.go).
	// Absent when the vendor reported no input to fit the estimates to.
	Breakdown *ContextBreakdown `json:"breakdown,omitempty"`
	// CompactAt is the context at which the conversation stops growing, and CompactKind how:
	// "summary", the agent summarises it there (the limit less the reserve, agentcfg.go), or
	// "refresh", the coordinator's next turn starts a fresh session there (refresh.go), which
	// comes first on its windows. Both omitted when unknown: a step on a model that isn't the
	// chat's own has no compaction threshold (the coordinator's refresh still applies).
	CompactAt   int    `json:"compact_at,omitempty"`
	CompactKind string `json:"compact_kind,omitempty"`
	recent      []decode
	cleared     bool // the context was cleared, and the agent took no step since (contextactions.go)
}

// decode is one step's output tokens and the time from its first token to its last.
type decode struct {
	tokens int64
	secs   float64
}

// Steps that wrote less, or for less time, say more about overhead than decode speed;
// more tokens an event than decodeMaxPerEvent means tokens that weren't streamed as made
// (a buffered flush, reasoning the vendor counts but leaves out).
const (
	decodeMinTokens   = 20
	decodeMinTime     = 100 * time.Millisecond
	decodeMaxPerEvent = 20
	decodeWindow      = 2000 // tokens: the recent steps the speed is averaged over
	decodeSteps       = 16
)

// decodeSpeed adds a step to the recent ones and returns them with their speed: output
// tokens per second of decoding, from each step's first token to its last (so not prefill,
// tools, or the time between steps), weighted by tokens over the last ~decodeWindow
// tokens. It's what a model server reports as its decode speed. A step too short to
// measure leaves the speed as it was.
func decodeSpeed(recent []decode, u tokenUsage, tm timing) ([]decode, float64) {
	n := u.output // the vendor's count, reasoning included
	if !tm.reasoning {
		n -= u.reasoning // reasoning it counted but didn't stream (OpenAI's, Google's hidden thinking)
	}
	if u.output == 0 {
		n = tm.chunks // no usage reported: about a token per event on compatible servers
	}
	span := tm.last.Sub(tm.first)
	if !tm.first.IsZero() && n >= decodeMinTokens && span >= decodeMinTime && n <= tm.chunks*decodeMaxPerEvent {
		recent = append(slices.Clip(recent[max(0, len(recent)-decodeSteps+1):]), decode{n, span.Seconds()})
	}
	var tokens int64
	var secs float64
	for i := len(recent) - 1; i >= 0 && tokens < decodeWindow; i-- {
		tokens += recent[i].tokens
		secs += recent[i].secs
	}
	if secs == 0 {
		return recent, 0
	}
	return recent, float64(tokens) / secs
}

func (e *Engine) Stats(threadID string) (ChatStats, bool) {
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	s, ok := e.stats[threadID]
	return s, ok
}

// How a chat's context restarts at its compact_at (ChatStats.CompactKind).
const (
	compactSummary = "summary" // the agent summarises its conversation
	compactRefresh = "refresh" // the coordinator's session starts afresh (refresh.go)
)

// modelStats updates a chat's stats after one of its agent's steps. est is the step's
// request classified into context categories (nil for a side request or when the gateway
// did not classify it): the breakdown is fitted to the vendor's reported input tokens, so
// it always describes the same step as the usage.
func (e *Engine) modelStats(t *store.Thread, m *store.Model, u tokenUsage, tm timing, agentStep bool, est *categoryEstimate) {
	if !agentStep { // titles and other side requests: not the conversation itself
		return
	}
	limit, known := m.Caps.ContextLimit()
	own := m.ID == t.ModelID
	if own {
		limit = workingContext(limit) // (the context the agent works with: agentcfg.go)
	}
	e.statsMu.Lock()
	prev := e.stats[t.ID]
	s := ChatStats{Model: m.ID, Context: u.input + u.cached + u.cacheWrite + u.output, Limit: limit, Known: known, Output: u.output, Compact: prev.Compact,
		Breakdown: scaleBreakdown(est, u)}
	if own && limit > 0 { // where OpenCode starts summarising: the chat's own model's working context, less the reserve (agentcfg.go)
		out := outputLimit(limit)
		if leanChat(t) {
			out = min(out, coordinatorOutput)
		}
		s.CompactAt, s.CompactKind = limit-compactReserve(limit, out), compactSummary
	}
	// the coordinator starts afresh at its refresh threshold (on the same limit maybeRefresh
	// reads), long before it would summarise: that is where its context restarts
	if at := int(refreshThreshold(limit)); leanChat(t) && at > 0 && (s.CompactAt == 0 || at < s.CompactAt) {
		s.CompactAt, s.CompactKind = at, compactRefresh
	}
	if !tm.first.IsZero() {
		s.TTFT = tm.first.Sub(tm.start).Milliseconds()
	}
	if prev.Model != m.ID { // another model's speed isn't this one's
		prev.recent = nil
	}
	s.recent, s.TPS = decodeSpeed(prev.recent, u, tm)
	e.stats[t.ID] = s
	e.statsMu.Unlock()
	e.Emit(t.ProjectID, t.ID, "chat_stats", s, true)
}

// compacted records that the agent summarised its conversation to free context. The event
// carries the summary, so the chat shows the agent's message with that text as this
// compaction (whichever arrives first); a compaction that wrote nothing isn't shown.
func (e *Engine) compacted(t *store.Thread, summary string) {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return
	}
	e.statsMu.Lock()
	s := e.stats[t.ID]
	s.Compact++
	e.stats[t.ID] = s
	e.statsMu.Unlock()
	e.Emit(t.ProjectID, t.ID, "context_compacted", map[string]any{"from": s.Context, "limit": s.Limit, "summary": summary}, false)
	e.recallForgetChat(t.ID) // (passages it was given may be summarised away: they can come again)
}
