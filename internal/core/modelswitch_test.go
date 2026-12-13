package core

import (
	"strings"
	"testing"
)

// A model switch stops a running turn and restarts the agent on the new model: the chat then
// carries on by itself (as the FAQ says), instead of sitting idle until someone writes. A
// switch between turns starts nothing: the brief goes with the next message.
func TestModelSwitchMidTurnCarriesOn(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	pv := strings.Split(th.ModelID, "/")[0]
	_ = e.st.SyncModels(pv, []string{"m", "m2", "m3"}, nil)
	if _, err := e.runtime(th.ID); err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, th.ID)

	// between turns: nothing to carry on
	_ = e.st.SetThreadStatus(th.ID, "idle")
	if err := e.SetModel(th.ID, pv+"/m2"); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.PendingMail(th.ID); n != 0 {
		t.Fatalf("a switch between turns queued %d messages", n)
	}

	// mid-turn: the turn it stopped goes on, on the new model
	_ = e.st.SetThreadStatus(th.ID, "running")
	if err := e.SetModel(th.ID, pv+"/m3"); err != nil {
		t.Fatal(err)
	}
	ms, err := e.st.TakeMail(th.ID, 10, false)
	if err != nil || len(ms) != 1 || ms[0].Kind != "system" || !strings.Contains(ms[0].Body, "Continue the task") {
		t.Fatalf("no message carries the stopped turn on: %+v %v", ms, err)
	}
}
