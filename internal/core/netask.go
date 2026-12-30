package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Network requests: when a project is on the allowlist (restricted) and the egress proxy
// refuses a host, the chat's agent may ask the user for access (ask_user with a network
// subject). The server validates the request against its own recent block record, builds the
// card from server facts alone, and applies the user's answer here: a grant to this chat
// alone (net_grants, pushed to the chat's machine), the host added to the project's allowlist
// for good, or a denial with a cooldown. The agent never grants anything itself: there is no
// tool path to a grant, and the card's host comes from the block record, never from the
// agent's text.

const (
	netAskBlockWindow = 15 * time.Minute                     // how recent a proxy block must be to be asked about
	netAskCardTTL     = 30 * time.Minute                     // how old a card may be when the user answers it
	netGrantTTL       = 24 * time.Hour                       // how long "Allow for this chat" lasts
	netDenyCooldown   = 24 * time.Hour                       // how long a denied host may not be asked about again
	netAllowlistWord  = "is not in this project's allowlist" // the proxy's refusal a block records
)

// The card's fixed options: only these exact labels are recorded as answers.
const (
	netAskDeny   = "Deny"
	netAskChat   = "Allow for this chat"
	netAskAlways = "Always allow"
)

// netAskHostOK tells whether host is an exact host name that may be asked about: no
// wildcards, presets, ports, paths, userinfo or address literals (a grant is for one host,
// nothing wider).
func netAskHostOK(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	// legacy address forms a lax resolver might read as one (2130706433, 127.1, 0x7f.0.0.1):
	// not host names, and not askable (a grant is for one host)
	numeric := true
	for _, l := range strings.Split(host, ".") {
		if strings.HasPrefix(l, "0x") || strings.HasPrefix(l, "0X") {
			return false
		}
		digits := l != ""
		for i := 0; i < len(l); i++ {
			if l[i] < '0' || l[i] > '9' {
				digits = false
				break
			}
		}
		if !digits {
			numeric = false
		}
	}
	if numeric {
		return false
	}
	for _, l := range strings.Split(host, ".") {
		if l == "" || len(l) > 63 {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
			if !ok {
				return false
			}
			if c == '-' && (i == 0 || i == len(l)-1) {
				return false
			}
		}
	}
	return true
}

