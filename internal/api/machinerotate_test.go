package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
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

// Review finding 26: a machine offline across its token's 90 days comes back outdated (the
// control plane was updated meanwhile). Its hello answers 409 before it could say rotate, so
// its agent updates first: the binary and its signature must be served on a token in its
// rotate-only grace (and on a replaced one), or the machine can neither update nor rotate and
// dies at 120 days. Then its new build's hello says rotate, and the rotation works: it ends up
// updated and rotated.
func TestOutdatedMachineInGraceUpdatesAndRotates(t *testing.T) {
	e, h := newTestAPIEngine(t)
	if err := e.Store().CreateProject(&store.Project{Name: "p"}); err != nil {
		t.Fatal(err)
	}
	m, tok, err := e.CreateMachine("box", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(e.DataDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE machines SET token_issued=? WHERE id=?`, time.Now().Add(-(core.MachineTokenLife + 24*time.Hour)).UnixMilli(), m.ID); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, token, body string, hdr ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	hello := func(token, version string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]any{"info": map[string]any{"version": version, "build": core.Build, "arch": runtime.GOARCH}, "boot": "b1"})
		return call("POST", "/machine/v1/hello", token, string(b))
	}
	// outdated and in the grace: 409 (and a newer agent reads the rotate header on it)
	if rec := hello(tok, "not-"+core.Version); rec.Code != http.StatusConflict || rec.Header().Get(core.MachineRotateHeader) != "1" {
		t.Fatalf("the outdated hello in the grace: %d (header %q)", rec.Code, rec.Header().Get(core.MachineRotateHeader))
	}
	// an older agent updates first: the signature and the binary are served on that token
	binaryOK := func(token string) {
		t.Helper()
		if rec := call("GET", "/machine/v1/binary.sig", token, ""); rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
			t.Fatalf("the signature on a token in its grace: %d %s", rec.Code, rec.Body)
		}
		// (one byte of it: the binary is this test's own program)
		if rec := call("GET", "/machine/v1/binary", token, "", "Range", "bytes=0-0"); rec.Code != http.StatusPartialContent && rec.Code != http.StatusOK {
			t.Fatalf("the binary on a token in its grace: %d %s", rec.Code, rec.Body)
		}
	}
	binaryOK(tok)
	// its new build's hello: rotate_required, and the rotation goes through
	rec := hello(tok, core.Version)
	var out struct {
		RotateRequired bool `json:"rotate_required"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || !out.RotateRequired {
		t.Fatalf("the updated machine's hello: %d %s", rec.Code, rec.Body)
	}
	rec = call("POST", "/machine/v1/token/rotate", tok, `{"rotation_id":"rot-update"}`)
	var rot struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rot)
	if rec.Code != 200 || !core.ValidMachineToken(rot.Token) {
		t.Fatalf("the rotation: %d %s", rec.Code, rec.Body)
	}
	// the replaced token, inside its window, still fetches the binary (a machine that missed
	// the rotation's answer may be mid-update) …
	binaryOK(tok)
	// … and the new one is the machine's: updated and rotated
	rec = hello(rot.Token, core.Version)
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out.RotateRequired {
		t.Fatalf("the rotated machine's hello: %d %s", rec.Code, rec.Body)
	}
	// every other route still refuses a token in its grace
	if _, err := db.Exec(`UPDATE machines SET token_issued=? WHERE id=?`, time.Now().Add(-(core.MachineTokenLife + 24*time.Hour)).UnixMilli(), m.ID); err != nil {
		t.Fatal(err)
	}
	if rec := call("POST", "/machine/v1/resources", rot.Token, "{}"); rec.Code != http.StatusForbidden || rec.Header().Get(core.MachineRotateHeader) != "1" {
		t.Fatalf("another route in the grace: %d (header %q)", rec.Code, rec.Header().Get(core.MachineRotateHeader))
	}
}

// Review finding 24: the binary is read under the request's context, so an Owner's rotation
// (which cancels the requests open on the old token) ends a download mid-way.
func TestCtxReadSeekerStopsAtCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := ctxReadSeeker{ctx, bytes.NewReader([]byte("abcdef"))}
	b := make([]byte, 2)
	if n, err := r.Read(b); n != 2 || err != nil {
		t.Fatalf("a read before the cancel: %d %v", n, err)
	}
	if off, err := r.Seek(0, io.SeekStart); off != 0 || err != nil {
		t.Fatalf("seek: %d %v", off, err)
	}
	cancel()
	if _, err := r.Read(b); err == nil {
		t.Fatal("a read after the cancel went on")
	}
}
