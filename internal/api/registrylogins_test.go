package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// A project's registry logins: set (the host kept as the image cache names registries),
// listed with their usernames and never their passwords (also in GET /projects/{id}, apart
// from the other secrets), removed; never through the routes of the other secrets.
func TestRegistryLoginsAPI(t *testing.T) {
	h := newTestAPI(t)
	code, p := do(t, h, "POST", "/api/v1/projects", "", `{"name":"reg"}`)
	if code != 201 {
		t.Fatalf("project: %d %v", code, p)
	}
	id, _ := p["id"].(string)
	base := "/api/v1/projects/" + id + "/registry-logins"
	const pw = "registry-pw-for-tests"
	code, out := do(t, h, "PUT", base+"/Index.Docker.IO", "", `{"username":"me","password":"`+pw+`"}`)
	if code != 200 || out["host"] != "docker.io" || out["username"] != "me" || out["password"] != nil {
		t.Fatalf("set: %d %v", code, out)
	}
	if code, out := do(t, h, "PUT", base+"/gcr.io:443", "", `{"username":" _json_key\n","password":"{\"type\":\"service_account\"}"}`); code != 200 || out["host"] != "gcr.io" || out["username"] != "_json_key" {
		t.Fatalf("set a key: %d %v", code, out)
	}
	for body, why := range map[string]string{`{"username":"me"}`: "no password", `{"password":"x"}`: "no username",
		`{"username":"a:b","password":"x"}`: "a colon in the username", `{"username":"a\nb","password":"x"}`: "a line break in the username",
		`{"username":"a\u0000b","password":"x"}`: "a control character in the username", `{"username":"   ","password":"x"}`: "a blank username"} {
		if code, _ := do(t, h, "PUT", base+"/ghcr.io", "", body); code != 400 {
			t.Errorf("%s: %d", why, code)
		}
	}
	if code, _ := do(t, h, "PUT", base+"/bad%20host", "", `{"username":"u","password":"p"}`); code != 400 {
		t.Errorf("a bad host: %d", code)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/projects/nope/registry-logins/gcr.io", "", `{"username":"u","password":"p"}`); code != 404 {
		t.Errorf("no such project: %d", code)
	}
	get := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	list := get(base)
	var ls []map[string]any
	if err := json.Unmarshal([]byte(list), &ls); err != nil || len(ls) != 2 || ls[0]["host"] != "docker.io" || ls[1]["host"] != "gcr.io" || ls[1]["username"] != "_json_key" {
		t.Fatalf("list: %v %s", err, list)
	}
	proj := get("/api/v1/projects/" + id)
	if strings.Contains(list+proj, pw) || strings.Contains(list+proj, "service_account") || strings.Contains(list+proj, "password") {
		t.Fatalf("a password is shown: %s %s", list, proj)
	}
	var shown struct {
		Secrets        []map[string]any `json:"secrets"`
		RegistryLogins []map[string]any `json:"registry_logins"`
	}
	if err := json.Unmarshal([]byte(proj), &shown); err != nil || len(shown.Secrets) != 0 || len(shown.RegistryLogins) != 2 {
		t.Fatalf("GET /projects/{id}: %v %s", err, proj)
	}
	// the other secrets' routes don't touch them
	if code, _ := do(t, h, "DELETE", "/api/v1/projects/"+id+"/secrets/registry:docker.io", "", ""); code != 400 {
		t.Errorf("removed through the secrets' route: %d", code)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/projects/"+id+"/secrets/registry:docker.io", "", `{"value":"x","scope":"registry"}`); code != 400 {
		t.Errorf("set through the secrets' route: %d", code)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/projects/"+id+"/secrets/TOKEN", "", `{"value":"x","scope":"registry"}`); code != 400 {
		t.Errorf("the registry scope through the secrets' route: %d", code)
	}
	if code, _ := do(t, h, "DELETE", base+"/registry-1.docker.io", "", ""); code != 200 {
		t.Fatalf("remove: %d", code)
	}
	if list := get(base); !strings.Contains(list, "gcr.io") || strings.Contains(list, "docker.io") {
		t.Fatalf("after the removal: %s", list)
	}
}
