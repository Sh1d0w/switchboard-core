package chatweb

import (
	"regexp"
	"strings"
)

// What the unit writes (run/state.json, the ctl socket's answers) is untrusted: Chrome runs
// as the unit's user and can write both, and the launcher's own words end in Chrome's log.
// Its words reach people and agents only as one of the launcher's fixed phrases, numbers
// at most (plan §3.3, §3.4): unitWords maps them, dropping any tail.

// unitPhrases are the launcher's reasons and notes (launch_linux.go, chain_linux.go), each
// kept without what follows it.
var unitPhrases = []string{
	"the browser's namespaces couldn't be made (user namespaces refused here)",
	"the browser's walls couldn't be built",
	"the browser's unit isn't walled in",
	"the browser's sockets couldn't be set up",
	"the browser's launcher couldn't be closed to others",
	"Chrome didn't start",
	"Chrome stopped while starting",
	"Chrome didn't answer in time",
	"Chrome's debugging port",
	"Chrome's sandbox couldn't be checked",
	"Chrome's sandbox isn't active here",
	"Chrome's proxy couldn't be checked",
	"Chrome's requests didn't reach the browser's proxy",
	"Chrome stopped by itself",
	"Chrome ran out of the browser's memory",
	"the machine's agent went away",
	"The browser's profile was made by a newer Chrome than this machine's and was reset: its sign-ins and site data are gone.",
}

var idleWords = regexp.MustCompile(`^no use for ([0-9]{1,4}) min$`)

// unitWords is the launcher's phrase that s starts with, else fallback. A note's versions
// in parentheses are dropped too (Chrome writes the profile's).
func unitWords(s, fallback string) string {
	if m := idleWords.FindStringSubmatch(s); m != nil {
		return "no use for " + m[1] + " min"
	}
	if strings.HasPrefix(s, "The browser's profile was made by a newer Chrome (") {
		return unitPhrases[len(unitPhrases)-1]
	}
	for _, p := range unitPhrases {
		if s == p || strings.HasPrefix(s, p) && strings.ContainsAny(s[len(p):len(p)+1], ": (") {
			return p
		}
	}
	return fallback
}

var versionWords = regexp.MustCompile(`^[0-9]{1,5}(\.[0-9]{1,6}){0,3}$`)

// unitVersion is Chrome's version as the unit says it, if it is one.
func unitVersion(s string) string {
	if versionWords.MatchString(s) {
		return s
	}
	return ""
}
