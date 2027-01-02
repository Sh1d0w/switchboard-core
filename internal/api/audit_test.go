package api

import (
	"testing"
	"time"
)

func TestZone(t *testing.T) {
	for tz, want := range map[string]int{"Europe/Berlin": 3600, "GMT+02:00": 7200, "UTC-03:30": -12600, "+05:45": 20700} {
		loc, err := zone(tz)
		if err != nil {
			t.Errorf("%s: %v", tz, err)
			continue
		}
		if _, got := time.Date(2027, 1, 2, 12, 0, 0, 0, loc).Zone(); got != want {
			t.Errorf("%s: %d, want %d", tz, got, want)
		}
	}
	for _, tz := range []string{"Mars/Base", "GMT+2x", "../etc/passwd"} {
		if _, err := zone(tz); err == nil {
			t.Errorf("%s: taken", tz)
		}
	}
}
