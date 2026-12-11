package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
// for its model (park): status "error", one error event of kind "model_unreachable" (what the
// apps show; the runner's own error row for it is held back: ctl.go), and the wait kept in the
// settings (modelWaitKey: what a restart reads back). Every Reconcile tick probes the providers
// that parked chats wait for (a GET of its model list, backing off from 30 s to 5 min, for as
// long as they wait), and a provider that answers wakes its chats with a note to carry on. The
// failed turn's message is already in the agent's session (OpenCode keeps it before it asks the
// model), so nothing is sent again. A chat that fails the same way right after it was woken (the
// port answers, the model isn't loaded yet) waits again, longer each time, without another row;
// after modelResumeLimit wakes without its model answering once, it fails for good (a model the
// endpoint can't serve while its model list answers: the probe can't tell), and after
// modelWaitMax of waiting (a model server gone for good). A model server that hangs rather than
// refusing isn't a wait: OpenCode gives the request up itself, a plain failed turn. A parked agent
// doesn't tell its coordinator: it carries on by itself, and counts as at work for it
// (helpersAtWork, activeAgents). Consult agents and memory tidies don't wait: they fail as before
// (their asker or the next tidy takes it from there).

const (
	modelProbeFirst  = 30 * time.Second
	modelProbeMax    = 5 * time.Minute
	modelFailFresh   = 10 * time.Minute // a failure the gateway saw counts for a turn ending this soon after
	modelResumeFirst = 30 * time.Second // a chat that failed again right after its wake waits this long more, doubling
	modelResumeMax   = 10 * time.Minute
	modelResumeLimit = 6                // wakes without the model answering once, before the chat fails for good
	modelWaitMax     = 6 * time.Hour    // the longest a chat waits (a model server gone for good: a changed URL), then it fails for good
	modelProbeWait   = 10 * time.Second // a probe's own timeout
	modelWaitKind    = "model_unreachable"
	modelWaitKey     = "model_wait/" // + chat id: the wait, kept (parkedRecord)
)

type modelFail struct {
	at       time.Time
	provider string
	text     string
}

type providerDown struct {
	since   time.Time
	next    time.Time // the next probe
	delay   time.Duration
	probing bool
}

// parkedChat is a waiting chat; parkedRecord its copy in the settings.
type parkedChat struct {
	provider  string
	since     time.Time
	text      string
	notBefore time.Time // not woken before this (a chat that failed again right after a wake)
}

type parkedRecord struct {
	Provider  string `json:"provider"`
	Since     int64  `json:"since"`
	Error     string `json:"error"`
	NotBefore int64  `json:"not_before,omitempty"`
	Resumes   int    `json:"resumes,omitempty"`
}

type modelWaits struct {
	mu        sync.Mutex
	failed    map[string]modelFail     // chat id → the last request to its model that failed to connect
	providers map[string]*providerDown // provider id → down, as far as Switchboard knows
	parked    map[string]*parkedChat   // chat id → waiting for its model
	resumes   map[string]int           // chat id → wakes since its model last answered it
	waitSince map[string]time.Time     // chat id → when its wait began (kept across its wakes until its model answers it)
	resuming  map[string]bool          // chat id → woken for its model, its turn not begun yet (automations.go)
	loadMu    sync.Mutex               // one read-back at a time; loaded under it
	loaded    bool                     // the waiting chats were read back from the settings (after a start)
}

func (w *modelWaits) init() {
	if w.failed == nil {
		w.failed = map[string]modelFail{}
		w.providers = map[string]*providerDown{}
		w.parked = map[string]*parkedChat{}
		w.resumes = map[string]int{}
		w.waitSince = map[string]time.Time{}
		w.resuming = map[string]bool{}
	}
}

// gatewayUnreachable: the transport's error is the endpoint not answering, not the chat's own
// request going away (a Stop, a Send now, the runner giving up).
func gatewayUnreachable(r *http.Request, err error) bool {
	return r.Context().Err() == nil && !errors.Is(err, context.Canceled)
}

