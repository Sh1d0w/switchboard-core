package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat whose turn failed because its model couldn't be reached waits for the model, and
// carries on by itself when the model answers again. On 2026-12-10 the local model server went
// down mid-evening: four chats (a coordinator and three of its agents) failed with "model
// endpoint unreachable", went idle, and sat there for six hours until the user asked how they
// were doing. Nothing retried, and the coordinator, on the same model, couldn't take the notes
// that its agents had ended.
//
// The gateway (net.go) sees each request to the model: one that couldn't connect, or that the
// endpoint answered with 502, 503 or 504, marks the provider down and the chat as having
// failed on it; any other answer marks the provider up. A turn that then ends in an error waits
// for its model (park): status "error", with an error event of kind "model_unreachable" (what
// the apps show, and what a restart reads back). Every Reconcile tick probes the providers that
// parked chats wait for (a GET of its model list, backing off from 30 s to 5 min, for as long as
// they wait), and a provider that answers wakes its chats with a note to carry on. The failed
// turn's message is already in the agent's session (OpenCode keeps it before it asks the model),
// so nothing is sent again. A chat that fails the same way right after it was woken (the port
// answers, the model isn't loaded yet) waits again, longer each time, without another row.
// A parked agent doesn't tell its coordinator: it carries on by itself, and the coordinator
// usually waits on the same model.

const (
	modelProbeFirst  = 30 * time.Second
	modelProbeMax    = 5 * time.Minute
	modelFailFresh   = 10 * time.Minute // a failure the gateway saw counts for a turn ending this soon after
	modelResumeFirst = 30 * time.Second // a chat that failed again right after its wake waits this long more, doubling
	modelResumeMax   = 10 * time.Minute
	modelProbeWait   = 10 * time.Second // a probe's own timeout
	modelWaitKind    = "model_unreachable"
)

type modelFail struct {
	at       time.Time
	provider string
	text     string
}

type providerDown struct {
	since   time.Time
	text    string
	next    time.Time // the next probe
	delay   time.Duration
	probing bool
}

type parkedChat struct {
	provider  string
	since     time.Time
	text      string
	notBefore time.Time // not woken before this (a chat that failed again right after a wake)
}

type modelWaits struct {
	mu        sync.Mutex
	failed    map[string]modelFail     // chat id → the last request to its model that failed to connect
	providers map[string]*providerDown // provider id → down, as far as Switchboard knows
	parked    map[string]*parkedChat   // chat id → waiting for its model
	resumes   map[string]int           // chat id → wakes since its model last answered it
	loaded    bool                     // the waiting chats were read back from the store (after a start)
}

func (w *modelWaits) init() {
	if w.failed == nil {
		w.failed = map[string]modelFail{}
		w.providers = map[string]*providerDown{}
		w.parked = map[string]*parkedChat{}
		w.resumes = map[string]int{}
	}
}

// gatewayUnreachable: the transport's error is the endpoint not answering, not the chat's own
// request going away (a Stop, a Send now, the runner giving up).
func gatewayUnreachable(r *http.Request, err error) bool {
	return r.Context().Err() == nil && !errors.Is(err, context.Canceled)
}

// modelUnreachable: the gateway couldn't reach the chat's model.
func (e *Engine) modelUnreachable(threadID, providerID, text string) {
	now := e.now()
	w := &e.mwait
	w.mu.Lock()
	defer w.mu.Unlock()
	w.init()
	w.failed[threadID] = modelFail{at: now, provider: providerID, text: text}
	if w.providers[providerID] == nil {
		w.providers[providerID] = &providerDown{since: now, text: text, delay: modelProbeFirst, next: now.Add(modelProbeFirst)}
	}
}

// modelAnswered: the chat's model answered a request (any answer below 500: it's up).
func (e *Engine) modelAnswered(threadID, providerID string) {
	w := &e.mwait
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed == nil {
		return
	}
	delete(w.providers, providerID)
	delete(w.failed, threadID)
	delete(w.resumes, threadID)
}

