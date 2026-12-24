package core

import (
	"cmp"
	"errors"
	"fmt"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// What runs beside a container (its Docker, Android device and browser) belongs to the chat
// whose container it is. The consult agents that work in that container share it: their tools
// act on the host's one of each, never on one of their own.

// resourceChat is the chat whose resources t's agent uses: its own, or its host's for a
// consult. nil: none (no shell, an advisor's guest, a host that can't be told).
func (e *Engine) resourceChat(t *store.Thread) *store.Thread {
	if isConsult(t) && e.advisorGuest(t) {
		return nil
	}
	host, err := e.hostOf(t)
	if err != nil || leanChat(host) {
		return nil
	}
	return host
}

// hostID is the chat whose container the runtime's agent works in.
func (rt *threadRT) hostID() string { return cmp.Or(rt.host, rt.id) }

// boxInTurn: an agent in the chat's container is mid-turn: the chat's own, or a consult's.
func (e *Engine) boxInTurn(hostID string) bool {
	e.mu.Lock()
	var rts []*threadRT
	if rt := e.rts[hostID]; rt != nil {
		rts = append(rts, rt)
	}
	for _, g := range e.guests {
		if g.host == hostID {
			rts = append(rts, g)
		}
	}
	e.mu.Unlock()
	for _, rt := range rts {
		rt.mu.Lock()
		busy := rt.busy
		rt.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

// boxStatusRunning is boxInTurn by the chats' stored status, for callers that mustn't take a
// runtime's lock.
func (e *Engine) boxStatusRunning(t *store.Thread) bool {
	if t.Status == "running" {
		return true
	}
	e.mu.Lock()
	var ids []string
	for id, g := range e.guests {
		if g.host == t.ID {
			ids = append(ids, id)
		}
	}
	e.mu.Unlock()
	for _, id := range ids {
		if c, err := e.st.Thread(id); err == nil && c.Status == "running" {
			return true
		}
	}
	return false
}

// vmTurn tells the chat's Docker whether an agent in its container is mid-turn (chatvm
// SetTurn; a remote chat's machine tells its own).
func (e *Engine) vmTurn(hostID string) {
	if e.vms != nil {
		e.vms.SetTurn(hostID, e.boxInTurn(hostID))
	}
}

// tellBox puts a note to every agent that uses the chat's resources, but the one named except.
func (e *Engine) tellBox(hostID, except, note string) {
	e.tellGuests(hostID, except, note)
	if hostID != except {
		_ = e.st.PutMail(&store.Mail{ThreadID: hostID, FromThread: "system", Kind: store.NoteMail, Body: note})
	}
}

// tellGuests is tellBox for the consults alone.
func (e *Engine) tellGuests(hostID, except, note string) {
	for _, c := range e.hostedConsults(hostID) {
		if c.Consult == consultWorking && c.ID != except && !e.advisorGuest(&c) {
			_ = e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: "system", Kind: store.NoteMail, Body: note})
		}
	}
}

// resLive: the resource runs, or is on its way up or down.
func resLive(r Resource) bool { return r.State != ResStopped && r.State != ResFailed }

// errSharedData: a consult may start, use and stop what it shares; dropping what is kept on it
// is the host's to do.
var errSharedData = errors.New("this would drop what the chat you work for keeps there (it is that chat's, and you share it): " +
	"work with it as it is, or ask that chat to do it (switchboard_send_message)")

// sharedReuseNote ends a consult's start of a resource that ran already.
const sharedReuseNote = " It ran already, shared with the chat you work for: leave it running when you're done, unless your task says to stop it."

// sharedStatusNote ends what a consult's status says of a running one.
const sharedStatusNote = " It is shared with the chat you work for: stop it only if you started it."

// sharedNote ends a note on a chat's resource ("your browser...") as its consults get it.
const sharedNote = " (It is the one you share with the chat whose container you work in.)"

// sharedStopped tells the others in the container that one of them stopped (or, fresh,
// restarted empty) what they share.
func (e *Engine) sharedStopped(host, by *store.Thread, kind string, wiped, restarted bool) {
	who := "The chat whose container you work in"
	if isConsult(by) {
		who = "Consult agent `" + by.ID + "`"
	}
	what, kept, again := "Android device", "its apps and data are kept", "start it again with switchboard_device_start if you still need it"
	if kind == KindBrowser {
		what, kept, again = "browser", "its profile is kept", "your next request to 127.0.0.1:9222 starts it again"
	}
	note := fmt.Sprintf("[Switchboard] %s stopped the %s you share (%s): %s.", who, what, kept, again)
	switch {
	case restarted:
		note = fmt.Sprintf("[Switchboard] %s restarted the %s you share with an empty profile: connect to it again.", who, what)
	case wiped:
		note = fmt.Sprintf("[Switchboard] %s stopped and wiped the %s you share: %s.", who, what, again)
	}
	e.tellBox(host.ID, by.ID, note)
}

// consultLeftRunning: a consult ended. A device or browser that still runs is mentioned to
// its host once per start, as at the end of the host's own turn.
func (e *Engine) consultLeftRunning(c, host *store.Thread) {
	if e.userStopped(host) || host.DoneBy != "" || e.advisorGuest(c) {
		return
	}
	why := " after consult agent `" + c.ID + "`, which shared it, ended"
	e.remindDevice(host.ID, why)
	e.remindBrowser(host.ID, why)
}