// unreachableText: the transport's error as the chat shows it ("EOF" alone says nothing).
func unreachableText(err error) string {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "the connection was closed before it answered"
	}
	return stateLine(err.Error(), 200)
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
		w.providers[providerID] = &providerDown{since: now, delay: modelProbeFirst, next: now.Add(modelProbeFirst)}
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
	delete(w.waitSince, threadID)
}

// modelFailedFresh: the chat's model couldn't be reached moments ago (the runner's error for its
// turn is about to come: ctl.go holds it back, as the wait says it).
func (e *Engine) modelFailedFresh(threadID string) bool {
	w := &e.mwait
	w.mu.Lock()
	defer w.mu.Unlock()
	f, ok := w.failed[threadID]
	return ok && e.now().Sub(f.at) <= modelFailFresh
}

// turnStarted: a turn of the chat started (ctl.go's run_started): it no longer waits, and a
// failure from before is no longer its turn's.
func (e *Engine) turnStarted(threadID string) {
	e.loadParked() // (a wait read back after a restart is ended here too)
	w := &e.mwait
	w.mu.Lock()
	delete(w.failed, threadID)
	delete(w.resuming, threadID)
	_, was := w.parked[threadID]
	delete(w.parked, threadID)
	w.mu.Unlock()
	if was {
		_ = e.st.DeleteSettings(modelWaitKey + threadID)
	}
}

// parkForModel: a turn of t's ended in an error. When its model couldn't be reached just before,
// the chat waits for it (true); otherwise the error is the chat's own (false).
func (e *Engine) parkForModel(t *store.Thread) bool {
	if isConsult(t) || e.isTidy(t) {
		return false
	}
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
	if n >= modelResumeLimit { // woken that often, and it never got an answer: it fails for good
		delete(w.resumes, t.ID)
		w.mu.Unlock()
		log.Printf("chat %s: its model (%s) still fails after %d wakes: it fails", t.ID, pv, n)
		return false
	}
	again := n > 0 // (woken for it already: the model's port answers, the model doesn't yet)
	since := now
	if s, ok := w.waitSince[t.ID]; ok && again {
		since = s // (the same wait goes on)
	}
	p := &parkedChat{provider: pv, since: since, text: f.text}
	if again {
		p.notBefore = now.Add(min(modelResumeFirst<<min(n-1, 5), modelResumeMax))
	}
	// parked before the status changes: the status event's readers (automations.go) and the
	// sweep (which leaves a running chat alone) see it waiting
	w.parked[t.ID] = p
	if w.providers[pv] == nil { // (a chat on another provider than the one that failed: probe its own)
		w.providers[pv] = &providerDown{since: now, delay: modelProbeFirst, next: now.Add(modelProbeFirst)}
	}
	w.mu.Unlock()
	e.keepParked(t.ID, p, n)
	if !again {
		msg := fmt.Sprintf("The model couldn't be reached (%s). This chat waits for it and carries on by itself when it answers again.", stateLine(f.text, 300))
		e.Emit(t.ProjectID, t.ID, "error", map[string]any{"message": msg, "kind": modelWaitKind, "provider": pv, "error": f.text}, false)
	}
	log.Printf("chat %s: its model (%s) can't be reached: waiting for it", t.ID, pv)
	e.setStatus(t, "error")
	return true
}

// keepParked writes the wait to the settings (a restart reads it back: loadParked).
func (e *Engine) keepParked(id string, p *parkedChat, resumes int) {
	r := parkedRecord{Provider: p.provider, Since: p.since.UnixMilli(), Error: p.text, Resumes: resumes}
	if !p.notBefore.IsZero() {
		r.NotBefore = p.notBefore.UnixMilli()
	}
	b, _ := json.Marshal(r)
	if err := e.st.SetSetting(modelWaitKey+id, string(b)); err != nil {
		log.Printf("chat %s: keeping its wait for the model: %v", id, err)
	}
}

