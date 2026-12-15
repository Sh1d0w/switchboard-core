package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Guards on a chat starting agents (spawn_agent) and its way to take one back (stop_agent).
//
// A model the user @mentions in the coordinator is for the work that message asks for
// (mentions.go): an agent started in that turn without `model` runs it, so an agent can't
// miss it by leaving `model` out. A coordinator that did once (2026-12-14) saw the wrong model
// in the result, had no way to stop the agent, and started the same task five times more;
// hence also: no second agent with the very same task while the first is there, and
// stop_agent for an agent started by mistake.

// spawnWhy is where a new agent's model came from.
type spawnWhy int

const (
	modelLeftOut   spawnWhy = iota // the default (no mention in this turn)
	modelNamed                     // the chat passed `model`
	modelMentioned                 // the one model the user mentioned in this turn
	modelPending                   // the pending spawn it starts kept it
	modelDefault                   // "default": the default although the user mentioned one
)

// spawnModelArg is the model a spawn_agent starts its agent on ("" the default) and why: the
// one it names; left out, the model the pending spawn it starts was to run, or the one model
// the user mentioned in the messages of the coordinator's turn (several: refused, it must
// name one); "default" for the default in spite of a mention.
func (e *Engine) spawnModelArg(t *store.Thread, model, pending string) (string, spawnWhy, error) {
	switch {
	case strings.EqualFold(model, "default"):
		return "", modelDefault, nil
	case model != "":
		return model, modelNamed, nil
	}
	if id := strings.TrimSpace(pending); id != "" {
		if p, err := e.st.PendingSpawn(id); err == nil && p.ThreadID == t.ID && p.Model != "" {
			return p.Model, modelPending, nil
		}
	}
	if !leanChat(t) { // (a mention elsewhere switches the chat itself: mentions.go)
		return "", modelLeftOut, nil
	}
	ms := e.st.Grant(t.ID).Mentions
	switch len(ms) {
	case 0:
		return "", modelLeftOut, nil
	case 1:
		return ms[0], modelMentioned, nil
	}
	return "", modelLeftOut, fmt.Errorf("not started: the user mentioned several models in this turn (%s); pass as `model` the one this agent's work is for "+
		"(\"default\" for work none of them is for)", e.mentionList(ms))
}

// spawnModelLine is what spawn_agent's result adds about the agent's model: that it's the
// one the user mentioned, or that it isn't (the agent can still stop it and start it again).
func (e *Engine) spawnModelLine(t *store.Thread, child *store.Thread, why spawnWhy) string {
	if why == modelMentioned {
		return " That is the model the user mentioned in this turn."
	}
	if why == modelDefault || !leanChat(t) {
		return ""
	}
	ms := e.st.Grant(t.ID).Mentions
	if len(ms) == 0 || slices.Contains(ms, child.ModelID) {
		return ""
	}
	return fmt.Sprintf(" Note: the user mentioned %s in this turn, and this agent runs %s. If the mention was for this work, stop it with stop_agent "+
		"and start it again with that model.", e.mentionList(ms), e.modelName(child.ModelID))
}

// mentionList names mentioned models with their ids, as an agent passes them.
func (e *Engine) mentionList(ids []string) string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = fmt.Sprintf("%s, id %q", e.modelName(id), id)
	}
	return strings.Join(names, "; ")
}

// sameTaskAgent is the agent of t still there (not stopped, done, failed or archived) that
// was given this very role and task (spacing aside), or nil.
func (e *Engine) sameTaskAgent(t *store.Thread, role, task string) *store.Thread {
	task = strings.Join(strings.Fields(task), " ")
	if task == "" {
		return nil
	}
	if role = store.CleanRole(role); role == "" { // (as spawnPrepared keeps it)
		role = "agent"
	}
	kids, err := e.st.Children(t.ID)
	if err != nil {
		return nil
	}
	live := map[string]*store.Thread{}
	for i := range kids {
		k := &kids[i]
		switch {
		case k.Archived || k.DoneBy != "" || isConsult(k) || e.isTidy(k):
		case k.Status == "stopped" || k.Status == "done" || k.Status == "error":
		case !strings.EqualFold(k.Role, role):
		default:
			live[k.ID] = k
		}
	}
	if len(live) == 0 {
		return nil
	}
	// their tasks: as their starts recorded them (helperTask, read once for all of them)
	evs, err := e.st.RecentEvents(t.ID, []string{"subagent_started"}, 500)
	if err != nil {
		return nil
	}
	for _, ev := range evs {
		var p struct{ Child, Task string }
		if json.Unmarshal(ev.Payload, &p) != nil || live[p.Child] == nil {
			continue
		}
		if strings.Join(strings.Fields(p.Task), " ") == task {
			return live[p.Child]
		}
	}
	return nil
}

// stopAgent is stop_agent: t stops an agent it started (and that agent's own agents), as the
// user's Stop does: its turn ends, what it waited for goes, and Switchboard doesn't start it
// again for its own notes. Its workspace and branch stay; a message or the user brings it
// back, and then it reads why it was stopped.
func (e *Engine) stopAgent(t *store.Thread, id, reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return "", fmt.Errorf("give the reason: why the agent is stopped")
	}
	k, err := e.st.Thread(id)
	if err != nil || k.ParentID != t.ID {
		return "", fmt.Errorf("%q isn't an agent you started: you can stop only your own agents", id)
	}
	switch {
	case isConsult(k):
		return "", fmt.Errorf("%s is a consult agent: it ends by itself", k.ID)
	case e.isTidy(k):
		return "", fmt.Errorf("%s tidies the project's memory and isn't stopped by agents", k.ID)
	case k.Archived || k.Status == "done" || k.DoneBy != "":
		return fmt.Sprintf("%s%s is done already: nothing to stop.", k.ID, roleTag(k.Role)), nil
	case e.userStopped(k):
		return fmt.Sprintf("%s%s is stopped already.", k.ID, roleTag(k.Role)), nil
	}
	e.markUserStopped(k.ID, true) // (stopped on purpose: not an idle pause that Switchboard undoes)
	if err := e.Stop(k.ID, true); err != nil {
		return "", err
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: k.ID, FromThread: t.ID, Kind: store.NoteMail,
		Body: fmt.Sprintf("[Switchboard] %s stopped you: %s. Don't carry on with your task unless you're asked to.", e.agentLabel(t.ID), reason)})
	return fmt.Sprintf("Stopped %s%s (its own agents too). Its workspace and branch are kept: a message from you brings it back. "+
		"Tell the user why, and update your todo list.", k.ID, roleTag(k.Role)), nil
}
