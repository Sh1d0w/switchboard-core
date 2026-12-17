package api

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The contract decisions D1–D6 (docs/site/reference/client-contract.md) and the review's
// auth findings, each pinned here.

func sha(b string) string { s := sha256.Sum256([]byte(b)); return hex.EncodeToString(s[:]) }

// doReq sends one request through the API (token "" sends none) and decodes a JSON answer.
func doReq(t *testing.T, h http.Handler, method, target, token, body string, header map[string]string) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// secretToken issues a confirm token with the bootstrap secret for one request.
func secretToken(t *testing.T, h http.Handler, secret, method, path, body string) string {
	t.Helper()
	code, out := doReq(t, h, "POST", "/api/v1/auth/confirm", "",
		fmt.Sprintf(`{"purpose":"test","method":%q,"path":%q,"body_sha256":%q,"secret":%q}`, method, path, sha(body), secret), nil)
	if code != 201 {
		t.Fatalf("confirm issue (%s %s): %d %v", method, path, code, out)
	}
	return out["token"].(string)
}

// deviceIDOf finds a device's id by its token (through /whoami: D4).
func deviceIDOf(t *testing.T, h http.Handler, token string) string {
	t.Helper()
	code, out := doReq(t, h, "GET", "/api/v1/whoami", token, "", nil)
	if code != 200 {
		t.Fatalf("whoami: %d", code)
	}
	sec, _ := out["security"].(map[string]any)
	dev, _ := sec["device"].(map[string]any)
	id, _ := dev["id"].(string)
	if id == "" {
		t.Fatalf("whoami names no device for a paired token: %v", sec)
	}
	return id
}

// D1: the target is bound as it came on the wire. A %3F in a path is not a query, a %2F is not
// a second segment, and a raw '#' in the query is part of the query (the handler reads it).
func TestConfirmTargetIsTheWireForm(t *testing.T) {
	for _, c := range []struct{ target, want string }{
		{"/api/v1/machines/m1%3Fforce=1", "/api/v1/machines/m1%3Fforce=1"},
		{"/api/v1/projects/p%2Fsecrets", "/api/v1/projects/p%2Fsecrets"},
		{"/api/v1/machines/m1?#&force=1", "/api/v1/machines/m1?%23=&force=1"},
		{"/api/v1/machines/m1?force=1", "/api/v1/machines/m1?force=1"},
	} {
		r := httptest.NewRequest("DELETE", c.target, nil)
		if got := confirmTarget(r); got != c.want {
			t.Errorf("confirmTarget(%s) = %q, want %q", c.target, got, c.want)
		}
		if got := CanonicalTarget(c.target); got != c.want {
			t.Errorf("CanonicalTarget(%s) = %q, want %q (the client's form must be the server's)", c.target, got, c.want)
		}
	}
	// a byte a path can't carry as it is (sent raw all the same) is bound escaped: the form an
	// HTTP library puts on the wire, and what the contract tells clients to compute
	if got := confirmTarget(httptest.NewRequest("DELETE", "/api/v1/machines/m\u00e9", nil)); got != "/api/v1/machines/m%C3%A9" {
		t.Errorf("confirmTarget of a raw non-ASCII path = %q, want /api/v1/machines/m%%C3%%A9", got)
	}
	// end to end: an approval for the bare path doesn't run the request whose query carries a
	// raw '#' ahead of force=1 — the handler would read force=1
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	tok := secretToken(t, h, secret, "DELETE", "/api/v1/machines/m1", "")
	code, out := doReq(t, h, "DELETE", "/api/v1/machines/m1?#&force=1", owner, "", map[string]string{"X-Switchboard-Confirm": tok})
	if code != http.StatusConflict || out["error"] != "this confirmation is bound to another request" {
		t.Errorf("bare-path approval on ?#&force=1: %d %v, want 409 bound to another request", code, out)
	}
}

