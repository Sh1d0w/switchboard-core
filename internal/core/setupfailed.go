package core

// A chat whose workspace lacks a repository doesn't start: its agent would work around the
// missing checkout (a clone of its own has no chat branch and no upstream, and is never
// published). Its runner reports what failed and waits; here the start ends in an error.

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"unicode"
)

type setupFailure struct {
	Failed []repoFailure `json:"failed"`
	OK     int           `json:"ok"`
	Total  int           `json:"total"`
}

// repoFailure is a repository the runner couldn't check out, and how git ended there
// (runner/git.ts: RepoFailure).
type repoFailure struct {
	Name     string `json:"name"`
	Source   string `json:"source"`
	Message  string `json:"message"`
	Code     *int   `json:"code"` // nil: git was killed, or it wasn't git that failed
	Signal   string `json:"signal,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
}

const maxSetupStderr = 2000

// credentialsInURL: the userinfo of an address git may quote.
var credentialsInURL = lazyRegexp(`(://)[^/@\s]+@`)

// cleanGitOutput is git's output as logs and events keep it: no credentials, no control
// characters, and its end when it's long (git says what stopped it last).
func cleanGitOutput(s string) string {
	s = strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	s = strings.TrimSpace(credentialsInURL.ReplaceAllString(s, "$1"))
	if len(s) > maxSetupStderr {
		s = "…" + strings.ToValidUTF8(s[len(s)-maxSetupStderr:], "")
	}
	return s
}

func (f setupFailure) error() error {
	var b strings.Builder
	fmt.Fprintf(&b, "the chat didn't start: %d of %d repositories couldn't be checked out", len(f.Failed), f.Total)
	for _, r := range f.Failed {
		fmt.Fprintf(&b, "\n%s (from %s): %s", r.Name, r.Source, r.Message)
	}
	return errors.New(b.String())
}

// setupFailed ends the start of a chat whose workspace lacks a repository: an error the apps
// show, and its container goes. Its messages wait for its next start.
func (e *Engine) setupFailed(rt *threadRT, f setupFailure) {
	l := e.lock("start:" + rt.id) // (the start may still be finishing: its container has only just come up)
	l.Lock()
	defer l.Unlock()
	rt.startMu.Lock()
	defer rt.startMu.Unlock()
	if e.liveRuntime(rt.id) != rt {
		return // (stopped, or deleted, meanwhile)
	}
	for i := range f.Failed {
		r := &f.Failed[i]
		r.Name, r.Source, r.Message, r.Stderr = cleanGitOutput(r.Name), cleanGitOutput(r.Source), cleanGitOutput(r.Message), cleanGitOutput(r.Stderr)
	}
	err := f.error()
	v, _ := startSpans.Load(rt.id)
	s, _ := v.(startSpan)
	if n, _ := e.st.PendingMail(rt.id); s.warm && n == 0 { // (nobody waits for it: as startChat)
		log.Printf("warming chat %s: %v", rt.id, err)
	} else {
		// (the status first: a tick that finds the container gone would start an unfailed chat again)
		e.failWith(rt.id, err, map[string]any{"message": err.Error(), "repositories": f.Failed})
	}
	e.StopContainer(rt.id)
}
