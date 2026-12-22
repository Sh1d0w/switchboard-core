package core

import (
	"fmt"
	"log"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// workflowInitiator: consultRecord.Initiator of a chat a workflow's block ran in, on server 1.14.
// Its end isn't told to the run's chat, which would wake an agent with no task.
const workflowInitiator = "workflow"

// RemoveWorkflows clears what server 1.14's workflows left: the runs still going stop, and the
// saved workflows and run history are deleted. Only swbctl serve calls it, before Restore: a
// store opened elsewhere (swbctl auth) may be beside a 1.14 server that runs them.
func (e *Engine) RemoveWorkflows() error {
	runs, proposers, there, err := e.st.WorkflowLeftovers()
	if err != nil || !there {
		return err
	}
	perProject, perChat := map[string][]string{}, map[string][]string{}
	var projects, chats []string
	add := func(m map[string][]string, order *[]string, key, line string) {
		if _, ok := m[key]; !ok {
			*order = append(*order, key)
		}
		m[key] = append(m[key], line)
	}
	for _, r := range runs {
		name := oneLine(e.maskText(r.ProjectID, r.Name), 80)
		if name == "" {
			name = "Untitled"
		}
		chat := "its chat was deleted"
		if r.Host != "" {
			chat = fmt.Sprintf("chat “%s”, %s", oneLine(e.maskText(r.ProjectID, r.Title), 120), r.Host)
		}
		line := fmt.Sprintf("- %s (%s)", name, chat)
		add(perProject, &projects, r.ProjectID, line)
		if r.Starter != "" {
			add(perChat, &chats, r.Starter, line)
		}
	}
	const kept = "The chats, workspaces and branches of runs are kept, with any uncommitted changes. Pull requests they opened stay open."
	var feed []store.FeedItem
	for _, p := range projects {
		n := len(perProject[p])
		title := "Workflows were removed: 1 run was stopped"
		if n > 1 {
			title = fmt.Sprintf("Workflows were removed: %d runs were stopped", n)
		}
		feed = append(feed, store.FeedItem{ProjectID: p, Source: "Switchboard", Kind: "note", Title: title,
			Body: "This version of Switchboard has no workflows and no Control Room. Runs still going when the server was updated were stopped where they were:\n\n" +
				strings.Join(perProject[p], "\n") + "\n\n" + kept})
	}
	for _, id := range proposers {
		add(perChat, &chats, id, "- your proposal to save a workflow, closed without an answer")
	}
	var mail []store.Mail
	for _, id := range chats {
		if _, err := e.st.Thread(id); err != nil {
			continue
		}
		mail = append(mail, store.Mail{ThreadID: id, FromThread: "system",
			Body: "[Switchboard] Workflows were removed from Switchboard. What you had under way with them was stopped and won't report back:\n" +
				strings.Join(perChat[id], "\n") + "\nA stopped run's chat, workspace and branch are kept. Don't wait for it; tell the user if it matters to their task."})
	}
	blocks, err := e.st.RemoveWorkflows(feed, mail)
	if err != nil {
		return err
	}
	log.Printf("workflows removed: %d run(s) stopped, %d agent chat(s) of theirs ended, saved workflows and run history deleted", len(runs), blocks)
	return nil
}
