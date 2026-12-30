package core

import "encoding/json"

// The shell command an agent is running, as the runner's tool_progress says, and what it means
// for the user's Send now. On 2026-12-10 the user sent "are you stuck?" five times to an agent
// whose test build took eight minutes with nothing new in the chat, and each Send now killed the
// build (the turn's cancel stops its command), so the time was lost and the agent started again.
// Now an app's Send now while a shell command runs can wait for the command (defer: the apps
// that know it ask for it; released ones keep the old Send now): the user's message goes to the
// agent as soon as it ends (the step after a tool call takes the agent's mail: /interject), and
// the turn goes on. "Interrupt anyway" is the plain Send now, and Stop still stops. The apps show
// the command and how long it has run (the tool_progress's since, and GET /threads/{id}'s
// command), so it doesn't look stuck.

// RunningCommand is the shell command an agent is running.
type RunningCommand struct {
	ID    string `json:"id"`    // its tool call
	Title string `json:"title"` // what the runner calls it (usually the command)
	Since int64  `json:"since"` // ms
}

// trackRunner notes what a runner event says of the turn: the shell commands at work, and the
// turn's error (the runner's first "error" event before a failed run_finished: an error after
// it, "branch not published", is a consequence). It returns the payload to pass on: a running
// shell call's tool_progress gets its since. Only in_progress counts as running (a pending call
// may wait for the user's permission: Send now then cancels as before), and a call the chat has
// had already is OpenCode's history sent again (replayed.go), never a running one.
func (e *Engine) trackRunner(rt *threadRT, typ string, payload json.RawMessage) json.RawMessage {
	switch typ {
	case "run_started", "run_finished":
		rt.mu.Lock()
		rt.cmds = nil
		if typ == "run_started" {
			rt.turnError, rt.heldError = "", nil
			e.planStops.Delete(rt.id)
		}
		rt.mu.Unlock()
	case "error":
		var p struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(payload, &p) == nil && p.Message != "" {
			rt.mu.Lock()
			if rt.turnError == "" {
				rt.turnError = p.Message
			}
			rt.mu.Unlock()
		}
	case "tool_progress", "tool_call":
		var p struct {
			ID     string `json:"id"`
			Kind   string `json:"kind"`
			Status string `json:"status"`
			Title  string `json:"title"`
		}
		if json.Unmarshal(payload, &p) != nil || p.ID == "" {
			return payload
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if typ == "tool_call" || p.Status != "in_progress" {
			if typ == "tool_call" || p.Status == "completed" || p.Status == "failed" {
				delete(rt.cmds, p.ID)
			}
			return payload
		}
		if p.Kind != "execute" || rt.calls != nil && rt.calls.ids[p.ID] {
			return payload
		}
		c := rt.cmds[p.ID]
		if c == nil {
			if rt.cmds == nil {
				rt.cmds = map[string]*RunningCommand{}
			}
			c = &RunningCommand{ID: p.ID, Since: e.now().UnixMilli()}
			rt.cmds[p.ID] = c
		}
		if p.Title != "" {
			c.Title = p.Title
		}
		var m map[string]any
		if json.Unmarshal(payload, &m) != nil || m == nil {
			return payload
		}
		m["since"] = c.Since
		if b, err := json.Marshal(m); err == nil {
			return b
		}
	}
	return payload
}

// RunningCommandOf: the shell command the chat's agent is running now (nil: none; several: the
// one running longest).
func (e *Engine) RunningCommandOf(threadID string) *RunningCommand {
	rt := e.liveRuntime(threadID)
	if rt == nil {
		return nil
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if !rt.busy {
		return nil
	}
	var first *RunningCommand // (several at once: the one running longest)
	for _, c := range rt.cmds {
		if first == nil || c.Since < first.Since || c.Since == first.Since && c.ID < first.ID {
			first = c
		}
	}
	if first == nil {
		return nil
	}
	c := *first
	return &c
}

// SendNowResult: what a Send now did. Interrupted: the turn was cancelled for the user's queued
// messages. Deferred: a shell command is running, and they go to the agent when it ends
// (Command says which).
type SendNowResult struct {
	Interrupted bool            `json:"interrupted"`
	Deferred    bool            `json:"deferred,omitempty"`
	Command     *RunningCommand `json:"command,omitempty"`
}

// SendNow is the user's Send now: with defer, while the agent runs a shell command, the
// messages wait for the command instead of ending it; otherwise Interrupt.
func (e *Engine) SendNow(threadID string, deferToCommand bool) (SendNowResult, error) {
	if deferToCommand {
		if c := e.RunningCommandOf(threadID); c != nil {
			t, err := e.st.Thread(threadID)
			if err != nil {
				return SendNowResult{}, err
			}
			queued, err := e.st.QueuedEvents(threadID)
			if err != nil {
				return SendNowResult{}, err
			}
			if len(queued[threadID]) == 0 {
				return SendNowResult{}, nil // (taken meanwhile: the agent has them)
			}
			e.Emit(t.ProjectID, t.ID, "interrupt_deferred", map[string]any{"events": queued[threadID], "command": c}, false)
			return SendNowResult{Deferred: true, Command: c}, nil
		}
	}
	ok, err := e.Interrupt(threadID)
	return SendNowResult{Interrupted: ok}, err
}
