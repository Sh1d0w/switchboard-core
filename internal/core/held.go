package core

import (
	"log"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// heldMailMax: an agent's mid-turn messages to its coordinator (store.HeldMail) start the
// coordinator's turn once the oldest has waited this long, even while the agent's turn goes
// on: news others depend on still gets relayed, and a stream of progress costs one turn at
// most this often. (Told in its instructions, the coordinator still answered every update
// with a line to the user: 0 of 3 quiet on Qwen4-35B-A3B, 1 of 3 with a note beside it.)
const heldMailMax = 20 * time.Minute

// inTurn: the chat is in the middle of a turn.
func (e *Engine) inTurn(t *store.Thread) bool {
	rt := e.liveRuntime(t.ID)
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.busy
}

// releaseHeld: the agent's held messages now start a turn of the chats they wait in (it waits
// for an answer, or its turn ended).
func (e *Engine) releaseHeld(from string) {
	ids, err := e.st.ReleaseHeldMail(from, 0)
	if err != nil {
		log.Printf("releasing %s's held mail: %v", from, err)
	}
	e.wakeAll(ids)
}

// sweepHeld releases held messages that have waited heldMailMax (Reconcile).
func (e *Engine) sweepHeld() {
	ids, err := e.st.ReleaseHeldMail("", time.Now().Add(-heldMailMax).UnixMilli())
	if err != nil {
		log.Printf("releasing held mail: %v", err)
	}
	e.wakeAll(ids)
}

func (e *Engine) wakeAll(ids []string) {
	for _, id := range ids {
		if t, err := e.st.Thread(id); err == nil {
			e.wakeForMail(t)
		}
	}
}
