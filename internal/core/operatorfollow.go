package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- Operator hears back from the chats it gave work to ----------

// A conversation follows a chat from the moment one of its cards gave the chat work (a message,
// an answer, a new chat, an automation's run) until the chat finishes, fails or is stopped, or
// the user stops following it. What the chat came to is news: a note of the server's own words
// (ids and a state, never what the agent wrote) that starts a turn. News waits opWakeDelay for
// more, and is read afresh then, so a chat between two of its turns isn't told as finished. A
// conversation starts opMaxWakes turns this way until the user acts in it again; past that, or
// when Operator can't run (off, the daily cap), news waits for the user's next message.

// opFollowing are the chats a conversation follows, as the apps show them.
func (e *Engine) opFollowing(conv string) []store.OpFollow {
	fs, err := e.st.OpFollows(conv)
	if err != nil {
		return []store.OpFollow{}
	}
	for i := range fs {
		if t, err := e.st.Thread(fs[i].ChatID); err == nil {
			fs[i].Title = opChatName(t)
		}
		fs[i].ProjectName = e.projectLabel(fs[i].ProjectID)
	}
	return fs
}

// opFollow follows a chat that a card of the conversation just gave work to.
func (e *Engine) opFollow(conv, chat string) {
	t, err := e.st.Thread(chat)
	if err == nil {
		err = e.st.FollowOpChat(conv, t.ID, t.ProjectID, opMaxFollows)
	}
	if err != nil {
		log.Printf("operator: %s: following %s: %v", conv, chat, err)
		return
	}
	select { // (it may have ended before it was followed)
	case e.op.followed <- conv:
	default:
	}
}

// OperatorUnfollow stops a conversation's following of a chat, at the user's word.
func (e *Engine) OperatorUnfollow(conv, chat string) (*store.OpConversation, error) {
	if _, err := e.st.OpConversation(conv); err != nil {
		return nil, err
	}
	if _, err := e.st.UnfollowOpChat(conv, chat); err != nil {
		return nil, err
	}
	e.opChanged(conv)
	return e.OperatorConversation(conv)
}

// opFollowState is what a followed chat came to, and the newest thing it asks the user ("" none).
func (e *Engine) opFollowState(chat string) (state, ask string) {
	t, err := e.st.Thread(chat)
	if err != nil {
		return "stopped", ""
	}
	if open, err := e.st.OpenInboxOf([]string{t.ID}); err == nil && len(open) > 0 {
		return "asks", open[len(open)-1].ID
	}
	switch t.Status {
	case "error":
		if e.ModelWaitOf(t.ID) == nil { // (else it carries on by itself: modelwait.go)
			return "failed", ""
		}
	case "stopped":
		return "stopped", ""
	case "done":
		return "finished", ""
	case "idle":
		mail, _ := e.st.PendingMail(t.ID)
		if mail == 0 && !e.busy(t.ID) && !e.modelResuming(t.ID) && !e.busyHelpers(t.ID, 0) {
			return "finished", ""
		}
	}
	return "working", ""
}

var opNewsWords = map[string]string{
	"finished": "finished its turn, and nothing of it is still working",
	"failed":   "failed (its state is error)",
	"stopped":  "was stopped",
	"asks":     "asks the user something (waiting_on_you has it)",
}

// opTellNews looks at the chats a conversation follows and queues what is new of them, which
// starts a turn (unless it is held: see above).
func (e *Engine) opTellNews(conv string) {
	e.op.newsMu.Lock()
	defer e.op.newsMu.Unlock()
	c, err := e.st.OpConversation(conv)
	if err != nil {
		return
	}
	follows := e.opFollowing(conv)
	var news []store.OpFollow
	asked := map[string]string{}
	changed := false
	lines := []string{"[Switchboard] News of the chats you follow, from the server's records:"}
	for _, f := range follows {
		state, ask := e.opFollowState(f.ChatID)
		if state != f.State {
			changed, f.State, f.Since = true, state, e.now().UnixMilli()
			_ = e.st.SetOpFollowState(conv, f.ChatID, state, f.Since)
		}
		if state == "working" || (state == "asks" && ask == f.Told) {
			continue
		}
		if state == "asks" {
			asked[f.ChatID] = ask
		}
		news = append(news, f)
		lines = append(lines, fmt.Sprintf("- %s (project %s) %s", f.ChatID, f.ProjectID, opNewsWords[state]))
	}
	if len(news) == 0 {
		if changed {
			e.opChanged(conv)
		}
		return
	}
	lines = append(lines, "(This isn't the user writing.) Look at what each did (read_transcript with last), and tell the user in a few lines what came of the work you gave it and what needs them.")
	wake := c.Wakes < opMaxWakes && e.opReady() == nil
	if err := e.st.QueueOpNews(conv, strings.Join(lines, "\n"), news, asked, wake); err != nil {
		log.Printf("operator: %s: news of its chats: %v", conv, err)
		return
	}
	for _, f := range news {
		e.opEmit(conv, c.Scope, "op_news", map[string]any{"chat": f.ChatID, "title": f.Title, "project": f.ProjectID, "project_name": f.ProjectName,
			"news": f.State, "held": !wake}, false, store.OpRef{ProjectID: f.ProjectID, ChatID: f.ChatID})
	}
	e.opChanged(conv)
	if wake {
		e.opKick(conv)
	}
}

// opFollowersNear are the conversations that follow a chat, or one whose agent it is.
func (e *Engine) opFollowersNear(chat string) []string {
	var out []string
	for i := 0; chat != "" && i < 10; i++ {
		ids, err := e.st.OpFollowersOf(chat)
		if err != nil {
			return out
		}
		out = append(out, ids...)
		t, err := e.st.Thread(chat)
		if err != nil {
			return out
		}
		chat = t.ParentID
	}
	return out
}

// RunOperatorFollow follows the chats' events until ctx ends, and tells the conversations that
// follow them what they came to.
func (e *Engine) RunOperatorFollow(ctx context.Context) {
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	if ids, err := e.st.OpWakesQueued(); err == nil { // (news a stop left waiting for its turn)
		for _, id := range ids {
			e.opKick(id)
		}
	}
	due := map[string]time.Time{} // conversation → when its news is told
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	soon := func(ids []string) {
		for _, id := range ids {
			if _, ok := due[id]; !ok {
				due[id] = time.Now().Add(opWakeDelay)
			}
		}
	}
	all := func() {
		fs, _ := e.st.OpFollows("")
		for _, f := range fs {
			soon([]string{f.ConversationID})
		}
	}
	all() // (what happened while the server was down)
	for {
		next := time.Hour
		for _, at := range due {
			next = min(next, max(time.Until(at), 0))
		}
		timer.Reset(next)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			now := time.Now()
			for id, at := range due {
				if !at.After(now) {
					delete(due, id)
					e.opTellNews(id)
				}
			}
		case id := <-e.op.followed:
			soon([]string{id})
		case ev := <-sub.C:
			if sub.TakeLagged() {
				all()
			}
			switch ev.Type {
			case "status":
				var p struct{ Status string }
				if json.Unmarshal(ev.Payload, &p) == nil && p.Status != "running" && p.Status != "starting" {
					soon(e.opFollowersNear(ev.ThreadID))
				}
			case "question", "approval":
				soon(e.opFollowersNear(ev.ThreadID))
			}
		}
	}
}
