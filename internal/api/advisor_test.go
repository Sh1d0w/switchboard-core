package api

import "testing"

// The server's default advisor and a project's choice: a model id, "off", or "" (the
// server's); unknown models are refused.
func TestAdvisorSettings(t *testing.T) {
	h := newTestAPI(t)
	if code, out := do(t, h, "GET", "/api/v1/settings/advisor", "", ""); code != 200 || out["model"] != "" {
		t.Fatalf("default: %d %v", code, out)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/settings/advisor", "", `{"model":"nope/x"}`); code != 400 {
		t.Errorf("unknown model: %d", code)
	}
	code, p := do(t, h, "POST", "/api/v1/projects", "", `{"name":"demo"}`)
	if code != 201 {
		t.Fatalf("project: %d %v", code, p)
	}
	id := p["id"].(string)
	for v, want := range map[string]int{`"off"`: 200, `""`: 200, `"nope/x"`: 400} {
		if code, out := do(t, h, "PATCH", "/api/v1/projects/"+id, "", `{"advisor":`+v+`}`); code != want {
			t.Errorf("advisor %s: %d %v", v, code, out)
		}
	}
	do(t, h, "PATCH", "/api/v1/projects/"+id, "", `{"advisor":"off"}`)
	if _, out := do(t, h, "GET", "/api/v1/projects/"+id, "", ""); out["project"].(map[string]any)["advisor"] != "off" {
		t.Errorf("not saved: %v", out["project"])
	}
}