// ModelWaitOf: what a waiting chat shows (the thread's model_wait; nil: it isn't waiting).
func (e *Engine) ModelWaitOf(threadID string) *store.ModelWait {
	e.loadParked()
	w := &e.mwait
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.parked[threadID]
	if p == nil {
		return nil
	}
	return &store.ModelWait{Since: p.since.UnixMilli(), Error: p.text}
}

// unpark: the chat no longer waits (stopped, marked done, archived or deleted; a turn's start
// is turnStarted).
func (e *Engine) unpark(threadID string) { e.endWait(threadID, true) }

// endWait ends the chat's wait; announce: a chat left in "error" gets a status event without
// model_wait (a Stop, about to set its own status, doesn't announce).
func (e *Engine) endWait(threadID string, announce bool) {
	e.loadParked() // (a wait read back after a restart is ended here too)
	w := &e.mwait
	w.mu.Lock()
	_, was := w.parked[threadID]
	delete(w.parked, threadID)
	delete(w.resumes, threadID)
	delete(w.failed, threadID)
	delete(w.waitSince, threadID)
	delete(w.resuming, threadID)
	w.mu.Unlock()
	if !was {
		return
	}
	_ = e.st.DeleteSettings(modelWaitKey + threadID)
	if t, err := e.st.Thread(threadID); announce && err == nil && t.Status == "error" {
		e.emitStatus(t) // (its wait is over and its status stays: the apps hear it, without model_wait)
	}
}

// providerID: the provider of the chat's model now ("" when it has none).
func (e *Engine) providerID(t *store.Thread) string {
	m, err := e.st.Model(t.ModelID)
	if err != nil {
		return ""
	}
	return m.ProviderID
}

// modelResuming: the chat was woken for its model and its turn hasn't begun (its "idle" in
// between isn't the end of its work: automations.go).
func (e *Engine) modelResuming(threadID string) bool {
	w := &e.mwait
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.resuming[threadID]
}

