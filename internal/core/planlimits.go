package core

import (
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A Claude plan's limits, from the headers Anthropic puts on its replies to Claude Code. The
// headers aren't documented: their names and units are those Claude Code itself reads (2.1.80's
// cli.js: a used fraction and unix seconds), not checked against a real subscription's reply. So
// what is missing or doesn't read as expected is left out, and never fails a request.
const planHeader = "Anthropic-Ratelimit-Unified-"

var planWindows = []struct {
	key, claim string // claim: what a refusal calls the window (representative-claim)
	length     time.Duration
}{
	{"5h", "five_hour", 5 * time.Hour},
	{"7d", "seven_day", 7 * 24 * time.Hour},
}

// More used than this isn't a fraction (a limit may be overshot, but not by so much).
const maxUsed = 2

// planReading reads a reply's plan limits: ok is false when it reports none. partial: the reply
// only says which window refused it, nothing about the others.
func planReading(status int, h http.Header, now time.Time) (r store.PlanReading, partial, ok bool) {
	r.ReadAt = now.UnixMilli()
	refused := ""
	if st := h.Get(planHeader + "Status"); status == http.StatusTooManyRequests && (st == "" || st == "rejected") {
		refused = h.Get(planHeader + "Representative-Claim")
	}
	partial = true
	for _, w := range planWindows {
		limited := refused == w.claim
		used, err := strconv.ParseFloat(strings.TrimSpace(h.Get(planHeader+w.key+"-Utilization")), 64)
		reset, resetOK := planReset(h.Get(planHeader+w.key+"-Reset"), now, w.length)
		if err == nil && used >= 0 && used <= maxUsed && resetOK { // (NaN isn't >= 0)
			partial = false
		} else if reset, resetOK = planReset(h.Get(planHeader+"Reset"), now, w.length); limited && resetOK {
			used = 1
		} else {
			continue
		}
		r.Windows = append(r.Windows, store.PlanWindow{Key: w.key, UsedPercent: math.Round(min(used, 1)*1000) / 10,
			ResetsAt: reset, Length: w.length.Milliseconds(), Limited: limited})
	}
	return r, partial, len(r.Windows) > 0
}

// planReset is a window's reset time in ms; one that can't be that window's isn't ok.
func planReset(v string, now time.Time, length time.Duration) (int64, bool) {
	secs, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || !(math.Abs(secs-float64(now.Unix())) <= 2*length.Seconds()) {
		return 0, false
	}
	return int64(secs * 1000), true
}

// planLimitsOf is what keeps the plan limits a subscription's reply reports (nil: none), for
// the caller to run beside the reply: the database may be busy.
func (e *Engine) planLimitsOf(pv *store.Provider, resp *http.Response) func() {
	if pv.Kind != KindClaudeSub {
		return nil
	}
	r, partial, ok := planReading(resp.StatusCode, resp.Header, time.Now())
	if !ok {
		return nil
	}
	return func() {
		if err := e.st.SetPlanReading(pv.ID, pv.KeySet, r, partial); err != nil {
			log.Printf("plan limits of %s: %v", pv.ID, err)
		}
	}
}

// Plan is a Claude subscription in the usage report: its latest limits, and the tokens
// Switchboard itself counted on it (all there is to show before the first reading).
type Plan struct {
	store.AccountPlan
	Tokens5h int64 `json:"tokens_5h"`
	Tokens7d int64 `json:"tokens_7d"`
}

func (e *Engine) plans(now time.Time, providers []string) ([]Plan, error) {
	out := []Plan{}
	ps, err := e.st.Plans(KindClaudeSub)
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		if len(providers) == 0 || slices.Contains(providers, p.ProviderID) {
			out = append(out, Plan{AccountPlan: p})
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	spans := make([]store.Span, len(planWindows))
	for i, w := range planWindows {
		spans[i] = store.Span{From: now.Add(-w.length).UnixMilli(), To: math.MaxInt64}
	}
	rows, err := e.st.UsageIn(spans)
	for _, u := range rows {
		for i := range out {
			if out[i].ProviderID == u.ProviderID {
				*[]*int64{&out[i].Tokens5h, &out[i].Tokens7d}[u.Bucket] += u.Tokens
			}
		}
	}
	return out, err
}
