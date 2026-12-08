package core

// A tool call written as text. A small model sometimes ends its turn with a reply that is
// only a tool call ({"name":"bash","args":{"command":"ls /work"}}) instead of making the
// call: nothing runs, the turn ends, and the user reads JSON. inkling-2-mini did it as a
// coordinator three turns running, reaching for a shell it doesn't have, and so never
// started its agents. At the turn's end such a reply gets one note and a new turn; the turn
// that note starts never gets another (no loop).

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// textToolCall is the tool a reply names when the whole reply is a tool call written as JSON
// (fenced or not); ok false for anything else.
func textToolCall(text string) (name string, ok bool) {
	s := strings.TrimSpace(text)
	if f, found := strings.CutPrefix(s, "```"); found { // ```json … ```
		if i := strings.IndexByte(f, '\n'); i >= 0 {
			s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(f[i+1:]), "```"))
		}
	}
	if !strings.HasPrefix(s, "{") {
		return "", false
	}
	var c map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &c) != nil {
		return "", false
	}
	if json.Unmarshal(c["name"], &name) != nil || name == "" {
		return "", false
	}
	for _, k := range []string{"args", "arguments", "parameters", "input"} {
		if _, has := c[k]; has {
			return name, true
		}
	}
	return "", false
}

// textCallEnded: the turn that just ended (with end_turn) said only a tool call, as text.
func (e *Engine) textCallEnded(t *store.Thread, stopReason string) {
	if stopReason != "end_turn" || e.isTidy(t) || t.Archived || t.DoneBy != "" {
		return
	}
	starts, _ := e.st.RecentEvents(t.ID, []string{"run_started"}, 2)
	if len(starts) == 0 {
		return
	}
	turn := starts[len(starts)-1].ID
	if len(starts) == 2 { // the turn this note started gets none: it's told once
		if noted, ok := e.textCallAsked.Load(t.ID); ok && noted.(int64) == starts[0].ID {
			return
		}
	}
	evs, _ := e.st.RecentEvents(t.ID, []string{"assistant_text"}, 1)
	if len(evs) == 0 || evs[len(evs)-1].ID < turn {
		return
	}
	var p struct{ Text string }
	_ = json.Unmarshal(evs[len(evs)-1].Payload, &p)
	name, ok := textToolCall(p.Text)
	if !ok {
		return
	}
	if n, _ := e.st.PendingMail(t.ID); n > 0 { // (a new turn comes anyway; its message matters more)
		return
	}
	e.textCallAsked.Store(t.ID, turn)
	how := "Make the call with your tool interface, not as text."
	if e.leanNow(t) && !strings.HasPrefix(name, "switchboard_") {
		how = "You have no shell or file tools here (you're the coordinator: no checkout): delegate the work with " +
			"switchboard_spawn_agent, or use your switchboard_ tools."
	}
	body := fmt.Sprintf("[Switchboard] Your last reply was a tool call written as text (%q), so nothing ran and your turn "+
		"ended. %s Then carry on with the user's request.", clip(name, 60), how)
	if err := e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: "system", Body: body}); err == nil {
		e.wake(t.ID)
	}
}