// D2: signing out is revoking yourself — no confirmation, any paired device — except for the
// last Owner, which keeps its token (409 last_owner). Revoking another device stays the
// Owner's, and revoking another Owner needs a confirmation (D3).
func TestSignOutIsSelfRevoke(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	ownerID := deviceIDOf(t, h, owner)
	// the last Owner can't sign out: 409 last_owner, and its token keeps working
	code, out := doReq(t, h, "POST", "/api/v1/auth/devices/"+ownerID+"/revoke", owner, "", nil)
	if code != http.StatusConflict || out["error"] != "last_owner" {
		t.Errorf("last Owner signing out: %d %v, want 409 last_owner", code, out)
	}
	if code, _ := doReq(t, h, "GET", "/api/v1/projects", owner, "", nil); code != 200 {
		t.Errorf("the last Owner's token after the refused sign-out: %d, want 200", code)
	}
	// a Device-scope phone signs itself out (the route is device scope now)
	phone := pairDevice(t, e, h, owner, "device", secret)
	phone2 := pairDevice(t, e, h, owner, "device", secret)
	phoneID := deviceIDOf(t, h, phone)
	// … but can't revoke another device
	if code, _ := doReq(t, h, "POST", "/api/v1/auth/devices/"+deviceIDOf(t, h, phone2)+"/revoke", phone, "", nil); code != http.StatusForbidden {
		t.Errorf("a Device revoking another device: %d, want 403", code)
	}
	if code, out := doReq(t, h, "POST", "/api/v1/auth/devices/"+phoneID+"/revoke", phone, "", nil); code != 200 {
		t.Fatalf("phone signing out: %d %v", code, out)
	}
	if code, out := doReq(t, h, "GET", "/api/v1/projects", phone, "", nil); code != http.StatusUnauthorized || out["error"] != "device_revoked" {
		t.Errorf("the signed-out token: %d %v, want 401 device_revoked", code, out)
	}
	// a second Owner signs itself out with no confirmation
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	if code, out := doReq(t, h, "POST", "/api/v1/auth/devices/"+deviceIDOf(t, h, owner2)+"/revoke", owner2, "", nil); code != 200 {
		t.Errorf("a second Owner signing out: %d %v, want 200", code, out)
	}
	// revoking another Owner without a confirmation: 409 confirm_required
	owner3 := pairDevice(t, e, h, owner, "owner", secret)
	o3 := deviceIDOf(t, h, owner3)
	if code, out := doReq(t, h, "POST", "/api/v1/auth/devices/"+o3+"/revoke", owner, "", nil); code != http.StatusConflict || out["error"] != "confirm_required" {
		t.Errorf("revoking another Owner, no confirmation: %d %v, want 409 confirm_required", code, out)
	}
}

// D3: demoting another Owner, or taking its approve capability, needs a confirmation like
// revoking it does — one stolen Owner token can't strip the other Owners. A device lowering
// itself needs none, except that the last Owner can't lose its scope (409 last_owner).
// Gaining approve is a plain Owner action (it confirms nothing), on PATCH as on a code.
func TestDemotingAnotherOwnerNeedsConfirm(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner1 := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner1, "owner", secret)
	o1 := deviceIDOf(t, h, owner1)
	o2 := deviceIDOf(t, h, owner2)
	for _, body := range []string{`{"scope":"device"}`, `{"caps":[]}`} {
		code, out := doReq(t, h, "PATCH", "/api/v1/auth/devices/"+o1, owner2, body, nil)
		if code != http.StatusConflict || out["error"] != "confirm_required" {
			t.Errorf("PATCH another Owner %s, no confirmation: %d %v, want 409 confirm_required", body, code, out)
		}
	}
	if d, _ := e.Store().AuthDevice(o1); !d.IsOwner() || !d.CanApprove() {
		t.Fatalf("a refused demotion changed the device: %+v", d)
	}
	// with a confirmation (the bootstrap secret's) it goes through
	body := `{"scope":"device"}`
	tok := secretToken(t, h, secret, "PATCH", "/api/v1/auth/devices/"+o1, body)
	if code, out := doReq(t, h, "PATCH", "/api/v1/auth/devices/"+o1, owner2, body, map[string]string{"X-Switchboard-Confirm": tok}); code != 200 {
		t.Fatalf("confirmed demotion: %d %v", code, out)
	}
	// owner2 is the last Owner now: it can't demote itself
	if code, out := doReq(t, h, "PATCH", "/api/v1/auth/devices/"+o2, owner2, body, nil); code != http.StatusConflict || out["error"] != "last_owner" {
		t.Errorf("last Owner demoting itself: %d %v, want 409 last_owner", code, out)
	}
	// gaining approve: a plain Owner action (a Device-scope phone without it)
	code, out := doReq(t, h, "POST", "/api/v1/auth/pair/code", owner2, `{"scope":"device","caps":[]}`, nil)
	if code != 201 {
		t.Fatalf("pair code: %d %v", code, out)
	}
	code, out = doReq(t, h, "POST", "/api/v1/auth/pair", "", `{"code":"`+out["code"].(string)+`","name":"plain","kind":"test"}`, nil)
	if code != 201 {
		t.Fatalf("pair: %d %v", code, out)
	}
	plainID := out["device"].(map[string]any)["id"].(string)
	if code, out := doReq(t, h, "PATCH", "/api/v1/auth/devices/"+plainID, owner2, `{"caps":["approve"]}`, nil); code != 200 {
		t.Errorf("giving a device approve: %d %v, want 200 with no confirmation", code, out)
	}
}

