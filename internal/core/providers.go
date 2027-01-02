package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Redirects aren't followed: the next host would get the provider's key.
var httpClient = &http.Client{Timeout: 120 * time.Second, CheckRedirect: llm.NoRedirect}

// longClient is for a completion that may take minutes (the advisor, thinking first): only
// its context ends it.
var longClient = &http.Client{CheckRedirect: httpClient.CheckRedirect}

type longCallKey struct{}

// longCall marks a context whose provider requests may run until the context ends.
func longCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, longCallKey{}, true)
}

func clientFor(ctx context.Context) *http.Client {
	if ctx.Value(longCallKey{}) != nil {
		return longClient
	}
	return httpClient
}

func providerRequest(ctx context.Context, pv *store.Provider, method, path string, body any) ([]byte, error) {
	if err := ownCallsRefused(pv.Kind); err != nil {
		return nil, err
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := llm.NewRequest(ctx, providerOf(pv), method, path, rd)
	if err != nil {
		return nil, err
	}
	resp, err := clientFor(ctx).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return b, &httpError{Status: resp.StatusCode, Msg: fmt.Sprintf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(tail(string(b), 300))))}
	}
	return b, nil
}

// ProviderName is a provider's name as given (trimmed), or why it can't be one. Names are
// unique too (the store refuses a taken one).
func ProviderName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("a name is required")
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.Contains(name, "`") {
		return "", fmt.Errorf("a name is one line of text, without backticks") // (it reaches agents' instructions)
	}
	if n := len([]rune(name)); n > 60 {
		return "", fmt.Errorf("a name is at most 60 characters (this one has %d)", n)
	}
	return name, nil
}

// Service tiers a provider's requests may name: OpenRouter's, except ultrafast (select
// OpenAI models only). "" sends none (the workspace's default).
var serviceTiers = map[string]bool{"": true, "default": true, "flex": true, "priority": true}

// CheckServiceTier: the tier exists, and the provider is OpenRouter (no other kind has one).
func CheckServiceTier(pv *store.Provider, tier string) error {
	if pv.Kind != KindOpenRouter {
		return fmt.Errorf("only OpenRouter connections have a service tier")
	}
	if !serviceTiers[tier] {
		return fmt.Errorf("service_tier must be \"\" (OpenRouter's default), \"default\", \"flex\" or \"priority\"")
	}
	return nil
}

// ProviderModels lists a provider's models as stored (none when it fails).
func (e *Engine) ProviderModels(providerID string) []store.Model {
	ms, _ := e.providerModels(providerID)
	return ms
}

// DeleteProvider removes a provider and its models; every app hears of it. A ChatGPT plan is
// signed out at OpenAI first: warning says when OpenAI didn't confirm that (and that a Grok
// plan's key lives on at xAI).
func (e *Engine) DeleteProvider(id string) (warning string, err error) {
	if kind, _ := e.st.ProviderKind(id); kind == KindChatGPTPlan {
		confirmed, err := e.disconnectPlan(id)
		if err != nil {
			return "", err
		}
		if !confirmed {
			warning = "Removed from this server, but OpenAI didn't confirm that the sign-in ended. Disconnect Switchboard in ChatGPT's settings to be sure."
		}
	} else if kind == KindGrokPlan {
		if err := e.disconnectGrokPlan(id); err != nil {
			return "", err
		}
		warning = "Removed from this server. The API key still works at xAI until you delete it: " + GrokKeysURL
	} else if err := e.st.DeleteProvider(id); err != nil {
		return "", err
	}
	e.lists.forget(id)
	e.modelsChanged(id)
	return warning, nil
}

// AddProvider saves a new provider; every app hears of it, whether or not its models can be
// listed next.
func (e *Engine) AddProvider(name, kind, baseURL, key string) (*store.Provider, error) {
	p, err := e.st.CreateProvider(name, kind, baseURL, key)
	if err != nil {
		return nil, err
	}
	e.modelsChanged(p.ID)
	return p, nil
}

