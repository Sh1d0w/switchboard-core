package core

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestUsageSpans(t *testing.T) {
	sofia, err := time.LoadLocation("Europe/Sofia")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02T15:04", s, sofia)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		name, now, bucket       string
		days, n                 int
		first, last, end        string
		beforeFrom, beforeUntil string
	}{
		{"today by the hour", "2026-12-23T14:32", "hour", 1, 24, "2026-12-23T00:00", "2026-12-23T23:00", "2026-12-24T00:00", "2026-12-22T00:00", "2026-12-22T14:32"},
		{"a day of 23 hours", "2026-03-29T12:00", "hour", 1, 23, "2026-03-29T00:00", "2026-03-29T23:00", "2026-03-30T00:00", "2026-03-28T00:00", "2026-03-28T12:00"},
		{"a day of 25 hours", "2026-10-25T12:00", "hour", 1, 25, "2026-10-25T00:00", "2026-10-25T23:00", "2026-10-26T00:00", "2026-10-24T00:00", "2026-10-24T12:00"},
		{"a week over a clock change", "2026-10-28T09:00", "day", 7, 7, "2026-10-22T00:00", "2026-10-28T00:00", "2026-10-29T00:00", "2026-10-15T00:00", "2026-10-21T09:00"},
		{"thirty days over a year's end", "2027-01-10T09:00", "day", 30, 30, "2026-12-12T00:00", "2027-01-10T00:00", "2027-01-11T00:00", "2026-11-12T00:00", "2026-12-11T09:00"},
		{"a year is twelve whole months", "2026-12-23T14:32", "month", 365, 12, "2026-01-01T00:00", "2026-12-01T00:00", "2027-01-01T00:00", "2025-01-01T00:00", "2025-12-23T14:32"},
		{"a leap day", "2028-02-29T10:00", "month", 366, 12, "2027-03-01T00:00", "2028-02-01T00:00", "2028-03-01T00:00", "2026-03-01T00:00", "2027-03-01T00:00"},
		{"a month before the 31st", "2026-03-31T10:00", "month", 30, 1, "2026-03-01T00:00", "2026-03-01T00:00", "2026-04-01T00:00", "2026-02-01T00:00", "2026-03-01T00:00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			starts, end, before, err := usageSpans(at(c.now), c.days, c.bucket)
			if err != nil || len(starts) != c.n {
				t.Fatalf("%d buckets, want %d (%v)", len(starts), c.n, err)
			}
			if !starts[0].Equal(at(c.first)) || !starts[c.n-1].Equal(at(c.last)) || !end.Equal(at(c.end)) {
				t.Errorf("%v … %v, ends %v", starts[0], starts[c.n-1], end)
			}
			if before.From != at(c.beforeFrom).UnixMilli() || before.To != at(c.beforeUntil).UnixMilli() {
				t.Errorf("before: %v … %v", time.UnixMilli(before.From).In(sofia), time.UnixMilli(before.To).In(sofia))
			}
		})
	}
	for _, bad := range []struct {
		days   int
		bucket string
	}{{32, "hour"}, {7, "week"}} {
		if _, _, _, err := usageSpans(at("2026-12-23T14:32"), bad.days, bad.bucket); err != ErrUsageBucket {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// The report's buckets add up to what GET /usage says of the same days, and its filters take
// the rows, today and the period before alike; a plan shows with its account.
func TestUsageReport(t *testing.T) {
	e := newTestEngine(t)
	sub, err := e.st.CreateProvider("Claude Personal", KindClaudeSub, "https://api.anthropic.com/v1", "sk-ant-oat01-a")
	if err != nil {
		t.Fatal(err)
	}
	add := func(model string, n int64, cost float64) {
		t.Helper()
		if err := e.st.AddUsage(store.Usage{ProjectID: "p", ThreadID: "t", ModelID: model, Input: n, Cost: cost}); err != nil {
			t.Fatal(err)
		}
	}
	opus := sub.ID + "/claude-opus-5-6"
	add(opus, 100, 0)
	add(opus, 50, 0)
	add(sub.ID+"/claude-haiku-5-5", 30, 0)
	add("api/claude-opus-5-6", 7, 0.5)

	sum := func(rows []store.SpanUsage) (n int64) {
		for _, r := range rows {
			n += r.Tokens
		}
		return n
	}
	for _, days := range []int{1, 7, 30} {
		r, err := e.UsageReport(UsageQuery{Days: days})
		if err != nil {
			t.Fatal(err)
		}
		all, err := e.Usage(days)
		if err != nil {
			t.Fatal(err)
		}
		var want int64
		for _, u := range all {
			want += u.Tokens
		}
		if sum(r.Rows) != want || want != 187 || len(r.Rows) != 3 || len(r.Today) != 3 {
			t.Errorf("%d days: %d tokens in %d rows, /usage says %d", days, sum(r.Rows), len(r.Rows), want)
		}
		if r.Previous.Complete {
			t.Errorf("%d days: compares with a period before the first request", days)
		}
	}

	// tomorrow, today's requests are in the period before
	r, err := e.usageReport(UsageQuery{Days: 1, Providers: []string{sub.ID}, Models: []string{opus}}, time.Now().AddDate(0, 0, 1).Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 0 || len(r.Today) != 0 || len(r.Previous.Rows) != 1 || r.Previous.Rows[0].Tokens != 150 || r.Previous.Rows[0].ProviderID != sub.ID {
		t.Errorf("tomorrow, filtered: %+v", r)
	}
	if len(r.Plans) != 1 || r.Plans[0].ReadAt != 0 || r.Plans[0].Tokens7d != 180 || r.Plans[0].Name != "Claude Personal" {
		t.Errorf("plans: %+v (every model counts)", r.Plans)
	}
	if r, err = e.UsageReport(UsageQuery{Days: 7, Providers: []string{"api"}}); err != nil || sum(r.Rows) != 7 || len(r.Plans) != 0 {
		t.Errorf("the API account alone: %+v %v", r, err)
	}
	if !slices.IsSortedFunc(r.Buckets, func(a, b UsageBucket) int { return int(a.Start - b.Start) }) || len(r.Buckets) != 7 || r.Bucket != "day" {
		t.Errorf("buckets: %+v", r.Buckets)
	}
}

// Requests past 30 days become daily totals, and those past a year go: the reports say the
// same before and after, and a second run changes nothing.
func TestTidyUsage(t *testing.T) {
	e := newTestEngine(t)
	db, err := sql.Open("sqlite", filepath.Join(e.cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	y, mo, d := now.Date()
	noon := func(ago int) int64 { return time.Date(y, mo, d-ago, 12, 0, 0, 0, time.Local).UnixMilli() }
	add := func(ts int64, project, thread, model string, tokens int) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO usage(project_id,thread_id,model_id,input,output,cached,cache_write,cost,ts) VALUES(?,?,?,?,1,2,3,0.5,?)`, project, thread, model, tokens, ts); err != nil {
			t.Fatal(err)
		}
	}
	for _, ago := range []int{0, 1, 30, 31, 31, 32, 59, 200, 365, 366, 367, 400} {
		add(noon(ago), "p", "t", "a/x", 100+ago)
		add(noon(ago)+1000, "", "op_1", "a/x", 10)
	}
	add(time.Date(y, mo, d-30, 0, 0, 0, 0, time.Local).UnixMilli()-1, "p", "t", "b/y", 7) // (the last moment of the 31st day)

	report := func(days int, bucket string) *UsageReport {
		t.Helper()
		r, err := e.usageReport(UsageQuery{Days: days, Bucket: bucket}, now)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	count := func(table string) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	type asked struct {
		days   int
		bucket string
	}
	before := map[asked]*UsageReport{}
	for _, a := range []asked{{1, "hour"}, {31, "hour"}, {30, "day"}, {366, "day"}, {365, "month"}} {
		before[a] = report(a.days, a.bucket)
	}
	for range 2 {
		if err := e.tidyUsage(now); err != nil {
			t.Fatal(err)
		}
		if n := count("usage"); n != 6 { // (today, yesterday, 30 days ago: two each)
			t.Errorf("%d requests kept, want 6", n)
		}
		if n := count("usage_daily"); n != 13 { // (31, 32, 59, 200, 365 and 366 days ago, two each, and b/y's)
			t.Errorf("%d daily totals, want 13", n)
		}
		for a, was := range before {
			got := report(a.days, a.bucket)
			if got.Previous.Complete = was.Previous.Complete; a.days > 30 { // (it ends on a day folded whole, or purged)
				got.Previous.Rows = was.Previous.Rows
			}
			if !reflect.DeepEqual(got, was) {
				t.Errorf("%v changed:\n%+v\n%+v", a, was, got)
			}
		}
	}
	// (the comparison knows how far back the totals go)
	if !report(30, "day").Previous.Complete || report(365, "month").Previous.Complete {
		t.Error("30 days have 30 before them to compare with, a year hasn't")
	}
}

// Every moment of a year is in its own day, and the days follow on each other, where the
// clock changes at midnight too: a request outside its day would never be folded.
func TestDayStart(t *testing.T) {
	for _, zone := range []string{"UTC", "Europe/Sofia", "America/Santiago", "America/Havana", "Atlantic/Azores"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for at := time.Date(2026, 1, 1, 0, 0, 0, 0, loc); at.Year() == 2026; at = at.Add(30 * time.Minute) {
			y, mo, d := at.Date()
			from, to := dayStart(y, mo, d, loc), dayStart(y, mo, d+1, loc)
			if at.Before(from) || !at.Before(to) || from.Day() != d {
				t.Fatalf("%v isn't in %v … %v", at, from, to)
			}
		}
	}
}

// The last hour before a night without a midnight is folded like any other, and a day that
// folds nothing ends the fold.
func TestTidyUsageWithoutAMidnight(t *testing.T) {
	e := newTestEngine(t)
	db, err := sql.Open("sqlite", filepath.Join(e.cfg.DataDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range []time.Time{time.Date(2026, 9, 5, 23, 30, 0, 0, loc), time.Date(2026, 9, 6, 1, 30, 0, 0, loc)} {
		if _, err := db.Exec(`INSERT INTO usage(project_id,thread_id,model_id,input,output,cached,cache_write,cost,ts) VALUES('p','t','a/x',1,1,1,1,0,?)`, ts.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.tidyUsage(time.Date(2026, 12, 23, 14, 0, 0, 0, loc)); err != nil {
		t.Fatal(err)
	}
	var left, days int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM usage), (SELECT COUNT(*) FROM usage_daily)`).Scan(&left, &days); err != nil || left != 0 || days != 2 {
		t.Errorf("%d requests left, %d days (%v); want 0 and 2", left, days, err)
	}
	if err := e.st.FoldUsage(store.Span{From: 1, To: 2}); err == nil {
		t.Error("a day without requests folds as if it had some")
	}
}
