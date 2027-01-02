package core

import (
	"cmp"
	"encoding/json"
	"errors"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The user's own plans agents can run on through the gateway (chatgptplan.go, grokplan.go): one
// of each at most, its state, the user's consent, and what it is never used for.

// planKind is what differs between them where the rules are the same.
type planKind struct {
	id, setting, name, vendor, usageURL string
	noSignIn                            string // connected, but nothing to sign in with (a restore)
	lost, disconnected                  string
}

var planKinds = map[string]planKind{
	KindChatGPTPlan: {id: store.ChatGPTPlanID, setting: planSetting, name: "ChatGPT plan", vendor: "OpenAI", usageURL: PlanUsageURL,
		noSignIn: "This server has no ChatGPT sign-in. Sign in again.", lost: planSignInLost, disconnected: planDisconnected},
	KindGrokPlan: {id: store.GrokPlanID, setting: "grok_plan", name: "Grok plan", vendor: "xAI", usageURL: GrokUsageURL,
		noSignIn: "This server has no Grok API key. Connect it again.", lost: "xAI no longer accepts this Grok API key.",
		disconnected: "This server's Grok plan is disconnected."},
}

func isPlan(kind string) bool { _, ok := planKinds[kind]; return ok }

// planStatusOf is where a provider of that kind shows its plan.
func planStatusOf(p *store.Provider) **store.PlanStatus {
	if p.Kind == KindGrokPlan {
		return &p.GrokPlan
	}
	return &p.ChatGPTPlan
}

func (e *Engine) planState() planState { return e.planStateOf(KindChatGPTPlan) }

func (e *Engine) planStateOf(kind string) planState {
	var s planState
	_ = json.Unmarshal([]byte(e.st.Setting(planKinds[kind].setting)), &s)
	s.State = cmp.Or(s.State, planOK)
	return s
}

func (e *Engine) updatePlanState(change func(*planState)) error {
	return e.updatePlanStateOf(KindChatGPTPlan, change)
}

// updatePlanStateOf changes the state; every app hears of it when it changed.
func (e *Engine) updatePlanStateOf(kind string, change func(*planState)) error {
	e.planStateMu.Lock()
	was := e.planStateOf(kind)
	s := was
	change(&s)
	if s == was {
		e.planStateMu.Unlock()
		return nil
	}
	err := e.st.SetSetting(planKinds[kind].setting, jsonString(s))
	e.planStateMu.Unlock()
	if err == nil {
		if p, perr := e.planProviderOf(kind); perr == nil {
			e.Emit("", "", "provider", p, true)
		}
	}
	return err
}

func (e *Engine) planProvider() (*store.Provider, error) { return e.planProviderOf(KindChatGPTPlan) }

// planProviderOf is the server's plan of that kind (store.ErrNotFound: none), as the apps see it.
func (e *Engine) planProviderOf(kind string) (*store.Provider, error) {
	ps, err := e.st.Providers()
	if err != nil {
		return nil, err
	}
	for i := range ps {
		if ps[i].Kind == kind {
			e.fillPlan(&ps[i])
			return &ps[i], nil
		}
	}
	return nil, store.ErrNotFound
}

// Providers are the providers, a plan's with its account and state.
func (e *Engine) Providers() ([]store.Provider, error) {
	ps, err := e.st.Providers()
	for i := range ps {
		e.fillPlan(&ps[i])
	}
	return ps, err
}

func (e *Engine) fillPlan(p *store.Provider) {
	k, ok := planKinds[p.Kind]
	if !ok {
		return
	}
	s := e.planStateOf(p.Kind)
	if !p.HasKey { // (a restore: a backup holds no sign-in)
		s.State, s.Detail = planReconnect, k.noSignIn
	}
	*planStatusOf(p) = &store.PlanStatus{Account: s.Account, State: s.State, Detail: s.Detail, LastLimitAt: s.LastLimitAt,
		Consent: s.ConsentAt > 0, Automations: s.AutomationsAt > 0, UsageURL: k.usageURL}
}

// SetPlanConsent records what the user allows a plan to be used for: use (their chats) can
// only be taken back by disconnecting, automations at any time.
func (e *Engine) SetPlanConsent(kind string, use, automations *bool) (*store.Provider, error) {
	l := e.lock(kind) // (a disconnect resets it)
	l.Lock()
	defer l.Unlock()
	if _, err := e.planProviderOf(kind); err != nil {
		return nil, err
	}
	name := planKinds[kind].name
	if use == nil && automations == nil {
		return nil, errors.New("nothing to change: send use or automations")
	}
	if use != nil && !*use {
		return nil, errors.New("disconnect the " + name + " to stop using it")
	}
	if automations != nil && *automations && use == nil && e.planStateOf(kind).ConsentAt == 0 {
		return nil, errors.New("confirm using your " + name + " first")
	}
	at := e.now().UnixMilli()
	if err := e.updatePlanStateOf(kind, func(s *planState) {
		if use != nil && s.ConsentAt == 0 {
			s.ConsentAt = at
		}
		switch {
		case automations == nil:
		case !*automations:
			s.AutomationsAt = 0
		case s.AutomationsAt == 0:
			s.AutomationsAt = at
		}
	}); err != nil {
		return nil, err
	}
	return e.planProviderOf(kind)
}

func errPlanNoAutomations(kind string) error {
	return errors.New("automations may not use your " + planKinds[kind].name + " yet: allow it in Settings → Models, or pick another model")
}

// planAutomationRefused: an automation (or a tidy nobody asked for) would run on a plan without
// the user's separate consent (nil: it may run).
func (e *Engine) planAutomationRefused(modelID string) error {
	if kind := modelKind(e.st, modelID); isPlan(kind) && e.planStateOf(kind).AutomationsAt == 0 {
		return errPlanNoAutomations(kind)
	}
	return nil
}

// automated: the chat, or one that started it, is an automation's run or a tidy nobody asked for.
func (e *Engine) automated(t *store.Thread) bool {
	for range 32 { // (a chat's tree is shallow; never a loop)
		if t.Automation != "" {
			return true
		}
		if r := e.tidyRunOf(t.ID); r != nil && r.Trigger != "manual" {
			return true
		}
		if t.ParentID == "" {
			return false
		}
		p, err := e.st.Thread(t.ParentID)
		if err != nil {
			return false
		}
		t = p
	}
	return false
}
