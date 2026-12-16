package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The Owner's machine rotate: a new token, shown once, and the machine's old token stops
// working at once (the machine has to pick the new one up). "This machine" has no token to
// rotate.
func TestOwnerRotatesMachineToken(t *testing.T) {
	e, h := newTestAPIEngine(t)
	if err := e.Store().CreateProject(&store.Project{Name: "p"}); err != nil {
		t.Fatal(err) // a machine the pool doesn't know is 401, not the new plane's 503
	}
	code, body := do(t, h, "POST", "/api/v1/machines", "", `{"name":"box","capacity":4}`)
	if code != 201 {
		t.Fatalf("create: %d %v", code, body)
	}
	m, _ := body["machine"].(map[string]any)
	id, _ := m["id"].(string)
	oldTok, _ := body["token"].(string)
	if id == "" || !strings.HasPrefix(oldTok, "sbm_") {
		t.Fatalf("created: %+v", body)
	}

	code, body = do(t, h, "POST", "/api/v1/machines/"+id+"/rotate", "", `{}`)
	if code != 200 {
		t.Fatalf("rotate: %d %v", code, body)
	}
	newTok, _ := body["token"].(string)
	if newTok == "" || newTok == oldTok {
		t.Fatalf("rotated: %+v", body)
	}
	// the machine's old token is dead: the machine API refuses it
	req := httptest.NewRequest("POST", "/machine/v1/hello", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+oldTok)
	rec := httptest.NewRecorder()
	e.MachineAPI().ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("the replaced token: %d", rec.Code)
	}

	// "this machine" has no token to rotate
	code, _ = do(t, h, "POST", "/api/v1/machines/local/rotate", "", `{}`)
	if code < 400 {
		t.Fatalf("rotating this machine: %d", code)
	}
}
