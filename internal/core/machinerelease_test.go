package core

import (
	"testing"
	"time"
)

// A machine's update waits for the commands on their way there and, up to releaseBusyMax, for
// its chats to end their turns; its hello after the refused poll is refused too, once.
func TestMachineUpdateWaitsUntilIdle(t *testing.T) {
	c := &machineConn{notify: make(chan struct{}, 1), inflight: map[string]MachineCommand{}, waiters: map[string]chan commandResult{}}
	_, before := c.hello("b")
	_, greeted := c.hello("b")
	select {
	case <-before:
	default:
		t.Fatal("a hello didn't end what the last one began")
	}
	c.askHello(before)
	if c.mustHello(false) {
		t.Fatal("asked for a hello it has said since")
	}
	c.askHello(greeted)
	c.inflight["c"] = MachineCommand{ID: "c"}
	if c.mustHello(false) {
		t.Fatal("refused with a command on its way")
	}
	delete(c.inflight, "c")
	if c.mustHello(true) || c.toUpdate() {
		t.Fatal("refused with a chat mid-turn")
	}
	c.update = time.Now().Add(-releaseBusyMax)
	if !c.mustHello(true) || !c.toUpdate() {
		t.Fatal("still waiting after releaseBusyMax")
	}
	if c.hello("b2"); c.toUpdate() || c.mustHello(false) {
		t.Fatal("still updating after an accepted hello")
	}
}
