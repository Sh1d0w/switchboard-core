package core

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Machine token rotation (protocol 6): a token's 90 days, hello says rotate_required before
// they're up, a route answers the rotation header in the 30-day grace while hello and the
// rotation itself still work, and past the grace only the Owner's rotate or re-enrol does.
// A rotation carries the id it started with (rotation_id): a retry — same id, even on the
// token the rotation replaced — gets the same token; any other id is refused while one is
// in flight; and a token that isn't due doesn't rotate on its own.
func TestMachineTokenRotation(t *testing.T) {
	dir := t.TempDir()
	e, _ := plane(t, dir)
	m, tok, err := e.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	age := func(d time.Duration) {
		t.Helper()
		db, err := sql.Open("sqlite", dir+"/switchboard.db")
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`UPDATE machines SET token_issued=? WHERE id=?`, time.Now().Add(-d).UnixMilli(), m.ID)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	// the rotation window is real time; age its clock so a later rotation isn't refused as
	// "a rotation is in flight" (the machine would have waited 10 minutes for real)
	windowPassed := func() {
		t.Helper()
		db, err := sql.Open("sqlite", dir+"/switchboard.db")
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`UPDATE machines SET token_pending_at=? WHERE id=?`, time.Now().Add(-11*time.Minute).UnixMilli(), m.ID)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(rec, req)
		return rec
	}
	helloBody := func() string {
		b, _ := json.Marshal(map[string]any{"info": map[string]any{"version": Version, "build": Build, "arch": runtime.GOARCH}, "boot": "b1"})
		return string(b)
	}
	hello := func(token string) *httptest.ResponseRecorder {
		return call("POST", "/machine/v1/hello", token, helloBody())
	}
	rotate := func(token, rotationID string) (string, int) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"rotation_id": rotationID, "boot": "b1"})
		rec := call("POST", "/machine/v1/token/rotate", token, string(body))
		var out struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Token, rec.Code
	}

	// a fresh machine: hello works and says nothing about rotating (its 90 days start here)
	rec := hello(tok)
	if rec.Code != 200 {
		t.Fatalf("hello: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		RotateRequired bool `json:"rotate_required"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.RotateRequired {
		t.Fatal("a fresh machine's hello says rotate_required")
	}

	// a token that isn't due doesn't rotate on its own (a theft signal: refused)
	if _, c := rotate(tok, "rot-early"); c != http.StatusForbidden {
		t.Fatalf("rotating a token that isn't due: %d, want 403", c)
	}
	// the rotation carries no id: refused
	rec = call("POST", "/machine/v1/token/rotate", tok, "{}")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rotating without a rotation id: %d, want 400", rec.Code)
	}

	// nearing expiry (within the week before): hello says rotate, and the rotation gives a
	// new token — a retry within the window gets the same one, and the old one works meanwhile
	age(84 * 24 * time.Hour)
	rec = hello(tok)
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || !out.RotateRequired {
		t.Fatalf("hello near expiry: %d %s", rec.Code, rec.Body)
	}
	t1, c := rotate(tok, "rot-a")
	if c != 200 || !strings.HasPrefix(t1, "sbm_") || t1 == tok {
		t.Fatalf("rotate: %d %q", c, t1)
	}
	// the retry of the answer that was lost: the machine still carries the replaced token
	// (it never saw the new one) and asks again with the id it started with
	if t2, c := rotate(tok, "rot-a"); c != 200 || t2 != t1 {
		t.Fatalf("a retry within the window got a different token: %d %q", c, t2)
	}
	// the replaced token inside its window: hello says rotate (the machine missed the new one)
	rec = hello(tok)
	if rec.Code != 200 {
		t.Fatalf("the replaced token stopped working inside its window: %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.RotateRequired {
		t.Fatal("hello on a replaced token doesn't say rotate_required")
	}
	// a thief holding the replaced one can't follow the machine's rotations: a different id
	// while one is in flight is refused
	if _, c := rotate(tok, "rot-thief"); c != http.StatusConflict {
		t.Fatalf("rotating with another id while one is in flight: %d, want 409", c)
	}
	if rec := hello(t1); rec.Code != 200 {
		t.Fatalf("the new token: %d", rec.Code)
	}

	// in the grace (90–120 days): hello and the rotation still work, every other route
	// answers the rotation header
	windowPassed() // the machine would have waited the window out for real
	age(91 * 24 * time.Hour)
	rec = hello(t1)
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || !out.RotateRequired {
		t.Fatalf("hello in the grace: %d %s", rec.Code, rec.Body)
	}
	rec = call("POST", "/machine/v1/resources", t1, "{}")
	if rec.Code != 403 || rec.Header().Get(MachineRotateHeader) != "1" {
		t.Fatalf("a route in the grace: %d (header %q)", rec.Code, rec.Header().Get(MachineRotateHeader))
	}
	graceTok, c := rotate(t1, "rot-b")
	if c != 200 || graceTok == "" {
		t.Fatalf("the rotation in the grace: %d", c)
	}
	if rec := hello(graceTok); rec.Code != 200 {
		t.Fatalf("the token rotated out of the grace: %d", rec.Code)
	}

	// past the grace (120 days): nothing works, not even the rotation — the Owner's rotate
	// (or re-enrol) is the way back. An Owner's rotation ends the old token at once: the
	// machine has to pick the new one up.
	age(121 * 24 * time.Hour)
	owned, rerr := e.RotateMachineToken(m.ID, false, "")
	if rerr != nil || !strings.HasPrefix(owned, "sbm_") {
		t.Fatalf("the Owner's rotate: %v", rerr)
	}
	rec = hello(graceTok)
	if rec.Code != 401 {
		t.Fatalf("a token past the grace, after the Owner's rotate: %d %s", rec.Code, rec.Body)
	}
	if _, c := rotate(graceTok, "rot-c"); c != 401 {
		t.Fatalf("the rotation past the grace: %d", c)
	}
	if rec := hello(owned); rec.Code != 200 {
		t.Fatalf("the Owner's token: %d", rec.Code)
	}

	// "this machine" enrols without a token: it gets none
	if _, err := e.RotateMachineToken(store.LocalMachine, false, ""); err == nil {
		t.Fatal("this machine was given a token")
	}
}

// The token format every side checks strictly: sbm_ + 64 hex, and a rotation id's shape.
func TestMachineTokenShape(t *testing.T) {
	if !ValidMachineToken("sbm_" + strings.Repeat("a", 64)) {
		t.Fatal("a well-formed token was refused")
	}
	for _, bad := range []string{
		"", "sbm_", "sbm_short", "sbm_" + strings.Repeat("a", 63), "sbm_" + strings.Repeat("a", 65),
		"sbm_" + strings.Repeat("g", 64), "sbm_" + strings.Repeat("A", 64),
		"sbd_" + strings.Repeat("a", 64), "sbm_" + strings.Repeat("a", 63) + "\n",
	} {
		if ValidMachineToken(bad) {
			t.Errorf("%q passed the shape check", bad)
		}
	}
	if !validRotationID("abc-123_XYZ") || validRotationID("") || validRotationID(strings.Repeat("x", 65)) || validRotationID("has space") {
		t.Error("the rotation id's shape check is wrong")
	}
}
