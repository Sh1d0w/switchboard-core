package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// OpenRouter: one account, hundreds of models from many vendors, behind an OpenAI-style
// API. The user connects their account in the browser (OAuth with PKCE: the app catches
// the browser's return on a one-shot loopback listener, and this control plane exchanges
// the code for an API key, which is stored like any provider key) or pastes a key. The
// catalog is read from GET /models (public); only the models the user enables become
// models, so pickers, agent configs and the helpers' list stay short.

var (
	openRouterAuthURL = "https://openrouter.ai/auth"
	openRouterAPI     = "https://openrouter.ai/api/v1" // the key exchange (tests point it elsewhere)
)

func init() {
	if v := os.Getenv("SB_OPENROUTER_API"); v != "" {
		if err := useOpenRouterStandIn(v); err != nil {
			log.Printf("SB_OPENROUTER_API ignored: %v", err)
		}
	}
}

// useOpenRouterStandIn points OpenRouter's API (key exchange, catalog, new accounts) at a
// stand-in, for development: https anywhere, plain http only on this computer.
func useOpenRouterStandIn(raw string) error {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || !strings.HasSuffix(u.Path, "/v1") {
		return errors.New("an http(s) URL ending in /v1 is required")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return errors.New("plain http only for a stand-in on this computer (127.0.0.1, ::1, localhost)")
	}
	openRouterAPI = u.String()
	k := kinds[KindOpenRouter]
	k.baseURL = openRouterAPI // new accounts use it too, and keys go only there
	kinds[KindOpenRouter] = k
	log.Printf("!!! SB_OPENROUTER_API: OpenRouter is a stand-in at %s (keys, sign-ins and chats go there) !!!", openRouterAPI)
	return nil
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// cleanLabel makes a vendor's name for a model safe to show and to put in an agent's
// instructions: one short line, no backticks or control characters.
func cleanLabel(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r == '`' || unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, s)
	return oneLineText(s, n)
}

// modelIDRe is what a catalog model id may look like ("anthropic/claude-opus-5.5",
// "~openai/gpt-sol-latest", "acme/tiny-7b:free").
var modelIDRe = lazyRegexp(`^[A-Za-z0-9~][A-Za-z0-9._:/@+-]{0,199}$`)

// CatalogModel is one model in a vendor's catalog, with what it can do, its price, and
// whether it can drive an agent (Usable; Reason says why not).
type CatalogModel struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Context     int     `json:"context"`
	PriceIn     float64 `json:"price_in"` // USD per million tokens
	PriceOut    float64 `json:"price_out"`
	PriceCached float64 `json:"price_cached,omitempty"`
	Variable    bool    `json:"variable_price,omitempty"` // a router whose price depends on the model it picks
	Tools       bool    `json:"tools"`
	Vision      bool    `json:"vision"`
	Reasoning   bool    `json:"reasoning"`
	// Efforts: the reasoning effort levels it takes, low to high (reasoning.supported_efforts);
	// DefaultEffort: OpenRouter's default for it ("" unknown)
	Efforts       []string `json:"efforts"`
	DefaultEffort string   `json:"default_effort,omitempty"`
	Created       int64    `json:"created,omitempty"`
	Usable        bool     `json:"usable"`
	Reason        string   `json:"reason,omitempty"`
	Enabled       bool     `json:"enabled"`
}

func (m CatalogModel) caps() store.Caps {
	tools, vision, reason := m.Tools, m.Vision, m.Reasoning
	efforts := append([]string{}, m.Efforts...) // (non-nil: the catalog said)
	return store.Caps{Tools: &tools, Vision: &vision, Reason: &reason, Context: m.Context, Label: m.Name,
		PriceIn: m.PriceIn, PriceOut: m.PriceOut, PriceCached: m.PriceCached, Priced: true,
		Efforts: efforts, DefaultEffort: m.DefaultEffort}
}

type cachedCatalog struct {
	list    []CatalogModel
	fetched time.Time
}

var catalogs = struct {
	sync.Mutex
	m map[string]cachedCatalog // base URL -> catalog
}{m: map[string]cachedCatalog{}}

const catalogTTL = 10 * time.Minute