// loadParked reads the waiting chats back after a start (once; a caller meanwhile waits for it).
func (e *Engine) loadParked() {
	w := &e.mwait
	w.loadMu.Lock()
	defer w.loadMu.Unlock()
	if w.loaded {
		return
	}
	keys, err := e.st.SettingKeys(modelWaitKey + "*")
	if err != nil {
		return // (again next time)
	}
	defer func() { w.loaded = true }()
	now := e.now()
	for _, k := range keys {
		id := strings.TrimPrefix(k, modelWaitKey)
		var r parkedRecord
		if json.Unmarshal([]byte(e.st.Setting(k)), &r) != nil || r.Provider == "" {
			_ = e.st.DeleteSettings(k)
			continue
		}
		p := &parkedChat{provider: r.Provider, since: time.UnixMilli(r.Since), text: r.Error}
		if r.NotBefore > 0 {
			p.notBefore = time.UnixMilli(r.NotBefore)
		}
		w.mu.Lock()
		w.init()
		if w.parked[id] == nil {
			w.parked[id] = p
			if r.Resumes > 0 {
				w.resumes[id] = r.Resumes
			}
		}
		if w.providers[r.Provider] == nil { // (probed at once: nothing is known of it since the start)
			w.providers[r.Provider] = &providerDown{since: now, delay: modelProbeFirst, next: now}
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
	gone := make([]string, 0)
	for id := range w.resumes {
		if w.parked[id] == nil {
			gone = append(gone, id)
		}
	}
	w.mu.Unlock()
	for _, id := range gone { // (wakes counted for chats deleted since)
		if _, err := e.st.Thread(id); errors.Is(err, store.ErrNotFound) {
			w.mu.Lock()
			delete(w.resumes, id)
			delete(w.failed, id)
			w.mu.Unlock()
		}
	}
	now := e.now()
	wake := map[string]*parkedChat{}
	for _, id := range ids {
		t, err := e.st.Thread(id)
		switch {
		case errors.Is(err, store.ErrNotFound) || err == nil && (t.Archived || t.DoneBy != "" || t.Status == "stopped" || t.Status == "done" || t.Status == "idle"):
			e.unpark(id) // (deleted, stopped, done, archived, or woken another way)
			continue
		case err != nil || t.Status != "error":
			continue // (running or starting: a park in the middle of setting its status, or a turn whose start unparks it)
		}
		w.mu.Lock()
		p := w.parked[id]
		w.mu.Unlock()
		if p != nil && now.Sub(p.since) > modelWaitMax {
			e.giveUpWait(t, p)
			continue
		}
		pv := e.providerID(t) // (the user may have picked another model meanwhile)
		w.mu.Lock()
		p = w.parked[id]
		if p != nil && pv != "" && pv != p.provider {
			p.provider = pv
		}
		if p != nil && w.providers[p.provider] == nil && !now.Before(p.notBefore) {
			delete(w.parked, id) // its model answered: wake it
			wake[id] = p
		}
		w.mu.Unlock()
	}
	for id, p := range wake {
		e.resumeParked(id, p)
	}
	// the providers parked chats wait for, probed when due; the others are forgotten (a later
	// outage starts afresh)
	w.mu.Lock()
	wanted := map[string]bool{}
	for _, p := range w.parked {
		wanted[p.provider] = true
	}
	var due []string
	for pv, d := range w.providers {
		switch {
		case !wanted[pv] && !d.probing:
			delete(w.providers, pv)
		case wanted[pv] && !d.probing && !now.Before(d.next):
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

// resumeParked wakes a chat whose model answers again (p: its wait, taken off), with a note to
// carry on.
func (e *Engine) resumeParked(id string, p *parkedChat) {
	t, err := e.st.Thread(id)
	if err != nil || t.Status != "error" {
		e.unpark(id)
		_ = e.st.DeleteSettings(modelWaitKey + id) // (off the map already: unpark didn't see it)
		return
	}
	w := &e.mwait
	w.mu.Lock()
	w.init()
	w.resumes[id]++
	n := w.resumes[id]
	w.waitSince[id] = p.since
	w.resuming[id] = true
	w.mu.Unlock()
	body := "[Switchboard] Your last turn ended early: the model couldn't be reached. It answers again now. " +
		"Carry on from where you stopped (what you were working on is above); nothing you were asked is lost."
	if n > 1 {
		body = "[Switchboard] The model answers again. Carry on from where you stopped."
	}
	if err := e.st.PutMail(&store.Mail{ThreadID: id, FromThread: "system", Kind: "system", Body: body}); err != nil {
		log.Printf("chat %s: waking it for its model: %v (it waits on)", id, err)
		w.mu.Lock()
		w.resumes[id]--
		delete(w.resuming, id)
		if w.parked[id] == nil {
			w.parked[id] = p // (the next tick tries again)
		}
		w.mu.Unlock()
		return
	}
	_ = e.st.DeleteSettings(modelWaitKey + id)
	log.Printf("chat %s: its model answers again: waking it", id)
	e.setStatus(t, "idle") // (not "error": the stranded sweep starts it should this wake not)
	e.wake(id)
}

// giveUpWait: the chat waited modelWaitMax for its model: it fails for good (its coordinator is
// told, as of any failed turn).
func (e *Engine) giveUpWait(t *store.Thread, p *parkedChat) {
	e.unpark(t.ID)
	msg := fmt.Sprintf("The model hasn't answered for %s (%s): this chat stopped waiting for it. Send a message to try again.",
		modelWaitMax, stateLine(p.text, 200))
	log.Printf("chat %s: its model (%s) didn't answer for %s: it stops waiting", t.ID, p.provider, modelWaitMax)
	e.Emit(t.ProjectID, t.ID, "error", map[string]string{"message": msg}, false)
	if t.Kind == "sub" && t.ParentID != "" && t.DoneBy == "" && !e.isTidy(t) && !e.reportedSinceTask(t) {
		e.tellParent(t, fmt.Sprintf("[Switchboard] Your agent %s stopped waiting for its model, which hasn't answered for %s: %s. "+
			"Tell the user; send it a message to try again once its model is back.", e.agentLabel(t.ID), modelWaitMax, stateLine(p.text, 200)))
	}
}
