package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The project's pull requests as Switchboard tracks them, for an agent. list_pull_requests asks
// one repository's host and knows nothing of checks or reviews, so "are all the PRs merged?"
// took a call per repository and still couldn't say whether CI passed; a coordinator on a small
// model gave up and answered from stale memory instead. This answers from the records the
// watcher keeps (pulls.go): every repository at once, with checks, conflicts and reviews, and,
// on refresh, read again from the hosts first.

var projectPullsTool = ToolDef{"project_pull_requests",
	"The pull requests (merge requests) your agents opened in this project, across all its repositories, as Switchboard tracks them: " +
		"state (open, draft, merged, closed), checks, conflicts, reviews and changes requested, which agent opened each, and when it was last read from its host. " +
		"Use it to answer where pull requests stand. refresh: true reads the open ones from their hosts first. Requests opened outside Switchboard aren't here: list_pull_requests lists a repository's on its host.",
	obj(map[string]any{
		"state":   map[string]any{"type": "string", "enum": []string{"open", "all"}, "description": "open (default): the open ones, then those merged or closed in the last 3 days; all: the newest 30 in any state"},
		"repo":    str("Optional: only this repository"),
		"refresh": map[string]any{"type": "boolean", "description": "Read the open ones from their hosts before answering (a few seconds each)"},
	})}

func init() { allTools = append(allTools, projectPullsTool) }

const (
	projectPullsRecent = 72 * time.Hour // with state open: the merged or closed ones this recent
	projectPullsAll    = 30             // with state all: the newest this many
)

func (e *Engine) projectPullRequests(ctx context.Context, t *store.Thread, a map[string]any) (string, error) {
	state, _ := a["state"].(string)
	repo, _ := a["repo"].(string)
	refresh, _ := a["refresh"].(bool)
	if state == "" {
		state = "open"
	}
	if state != "open" && state != "all" {
		return "", fmt.Errorf("state must be open or all")
	}
	if refresh {
		open, err := e.st.PullRequests(t.ProjectID, "")
		if err != nil {
			return "", err
		}
		for i := range open {
			if open[i].State != "open" || (repo != "" && open[i].Repo != repo) {
				continue
			}
			c, cancel := context.WithTimeout(ctx, 45*time.Second)
			e.checkPull(c, &open[i])
			cancel()
		}
		e.emitPulls(t.ProjectID)
	}
	all, err := e.st.PullRequests(t.ProjectID, "")
	if err != nil {
		return "", err
	}
	var open, closed []string
	nOpen := 0
	since := time.Now().Add(-projectPullsRecent).UnixMilli()
	for i := range all { // (newest first)
		pr := &all[i]
		if repo != "" && pr.Repo != repo {
			continue
		}
		switch {
		case pr.State == "open":
			nOpen++
			open = append(open, e.projectPullLine(pr))
		case state == "all" || pr.Updated >= since:
			closed = append(closed, e.projectPullLine(pr))
		}
	}
	var b strings.Builder
	if state == "all" {
		rows := append(open, closed...)
		if len(rows) == 0 {
			return "No pull requests opened by agents in this project.", nil
		}
		b.WriteString(strings.Join(clipList(rows, projectPullsAll), "\n"))
		return b.String(), nil
	}
	if nOpen == 0 {
		b.WriteString("Open pull requests: none.\n")
	} else {
		fmt.Fprintf(&b, "Open pull requests (%d):\n%s\n", nOpen, strings.Join(open, "\n"))
	}
	if len(closed) > 0 {
		fmt.Fprintf(&b, "Merged or closed in the last %d days:\n%s\n", int(projectPullsRecent.Hours()/24), strings.Join(clipList(closed, 12), "\n"))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// projectPullLine: one request, as the agent reads it.
func (e *Engine) projectPullLine(pr *store.PullRequest) string {
	bits := []string{pr.State}
	if pr.State == "open" {
		if pr.Draft {
			bits[0] = "open, draft"
		}
		switch pr.Checks {
		case "passing", "failing", "pending":
			bits = append(bits, "checks "+pr.Checks)
		case "none":
			bits = append(bits, "no checks")
		}
		if pr.Conflict {
			bits = append(bits, "conflicts with "+firstNonEmpty(pr.Base, "its base"))
		}
		if pr.ChangesRequested {
			bits = append(bits, "changes requested")
		}
		if pr.Reviews > 0 {
			bits = append(bits, fmt.Sprintf("%d reviews/comments", pr.Reviews))
		}
	}
	who := pr.ThreadID
	if th, err := e.st.Thread(pr.ThreadID); err == nil && th.Role != "" {
		who += " (" + th.Role + ")"
	}
	line := fmt.Sprintf("- %s#%d %s: %s · by %s", pr.Repo, pr.Number, stateLine(pr.Title, 90), strings.Join(bits, ", "), who)
	if pr.Checked > 0 {
		line += " · read " + since(pr.Checked) + " ago"
	}
	return line + " · " + pr.URL
}

// prStandingLines: how an open request stands, for read_pull_request; a host that couldn't
// be asked says so rather than leaving it out.
func prStandingLines(st *prStatus, err error) string {
	if err != nil || st == nil {
		return "\nstanding: couldn't be read (" + fmt.Sprint(err) + ")"
	}
	checks := st.Checks
	switch checks {
	case "failing":
		checks += ": " + strings.Join(st.Failing, ", ")
	case "unknown":
		checks += " (no access to its checks)"
	}
	conflict := "no"
	if st.Conflict {
		conflict = "yes: it must be updated from its base before it can merge"
	}
	reviews := fmt.Sprintf("%d", st.Reviews)
	if st.ChangesRequested {
		reviews += ", changes requested"
	}
	return fmt.Sprintf("\nchecks: %s\nconflicts with base: %s\nreviews and comments: %s", checks, conflict, reviews)
}
