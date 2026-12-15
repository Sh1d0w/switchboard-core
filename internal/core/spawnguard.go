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
// (mentions.go). It stays open (store/mentions.go) until an agent is started on it: the first
// agent started without `model` runs it, so leaving `model` out can't put the work on another
// model, and later ones must name theirs. A coordinator that left it out once (2026-12-14) saw
// the wrong model in the result, had no way to stop the agent, and started the same task five
// times more; hence also: no second agent with the very same task while the first is there,
// and stop_agent for an agent started by mistake.

// spawnWhy is where a new agent's model came from.
type spawnWhy int

const (
	modelLeftOut   spawnWhy = iota // the default (no mention open)
	modelNamed                     // the chat passed `model`, or the pending spawn it starts had one
	modelMentioned                 // the one model the user mentioned that no agent runs yet
	modelDefault                   // "default": the default although the user mentioned one
)

// spawnModelArg is the model a spawn_agent starts its agent on ("" the default) and why: the
// one it names ("default": the default); left out, the model of the pending spawn it starts,
// or in the coordinator the one model the user mentioned that no agent was started on yet.
// Several open: refused, it must name one; all used: refused too, it must say whether this
// agent's work is for one of them as well.
func (e *Engine) spawnModelArg(t *store.Thread, model, pending string) (string, spawnWhy, error) {
	switch {
	case strings.EqualFold(model, "default"):
		return "", modelDefault, nil
	case model != "":
		return model, modelNamed, nil
	}
	if id := strings.TrimSpace(pending); id != "" {
		if p, err := e.st.PendingSpawn(id); err == nil && p.ThreadID == t.ID {
			return p.Model, modelNamed, nil // (a mention's when it was for that one; "" the default)
		}
	}
	if !leanChat(t) { // (a mention elsewhere asks a consult agent: mentions.go)
		return "", modelLeftOut, nil
	}
	ids, used := e.st.OpenMentions(t.ID)
	open := openOnes(ids, used)
	switch {
	case len(open) == 1:
		return open[0], modelMentioned, nil
	case len(open) > 1:
		return "", modelLeftOut, fmt.Errorf("not started: the user mentioned several models for work no agent has started yet (%s); pass as `model` "+
			"the one this agent's work is for (\"default\" for work none of them is for)", e.mentionList(open))
	case len(ids) > 0:
		return "", modelLeftOut, fmt.Errorf("not started: you already started an agent on the model the user mentioned (%s). Pass `model` for this one: "+
			"that id again if the user meant this work for it too, else \"default\"", e.mentionList(ids))
	}
	return "", modelLeftOut, nil
}

// openOnes are the mentioned models no agent was started on yet.
func openOnes(ids, used []string) []string {
	var out []string
	for _, id := range ids {
		if !slices.Contains(used, id) {
			out = append(out, id)
		}
	}
	return out
}

// spawnModelLine is what spawn_agent's result adds about the agent's model (after the mention
// it runs was used up): that it's the one the user mentioned, or that the user mentioned
// another for work no agent has started (the chat can still stop it and start it again).
func (e *Engine) spawnModelLine(t *store.Thread, child *store.Thread, why spawnWhy) string {
	if why == modelMentioned {
		return " That is the model the user mentioned for this work."
	}
	if why == modelDefault || !leanChat(t) {
		return ""
	}
	open := openOnes(e.st.OpenMentions(t.ID))
	if len(open) == 0 {
		return ""
	}
	return fmt.Sprintf(" Note: the user mentioned %s for work no agent has started yet, and this agent runs %s. If the mention was for this work, "+
		"stop it with stop_agent and start it again with that model.", e.mentionList(open), e.modelName(child.ModelID))
}

// mentionsLine is the coordinator's state note's line on the models the user mentioned for
// work no agent was started on yet ("" none).
func (e *Engine) mentionsLine(t *store.Thread) string {
	open := openOnes(e.st.OpenMentions(t.ID))
	if len(open) == 0 {
		return ""
	}
	return fmt.Sprintf("\nThe user mentioned %s for work no agent has started yet: an agent you start for it runs it (one mentioned: even "+
		"without `model`). Other work: `model: \"default\"`.\n", e.mentionList(open))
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
// was given this very task (spacing and case aside), or nil. Whatever its role: the same task
// is the same work. Called under the project's spawn lock (spawnPrepared), so two calls in one
// breath can't both pass. (A task with a project secret in it is stored masked, and so never
// matches: those are rare, and this is a guard against a repeated call, not a search.)
func (e *Engine) sameTaskAgent(t *store.Thread, task string) *store.Thread {
	task = sameTaskKey(task)
	if task == "" {
		return nil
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
		default:
			live[k.ID] = k
		}
	}
	if len(live) == 0 {
		return nil
	}
	// their tasks, as their starts recorded them (helperTask; read once for all of them)
	evs, err := e.st.RecentEvents(t.ID, []string{"subagent_started"}, 500)
	if err != nil {
		return nil
	}
	for _, ev := range evs {
		var p struct{ Child, Task string }
		if json.Unmarshal(ev.Payload, &p) == nil && live[p.Child] != nil && sameTaskKey(p.Task) == task {
			return live[p.Child]
		}
	}
	return nil
}

func sameTaskKey(task string) string { return strings.ToLower(strings.Join(strings.Fields(task), " ")) }

// sameTaskError is spawn_agent's refusal of a task an agent of the chat already has.
func (e *Engine) sameTaskError(k *store.Thread) error {
	return fmt.Errorf("not started: your agent %s%s (%s, on %s) already has this very task. More work on it goes to it with send_message; "+
		"to replace it (another model, a changed task), stop it with stop_agent first, then start the new one", k.ID, roleTag(k.Role), k.Status, e.modelName(k.ModelID))
}

// stopAgent is stop_agent: t stops an agent it started (and that agent's own agents), as the
// user's Stop does: its turn ends, what it waited for goes (not the user's messages to it), and
// Switchboard doesn't start it again for its own notes. Its workspace and branch stay; a
// message or the user brings it back, and then it reads why it was stopped.
func (e *Engine) stopAgent(t *store.Thread, id, reason string) (string, error) {
	reason = strings.TrimRight(strings.TrimSpace(reason), ".")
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
	case k.Archived || k.DoneBy != "":
		return fmt.Sprintf("%s%s is done already: nothing to stop.", k.ID, roleTag(k.Role)), nil
	case k.Status == "error":
		return fmt.Sprintf("%s%s has failed already: nothing to stop.", k.ID, roleTag(k.Role)), nil
	case e.userStopped(k):
		return fmt.Sprintf("%s%s is stopped already.", k.ID, roleTag(k.Role)), nil
	}
	e.markUserStopped(k.ID, true) // (stopped on purpose: not an idle pause that Switchboard undoes)
	if err := e.stop(k.ID, true, t.ID); err != nil {
		return "", err
	}
	text := fmt.Sprintf("Stopped: %s.", reason)
	_ = e.st.PutMail(&store.Mail{ThreadID: k.ID, FromThread: t.ID, Kind: store.NoteMail,
		Body: fmt.Sprintf("[Switchboard] %s stopped you: %s. Don't carry on with your task unless you're asked to.", e.agentLabel(t.ID), reason)})
	e.Emit(k.ProjectID, k.ID, "agent_message", map[string]any{"from": t.ID, "to": k.ID, "text": text, "kind": "agent", "starts_turn": false}, false)
	return fmt.Sprintf("Stopped %s%s (its own agents too). Its workspace and branch are kept: a message from you brings it back. "+
		"Tell the user why, and update your todo list.", k.ID, roleTag(k.Role)), nil
}
