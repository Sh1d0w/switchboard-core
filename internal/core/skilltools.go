package core

import (
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Tools that come with a skill: their definitions are long and most chats never use them, so
// a chat is offered one only once it has loaded a skill that uses it (switchboard_skill, or the
// user's /name), for the rest of its context (a clear drops them). The runner tells OpenCode
// the list changed (runner/toolsync.ts), so the tool is there from the agent's next step.
//
// skillHome names the skill that teaches each one (what the agent is told to load); any other
// skill whose instructions call the tool (switchboard_<tool>) unlocks it too, a project's own included.
var skillHome = map[string]string{
	"record":     "record-flows",
	"video":      "video-edit",
	"motion":     "motion-video",
	"graphic":    "graphics",
	"design_kit": "design-canvas",
}

var skillToolRe = lazyRegexp(`\bswitchboard_(record|video|motion|graphic|design_kit)\b`)

func skillToolsKey(threadID string) string { return "skill_tools:" + threadID }

// skillGated: the tool comes with a skill.
func skillGated(name string) bool { _, ok := skillHome[name]; return ok }

// relistsTools: the chat's model takes a changed tool list at its next step. Claude Code (the
// Claude subscription's Claude Agent provider) takes it once per prompt, so a tool a skill
// brought mid-turn would come a turn late: those chats get the gated tools from the start.
func (e *Engine) relistsTools(t *store.Thread) bool { return !isClaudeSub(e.st, t.ModelID) }

// unlockedTools: the gated tools the chat's loaded skills brought.
func (e *Engine) unlockedTools(t *store.Thread) map[string]bool {
	return splitTools(e.st.Setting(skillToolsKey(t.ID)))
}

func splitTools(v string) map[string]bool {
	out := map[string]bool{}
	for _, n := range strings.Split(v, ",") {
		if n != "" {
			out[n] = true
		}
	}
	return out
}

// toolsOfSkill: the gated tools a skill brings.
func toolsOfSkill(s *Skill) []string {
	var out []string
	for tool, home := range skillHome {
		if s.Name == home {
			out = append(out, tool)
		}
	}
	for _, m := range skillToolRe.FindAllStringSubmatch(s.Body, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}

// unlockSkillTools records the gated tools a loaded skill brings; it returns those new to the chat.
func (e *Engine) unlockSkillTools(t *store.Thread, s *Skill) []string {
	if leanChat(t) { // (a coordinator never has them)
		return nil
	}
	e.skillToolsMu.Lock()
	defer e.skillToolsMu.Unlock()
	v, err := e.st.SettingErr(skillToolsKey(t.ID))
	if err != nil {
		log.Printf("skill tools of %s: %v", t.ID, err)
		return nil
	}
	have := splitTools(v)
	var added []string
	for _, n := range toolsOfSkill(s) {
		if !have[n] {
			have[n] = true
			added = append(added, n)
		}
	}
	if len(added) == 0 {
		return nil
	}
	all := make([]string, 0, len(have))
	for n := range have {
		all = append(all, n)
	}
	slices.Sort(all)
	if err := e.st.SetSetting(skillToolsKey(t.ID), strings.Join(all, ",")); err != nil {
		log.Printf("skill tools of %s: %v", t.ID, err)
		return nil
	}
	return added
}

// forgetSkillTools: the chat's context starts again, without the skills it had loaded.
func (e *Engine) forgetSkillTools(t *store.Thread) {
	e.skillToolsMu.Lock()
	defer e.skillToolsMu.Unlock()
	if err := e.st.DeleteSettings(skillToolsKey(t.ID)); err != nil {
		log.Printf("skill tools of %s: %v", t.ID, err)
	}
}

var invokedSkillRe = lazyRegexp(`^\[Switchboard\] The user invoked the skill "([a-z0-9][a-z0-9-]{0,39})"`)

// unlockInvokedSkills: messages handed to the agent that ran a skill (/name, expandSlash)
// bring its tools (after a clear that came between); it returns the skills that brought new
// ones. A /name the user asked of a consult agent is the consult's (askConsult).
func (e *Engine) unlockInvokedSkills(t *store.Thread, mails []store.Mail) {
	for _, s := range e.invokedSkills(t, mails) {
		e.unlockSkillTools(t, s)
	}
}

// invokedSkills: the skills those messages ran that bring tools the chat lacks.
func (e *Engine) invokedSkills(t *store.Thread, mails []store.Mail) []*Skill {
	if leanChat(t) || !e.relistsTools(t) { // (none, or all of them already)
		return nil
	}
	var out []*Skill
	var have map[string]bool
	for _, m := range mails {
		if m.Kind != "user" || strings.Contains(m.Body, consultNoteHead) {
			continue
		}
		sm := invokedSkillRe.FindStringSubmatch(m.Body)
		if sm == nil {
			continue
		}
		s, err := e.Skill(t.ProjectID, sm[1], "")
		if err != nil {
			continue
		}
		if have == nil {
			have = e.unlockedTools(t)
		}
		if slices.ContainsFunc(toolsOfSkill(s), func(n string) bool { return !have[n] }) {
			out = append(out, s)
		}
	}
	return out
}

// skillsMidTurnNote: OpenCode lists a tool a skill brought mid-turn only after the agent's next
// switchboard_skill call (runner/mcp.ts), so the agent is told to make it.
func skillsMidTurnNote(skills []*Skill) string {
	if len(skills) == 0 {
		return ""
	}
	return fmt.Sprintf("[Switchboard] The tools of the skill %q come with switchboard_skill: call it with that name before you use them.", skills[0].Name)
}

// skillToolsNote: what the agent hears with a skill that brought tools.
func skillToolsNote(added []string) string {
	names := make([]string, len(added))
	for i, n := range added {
		names[i] = "switchboard_" + n
	}
	return "[Switchboard] This skill's tools are now among yours: " + strings.Join(names, ", ") + "."
}