// parkForModel: a turn of t's ended in an error. When its model couldn't be reached just before,
// the chat waits for it (true); otherwise the error is the chat's own (false).
func (e *Engine) parkForModel(t *store.Thread) bool {
	now := e.now()
	pv := e.providerID(t)
	w := &e.mwait
	w.mu.Lock()
	w.init()
	f, ok := w.failed[t.ID]
	if !ok || now.Sub(f.at) > modelFailFresh {
		w.mu.Unlock()
		return false
	}
	delete(w.failed, t.ID)
	if pv == "" {
		pv = f.provider
	}
	n := w.resumes[t.ID]
	again := n > 0 // (woken for it already: the model's port answers, the model doesn't yet)
	p := &parkedChat{provider: pv, since: now, text: f.text}
	if again {
		p.notBefore = now.Add(min(modelResumeFirst<<min(n-1, 5), modelResumeMax))
	}
	w.parked[t.ID] = p
	if w.providers[pv] == nil { // (a chat on another provider than the one that failed: probe its own)
		w.providers[pv] = &providerDown{since: now, text: f.text, delay: modelProbeFirst, next: now.Add(modelProbeFirst)}
	}
	w.mu.Unlock()
	if !again {
		msg := fmt.Sprintf("The model couldn't be reached (%s). This chat waits for it and carries on by itself when it answers again.", stateLine(f.text, 300))
		e.Emit(t.ProjectID, t.ID, "error", map[string]any{"message": msg, "kind": modelWaitKind, "provider": pv}, false)
	}
	log.Printf("chat %s: its model (%s) can't be reached: waiting for it", t.ID, pv)
	e.setStatus(t, "error")
	return true
}

// ModelWaitOf: what a waiting chat shows (the thread's model_wait; nil: it isn't waiting).
func (e *Engine) ModelWaitOf(threadID string) *store.ModelWait {
	w := &e.mwait
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.parked[threadID]
	if p == nil {
		return nil
	}
	return &store.ModelWait{Since: p.since.UnixMilli(), Error: p.text}
}

// unpark: the chat no longer waits (a turn started: the user's message, its wake; or it was
// stopped, marked done, archived or deleted).
func (e *Engine) unpark(threadID string) {
	w := &e.mwait
	w.mu.Lock()
	delete(w.parked, threadID)
	w.mu.Unlock()
}

// providerID: the provider of the chat's model now ("" when it has none).
func (e *Engine) providerID(t *store.Thread) string {
	m, err := e.st.Model(t.ModelID)
	if err != nil {
		return ""
	}
	return m.ProviderID
}

// loadParked reads the waiting chats back after a start: a chat with status "error" whose last
// error (after its last turn's start) was its model's.
func (e *Engine) loadParked() {
	w := &e.mwait
	w.mu.Lock()
	loaded := w.loaded
	w.loaded = true
	w.mu.Unlock()
	if loaded {
		return
	}
	ts, err := e.st.Threads("")
	if err != nil {
		w.mu.Lock()
		w.loaded = false // (again next tick)
		w.mu.Unlock()
		return
	}
	now := e.now()
	for i := range ts {
		t := &ts[i]
		if t.Status != "error" || t.Archived || t.DoneBy != "" {
			continue
		}
		evs, err := e.st.RecentEvents(t.ID, []string{"error", "run_started"}, 1)
		if err != nil || len(evs) == 0 || evs[len(evs)-1].Type != "error" {
			continue
		}
		var p struct{ Message, Kind, Provider string }
		if json.Unmarshal(evs[len(evs)-1].Payload, &p) != nil || p.Kind != modelWaitKind {
			continue
		}
		pv := e.providerID(t)
		if pv == "" {
			pv = p.Provider
		}
		w.mu.Lock()
		w.init()
		w.parked[t.ID] = &parkedChat{provider: pv, since: time.UnixMilli(evs[len(evs)-1].TS), text: p.Message}
		if w.providers[pv] == nil { // (probed at once: up or down, nothing is known of it since the start)
			w.providers[pv] = &providerDown{since: now, delay: modelProbeFirst, next: now}
		}
		w.mu.Unlock()
	}
}

