package core

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Messages that start a turn and nothing to take them. A wake is fire-and-forget: a start that
// was already under way, a container that exited while starting, a server restart between a
// message and its turn, an idle stop that crossed a new message, or a delete that waited and
// then didn't happen can each leave a chat stopped or idle with messages waiting, which the
// apps show as queued for good. Every Reconcile tick looks for chats with turn-starting mail
// two ticks running, not working, and starts them; one that doesn't take them after a few
// starts shows an error the user can see (a new message tries again).

const (
	strandedTries  = 3                // starts for the same waiting messages, then an error
	strandedWindow = 30 * time.Minute // (counted over this long)
)

type strandWatch struct {
	mu    sync.Mutex
	seen  map[string]bool        // chats that had waiting mail at the last tick
	woken map[string][]time.Time // the sweep's starts of a chat, within strandedWindow
	slots map[string]string      // a coordinator's pending spawns it was told a slot is free for (their ids)
}

func (e *Engine) sweepStranded() {
	counts, err := e.st.PendingMailCounts()
	if err != nil {
		return
	}
	now := e.now()
	w := &e.strand
	w.mu.Lock()
	prev := w.seen
	w.seen = make(map[string]bool, len(counts))
	for id, n := range counts {
		if n > 0 {
			w.seen[id] = true
		}
	}
	for id, ts := range w.woken { // (a chat whose mail went: its count starts afresh)
		if !w.seen[id] || len(ts) > 0 && now.Sub(ts[len(ts)-1]) > strandedWindow {
			delete(w.woken, id)
		}
	}
	w.mu.Unlock()
	for id, n := range counts {
		if n == 0 || !prev[id] {
			continue // (waiting since this tick: its own wake may still be on its way)
		}
		t, err := e.st.Thread(id)
		if err != nil || working(t) || t.Status == "error" || e.busy(id) || e.checks.beingDeleted(id) || e.userStopped(t) {
			continue // (a chat the user stopped waits for their next message)
		}
		if rt := e.liveRuntime(id); rt != nil && e.containerRunning(rt) {
			rt.signal() // (up, and its runner takes them when it next asks: after its start, or a refresh. Not a start)
			continue
		}
		if !e.startFree(id) {
			continue // (a start, or a workspace check, is under way: it takes them, or its failure says so)
		}
		if t.MachineID != "" && t.MachineID != store.LocalMachine && !e.machineOnline(t.MachineID) {
			continue // (its machine wakes its chats when it comes back: wakeChatsOn)
		}
		if !w.allow(id, now) {
			msg := fmt.Sprintf("%d message(s) are waiting, but this chat didn't take them after %d starts. Send a message to try again.", n, strandedTries)
			log.Printf("chat %s: %s", id, msg)
			e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": msg}, false)
			e.setStatus(t, "error")
			continue
		}
		log.Printf("chat %s: %d message(s) waiting and nothing starting it: starting it", id, n)
		e.wake(id)
	}
}

// allow records one more start of the chat, if it hasn't had strandedTries within the window.
func (w *strandWatch) allow(id string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.woken == nil {
		w.woken = map[string][]time.Time{}
	}
	var keep []time.Time
	for _, t := range w.woken[id] {
		if now.Sub(t) <= strandedWindow {
			keep = append(keep, t)
		}
	}
	if len(keep) >= strandedTries {
		w.woken[id] = keep
		return false
	}
	w.woken[id] = append(keep, now)
	return true
}

// sweepFreeSlots: a coordinator whose spawns the agent limit refused is told once a slot is
// free (once for each set of pending spawns: it decides, and isn't reminded every tick).
// A report wakes it anyway; a slot also frees without one (an agent idle on a question or a
// timer, the user's Stop or Done, another chat's agent finishing), and nothing would say so.
func (e *Engine) sweepFreeSlots() {
	pend, err := e.st.AllPendingSpawns()
	if err != nil {
		return
	}
	by := map[string][]store.PendingSpawn{}
	for _, p := range pend {
		by[p.ThreadID] = append(by[p.ThreadID], p)
	}
	w := &e.strand
	w.mu.Lock()
	if w.slots == nil {
		w.slots = map[string]string{}
	}
	for id := range w.slots { // (none pending any more: forget it)
		if len(by[id]) == 0 {
			delete(w.slots, id)
		}
	}
	w.mu.Unlock()
	for lead, ps := range by {
		ids := make([]string, len(ps))
		for i, p := range ps {
			ids[i] = p.ID
		}
		sig := strings.Join(ids, ",")
		t, err := e.st.Thread(lead)
		if err != nil {
			continue
		}
		active, err := e.activeAgents(t.ProjectID)
		if err != nil {
			continue
		}
		w.mu.Lock()
		if active >= e.cfg.MaxActive { // (full again: the next slot that frees is news, whoever took this one)
			delete(w.slots, lead)
		}
		told := w.slots[lead] == sig
		w.mu.Unlock()
		if told || active >= e.cfg.MaxActive {
			continue
		}
		if working(t) || e.busy(t.ID) || t.Archived || e.userStopped(t) || t.Status == "error" {
			continue // (at work: its next turn's note shows the slots)
		}
		w.mu.Lock()
		w.slots[lead] = sig
		w.mu.Unlock()
		free := e.cfg.MaxActive - active
		body := fmt.Sprintf("[Switchboard] %d agent slot(s) are free now (%d of %d agents at work), and %d of your spawns are pending (Pending spawns in your state note). "+
			"Start the next one with spawn_agent (pending: its id), or drop the ones no longer needed (switchboard_drop_pending).", free, active, e.cfg.MaxActive, len(ps))
		if err := e.st.PutMail(&store.Mail{ThreadID: t.ID, FromThread: "system", Kind: "system", Body: body}); err == nil { // (from "system": a Stop drops it)
			e.wake(t.ID)
		}
	}
}
