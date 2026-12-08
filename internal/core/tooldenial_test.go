package core

import (
	"slices"
	"strings"
	"testing"
)

func TestDeniedTools(t *testing.T) {
	have := []string{"todowrite", "read", "glob", "grep", "webfetch", "switchboard_memory_read", "switchboard_spawn_agent"}
	for text, want := range map[string][]string{
		// the live coordinator's answers, 2026-12-06
		"I don't have a tool that can flip todo items to completed — that toggle lives in your UI and is reserved for you.":                                                                                          {"todowrite"},
		"I can't resolve it from my side — the `todowrite` tool isn't exposed in this session, and the standing rule reserves it to you.":                                                                            {"todowrite"},
		"**Why I can't resolve it automatically:**\n\n1. **No `todowrite` tool** — I don't have a tool to update, tick, or cancel todos in this session. My available tools are read-only (`glob`, `grep`, `read`).": {"todowrite"},
		"I can't use switchboard_memory_read: it's not available to me.":                                                                                                                                             {"switchboard_memory_read"},
		// not denials of a tool it has
		"My available tools are `glob`, `grep` and `read`.":                                     nil,
		"I don't have the PR number yet; switchboard_spawn_agent started an agent to find it.":  nil,
		"I don't have a tool to push branches: an agent does that.":                             nil,
		"Todos ticked: 3 done, 1 left.":                                                         nil,
		"The todo list is up to date.":                                                          nil,
		"There's no bash tool here (I'm the coordinator), so I started an agent for the build.": nil,
	} {
		if got := deniedTools(text, have); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

// A coordinator that tells the user it has no todo tool is told it has, once, and gets a turn
// to use it if the user asked; the turn that note started isn't told again, and a turn that called the
// tool isn't told at all.
func TestToolDenialEndedIsToldOnce(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	lead, _ := e.st.Thread(a.lead.ID)
	turn := func(text string, calls ...string) {
		e.Emit(lead.ProjectID, lead.ID, "run_started", map[string]any{"mail_ids": []int64{}}, false)
		for _, c := range calls {
			e.Emit(lead.ProjectID, lead.ID, "tool_call", map[string]string{"title": c, "status": "completed"}, false)
		}
		e.Emit(lead.ProjectID, lead.ID, "assistant_text", map[string]string{"text": text}, false)
		e.toolDenialEnded(lead, "end_turn")
	}
	note := func() string {
		mails, _ := e.st.TakeMail(lead.ID, 5, false)
		if len(mails) == 0 {
			return ""
		}
		return mails[0].Body
	}
	denial := "I can't resolve it: the `todowrite` tool isn't exposed in this session."
	turn(denial)
	got := note()
	if !strings.Contains(got, "no todo tool") || !strings.Contains(got, "You do: `todowrite`") || !strings.Contains(got, "If the user asked") {
		t.Fatalf("note: %q", got)
	}
	turn(denial) // the turn the note started
	if got := note(); got != "" {
		t.Fatalf("told twice in a row: %q", got)
	}
	turn("Cleared the list.", "1 todos")
	turn(denial, "4 todos") // it called the tool in this very turn: nothing to tell
	if got := note(); got != "" {
		t.Fatalf("a turn that used the tool: %q", got)
	}
	turn("Nothing to do here.")
	turn(denial) // a later turn: told again
	if got := note(); got == "" {
		t.Fatal("a later turn wasn't told")
	}
	// a coordinator has no shell: saying so is no denial of a tool it has; and a Switchboard
	// tool that reads like one is never answered (the note would push it to wait, merge or spawn)
	for _, text := range []string{
		"I don't have a bash tool here, so an agent runs the build.",
		"The report isn't available yet; I'll check with `switchboard_wait_for_messages`.",
		"`switchboard_merge_pull_request` isn't available until you confirm the merge.",
		"I don't have access to switchboard_spawn_agent for that: the agent limit is reached.",
	} {
		turn("Nothing to do here.")
		turn(text)
		if got := note(); got != "" {
			t.Fatalf("%q: %q", text, got)
		}
	}
	e.Emit(lead.ProjectID, lead.ID, "run_started", map[string]any{"mail_ids": []int64{}}, false)
	e.Emit(lead.ProjectID, lead.ID, "assistant_text", map[string]string{"text": denial}, false)
	e.toolDenialEnded(lead, "cancelled") // stopped: not its choice
	if got := note(); got != "" {
		t.Fatalf("a stopped turn: %q", got)
	}
}
