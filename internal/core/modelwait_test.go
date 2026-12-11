package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// flakyVendor: an OpenAI-compatible endpoint that drops every connection while down (the
// gateway's transport fails: what a stopped model server looks like) and answers while up.
func flakyVendor(t *testing.T) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if down.Load() {
			c, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = c.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[],"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &down
}

func gatewayStep(t *testing.T, e *Engine, threadID string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	newGateway(e, threadID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))
	return rec.Code
}

func errorPayloads(t *testing.T, e *Engine, threadID string) []map[string]any {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"error"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		out = append(out, p)
	}
	return out
}

// The 2026-12-10 outage: the model server stops, an agent's turn fails on it. The chat waits
// for its model (status error, one error row of kind model_unreachable, its coordinator not
// told), the provider is probed with backoff while it's down, and when it answers the chat gets
// a note to carry on and is woken; a fresh failure right after the wake waits again without a
// second row.
func TestChatWaitsForItsModelAndCarriesOn(t *testing.T) {
	fake := installFakeDocker(t)
	srv, down := flakyVendor(t)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 100_000)
	seedRunningChat(t, fake, e, th.ID) // (a wake finds it up: no real start)
	var mu sync.Mutex
	now := time.Now()
	e.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	_ = e.st.SetThreadStatus(th.ID, "running")

	down.Store(true)
	if code := gatewayStep(t, e, th.ID); code != http.StatusBadGateway {
		t.Fatalf("gateway answered %d while down", code)
	}
	cur, _ := e.st.Thread(th.ID)
	if !e.parkForModel(cur) {
		t.Fatal("not parked after an unreachable model")
	}
	cur, _ = e.st.Thread(th.ID)
	if cur.Status != "error" {
		t.Fatalf("status %q, want error", cur.Status)
	}
	errs := errorPayloads(t, e, th.ID)
	if len(errs) != 1 || errs[0]["kind"] != modelWaitKind {
		t.Fatalf("error events %v", errs)
	}
	if w := e.ModelWaitOf(th.ID); w == nil || w.Error == "" {
		t.Fatalf("model_wait %+v", w)
	}

	// down: the first probe is due after 30 s, and backs off
	e.sweepModelWaits()
	e.mwait.mu.Lock()
	pv := e.mwait.parked[th.ID].provider
	probes := e.mwait.providers[pv].next
	e.mwait.mu.Unlock()
	advance(31 * time.Second)
	e.sweepModelWaits()
	waitUntil(t, "the probe to back off", func() bool {
		e.mwait.mu.Lock()
		defer e.mwait.mu.Unlock()
		d := e.mwait.providers[pv]
		return d != nil && !d.probing && d.next.After(probes) && d.delay == 2*modelProbeFirst
	})
	if n, _ := e.st.PendingMail(th.ID); n != 0 {
		t.Fatalf("woken while its model is down (%d mails)", n)
	}

	// up: the next probe finds it, the tick after wakes the chat with a note
	down.Store(false)
	advance(2 * modelProbeFirst)
	e.sweepModelWaits()
	waitUntil(t, "the provider to be up", func() bool {
		e.mwait.mu.Lock()
		defer e.mwait.mu.Unlock()
		return e.mwait.providers[pv] == nil
	})
	e.sweepModelWaits()
	if n, _ := e.st.PendingMail(th.ID); n != 1 {
		t.Fatalf("%d mails after its model answered, want the note", n)
	}
	if e.ModelWaitOf(th.ID) != nil {
		t.Fatal("still waiting after the wake")
	}
	cur, _ = e.st.Thread(th.ID)
	if cur.Status == "error" {
		t.Fatal("still shown as an error after the wake")
	}

	// it fails again at once (the port answers, the model isn't loaded): it waits again,
	// without a second row, and not woken before its own backoff
	_ = e.st.SetThreadStatus(th.ID, "running")
	down.Store(true)
	gatewayStep(t, e, th.ID)
	cur, _ = e.st.Thread(th.ID)
	if !e.parkForModel(cur) {
		t.Fatal("not parked again")
	}
	if errs := errorPayloads(t, e, th.ID); len(errs) != 1 {
		t.Fatalf("a second error row: %v", errs)
	}
	down.Store(false)
	gatewayStep(t, e, th.ID) // (an answer: the provider is up)
	e.sweepModelWaits()
	if n, _ := e.st.PendingMail(th.ID); n != 1 {
		t.Fatalf("woken again before its backoff (%d mails)", n)
	}
}

