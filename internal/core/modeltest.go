package core

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A self-hosted model says nothing about itself but its context size, so what it can do
// (tools, images, reasoning) is known only once its capability test has run. Until then it
// is untested and its chats are text-only. Switchboard tests such models on its own: those a
// refresh finds, those still untested when the server starts, and the model of a chat that
// starts. One test at a time per provider (they share the endpoint, which serves chats too);
// a failed one is tried again after modelTestRetry, and at once when the user refreshes or
// tests.

// modelTestRetry: how long a model whose background test failed waits before the next one
// (its endpoint may be down: a laptop asleep, a server loading).
var modelTestRetry = 15 * time.Minute // (a var: tests shorten it)

// modelTestTimeout bounds one background test (a reasoning model thinks before answering).
const modelTestTimeout = 10 * time.Minute

type modelTests struct {
	mu       sync.Mutex
	running  map[string]*modelTest // model id → its test under way
	failed   map[string]time.Time  // model id → when its last background test failed
	workers  map[string]bool       // provider id → its background tests are being worked through
	again    map[string]bool       // provider id → asked again while its worker ran: look once more
	first    map[string]string     // provider id → the model to test next (a starting chat's)
	retrying map[string]bool       // provider id → a retry of its failed tests is scheduled
}

type modelTest struct {
	done chan struct{}
	err  error
}

