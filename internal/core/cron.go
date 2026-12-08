package core

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronSpec is a standard five-field cron schedule (minute hour day-of-month month
// day-of-week), in the daemon's local time. Fields take *, numbers, a-b ranges, /n steps and
// comma lists; Sunday is 0 or 7. As in cron, when both day fields are restricted a day
// matching either one runs.
type cronSpec struct {
	min, hour, dom, month, dow uint64 // bit sets
	domAny, dowAny             bool
}

func parseCron(spec string) (*cronSpec, error) {
	f := strings.Fields(spec)
	if len(f) != 5 {
		return nil, fmt.Errorf("a schedule has five fields: minute hour day month weekday (e.g. \"0 3 * * *\" for 03:00 daily)")
	}
	c := &cronSpec{}
	var err error
	for i, p := range []struct {
		dst    *uint64
		lo, hi int
		name   string
	}{{&c.min, 0, 59, "minute"}, {&c.hour, 0, 23, "hour"}, {&c.dom, 1, 31, "day"}, {&c.month, 1, 12, "month"}, {&c.dow, 0, 7, "weekday"}} {
		if *p.dst, err = cronField(f[i], p.lo, p.hi); err != nil {
			return nil, fmt.Errorf("%s: %v", p.name, err)
		}
	}
	if c.dow&(1<<7) != 0 { // 7 is Sunday too
		c.dow |= 1
	}
	c.domAny, c.dowAny = f[2] == "*", f[4] == "*"
	return c, nil
}

func cronField(s string, lo, hi int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(s, ",") {
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepS)
			if err != nil || n < 1 {
				return 0, fmt.Errorf("bad step %q", stepS)
			}
			step = n
		}
		a, b := lo, hi
		if rng != "*" {
			from, to, isRange := strings.Cut(rng, "-")
			var err error
			if a, err = strconv.Atoi(from); err != nil {
				return 0, fmt.Errorf("bad value %q", from)
			}
			b = a
			if isRange {
				if b, err = strconv.Atoi(to); err != nil {
					return 0, fmt.Errorf("bad value %q", to)
				}
			} else if hasStep {
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return 0, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		for v := a; v <= b; v += step {
			bits |= 1 << v
		}
	}
	return bits, nil
}

func (c *cronSpec) dayMatches(t time.Time) bool {
	dom, dow := c.dom&(1<<t.Day()) != 0, c.dow&(1<<int(t.Weekday())) != 0
	switch {
	case c.domAny && c.dowAny:
		return true
	case c.domAny:
		return dow
	case c.dowAny:
		return dom
	}
	return dom || dow
}

// next is the first time after t the schedule runs (zero if none within five years).
func (c *cronSpec) next(t time.Time) time.Time {
	t = t.Truncate(time.Minute).Add(time.Minute)
	for end := t.AddDate(5, 0, 0); t.Before(end); {
		var n time.Time
		switch {
		case c.month&(1<<int(t.Month())) == 0 || !c.dayMatches(t):
			n = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
		case c.hour&(1<<t.Hour()) == 0:
			n = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, t.Location())
		case c.min&(1<<t.Minute()) == 0:
			n = t.Add(time.Minute)
		default:
			return t
		}
		// Where a daylight saving change skips midnight (or an hour), time.Date can land
		// at or before t: always move forward. (A time that doesn't exist that day, like
		// 00:00 when midnight is skipped, doesn't run that day.)
		if !n.After(t) {
			n = t.Truncate(time.Hour).Add(time.Hour)
		}
		t = n
	}
	return time.Time{}
}