// A turn's error that isn't the model being unreachable (the gateway answered) isn't a wait;
// and a request the chat itself gave up on (a Stop, a Send now) says nothing of the model.
func TestOnlyAnUnreachableModelParks(t *testing.T) {
	srv, _ := flakyVendor(t)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 100_000)
	if code := gatewayStep(t, e, th.ID); code != 200 {
		t.Fatalf("gateway %d", code)
	}
	if e.parkForModel(th) {
		t.Fatal("parked with its model answering")
	}
	// the chat's own request going away
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	if gatewayUnreachable(r.WithContext(ctx), io.ErrUnexpectedEOF) {
		t.Fatal("a cancelled request counted as the model unreachable")
	}
	if !gatewayUnreachable(r, io.ErrUnexpectedEOF) {
		t.Fatal("a dropped connection didn't count")
	}
	if got := unreachableText(fmt.Errorf("read: %w", io.EOF)); got != "the connection was closed before it answered" {
		t.Fatalf("a dropped connection reads %q", got)
	}
}

// After a restart the waiting chats are read back from the settings, and probed at once; a
// chat with another error isn't.
func TestWaitingChatsReadBackAfterARestart(t *testing.T) {
	fake := installFakeDocker(t)
	srv, _ := flakyVendor(t)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 100_000)
	seedRunningChat(t, fake, e, th.ID) // (a wake finds it up: no real start)
	pv := e.providerID(th)
	_ = e.st.SetThreadStatus(th.ID, "running")
	e.modelUnreachable(th.ID, pv, "down")
	cur, _ := e.st.Thread(th.ID)
	if !e.parkForModel(cur) {
		t.Fatal("not parked")
	}
	other := &store.Thread{ProjectID: th.ProjectID, Kind: "sub", ModelID: th.ModelID}
	_ = e.st.CreateThread(other)
	seedRunningChat(t, fake, e, other.ID)
	_ = e.st.SetThreadStatus(other.ID, "error")
	e.Emit(th.ProjectID, other.ID, "error", map[string]any{"message": "a tool broke"}, false)

	e.mwait = modelWaits{} // the restart
	e.sweepModelWaits()    // (loads, and probes the provider at once: it answers)
	if e.ModelWaitOf(th.ID) == nil {
		t.Fatal("the waiting chat wasn't read back")
	}
	if e.ModelWaitOf(other.ID) != nil {
		t.Fatal("a chat with another error read back as waiting")
	}
	waitUntil(t, "the probe", func() bool {
		e.mwait.mu.Lock()
		defer e.mwait.mu.Unlock()
		return e.mwait.providers[pv] == nil
	})
	e.sweepModelWaits()
	if n, _ := e.st.PendingMail(th.ID); n != 1 {
		t.Fatalf("%d mails, want the note", n)
	}
	if n, _ := e.st.PendingMail(other.ID); n != 0 {
		t.Fatal("the other chat was woken")
	}
	if e.st.Setting(modelWaitKey+th.ID) != "" {
		t.Fatal("its kept wait outlived the wake")
	}
}

// parkThroughRunner: the agent's turn fails on a model that couldn't be reached, as the runner
// tells it: the gateway's failure, the runner's error, a failed run_finished.
func parkThroughRunner(t *testing.T, a *advisorSetup, post func(typ, payload string)) {
	t.Helper()
	if a.e.providerID(a.helper) != deadProvider(t, a) { // (no request of the chat's answers meanwhile: a title's would say the model is up)
		t.Fatal("the agent isn't on the dead provider")
	}
	_ = a.e.st.SetThreadStatus(a.helper.ID, "running")
	a.e.modelUnreachable(a.helper.ID, a.e.providerID(a.helper), "dial tcp 10.0.0.9:8888: connect: connection refused")
	post("error", `{"message":"agent error: HTTP 502: model endpoint unreachable"}`)
	post("run_finished", `{"stop_reason":"error"}`)
}