// RefreshModels reads the provider's model list and syncs the model table; every app hears of it.
func (e *Engine) RefreshModels(ctx context.Context, providerID string) ([]store.Model, error) {
	pv, err := e.st.Provider(providerID)
	if err != nil {
		return nil, err
	}
	e.lists.due(pv.ID) // (asked now: opening a list of models doesn't ask again right after)
	names, caps, err := e.listModels(ctx, pv)
	if err != nil {
		return nil, err
	}
	if pv.Kind == KindOpenRouter { // only the models the user enabled (and the vendor still has)
		listed := map[string]bool{}
		for _, n := range names {
			listed[n] = true
		}
		names = names[:0]
		cur, err := e.providerModels(pv.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range cur {
			if listed[m.Name] {
				names = append(names, m.Name)
			}
		}
	}
	if err := e.st.SyncModels(pv.ID, names, caps); err != nil {
		return nil, err
	}
	e.modelsChanged(pv.ID)
	if pv.Kind == KindCompatible { // what the new ones can do (and those not tested before)
		e.testUntested(pv.ID, true, "")
	}
	all, err := e.Models()
	if err != nil {
		return nil, err
	}
	var out []store.Model
	for _, m := range all {
		if m.ProviderID == pv.ID {
			out = append(out, m)
		}
	}
	return out, nil
}

// testModel checks a model works. For a vendor's API one call is enough (the vendor's model
// list says what each model can do); a self-hosted endpoint is probed for tool calling,
// reasoning output and vision (with a known-answer image, because some endpoints accept
// images and silently drop them). A self-hosted model that reasons gets effort levels.
// Only a complete test is saved: a failed call (a timeout, a busy server) leaves the model
// as it was, rather than recording a capability it may well have as missing.
// TestModel (modeltest.go) is the way in.
func (e *Engine) testModel(ctx context.Context, m *store.Model) error {
	pv, err := e.st.Provider(m.ProviderID)
	if err != nil {
		return err
	}
	if err := ownCallsRefused(pv.Kind); err != nil {
		return err
	}
	if pv.Kind != "" && pv.Kind != KindCompatible {
		ans, _, err := complete(ctx, pv, m.Name, "Answer with one word.", "Say OK.") // (a test, not a chat's: not metered)
		if err != nil {
			return fmt.Errorf("model call failed: %v", err)
		}
		return e.st.UpdateModelTest(m.ID, func(c *store.Caps) { c.Note = "answered: " + tail(strings.TrimSpace(ans), 40) })
	}
	type msg = map[string]any
	call := func(body msg) (msg, error) {
		body["model"] = m.Name
		b, err := providerRequest(ctx, pv, "POST", "/chat/completions", body)
		if err != nil {
			return nil, err
		}
		var r struct {
			Choices []struct {
				Message msg `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(b, &r); err != nil || len(r.Choices) == 0 {
			return nil, fmt.Errorf("unexpected response")
		}
		return r.Choices[0].Message, nil
	}
	var notes []string
	yes, no := true, false
	var reason, vision *bool
	// refused: the endpoint answered with an error about the request (llama.cpp without
	// --jinja refuses tools with a 500), not a timeout, a rate limit or a server that is busy,
	// loading or unreachable, which say nothing about the model.
	refused := func(err error) bool {
		switch st := statusOf(err); st {
		case 0, 408, 429, 502, 503, 504:
			return false
		default:
			return st >= 400
		}
	}
	// plainOK: a plain text request works now, so what failed was what the other one added.
	plainOK := func() bool {
		_, err := call(msg{"max_tokens": 16, "messages": []msg{{"role": "user", "content": "Say OK."}}})
		return err == nil
	}

	// 1. tool call
	tools := []msg{{"type": "function", "function": msg{"name": "read_file", "description": "Read a file",
		"parameters": msg{"type": "object", "properties": msg{"path": msg{"type": "string"}}, "required": []string{"path"}}}}}
	ok := 0
	for i := 0; i < 3; i++ {
		r, err := call(msg{"max_tokens": 1500, "tools": tools, "messages": []msg{
			{"role": "system", "content": "You are a coding agent. Use tools."},
			{"role": "user", "content": "What is in src/main.go? Look before answering."}}})
		if refused(err) && plainOK() { // it answers, but not with tools (an embedding model, a server without them)
			notes = append(notes, "tools: endpoint refused them")
			break
		}
		if err != nil {
			return fmt.Errorf("model call failed: %v", err)
		}
		if _, has := r["reasoning_content"]; has {
			reason = &yes
		} else if _, has := r["reasoning"]; has {
			reason = &yes
		}
		tc, _ := r["tool_calls"].([]any)
		if len(tc) > 0 {
			first, _ := tc[0].(msg)
			f, _ := first["function"].(msg)
			if f["name"] == "read_file" && strings.Contains(fmt.Sprint(f["arguments"]), "main.go") {
				ok++
			}
		}
	}
	if len(notes) == 0 {
		notes = append(notes, fmt.Sprintf("tool calls %d/3", ok))
	}

	// 2. vision: left half red, right half blue. Ask which colour is on the left.
	img := image.NewRGBA(image.Rect(0, 0, 128, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 128; x++ {
			c := color.RGBA{220, 30, 30, 255}
			if x >= 64 {
				c = color.RGBA{30, 60, 220, 255}
			}
			img.Set(x, y, c)
		}
	}
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	r, err := call(msg{"max_tokens": 1500, "messages": []msg{{"role": "user", "content": []msg{
		{"type": "text", "text": "This image has two halves. Answer with one word: what colour is the LEFT half?"},
		{"type": "image_url", "image_url": msg{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBuf.Bytes())}}}}}})
	switch {
	case err == nil:
		ans := strings.ToLower(fmt.Sprint(r["content"]))
		if strings.Contains(ans, "red") && !strings.Contains(ans, "blue") {
			vision = &yes
			notes = append(notes, "vision ok")
		} else {
			vision = &no
			notes = append(notes, "vision: wrong answer (images ignored)")
		}
	case refused(err) && (statusOf(err) < 500 || plainOK()): // the image itself was refused, or broke a call that works without one
		vision = &no
		notes = append(notes, "vision: endpoint rejected images")
	default: // (timed out, overloaded, unreachable: says nothing about images)
		return fmt.Errorf("vision check failed: %v", err)
	}
	return e.st.UpdateModelTest(m.ID, func(c *store.Caps) {
		c.Tools, c.Vision, c.Note = boolPtr(ok >= 2), vision, strings.Join(notes, "; ")
		if reason != nil {
			c.Reason = reason
		}
		selfHostedCaps(c) // (a model that reasons takes an effort)
	})
}

func boolPtr(b bool) *bool { return &b }
