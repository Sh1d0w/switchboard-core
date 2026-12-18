package llm

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// The provider kinds: how a provider's API is spoken to. Anything else is spoken to as an
// OpenAI-compatible endpoint.
const (
	KindCompatible = "openai-compatible"
	KindAnthropic  = "anthropic"
	KindOpenAI     = "openai"
	KindGoogle     = "google"
	KindOpenRouter = "openrouter"
)

// Provider is where a model's requests go and how they are signed.
type Provider struct {
	Kind    string
	BaseURL string // with the API's version path, e.g. https://api.anthropic.com/v1
	APIKey  string // "" sends none (a self-hosted endpoint without one)
	// Header holds more headers for every request. The key and Switchboard's attribution are
	// set over them.
	Header http.Header
	// Tier is OpenRouter's service tier ("" none: the workspace's default). Other kinds have none.
	Tier string
}

// SetHeaders signs a request to a provider of the kind: Switchboard's attribution, then the
// key (none when key is ""). The gateway, Switchboard's own calls and the model client all
// sign their requests here.
func SetHeaders(h http.Header, kind, key string) {
	if kind == KindOpenRouter {
		openRouterHeaders(h)
	}
	if key == "" {
		return
	}
	switch kind {
	case KindAnthropic:
		h.Set("x-api-key", key)
	case KindGoogle:
		h.Set("x-goog-api-key", key)
	default:
		h.Set("Authorization", "Bearer "+key)
	}
}

// openRouterHeaders name the app to OpenRouter: a generic title only, never anything about
// the user or their machine. No HTTP-Referer: Switchboard has no public site, and a
// referer would create a public app page in OpenRouter's rankings.
func openRouterHeaders(h http.Header) {
	h.Set("X-OpenRouter-Title", "Switchboard")
	h.Set("X-Title", "Switchboard") // the older spelling
}

// NewRequest is a request to the provider's API (path: after its base URL) with a JSON body
// (nil: none), signed.
func NewRequest(ctx context.Context, p Provider, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	for k, v := range p.Header {
		req.Header[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
	}
	req.Header.Set("Content-Type", "application/json")
	SetHeaders(req.Header, p.Kind, p.APIKey)
	return req, nil
}

// NoRedirect is an http.Client's CheckRedirect for provider requests: a redirect isn't
// followed, because the next host would get the provider's key. The 3xx answer is returned
// as it is.
func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// AnthropicClient is the Anthropic SDK's client for a provider of kind anthropic, sending
// through hc (an *http.Client that refuses redirects, or the model client's own sender).
// Only the provider's own key, URL and headers: nothing from the daemon's environment.
func AnthropicClient(p Provider, hc option.HTTPClient, opts ...option.RequestOption) anthropic.Client {
	all := []option.RequestOption{option.WithoutEnvironmentDefaults(), option.WithAPIKey(p.APIKey),
		option.WithBaseURL(strings.TrimSuffix(p.BaseURL, "/v1") + "/"), option.WithHTTPClient(hc), option.WithMaxRetries(1)}
	for k, v := range p.Header {
		for _, x := range v {
			all = append(all, option.WithHeaderAdd(k, x))
		}
	}
	return anthropic.NewClient(append(all, opts...)...)
}
