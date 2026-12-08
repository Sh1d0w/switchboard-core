// Package tzname finds the IANA name of this computer's time zone (Go's time.Local has
// the rules but not the name), for the server and swbctl alike.
package tzname

import (
	"os"
	"strings"
	"time"
)

// Local is this computer's IANA zone ("Europe/Berlin"), or "" when it can't tell: $TZ,
// then /etc/localtime's link into zoneinfo, then /etc/timezone.
func Local() string {
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); valid(tz) {
		return tz
	}
	if l, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(l, "zoneinfo/"); i >= 0 && valid(l[i+len("zoneinfo/"):]) {
			return l[i+len("zoneinfo/"):]
		}
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil && valid(strings.TrimSpace(string(b))) {
		return strings.TrimSpace(string(b))
	}
	if time.Local.String() == "UTC" {
		return "UTC"
	}
	return ""
}

func valid(tz string) bool {
	if tz == "" || tz == "Local" {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}
