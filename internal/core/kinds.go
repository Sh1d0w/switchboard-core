package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A provider kind: how OpenCode in the container talks to it (through the gateway, which
// adds the key), which API paths the gateway forwards, and how Switchboard itself lists
// models and makes the short calls it needs (model tests, helper titles).
type providerKind struct {
	npm     string // OpenCode's provider package (bundled in OpenCode)
	baseURL string // default; the stored base URL includes the API version path
	prefix  string // the version path OpenCode sends, e.g. "/v1"
	// what the gateway forwards, as "METHOD /path" after the prefix: inference (POST) and
	// model lists (GET) only, so a chat can't reach a vendor's file, batch, fine-tuning or
	// admin APIs with the user's key (signed with llm.SetHeaders)
	routes *regexp.Regexp
	// auth signs the gateway's requests in place of llm.SetHeaders (nil: llm.SetHeaders): the
	// subscription's token goes as an OAuth bearer with its beta (claudeSubAuth)
	auth func(h http.Header, key string)
	// wire: the API the requests speak when it is another kind's ("": the kind's own), for the
	// gateway's checks, shaping, usage, image limits and context breakdown
	wire string
	// agent: OpenCode's built-in provider the chat runs on instead of npm through baseURL
	// ("claude-agent": Claude Code itself, signed in with the subscription: claudesub.go)
	agent string
	// forward: headers of the container's requests passed on as they are, beyond forwardHeaders
	forward []string
}

const (
	KindCompatible = llm.KindCompatible
	KindAnthropic  = llm.KindAnthropic
	KindOpenAI     = llm.KindOpenAI
	KindGoogle     = llm.KindGoogle
	KindOpenRouter = llm.KindOpenRouter
	// KindClaudeSub: the user's Claude subscription (a `claude setup-token` OAuth token), used
	// only by agents, through Claude Code (claudesub.go). Not a kind of package llm: Switchboard's
	// own calls never use it (errClaudeSubOwnCalls)
	KindClaudeSub = "claude-subscription"
)

var kinds = map[string]providerKind{
	KindCompatible: {
		npm: "@ai-sdk/openai-compatible", prefix: "/v1",
		routes: regexp.MustCompile(`^(POST /(chat/completions|completions|responses)|GET /models(/[^/]+)?)$`),
	},
	KindOpenAI: {
		npm: "@ai-sdk/openai", baseURL: "https://api.openai.com/v1", prefix: "/v1",
		routes: regexp.MustCompile(`^(POST /(responses|chat/completions)|GET /models(/[^/]+)?)$`),
	},
	KindAnthropic: {
		npm: "@ai-sdk/anthropic", baseURL: "https://api.anthropic.com/v1", prefix: "/v1",
		routes: regexp.MustCompile(`^(POST /messages(/count_tokens)?|GET /models(/[^/]+)?)$`),
	},
	// The subscription: Claude Code in the container sends Anthropic's Messages API with a
	// placeholder OAuth token; the gateway puts the real one in its place. Inference only (no
	// model list: Claude Code knows its models, and Switchboard makes no calls of its own with it).
	// evaluate_safeguards: in the pinned binary for the /v1/messages/ paths its changelog
	// announces from 2027-01-05 (not yet seen sent); threads/... (beta message-threads-2026-12-01)
	// stays refused.
	KindClaudeSub: {
		baseURL: "https://api.anthropic.com/v1", prefix: "/v1",
		routes: regexp.MustCompile(`^POST /messages(/count_tokens|/evaluate_safeguards)?$`),
		auth:   claudeSubAuth, wire: KindAnthropic, agent: "claude-agent",
		// (its betas pass on every network: Claude Code needs its own with the token, as
		// measured; vendor-side tools are refused from the body off open networks all the same)
		forward: []string{"Anthropic-Beta", "X-App", "X-Claude-Code-Session-Id"},
	},
	// The ChatGPT plan: OpenAI's Responses API, signed with the plan's access token
	// (chatgptplan.go). The key's entry is KindOpenAI; the two share nothing but the wire.
	KindChatGPTPlan: {
		npm: "@ai-sdk/openai", baseURL: planResource, prefix: "/v1",
		routes: regexp.MustCompile(`^POST /responses$`),
		auth:   planHeaders, wire: KindOpenAI,
	},
	// The Grok plan: OpenCode's steps, answered by the Grok Build SDK in the container, whose own
	// calls go through the gateway's relay (grokplan.go). Nothing is sent to baseURL.
	KindGrokPlan: {
		npm: "@ai-sdk/openai-compatible", baseURL: "https://api.cursor.com/v1", prefix: "/v1",
		routes: regexp.MustCompile(`^POST /chat/completions$`), wire: KindCompatible,
	},
	// OpenRouter: an OpenAI-style API in front of many vendors' models. OpenCode's own
	// OpenRouter package (bundled) passes reasoning settings the way OpenRouter reads them
	// (reasoning: {effort}), sends reasoning back with tool results, and asks for usage.
	KindOpenRouter: {
		npm: "@openrouter/ai-sdk-provider", baseURL: "https://openrouter.ai/api/v1", prefix: "/v1",
		routes: regexp.MustCompile(`^(POST /chat/completions|GET /models(/[^/]+)?)$`),
	},
	KindGoogle: {
		npm: "@ai-sdk/google", baseURL: "https://generativelanguage.googleapis.com/v1beta", prefix: "/v1beta",
		routes: regexp.MustCompile(`^(POST /models/[A-Za-z0-9._-]+:(generateContent|streamGenerateContent|countTokens)|GET /models(/[A-Za-z0-9._-]+)?)$`),
	},
}

// What a request from a container may carry to a vendor: the SDKs' content headers, and
// query parameters for paging and streaming. Everything else (credentials of any kind,
// method overrides, organisation or project selectors) is dropped.
var (
	forwardHeaders = []string{"Content-Type", "Accept", "User-Agent", "Anthropic-Version", "Openai-Beta",
		"X-Session-Affinity", "X-Session-Id"} // (OpenCode's session hints: a server with several prompt caches keeps a chat on one)
	forwardQuery = []string{"alt", "beta", "pageSize", "pageToken", "limit", "after_id", "before_id"}
)

// forwardableHeaders builds the headers sent upstream. Anthropic beta features (some run
// tools on Anthropic's side, such as web fetch) are passed only for projects with full
// internet access.
// extra: the kind's own (providerKind.forward), passed whatever the network.
func forwardableHeaders(in http.Header, openNetwork bool, extra ...string) http.Header {
	out := http.Header{}
	for _, k := range append(forwardHeaders[:len(forwardHeaders):len(forwardHeaders)], extra...) {
		if v := in.Values(k); len(v) > 0 {
			out[k] = v
		}
	}
	for k, v := range in {
		if strings.HasPrefix(k, "X-Stainless-") {
			out[k] = v
		}
	}
	if v := in.Values("Anthropic-Beta"); len(v) > 0 && openNetwork {
		out["Anthropic-Beta"] = v
	}
	return out
}

// wireKind is the kind whose API a kind's requests speak (itself, for most).
func wireKind(kind string) string {
	if k, ok := kinds[kind]; ok && k.wire != "" {
		return k.wire
	}
	return kind
}

func kindOf(pv *store.Provider) providerKind {
	if k, ok := kinds[pv.Kind]; ok {
		return k
	}
	return kinds[KindCompatible]
}

// providerOf is a provider as the model client (and the request signing it shares) takes
// it; an unknown kind is an OpenAI-compatible endpoint's, as in kindOf.
func providerOf(pv *store.Provider) llm.Provider {
	kind := pv.Kind
	if _, ok := kinds[kind]; !ok {
		kind = KindCompatible
	}
	return llm.Provider{Kind: kind, BaseURL: pv.BaseURL, APIKey: pv.APIKey, Tier: pv.ServiceTier}
}

// NormalizeProvider checks a new provider's kind and fills in the vendor's URL.
func NormalizeProvider(kind, baseURL, key string) (string, string, error) {
	if kind == "" {
		kind = KindCompatible
	}
	k, ok := kinds[kind]
	if !ok {
		return "", "", fmt.Errorf("unknown provider kind %q", kind)
	}
	if kind == KindChatGPTPlan {
		return "", "", errors.New("a ChatGPT plan is connected by signing in, from Settings → Models in the desktop or Android app")
	}
	if kind == KindGrokPlan {
		return "", "", errors.New("a Grok plan is connected with its own form (POST /api/v1/grok-plan/connect), from Settings → Models in the desktop or Android app")
	}
	if baseURL == "" {
		baseURL = k.baseURL
	}
	if kind == KindOpenRouter && strings.TrimRight(baseURL, "/") != k.baseURL {
		// its key comes from a sign-in: it may only ever be sent to OpenRouter
		return "", "", fmt.Errorf("OpenRouter's address is fixed (%s)", k.baseURL)
	}
	if kind == KindClaudeSub && strings.TrimRight(baseURL, "/") != k.baseURL {
		// the token signs in as the user's Claude account: it may only ever be sent to Anthropic
		return "", "", fmt.Errorf("a Claude subscription's address is fixed (%s)", k.baseURL)
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", fmt.Errorf("an http(s) base URL is required, e.g. http://localhost:8000/v1")
	}
	if kind != KindCompatible && key == "" {
		return "", "", fmt.Errorf("an API key is required for %s", kind)
	}
	if err := notAClaudeToken(kind, key); err != nil {
		return "", "", err
	}
	if kind == KindClaudeSub {
		if err := CheckClaudeToken(key); err != nil {
			return "", "", err
		}
	}
	if kind != KindCompatible && !strings.HasSuffix(strings.TrimRight(u.Path, "/"), k.prefix) {
		return "", "", fmt.Errorf("a %s base URL ends in %s, like %s", kind, k.prefix, k.baseURL)
	}
	return kind, strings.TrimRight(baseURL, "/"), nil
}

// AtVendor is nil when a vendor provider is at its vendor's own address, the only place a
// new key may be sent to (a replaced key, an account's key). Self-hosted providers are the
// user's own servers: anything goes.
func AtVendor(pv *store.Provider) error {
	k, ok := kinds[pv.Kind]
	if !ok || pv.Kind == KindCompatible {
		return nil
	}
	if strings.TrimRight(pv.BaseURL, "/") != k.baseURL {
		return fmt.Errorf("%s isn't at %s's own address (%s), so its key can't be replaced; add it again instead", pv.Name, pv.Kind, k.baseURL)
	}
	return nil
}

// ---------- Switchboard's own calls ----------

// listModels lists the provider's models: a plan's with its sign-in.
func (e *Engine) listModels(ctx context.Context, pv *store.Provider) ([]string, map[string]store.Caps, error) {
	if pv.Kind == KindChatGPTPlan {
		return e.planModels(ctx, pv.ID)
	}
	if pv.Kind == KindGrokPlan {
		return grokModels(ctx, pv.APIKey)
	}
	return listModels(ctx, pv)
}

// listModels returns the provider's models with what the vendor says about them.
func listModels(ctx context.Context, pv *store.Provider) ([]string, map[string]store.Caps, error) {
	yes := true
	caps := map[string]store.Caps{}
	var names []string
	switch pv.Kind {
	case KindClaudeSub: // (Claude Code's own list: no call with the subscription's token)
		names, caps = claudeSubModels()
	case KindAnthropic:
		c := anthropicClient(pv)
		iter := c.Models.ListAutoPaging(ctx, anthropic.ModelListParams{})
		for iter.Next() {
			m := iter.Current()
			if m.Lifecycle == "retired" {
				continue
			}
			vision, thinking := m.Capabilities.ImageInput.Supported, m.Capabilities.Thinking.Supported
			names = append(names, m.ID)
			caps[m.ID] = store.Caps{Tools: &yes, Vision: &vision, Reason: &thinking, Context: int(m.MaxInputTokens), Label: cleanLabel(m.DisplayName, 80),
				Efforts: anthropicEfforts(m.Capabilities.Effort)} // (the list doesn't say the default: it differs by model)
		}
		if err := iter.Err(); err != nil {
			return nil, nil, err
		}
	case KindOpenRouter: // the whole catalog (RefreshModels keeps the enabled ones)
		cat, err := openRouterCatalog(ctx, pv, true)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range cat {
			names = append(names, m.ID)
			caps[m.ID] = m.caps()
		}
	case KindGoogle:
		b, err := providerRequest(ctx, pv, "GET", "/models?pageSize=1000", nil)
		if err != nil {
			return nil, nil, err
		}
		var r struct {
			Models []struct {
				Name    string   `json:"name"`
				Input   int      `json:"inputTokenLimit"`
				Methods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, nil, err
		}
		for _, m := range r.Models {
			id := strings.TrimPrefix(m.Name, "models/")
			if !strings.HasPrefix(id, "gemini") || !contains(m.Methods, "generateContent") {
				continue
			}
			names = append(names, id)
			caps[id] = store.Caps{Tools: &yes, Vision: &yes, Context: m.Input}
		}
	default: // OpenAI and compatible endpoints: GET /models
		b, err := providerRequest(ctx, pv, "GET", "/models", nil)
		if err != nil {
			return nil, nil, err
		}
		var r struct {
			Data []struct {
				ID          string `json:"id"`
				MaxModelLen int    `json:"max_model_len"`
				Context     int    `json:"context_length"`
			} `json:"data"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, nil, fmt.Errorf("endpoint did not return an OpenAI-style model list: %v", err)
		}
		for _, m := range r.Data {
			if pv.Kind == KindOpenAI && !openAIChatModel(m.ID) {
				continue
			}
			names = append(names, m.ID)
			caps[m.ID] = store.Caps{Context: max(m.MaxModelLen, m.Context)}
		}
	}
	return names, caps, nil
}

// anthropicEfforts are the effort levels a model's listing says it takes, low to high
// (empty, not nil: it said).
func anthropicEfforts(c anthropic.EffortCapability) []string {
	out := []string{}
	if !c.Supported {
		return out
	}
	for _, l := range []struct {
		name string
		ok   bool
	}{{"low", c.Low.Supported}, {"medium", c.Medium.Supported}, {"high", c.High.Supported}, {"xhigh", c.Xhigh.Supported}, {"max", c.Max.Supported}} {
		if l.ok {
			out = append(out, l.name)
		}
	}
	return out
}

// selfHostedEfforts are the levels a self-hosted model that reasons takes: OpenAI's
// reasoning_effort convention, which OpenAI-compatible servers read (vLLM takes only these).
// Its endpoint doesn't say which it takes, nor its default (left "": the server's).
var selfHostedEfforts = []string{"low", "medium", "high"}

// selfHostedCaps gives a self-hosted model that reasons the self-hosted effort levels when it
// has none yet; whether it changed anything.
func selfHostedCaps(c *store.Caps) bool {
	if c.Reason == nil || !*c.Reason || c.Efforts != nil {
		return false
	}
	c.Efforts = append([]string{}, selfHostedEfforts...)
	return true
}

// effortLevels are the reasoning effort levels Switchboard offers, low to high.
var effortLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// effortRange is a model's efforts for people and agents ("low–max"), "" when it has none.
func effortRange(c store.Caps) string {
	switch len(c.Efforts) {
	case 0:
		return ""
	case 1:
		return c.Efforts[0]
	}
	return c.Efforts[0] + "–" + c.Efforts[len(c.Efforts)-1]
}

// OpenAI's list includes embedding, audio, image, search and research models; keep the ones
// an agent can work with (fine-tuned ones included).
func openAIChatModel(id string) bool {
	for _, not := range []string{"embedding", "audio", "tts", "whisper", "image", "dall-e", "moderation",
		"realtime", "transcribe", "instruct", "search", "deep-research", "babbage", "davinci"} {
		if strings.Contains(id, not) {
			return false
		}
	}
	for _, p := range []string{"gpt-", "o1", "o3", "o4", "o5", "codex", "chatgpt-", "ft:"} {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// complete asks a model for a short answer (helper titles, model checks).
// complete asks a model for one answer, and returns its text and the tokens it cost.
func complete(ctx context.Context, pv *store.Provider, model, system, user string) (string, tokenUsage, error) {
	return completeWith(ctx, pv, model, "", system, user, 0)
}

// completeWith is complete at an effort the model takes ("" its default), with a budget of
// output tokens (0: the short one titles use).
func completeWith(ctx context.Context, pv *store.Provider, model, effort, system, user string, maxTokens int) (string, tokenUsage, error) {
	budget := func(short int) int {
		if maxTokens > 0 {
			return maxTokens
		}
		return short
	}
	switch pv.Kind {
	case KindClaudeSub, KindChatGPTPlan, KindGrokPlan:
		return "", tokenUsage{}, ownCallsRefused(pv.Kind)
	case KindAnthropic:
		c := llm.AnthropicClient(providerOf(pv), clientFor(ctx))
		msg, err := c.Messages.New(ctx, anthropic.MessageNewParams{
			Model:        model,
			MaxTokens:    int64(budget(1024)),
			System:       []anthropic.TextBlockParam{{Text: system}},
			Messages:     []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(user))},
			OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(effort)},
		})
		if err != nil {
			return "", tokenUsage{}, err
		}
		var out strings.Builder
		for _, b := range msg.Content {
			if t, ok := b.AsAny().(anthropic.TextBlock); ok {
				out.WriteString(t.Text)
			}
		}
		return out.String(), llm.AnthropicUsage(msg.Usage), nil
	case KindGoogle:
		b, err := providerRequest(ctx, pv, "POST", "/models/"+url.PathEscape(model)+":generateContent", map[string]any{
			"systemInstruction": map[string]any{"parts": []map[string]string{{"text": system}}},
			"contents":          []map[string]any{{"role": "user", "parts": []map[string]string{{"text": user}}}},
		})
		if err != nil {
			return "", tokenUsage{}, err
		}
		var r struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if json.Unmarshal(b, &r) != nil || len(r.Candidates) == 0 {
			return "", tokenUsage{}, fmt.Errorf("unexpected response")
		}
		var out strings.Builder
		for _, p := range r.Candidates[0].Content.Parts {
			out.WriteString(p.Text)
		}
		return out.String(), bodyUsage(b), nil
	case KindOpenAI: // the Responses API, which OpenCode uses for this kind too
		b, err := providerRequest(ctx, pv, "POST", "/responses", map[string]any{
			"model": model, "instructions": system, "input": user, "max_output_tokens": budget(1024),
		})
		if err != nil {
			return "", tokenUsage{}, err
		}
		var r struct {
			Output []struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if json.Unmarshal(b, &r) != nil {
			return "", tokenUsage{}, fmt.Errorf("unexpected response")
		}
		var out strings.Builder
		for _, o := range r.Output {
			for _, c := range o.Content {
				if c.Type == "output_text" {
					out.WriteString(c.Text)
				}
			}
		}
		return out.String(), bodyUsage(b), nil
	default: // self-hosted OpenAI-compatible servers, OpenRouter
		body := map[string]any{
			"model":      model,
			"max_tokens": budget(600), // local reasoning models think first
			"messages":   []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": user}},
		}
		if effort != "" && pv.Kind == KindOpenRouter {
			body["reasoning"] = map[string]string{"effort": effort}
		} else if effort != "" {
			body["reasoning_effort"] = effort
		}
		b, err := providerRequest(ctx, pv, "POST", "/chat/completions", body)
		if err != nil {
			return "", tokenUsage{}, err
		}
		var r struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(b, &r) != nil || len(r.Choices) == 0 {
			return "", tokenUsage{}, fmt.Errorf("unexpected response")
		}
		return r.Choices[0].Message.Content, bodyUsage(b), nil
	}
}

// bodyUsage reads the usage a vendor reported in a JSON response.
func bodyUsage(b []byte) tokenUsage {
	m := &meter{}
	m.parse(b)
	return m.raw
}

func anthropicClient(pv *store.Provider) anthropic.Client {
	return llm.AnthropicClient(providerOf(pv), httpClient)
}