// TestModel runs the model's capability test and returns the model as it then is. The test
// runs in the background, so a caller that goes away (an app closed mid-test) doesn't stop
// it; a test of the model already under way is joined rather than run twice. When the test
// changed what its chats are told, the provider's running chats get their config again (it
// lists all the provider's models), and every app hears of it (a models event).
func (e *Engine) TestModel(ctx context.Context, modelID string) (*store.Model, error) {
	m, err := e.st.Model(modelID)
	if err != nil {
		return nil, err
	}
	e.mt.mu.Lock()
	t := e.mt.running[modelID]
	if t == nil {
		t = &modelTest{done: make(chan struct{})}
		if e.mt.running == nil {
			e.mt.running = map[string]*modelTest{}
		}
		e.mt.running[modelID] = t
		if !e.goBG(func() { e.runModelTest(m, t) }) {
			delete(e.mt.running, modelID)
			e.mt.mu.Unlock()
			return nil, errors.New("switchboard is shutting down")
		}
	}
	e.mt.mu.Unlock()
	select {
	case <-t.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if t.err != nil {
		return nil, t.err
	}
	return e.st.Model(modelID)
}

// runModelTest is one test of m, under the engine's context (its waiters share the result).
func (e *Engine) runModelTest(m *store.Model, t *modelTest) {
	e.modelsChanged(m.ProviderID)
	ctx, cancel := context.WithTimeout(e.bgCtx, modelTestTimeout)
	t.err = e.testModel(longCall(ctx), m)
	cancel()
	after, err := e.st.Model(m.ID)
	if t.err == nil && err != nil {
		t.err = err
	}
	e.mt.mu.Lock()
	delete(e.mt.running, m.ID)
	if t.err == nil {
		delete(e.mt.failed, m.ID)
	}
	e.mt.mu.Unlock()
	close(t.done)
	e.modelsChanged(m.ProviderID) // (before the reload: remote chats can take a while)
	if t.err == nil && (m.Untested || agentCaps(m.Caps) != agentCaps(after.Caps)) {
		e.ReloadAgents(func(th *store.Thread) bool { return strings.HasPrefix(th.ModelID, m.ProviderID+"/") })
	}
}

// agentCaps is what of a model's capabilities its chats' config is made from.
func agentCaps(c store.Caps) string {
	b := func(p *bool) string {
		if p == nil {
			return "?"
		}
		if *p {
			return "y"
		}
		return "n"
	}
	return b(c.Tools) + b(c.Vision) + b(c.Reason) + strings.Join(c.Efforts, ",")
}

// modelsChanged tells every app a provider or its models changed (added, removed or listed
// again, a test began or ended, a price, context size or display name): they list both again.
func (e *Engine) modelsChanged(providerID string) {
	e.Emit("", "", "models", map[string]string{"provider_id": providerID}, true)
}

// Models are the stored models, with the ones under test marked.
func (e *Engine) Models() ([]store.Model, error) {
	ms, err := e.st.Models()
	if err != nil {
		return nil, err
	}
	e.markTesting(ms)
	return ms, nil
}

func (e *Engine) markTesting(ms []store.Model) {
	e.mt.mu.Lock()
	defer e.mt.mu.Unlock()
	for i := range ms {
		ms[i].Testing = e.mt.running[ms[i].ID] != nil
	}
}

// TestUntestedModels queues the capability test of every untested model, at start.
func (e *Engine) TestUntestedModels() {
	ms, err := e.st.Models()
	if err != nil {
		log.Printf("model tests: %v", err)
		return
	}
	seen := map[string]bool{}
	for _, m := range ms {
		if m.Untested && !seen[m.ProviderID] {
			seen[m.ProviderID] = true
			e.testUntested(m.ProviderID, false, "")
		}
	}
}

// testUntested tests the provider's untested models in the background, one after another;
// first (when not "") goes before the others (a chat waits on it). now: the user asked (a
// refresh), so models whose last test failed are tried at once too.
func (e *Engine) testUntested(providerID string, now bool, first string) {
	e.mt.mu.Lock()
	defer e.mt.mu.Unlock()
	if first != "" {
		if e.mt.first == nil {
			e.mt.first = map[string]string{}
		}
		e.mt.first[providerID] = first
	}
	if now {
		for id := range e.mt.failed {
			if strings.HasPrefix(id, providerID+"/") {
				delete(e.mt.failed, id)
			}
		}
	}
	if e.mt.workers[providerID] {
		if e.mt.again == nil {
			e.mt.again = map[string]bool{}
		}
		e.mt.again[providerID] = true
		return
	}
	if e.mt.workers == nil {
		e.mt.workers = map[string]bool{}
	}
	e.mt.workers[providerID] = true
	if !e.goBG(func() { e.untestedWorker(providerID) }) {
		delete(e.mt.workers, providerID) // (shutting down)
	}
}

func (e *Engine) untestedWorker(providerID string) {
	for e.bgCtx.Err() == nil {
		id := e.nextUntested(providerID)
		if id == "" {
			e.mt.mu.Lock()
			if e.mt.again[providerID] { // (asked meanwhile: a model may have come since)
				delete(e.mt.again, providerID)
				e.mt.mu.Unlock()
				continue
			}
			delete(e.mt.workers, providerID)
			retry := e.retryLater(providerID)
			e.mt.mu.Unlock()
			if retry {
				e.goBG(func() {
					select {
					case <-time.After(modelTestRetry):
						e.mt.mu.Lock()
						delete(e.mt.retrying, providerID)
						e.mt.mu.Unlock()
						e.testUntested(providerID, false, "")
					case <-e.bgCtx.Done():
					}
				})
			}
			return
		}
		_, err := e.TestModel(e.bgCtx, id)
		if err != nil && e.bgCtx.Err() == nil {
			log.Printf("model test %s: %v", id, err)
			e.mt.mu.Lock()
			if e.mt.failed == nil {
				e.mt.failed = map[string]time.Time{}
			}
			e.mt.failed[id] = time.Now()
			e.mt.mu.Unlock()
			if m, err2 := e.st.Model(id); err2 == nil && m.Untested { // (not when a test since has passed)
				_ = e.st.SetModelNote(id, "not tested yet: "+tail(err.Error(), 200))
				e.modelsChanged(providerID)
			}
		}
	}
	e.mt.mu.Lock()
	delete(e.mt.workers, providerID)
	e.mt.mu.Unlock()
}

// nextUntested is the provider's next model to test in the background ("" when none is):
// the one a starting chat is on first.
func (e *Engine) nextUntested(providerID string) string {
	ms, err := e.st.Models()
	if err != nil {
		return ""
	}
	e.mt.mu.Lock()
	defer e.mt.mu.Unlock()
	first := e.mt.first[providerID]
	delete(e.mt.first, providerID)
	next := ""
	for _, m := range ms {
		if m.ProviderID != providerID || !m.Untested || e.mt.running[m.ID] != nil {
			continue
		}
		if at, ok := e.mt.failed[m.ID]; ok && time.Since(at) < modelTestRetry {
			continue
		}
		if m.ID == first {
			return m.ID
		}
		if next == "" {
			next = m.ID
		}
	}
	return next
}

// retryLater: some of the provider's models wait out a failed test, and no retry is
// scheduled yet (it is now). Under mt.mu.
func (e *Engine) retryLater(providerID string) bool {
	if e.mt.retrying[providerID] {
		return false
	}
	for id := range e.mt.failed {
		if strings.HasPrefix(id, providerID+"/") {
			if e.mt.retrying == nil {
				e.mt.retrying = map[string]bool{}
			}
			e.mt.retrying[providerID] = true
			return true
		}
	}
	return false
}

// testIfUntested queues the test of a chat's model when it hasn't had one: chats on it are
// text-only until it has (their config is made again when it ends).
func (e *Engine) testIfUntested(m *store.Model) {
	if m != nil && m.Untested {
		e.testUntested(m.ProviderID, false, m.ID)
	}
}

// configIfTested makes a chat's config again when its model, untested when the chat's start
// made it, has been tested since (a reload that came before the files were written).
func (e *Engine) configIfTested(t *store.Thread, p *store.Project, before *store.Model) {
	now, err := e.st.Model(before.ID)
	rt := e.liveRuntime(t.ID)
	if err != nil || now.Untested || rt == nil {
		return
	}
	if err := e.writeChatConfig(rt, p, t); err != nil {
		log.Printf("chat %s: config after its model's test: %v", t.ID, err)
		return
	}
	rt.pushOnce(Command{Type: "reload"})
}
