package core

import (
	"context"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// roleTag is " (role)" after an agent's id or name, or "" for the default role ("agent",
// "helper" in older chats), so nothing reads "agent … (agent)".
func roleTag(role string) string {
	if role == "" || role == "agent" || role == "helper" {
		return ""
	}
	return " (" + role + ")"
}

// mdLink is a Markdown link, [text](target): a title shows its text (a canvas comment starts
// "Feedback on [Canvas](artifact:ar_…) v1, …", and the title is plain text).
var mdLink = regexp.MustCompile(`\[([^\]\n]*)\]\([^)\s]*\)`)

// fallbackTitle names a helper right away from the first meaningful line of its task; the
// model-written title replaces it a moment later.
func fallbackTitle(role, task string) string {
	lines := strings.Split(mdLink.ReplaceAllString(task, "$1"), "\n")
	t := ""
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		ln = strings.TrimLeft(ln, "#*- ")
		if ln == "" {
			continue
		}
		if ln = skipPreamble(ln); ln == "" {
			continue
		}
		t = strings.TrimRight(ln, ".,:;")
		break
	}
	if t == "" {
		return role
	}
	return plainTitle(clip(t, 60))
}

// skipPreamble drops a leading context sentence such as "In the repo /work/x (Go daemon)." or
// "Repo: /work/x (desktop).", which delegated tasks start with and which says nothing about
// the task itself.
func skipPreamble(ln string) string {
	lower, start := strings.ToLower(ln), -1
	for _, p := range []string{"in the repo", "in repo ", "repo:", "repos:", "repository:", "repositories:"} {
		if strings.HasPrefix(lower, p) {
			start = len(p)
			break
		}
	}
	if start < 0 {
		return ln
	}
	depth := 0
	for i, r := range ln {
		if i < start {
			continue
		}
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case '.', ':':
			if depth <= 0 && (i+1 == len(ln) || ln[i+1] == ' ') {
				return strings.TrimSpace(ln[i+1:])
			}
		}
	}
	return ""
}