// sweepModelWaits (every Reconcile tick): forgets the chats that no longer wait, probes the
// providers the others wait for, and wakes those whose model answers.
func (e *Engine) sweepModelWaits() {
	e.loadParked()
	w := &e.mwait
	w.mu.Lock()
	ids := make([]string, 0, len(w.parked))
	for id := range w.parked {
		ids = append(ids, id)
	}
	w.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	now := e.now()
	var wake []string
	for _, id := range ids {
		t, err := e.st.Thread(id)
		if err != nil || t.Status != "error" || t.Archived || t.DoneBy != "" {
			e.unpark(id) // (deleted, stopped, done, archived, or at work again)
			continue
		}
		pv := e.providerID(t) // (the user may have picked another model meanwhile)
		w.mu.Lock()
		p := w.parked[id]
		if p != nil && pv != "" && pv != p.provider {
			p.provider = pv
		}
		if p != nil && w.providers[p.provider] == nil && !now.Before(p.notBefore) {
			delete(w.parked, id) // its model answered: wake it
			wake = append(wake, id)
		}
		w.mu.Unlock()
	}
	for _, id := range wake {
		e.resumeParked(id)
	}
	// the providers parked chats wait for, probed when due
	w.mu.Lock()
	wanted := map[string]bool{}
	for _, p := range w.parked {
		wanted[p.provider] = true
	}
	var due []string
	for pv, d := range w.providers {
		if wanted[pv] && !d.probing && !now.Before(d.next) {
			d.probing = true
			due = append(due, pv)
		}
	}
	w.mu.Unlock()
	for _, pv := range due {
		if !e.goBG(func() { e.probeProvider(pv) }) {
			w.mu.Lock()
			if d := w.providers[pv]; d != nil {
				d.probing = false
			}
			w.mu.Unlock()
		}
	}
}

// probeProvider asks the provider for its model list: any answer below 500 says it's up (the
// next tick wakes its chats); none, or a 5xx, backs the next probe off.
func (e *Engine) probeProvider(pvID string) {
	up := false
	if pv, err := e.st.Provider(pvID); err == nil {
		ctx, cancel := context.WithTimeout(e.bgCtx, modelProbeWait)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(pv.BaseURL, "/")+"/models", nil)
		if err == nil {
			// (no key: whether it answers is all this asks, and the key goes only where the gateway sends it)
			if resp, err := modelProbeClient.Do(req); err == nil {
				resp.Body.Close()
				up = resp.StatusCode < 500
			}
		}
		cancel()
	}
	now := e.now()
	w := &e.mwait
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.providers[pvID]
	if d == nil {
		return
	}
	if up {
		log.Printf("provider %s answers again: waking the chats that wait for it", pvID)
		delete(w.providers, pvID)
		return
	}
	d.probing = false
	d.delay = min(max(d.delay*2, modelProbeFirst), modelProbeMax)
	d.next = now.Add(d.delay)
}

// modelProbeClient: no redirects followed (an answer is an answer), its own timeout per request.
var modelProbeClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// resumeParked wakes a chat whose model answers again, with a note to carry on.
func (e *Engine) resumeParked(id string) {
	t, err := e.st.Thread(id)
	if err != nil || t.Status != "error" {
		return
	}
	w := &e.mwait
	w.mu.Lock()
	w.init()
	w.resumes[id]++
	n := w.resumes[id]
	w.mu.Unlock()
	body := "[Switchboard] Your last turn ended early: the model couldn't be reached. It answers again now. " +
		"Carry on from where you stopped (what you were working on is above); nothing you were asked is lost."
	if n > 1 {
		body = "[Switchboard] The model answers again. Carry on from where you stopped."
	}
	if err := e.st.PutMail(&store.Mail{ThreadID: id, FromThread: "system", Kind: "system", Body: body}); err != nil {
		log.Printf("chat %s: waking it for its model: %v", id, err)
		return
	}
	log.Printf("chat %s: its model answers again: waking it", id)
	e.setStatus(t, "idle") // (not "error": the stranded sweep starts it should this wake not)
	e.wake(id)
}
