package api

import (
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

func init() { core.NoClaudeDownload = true } // (no test downloads Claude Code: WarmClaude)

// A Claude subscription is added with the token `claude setup-token` prints, at Anthropic's
// address only; it lists the pinned Claude Code's models and when the token runs out. A
// replaced token must be one too, and its models can be the advisor (as a guest agent).
func TestClaudeSubscriptionProvider(t *testing.T) {
	h := newTestAPI(t)
	for name, body := range map[string]string{
		"an API key":      `{"name":"Claude","kind":"claude-subscription","api_key":"sk-ant-api03-x"}`,
		"no token":        `{"name":"Claude","kind":"claude-subscription"}`,
		"another address": `{"name":"Claude","kind":"claude-subscription","base_url":"https://proxy.example/v1","api_key":"sk-ant-oat01-x"}`,
	} {
		if code, out := do(t, h, "POST", "/api/v1/providers", "", body); code != 400 {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	code, out := do(t, h, "POST", "/api/v1/providers", "", `{"name":"Claude","kind":"claude-subscription","api_key":" sk-ant-oat01-tok "}`)
	if code != 201 {
		t.Fatalf("add: %d %v", code, out)
	}
	p := out["provider"].(map[string]any)
	id := p["id"].(string)
	if p["base_url"] != "https://api.anthropic.com/v1" || p["has_key"] != true || p["expires"].(float64) <= p["key_set"].(float64) || out["warning"] != nil {
		t.Errorf("provider: %v (%v)", p, out["warning"])
	}
	var model string
	for _, m := range out["models"].([]any) {
		if mid := m.(map[string]any)["id"].(string); strings.HasSuffix(mid, "/claude-sonnet-5-5") {
			model = mid
		}
	}
	if model == "" {
		t.Fatalf("models: %v", out["models"])
	}
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+id, "", `{"api_key":"sk-ant-api03-key"}`); code != 400 {
		t.Errorf("an API key as the new token: %d %v", code, out)
	}
	if code, out := do(t, h, "PATCH", "/api/v1/providers/"+id, "", `{"api_key":"sk-ant-oat01-new"}`); code != 200 {
		t.Errorf("a new token: %d %v", code, out)
	}
	if code, out := do(t, h, "PUT", "/api/v1/settings/advisor", "", `{"model":"`+model+`"}`); code != 200 { // (it advises as a guest agent)
		t.Errorf("the server's advisor: %d %v", code, out)
	}
	_, pr := do(t, h, "POST", "/api/v1/projects", "", `{"name":"demo"}`)
	if code, out := do(t, h, "PATCH", "/api/v1/projects/"+pr["id"].(string), "", `{"advisor":"`+model+`"}`); code != 200 {
		t.Errorf("a project's advisor: %d %v", code, out)
	}
}
