package core

import (
	"errors"
	"slices"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// UsageQuery asks for a usage report over the last Days days, today included, summed per Bucket
// ("hour", "day", "month"; "" picks one that suits the days). Providers and Models, when given,
// are the only ones counted.
type UsageQuery struct {
	Days              int
	Bucket            string
	Providers, Models []string
}

// UsageBucket is one bar of a chart over time: when it starts, and the same on the server's
// clock ("2026-12-23T00:00"), to label it by.
type UsageBucket struct {
	Start int64  `json:"start"`
	Local string `json:"local"`
}

// UsageReport is usage over time (GET /usage/report).
type UsageReport struct {
	Days    int           `json:"days"`
	Bucket  string        `json:"bucket"`
	Since   int64         `json:"since"`
	Now     int64         `json:"now"`
	Buckets []UsageBucket `json:"buckets"`
	// Rows: per bucket (its index), project and model; nothing used, no row
	Rows  []store.SpanUsage `json:"rows"`
	Today []store.Usage     `json:"today"`
	// Previous is the same stretch just before, up to the same time of its last day
	Previous UsagePrevious `json:"previous"`
	Plans    []Plan        `json:"plans"` // Claude subscriptions
	// ChatGPTPlan, GrokPlan: apart from Plans, whose windows they have none of (nil: not connected)
	ChatGPTPlan *PlanUsage `json:"chatgpt_plan,omitempty"`
	GrokPlan    *PlanUsage `json:"grok_plan,omitempty"`
}

// PlanUsage is all that is known of a ChatGPT or Grok plan's use: the vendor reports no share
// used, window or reset time to an app, only that a limit was reached. Requests and Tokens are what
// this server counted over the report's period.
type PlanUsage struct {
	ProviderID string `json:"provider_id"`
	Name       string `json:"name"`
	store.PlanStatus
	Requests int64 `json:"requests"`
	Tokens   int64 `json:"tokens"`
}

// UsagePrevious is the period a report compares with. Complete: usage was being recorded for
// all of it (a server set up last week has no week before to compare with).
type UsagePrevious struct {
	Since    int64         `json:"since"`
	Until    int64         `json:"until"`
	Complete bool          `json:"complete"`
	Rows     []store.Usage `json:"rows"`
}

// Requests are kept one by one for usageDetailDays before today, so hours can be charted and
// a period of 30 days compared with the one before up to the same time of day; then as daily
// totals, for the longest report's usageDays.
const (
	usageDetailDays = 30
	usageDays       = 366
	maxHourDays     = usageDetailDays + 1
)

// ErrUsageBucket: a bucket there isn't, or hours over too many days.
var ErrUsageBucket = errors.New("bucket is hour (at most 31 days), day or month")

// UsageReport sums usage over time, by the server's clock and calendar as Usage does.
func (e *Engine) UsageReport(q UsageQuery) (*UsageReport, error) {
	return e.usageReport(q, time.Now())
}

func (e *Engine) usageReport(q UsageQuery, now time.Time) (*UsageReport, error) {
	if q.Bucket == "" {
		switch {
		case q.Days <= 1:
			q.Bucket = "hour"
		case q.Days <= 92:
			q.Bucket = "day"
		default:
			q.Bucket = "month"
		}
	}
	starts, end, before, err := usageSpans(now, q.Days, q.Bucket)
	if err != nil {
		return nil, err
	}
	r := &UsageReport{Days: q.Days, Bucket: q.Bucket, Since: starts[0].UnixMilli(), Now: now.UnixMilli(), Rows: []store.SpanUsage{}, Today: []store.Usage{}}
	r.Previous = UsagePrevious{Since: before.From, Until: before.To, Rows: []store.Usage{}}
	spans := make([]store.Span, len(starts))
	for i, t := range starts {
		to := end
		if i+1 < len(starts) {
			to = starts[i+1]
		}
		spans[i] = store.Span{From: t.UnixMilli(), To: to.UnixMilli()}
		r.Buckets = append(r.Buckets, UsageBucket{Start: t.UnixMilli(), Local: t.Format("2006-01-02T15:04")})
	}
	wanted := func(u store.Usage) bool {
		return (len(q.Providers) == 0 || slices.Contains(q.Providers, u.ProviderID)) && (len(q.Models) == 0 || slices.Contains(q.Models, u.ModelID))
	}
	rows, err := e.st.UsageIn(spans)
	if err != nil {
		return nil, err
	}
	for kind, to := range map[string]**PlanUsage{KindChatGPTPlan: &r.ChatGPTPlan, KindGrokPlan: &r.GrokPlan} {
		if pv, err := e.planProviderOf(kind); err == nil && (len(q.Providers) == 0 || slices.Contains(q.Providers, pv.ID)) {
			*to = &PlanUsage{ProviderID: pv.ID, Name: pv.Name, PlanStatus: **planStatusOf(pv)}
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	for _, u := range rows {
		for _, c := range []*PlanUsage{r.ChatGPTPlan, r.GrokPlan} {
			if c != nil && u.ProviderID == c.ProviderID {
				c.Requests += u.Requests
				c.Tokens += u.Tokens
			}
		}
		if wanted(u.Usage) {
			r.Rows = append(r.Rows, u)
		}
	}
	y, mo, d := now.Date()
	today := store.Span{From: dayStart(y, mo, d, now.Location()).UnixMilli(), To: end.UnixMilli()}
	if rows, err = e.st.UsageIn([]store.Span{today, before}); err != nil {
		return nil, err
	}
	for _, u := range rows {
		if !wanted(u.Usage) {
			continue
		}
		if u.Bucket == 0 {
			r.Today = append(r.Today, u.Usage)
		} else {
			r.Previous.Rows = append(r.Previous.Rows, u.Usage)
		}
	}
	first, err := e.st.FirstUsage()
	if err != nil {
		return nil, err
	}
	r.Previous.Complete = first > 0 && first <= before.From
	r.Plans, err = e.plans(now, q.Providers)
	return r, err
}

// dayStart is a date's first moment. Where the clock changes at midnight that isn't always
// 00:00: time.Date answers 23:00 of the evening before when there is no midnight, and one of
// the two when it comes twice.
func dayStart(y int, mo time.Month, d int, loc *time.Location) time.Time {
	const step = 15 * time.Minute // (clocks change by a multiple of it)
	day := time.Date(y, mo, d, 12, 0, 0, 0, loc).Day()
	t := time.Date(y, mo, d, 0, 0, 0, 0, loc)
	for t.Day() != day {
		t = t.Add(step)
	}
	for t.Add(-step).Day() == day {
		t = t.Add(-step)
	}
	return t
}

// usageSpans is when each bucket of the last days days starts and the last one ends, on now's
// clock and calendar (a day of 23 or 25 hours has that many), and the period before. Months are
// whole: 365 days are this month and the 11 before.
func usageSpans(now time.Time, days int, bucket string) (starts []time.Time, end time.Time, before store.Span, err error) {
	y, mo, d := now.Date()
	at := func(mo time.Month, d int) time.Time { return dayStart(y, mo, d, now.Location()) }
	since, until := at(mo, d-2*days+1), now.AddDate(0, 0, -days)
	switch bucket {
	case "hour":
		if days > maxHourDays {
			return nil, end, before, ErrUsageBucket
		}
		end = at(mo, d+1)
		for t := at(mo, d-days+1); t.Before(end); t = t.Add(time.Hour) {
			starts = append(starts, t)
		}
	case "day":
		end = at(mo, d+1)
		for i := days - 1; i >= 0; i-- {
			starts = append(starts, at(mo, d-i))
		}
	case "month":
		n := max(1, (days+15)*12/365)
		end = at(mo+1, 1)
		for i := n - 1; i >= 0; i-- {
			starts = append(starts, at(mo-time.Month(i), 1))
		}
		since, until = at(mo-time.Month(2*n-1), 1), now.AddDate(0, -n, 0)
	default:
		return nil, end, before, ErrUsageBucket
	}
	if until.After(starts[0]) { // (a month back from the 31st may land in this month again)
		until = starts[0]
	}
	return starts, end, store.Span{From: since.UnixMilli(), To: until.UnixMilli()}, nil
}

// tidyUsage folds requests past their days into daily totals, a day at a time (each a short
// write), and deletes the totals past theirs. The sweep runs it.
func (e *Engine) tidyUsage(now time.Time) error {
	y, mo, d := now.Date()
	loc := now.Location()
	keep := dayStart(y, mo, d-usageDetailDays, loc)
	for e.bgCtx.Err() == nil {
		first, err := e.st.FirstRequest()
		if err != nil {
			return err
		}
		if first == 0 || first >= keep.UnixMilli() {
			break
		}
		fy, fm, fd := time.UnixMilli(first).In(loc).Date()
		if err := e.st.FoldUsage(store.Span{From: dayStart(fy, fm, fd, loc).UnixMilli(), To: dayStart(fy, fm, fd+1, loc).UnixMilli()}); err != nil {
			return err
		}
	}
	return e.st.PurgeUsage(dayStart(y, mo, d-usageDays, loc).UnixMilli())
}