// deadProvider puts the agent on a provider nothing answers at (its id).
func deadProvider(t *testing.T, a *advisorSetup) string {
	t.Helper()
	if pv := a.e.providerID(a.helper); pv != "" {
		if p, _ := a.e.st.Provider(pv); p != nil && p.Name == "dead" {
			return pv
		}
	}
	pv, err := a.e.st.CreateProvider("dead", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = a.e.st.SyncModels(pv.ID, []string{"m"}, nil)
	if err := a.e.st.UpdateModelTest(pv.ID+"/m", func(*store.Caps) {}); err != nil {
		t.Fatal(err)
	}
	if err := a.e.st.SetThreadField(a.helper.ID, "model_id", pv.ID+"/m"); err != nil {
		t.Fatal(err)
	}
	a.helper, _ = a.e.st.Thread(a.helper.ID)
	return pv.ID
}

// Through the runner's events: the agent waits (one error row, the wait's; the runner's own held
// back), its coordinator isn't told it ended and sees it at work, team_status says it waits,
// and its wait outlives the idle stop and a restart (read back from the settings), a second
// park included.
func TestAgentWaitsThroughTheRunnerAndARestart(t *testing.T) {
	a, rt, post, _ := interruptSetup(t)
	e := a.e
	deadProvider(t, a)
	parkThroughRunner(t, a, post)
	h, _ := e.st.Thread(a.helper.ID)
	if h.Status != "error" || e.ModelWaitOf(h.ID) == nil {
		t.Fatalf("status %s, wait %v", h.Status, e.ModelWaitOf(h.ID))
	}
	errs := errorPayloads(t, e, h.ID)
	if len(errs) != 1 || errs[0]["kind"] != modelWaitKind {
		t.Fatalf("error rows %v", errs)
	}
	if m, _ := e.st.InterjectMail(a.lead.ID, 20); len(m) != 0 {
		t.Fatalf("the coordinator was told: %v", m)
	}
	lead, _ := e.st.Thread(a.lead.ID)
	if _, busy := e.helpersAtWork(lead); !busy {
		t.Fatal("a waiting agent didn't count as at work")
	}
	if s, _ := e.teamStatus(lead); !strings.Contains(s, "waiting for its model") {
		t.Fatalf("team_status: %s", s)
	}

	// the idle stop keeps it waiting
	rt.mu.Lock()
	rt.lastWork = time.Now().Add(-3 * time.Hour)
	rt.mu.Unlock()
	e.reconcileOne(context.Background(), h.ID, rt, true, 30*time.Minute)
	e.sweepModelWaits()
	if h, _ := e.st.Thread(a.helper.ID); h.Status != "error" || e.ModelWaitOf(h.ID) == nil {
		t.Fatalf("after the idle stop: status %s, wait %v", h.Status, e.ModelWaitOf(h.ID))
	}

	// woken once (its model answers), it fails again: waiting again, no second row
	// (its wake's bookkeeping, without the wake's own start racing the statuses this sets:
	// TestChatWaitsForItsModelAndCarriesOn has the wake)
	e.mwait.mu.Lock()
	p := e.mwait.parked[h.ID]
	delete(e.mwait.parked, h.ID)
	delete(e.mwait.providers, p.provider)
	e.mwait.resumes[h.ID]++
	e.mwait.mu.Unlock()
	_ = e.st.SetThreadStatus(h.ID, "idle")
	post("run_started", `{"mail_ids":[]}`)
	if e.ModelWaitOf(h.ID) != nil {
		t.Fatal("still waiting in its new turn")
	}
	parkThroughRunner(t, a, post)
	if errs := errorPayloads(t, e, h.ID); len(errs) != 1 {
		t.Fatalf("a second error row: %v", errs)
	}

	// a restart: the wait is read back
	e.mwait = modelWaits{}
	if w := e.ModelWaitOf(h.ID); w == nil || !strings.Contains(w.Error, "connection refused") {
		t.Fatalf("not read back after a restart: %+v", w)
	}
	e.mwait.mu.Lock()
	n := e.mwait.resumes[h.ID]
	e.mwait.mu.Unlock()
	if n != 1 {
		t.Fatalf("its wakes after a restart: %d, want 1", n)
	}

	// Stop ends the wait at once
	if err := e.Stop(h.ID, false); err != nil {
		t.Fatal(err)
	}
	if e.ModelWaitOf(h.ID) != nil || e.st.Setting(modelWaitKey+h.ID) != "" {
		t.Fatal("still waiting after Stop")
	}
}

// A turn's error that isn't the model's still shows: the runner's row (not held back), status
// error, and the coordinator told.
func TestARunnerErrorWithoutAnOutageShows(t *testing.T) {
	a, _, post, _ := interruptSetup(t)
	_ = a.e.st.SetThreadStatus(a.helper.ID, "running")
	post("error", `{"message":"agent error: HTTP 400: bad request"}`)
	post("run_finished", `{"stop_reason":"error"}`)
	if errs := errorPayloads(t, a.e, a.helper.ID); len(errs) != 1 || errs[0]["kind"] != nil {
		t.Fatalf("error rows %v", errs)
	}
	if a.e.ModelWaitOf(a.helper.ID) != nil {
		t.Fatal("waiting without an outage")
	}
}

// A model the endpoint can't serve while its model list answers (the probe says up): after
// modelResumeLimit wakes without one answer, the chat fails for good; a consult agent and a
// memory tidy never wait.
func TestWakesAreCappedAndConsultsDontWait(t *testing.T) {
	a, _, post, _ := interruptSetup(t)
	e := a.e
	deadProvider(t, a)
	e.mwait.mu.Lock()
	e.mwait.init()
	e.mwait.resumes[a.helper.ID] = modelResumeLimit
	e.mwait.mu.Unlock()
	parkThroughRunner(t, a, post)
	h, _ := e.st.Thread(a.helper.ID)
	if h.Status != "error" || e.ModelWaitOf(h.ID) != nil {
		t.Fatalf("after %d wakes: status %s, waiting %v", modelResumeLimit, h.Status, e.ModelWaitOf(h.ID) != nil)
	}
	errs := errorPayloads(t, e, h.ID)
	if len(errs) != 1 || errs[0]["kind"] != nil { // (the runner's own error, held back, then shown)
		t.Fatalf("error rows %v", errs)
	}
	if m, _ := e.st.InterjectMail(a.lead.ID, 20); len(m) != 1 || !strings.Contains(m[0].Body, "failed") {
		t.Fatalf("the coordinator wasn't told: %v", m)
	}

	c := &store.Thread{ProjectID: a.p.ID, Kind: "sub", ParentID: a.own.ID, ModelID: a.helper.ModelID, Consult: consultWorking}
	if err := e.st.CreateThread(c); err != nil {
		t.Fatal(err)
	}
	e.modelUnreachable(c.ID, e.providerID(c), "refused")
	if e.parkForModel(c) {
		t.Fatal("a consult agent waits")
	}
}

// An automation's chat that waits for its model is still at work: its run doesn't end when it
// parks, nor at the "idle" its wake passes through before its turn begins.
func TestAutomationRunOutlivesTheWait(t *testing.T) {
	e, p, _ := autoProject(t)
	x := newAuto(t, e, store.Automation{ProjectID: p.ID, Name: "nightly", Mode: "chat", Notify: "never", After: "archive"})
	th, run, err := e.RunAutomation(x.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.statusChanged(th.ID, "starting")
	e.statusChanged(th.ID, "running")
	e.mwait.mu.Lock()
	e.mwait.init()
	e.mwait.parked[th.ID] = &parkedChat{provider: "pv", since: time.Now(), text: "refused"}
	e.mwait.mu.Unlock()
	e.statusChanged(th.ID, "error")
	if r, _ := e.st.Run(run.ID); r.Status != "running" {
		t.Fatalf("parked: run %s", r.Status)
	}
	e.mwait.mu.Lock()
	delete(e.mwait.parked, th.ID)
	e.mwait.resuming[th.ID] = true
	e.mwait.mu.Unlock()
	e.statusChanged(th.ID, "idle")
	if r, _ := e.st.Run(run.ID); r.Status != "running" {
		t.Fatalf("woken: run %s", r.Status)
	}
	if cur, _ := e.st.Thread(th.ID); cur.Archived {
		t.Fatal("archived while it carries on")
	}
	e.turnStarted(th.ID)
	e.statusChanged(th.ID, "running")
	e.statusChanged(th.ID, "idle")
	if r, _ := e.st.Run(run.ID); r.Status != "done" {
		t.Fatalf("after its turn: run %s", r.Status)
	}
}

// The runner's other errors in a turn whose model failed show as they come (only its own
// "agent error" is held back for the wait).
func TestOtherRunnerErrorsShowDuringAnOutage(t *testing.T) {
	a, _, post, _ := interruptSetup(t)
	deadProvider(t, a)
	_ = a.e.st.SetThreadStatus(a.helper.ID, "running")
	a.e.modelUnreachable(a.helper.ID, a.e.providerID(a.helper), "refused")
	post("error", `{"message":"agent error: HTTP 502: model endpoint unreachable"}`)
	post("error", `{"message":"branch not published: app (no remote)"}`)
	post("run_finished", `{"stop_reason":"error"}`)
	var msgs []string
	for _, p := range errorPayloads(t, a.e, a.helper.ID) {
		msgs = append(msgs, fmt.Sprint(p["kind"], ":", p["message"]))
	}
	if len(msgs) != 2 || !strings.Contains(msgs[0], "branch not published") || !strings.HasPrefix(msgs[1], modelWaitKind) {
		t.Fatalf("error rows %q", msgs)
	}
}

// A provider that answers 502, 503 or 504 is down; another answer says it's up.
func TestUpstreamGatewayErrorsAreUnreachable(t *testing.T) {
	var code atomic.Int32
	code.Store(503)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(int(code.Load()))
		_, _ = io.WriteString(w, `{"error":"x"}`)
	}))
	t.Cleanup(srv.Close)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 100_000)
	gatewayStep(t, e, th.ID)
	if !e.modelFailedFresh(th.ID) {
		t.Fatal("a 503 didn't count as unreachable")
	}
	code.Store(400)
	gatewayStep(t, e, th.ID)
	if e.modelFailedFresh(th.ID) {
		t.Fatal("a 400 still counted as unreachable")
	}
}

