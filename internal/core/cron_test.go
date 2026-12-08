package core

import (
	"testing"
	"time"
)

func TestCron(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct{ spec, from, want string }{
		{"0 3 * * *", "2026-11-28 09:50", "2026-11-29 03:00"},
		{"0 3 * * *", "2026-11-28 02:59", "2026-11-28 03:00"},
		{"*/15 * * * *", "2026-11-28 09:50", "2026-11-28 10:00"},
		{"30 9 * * 1-5", "2026-11-28 10:00", "2026-11-30 09:30"}, // Saturday -> Monday
		{"0 0 1 * *", "2026-11-28 10:00", "2026-12-01 00:00"},
		{"0 8 * * 7", "2026-11-28 10:00", "2026-11-29 08:00"},   // 7 is Sunday
		{"0 12 13 * 5", "2026-11-28 13:00", "2026-12-04 12:00"}, // day 13 OR Friday
		{"0 */6 * * *", "2026-11-28 13:00", "2026-11-28 18:00"},
		{"0 3 29 2 *", "2026-11-28 13:00", "2028-02-29 03:00"},
	} {
		s, err := parseCron(c.spec)
		if err != nil {
			t.Fatalf("%s: %v", c.spec, err)
		}
		if got := s.next(at(c.from)); !got.Equal(at(c.want)) {
			t.Errorf("%s from %s: %s, want %s", c.spec, c.from, got.Format("2006-01-02 15:04"), c.want)
		}
	}
	// Santiago skips midnight when daylight saving starts: this used to loop forever
	if santiago, err := time.LoadLocation("America/Santiago"); err == nil {
		s, _ := parseCron("0 3 * * *")
		from := time.Date(2026, 9, 5, 12, 0, 0, 0, santiago)
		if got := s.next(from); got.IsZero() || got.Day() != 6 || got.Hour() != 3 {
			t.Errorf("Santiago DST: %v", got)
		}
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "*/0 * * * *", "a * * * *", "5-1 * * * *", "* * 0 * *"} {
		if _, err := parseCron(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
