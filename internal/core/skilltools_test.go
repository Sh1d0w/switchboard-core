package core

import (
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func offered(e *Engine, th *store.Thread, name string) bool {
	return slices.ContainsFunc(e.toolsFor(th), func(d ToolDef) bool { return d.Name == name })
}

// A skill-gated tool is neither offered nor callable until a skill that brings it is loaded
// (switchboard_skill, or the user's /name as its prompt is handed over); the skill's answer
// names it; a file of the skill or the list brings nothing; a clear takes them back.
func TestSkillGatedTools(t *testing.T) {
	m := newMcpEnv(t)
	e, th := m.e, m.th
	for tool := range skillHome {
		if offered(e, th, tool) {
			t.Errorf("%s offered before its skill", tool)
		}
		if !slices.ContainsFunc(e.toolsWithSkills(th), func(d ToolDef) bool { return d.Name == tool }) {
			t.Errorf("%s isn't among the tools the chat's skills bring", tool)
		}
	}
	_, sub := claudeSubChat(t, e, "https://api.anthropic.com/v1", "sk-ant-oat01-x", "open")
	for tool := range skillHome {
		if !offered(e, sub, tool) {
			t.Errorf("%s not offered to a Claude subscription's chat", tool)
		}
	}
	if _, err := m.call(t, "graphic", `{"name":"x"}`); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Errorf("graphic called before its skill: %v", err)
	}
	if out, err := m.call(t, "skill", `{}`); err != nil || strings.Contains(out, "are now among yours") {
		t.Errorf("the skill list: %v %q", err, clip(out, 200))
	}
	if offered(e, th, "record") {
		t.Error("the skill list brought record")
	}

	out, err := m.call(t, "skill", `{"name":"record-flows"}`)
	if err != nil || !strings.Contains(out, "This skill's tools are now among yours: switchboard_record.") {
		t.Fatalf("record-flows: %v %q", err, clip(out, 300))
	}
	th, _ = e.st.Thread(th.ID)
	if !offered(e, th, "record") || offered(e, th, "video") || offered(e, th, "graphic") {
		t.Errorf("after record-flows: %v", toolNames(e.toolsFor(th)))
	}
	if out, _ := m.call(t, "skill", `{"name":"record-flows"}`); strings.Contains(out, "are now among yours") {
		t.Error("loading it again announced the tool again")
	}
	if out, err := m.call(t, "skill", `{"name":"motion-video"}`); err != nil || !strings.Contains(out, "are now among yours: switchboard_motion.") {
		t.Errorf("motion-video: %v %q", err, clip(out, 300))
	}
	if !offered(e, th, "record") || !offered(e, th, "motion") || offered(e, th, "video") {
		t.Errorf("after motion-video: %v", toolNames(e.toolsFor(th)))
	}

	// a clear: the context (and the skills it had) went
	e.contextWasCleared(th)
	for tool := range skillHome {
		if offered(e, th, tool) {
			t.Errorf("%s still offered after a clear", tool)
		}
	}

	// the user's /name: when its prompt goes to the runner
	body, _ := e.expandSlash(th.ProjectID, "/graphics a social card")
	e.unlockInvokedSkills(th, []store.Mail{{Kind: "agent", Body: body}})
	if offered(e, th, "graphic") {
		t.Error("an agent's message ran a skill")
	}
	asked := store.Mail{Kind: "user", Body: body + "\n\n" + consultNote(&store.Thread{ID: "c1"}, "Opus")}
	if e.invokedSkills(th, []store.Mail{asked}) != nil {
		t.Error("a /name asked of a consult agent unlocks the asker's tools")
	}
	// (mid-turn the agent is told to load it: OpenCode lists it after its next skill call)
	mid := []store.Mail{{Kind: "user", Body: "hi"}, {Kind: "user", Body: body}}
	if n := skillsMidTurnNote(e.invokedSkills(th, mid)); !strings.Contains(n, `"graphics" come with switchboard_skill`) {
		t.Errorf("mid-turn note: %q", n)
	}
	e.unlockInvokedSkills(th, mid)
	if n := skillsMidTurnNote(e.invokedSkills(th, mid)); n != "" {
		t.Errorf("mid-turn note once its tools are there: %q", n)
	}
	if !offered(e, th, "graphic") || offered(e, th, "design_kit") {
		t.Errorf("after /graphics: %v", toolNames(e.toolsFor(th)))
	}
	if _, err := m.call(t, "design_kit", `{"repo":"x"}`); err == nil {
		t.Error("design_kit callable without design-canvas")
	}

	if _, err := e.st.DeleteThreads([]string{th.ID}); err != nil {
		t.Fatal(err)
	}
	if v := e.st.Setting(skillToolsKey(th.ID)); v != "" {
		t.Errorf("the deleted chat's skill tools stay: %q", v)
	}
}