// A chat that waited modelWaitMax stops waiting: an error says so, its coordinator is told.
func TestAWaitEnds(t *testing.T) {
	a, _, post, _ := interruptSetup(t)
	e := a.e
	deadProvider(t, a)
	parkThroughRunner(t, a, post)
	now := time.Now().Add(modelWaitMax + time.Minute)
	e.clock = func() time.Time { return now }
	e.sweepModelWaits()
	if e.ModelWaitOf(a.helper.ID) != nil || e.st.Setting(modelWaitKey+a.helper.ID) != "" {
		t.Fatal("still waiting")
	}
	if h, _ := e.st.Thread(a.helper.ID); h.Status != "error" {
		t.Fatalf("status %s", h.Status)
	}
	errs := errorPayloads(t, e, a.helper.ID)
	if len(errs) != 2 || !strings.Contains(fmt.Sprint(errs[1]["message"]), "stopped waiting") {
		t.Fatalf("error rows %v", errs)
	}
	if m, _ := e.st.InterjectMail(a.lead.ID, 20); len(m) != 1 || !strings.Contains(m[0].Body, "stopped waiting") {
		t.Fatalf("coordinator's mail %v", m)
	}
}

// statusPayloads: the chat's status events, oldest first.
func statusPayloads(t *testing.T, e *Engine, threadID string) []map[string]any {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"status"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		out = append(out, p)
	}
	return out
}

