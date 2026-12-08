package core

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/tzname"
)

// An automation's timetable: a five-field cron expression read in its time zone, or one
// moment (once). The app offers presets (hourly, daily, weekdays, weekly, monthly) that are
// cron expressions of a recognisable shape; anything else is shown as cron.

// MinAutomationInterval: an automation may not come due more often than this.
const MinAutomationInterval = 15 * time.Minute

// zone is an automation's time zone: "" the server's local time (automations from before
// time zones), otherwise an IANA name.
func zone(tz string) (*time.Location, error) {
	if tz == "" {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q", tz)
	}
	return loc, nil
}

// ServerTZ is the IANA name of the server's local time zone ("" when it can't tell).
func ServerTZ() string { return tzname.Local() }

// errTooOften: a timetable that comes due more often than MinAutomationInterval. Rows from
// before automations may keep one until their timing is changed.
type errTooOften struct{ cron, gap string }

func (e errTooOften) Error() string {
	return fmt.Sprintf("automations can run at most every %d minutes; %q would run every %s", int(MinAutomationInterval.Minutes()), e.cron, e.gap)
}

// nextFire is the first time after t a cron timetable comes due in loc, once per wall-clock
// time: when clocks go back, the repeated hour doesn't run a second time.
func nextFire(c *cronSpec, t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	wall := t.Format("2006-01-02 15:04")
	for i := 0; i < 2; i++ {
		n := c.next(t)
		if n.IsZero() || n.Format("2006-01-02 15:04") != wall || n.Sub(t) > 2*time.Hour {
			return n
		}
		t = n // the same wall-clock minute again, an hour later: the next one
	}
	return c.next(t)
}