// netHostCanon is the form a host is recorded and looked up under. The proxy sees the host
// as the request sent it (a URL's host keeps its case), while an ask lower-cases it; one
// canonical form keeps a refusal askable however its case arrived (a mismatch would only
// ever lose an ask, never widen one).
func netHostCanon(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// netBlockKey is one chat's record of its proxy refusing one host.
func netBlockKey(threadID, host string) string { return threadID + "\x00" + netHostCanon(host) }

// recordNetBlock keeps that a chat's proxy refused host within the ask window (a block a
// network request can cite). Only allowlist refusals are recorded: a host refused for
// resolving to a private address, or with the network off, isn't askable.
func (e *Engine) recordNetBlock(threadID, host string) {
	now := time.Now()
	e.netBlocks.Range(func(k, v any) bool { // (the map stays small: blocks are rare, this is cheap)
		if now.Sub(v.(time.Time)) > netAskBlockWindow {
			e.netBlocks.Delete(k)
		}
		return true
	})
	e.netBlocks.Store(netBlockKey(threadID, host), now)
}

// takeNetBlock returns and removes the chat's record of its proxy refusing host, if it's
// still within the window: a block can be asked about once.
func (e *Engine) takeNetBlock(threadID, host string) (time.Time, bool) {
	v, ok := e.netBlocks.LoadAndDelete(netBlockKey(threadID, host))
	if !ok {
		return time.Time{}, false
	}
	at := v.(time.Time)
	if time.Since(at) > netAskBlockWindow {
		return time.Time{}, false
	}
	return at, true
}

// networkAsk handles ask_user's network subject: it validates the request against the
// server's own record of the chat's proxy refusing the host, then sends the card the server
// builds (the agent's question text and options never reach it).
func (e *Engine) networkAsk(t *store.Thread, host string) (string, error) {
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return "", err
	}
	if p.Network != "restricted" {
		return "", fmt.Errorf("network requests only work when the project's network setting is the allowlist; this project's isn't")
	}
	if hostAllowed(host, p.Allow) {
		return "", fmt.Errorf("%s is already in this project's allowlist; there's nothing to ask", host)
	}
	// (a store that can't be read is a store not asked through: the pending and cooldown
	// checks fail closed, and the insert itself re-checks pending under one lock)
	if pending, err := e.st.HasPendingNetworkQuestion(t.ID); err != nil {
		return "", err
	} else if pending {
		return "", fmt.Errorf("this chat already has a network request waiting for the user; wait for its answer before asking again")
	}
	if denied, err := e.st.NetDeniedRecent(t.ProjectID, host, time.Now().Add(-netDenyCooldown).UnixMilli()); err != nil {
		return "", err
	} else if denied {
		return "", fmt.Errorf("the user denied %s within the last 24 hours; don't ask about it again — find another way, or tell the user what you needed it for", host)
	}
	if _, ok := e.takeNetBlock(t.ID, host); !ok {
		return "", fmt.Errorf("this chat has no recent record of the proxy refusing %s (a block can be asked about for %v after it happens); only ask after a real refusal", host, netAskBlockWindow)
	}
	ask := Ask{Kind: "choice", AllowOther: false, Network: &AskNetwork{Host: host}, Options: []AskOption{
		{Label: netAskDeny, Description: "This chat is told not to retry " + host + "."},
		{Label: netAskChat, Description: "This chat may reach " + host + " for 24 hours, or until it is archived. Other chats stay blocked."},
		{Label: netAskAlways, Description: "Add " + host + " to the project's allowlist: every chat in the project may reach it."},
	}}
	q := host + " " + netAllowlistWord + ", and this chat asked for access to it."
	askJSON, _ := json.Marshal(ask)
	it := &store.InboxItem{ProjectID: t.ProjectID, ThreadID: t.ID, Kind: "question", Body: q, Ask: askJSON}
	defer e.lockAsks([]*store.Thread{t})()
	if err := e.st.PutNetworkQuestion(it); err != nil { // (the pre-check above spent the block record; this is the race it can't close)
		if errors.Is(err, store.ErrPendingNetworkQuestion) {
			return "", fmt.Errorf("this chat already has a network request waiting for the user; wait for its answer before asking again")
		}
		return "", err
	}
	e.askingAgain(t.ID)
	e.Emit(t.ProjectID, t.ID, "question", map[string]any{"id": it.ID, "text": it.Body, "ask": ask}, false)
	return "Question sent to the user (" + it.ID + "): it shows in this chat as a card with its options, so don't repeat or announce it. " +
		"Their answer will arrive as a message; continue with anything that doesn't depend on it, or end your turn.", nil
}

