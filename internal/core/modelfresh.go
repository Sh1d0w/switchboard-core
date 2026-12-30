package core

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The models are listed from the vendors when a provider is added or refreshed. So that a model
// a vendor adds later shows without a Refresh, a client that opens a list of them asks for a
// fresh one (GET /models?fresh=1): it gets the stored list at once, and the providers not asked
// lately are listed again in the background.

const (
	relistAfter   = 10 * time.Minute // between two listings of a provider, failed ones included
	relistTimeout = 30 * time.Second
)

type modelLists struct {
	mu    sync.Mutex
	asked map[string]time.Time // provider id → when its models were last asked for
}

// due says whether the provider's list may be asked for again, and counts it as asked now.
func (l *modelLists) due(providerID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if at, ok := l.asked[providerID]; ok && time.Since(at) < relistAfter {
		return false
	}
	if l.asked == nil {
		l.asked = map[string]time.Time{}
	}
	l.asked[providerID] = time.Now()
	return true
}

func (l *modelLists) forget(providerID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.asked, providerID)
}

// FreshenModels lists the models of the providers not asked lately again, in the background; a
// models event follows for each whose models changed. OpenRouter's are the user's choice, and a
// Claude subscription's the pinned Claude Code's: neither has anything to ask.
func (e *Engine) FreshenModels() {
	pvs, err := e.st.Providers()
	if err != nil {
		log.Printf("listing models: %v", err)
		return
	}
	for _, pv := range pvs {
		if pv.Kind == KindOpenRouter || pv.Kind == KindClaudeSub || !e.lists.due(pv.ID) {
			continue
		}
		e.goBG(func() {
			if err := e.freshenProvider(pv); err != nil && e.bgCtx.Err() == nil {
				log.Printf("listing the models of %s: %v", pv.Name, err)
			}
		})
	}
}

// freshenProvider adds the models the provider lists now. One it no longer lists stays until the
// user refreshes: a project may be on it.
func (e *Engine) freshenProvider(pv store.Provider) error {
	ctx, cancel := context.WithTimeout(e.bgCtx, relistTimeout)
	defer cancel()
	names, caps, err := e.listModels(ctx, &pv)
	if err != nil {
		return err
	}
	added, changed, err := e.st.AddModels(pv.ID, names, caps)
	if changed {
		e.modelsChanged(pv.ID)
	}
	if err != nil {
		return err
	}
	if added > 0 && pv.Kind == KindCompatible {
		e.testUntested(pv.ID, false, "")
	}
	return nil
}
