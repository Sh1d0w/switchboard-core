package api

import (
	"fmt"
	"testing"
)

func TestResyncRoute(t *testing.T) {
	h := newTestAPI(t)
	c, p := do(t, h, "POST", "/api/v1/projects", "", `{"name":"demo"}`)
	if c != 201 {
		t.Fatalf("%d %v", c, p)
	}
	path := "/api/v1/projects/" + p["id"].(string)
	if c, got := do(t, h, "GET", path, "", ""); c != 200 || fmt.Sprint(got["repo_mirrors"]) != "map[]" {
		t.Errorf("no agent needed a copy yet: %d %v", c, got["repo_mirrors"])
	}
	if c, _ := do(t, h, "POST", path+"/repos/nope/resync", "", ""); c < 400 || c >= 500 {
		t.Errorf("a repository it doesn't have: %d", c)
	}
	if c, _ := do(t, h, "POST", "/api/v1/projects/pj_none/repos/x/resync", "", ""); c != 404 {
		t.Errorf("no such project: %d", c)
	}
}
