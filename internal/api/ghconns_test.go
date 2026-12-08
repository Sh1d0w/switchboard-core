package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// Named GitHub App setups: old clients (no body) get a default, names are unique, renames
// are checked.
func TestGitHubConnectionRoutes(t *testing.T) {
	h := newTestAPI(t)
	code, out := do(t, h, "POST", "/api/v1/connections/github", "", "")
	if code != 200 || !strings.Contains(out["url"].(string), "/connect/github/start?state=") {
		t.Fatalf("no body: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", "/api/v1/connections/github", "", `{"name":"Work"}`); code != 200 {
		t.Fatalf("named: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", "/api/v1/connections/github", "", `{"name":"`+strings.Repeat("x", 61)+`"}`); code != http.StatusBadRequest {
		t.Fatalf("too long: %d %v", code, out)
	}
	if code, out = do(t, h, "POST", "/api/v1/connections/github/token", "", `{"name":"","token":"x"}`); code != http.StatusBadRequest {
		t.Fatalf("token without name: %d %v", code, out)
	}
	if code, out = do(t, h, "PATCH", "/api/v1/connections/cn_nope", "", `{"name":"A"}`); code != http.StatusNotFound {
		t.Fatalf("rename missing: %d %v", code, out)
	}
}

func TestGitHubTokenRouteAndPatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer good", "Bearer good2":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		default:
			w.WriteHeader(401)
		}
	}))
	defer srv.Close()
	defer core.SetGitHubAPIForTest(srv.URL)()
	h := newTestAPI(t)
	if code, out := do(t, h, "POST", "/api/v1/connections/github/token", "", `{"name":"W","token":"bad"}`); code != 400 {
		t.Fatalf("401 path: %d %v", code, out)
	}
	code, out := do(t, h, "POST", "/api/v1/connections/github/token", "", `{"name":"W","token":"good"}`)
	if code != 201 || out["auth"] != "pat" || out["ready"] != true || out["name"] != "W" {
		t.Fatalf("201 body: %d %v", code, out)
	}
	id := out["id"].(string)
	if code, out = do(t, h, "POST", "/api/v1/connections/github/token", "", `{"name":"w","token":"good"}`); code != http.StatusConflict {
		t.Fatalf("taken -> 409: %d %v", code, out)
	}
	if code, out = do(t, h, "PATCH", "/api/v1/connections/"+id, "", `{"name":"Work","token":"good2"}`); code != 200 || out["name"] != "Work" || out["auth"] != "pat" {
		t.Fatalf("patch: %d %v", code, out)
	}
	if code, out = do(t, h, "PATCH", "/api/v1/connections/"+id, "", `{"token":"bad"}`); code != 400 {
		t.Fatalf("bad replace: %d %v", code, out)
	}
	if code, out = do(t, h, "PATCH", "/api/v1/connections/"+id, "", `{}`); code != 400 {
		t.Fatalf("empty patch: %d %v", code, out)
	}
}
