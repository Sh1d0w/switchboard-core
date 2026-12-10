package core

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A job the runner works on past its turn (a render) keeps its container from the idle stop
// while the runner says so (ctl POST /working), and no longer: a job that died stops saying it.
func TestWorkingLeaseHoldsOffTheIdleStop(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	a, _ := twoChats(t, e)
	_ = e.st.SetThreadStatus(a.ID, "done") // (its turn ended: stopped after two idle minutes)
	rt := &threadRT{id: a.ID, ch: make(chan struct{}), machine: store.LocalMachine, lastWork: time.Now().Add(-time.Hour)}
	e.mu.Lock()
	e.rts[a.ID] = rt
	e.mu.Unlock()
	paused := func() bool {
		evs, _ := e.st.Events(a.ProjectID, a.ID, 0, 100)
		for _, ev := range evs {
			if ev.Type == "container" && strings.Contains(string(ev.Payload), `"paused"`) {
				return true
			}
		}
		return false
	}
	req := httptest.NewRequest("POST", "/working", strings.NewReader(`{"seconds": 100000}`))
	rec := httptest.NewRecorder()
	e.ctlHandler(rt).ServeHTTP(rec, req)
	if rec.Code != 204 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if left := time.Until(rt.working); left > maxWorkingLease*time.Second || left < (maxWorkingLease-5)*time.Second {
		t.Errorf("the lease runs %s", left)
	}
	e.reconcileOne(context.Background(), a.ID, rt, true, 30*time.Minute)
	if paused() {
		t.Fatal("a working container was stopped as idle")
	}
	rt.mu.Lock() // (the job ended a while ago: nothing said it works)
	rt.working, rt.lastWork = time.Now().Add(-time.Second), time.Now().Add(-3*time.Minute)
	rt.mu.Unlock()
	e.reconcileOne(context.Background(), a.ID, rt, true, 30*time.Minute)
	if !paused() {
		t.Error("the container outlived its job")
	}
}