// nextRuns is up to n times a timetable comes due after from. A one-off has one (or none,
// once it's past from).
func nextRuns(cron string, onceAt int64, tz string, from time.Time, n int) ([]time.Time, error) {
	if onceAt > 0 {
		at := time.UnixMilli(onceAt)
		if at.After(from) {
			return []time.Time{at}, nil
		}
		return nil, nil
	}
	c, err := parseCron(cron)
	if err != nil {
		return nil, err
	}
	loc, err := zone(tz)
	if err != nil {
		return nil, err
	}
	var out []time.Time
	t := from.In(loc)
	for len(out) < n {
		t = nextFire(c, t, loc)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out, nil
}

// checkTimetable says what's wrong with a timetable: a bad expression or zone, one that never
// comes round, or one that comes due more often than MinAutomationInterval.
func checkTimetable(cron string, onceAt int64, tz string) error {
	if _, err := zone(tz); err != nil {
		return err
	}
	switch {
	case cron != "" && onceAt > 0:
		return fmt.Errorf("give a cron timetable or a one-off time, not both")
	case cron == "" && onceAt <= 0:
		return fmt.Errorf("say when it runs: a cron timetable (e.g. \"0 9 * * 1-5\") or a one-off time")
	case onceAt > 0:
		if time.UnixMilli(onceAt).After(time.Now().AddDate(5, 0, 0)) {
			return fmt.Errorf("a one-off time must be within five years")
		}
		return nil
	}
	c, err := parseCron(cron)
	if err != nil {
		return err
	}
	loc, _ := zone(tz)
	// the smallest gap between two runs, over the next 500 runs (at most two years): presets
	// and lists like "0,5 * * * *" alike
	t := time.Now().In(loc)
	end := t.AddDate(2, 0, 0)
	var prev time.Time
	for i := 0; i < 500 && t.Before(end); i++ {
		t = nextFire(c, t, loc)
		if t.IsZero() {
			break
		}
		if !prev.IsZero() {
			if gap := t.Sub(prev); gap < MinAutomationInterval {
				return errTooOften{cron, gapWords(gap)}
			}
		}
		prev = t
	}
	if prev.IsZero() {
		return fmt.Errorf("%q never comes round (within five years)", cron)
	}
	return nil
}

func gapWords(d time.Duration) string {
	if m := int(d.Minutes()); m != 1 {
		return strconv.Itoa(m) + " minutes"
	}
	return "minute"
}

// Preset is a timetable the app offers as a choice: Kind once | hourly | daily | weekdays |
// weekly | monthly | cron.
type Preset struct {
	Kind   string
	Minute int
	Hour   int
	Every  int   // hourly: every N hours (1, 2, 3, 4, 6, 8, 12)
	Days   []int // weekly: weekdays, 0 Sunday … 6 Saturday, ascending
	Day    int   // monthly: day of the month
	Cron   string
}

var hourSteps = map[int]bool{1: true, 2: true, 3: true, 4: true, 6: true, 8: true, 12: true}

func smallInt(s string, lo, hi int) (int, bool) {
	if s == "" || len(s) > 2 || strings.TrimLeft(s, "0123456789") != "" {
		return 0, false
	}
	n, _ := strconv.Atoi(s)
	return n, n >= lo && n <= hi
}

// presetOf recognises a preset's shape in a cron expression; anything else is Kind "cron".
func presetOf(cron string) Preset {
	f := strings.Fields(cron)
	other := Preset{Kind: "cron", Cron: strings.Join(f, " ")}
	if len(f) != 5 || f[3] != "*" {
		return other
	}
	m, ok := smallInt(f[0], 0, 59)
	if !ok {
		return other
	}
	if f[2] == "*" && f[4] == "*" {
		if f[1] == "*" {
			return Preset{Kind: "hourly", Minute: m, Every: 1}
		}
		if n, ok := smallInt(strings.TrimPrefix(f[1], "*/"), 1, 12); ok && strings.HasPrefix(f[1], "*/") && hourSteps[n] {
			return Preset{Kind: "hourly", Minute: m, Every: n}
		}
	}
	h, ok := smallInt(f[1], 0, 23)
	if !ok {
		return other
	}
	switch {
	case f[2] == "*" && f[4] == "*":
		return Preset{Kind: "daily", Minute: m, Hour: h}
	case f[2] == "*" && f[4] == "1-5":
		return Preset{Kind: "weekdays", Minute: m, Hour: h}
	case f[2] == "*":
		seen := map[int]bool{}
		for _, d := range strings.Split(f[4], ",") {
			n, ok := smallInt(d, 0, 7)
			if !ok {
				return other
			}
			seen[n%7] = true
		}
		var days []int
		for d := 0; d < 7; d++ {
			if seen[d] {
				days = append(days, d)
			}
		}
		return Preset{Kind: "weekly", Minute: m, Hour: h, Days: days}
	case f[4] == "*":
		if d, ok := smallInt(f[2], 1, 31); ok {
			return Preset{Kind: "monthly", Minute: m, Hour: h, Day: d}
		}
	}
	return other
}

// cron is the expression of a preset.
func (p Preset) cron() string {
	switch p.Kind {
	case "hourly":
		if p.Every <= 1 {
			return fmt.Sprintf("%d * * * *", p.Minute)
		}
		return fmt.Sprintf("%d */%d * * *", p.Minute, p.Every)
	case "daily":
		return fmt.Sprintf("%d %d * * *", p.Minute, p.Hour)
	case "weekdays":
		return fmt.Sprintf("%d %d * * 1-5", p.Minute, p.Hour)
	case "weekly":
		ds := make([]string, len(p.Days))
		for i, d := range p.Days {
			ds[i] = strconv.Itoa(d)
		}
		return fmt.Sprintf("%d %d * * %s", p.Minute, p.Hour, strings.Join(ds, ","))
	case "monthly":
		return fmt.Sprintf("%d %d %d * *", p.Minute, p.Hour, p.Day)
	}
	return p.Cron
}

var weekdayNames = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

// describeTimetable puts a timetable in words ("Every weekday at 09:00"), with its zone when
// it has one. The app says it in the user's language; this is for agents, swbctl and the
// server's own messages.
func describeTimetable(cron string, onceAt int64, tz string) string {
	in := ""
	if tz != "" {
		in = " (" + tz + ")"
	} else {
		in = " (server time)"
	}
	if onceAt > 0 {
		loc, err := zone(tz)
		if err != nil {
			loc = time.Local
		}
		return "Once, on " + time.UnixMilli(onceAt).In(loc).Format("Mon 2 Jan 2006 at 15:04") + in
	}
	p := presetOf(cron)
	at := fmt.Sprintf("%02d:%02d", p.Hour, p.Minute)
	switch p.Kind {
	case "hourly":
		if p.Every == 1 {
			return fmt.Sprintf("Every hour at :%02d", p.Minute) + in
		}
		return fmt.Sprintf("Every %d hours at :%02d", p.Every, p.Minute) + in
	case "daily":
		return "Every day at " + at + in
	case "weekdays":
		return "Every weekday at " + at + in
	case "weekly":
		if len(p.Days) == 7 {
			return "Every day at " + at + in
		}
		names := make([]string, len(p.Days))
		for i, d := range p.Days {
			names[i] = weekdayNames[d]
		}
		list := names[0]
		if len(names) > 1 {
			list = strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
		}
		return "Every " + list + " at " + at + in
	case "monthly":
		return fmt.Sprintf("Monthly on day %d at %s", p.Day, at) + in
	}
	return "Cron " + p.Cron + in
}
