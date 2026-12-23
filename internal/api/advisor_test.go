package api

import "testing"

// Apps before level 3: a project's advisor alone, "off" or "" for none, read back as "off"; and
// the server's default advisor, which reads as none and can't be set any more.
func TestAdvisorForOlderApps(t *testing.T) {
	h := newTestAPI(t)
	if code, out := do(t, h, "GET", "/api/v1/settings/advisor", "", ""); code != 200 || out["model"] != "" {
		t.Fatalf("default: %d %v", code, out)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/settings/advisor", "", `{"model":"nope/x"}`); code != 400 {
		t.Errorf("a default advisor was taken: %d", code)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/settings/advisor", "", `{"model":""}`); code != 200 {
		t.Errorf("none refused: %d", code)
	}
	code, p := do(t, h, "POST", "/api/v1/projects", "", `{"name":"demo"}`)
	if code != 201 {
		t.Fatalf("project: %d %v", code, p)
	}
	id := p["id"].(string)
	for v, want := range map[string]int{`"off"`: 200, `""`: 200, `"nope/x"`: 400} {
		code, out := do(t, h, "PATCH", "/api/v1/projects/"+id, "", `{"advisor":`+v+`}`)
		if code != want || code == 200 && out["advisor"] != "off" {
			t.Errorf("advisor %s: %d %v", v, code, out)
		}
	}
}
