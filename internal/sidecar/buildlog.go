package sidecar

import (
	"regexp"
	"strings"
)

// BuildLog keeps what a failed `docker build --progress=plain` is explained with: the first
// error a step's apt or curl printed, and the last Keep lines. Docker ends with an excerpt of the
// Dockerfile, which can push that error out of the last lines.
type BuildLog struct {
	Keep  int
	cause string
	tail  []string
}

// (apt's progress ends without a newline when it fails: the error may stand right behind it)
var buildCause = regexp.MustCompile(`^#\d+ [0-9.]+ (?:(?:Reading|Building) [a-z ]+\.\.\.\s*)?((?:E: |curl: \().+)$`)

func (b *BuildLog) Add(line string) {
	if b.cause == "" {
		if m := buildCause.FindStringSubmatch(strings.TrimRight(line, "\r")); m != nil {
			b.cause = m[1]
		}
	}
	if b.tail = append(b.tail, line); len(b.tail) > b.Keep {
		b.tail = b.tail[1:]
	}
}

// Join is the cause, when there is one, and then the last lines.
func (b *BuildLog) Join(sep string) string {
	if b.cause == "" {
		return strings.Join(b.tail, sep)
	}
	return strings.Join(append([]string{b.cause}, b.tail...), sep)
}
