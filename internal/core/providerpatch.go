package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ProviderPatch is a change to a provider: its new name, service tier (OpenRouter) or key (a
// pasted replacement), whichever are set. PATCH /providers/{id} and Operator change providers
// through PatchProvider, so both are checked the same way.
type ProviderPatch struct {
	APIKey      *string `json:"api_key"`
	Name        *string `json:"name"`
	ServiceTier *string `json:"service_tier"`
}

// providerChange is a checked ProviderPatch: the provider as it was, and what to store.
type providerChange struct {
	p         *store.Provider
	name, key string // ("" key: unchanged)
	rename    bool
}

// checkProviderPatch checks all of a patch, saving nothing: a new key is tried against the
// provider first (a network call).
func (e *Engine) checkProviderPatch(ctx context.Context, id string, req ProviderPatch) (*providerChange, error) {
	if req.APIKey == nil && req.Name == nil && req.ServiceTier == nil {
		return nil, fmt.Errorf("nothing to change: send name, service_tier or api_key")
	}
	p, err := e.st.Provider(id)
	if err != nil {
		return nil, err
	}
	c := &providerChange{p: p}
	if req.APIKey != nil {
		if c.key = strings.TrimSpace(*req.APIKey); c.key == "" {
			return nil, fmt.Errorf("an API key is required")
		}
	}
	if req.Name != nil {
		if c.name, err = ProviderName(*req.Name); err != nil {
			return nil, err
		}
		c.rename = c.name != p.Name
	}
	if req.ServiceTier != nil {
		if err := CheckServiceTier(p, *req.ServiceTier); err != nil {
			return nil, err
		}
	}
	if c.key != "" {
		if err := CheckProviderKey(ctx, p, c.key); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// CheckProviderPatch says whether PatchProvider would take the patch, without saving anything.
func (e *Engine) CheckProviderPatch(ctx context.Context, id string, req ProviderPatch) error {
	_, err := e.checkProviderPatch(ctx, id, req)
	return err
}

// PatchProvider checks a change to a provider and saves it; every app hears of it (their model
// lists and mentions show the name). It returns the provider as it is now and its models,
// listed again when the key changed.
func (e *Engine) PatchProvider(ctx context.Context, id string, req ProviderPatch) (*store.Provider, []store.Model, error) {
	c, err := e.checkProviderPatch(ctx, id, req)
	if err != nil {
		return nil, nil, err
	}
	if c.rename {
		if err := e.st.RenameProvider(c.p.ID, c.name); err != nil {
			return nil, nil, err
		}
	}
	if req.ServiceTier != nil {
		if err := e.st.SetProviderTier(c.p.ID, *req.ServiceTier); err != nil {
			return nil, nil, err
		}
	}
	if c.key != "" {
		if err := e.st.SetProviderKey(c.p.ID, c.key); err != nil {
			return nil, nil, err
		}
		if c.p.Kind == KindClaudeSub { // (a new token: Claude Code tried again now, if it failed before)
			e.WarmClaude()
		}
	}
	p, err := e.st.Provider(c.p.ID)
	if err != nil {
		return nil, nil, err
	}
	e.fillPlan(p)
	e.Emit("", "", "provider", p, true)
	if c.key != "" {
		models, _ := e.RefreshModels(ctx, p.ID)
		return p, models, nil
	}
	return p, e.ProviderModels(p.ID), nil
}