// plainTitle drops markup characters and control characters: titles are plain text.
func plainTitle(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '<' || r == '>' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// The title request. A task is written to the agent that will do it ("Record a video…, report
// where it lives"), and a small model given one as the whole user message starts doing it:
// inkling-2-mini answered "I'll start by exploring the repository…" or a ```bash block 3 times
// in 3 for such a task (2026-12-02), and those became titles. So the task goes in as quoted
// material between tags, with the request after it, and a reply that reads like work on the
// task rather than a name for it is refused (titleReply).
const titleSystem = "You write short titles for tasks. You never carry out the task: you only name it. " +
	"Name the task's main topic (what is to be done), ignoring context such as which repository or project it is in. " +
	"Reply with only the title: 2 to 6 words, sentence case, no quotes, no final full stop. " +
	"Examples: Screenshot the app; Fix Latest pill; Fix Agents panel race."

func titleRequest(task string) string {
	task = strings.ReplaceAll(clip(task, 3000), "</task>", "</ task>") // (the task can't close the tag)
	return "Write a title for the task below. Don't carry it out.\n\n<task>\n" + task + "\n</task>\n\nReply with only the title (2 to 6 words)."
}

// titleReply is the title in a model's answer, or "" when the answer isn't one: a code block,
// JSON or a command line, a reply rather than a name ("I'll start by…", "Let me…", "Here's a
// title: …"), cut off while thinking, or longer than a title. The chat then keeps its fallback
// title. (Replies in other languages than English aren't recognised by their words, only by
// their length.)
func titleReply(ans string) string {
	if strings.Contains(ans, "<think>") && !strings.Contains(ans, "</think>") { // cut off while thinking
		return ""
	}
	ans = strings.NewReplacer("<task>", "", "</task>", "").Replace(stripThinking(ans))
	ans = strings.TrimSpace(ans)
	if ans == "" || strings.HasPrefix(ans, "```") || strings.HasPrefix(ans, "{") || strings.HasPrefix(ans, "[") {
		return ""
	}
	first := strings.TrimLeft(firstLine(ans), "-*•> ")
	first = strings.TrimSpace(strings.Trim(first, "*_"))
	if len(first) >= 6 && strings.EqualFold(first[:6], "title:") {
		first = strings.TrimSpace(strings.Trim(first[6:], "*_ "))
	}
	if strings.HasPrefix(first, "$ ") || strings.Contains(first, "&&") || strings.Contains(first, " | ") || strings.Contains(first, "/work/") {
		return ""
	}
	words := strings.Fields(first)
	if len(words) == 0 || len(words) > 10 || len([]rune(first)) > 60 {
		return ""
	}
	for _, w := range words { // (a sentence in a script without spaces is one long "word")
		if len([]rune(w)) > 24 {
			return ""
		}
	}
	norm := func(w string) string {
		return strings.ReplaceAll(strings.ToLower(strings.Trim(w, "\"'`*#_!,.:")), "’", "'")
	}
	w0 := norm(words[0])
	two := w0
	if len(words) > 1 {
		two += " " + norm(words[1])
	}
	switch {
	case w0 == "i" || strings.HasPrefix(w0, "i'") || strings.HasPrefix(w0, "we'") || strings.HasPrefix(w0, "let'") ||
		strings.HasPrefix(w0, "here'") || w0 == "sure" || w0 == "okay" || w0 == "certainly":
		return ""
	case two == "let me" || two == "here is" || two == "the task" || two == "we will" || two == "we need" ||
		len(words) == 1 && (w0 == "ok" || w0 == "yes" || w0 == "done"):
		return ""
	}
	for _, w := range words[1:] { // "To record the video, I need the repo"
		if w = norm(w); w == "i" || strings.HasPrefix(w, "i'") {
			return ""
		}
	}
	title := cleanTitle(first)
	if len([]rune(title)) < 2 {
		return ""
	}
	return title
}

// cleanTitle keeps the first line of a model reply, without quotes, markdown or a trailing
// full stop.
func cleanTitle(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimPrefix(s, "Title:")
	s = strings.Trim(plainTitle(s), " \"'`*#_.")
	return clip(strings.TrimSpace(s), 60)
}

// autoTitle asks the chat's own model for a short title for a helper's task, in the
// background, self-hosted ones too (a short request: with room for parallel requests on the
// model server it doesn't evict another chat's cached prompt). Failures keep the fallback title.
func (e *Engine) autoTitle(t *store.Thread, task string) {
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, 90*time.Second)
		defer cancel()
		m, err := e.st.Model(t.ModelID)
		if err != nil {
			return
		}
		pv, err := e.st.Provider(m.ProviderID)
		if err != nil || ownCallsRefused(pv.Kind) != nil { // (a subscription answers agents only: the chat keeps its first words)
			return
		}
		ans, used, err := complete(ctx, pv, m.Name, titleSystem, titleRequest(task))
		if err != nil {
			log.Printf("title for %s: %v", t.ID, err)
			return
		}
		// the chat's to pay, like its own requests
		e.recordUsage(t, m, used.Normalise(pv.Kind))
		title := titleReply(ans)
		if title == "" {
			log.Printf("title for %s: not a title, keeping the fallback: %q", t.ID, clip(ans, 120))
			return
		}
		if changed, err := e.st.SetTitleIf(t.ID, t.Title, title); err != nil || !changed {
			return
		}
		if cur, err := e.st.Thread(t.ID); err == nil {
			e.Emit(cur.ProjectID, cur.ID, "thread", cur, false)
		}
	})
}

// stripThinking drops a <think>…</think> block some models put before their answer.
func stripThinking(s string) string {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		return s[i+len("</think>"):]
	}
	return s
}

// SetArchived files a chat away (or brings it back) and tells clients.
func (e *Engine) SetArchived(threadID string, archived bool) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	if t.Consult == consultEnded && !archived { // (a read-only archive: consult.go)
		return errConsultEnded
	}
	// (a chat brought back also forgets a done mark and what was known of its disk)
	if t.Archived == archived && (archived || t.Disk == "" && t.DoneBy == "") {
		return nil
	}
	if err := e.st.SetArchived(t.ID, archived); err != nil {
		return err
	}
	if archived {
		_ = e.st.DeleteNetGrants(t.ID) // the chat's network leave ends with it (netask.go)
		e.pushChatPolicy(t)            // a machine's proxy reads its saved policy at every dial: the grants go there too
	}
	t.Archived, t.Disk, t.DoneBy = archived, "", ""
	e.Emit(t.ProjectID, t.ID, "thread", t, false)
	if archived { // its Docker stops at once; its disk goes with its workspace (resources.go)
		e.goBG(func() { e.stopChatResources(t.ID, ByChat) })
	}
	return nil
}
