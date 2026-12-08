package core

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Reasoning effort: how hard a model thinks. A chat may set its own level (one its model
// takes); otherwise its project's default applies to models that take it; otherwise nothing
// is sent and the vendor's default holds. The gateway adds it to each request (shapeBody),
// so a change applies from the next request on (and re-reads the conversation once: the
// vendor's prompt cache doesn't carry over a changed effort).

// effortFor is the effort chat t's requests on model m carry ("" none).
func effortFor(t *store.Thread, m *store.Model, p *store.Project) string {
	if t.Effort != "" && m.Caps.HasEffort(t.Effort) {
		return t.Effort
	}
	if p != nil && p.DefaultEffort != "" && m.Caps.HasEffort(p.DefaultEffort) {
		return p.DefaultEffort
	}
	return ""
}

// ValidEffortLevel: a level Switchboard knows ("" too: none).
func ValidEffortLevel(level string) error {
	if level == "" || contains(effortLevels, level) {
		return nil
	}
	return fmt.Errorf("effort must be one of %s, or empty for the model's default", strings.Join(effortLevels, ", "))
}

// CheckEffort: the model takes that effort level ("" always works).
func (e *Engine) CheckEffort(modelID, level string) error {
	if level == "" {
		return nil
	}
	m, err := e.st.Model(modelID)
	if err != nil {
		return fmt.Errorf("unknown model %q", modelID)
	}
	return effortOK(m, level)
}

func effortOK(m *store.Model, level string) error {
	if m.Caps.HasEffort(level) {
		return nil
	}
	name := m.Name
	if m.Caps.Label != "" {
		name = m.Caps.Label
	}
	if len(m.Caps.Efforts) == 0 {
		return fmt.Errorf("%s has no effort levels to choose from", name)
	}
	return fmt.Errorf("%s takes effort %s, not %q", name, strings.Join(m.Caps.Efforts, ", "), level)
}

// SetEffort sets a chat's reasoning effort ("" clears it, back to the project's or the
// model's default). The chat shows the change.
func (e *Engine) SetEffort(threadID, level string) error {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return err
	}
	if err := e.CheckEffort(t.ModelID, level); err != nil {
		return err
	}
	if t.Effort == level {
		return nil
	}
	if err := e.st.SetThreadField(t.ID, "effort", level); err != nil {
		return err
	}
	e.Emit(t.ProjectID, t.ID, "effort", map[string]string{"from": t.Effort, "to": level, "model_id": t.ModelID}, false)
	if t, err = e.st.Thread(t.ID); err == nil {
		e.Emit(t.ProjectID, t.ID, "thread", t, false)
	}
	return nil
}

// RefreshEffortsOnce lists the models of Anthropic and OpenRouter providers again, once, so
// models stored before effort levels were read get them without a manual refresh. A failure
// is only logged; the flag is set once every provider answered (else the next start tries
// again). Self-hosted models that reason get theirs first, from what is stored (their
// endpoint isn't asked).
func (e *Engine) RefreshEffortsOnce(ctx context.Context) {
	e.selfHostedEfforts()
	const flag = "efforts_listed"
	if e.st.Setting(flag) != "" {
		return
	}
	pvs, err := e.st.Providers()
	if err != nil {
		log.Printf("effort levels: %v", err)
		return
	}
	ok := true
	for _, pv := range pvs {
		if pv.Kind != KindAnthropic && pv.Kind != KindOpenRouter {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, time.Minute)
		if _, err := e.RefreshModels(rctx, pv.ID); err != nil {
			log.Printf("effort levels for %s: %v", pv.Name, err)
			ok = false
		}
		cancel()
	}
	if ok {
		_ = e.st.SetSetting(flag, "1")
	}
}

// selfHostedEfforts gives the stored self-hosted models that reason (their capability test
// saw reasoning) effort levels, when they have none: models tested before self-hosted
// efforts existed. It runs at every start and changes nothing the second time.
func (e *Engine) selfHostedEfforts() {
	pvs, err := e.st.Providers()
	if err != nil {
		log.Printf("effort levels: %v", err)
		return
	}
	selfHosted := map[string]bool{}
	for _, pv := range pvs {
		selfHosted[pv.ID] = pv.Kind == KindCompatible
	}
	ms, err := e.st.Models()
	if err != nil {
		log.Printf("effort levels: %v", err)
		return
	}
	for _, m := range ms {
		if selfHosted[m.ProviderID] && selfHostedCaps(&m.Caps) {
			if err := e.st.SetModelEfforts(m.ID, m.Caps.Efforts); err != nil {
				log.Printf("effort levels for %s: %v", m.ID, err)
			}
		}
	}
}
