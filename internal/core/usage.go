package core

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// recordUsage stores one model response's tokens (measured by the gateway) with its cost at
// the model's current prices.
func (e *Engine) recordUsage(t *store.Thread, m *store.Model, u tokenUsage) {
	if u.Input+u.Output+u.Cached+u.CacheWrite == 0 {
		return
	}
	_ = e.st.AddUsage(store.Usage{ProjectID: t.ProjectID, ThreadID: t.ID, ModelID: m.ID,
		Input: u.Input, Output: u.Output, Cached: u.Cached, CacheWrite: u.CacheWrite, Cost: usageCost(m, u)})
}

// usageCost is what a response's tokens cost: what the vendor charged when it says (routing
// and cache writes included), else the model's current prices.
func usageCost(m *store.Model, u tokenUsage) float64 {
	if u.Cost > 0 {
		return u.Cost
	}
	c := m.Caps
	cachedPrice := c.PriceCached
	if cachedPrice == 0 {
		cachedPrice = c.PriceIn
	}
	return (float64(u.Input+u.CacheWrite)*c.PriceIn + float64(u.Cached)*cachedPrice + float64(u.Output)*c.PriceOut) / 1e6
}

// Usage sums usage per project and model since local midnight days-1 days ago (days=1 is
// today).
func (e *Engine) Usage(days int) ([]store.Usage, error) {
	y, mo, d := time.Now().Date()
	since := time.Date(y, mo, d-(days-1), 0, 0, 0, 0, time.Local)
	rows, err := e.st.UsageSince(since.UnixMilli())
	if rows == nil {
		rows = []store.Usage{}
	}
	return rows, err
}

// rateLimited tells the chat its provider is limiting requests (OpenCode retries by itself;
// the notice at most once a minute per chat), and moves the chat to its project's fallback
// model when the limit isn't passing: a wait of a minute or more, or limits in three
// separate 20-second spells within two minutes.
// creditNotices and tierNotices: when each chat was last told its OpenRouter credits ran
// short, or that a request sent with its provider's service tier was refused.
var creditNotices, tierNotices sync.Map // thread id -> time.Time

// forgetNotices drops a deleted chat's notice times.
func forgetNotices(threadID string) {
	creditNotices.Delete(threadID)
	tierNotices.Delete(threadID)
}

// creditsRefused tells the chat OpenRouter refused a request for lack of credits (402), at
// most once a minute: the account is out of credits, or the reply's max_tokens asks for
// more than what is left.
func (e *Engine) creditsRefused(t *store.Thread, pv *store.Provider) {
	now := time.Now()
	if last, ok := creditNotices.Load(t.ID); ok && now.Sub(last.(time.Time)) < time.Minute {
		return
	}
	creditNotices.Store(t.ID, now)
	e.Emit(t.ProjectID, t.ID, "warning", map[string]string{"message": pv.Name + " refused a request for lack of credits: " +
		"the account is out of credits, or the reply may cost more than what is left. Add credits (or raise the key's limit) " +
		"on openrouter.ai, or switch this chat to another model."}, false)
}

// tierRefused: OpenRouter refused (403) a request sent with the provider's service tier. Its
// error (body, the start of it) says whether the tier was why; otherwise the tier is only
// named as a possible cause. Once a minute a chat.
func (e *Engine) tierRefused(t *store.Thread, pv *store.Provider, tier string, body []byte) {
	now := time.Now()
	if last, ok := tierNotices.Load(t.ID); ok && now.Sub(last.(time.Time)) < time.Minute {
		return
	}
	tierNotices.Store(t.ID, now)
	e.Emit(t.ProjectID, t.ID, "warning", map[string]string{"message": tierRefusalNotice(pv.Name, tier, body)}, false)
}

func tierRefusalNotice(provider, tier string, body []byte) string {
	if strings.Contains(strings.ToLower(string(body)), "tier") {
		return fmt.Sprintf("%s refused the %q service tier (HTTP 403): the account's workspace doesn't allow it. "+
			"Set the service tier back to OpenRouter's default in Settings → Models (%s), or switch this chat to another model.", provider, tier, provider)
	}
	msg := ""
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		msg = ": " + oneLineText(e.Error.Message, 200)
	}
	return fmt.Sprintf("%s refused a request (HTTP 403)%s. The provider's %q service tier may be the cause, if its workspace doesn't allow it "+
		"(Settings → Models, %s).", provider, msg, tier, provider)
}

func (e *Engine) rateLimited(t *store.Thread, pv *store.Provider, retryAfter string) {
	rt := e.liveRuntime(t.ID)
	if rt == nil {
		return
	}
	secs, _ := strconv.Atoi(retryAfter)
	now := time.Now()
	rt.mu.Lock()
	quiet := now.Sub(rt.lastLimit) < time.Minute
	if !quiet {
		rt.lastLimit = now
	}
	recent := rt.limits[:0]
	for _, at := range rt.limits {
		if now.Sub(at) < 2*time.Minute {
			recent = append(recent, at)
		}
	}
	// one burst (parallel requests, quick retries) counts once: at most one per 20 seconds
	if len(recent) == 0 || now.Sub(recent[len(recent)-1]) >= 20*time.Second {
		recent = append(recent, now)
	}
	rt.limits = recent
	persistent := secs >= 60 || len(rt.limits) >= 3
	rt.mu.Unlock()
	if persistent && e.canFallBack(t) {
		e.goBG(func() { e.fallBack(t) }) // not while holding the vendor's response
		return
	}
	if !quiet {
		e.Emit(t.ProjectID, t.ID, "rate_limited", map[string]any{"provider": pv.Name, "retry_after": secs}, false)
	}
}

// fallBack switches a rate-limited chat to its project's fallback model and has it carry on
// with what it was doing.
func (e *Engine) fallBack(t *store.Thread) {
	l := e.lock("fallback:" + t.ID) // concurrent 429s switch once
	l.Lock()
	defer l.Unlock()
	cur, err := e.st.Thread(t.ID)
	if err != nil || cur.ModelID != t.ModelID || !e.canFallBack(cur) {
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return
	}
	if err := e.setModel(t.ID, p.FallbackModel, "rate_limited"); err != nil {
		log.Printf("fallback %s: %v", t.ID, err)
		return
	}
	// the switch interrupts the turn; this picks it up again on the new model
	_ = e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: "system",
		Body: "Your previous model was rate limited by its provider, so you now run on another model. Continue the task you were working on from where it stopped."})
	if rt := e.liveRuntime(t.ID); rt != nil {
		rt.signal()
	}
}

// canFallBack: the chat's project has a fallback model (still there) it isn't on yet. Never a
// consult agent: it is the model it was asked of (setModel refuses it), so it gets the
// rate_limited notice and its provider's retries, as a chat with no fallback does.
func (e *Engine) canFallBack(t *store.Thread) bool {
	if isConsult(t) || modelKind(e.st, t.ModelID) == KindChatGPTPlan { // (never off the plan without the user)
		return false
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil || p.FallbackModel == "" || p.FallbackModel == t.ModelID {
		return false
	}
	_, err = e.st.Model(p.FallbackModel)
	return err == nil
}
