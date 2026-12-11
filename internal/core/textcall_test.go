package core

import (
	"strings"
	"testing"
)

func TestTextToolCall(t *testing.T) {
	for text, want := range map[string]string{
		`{"name":"bash","args":{"command":"ls -la /work/ 2>&1"}}`:                  "bash",
		"```json\n{\"name\": \"switchboard_spawn_agent\", \"arguments\": {}}\n```": "switchboard_spawn_agent",
		`  {"name":"read","input":{"path":"a.go"}}  `:                              "read",
		`{"name":"Ada","age":3}`:                                                   "", // (JSON, but not a call)
		`Done. {"name":"bash","args":{}}`:                                          "", // (words around it: an explanation, not a call)
		`I'll run {"name":"bash"} next.`:                                           "",
		`{"name":"bash","args":{"command":"ls"}`:                                   "", // (not even JSON)
	} {
		got, ok := textToolCall(text)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", text, got, ok)
		}
	}
}

// A coordinator whose turn ended on a tool call written as text is told so once, with what it
// can do instead, and a new turn starts; the turn that note started isn't told again.
func TestTextCallEndedIsToldOnce(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	lead, _ := e.st.Thread(a.lead.ID)
	turn := func(text string) {
		e.Emit(lead.ProjectID, lead.ID, "run_started", map[string]any{"mail_ids": []int64{}}, false)
		e.Emit(lead.ProjectID, lead.ID, "assistant_text", map[string]string{"text": text}, false)
		e.textCallEnded(lead, "end_turn")
	}
	note := func() string {
		mails, _ := e.st.TakeMail(lead.ID, 5, false)
		if len(mails) == 0 {
			return ""
		}
		return mails[0].Body
	}
	turn(`{"name":"bash","args":{"command":"ls /work"}}`)
	got := note()
	if !strings.Contains(got, `tool call written as text ("bash")`) || !strings.Contains(got, "switchboard_spawn_agent") {
		t.Fatalf("note: %q", got)
	}
	turn(`{"name":"bash","args":{"command":"ls /work"}}`) // the turn the note started
	if got := note(); got != "" {
		t.Fatalf("told twice in a row: %q", got)
	}
	turn("Started two agents.")
	turn(`{"name":"bash","args":{}}`) // a later turn: told again
	if got := note(); got == "" {
		t.Fatal("a later turn wasn't told")
	}
	e.Emit(lead.ProjectID, lead.ID, "run_started", map[string]any{"mail_ids": []int64{}}, false)
	e.Emit(lead.ProjectID, lead.ID, "assistant_text", map[string]string{"text": `{"name":"bash","args":{}}`}, false)
	e.textCallEnded(lead, "cancelled") // stopped: not its choice
	if got := note(); got != "" {
		t.Fatalf("a stopped turn: %q", got)
	}
}

// An agent resumed for a tool call it wrote as text didn't end silently: its coordinator isn't
// told so (the guard runs first and leaves the agent a message).
func TestTextCallAgentIsntReportedSilent(t *testing.T) {
	a := newAdvisorSetup(t)
	e := a.e
	h, _ := e.st.Thread(a.helper.ID)
	rt := &threadRT{id: h.ID}
	e.Emit(h.ProjectID, h.ID, "run_started", map[string]any{"mail_ids": []int64{}}, false)
	e.Emit(h.ProjectID, h.ID, "assistant_text", map[string]string{"text": `{"name":"todowrite","args":{"todos":[]}}`}, false)
	e.textCallEnded(h, "end_turn")
	e.endedSilently(rt, h, false, "")
	mails, _ := e.st.TakeMail(a.lead.ID, 10, false)
	for _, m := range mails {
		if strings.Contains(m.Body, "ended its turn without reporting") {
			t.Fatalf("the coordinator was told: %q", m.Body)
		}
	}
	if got, _ := e.st.TakeMail(h.ID, 5, false); len(got) != 1 || !strings.Contains(got[0].Body, "tool call written as text") {
		t.Fatalf("the agent: %+v", got)
	}
	// without the guard's message, the same silent end is reported
	e.Emit(h.ProjectID, h.ID, "run_started", map[string]any{"mail_ids": []int64{}}, false)
	e.Emit(h.ProjectID, h.ID, "assistant_text", map[string]string{"text": "Looking into it."}, false)
	e.endedSilently(rt, h, false, "")
	mails, _ = e.st.TakeMail(a.lead.ID, 10, false)
	if len(mails) == 0 || !strings.Contains(mails[len(mails)-1].Body, "ended its turn without reporting") {
		t.Fatalf("a silent end wasn't reported: %+v", mails)
	}
}