// D4: /whoami.security names the caller's own device, as the server has it now; an unpaired
// caller gets none.
func TestWhoamiNamesTheDevice(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	phone := pairDevice(t, e, h, owner, "device", secret)
	_, out := doReq(t, h, "GET", "/api/v1/whoami", phone, "", nil)
	dev, _ := out["security"].(map[string]any)["device"].(map[string]any)
	if dev == nil || dev["scope"] != "device" || dev["name"] != "phone" || dev["id"] == "" {
		t.Fatalf("whoami device: %v", dev)
	}
	if caps, _ := dev["caps"].([]any); len(caps) != 1 || caps[0] != "approve" {
		t.Errorf("whoami caps: %v, want [approve]", dev["caps"])
	}
	// a promotion shows at the next whoami (the clients take their scope from here)
	body := `{"scope":"owner"}`
	tok := secretToken(t, h, secret, "PATCH", "/api/v1/auth/devices/"+dev["id"].(string), body)
	if code, out := doReq(t, h, "PATCH", "/api/v1/auth/devices/"+dev["id"].(string), owner, body, map[string]string{"X-Switchboard-Confirm": tok}); code != 200 {
		t.Fatalf("promote: %d %v", code, out)
	}
	_, out = doReq(t, h, "GET", "/api/v1/whoami", phone, "", nil)
	if s := out["security"].(map[string]any)["device"].(map[string]any)["scope"]; s != "owner" {
		t.Errorf("whoami scope after the promotion: %v, want owner", s)
	}
	_, out = doReq(t, h, "GET", "/api/v1/whoami", "", "", nil)
	if _, ok := out["security"].(map[string]any)["device"]; ok {
		t.Error("whoami names a device for an unpaired caller")
	}
}

// D5: a revoked token is refused in every mode — 401 device_revoked — never served as an
// unpaired caller in optional or grace (where revoking a stolen phone used to change nothing).
// A request with no token at all still gets the grace's pass-through; a token of the wrong
// shape is 401 pair_required.
func TestRevokedTokenRefusedInGrace(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, core.AuthModeOptional)
	owner := claimOwner(t, e, h, secret)
	if e.Auth().Mode() != core.AuthModeGrace {
		t.Fatalf("mode %s, want grace", e.Auth().Mode())
	}
	phone := pairDevice(t, e, h, owner, "device", secret)
	phoneID := deviceIDOf(t, h, phone)
	if code, _ := doReq(t, h, "POST", "/api/v1/auth/devices/"+phoneID+"/revoke", owner, "", nil); code != 200 {
		t.Fatalf("revoke: %d", code)
	}
	for _, target := range []string{"/api/v1/projects", "/api/v1/stream"} {
		if code, out := doReq(t, h, "GET", target, phone, "", nil); code != http.StatusUnauthorized || out["error"] != "device_revoked" {
			t.Errorf("grace, revoked token, GET %s: %d %v, want 401 device_revoked", target, code, out)
		}
	}
	if code, _ := doReq(t, h, "GET", "/api/v1/projects", "", "", nil); code != 200 {
		t.Errorf("grace, no token: %d, want 200 (old clients keep working)", code)
	}
	if code, out := doReq(t, h, "GET", "/api/v1/projects", "not-a-token", "", nil); code != http.StatusUnauthorized || out["error"] != "pair_required" {
		t.Errorf("grace, malformed token: %d %v, want 401 pair_required", code, out)
	}
	// a public route doesn't refuse it: whoami answers, naming no device (claim and pair must
	// work for a device whose old token is gone)
	code, out := doReq(t, h, "GET", "/api/v1/whoami", phone, "", nil)
	if code != 200 {
		t.Errorf("whoami with a revoked token: %d, want 200", code)
	}
	if _, ok := out["security"].(map[string]any)["device"]; ok {
		t.Error("whoami names a device for a revoked token")
	}
}

// failReader fails the test if anything reads it: the body must not be read.
type failReader struct{ t *testing.T }