// openRouterCatalog reads (or reuses, for ten minutes) the provider's model catalog.
func openRouterCatalog(ctx context.Context, pv *store.Provider, fresh bool) ([]CatalogModel, error) {
	catalogs.Lock()
	c, ok := catalogs.m[pv.BaseURL]
	catalogs.Unlock()
	if ok && !fresh && time.Since(c.fetched) < catalogTTL {
		return c.list, nil
	}
	b, err := providerRequest(ctx, pv, "GET", "/models", nil)
	if err != nil {
		return nil, err
	}
	list, err := parseOpenRouterModels(b)
	if err != nil {
		return nil, err
	}
	catalogs.Lock()
	catalogs.m[pv.BaseURL] = cachedCatalog{list: list, fetched: time.Now()}
	catalogs.Unlock()
	return list, nil
}

// parseOpenRouterModels reads OpenRouter's GET /models: prices are USD per token (as
// strings; -1 for routers whose price varies), capabilities come from supported_parameters
// and the input modalities, and models only served through the batch API, or that don't
// write text, can't drive an agent.
func parseOpenRouterModels(b []byte) ([]CatalogModel, error) {
	var r struct {
		Data []struct {
			ID            string                     `json:"id"`
			Name          string                     `json:"name"`
			Description   string                     `json:"description"`
			Created       int64                      `json:"created"`
			ContextLength int                        `json:"context_length"`
			Pricing       map[string]json.RawMessage `json:"pricing"`
			Supported     []string                   `json:"supported_parameters"`
			Architecture  struct {
				Input  []string `json:"input_modalities"`
				Output []string `json:"output_modalities"`
			} `json:"architecture"`
			TopProvider struct {
				ContextLength int `json:"context_length"`
			} `json:"top_provider"`
			Endpoints []string `json:"endpoints"`
			Reasoning struct {
				Efforts []string `json:"supported_efforts"`
				Default string   `json:"default_effort"`
			} `json:"reasoning"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("OpenRouter's model list wasn't readable: %v", err)
	}
	out := make([]CatalogModel, 0, len(r.Data))
	for _, d := range r.Data {
		if !modelIDRe.MatchString(d.ID) { // ids reach agents' instructions and configs
			continue
		}
		m := CatalogModel{ID: d.ID, Name: cleanLabel(d.Name, 80), Created: d.Created, Context: d.ContextLength}
		if m.Name == "" {
			m.Name = d.ID
		}
		if m.Context == 0 {
			m.Context = d.TopProvider.ContextLength
		}
		m.Description = cleanLabel(d.Description, 240)
		var variable bool
		m.PriceIn, variable = perMillion(d.Pricing["prompt"])
		m.Variable = variable
		m.PriceOut, variable = perMillion(d.Pricing["completion"])
		m.Variable = m.Variable || variable
		m.PriceCached, _ = perMillion(d.Pricing["input_cache_read"])
		m.Tools = contains(d.Supported, "tools")
		m.Reasoning = contains(d.Supported, "reasoning") || contains(d.Supported, "include_reasoning")
		m.Vision = contains(d.Architecture.Input, "image")
		// effort levels: those OpenRouter lists (high to low there, with "none", which turns
		// reasoning off and isn't offered), in Switchboard's order; none listed: no choice
		m.Efforts = []string{}
		for _, l := range effortLevels {
			if contains(d.Reasoning.Efforts, l) {
				m.Efforts = append(m.Efforts, l)
			}
		}
		if contains(m.Efforts, d.Reasoning.Default) {
			m.DefaultEffort = d.Reasoning.Default
		}
		switch {
		case len(d.Endpoints) > 0 && !contains(d.Endpoints, "/api/v1/chat/completions"):
			m.Reason = "Batch only: it can't answer a live chat"
		case len(d.Architecture.Output) > 0 && !contains(d.Architecture.Output, "text"):
			m.Reason = "It doesn't write text"
		case !m.Tools:
			m.Reason = "No tool calling: agents work through tools"
		}
		m.Usable = m.Reason == ""
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// perMillion turns a per-token USD price string into USD per million tokens. A negative
// price means it varies (a router); it reads as 0, unknown.
func perMillion(raw json.RawMessage) (float64, bool) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var f float64
		if json.Unmarshal(raw, &f) != nil {
			return 0, false
		}
		s = strconv.FormatFloat(f, 'g', -1, 64)
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f < 0 {
		return 0, true
	}
	return math.Round(f*1e6*1e6) / 1e6, false // to a millionth of a dollar
}

func oneLineText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// Catalog lists OpenRouter's whole catalog, marking the models the user enabled.
func (e *Engine) Catalog(ctx context.Context, providerID string, fresh bool) ([]CatalogModel, error) {
	pv, err := e.st.Provider(providerID)
	if err != nil {
		return nil, err
	}
	if pv.Kind != KindOpenRouter {
		return nil, fmt.Errorf("%s lists its models itself; there is no catalog to pick from", pv.Name)
	}
	cat, err := openRouterCatalog(ctx, pv, fresh)
	if err != nil {
		return nil, err
	}
	enabled := map[string]bool{}
	if ms, err := e.st.Models(); err == nil {
		for _, m := range ms {
			if m.ProviderID == pv.ID {
				enabled[m.Name] = true
			}
		}
	}
	out := make([]CatalogModel, len(cat))
	for i, m := range cat {
		m.Enabled = enabled[m.ID]
		out[i] = m
	}
	return out, nil
}

// SetEnabledModels makes exactly these catalog models the provider's models. Each must be
// in the catalog and able to drive an agent; a model still in use (a chat's, or a project's
// default or fallback) can't be turned off.
func (e *Engine) SetEnabledModels(ctx context.Context, providerID string, ids []string) ([]store.Model, error) {
	pv, err := e.st.Provider(providerID)
	if err != nil {
		return nil, err
	}
	if pv.Kind != KindOpenRouter {
		return nil, fmt.Errorf("%s lists its models itself", pv.Name)
	}
	if len(ids) > 200 {
		return nil, fmt.Errorf("enable at most 200 models")
	}
	cat, err := openRouterCatalog(ctx, pv, false)
	if err != nil {
		return nil, err
	}
	byID := map[string]CatalogModel{}
	for _, m := range cat {
		byID[m.ID] = m
	}
	caps := map[string]store.Caps{}
	var names []string
	for _, id := range ids {
		m, ok := byID[id]
		if _, twice := caps[id]; twice {
			continue
		}
		switch {
		case !ok:
			return nil, fmt.Errorf("%s isn't in %s's catalog (any more)", id, pv.Name)
		case !m.Usable:
			return nil, fmt.Errorf("%s can't drive an agent: %s", m.Name, m.Reason)
		}
		caps[id] = m.caps()
		names = append(names, id)
	}
	keep := map[string]bool{}
	for _, n := range names {
		keep[n] = true
	}
	all, err := e.st.Models()
	if err != nil {
		return nil, err
	}
	for _, m := range all {
		if m.ProviderID == pv.ID && !keep[m.Name] {
			if use := e.modelInUse(m.ID); use != "" {
				return nil, fmt.Errorf("%s is still used by %s; switch it to another model first", m.Name, use)
			}
		}
	}
	if err := e.st.SyncModels(pv.ID, names, caps); err != nil {
		return nil, err
	}
	e.modelsChanged(pv.ID)
	return e.providerModels(pv.ID)
}

// modelInUse says what uses a model ("" when nothing does): a project's
// default, agent or fallback model, a stage agent of it, or a chat that isn't archived.
func (e *Engine) modelInUse(modelID string) string {
	ps, _ := e.st.Projects()
	for _, p := range ps {
		if p.DefaultModel == modelID {
			return "project " + p.Name + " (its default model)"
		}
		if p.FallbackModel == modelID {
			return "project " + p.Name + " (its fallback model)"
		}
		if p.DefaultAgentModel == modelID {
			return "project " + p.Name + " (its agent model)"
		}
		for _, name := range store.StageNames {
			if p.Stages.Slot(name).Model == modelID {
				return "project " + p.Name + " (its " + name + ")"
			}
		}
		ts, _ := e.st.Threads(p.ID)
		for _, t := range ts {
			if t.ModelID == modelID && !t.Archived {
				return "the chat “" + t.Title + "” in " + p.Name
			}
		}
	}
	return ""
}

func (e *Engine) providerModels(providerID string) ([]store.Model, error) {
	all, err := e.st.Models()
	if err != nil {
		return nil, err
	}
	out := []store.Model{}
	for _, m := range all {
		if m.ProviderID == providerID {
			out = append(out, m)
		}
	}
	return out, nil
}

// ---------- connecting an account (OAuth with PKCE) ----------

type openRouterAuth struct {
	verifier string
	started  time.Time
}

var orAuths = struct {
	sync.Mutex
	m map[string]openRouterAuth // nonce (the last part of the callback path) -> pending sign-in
}{m: map[string]openRouterAuth{}}

const (
	openRouterAuthTTL = 10 * time.Minute // OpenRouter's codes live ten minutes
	maxOpenRouterAuth = 16
)

// validLoopbackCallback: the app's one-shot listener on this computer, http (a loopback
// address can't have a certificate) on a port of its own, at /callback.
func validLoopbackCallback(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/callback" {
		return errors.New("the callback must be http://localhost:<port>/callback")
	}
	if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" {
		return errors.New("the callback must be on this computer (localhost)")
	}
	if p, err := strconv.Atoi(u.Port()); err != nil || p < 1024 || p > 65535 {
		return errors.New("the callback needs a port of its own")
	}
	return nil
}

// StartOpenRouterAuth begins connecting an OpenRouter account. It keeps a PKCE verifier
// under a one-time nonce and returns the page the user's browser opens, whose way back is
// the app's listener at <callback>/<nonce>: the browser's return is matched by its path,
// which OpenRouter keeps as given (it doesn't promise to echo a state parameter). The
// verifier never leaves the control plane except to OpenRouter's key exchange. When too
// many sign-ins are open, the oldest is dropped.
func (e *Engine) StartOpenRouterAuth(callback string) (authURL, nonce, fullCallback string, err error) {
	if err := validLoopbackCallback(callback); err != nil {
		return "", "", "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", "", err
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw) // 43 characters, as RFC 7636 asks
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	nonce = randomState()
	orAuths.Lock()
	oldest := ""
	for s, a := range orAuths.m {
		if time.Since(a.started) > openRouterAuthTTL {
			delete(orAuths.m, s)
		} else if oldest == "" || a.started.Before(orAuths.m[oldest].started) {
			oldest = s
		}
	}
	if len(orAuths.m) >= maxOpenRouterAuth {
		delete(orAuths.m, oldest)
	}
	orAuths.m[nonce] = openRouterAuth{verifier: verifier, started: time.Now()}
	orAuths.Unlock()
	fullCallback = callback + "/" + nonce
	q := url.Values{
		"callback_url":          {fullCallback},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"key_label":             {"Switchboard"}, // a prefill; OpenRouter may ignore it
	}
	return openRouterAuthURL + "?" + q.Encode(), nonce, fullCallback, nil
}

// CancelOpenRouterAuth forgets a sign-in the user gave up on.
func (e *Engine) CancelOpenRouterAuth(nonce string) {
	orAuths.Lock()
	delete(orAuths.m, nonce)
	orAuths.Unlock()
}

// validCode: an authorisation code is printable ASCII (it goes into a JSON body); Atlassian's
// are JWTs, which run past 512 characters.
func validCode(s string) bool {
	if s == "" || len(s) > 4096 {
		return false
	}
	for _, c := range s {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

// CompleteOpenRouterAuth exchanges the code the browser brought back for the user's API
// key, with the sign-in's verifier (its nonce is used up either way), and stores it: on
// providerID (reconnecting), or as a new provider. The code is never logged or echoed.
func (e *Engine) CompleteOpenRouterAuth(ctx context.Context, nonce, code, providerID, name string) (*store.Provider, error) {
	// A name the user gave must be free: said before the sign-in is used up.
	name = cleanLabel(name, 60)
	if providerID == "" && name != "" {
		if free, err := e.st.FreeProviderName(name); err != nil {
			return nil, err
		} else if free != name {
			return nil, &store.ErrNameTaken{Name: name}
		}
	}
	if name == "" {
		name = "OpenRouter"
	}
	orAuths.Lock()
	a, ok := orAuths.m[nonce]
	delete(orAuths.m, nonce)
	orAuths.Unlock()
	if !ok || time.Since(a.started) > openRouterAuthTTL {
		return nil, errors.New("this sign-in expired or was already used; connect again")
	}
	if !validCode(code) {
		return nil, errors.New("OpenRouter didn't send back a usable code; connect again")
	}
	var pv *store.Provider
	if providerID != "" {
		p, err := e.st.Provider(providerID)
		if err != nil {
			return nil, err
		}
		if p.Kind != KindOpenRouter {
			return nil, fmt.Errorf("%s isn't an OpenRouter provider", p.Name)
		}
		if err := AtVendor(p); err != nil { // the new key goes nowhere but OpenRouter
			return nil, err
		}
		pv = p
	}
	key, err := exchangeOpenRouterCode(ctx, code, a.verifier)
	if err != nil {
		return nil, err
	}
	if pv != nil {
		if err := e.st.SetProviderKey(pv.ID, key); err != nil {
			return nil, err
		}
		e.modelsChanged(pv.ID)
		return e.st.Provider(pv.ID)
	}
	pv, err = e.AddProvider(name, KindOpenRouter, kinds[KindOpenRouter].baseURL, key)
	if taken := (*store.ErrNameTaken)(nil); errors.As(err, &taken) {
		// (the default name, or one taken meanwhile: the key is minted, so keep it under the
		// next free name rather than lose it)
		if name, err = e.st.FreeProviderName(name); err != nil {
			return nil, err
		}
		pv, err = e.AddProvider(name, KindOpenRouter, kinds[KindOpenRouter].baseURL, key)
	}
	return pv, err
}

// exchangeOpenRouterCode is POST /auth/keys: the code and its verifier for a user key.
func exchangeOpenRouterCode(ctx context.Context, code, verifier string) (string, error) {
	body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier, "code_challenge_method": "S256"})
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", openRouterAPI+"/auth/keys", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	llm.SetHeaders(req.Header, KindOpenRouter, "") // (Switchboard's attribution; no key yet)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("couldn't reach OpenRouter: %v", redactURL(err.Error()))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		Key   string `json:"key"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &r)
	if resp.StatusCode >= 300 || r.Key == "" {
		msg := cleanLabel(r.Error.Message, 200)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return "", fmt.Errorf("OpenRouter didn't hand over a key (%s); connect again", msg)
	}
	return r.Key, nil
}

// CheckProviderKey checks a pasted key before it is saved: a vendor provider's key goes to
// its vendor's own address only, and OpenRouter (whose model list is public, so a wrong key
// would otherwise look fine until the first chat) is asked whether it takes the key. Only
// a refusal counts: an unreachable vendor isn't the key's fault.
func CheckProviderKey(ctx context.Context, pv *store.Provider, key string) error {
	if pv.Kind == KindChatGPTPlan {
		return errors.New("a ChatGPT plan has no key to replace: reconnect it by signing in again")
	}
	if pv.Kind == KindGrokPlan {
		return errors.New("a Grok plan's key is replaced by connecting it again, in Settings → Models")
	}
	if err := AtVendor(pv); err != nil {
		return err
	}
	if pv.Kind == KindClaudeSub { // (by its form only: no call is made with it)
		return CheckClaudeToken(key)
	}
	if err := notAClaudeToken(pv.Kind, key); err != nil {
		return err
	}
	if pv.Kind != KindOpenRouter || key == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := providerRequest(ctx, &store.Provider{Kind: pv.Kind, BaseURL: pv.BaseURL, APIKey: key}, "GET", "/key", nil)
	if s := statusOf(err); s == http.StatusUnauthorized || s == http.StatusForbidden {
		return errors.New("OpenRouter didn't accept this key; check it, or connect the account instead")
	}
	return nil
}

// OpenRouterAccount is what OpenRouter says about the provider's key: its label, what it
// has spent and its credit limit (USD; nil when unlimited).
func (e *Engine) OpenRouterAccount(ctx context.Context, providerID string) (map[string]any, error) {
	pv, err := e.st.Provider(providerID)
	if err != nil {
		return nil, err
	}
	if pv.Kind != KindOpenRouter {
		return nil, fmt.Errorf("%s isn't an OpenRouter provider", pv.Name)
	}
	if err := AtVendor(pv); err != nil {
		return nil, err
	}
	if !pv.HasKey {
		return nil, errors.New("no key set")
	}
	b, err := providerRequest(ctx, pv, "GET", "/key", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Data struct {
			Label          string   `json:"label"`
			Usage          float64  `json:"usage"`
			Limit          *float64 `json:"limit"`
			LimitRemaining *float64 `json:"limit_remaining"`
			FreeTier       bool     `json:"is_free_tier"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("unexpected answer from OpenRouter")
	}
	return map[string]any{"label": cleanLabel(r.Data.Label, 60), "usage": r.Data.Usage, "limit": r.Data.Limit,
		"limit_remaining": r.Data.LimitRemaining, "free_tier": r.Data.FreeTier}, nil
}
