package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A start's steps reach the apps (ephemeral start_phase events) and GET's "start", and end
// when the chat leaves "starting"; the machine's download reports count only for a chat
// starting there, and never take a start back once its container is up.
func TestStartPhases(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	m, tok, err := e.st.CreateMachine("KingsRift", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadMachine(a.ID, m.ID)
	sub := e.hub.Subscribe(a.ProjectID)
	defer e.hub.Unsubscribe(sub)
	next := func() StartPhase {
		t.Helper()
		for {
			select {
			case ev := <-sub.C:
				if ev.Type != "start_phase" {
					continue
				}
				var s StartPhase
				_ = json.Unmarshal(ev.Payload, &s)
				return s
			case <-time.After(2 * time.Second):
				t.Fatal("no start_phase event")
			}
		}
	}

	// not starting: nothing is recorded
	e.setStartPhase(a.ID, PhaseImage, nil)
	if e.StartPhaseOf(a.ID) != nil {
		t.Fatal("a phase for a chat that isn't starting")
	}

	th, _ := e.st.Thread(a.ID)
	e.setStatus(th, "starting")
	ctx := WithStartPhase(context.Background(), func(p string, edit func(*StartPhase)) { e.setStartPhase(a.ID, p, edit) })
	ReportPhase(ctx, PhaseImage, nil)
	if s := next(); s.Phase != PhaseImage || !s.Remote || s.Machine != "KingsRift" || s.Built || s.Began == 0 {
		t.Fatalf("image step: %+v", s)
	}
	ReportPhase(ctx, PhaseImage, building) // the cached image missed: a build
	if s := next(); s.Phase != PhaseImage || !s.Built {
		t.Fatalf("building: %+v", s)
	}
	ReportPhase(ctx, PhaseSending, nil)
	if s := next(); s.Phase != PhaseSending || s.Built || !s.ImageBuilt || s.Took[PhaseImage] < 0 || len(s.Took) != 1 {
		t.Fatalf("sending: %+v", s) // (the build is remembered, and what the image step took)
	}

	api := e.MachineAPI()
	post := func(token, body string) int {
		req := httptest.NewRequest("POST", "/machine/v1/start-progress", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec.Code
	}
	// no runtime on that machine yet: ignored
	if c := post(tok, `{"thread_id":"`+a.ID+`","phase":"pulling","done":1,"total":4}`); c != 204 {
		t.Fatalf("progress: %d", c)
	}
	if s := e.StartPhaseOf(a.ID); s.Phase != PhaseSending {
		t.Fatalf("a report for a chat not starting there counted: %+v", s)
	}
	if _, err := e.runtimeOn(a.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	defer e.dropRuntime(a.ID)
	if c := post(tok, `{"thread_id":"`+a.ID+`","phase":"pulling","done":3,"total":7}`); c != 204 {
		t.Fatalf("progress: %d", c)
	}
	if s := next(); s.Phase != PhasePulling || s.Done != 3 || s.Total != 7 {
		t.Fatalf("pulling: %+v", s)
	}
	if c := post(tok, `{"thread_id":"`+a.ID+`","phase":"rm -rf"}`); c != 400 {
		t.Fatalf("an unknown step: %d", c)
	}
	// GET's "start" while it starts
	if s := e.StartPhaseOf(a.ID); s == nil || s.Phase != PhasePulling || s.Done != 3 {
		t.Fatalf("StartPhaseOf: %+v", s)
	}
	e.setStartPhase(a.ID, PhaseAgent, nil)
	next()
	if c := post(tok, `{"thread_id":"`+a.ID+`","phase":"workspace"}`); c != 204 { // late
		t.Fatalf("progress: %d", c)
	}
	if s := e.StartPhaseOf(a.ID); s.Phase != PhaseAgent {
		t.Fatalf("a late report took the start back: %+v", s)
	}

	th, _ = e.st.Thread(a.ID)
	e.setStatus(th, "idle") // the runner said hello
	if s := next(); s.Phase != "" {
		t.Fatalf("end: %+v", s)
	}
	if e.StartPhaseOf(a.ID) != nil {
		t.Fatal("the start is still recorded")
	}
}

// A chat whose machine is offline shows that wait as its start's first step (it is
// "starting" from then on), and a Stop ends it with nothing left behind. A start that
// ended is never made again by a late step, nor by its machine's report.
func TestStartWaitsForItsMachine(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	m, tok, err := e.st.CreateMachine("KingsRift", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadMachine(a.ID, m.ID) // its home: offline
	done := make(chan struct{})
	go func() { e.startChat(a.ID, false); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		th, _ := e.st.Thread(a.ID)
		s := e.StartPhaseOf(a.ID)
		if th.Status == "starting" && s != nil && s.Phase == PhaseMachine && s.Machine == "KingsRift" && s.Remote {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for its machine: status %q, start %+v", th.Status, s)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := e.Stop(a.ID, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the start didn't give up")
	}
	if th, _ := e.st.Thread(a.ID); th.Status != "stopped" {
		t.Fatalf("status after Stop: %q", th.Status)
	}
	if s := e.StartPhaseOf(a.ID); s != nil {
		t.Fatalf("a record after the start ended: %+v", s)
	}
	// late: neither a step nor the machine's report makes it again
	e.setStartPhase(a.ID, PhaseAgent, nil)
	if _, err := e.runtimeOn(a.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	defer e.dropRuntime(a.ID)
	report := func() int {
		req := httptest.NewRequest("POST", "/machine/v1/start-progress", strings.NewReader(`{"thread_id":"`+a.ID+`","phase":"workspace"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(rec, req)
		return rec.Code
	}
	if c := report(); c != 204 {
		t.Fatalf("report: %d", c)
	}
	if s := e.StartPhaseOf(a.ID); s != nil {
		t.Fatalf("a late step made the record again: %+v", s)
	}
	// a machine's report alone never begins a start's record
	th, _ := e.st.Thread(a.ID)
	e.setStatus(th, "starting")
	if c := report(); c != 204 {
		t.Fatalf("report: %d", c)
	}
	if s := e.StartPhaseOf(a.ID); s != nil {
		t.Fatalf("a machine's report began a record: %+v", s)
	}
}
