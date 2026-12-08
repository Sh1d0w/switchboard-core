package core

import (
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat left stopped with a message waiting (a restart between the message and its turn, a
// container that exited while starting, an idle stop that crossed it) is started by the sweep
// once it has waited a whole tick: nothing else would, and the apps would show it queued for
// good. (In this harness a start fails, no model: the error says a start was tried.)
func TestStrandedMailIsStarted(t *testing.T) {
	installFakeDocker(t) // (Restore asks docker for the containers: with no docker it gives up and the chat stays "starting")
	d := newDoneTree(t)
	th := &store.Thread{ProjectID: d.p.ID, Kind: "chat", MachineID: store.LocalMachine}
	if err := d.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	_ = d.e.st.SetThreadStatus(th.ID, "starting")
	_ = d.e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "do it"})
	d.e.Restore() // (the server restarted while it was starting)
	if s := strandStatus(t, d.e, th.ID); s != "stopped" {
		t.Fatalf("after Restore: %s", s)
	}
	d.e.sweepStranded() // first seen: its own wake may be on its way
	time.Sleep(300 * time.Millisecond)
	if s := strandStatus(t, d.e, th.ID); s != "stopped" {
		t.Fatalf("started at the first sight of its mail: %s", s)
	}
	d.e.sweepStranded()
	eventually(t, "a start", func() bool { return strandStatus(t, d.e, th.ID) == "error" })
}

// One that doesn't take its messages after a few starts shows an error, instead of being
// started every tick.
func TestStrandedMailGivesUpVisibly(t *testing.T) {
	d := newDoneTree(t)
	th := &store.Thread{ProjectID: d.p.ID, Kind: "chat", MachineID: store.LocalMachine}
	if err := d.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	_ = d.e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "do it"})
	d.e.sweepStranded()
	for i := 0; i < strandedTries; i++ {
		_ = d.e.st.SetThreadStatus(th.ID, "stopped") // (as a container that exits while starting leaves it)
		d.e.sweepStranded()
		eventually(t, "a start", func() bool { return strandStatus(t, d.e, th.ID) == "error" })
	}
	before := errorEvents(t, d.e, th.ID)
	_ = d.e.st.SetThreadStatus(th.ID, "stopped")
	d.e.sweepStranded()
	if s := strandStatus(t, d.e, th.ID); s != "error" {
		t.Fatalf("after %d starts: %s", strandedTries, s)
	}
	if errorEvents(t, d.e, th.ID) != before+1 {
		t.Error("giving up wasn't shown")
	}
	// a chat with nothing waiting is left alone
	other := &store.Thread{ProjectID: d.p.ID, Kind: "chat", MachineID: store.LocalMachine}
	_ = d.e.st.CreateThread(other)
	_ = d.e.st.SetThreadStatus(other.ID, "stopped")
	d.e.sweepStranded()
	d.e.sweepStranded()
	time.Sleep(200 * time.Millisecond)
	if s := strandStatus(t, d.e, other.ID); s != "stopped" {
		t.Errorf("a chat with no mail was started: %s", s)
	}
}

func strandStatus(t *testing.T, e *Engine, id string) string {
	t.Helper()
	th, err := e.st.Thread(id)
	if err != nil {
		t.Fatal(err)
	}
	return th.Status
}

// A coordinator whose spawns the limit refused hears once a slot is free, even when no report
// freed it; once per set of pending spawns, not every tick.
func TestFreeSlotTellsTheCoordinator(t *testing.T) {
	d := newDoneTree(t)
	main, _ := d.e.st.Thread(d.main.ID)
	d.e.setStatus(main, "idle")
	if _, err := d.e.st.AddPendingSpawn(&store.PendingSpawn{ProjectID: d.p.ID, ThreadID: d.main.ID, Role: "backend", Task: "Add the export"}, maxPendingSpawns); err != nil {
		t.Fatal(err)
	}
	d.e.sweepFreeSlots()
	var in leadInbox
	got := in.take(d.e, d.main.ID)
	if len(got) != 1 || got[0].Kind != "system" || !strings.Contains(got[0].Body, "slot") {
		t.Fatalf("not told: %+v", got)
	}
	d.e.sweepFreeSlots()
	if again := in.take(d.e, d.main.ID); len(again) != len(got) {
		t.Errorf("told again for the same pending spawns: %d", len(again))
	}
}
