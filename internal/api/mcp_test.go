package api

import (
	"strings"
	"testing"
)

// The connected-tools routes: the catalog, address checks at save, and empty lists.
func TestMcpRoutes(t *testing.T) {
	h := newTestAPI(t)
	code, out := do(t, h, "GET", "/api/v1/mcp/catalog", "", "")
	if code != 200 || out["callback_port"].(float64) != 33418 || len(out["presets"].([]any)) < 3 {
		t.Fatalf("catalog: %d %v", code, out)
	}
	for _, u := range []string{"http://mcp.example.com/mcp", "https://10.1.2.3/mcp", "https://127.0.0.1/mcp", "https://localhost/mcp"} {
		code, out = do(t, h, "POST", "/api/v1/mcp/servers", "", `{"name":"x","url":"`+u+`","auth":"none"}`)
		if code != 400 {
			t.Errorf("%s: %d %v", u, code, out)
		}
	}
	code, out = do(t, h, "POST", "/api/v1/mcp/servers", "", `{"name":"x","url":"https://127.0.0.1/mcp","auth":"none"}`)
	if msg, _ := out["error"].(string); code != 400 || !strings.Contains(msg, "isn't public") {
		t.Errorf("message: %d %v", code, out)
	}
	if code, _ := do(t, h, "POST", "/api/v1/mcp/auth/complete", "", `{}`); code != 400 {
		t.Errorf("complete without state: %d", code)
	}
	if code, out := do(t, h, "POST", "/api/v1/mcp/auth/complete", "", `{"state":"nope","code":"c"}`); code != 400 || !strings.Contains(out["error"].(string), "expired") {
		t.Errorf("unknown state: %d %v", code, out)
	}
	if code, _ := do(t, h, "GET", "/api/v1/projects/pj_none/mcp", "", ""); code != 404 {
		t.Errorf("unknown project: %d", code)
	}
}
