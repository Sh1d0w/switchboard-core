package core

// What the user reads before letting an agent take a pull request out of draft or merge it:
// Switchboard's own record of that request, beside the asking agent's words. A coordinator on
// a small model passed on its agents' reports without their caveats: 7 of 10 "not built /
// not tested / not verified" in one chat ("Nothing has been built or tested yet." became
// "Hardening agent opened draft PR #16"; "no one has opened the new screen on a device"
// became "Unit tests + assembleDebug pass"). So the question carries, from the request's own
// agent: the run line of its latest report (what it ran after its last file change), the
// reasons it gave for what it couldn't verify or show, or that it hasn't reported; and the
// request's checks, conflicts and draft state as Switchboard last saw them. It's in the
// question's text, so every app shows it.

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// prRecord is the block added to a question about one of the project's requests ("" when it
// isn't one Switchboard knows: the user's own, say).
func (e *Engine) prRecord(projectID string, asked *store.AskedPR) string {
	all, err := e.st.PullRequests(projectID, "")
	if err != nil {
		return ""
	}
	var pr *store.PullRequest
	for i := range all {
		if all[i].Repo == asked.Repo && all[i].Number == asked.Number {
			pr = &all[i]
			break
		}
	}
	if pr == nil {
		return ""
	}
	var lines []string
	state := []string{}
	if pr.Draft {
		state = append(state, "draft")
	}
	switch pr.Checks {
	case "passing", "failing", "pending":
		state = append(state, "checks "+pr.Checks)
	case "none":
		state = append(state, "no checks")
	}
	if pr.Conflict {
		state = append(state, "conflicts with its base")
	}
	if len(state) > 0 {
		lines = append(lines, "The request: "+strings.Join(state, ", ")+".")
	}
	runLine, notes, reportID, reported := e.latestReport(pr.ThreadID)
	switch {
	case !reported:
		lines = append(lines, fmt.Sprintf("Its agent (%s) hasn't reported on it yet.", e.agentLabel(pr.ThreadID)))
	default:
		if runLine != "" {
			lines = append(lines, "Its agent's last report: "+runLine)
		} else {
			lines = append(lines, "Its agent's last report has no record of what it ran after its last change.")
		}
		lines = append(lines, notes...)
		if agent, err := e.st.Thread(pr.ThreadID); err == nil && e.ledgerOf(agent).ChangeID > reportID {
			lines = append(lines, "It has changed files since that report: the report doesn't cover those changes.")
		}
	}
	return "Switchboard's record of this request (not the agent's summary):\n" + "- " + strings.Join(lines, "\n- ")
}

// reportNote: the reasons a report gave for what it couldn't do (helperwork.go, runledger.go).
var reportNotes = []string{"Not verified (the agent's reason): ", "Not shown on screen (the agent's reason): ", "Left uncommitted (the agent's reason): "}

// latestReport: a chat's latest report's run line, the reasons it gave, and its event id.
func (e *Engine) latestReport(threadID string) (runLine string, notes []string, id int64, ok bool) {
	evs, err := e.st.RecentEvents(threadID, []string{"agent_message"}, 30)
	if err != nil {
		return "", nil, 0, false
	}
	for i := len(evs) - 1; i >= 0; i-- { // (newest first)
		var p struct {
			From, Kind, Text string
			RunLine          string `json:"run_line"`
		}
		if json.Unmarshal(evs[i].Payload, &p) != nil || p.Kind != "report" || p.From != threadID {
			continue
		}
		for _, head := range reportNotes {
			if at := strings.Index(p.Text, head); at >= 0 {
				rest := p.Text[at:]
				if end := strings.Index(rest, "\n\n"); end >= 0 {
					rest = rest[:end]
				}
				notes = append(notes, clip(strings.Join(strings.Fields(rest), " "), 400))
			}
		}
		return oneLine(p.RunLine, 600), notes, evs[i].ID, true
	}
	return "", nil, 0, false
}
