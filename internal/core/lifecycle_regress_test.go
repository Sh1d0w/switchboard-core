package core

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A delete, or the user's Done, doesn't wait for a start under way (here: placing the chat on
// a machine that's offline, a minute): the start gives up.
func TestDeleteGivesUpAStart(t *testing.T) {
	d := newDoneTree(t)
	m, _, err := d.e.st.CreateMachine("away", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: d.p.ID, Kind: "chat", MachineID: m.ID}
	if err := d.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	_ = d.e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "do it"})
	d.e.wake(th.ID)
	eventually(t, "the start, waiting for the machine", func() bool {
		d.e.starts.mu.Lock()
		defer d.e.starts.mu.Unlock()
		return len(d.e.starts.running[th.ID]) > 0
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	marked := make(chan struct{})
	go func() { _, _ = d.e.MarkDone(ctx, th.ID, "user", true); close(marked) }()
	deleted := make(chan struct{})
	go func() { _ = d.e.DeleteChat(th.ID); close(deleted) }()
	for _, c := range []chan struct{}{deleted, marked} {
		select {
		case <-c:
		case <-time.After(10 * time.Second):
			t.Fatal("waited behind the start")
		}
	}
	if errorEvents(t, d.e, th.ID) != 0 {
		t.Error("a start given up showed an error")
	}
}

// The user's Stop while a message is being handed over (GET /next answered, run_started not in
// yet) takes the message back: the turn it would start is cancelled and the chat stays stopped.
func TestStopDuringHandOffStaysStopped(t *testing.T) {
	d := newDoneTree(t)
	th := &store.Thread{ProjectID: d.p.ID, Kind: "chat", MachineID: store.LocalMachine}
	if err := d.e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	_ = d.e.st.SetThreadStatus(th.ID, "idle")
	rt, err := d.e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "delete the old branch"})
	mails, _ := d.e.st.TakeMail(th.ID, 20, true) // GET /next handed it over
	if err := d.e.UserStop(th.ID, false); err != nil {
		t.Fatal(err)
	}
	post := func(body string) {
		r := httptest.NewRequest("POST", "/events", strings.NewReader(body))
		w := httptest.NewRecorder()
		rt.ctl.ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatalf("events: %d %s", w.Code, w.Body.String())
		}
	}
	post(`[{"type":"run_started","payload":{"mail_ids":[` + strconv.FormatInt(mails[0].ID, 10) + `]}}]`)
	if s := strandStatus(t, d.e, th.ID); s != "stopped" {
		t.Errorf("its turn started after the Stop: %s", s)
	}
	if c, ok := rt.popControl(); !ok || c.Type != "cancel" {
		t.Errorf("the turn wasn't cancelled: %+v", c)
	}
	post(`[{"type":"run_finished","payload":{"stop_reason":"cancelled"}}]`)
	if s := strandStatus(t, d.e, th.ID); s != "stopped" {
		t.Errorf("after the cancelled turn: %s", s)
	}
}
