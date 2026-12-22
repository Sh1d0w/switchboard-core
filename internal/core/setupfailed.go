package core

// A chat whose workspace lacks a repository doesn't start: its agent would work around the
// missing checkout (a clone of its own has no chat branch and no upstream, and is never
// published). Its runner reports what failed and waits; here the start ends in an error.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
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
		msg := []rune(strings.Join(strings.Fields(r.Message), " "))
		if len(msg) > 300 { // (all of it is in the event's repositories)
			msg = append(msg[:300], '…')
		}
		fmt.Fprintf(&b, "\n%s (from %s): %s", r.Name, r.Source, string(msg))
	}
	return errors.New(b.String())
}

// ownFailures are the failures that name a repository of the chat's project, each once.
func (e *Engine) ownFailures(threadID string, failed []repoFailure) (own []repoFailure) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return nil
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return nil
	}
	for _, r := range ProjectRepos(p) {
		if i := slices.IndexFunc(failed, func(f repoFailure) bool { return f.Name == r.Name }); i >= 0 {
			own = append(own, failed[i])
		}
	}
	return own
}

// setupFailed ends the start of a chat whose workspace lacks a repository: an error the apps
// show, and its container goes. Its messages wait for its next start. A clone git refused is
// tried once more first, in a new start: that one reads every object of the mirror and repairs
// it (mirrorheal.go).
func (e *Engine) setupFailed(rt *threadRT, f setupFailure) {
	l := e.lock("start:" + rt.id) // (the start may still be finishing: its container has only just come up)
	l.Lock()
	again := e.endFailedSetup(rt, f)
	l.Unlock()
	if again != nil {
		again()
	}
}

func (e *Engine) endFailedSetup(rt *threadRT, f setupFailure) (again func()) {
	rt.startMu.Lock()
	defer rt.startMu.Unlock()
	if e.liveRuntime(rt.id) != rt {
		return nil // (stopped, or deleted, meanwhile)
	}
	ctx, end := e.starts.begin(e.bgCtx, rt.id) // (from here on, a Stop or a delete ends it)
	defer func() {
		if again == nil {
			end()
		}
	}()
	t, terr := e.st.Thread(rt.id)
	if terr != nil {
		return nil
	}
	var damaged []string
	for i := range f.Failed {
		r := &f.Failed[i]
		r.Name, r.Source, r.Message, r.Stderr = cleanGitOutput(r.Name), cleanGitOutput(r.Source), cleanGitOutput(r.Message), cleanGitOutput(r.Stderr)
		if !r.TimedOut && r.Signal == "" { // (one stopped by a limit says nothing about the mirror)
			damaged = append(damaged, r.Name)
		}
	}
	stopped := func() bool {
		cur, err := e.st.Thread(rt.id)
		return err != nil || cur.Status == "stopped" || ctx.Err() != nil
	}
	if stopped() {
		e.StopContainer(rt.id)
		return nil
	}
	err := f.error()
	v, _ := startSpans.Load(rt.id)
	s, _ := v.(startSpan)
	if len(damaged) > 0 {
		if _, tried := e.cloneRetried.LoadOrStore(rt.id, true); !tried {
			log.Printf("chat %s: %v; looking at the shared copies and starting it once more", rt.id, err)
			for _, name := range damaged {
				e.mirrorSuspect.Store(mirrorKey(t.ProjectID, name), true)
			}
			e.StopContainer(rt.id)
			return func() {
				defer end()
				if rt.machine != store.LocalMachine { // (it cloned from that machine's copies)
					mctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
					defer cancel()
					for _, name := range damaged {
						if err := e.command(mctx, rt.machine, "resync", map[string]string{"project_id": t.ProjectID, "repo": name}); err != nil {
							log.Printf("project %s: resyncing %s on %s: %v", t.ProjectID, name, rt.machine, err)
						}
					}
				}
				if !stopped() {
					e.startChatIn(ctx, rt.id, s.warm)
				}
			}
		}
	}
	e.cloneRetried.Delete(rt.id)
	if n, _ := e.st.PendingMail(rt.id); s.warm && n == 0 { // (nobody waits for it: as startChat)
		log.Printf("warming chat %s: %v", rt.id, err)
	} else {
		// (the status first: a tick that finds the container gone would start an unfailed chat again)
		e.failWith(rt.id, err, map[string]any{"message": err.Error(), "repositories": f.Failed})
	}
	e.StopContainer(rt.id)
	return nil
}
