package core

import (
	"context"
	"encoding/json"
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

func errorEvents(t *testing.T, e *Engine, threadID string) []map[string]any {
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

// waitUntil polls cond for up to two seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 200 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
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
	errs := errorEvents(t, e, th.ID)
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
	if errs := errorEvents(t, e, th.ID); len(errs) != 1 {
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
}

// After a restart the waiting chats are read back from their last error, and probed at once.
func TestWaitingChatsReadBackAfterARestart(t *testing.T) {
	fake := installFakeDocker(t)
	srv, _ := flakyVendor(t)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 100_000)
	seedRunningChat(t, fake, e, th.ID) // (a wake finds it up: no real start)
	pv := e.providerID(th)
	_ = e.st.SetThreadStatus(th.ID, "error")
	e.Emit(th.ProjectID, th.ID, "error", map[string]any{"message": "down", "kind": modelWaitKind, "provider": pv}, false)
	other := &store.Thread{ProjectID: th.ProjectID, Kind: "sub", ModelID: th.ModelID}
	_ = e.st.CreateThread(other)
	seedRunningChat(t, fake, e, other.ID)
	_ = e.st.SetThreadStatus(other.ID, "error")
	e.Emit(th.ProjectID, other.ID, "error", map[string]any{"message": "a tool broke"}, false)

	e.sweepModelWaits() // (loads, and probes the provider at once: it answers)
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
}
