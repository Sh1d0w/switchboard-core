package core

// A tool the agent says it lacks. On 2026-12-06 the project's coordinator (a self-hosted
// Qwen4-35B-A3B) was asked four times to clear its todo list and answered each time that it had
// no todo tool ("the `todowrite` tool isn't exposed in this session", "No `todowrite` tool")
// and listed its tools as "glob, grep, read". Every one of those requests carried todowrite and
// all the Switchboard tools: OpenCode sent them (TestCoordinatorToolsReachModel), and the model
// server counted them (23.9k input tokens after a clear: about 15.6k without the Switchboard
// tools). Telling it in its instructions didn't help (the state note named todowrite by then).
// So when a turn ends with the agent telling the user it has no todo tool, without having
// called it in that turn, Switchboard says it has, once, and the agent gets a turn to change
// its list if the user asked for that. The turn that note starts never gets another (no loop),
// and a message waiting starts the next turn anyway.
//
// The cause, found later that day: an update of the engine serving the model (basalt v0.7.0,
// its issue #1599) left a model that didn't read past the first few thousand tokens of a
// prompt, so it saw the first tools of the list and little else (TestLiveModel checks a model
// server with a coordinator's request). This note stays for a model that reads its prompt and
// still says it lacks a tool.
//
// Only todowrite: a sentence such as "the report isn't available yet; I'll check with
// switchboard_wait_for_messages" reads like a denial of a Switchboard tool, and a note telling
// the agent to use that tool would push it into waiting, merging or spawning nobody asked for.
// A wrong note about the todo list costs one turn that rewrites the list at most.

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// denialRE: a sentence that says something isn't there to use ("I don't have a tool…", "isn't
// exposed", "No `todowrite` tool", "can't access").
var denialRE = regexp.MustCompile(`(?i)\b(?:don't|do not|doesn't|does not|didn't)\s+(?:have|see|get)\b|` +
	`\b(?:isn't|is not|aren't|are not|not)\s+(?:been\s+)?(?:exposed|available|provided|given|included|listed|enabled)\b|` +
	"\\bno\\s+(?:such\\s+)?(?:`?[\\w-]+`?\\s+)?(?:tools?|functions?)\\b|" +
	`\b(?:lack|lacking|without)\s+(?:a|an|the|any)\s+(?:\w+\s+)?(?:tools?|functions?)\b|` +
	`\bcan(?:'|no)?t\s+(?:access|call|see)\b`)

// toolnessRE: the sentence is about tools (so "I don't have the PR number" isn't a denial).
var toolnessRE = regexp.MustCompile(`(?i)\b(?:tools?|functions?|exposed|available|access)\b`)

// todoToolRE: "a tool … todo items" without the tool's name.
var todoToolRE = regexp.MustCompile(`(?i)\btodos?\b|\bto-dos?\b|\btodo\s+(?:list|items?)\b`)

// sentenceSplit cuts a reply into sentences (and list items, and lines).
var sentenceSplit = regexp.MustCompile(`[.!?;]+(?:\s|$)|\n+`)

// deniedTools are the tools of have that the text says the agent lacks, in the order of have.
func deniedTools(text string, have []string) []string {
	found := map[string]bool{}
	for _, s := range sentenceSplit.Split(text, -1) {
		if !denialRE.MatchString(s) || !toolnessRE.MatchString(s) {
			continue
		}
		named := false
		lower := strings.ToLower(s)
		for _, n := range have {
			if containsWord(lower, strings.ToLower(n)) {
				found[n], named = true, true
			}
		}
		if !named && todoToolRE.MatchString(s) && (containsWord(lower, "tool") || containsWord(lower, "tools")) {
			found["todowrite"] = true
		}
	}
	var out []string
	for _, n := range have {
		if found[n] {
			out = append(out, n)
		}
	}
	return out
}

// containsWord: w occurs in s with no letter, digit or underscore either side.
func containsWord(s, w string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], w)
		if j < 0 {
			return false
		}
		j += i
		before, after := byte(' '), byte(' ')
		if j > 0 {
			before = s[j-1]
		}
		if k := j + len(w); k < len(s) {
			after = s[k]
		}
		if !wordByte(before) && !wordByte(after) {
			return true
		}
		i = j + 1
	}
}

func wordByte(b byte) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// toolDenialEnded: the turn that just ended (with end_turn) told the user the agent has no
// todo tool, and didn't call it.
func (e *Engine) toolDenialEnded(t *store.Thread, stopReason string) {
	if stopReason != "end_turn" || e.isTidy(t) || t.Archived || t.DoneBy != "" {
		return
	}
	starts, _ := e.st.RecentEvents(t.ID, []string{"run_started"}, 2)
	if len(starts) == 0 {
		return
	}
	turn := starts[len(starts)-1].ID
	if len(starts) == 2 { // the turn this note started gets none: it's told once
		if noted, ok := e.toolDenialAsked.Load(t.ID); ok && noted.(int64) == starts[0].ID {
			return
		}
	}
	evs, _ := e.st.RecentEvents(t.ID, []string{"assistant_text", "tool_call"}, 200)
	text := ""
	called := map[string]bool{}
	for _, ev := range evs {
		if ev.ID < turn {
			continue
		}
		var p struct{ Text, Title, Status string }
		_ = json.Unmarshal(ev.Payload, &p)
		if ev.Type == "assistant_text" {
			text = p.Text // (the last one: what the turn ended saying)
		} else if p.Status == "completed" {
			called[p.Title] = true
			if todoCall(p.Title) { // ("3 todos": OpenCode's title for a todowrite call)
				called["todowrite"] = true
			}
		}
	}
	if text == "" {
		return
	}
	if len(deniedTools(text, []string{"todowrite"})) == 0 || called["todowrite"] {
		return
	}
	if n, _ := e.st.PendingMail(t.ID); n > 0 { // (a new turn comes anyway; its message matters more)
		return
	}
	e.toolDenialAsked.Store(t.ID, turn)
	body := "[Switchboard] You told the user you have no todo tool. You do: `todowrite` is in the tool list every " +
		"request you get carries, and the list is yours to rewrite at any time. If the user asked you to change your todo " +
		"list (tick, cancel or clear items), do it now with `todowrite` and say so in one line; otherwise carry on. " +
		"Don't apologise at length or repeat your earlier answer."
	if err := e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: "system", Body: body}); err == nil { // ("system": a context clear drops it)
		e.wake(t.ID)
	}
}