func (f failReader) Read([]byte) (int, error) {
	f.t.Error("the guarded request's body was read before its confirmation could run it")
	return 0, io.EOF
}

// D6: the body isn't read (hashed, spilled) before the confirmation could run the request: no
// header is 409 confirm_required, and a card still waiting is confirm_pending, neither reading
// the body. The card's state is polled on GET /auth/confirmations/{id}.
func TestConfirmAnswersBeforeTheBody(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	send := func(cred string) (int, map[string]any) {
		req := httptest.NewRequest("POST", "/api/v1/restore", failReader{t})
		req.Header.Set("Authorization", "Bearer "+owner)
		if cred != "" {
			req.Header.Set("X-Switchboard-Confirm", cred)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, out := send(""); code != http.StatusConflict || out["error"] != "confirm_required" {
		t.Errorf("no header: %d %v, want 409 confirm_required", code, out)
	}
	code, out := doReq(t, h, "POST", "/api/v1/auth/confirmations", owner,
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, sha("{}")), nil)
	if code != 201 {
		t.Fatalf("raise: %d %v", code, out)
	}
	id := out["confirmation_id"].(string)
	if code, out := send(id); code != http.StatusConflict || out["error"] != "confirm_pending" {
		t.Errorf("pending card: %d %v, want 409 confirm_pending", code, out)
	}
	// a token bound to another request: refused before the body too
	other := secretToken(t, h, secret, "POST", "/api/v1/restore?x=1", "{}")
	if code, _ := send(other); code != http.StatusConflict {
		t.Errorf("token for another target: %d, want 409", code)
	}
	// the poll: pending, then approved once another Owner answers
	if code, out := doReq(t, h, "GET", "/api/v1/auth/confirmations/"+id, owner, "", nil); code != 200 || out["status"] != "pending" || out["id"] != id {
		t.Errorf("poll: %d %v, want 200 pending", code, out)
	}
	if code, _ := doReq(t, h, "POST", "/api/v1/auth/confirmations/"+id+"/answer", owner2, `{"approve":true}`, nil); code != 200 {
		t.Fatalf("answer: %d", code)
	}
	if code, out := doReq(t, h, "GET", "/api/v1/auth/confirmations/"+id, owner, "", nil); code != 200 || out["status"] != "approved" {
		t.Errorf("poll after the answer: %d %v, want approved", code, out)
	}
	if code, _ := doReq(t, h, "GET", "/api/v1/auth/confirmations/cf_missing", owner, "", nil); code != http.StatusNotFound {
		t.Errorf("poll, no such card: %d, want 404", code)
	}
	// the approved card runs the request once, with the body it was raised for
	if code, out := doReq(t, h, "POST", "/api/v1/restore", owner, "{}", map[string]string{"X-Switchboard-Confirm": id}); code == http.StatusConflict || code == http.StatusForbidden || code == http.StatusUnauthorized {
		t.Errorf("approved card: %d %v, want the handler to run", code, out)
	}
}

// A confirm token's issuance files an "issued" card: listed, never waiting, not answerable,
// and its id runs nothing (it used to be a pending card another Owner could approve, letting
// the issuer run the request itself with the card's id). It expires with its token.
func TestIssuedCardIsNotAnApproval(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	owner3 := pairDevice(t, e, h, owner, "owner", secret)
	code, out := doReq(t, h, "POST", "/api/v1/auth/confirm", owner2,
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, sha("{}")), nil)
	if code != 201 {
		t.Fatalf("issue: %d %v", code, out)
	}
	id, tok := out["confirmation_id"].(string), out["token"].(string)
	c, err := e.Store().AuthConfirmation(id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != "issued" {
		t.Errorf("the issuance's card: %s, want issued", c.Status)
	}
	if left := time.Until(time.UnixMilli(c.ExpiresAt)); left > 3*time.Minute {
		t.Errorf("the issued card outlives its token: %s left", left)
	}
	if code, _ := doReq(t, h, "POST", "/api/v1/auth/confirmations/"+id+"/answer", owner3, `{"approve":true}`, nil); code == 200 {
		t.Error("an issued card was answered")
	}
	if code, out := doReq(t, h, "POST", "/api/v1/restore", owner2, "{}", map[string]string{"X-Switchboard-Confirm": id}); code != http.StatusConflict {
		t.Errorf("the issuer running the request with the card's id: %d %v, want 409", code, out)
	}
	// the token still runs it, once, on another device
	if code, out := doReq(t, h, "POST", "/api/v1/restore", owner, "{}", map[string]string{"X-Switchboard-Confirm": tok}); code == http.StatusConflict || code == http.StatusForbidden {
		t.Errorf("the issued token: %d %v, want the handler to run", code, out)
	}
	if c, _ := e.Store().AuthConfirmation(id); c.Status != "used" {
		t.Errorf("the card after its token ran: %s, want used", c.Status)
	}
}

// The revoke route's spilled confirm body goes with the request: its deferred close reads
// r.Body at return (it used to close the original and leave the temp file).
func TestRevokeSpilledBodyIsRemoved(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	o2 := deviceIDOf(t, h, owner2)
	// a valid token bound to the revoke, for another body: the guard hashes (and spills) the
	// big body, refuses it, and the file must still go
	tok := secretToken(t, h, secret, "POST", "/api/v1/auth/devices/"+o2+"/revoke", "{}")
	big := strings.Repeat("x", hashBodyMem+1024)
	code, _ := doReq(t, h, "POST", "/api/v1/auth/devices/"+o2+"/revoke", owner, big, map[string]string{"X-Switchboard-Confirm": tok})
	if code != http.StatusConflict {
		t.Errorf("revoke with another body: %d, want 409", code)
	}
	left, _ := os.ReadDir(tmp)
	for _, f := range left {
		if strings.HasPrefix(f.Name(), "swb-confirm-body-") {
			t.Errorf("the spilled body %s was left behind", f.Name())
		}
	}
}

func TestClientIPTakesTheProxysEntry(t *testing.T) {
	for _, c := range []struct {
		remote string
		xff    []string
		want   string
	}{
		{"127.0.0.1:5000", []string{"203.0.113.9, 100.64.0.7"}, "100.64.0.7"}, // the proxy appended the last
		{"127.0.0.1:5000", []string{"203.0.113.9", "100.64.0.8"}, "100.64.0.8"},
		{"127.0.0.1:5000", nil, "127.0.0.1"},
		{"100.64.0.5:5000", []string{"203.0.113.9"}, "100.64.0.5"}, // a remote caller's header: ignored
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("clientIP(%s, %v) = %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
}

// The unpaired warning's hour is counted from the last warning, not from the last request:
// steady traffic used to push it away for good.
func TestWarnUnpairedStaysHourly(t *testing.T) {
	e, _ := newTestAPIEngine(t)
	a := &API{e: e, st: e.Store()}
	r := httptest.NewRequest("GET", "/api/v1/projects", nil)
	a.unpaired.at = time.Now().Add(-59 * time.Minute)
	a.warnUnpaired(core.AuthModeGrace, r) // not due: nothing moves
	if time.Since(a.unpaired.at) < 58*time.Minute {
		t.Error("a request that wasn't warned about moved the hourly warning")
	}
}

// The long-lived streams end when their caller loses access: an unpaired grace stream when the
// grace is enforced (at once: the change is this process's), and a paired device's stream when
// its token is revoked from elsewhere (the server's shell: within the re-check interval).
func TestStreamsEndWithAccess(t *testing.T) {
	old := streamRecheck
	streamRecheck = 50 * time.Millisecond
	t.Cleanup(func() { streamRecheck = old })
	e, h, secret := newAuthTestAPI(t, core.AuthModeOptional)
	owner := claimOwner(t, e, h, secret)
	phone := pairDevice(t, e, h, owner, "device", secret)
	srv := httptest.NewServer(h)
	defer srv.Close()
	open := func(token string) *bufio.Scanner {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/stream?since=0", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		if res.StatusCode != 200 {
			t.Fatalf("stream: %d", res.StatusCode)
		}
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "event: ready") {
				return sc
			}
		}
		t.Fatal("the stream ended before it was ready")
		return nil
	}
	ends := func(sc *bufio.Scanner, what string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			for sc.Scan() {
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the stream is still open", what)
		}
	}
	unpaired := open("")
	paired := open(phone)
	if code, out := doReq(t, h, "POST", "/api/v1/auth/enforce", owner, "{}", nil); code != 200 {
		t.Fatalf("enforce: %d %v", code, out)
	}
	ends(unpaired, "unpaired stream after enforce")
	// the server's shell revokes every device (swbctl auth recover runs in another process:
	// only the store changes)
	if _, err := e.Store().RevokeAllDevices(); err != nil {
		t.Fatal(err)
	}
	ends(paired, "paired stream after a revoke from the shell")
}