// resolveNetworkAsk applies the user's answer to a network request: the grant or the
// allowlist entry, the audit row, and the mail that wakes the chat. Revalidated at answer
// time: if the project's setting, the card's age or the allowlist changed since the card was
// shown, nothing is granted and the chat is told why.
func (e *Engine) resolveNetworkAsk(it *store.InboxItem, answer string) error {
	var ask Ask
	if err := json.Unmarshal(it.Ask, &ask); err != nil || ask.Network == nil {
		return fmt.Errorf("the network question lost its subject")
	}
	host := ask.Network.Host
	p, err := e.st.Project(it.ProjectID)
	stale := ""
	switch {
	case err != nil:
		stale = "the project no longer exists"
	case p.Network != "restricted":
		stale = "the project's network setting is no longer the allowlist"
	case time.UnixMilli(it.Answered).Sub(time.UnixMilli(it.Created)) > netAskCardTTL:
		stale = "the request is older than " + netAskCardTTL.String()
	case hostAllowed(host, p.Allow):
		stale = host + " is already in the project's allowlist"
	}
	if stale != "" {
		e.Emit(it.ProjectID, it.ThreadID, "answer", map[string]string{"id": it.ID, "question": it.Body, "text": answer}, false)
		_ = e.SetArchived(it.ThreadID, false)
		_ = e.st.PutMail(&store.Mail{ThreadID: it.ThreadID, FromThread: "user", Kind: "answer",
			Body: "Q: " + it.Body + "\nA: " + answer + "\n\n(The answer could not be applied: " + stale + ". Nothing was granted.)"})
		e.wake(it.ThreadID)
		return nil
	}
	var scope, mail string
	switch answer {
	case netAskDeny:
		scope = "deny"
		mail = "The user denied network access to " + host + ". Don't retry this host: find another way, or tell the user what you needed it for."
	case netAskChat:
		g, err := e.st.PutNetGrant(it.ThreadID, host, time.Now().Add(netGrantTTL).UnixMilli())
		if err != nil {
			return err
		}
		scope = "chat"
		mail = "The user allowed " + host + " for this chat, until " + time.UnixMilli(g.Expires).UTC().Format(time.RFC3339) + ". You can retry now."
	case netAskAlways:
		if _, err := e.st.AddProjectAllow(it.ProjectID, host); err != nil {
			return err
		}
		scope = "project"
		mail = "The user added " + host + " to the project's allowlist. You can retry now."
	default:
		return fmt.Errorf("unknown answer to a network request") // (the card offers only its three labels, and only they are recorded)
	}
	// the audit row goes with the decision; for a deny it is also the cooldown's record, so a
	// failure here is loud (the decision still stands: the chat is told, and a retry's new
	// refusal would be askable again)
	if err := e.st.LogNetGrant(it.ProjectID, it.ThreadID, it.ID, host, scope); err != nil {
		log.Printf("netask: recording the %s decision on %s (%s) failed: %v", scope, it.ID, host, err)
	}
	e.Emit(it.ProjectID, it.ThreadID, "answer", map[string]string{"id": it.ID, "question": it.Body, "text": answer}, false)
	_ = e.SetArchived(it.ThreadID, false)
	if err := e.st.PutMail(&store.Mail{ThreadID: it.ThreadID, FromThread: "user", Kind: "answer",
		Body: "Q: " + it.Body + "\nA: " + answer + "\n\n" + mail}); err != nil {
		return err
	}
	switch scope {
	case "chat": // the chat's machine applies its new grant (a local chat reads the store at every dial)
		if t, err := e.st.Thread(it.ThreadID); err == nil {
			e.pushChatPolicy(t)
		}
	case "project": // every chat of the project gets the new allowlist (the machines' policy push)
		if p, err := e.st.Project(it.ProjectID); err == nil {
			e.Emit(p.ID, "", "project", p, false) // (as a project settings change: clients refresh theirs)
			e.ProjectUpdated(p)
		}
	}
	e.wake(it.ThreadID)
	return nil
}

// policyFor is the net policy one chat's proxy applies: its project's, plus the grants the
// user gave this chat (netask.go).
func (e *Engine) policyFor(t *store.Thread, p *store.Project) NetPolicy {
	pol := NetPolicy{Network: p.Network, Allow: p.Allow}
	if gs, err := e.st.NetGrants(t.ID, time.Now().UnixMilli()); err == nil {
		for _, g := range gs {
			pol.Grants = append(pol.Grants, NetGrantEntry{Host: g.Host, Expires: g.Expires})
		}
	}
	return pol
}

// pushChatPolicy sends one chat its current policy — its project's with its own grants — so
// its machine's proxy applies it to that chat alone. An older machine reads it as a plain
// project policy push (it ignores grants): fail-closed, the grant simply doesn't apply there.
func (e *Engine) pushChatPolicy(t *store.Thread) {
	if t.MachineID == "" || t.MachineID == store.LocalMachine {
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return
	}
	_ = e.post(t.MachineID, "policy", map[string]any{
		"project_id": p.ID, "thread_id": t.ID, "policy": e.policyFor(t, p),
	})
}
