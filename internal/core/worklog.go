package core

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The work log: what agents did, kept in memory apart from the rules and the facts. When an
// agent reports its work done, Switchboard adds a dated entry to work/<year>-<month>.md: its
// title, which agent, and its report (cut long ones short: the chat keeps the whole). Recall
// and search find it ("what did we do about X?"); it's never in an agent's instructions, and
// a memory tidy leaves it alone. Agents don't write it; the user may edit or delete it.

const workEntryMax = 2400 // bytes of a report the log keeps

// logWork adds a finished agent's report to the project's work log.
func (e *Engine) logWork(t *store.Thread, report string) {
	report = strings.TrimSpace(report)
	if report == "" {
		return
	}
	if len(report) > workEntryMax {
		cutAt := strings.LastIndexAny(report[:workEntryMax], "\n ")
		if cutAt < workEntryMax/2 {
			cutAt = workEntryMax
		}
		report = report[:cutAt] + fmt.Sprintf(" … (the whole report is in chat %s)", t.ID)
	}
	report = demoteHeadings(report)
	now := e.now()
	rel := workDir + now.Format("2006-01") + ".md"
	title := oneLine(t.Title, 120)
	if title == "" {
		title = "agent " + t.ID
	}
	entry := fmt.Sprintf("## %s · %s\n\n%s (%s)\n\n%s\n", now.Format("2006-01-02"), title, e.agentLabel(t.ID), t.ID, report)
	l := e.lock("memory:" + t.ProjectID)
	l.Lock()
	defer l.Unlock()
	if err := e.ensureMemory(t.ProjectID); err != nil {
		log.Printf("work log %s: %v", t.ProjectID, err)
		return
	}
	cur, err := os.ReadFile(filepath.Join(e.memoryDir(t.ProjectID), rel))
	if err != nil && !os.IsNotExist(err) {
		log.Printf("work log %s: %v", t.ProjectID, err)
		return
	}
	text := string(cur)
	if text == "" {
		text = "# Work log " + now.Format("2006-01") + "\n"
	}
	text = strings.TrimRight(text, "\n") + "\n\n" + entry
	if err := e.writeMemoryAs(t.ProjectID, rel, text, "work log: "+title, switchboardAuthor, "switchboard"); err != nil {
		log.Printf("work log %s: %v", t.ProjectID, err)
	}
}

// demoteHeadings keeps a report's own headings under its entry's (## → ###, and so on), so
// each entry stays one section of the log, a passage of its own in search.
func demoteHeadings(s string) string {
	lines := strings.Split(s, "\n")
	fenced := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
		}
		if lvl := headingLevel(t); !fenced && lvl > 0 {
			lines[i] = strings.Repeat("#", min(max(lvl+1, 3), 6)) + t[lvl:]
		}
	}
	return strings.Join(lines, "\n")
}