// The apps hear a wait in the status event: "error" with model_wait when it begins, "error"
// without it when it ends and the status stays (the 6-hour give-up, archiving); a Stop doesn't
// send that extra one (its "stopped" says it).
func TestStatusEventsCarryTheWait(t *testing.T) {
	for _, end := range []string{"give up", "archive", "stop"} {
		a, _, post, _ := interruptSetup(t)
		e := a.e
		deadProvider(t, a)
		parkThroughRunner(t, a, post)
		st := statusPayloads(t, e, a.helper.ID)
		if last := st[len(st)-1]; last["status"] != "error" || last["model_wait"] == nil {
			t.Fatalf("%s: the park's status %v", end, last)
		}
		n := len(st)
		switch end {
		case "give up":
			now := time.Now().Add(modelWaitMax + time.Minute)
			e.clock = func() time.Time { return now }
			e.sweepModelWaits()
		case "archive":
			if err := e.SetArchived(a.helper.ID, true); err != nil {
				t.Fatal(err)
			}
			e.sweepModelWaits()
		case "stop":
			if err := e.Stop(a.helper.ID, false); err != nil {
				t.Fatal(err)
			}
		}
		st = statusPayloads(t, e, a.helper.ID)
		want := "error"
		if end == "stop" {
			want = "stopped"
		}
		if len(st) != n+1 || st[n]["status"] != want || st[n]["model_wait"] != nil {
			t.Fatalf("%s: status events after the wait %v", end, st[n:])
		}
	}
}
