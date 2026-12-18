package core

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ModelPatch is a change to a model's settings: the user's prices (USD per million tokens),
// context size and display name, each only when it's set. PATCH /models/{id} and Operator change
// models through PatchModel, so both are checked the same way.
type ModelPatch struct {
	PriceIn     *float64 `json:"price_in"`
	PriceOut    *float64 `json:"price_out"`
	PriceCached *float64 `json:"price_cached"`
	// Context: the user's context size in tokens (0: what the endpoint reports)
	Context *int `json:"context"`
	// Label: the user's display name ("": back to the vendor's)
	Label *string `json:"label"`
}

// modelLabelMax is the longest display name, in characters (a provider name's limit).
const modelLabelMax = 60

// ModelLabel checks a display name for a model and returns it as it's stored: one line of
// visible text, at most modelLabelMax characters, without backticks (it reaches agents'
// instructions, as a provider's name does); "" clears it.
func ModelLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if !utf8.ValidString(label) || strings.ContainsAny(label, "\r\n\t`") || hiddenIn(label) != "" {
		return "", fmt.Errorf("a display name is one line of plain text, without backticks, control or invisible characters")
	}
	if n := utf8.RuneCountInString(label); n > modelLabelMax {
		return "", fmt.Errorf("a display name is at most %d characters (this one has %d)", modelLabelMax, n)
	}
	return label, nil
}

// modelChange is a checked ModelPatch: the values to store, and which of them to.
type modelChange struct {
	m                  *store.Model
	in, out, cached    float64 // the prices (the model's own where the patch has none)
	prices, ctx, label bool    // what changes
	context            int
	labelText          string
}

// checkModelPatch checks all of a patch against the model as it is now, saving nothing (a
// patch is saved whole or not at all).
func (e *Engine) checkModelPatch(id string, p ModelPatch) (*modelChange, error) {
	m, err := e.st.Model(id)
	if err != nil {
		return nil, err
	}
	price := func(v *float64, cur float64) (float64, error) {
		if v == nil {
			return cur, nil
		}
		if *v < 0 || *v > 10000 {
			return 0, fmt.Errorf("prices are USD per million tokens, from 0 to 10000")
		}
		return *v, nil
	}
	c := &modelChange{m: m}
	var err1, err2, err3 error
	c.in, err1 = price(p.PriceIn, m.Caps.PriceIn)
	c.out, err2 = price(p.PriceOut, m.Caps.PriceOut)
	c.cached, err3 = price(p.PriceCached, m.Caps.PriceCached)
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	c.prices = p.PriceIn != nil || p.PriceOut != nil || p.PriceCached != nil
	if p.Context != nil && *p.Context != 0 && (*p.Context < 4096 || *p.Context > 10_000_000) {
		return nil, fmt.Errorf("a context size is between 4096 and 10,000,000 tokens (0 uses what the endpoint reports)")
	}
	if p.Context != nil && *p.Context != m.Caps.ContextUser {
		c.ctx, c.context = true, *p.Context
	}
	if p.Label != nil {
		if c.labelText, err = ModelLabel(*p.Label); err != nil {
			return nil, err
		}
		c.label = c.labelText != m.Caps.LabelUser
	}
	return c, nil
}

// CheckModelPatch says whether PatchModel would take the patch, without saving anything.
func (e *Engine) CheckModelPatch(id string, p ModelPatch) error {
	_, err := e.checkModelPatch(id, p)
	return err
}

// PatchModel checks a change to a model's settings and saves it: running chats on its provider
// get a new context size (their config lists all its models), and every app lists the models
// again. It returns the model as it is now.
func (e *Engine) PatchModel(id string, p ModelPatch) (*store.Model, error) {
	c, err := e.checkModelPatch(id, p)
	if err != nil {
		return nil, err
	}
	m := c.m
	if c.prices {
		if err := e.st.SetModelPrices(m.ID, c.in, c.out, c.cached); err != nil {
			return nil, err
		}
	}
	if c.ctx {
		if err := e.st.SetModelContext(m.ID, c.context); err != nil {
			return nil, err
		}
		e.ReloadAgents(func(t *store.Thread) bool { return strings.HasPrefix(t.ModelID, m.ProviderID+"/") })
	}
	if c.label {
		if err := e.st.SetModelLabel(m.ID, c.labelText); err != nil {
			return nil, err
		}
	}
	if c.prices || c.ctx || c.label {
		e.modelsChanged(m.ProviderID)
	}
	return e.st.Model(m.ID)
}
