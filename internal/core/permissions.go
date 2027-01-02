package core

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Ask mode: in a project set to "ask", OpenCode asks before every command and file edit,
// and each request waits for the user as an approval card (chat and inbox). Unanswered
// requests are denied after a while, and when the chat is stopped or the daemon restarts.

const permissionWait = 30 * time.Minute

type pendingPermission struct {
	thread string
	answer chan bool
}

// askPermission decides one of the agent's tool requests.
func (e *Engine) askPermission(ctx context.Context, t *store.Thread, req map[string]any) bool {
	p, err := e.st.Project(t.ProjectID)
	if err != nil || p.Permission != "ask" {
		e.Emit(t.ProjectID, t.ID, "permission", map[string]any{"request": req, "decision": "allow", "mode": "auto"}, false)
		return true
	}
	tool, _ := req["tool"].(map[string]any)
	title, _ := tool["title"].(string)
	kind, _ := tool["kind"].(string)
	detail, field := toolDetail(tool["rawInput"])
	if kind != "edit" && kind != "execute" { // OpenCode often says "other"; the input tells
		kind = map[string]string{"command": "execute", "filePath": "edit", "path": "edit"}[field]
	}
	body, _ := json.Marshal(map[string]string{"action": "tool", "title": clip(title, 200), "kind": kind, "detail": detail})
	it := &store.InboxItem{ID: store.NewID("ib_"), ProjectID: t.ProjectID, ThreadID: t.ID, Kind: "approval", Body: string(body)}
	// (waiting before it can be seen: an answer or a Stop right after would be lost)
	pp := &pendingPermission{thread: t.ID, answer: make(chan bool, 1)}
	e.permissions.Store(it.ID, pp)
	defer e.permissions.Delete(it.ID)
	if err := e.st.PutInbox(it); err != nil {
		return false
	}
	e.Emit(t.ProjectID, t.ID, "approval", map[string]string{"id": it.ID, "action": "tool", "title": title, "kind": kind, "detail": detail}, false)
	timer := time.NewTimer(permissionWait)
	defer timer.Stop()
	select {
	case ok := <-pp.answer:
		if ok {
			return true
		}
	case <-ctx.Done(): // the runner went away (stopped, restarted)
	case <-timer.C:
	}
	e.expirePermission(it.ID)
	return false
}

// toolDetail is the part of a tool's input the user needs to judge it (the command, the
// file or the address) and which field it came from.
func toolDetail(raw any) (string, string) {
	in, _ := raw.(map[string]any)
	for _, k := range []string{"command", "filePath", "path", "url"} {
		if v, ok := in[k].(string); ok && v != "" {
			return clip(v, 2000), k
		}
	}
	b, _ := json.Marshal(raw)
	return clip(string(b), 2000), ""
}

// resolvePermission delivers the user's answer to a waiting request. An answer nothing
// waits for anymore (timed out, chat stopped) counts as denied.
func (e *Engine) resolvePermission(it *store.InboxItem, approved bool) {
	delivered := false
	if v, ok := e.permissions.Load(it.ID); ok {
		select {
		case v.(*pendingPermission).answer <- approved:
			delivered = true
		default:
		}
	}
	e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": approved && delivered, "action": "tool"}, false)
}

// expirePermission closes a request nobody answered (or that can't be answered anymore).
func (e *Engine) expirePermission(id string) {
	if it, err := e.st.AnswerInbox(id, "deny"); err == nil {
		e.Emit(it.ProjectID, it.ThreadID, "approval_resolved", map[string]any{"id": it.ID, "approved": false, "action": "tool"}, false)
	}
}

// denyPermissions denies a chat's waiting requests (it was stopped).
func (e *Engine) denyPermissions(threadID string) {
	e.permissions.Range(func(k, v any) bool {
		if p := v.(*pendingPermission); p.thread == threadID {
			select {
			case p.answer <- false:
			default:
			}
			e.expirePermission(k.(string))
		}
		return true
	})
}

// expireOrphanedPermissions answers requests left from before a restart: nothing waits for
// them anymore.
func (e *Engine) expireOrphanedPermissions() {
	items, err := e.st.Inbox(true)
	if err != nil {
		return
	}
	for _, it := range items {
		if it.Kind == "approval" && strings.Contains(it.Body, `"action":"tool"`) {
			if _, ok := e.permissions.Load(it.ID); !ok {
				e.expirePermission(it.ID)
			}
		}
	}
}
