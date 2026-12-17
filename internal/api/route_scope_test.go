package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/logring"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The route scope contract (appendix: route scopes, guards and client changes): every route
// the server registers has a scope, every scope entry is a route that exists, and the
// middleware enforces what the map says. A new route that forgets its scope fails here.

func TestRouteScopeMap(t *testing.T) {
	// build the API so every route registers (and records itself)
	newTestAPI(t)
	registered := map[string]bool{}
	for _, p := range registeredRoutes() {
		registered[p] = true
	}
	// the machine protocol routes keep their own sbm_ tokens and never reach the device
	// auth: they are out of the scope map by design
	isMachine := func(p string) bool { return strings.Contains(p, "/machine/") }
	// every registered route has a scope, and the scope is what the table says
	for _, p := range registeredRoutes() {
		if isMachine(p) {
			continue
		}
		sc := scopeOf(p)
		if sc.scope == "" {
			t.Errorf("route %s has no scope: add it to the map (scope.go)", p)
			continue
		}
		want := classifyRoute(p)
		if want == "owner+confirm" {
			if sc.scope != "owner" || !sc.confirm {
				t.Errorf("route %s: scope %v, want owner+confirm", p, sc)
			}
			continue
		}
		if want == "public" {
			if sc.scope != "public" {
				t.Errorf("route %s: scope %v, want public", p, sc)
			}
			continue
		}
		if sc.scope != want {
			t.Errorf("route %s: scope %v, want %s", p, sc, want)
		}
		if sc.confirm {
			t.Errorf("route %s: marked confirm, want plain %s", p, want)
		}
	}
	// every scope entry is a route that exists (no stale entries; the connect pages are
	// recorded too)
	for _, p := range scopeEntries() {
		if isMachine(p) {
			continue
		}
		if !registered[p] {
			t.Errorf("scope entry %s serves no route", p)
		}
	}
	// the special cases of the table: the finer rules live in the handlers — answering an
	// approval needs the approve capability, and a message's push/PR grant needs an Owner on
	// every route that carries one (grantAllowed): a grant-carrying route outside this list
	// is a grant that skips the check
	for _, p := range []string{
		"POST /api/v1/inbox/{id}/answer",
		"POST /api/v1/threads/{id}/messages",
		"POST /api/v1/projects/{id}/threads",
		"POST /api/v1/threads/{id}/review",
		"POST /api/v1/threads/{id}/review/comments/{cid}/replies",
	} {
		if sc := scopeOf(p); sc.scope != "device" {
			t.Errorf("route %s: scope %v, want device (the handler checks the finer rule)", p, sc)
		}
	}
	// the new routes of the hardening release (the appendix's table)
	for p, want := range map[string]string{
		"POST /api/v1/auth/claim":                     "public",
		"POST /api/v1/auth/pair":                      "public",
		"POST /api/v1/auth/confirm":                   "public",
		"POST /api/v1/auth/pair/code":                 "owner",
		"GET /api/v1/auth/devices":                    "owner",
		"PATCH /api/v1/auth/devices/{id}":             "owner",
		"POST /api/v1/auth/devices/{id}/revoke":       "device",
		"GET /api/v1/auth/confirmations":              "owner",
		"GET /api/v1/auth/confirmations/{id}":         "owner",
		"POST /api/v1/auth/confirmations":             "owner",
		"POST /api/v1/auth/confirmations/{id}/answer": "owner",
		"DELETE /api/v1/auth/confirmations/{id}":      "owner",
		"POST /api/v1/auth/enforce":                   "owner",
		"GET /api/v1/auth/audit":                      "owner",
		"GET /api/v1/vault":                           "owner",
		"POST /api/v1/vault/export":                   "owner+confirm",
		"POST /api/v1/vault/export/ack":               "owner",
		"POST /api/v1/vault/retired-keys/forget":      "owner+confirm",
		"POST /api/v1/vault/rotate":                   "owner+confirm",
		"POST /api/v1/machines/{id}/rotate":           "owner",
	} {
		if !registered[p] {
			t.Errorf("route %s is not registered", p)
			continue
		}
		sc := scopeOf(p)
		wantConfirm := want == "owner+confirm"
		wantScope := strings.TrimSuffix(want, "+confirm")
		if sc.scope != wantScope || sc.confirm != wantConfirm {
			t.Errorf("route %s: scope %v, want %s", p, sc, want)
		}
	}
}

// newAuthTestAPI is a server with device auth initialised: mode "", or the mode given, and
// the bootstrap secret it minted.
func newAuthTestAPI(t *testing.T, mode string) (*core.Engine, http.Handler, string) {
	t.Helper()
	e, h := newTestAPIEngine(t)
	if _, err := e.InitAuth(mode, "", io.Discard); err != nil {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(filepath.Join(e.DataDir(), "bootstrap-secret"))
	if err != nil {
		t.Fatal(err)
	}
	return e, h, strings.TrimSpace(string(secret))
}

func claimOwner(t *testing.T, e *core.Engine, h http.Handler, secret string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/claim",
		strings.NewReader(`{"secret":"`+secret+`","name":"owner","kind":"test"}`)))
	if rec.Code != 201 {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Token
}

func pairDevice(t *testing.T, e *core.Engine, h http.Handler, ownerToken, scope, secret string) string {
	t.Helper()
	body := `{"scope":"` + scope + `","caps":["approve"]}`
	mkCode := func() *http.Request {
		req := httptest.NewRequest("POST", "/api/v1/auth/pair/code", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		return req
	}
	rec := httptest.NewRecorder()
	// an Owner-scope code creates a new confirmer: it takes a confirmation like promoting a
	// device does (the bootstrap secret issues one), so the second Owner the tests pair in
	// comes the legitimate way
	if scope == "owner" {
		sum := sha256.Sum256([]byte(body))
		crec := httptest.NewRecorder()
		h.ServeHTTP(crec, httptest.NewRequest("POST", "/api/v1/auth/confirm",
			strings.NewReader(fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/auth/pair/code","body_sha256":%q,"secret":%q}`, hex.EncodeToString(sum[:]), secret))))
		if crec.Code != 201 {
			t.Fatalf("confirm issue (pair code): %d %s", crec.Code, crec.Body.String())
		}
		var conf struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(crec.Body.Bytes(), &conf); err != nil {
			t.Fatal(err)
		}
		req := mkCode()
		req.Header.Set("X-Switchboard-Confirm", conf.Token)
		h.ServeHTTP(rec, req)
	} else {
		h.ServeHTTP(rec, mkCode())
	}
	if rec.Code != 201 {
		t.Fatalf("pair code: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Code  string `json:"code"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/pair",
		strings.NewReader(`{"code":"`+out.Code+`","name":"phone","kind":"android"}`)))
	if rec.Code != 201 {
		t.Fatalf("pair: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Token
}

// TestDeviceAuthEnforcement: the middleware answers what the scope map says.
func TestDeviceAuthEnforcement(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	// a new install (empty store) infers locked: nothing but the allowlist answers
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("locked server, unpaired: %d, want 401", rec.Code)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] != "pair_required" {
		t.Errorf("locked server, unpaired: %v, want pair_required", out["error"])
	}
	// the allowlist answers: health and whoami
	for _, p := range []string{"/api/v1/health", "/api/v1/whoami"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 200 {
			t.Errorf("GET %s: %d, want 200", p, rec.Code)
		}
	}
	// claim with the bootstrap secret: the first Owner device
	owner := claimOwner(t, e, h, secret)
	// a claimed server is enforced now: unpaired is refused, the Owner goes in
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("enforced server, unpaired: %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("enforced server, Owner: %d %s, want 200", rec.Code, rec.Body.String())
	}
	// a wrong token is no token
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer sbd_deadbeef")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d, want 401", rec.Code)
	}
	// claim again: refused (an Owner exists)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/claim",
		strings.NewReader(`{"secret":"`+secret+`","name":"again","kind":"test"}`)))
	if rec.Code != http.StatusConflict {
		t.Errorf("second claim: %d, want 409", rec.Code)
	}
	// a bad secret is refused
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/claim",
		strings.NewReader(`{"secret":"SBO-AAAA-AAAA-AAAA-AAAA","name":"x","kind":"test"}`)))
	if rec.Code != http.StatusForbidden {
		t.Errorf("bad secret: %d, want 403", rec.Code)
	}
	// pair a Device-scope device: it reads, but the Owner's routes are its own
	dev := pairDevice(t, e, h, owner, "device", secret)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+dev)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("device route with Device token: %d %s, want 200", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/machines", nil)
	req.Header.Set("Authorization", "Bearer "+dev)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("owner route with Device token: %d, want 403", rec.Code)
	}
	// the Owner's own surface answers for the Owner
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/machines", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("owner route with Owner token: %d, want 200", rec.Code)
	}
	// an owner+confirm route: no token, 409 confirm_required
	body := "{}"
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:])
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("confirm route without a token: %d, want 409", rec.Code)
	}
	var errOut map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &errOut)
	if errOut["error"] != "confirm_required" {
		t.Errorf("confirm route without a token: %v, want confirm_required", errOut["error"])
	}
	// the approved design: a device can't confirm its own change. A confirm token from
	// another Owner device lets the request through, once
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hash)))
	req.Header.Set("Authorization", "Bearer "+owner2)
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("confirm issue: %d %s", rec.Code, rec.Body.String())
	}
	var cf struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cf); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", cf.Token)
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden ||
		(rec.Code == http.StatusConflict && errOut["error"] == "confirm_required") {
		t.Errorf("confirm route with another Owner's token: %d %s, want the handler to run", rec.Code, rec.Body.String())
	}
	// the token is single use: the same request again is refused
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", cf.Token)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("confirm token reused: %d, want 409", rec.Code)
	}
	// a device's own confirm token doesn't ride its own request: 403
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hash)))
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("self confirm issue: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cf); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", cf.Token)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a device confirming its own change: %d %s, want 403", rec.Code, rec.Body.String())
	}
	// the card flow: the requesting device raises a card, another Owner answers it, and the
	// request goes on once (the card runs it once)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirmations", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hash)))
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("raise card: %d %s", rec.Code, rec.Body.String())
	}
	var card struct {
		ConfirmationID string `json:"confirmation_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	// while it waits for the answer: 409 confirm_pending
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", card.ConfirmationID)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("card pending: %d, want 409", rec.Code)
	}
	var pend map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &pend)
	if pend["error"] != "confirm_pending" {
		t.Errorf("card pending: %v, want confirm_pending", pend["error"])
	}
	// the raising device can't answer its own card
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirmations/"+card.ConfirmationID+"/answer",
		strings.NewReader(`{"approve":true}`))
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code == 200 {
		t.Errorf("a device answered its own card: want a refusal")
	}
	// another Owner answers it: the request goes on
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirmations/"+card.ConfirmationID+"/answer",
		strings.NewReader(`{"approve":true}`))
	req.Header.Set("Authorization", "Bearer "+owner2)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("answer card: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", card.ConfirmationID)
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden ||
		(rec.Code == http.StatusConflict && errOut["error"] == "confirm_required") {
		t.Errorf("card approved: %d %s, want the handler to run", rec.Code, rec.Body.String())
	}
	// the card ran the request once: presenting it again is refused
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", card.ConfirmationID)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("approved card reused: %d, want 409", rec.Code)
	}
	// a token bound to another body is refused
	other := sha256.Sum256([]byte(`{"other":true}`))
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hex.EncodeToString(other[:]))))
	req.Header.Set("Authorization", "Bearer "+owner2)
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("confirm issue (other body): %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cf); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", cf.Token)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("confirm token for another body: %d, want 409", rec.Code)
	}
	// the bootstrap secret, given explicitly, confirms even with an Owner device present:
	// its token binds to no device, so the same device's request may carry it
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q,"secret":%q}`, hash, secret)))
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("confirm issue (secret): %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cf); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", cf.Token)
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden ||
		(rec.Code == http.StatusConflict && errOut["error"] == "confirm_required") {
		t.Errorf("secret-confirmed route: %d %s, want the handler to run", rec.Code, rec.Body.String())
	}
	// revoking a device ends it: its next request is 401
	ds, err := e.Store().AuthDevices()
	if err != nil {
		t.Fatal(err)
	}
	var devID string
	for _, d := range ds {
		if d.Kind == "android" && d.Scope == "device" {
			devID = d.ID
		}
	}
	if devID == "" {
		t.Fatal("the paired device is not in the store")
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/devices/"+devID+"/revoke", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+dev)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked device: %d, want 401", rec.Code)
	}
	// the audit recorded it
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/auth/audit", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("audit: %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "revoke") {
		t.Errorf("audit has no revoke: %s", rec.Body.String())
	}
}

// TestConfirmEnforcement: the rules around the confirm credential beyond the happy path —
// a card expires with its card, runs its request once even under concurrent requests, a
// card bound to another body is refused, and revoking a device or rotating the bootstrap
// secret ends the confirm tokens it issued.
func TestConfirmEnforcement(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	body := "{}"
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:])
	issue := func(tok string, withSecret bool) string {
		t.Helper()
		req := fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q`, hash)
		if withSecret {
			req += `,"secret":` + strconv.Quote(secret)
		}
		req += "}"
		r := httptest.NewRecorder()
		q := httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(req))
		if tok != "" {
			q.Header.Set("Authorization", "Bearer "+tok)
		}
		h.ServeHTTP(r, q)
		if r.Code != 201 {
			t.Fatalf("confirm issue: %d %s", r.Code, r.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Token
	}
	present := func(tok string) int {
		r := httptest.NewRecorder()
		q := httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
		q.Header.Set("Authorization", "Bearer "+owner)
		q.Header.Set("X-Switchboard-Confirm", tok)
		h.ServeHTTP(r, q)
		return r.Code
	}
	// a device can't confirm its own change — and asking must not burn the token: after the
	// refusal another Owner device still gets through with it
	selfTok := issue(owner2, false)
	sr := httptest.NewRecorder()
	sq := httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	sq.Header.Set("Authorization", "Bearer "+owner2)
	sq.Header.Set("X-Switchboard-Confirm", selfTok)
	h.ServeHTTP(sr, sq)
	if sr.Code != http.StatusForbidden {
		t.Errorf("self-confirm: %d %s, want 403", sr.Code, sr.Body.String())
	}
	if c := present(selfTok); c == http.StatusConflict || c == http.StatusForbidden || c == http.StatusUnauthorized {
		t.Errorf("a refused self-confirm burned its token: %d, want the request to run", c)
	}
	// the same confirm token consumed by five requests at once: exactly one gets through
	tok := issue(owner2, false)
	codes := make([]int, 5)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = present(tok) }(i)
	}
	wg.Wait()
	wins := 0
	for _, c := range codes {
		if c == http.StatusConflict {
			continue
		}
		if c == http.StatusUnauthorized || c == http.StatusForbidden {
			t.Fatalf("token consume: %d", c)
		}
		wins++
	}
	if wins != 1 {
		t.Errorf("one token, five requests: %d got through, want 1 (%v)", wins, codes)
	}
	// the same card consumed by five requests at once, once it is approved: exactly one
	rec := httptest.NewRecorder()
	q := httptest.NewRequest("POST", "/api/v1/auth/confirmations", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hash)))
	q.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, q)
	if rec.Code != 201 {
		t.Fatalf("raise card: %d", rec.Code)
	}
	var card struct {
		ConfirmationID string `json:"confirmation_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	q = httptest.NewRequest("POST", "/api/v1/auth/confirmations/"+card.ConfirmationID+"/answer", strings.NewReader(`{"approve":true}`))
	q.Header.Set("Authorization", "Bearer "+owner2)
	h.ServeHTTP(rec, q)
	if rec.Code != 200 {
		t.Fatalf("answer card: %d %s", rec.Code, rec.Body.String())
	}
	codes = make([]int, 5)
	for i := range codes {
		wg.Add(1)
		go func(i int) { defer wg.Done(); codes[i] = present(card.ConfirmationID) }(i)
	}
	wg.Wait()
	wins = 0
	for _, c := range codes {
		if c == http.StatusConflict {
			continue
		}
		wins++
	}
	if wins != 1 {
		t.Errorf("one approved card, five requests: %d got through, want 1 (%v)", wins, codes)
	}
	// a card raised for one body is refused on another
	other := sha256.Sum256([]byte(`{"other":true}`))
	q = httptest.NewRequest("POST", "/api/v1/auth/confirmations", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hex.EncodeToString(other[:]))))
	q.Header.Set("Authorization", "Bearer "+owner)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, q)
	if rec.Code != 201 {
		t.Fatalf("raise card (other body): %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	if c := present(card.ConfirmationID); c != http.StatusConflict {
		t.Errorf("card for another body: %d, want 409", c)
	}
	// a card whose answer window passed refuses, even pending
	ds, err := e.Store().AuthDevices()
	if err != nil {
		t.Fatal(err)
	}
	var ownerDevID string
	for _, d := range ds {
		if d.Name == "owner" {
			ownerDevID = d.ID
		}
	}
	if ownerDevID == "" {
		t.Fatal("the claiming device is not in the store")
	}
	stale, err := e.Store().CreateAuthConfirmation(store.NewID("cf"), ownerDevID, "test", "POST", "/api/v1/restore", hash, -time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if c := present(stale.ID); c != http.StatusConflict {
		t.Errorf("expired card: %d, want 409", c)
	}
	// revoking a device ends the confirm tokens it issued
	var owner2DevID string
	for _, d := range ds {
		if d.Scope == "owner" && d.Kind == "android" {
			owner2DevID = d.ID
		}
	}
	if owner2DevID == "" {
		t.Fatal("the second Owner is not in the store")
	}
	tok2 := issue(owner2, false)
	// revoking an Owner device needs a confirmation (a stolen Owner token alone can't cut the
	// Owner's other devices off): the bootstrap secret's credential confirms this request,
	// bound to POST …/revoke and the empty body's hash
	emptySum := sha256.Sum256(nil)
	rev := httptest.NewRecorder()
	rq := httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(fmt.Sprintf(
		`{"purpose":"test","method":"POST","path":"/api/v1/auth/devices/%s/revoke","body_sha256":%q,"secret":%q}`,
		owner2DevID, hex.EncodeToString(emptySum[:]), secret)))
	h.ServeHTTP(rev, rq)
	if rev.Code != 201 {
		t.Fatalf("confirm issue (revoke): %d %s", rev.Code, rev.Body.String())
	}
	var revTok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rev.Body.Bytes(), &revTok); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	q = httptest.NewRequest("POST", "/api/v1/auth/devices/"+owner2DevID+"/revoke", nil)
	q.Header.Set("Authorization", "Bearer "+owner)
	q.Header.Set("X-Switchboard-Confirm", revTok.Token)
	h.ServeHTTP(rec, q)
	if rec.Code != 200 {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if c := present(tok2); c != http.StatusConflict {
		t.Errorf("a revoked device's confirm token: %d, want 409", c)
	}
	// rotating the bootstrap secret ends the confirm tokens it issued (what
	// `swbctl auth bootstrap --rotate` does: a new hash, and the old secret's tokens go)
	tok3 := issue("", true)
	if err := e.Store().SetSetting(store.AuthBootstrapHashK, core.HashToken(core.NewBootstrapSecret())); err != nil {
		t.Fatal(err)
	}
	if err := e.Store().DeleteAuthConfirmTokens(""); err != nil {
		t.Fatal(err)
	}
	if e.Auth().CheckBootstrap(secret) {
		t.Error("the old secret still works after the rotation")
	}
	if c := present(tok3); c != http.StatusConflict {
		t.Errorf("the old secret's confirm token: %d, want 409", c)
	}
}

// TestOwnerCodeNeedsConfirm walks the four-step takeover the confirm layer exists for: a
// single stolen Owner token mints an Owner-scope pairing code (step 1), pairs it into a
// second Owner (step 2), that second Owner issues a confirm token (step 3) and the stolen
// token runs a guarded route with it (step 4). Step 1 is refused without a confirmation —
// minting an Owner code creates a new confirmer, so it needs an existing one (another Owner
// device or the bootstrap secret). With that confirmation the same four steps run: the
// legitimate way an Owner gets its second device.
func TestOwnerCodeNeedsConfirm(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, core.AuthModeEnforced)
	tok1 := claimOwner(t, e, h, secret)
	hashOf := func(body string) string { s := sha256.Sum256([]byte(body)); return hex.EncodeToString(s[:]) }
	codeBody := `{"scope":"owner"}`

	// step 1: the stolen token asks for an Owner-scope code, no confirmation
	rec := httptest.NewRecorder()
	q := httptest.NewRequest("POST", "/api/v1/auth/pair/code", strings.NewReader(codeBody))
	q.Header.Set("Authorization", "Bearer "+tok1)
	h.ServeHTTP(rec, q)
	if rec.Code != http.StatusConflict {
		t.Fatalf("step 1 (stolen Owner, no confirmation): %d %s, want 409", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] != "confirm_required" {
		t.Errorf("step 1 error: %v, want confirm_required", out["error"])
	}
	// a Device-scope code — a phone's, approvals included — stays a plain Owner action
	rec = httptest.NewRecorder()
	q = httptest.NewRequest("POST", "/api/v1/auth/pair/code", strings.NewReader(`{"scope":"device","caps":["approve"]}`))
	q.Header.Set("Authorization", "Bearer "+tok1)
	h.ServeHTTP(rec, q)
	if rec.Code != 201 {
		t.Errorf("Device-scope code without confirmation: %d %s, want 201", rec.Code, rec.Body.String())
	}

	issue := func(tok, method, path, body string) string {
		t.Helper()
		req := fmt.Sprintf(`{"purpose":"test","method":%q,"path":%q,"body_sha256":%q`, method, path, hashOf(body))
		if tok == "" {
			req += `,"secret":` + strconv.Quote(secret)
		}
		req += "}"
		r := httptest.NewRecorder()
		q := httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(req))
		if tok != "" {
			q.Header.Set("Authorization", "Bearer "+tok)
		}
		h.ServeHTTP(r, q)
		if r.Code != 201 {
			t.Fatalf("confirm issue (%s %s): %d %s", method, path, r.Code, r.Body.String())
		}
		var o struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &o); err != nil {
			t.Fatal(err)
		}
		return o.Token
	}

	// step 1 again, confirmed by the bootstrap secret: the legitimate path
	rec = httptest.NewRecorder()
	q = httptest.NewRequest("POST", "/api/v1/auth/pair/code", strings.NewReader(codeBody))
	q.Header.Set("Authorization", "Bearer "+tok1)
	q.Header.Set("X-Switchboard-Confirm", issue("", "POST", "/api/v1/auth/pair/code", codeBody))
	h.ServeHTTP(rec, q)
	if rec.Code != 201 {
		t.Fatalf("step 1 with the bootstrap secret's confirmation: %d %s", rec.Code, rec.Body.String())
	}
	var code struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &code); err != nil {
		t.Fatal(err)
	}
	// step 2: the code pairs a second Owner device
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/pair",
		strings.NewReader(`{"code":"`+code.Code+`","name":"owner2","kind":"desktop"}`)))
	if rec.Code != 201 {
		t.Fatalf("step 2 (pair): %d %s", rec.Code, rec.Body.String())
	}
	var tok2 struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tok2); err != nil {
		t.Fatal(err)
	}
	// steps 3 and 4: the second Owner issues a confirm token for a guarded route (an Owner
	// may, by design) and the first token runs that route with it: the request runs, past
	// the confirm and the scope
	guarded := `{}`
	rec = httptest.NewRecorder()
	q = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(guarded))
	q.Header.Set("Authorization", "Bearer "+tok1)
	q.Header.Set("X-Switchboard-Confirm", issue(tok2.Token, "POST", "/api/v1/restore", guarded))
	h.ServeHTTP(rec, q)
	if rec.Code == http.StatusConflict || rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
		t.Fatalf("step 4 (guarded route, the second Owner's confirmation): %d %s", rec.Code, rec.Body.String())
	}
}

// TestGraceMode: an upgraded server keeps its old clients working; the grace date is a
// banner, not a cutoff — nothing ends the grace by itself, and only the operator ending it
// (swbctl auth enforce, or the Owner's route) refuses unpaired callers.
func TestGraceMode(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, core.AuthModeOptional)
	// the hardening's admin surface is not part of what old clients keep: an unpaired caller
	// is refused on it in every mode (a minted pairing code would hand out Owner tokens)
	checkAdminSurface := func(hh http.Handler, phase string) {
		t.Helper()
		for _, a := range [][2]string{
			{"POST", "/api/v1/auth/pair/code"},
			{"POST", "/api/v1/auth/confirmations"},
			{"GET", "/api/v1/auth/confirmations"},
			{"GET", "/api/v1/auth/devices"},
			{"GET", "/api/v1/auth/audit"},
			{"POST", "/api/v1/auth/enforce"},
			{"GET", "/api/v1/vault"},
			{"POST", "/api/v1/vault/export/ack"},
			{"POST", "/api/v1/vault/retired-keys/forget"},
			{"POST", "/api/v1/machines/mc_1/rotate"},
		} {
			rec := httptest.NewRecorder()
			hh.ServeHTTP(rec, httptest.NewRequest(a[0], a[1], nil))
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s server, unpaired %s %s: %d %s, want 401", phase, a[0], a[1], rec.Code, rec.Body.String())
			}
		}
	}
	// optional (pre-claim): old clients keep working, unpaired
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects", nil))
	if rec.Code != 200 {
		t.Errorf("optional server, unpaired: %d, want 200", rec.Code)
	}
	checkAdminSurface(h, "optional")
	// claim: the server becomes grace, 14 days
	owner := claimOwner(t, e, h, secret)
	if got := e.Auth().Mode(); got != core.AuthModeGrace {
		t.Fatalf("after claim: mode %s, want grace", got)
	}
	if u := e.Auth().GraceUntil(); u <= time.Now().UnixMilli() {
		t.Errorf("grace until %d, want the future", u)
	}
	// grace: old clients still work, and the activity is recorded
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects", nil))
	if rec.Code != 200 {
		t.Errorf("grace server, unpaired: %d, want 200", rec.Code)
	}
	checkAdminSurface(h, "grace")
	// the grace date passes: it is a banner's date, not a cutoff. Nothing ends the grace by
	// itself — unpaired callers keep their pre-hardening reach, Device-scope devices keep
	// theirs — until the operator ends it (swbctl auth enforce, or the Owner's route).
	if err := e.Auth().SetGrace("1"); err != nil {
		t.Fatal(err)
	}
	if !e.Auth().GraceExpired() {
		t.Fatal("grace not expired")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects", nil))
	if rec.Code != 200 {
		t.Errorf("expired grace, unpaired: %d, want 200 (the grace date is a banner, not a cutoff)", rec.Code)
	}
	// paired devices keep working, Owner and Device-scope alike
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("expired grace, Owner: %d, want 200", rec.Code)
	}
	dev := pairDevice(t, e, h, owner, "device", secret)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+dev)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("expired grace, Device token: %d, want 200", rec.Code)
	}
	// an Owner token still reaches the Owner's routes
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/providers", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("expired grace, Owner on owner route: %d, want 200", rec.Code)
	}
	// the hardening's admin surface stays refused for unpaired callers even past the date
	checkAdminSurface(h, "expired grace")
}

// TestGrantNeedsOwnerDevice: a message's push/PR grant hands the agent repository access — an
// Owner's to give. Every route that carries a grant refuses it from a paired Device-scope
// device (the check used to live on /messages alone). The four routes are probed with a
// nonexistent resource: a Device device is refused the grant (403) before the lookup, while the
// Owner device — and a Device device sending no grant — reach the lookup (these routes are the
// device's own; only the grant is refused).
// TestDeviceReadsProviders: the provider list is metadata (the key is json:"-") and every
// paired device reads it — both apps' main UI needs it for model labels, and a Device-scope
// phone that can't read it dead-ends at the model gate (adding a provider is owner+confirm).
// The mutations, the account and catalog reads and the rest of the Owner surface stay the
// Owner's. (access-decisions.md, 2026-12-17.)
func TestDeviceReadsProviders(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	dev := pairDevice(t, e, h, owner, "device", secret)
	get := func(target, token string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", target, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := get("/api/v1/providers", dev); c != http.StatusOK {
		t.Errorf("GET /providers, Device: %d, want 200 (the list is metadata)", c)
	}
	for _, rt := range [][2]string{
		{"GET", "/api/v1/machines"},
		{"GET", "/api/v1/providers/pv_missing/account"},
		{"GET", "/api/v1/operator"},
	} {
		if c := get(rt[1], dev); c != http.StatusForbidden {
			t.Errorf("%s %s, Device: %d, want 403 (still the Owner's)", rt[0], rt[1], c)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/providers", strings.NewReader(`{"name":"x","kind":"openai","base_url":"http://x","api_key":"k"}`))
	req.Header.Set("Authorization", "Bearer "+dev)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("POST /providers, Device: %d, want 403 (adding a provider is the Owner's)", rec.Code)
	}
}

// TestDemotionEndsDeviceAccess: what a demoted device left behind dies with it — the consult
// review's live proof: an Owner demoted to Device left an unused pairing code that still paired
// a new device (201). Its codes, the confirmations alive on it and the confirm tokens it issued
// end in the same transaction revoke uses (EndDeviceAccess), whether it loses its Owner scope
// or only the approve capability. Demotion is not revocation: the device itself keeps working,
// in its new scope.
func TestDemotionEndsDeviceAccess(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner1 := claimOwner(t, e, h, secret)                  // kind "test"
	owner2 := pairDevice(t, e, h, owner1, "owner", secret) // a second Owner: demoting owner1 is no last-Owner case
	var o1id string
	ds, err := e.Store().AuthDevices()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.Kind == "test" {
			o1id = d.ID
		}
	}
	if o1id == "" {
		t.Fatal("the claiming device is not in the store")
	}
	post := func(target, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	empty := sha256.Sum256(nil)
	emptySHA := hex.EncodeToString(empty[:])

	// an unused Owner-scope code owner1 minted (minting one takes a confirm, like pairDevice's)
	codeBody := `{"scope":"owner","caps":["approve"],"minutes":10}`
	csum := sha256.Sum256([]byte(codeBody))
	rec := post("/api/v1/auth/confirm", secret,
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/auth/pair/code","body_sha256":%q,"secret":%q}`, hex.EncodeToString(csum[:]), secret))
	if rec.Code != 201 {
		t.Fatalf("confirm issue (pair code): %d %s", rec.Code, rec.Body.String())
	}
	var conf struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &conf)
	req := httptest.NewRequest("POST", "/api/v1/auth/pair/code", strings.NewReader(codeBody))
	req.Header.Set("Authorization", "Bearer "+owner1)
	req.Header.Set("X-Switchboard-Confirm", conf.Token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("mint code: %d %s", rec.Code, rec.Body.String())
	}
	var codeOut struct {
		Code string `json:"code"`
	}
	json.Unmarshal(rec.Body.Bytes(), &codeOut)

	// a pending card owner1 raised, and a confirm token owner1 issued as a device (no secret:
	// a secret-issued token binds to no device by design; a device-issued one is the device's
	// and dies with it)
	rec = post("/api/v1/auth/confirmations", owner1,
		fmt.Sprintf(`{"purpose":"test","method":"DELETE","path":"/api/v1/machines/m9","body_sha256":%q}`, emptySHA))
	if rec.Code != 201 {
		t.Fatalf("raise card: %d %s", rec.Code, rec.Body.String())
	}
	var card struct {
		ConfirmationID string `json:"confirmation_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &card)
	rec = post("/api/v1/auth/confirm", owner1,
		fmt.Sprintf(`{"purpose":"test","method":"DELETE","path":"/api/v1/machines/m9","body_sha256":%q}`, emptySHA))
	if rec.Code != 201 {
		t.Fatalf("issue token: %d %s", rec.Code, rec.Body.String())
	}
	var tok struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &tok)

	// owner2 demotes owner1: demoting another Owner needs a confirmation, like revoking one
	// (one stolen Owner token must not strip the other Owners) — refused without, run with one
	req = httptest.NewRequest("PATCH", "/api/v1/auth/devices/"+o1id, strings.NewReader(`{"scope":"device"}`))
	req.Header.Set("Authorization", "Bearer "+owner2)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "confirm_required") {
		t.Fatalf("demote another Owner, no confirmation: %d %s, want 409 confirm_required", rec.Code, rec.Body.String())
	}
	dsum := sha256.Sum256([]byte(`{"scope":"device"}`))
	rec = post("/api/v1/auth/confirm", secret,
		fmt.Sprintf(`{"purpose":"test","method":"PATCH","path":"/api/v1/auth/devices/%s","body_sha256":%q,"secret":%q}`, o1id, hex.EncodeToString(dsum[:]), secret))
	if rec.Code != 201 {
		t.Fatalf("confirm issue (demote): %d %s", rec.Code, rec.Body.String())
	}
	var dconf struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &dconf)
	req = httptest.NewRequest("PATCH", "/api/v1/auth/devices/"+o1id, strings.NewReader(`{"scope":"device"}`))
	req.Header.Set("Authorization", "Bearer "+owner2)
	req.Header.Set("X-Switchboard-Confirm", dconf.Token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("demote: %d %s", rec.Code, rec.Body.String())
	}

	// the code no longer pairs a device (the review's proof: it paired one, 201); the pair
	// route is for unpaired callers, so no credential rides this one
	req = httptest.NewRequest("POST", "/api/v1/auth/pair", strings.NewReader(`{"code":"`+codeOut.Code+`","name":"phone","kind":"android"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == 201 {
		t.Errorf("the demoted Owner's code still pairs a device: 201")
	}
	// the card owner1 raised no longer answers (it died with the demotion)
	rec = post("/api/v1/auth/confirmations/"+card.ConfirmationID+"/answer", owner2, `{"approve":true}`)
	if rec.Code == 200 {
		t.Errorf("the demoted Owner's card still answers: 200")
	}
	// the token owner1 issued no longer confirms: the guard refuses it (409), the handler
	// never runs (a live token would reach the lookup: 404, the machine doesn't exist)
	req = httptest.NewRequest("DELETE", "/api/v1/machines/m9", nil)
	req.Header.Set("Authorization", "Bearer "+owner2)
	req.Header.Set("X-Switchboard-Confirm", tok.Token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("the demoted Owner's token: %d %s, want 409 (the token died with the demotion)", rec.Code, rec.Body.String())
	}
	// demotion is not revocation: owner1 keeps working, as a Device
	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+owner1)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("the demoted device itself: %d, want 200 (it works in its new scope)", rec.Code)
	}

	// losing only the approve capability ends the leftovers the same way: owner2 (paired with
	// it) issues a token, drops its own capability (lowering itself needs no confirmation),
	// and the token dies with it
	var o2id string
	ds, _ = e.Store().AuthDevices()
	for _, d := range ds {
		if d.Kind == "android" {
			o2id = d.ID
		}
	}
	rec = post("/api/v1/auth/confirm", owner2,
		fmt.Sprintf(`{"purpose":"test","method":"DELETE","path":"/api/v1/machines/m8","body_sha256":%q}`, emptySHA))
	if rec.Code != 201 {
		t.Fatalf("issue token (owner2): %d %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(rec.Body.Bytes(), &tok)
	req = httptest.NewRequest("PATCH", "/api/v1/auth/devices/"+o2id, strings.NewReader(`{"caps":[]}`))
	req.Header.Set("Authorization", "Bearer "+owner2)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("drop approve cap: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest("DELETE", "/api/v1/machines/m8", nil)
	req.Header.Set("Authorization", "Bearer "+owner2)
	req.Header.Set("X-Switchboard-Confirm", tok.Token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("the token of a device that lost approve: %d %s, want 409", rec.Code, rec.Body.String())
	}
}

func TestGrantNeedsOwnerDevice(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	dev := pairDevice(t, e, h, owner, "device", secret)
	routes := [][2]string{
		{"POST", "/api/v1/threads/t_missing/messages"},
		{"POST", "/api/v1/projects/p_missing/threads"},
		{"POST", "/api/v1/threads/t_missing/review"},
		{"POST", "/api/v1/threads/t_missing/review/comments/c_missing/replies"},
	}
	post := func(target, token, body string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, rt := range routes {
		if c := post(rt[1], dev, `{"grant":{"push":true}}`); c != http.StatusForbidden {
			t.Errorf("%s %s, Device + grant: %d, want 403 (a Device device may not give a grant)", rt[0], rt[1], c)
		}
		if c := post(rt[1], owner, `{"grant":{"push":true}}`); c == http.StatusForbidden {
			t.Errorf("%s %s, Owner + grant: 403, want the grant allowed (reaches the lookup)", rt[0], rt[1])
		}
		if c := post(rt[1], dev, `{}`); c == http.StatusForbidden {
			t.Errorf("%s %s, Device, no grant: 403, want the route usable without a grant", rt[0], rt[1])
		}
	}

	// answering a question that carries a grant hands it out the same way: a Yes to a PR
	// question permits that one request's action (askgrant.go), a Yes to a network question
	// opens that host (netask.go). A Device device without the approve capability may not
	// give it; a plain question stays answerable; an Owner answers either. (dev above has
	// approve — pairDevice pairs it in — so the gate cases need a plain one.)
	rec := httptest.NewRecorder()
	codeReq := httptest.NewRequest("POST", "/api/v1/auth/pair/code",
		strings.NewReader(`{"scope":"device","caps":[],"minutes":10}`))
	codeReq.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, codeReq)
	if rec.Code != 201 {
		t.Fatalf("pair code (plain): %d %s", rec.Code, rec.Body.String())
	}
	var codeOut struct {
		Code string `json:"code"`
	}
	json.Unmarshal(rec.Body.Bytes(), &codeOut)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/pair",
		strings.NewReader(`{"code":"`+codeOut.Code+`","name":"plain","kind":"test"}`)))
	if rec.Code != 201 {
		t.Fatalf("pair (plain): %d %s", rec.Code, rec.Body.String())
	}
	var plainTok struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &plainTok)
	plainDev := plainTok.Token

	item := func(ask core.Ask) string {
		b, _ := json.Marshal(ask)
		it := &store.InboxItem{Kind: "question", Body: "grant?", Ask: b}
		if err := e.Store().PutInbox(it); err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	prItem := func() core.Ask {
		return core.Ask{Kind: "confirm", PR: &store.AskedPR{Repo: "p", Number: 20, Action: "ready"}}
	}
	netItem := func() core.Ask {
		return core.Ask{Kind: "choice", Network: &core.AskNetwork{Host: "api.example.com"}, Options: []core.AskOption{
			{Label: "Deny"}, {Label: "Allow for this chat"}, {Label: "Always allow"},
		}}
	}
	// each token gets its own item: an answer is single use. Every answer here grants
	// nothing (a PR question's "No" — only a plain Yes permits; a network question's "Deny"
	// label): the gate fires before the answer is even validated, so what matters is who it
	// lets answer. What a granting Yes delivers is askgrant_test.go's, with a real thread.
	for _, c := range []struct {
		mk     func() core.Ask
		answer string
		what   string
	}{
		{prItem, "No", "a PR question"},
		{netItem, "Deny", "a network question"},
	} {
		for _, who := range []struct {
			token    string
			want     int
			describe string
		}{
			{plainDev, http.StatusForbidden, "Device without approve"},
			{dev, http.StatusOK, "Device with approve"},
			{owner, http.StatusOK, "Owner"},
		} {
			id := item(c.mk())
			if code := post("/api/v1/inbox/"+id+"/answer", who.token, `{"text":`+strconv.Quote(c.answer)+`}`); code != who.want {
				t.Errorf("answer %s, %s: %d, want %d", c.what, who.describe, code, who.want)
			}
		}
	}
	if code := post("/api/v1/inbox/"+item(core.Ask{Kind: "text"})+"/answer", plainDev, `{"text":"an answer"}`); code == http.StatusForbidden {
		t.Errorf("answer a plain question, Device without approve: 403, want the route usable (no grant rides it)")
	}
}

// TestConfirmBoundToQuery: a confirm token is bound to the method, the canonical target (path
// and query, keys sorted) and the body hash. A token raised for one query does not run the
// request with another — and the same query in a different key order is the same request.
func TestConfirmBoundToQuery(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, "")
	owner := claimOwner(t, e, h, secret)
	owner2 := pairDevice(t, e, h, owner, "owner", secret) // a second Owner device raises the confirms
	body := "{}"
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:])
	issue := func(path string) string {
		t.Helper()
		r := httptest.NewRecorder()
		q := httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(fmt.Sprintf(
			`{"purpose":"test","method":"POST","path":%q,"body_sha256":%q}`, path, hash)))
		q.Header.Set("Authorization", "Bearer "+owner2)
		h.ServeHTTP(r, q)
		if r.Code != 201 {
			t.Fatalf("confirm issue (%s): %d %s", path, r.Code, r.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Token
	}
	present := func(target, tok string) int {
		r := httptest.NewRecorder()
		q := httptest.NewRequest("POST", target, strings.NewReader(body))
		q.Header.Set("Authorization", "Bearer "+owner)
		q.Header.Set("X-Switchboard-Confirm", tok)
		h.ServeHTTP(r, q)
		return r.Code
	}
	// a token raised for ?x=1 runs ?x=1 …
	if c := present("/api/v1/restore?x=1", issue("/api/v1/restore?x=1")); c == http.StatusConflict {
		t.Errorf("matching query: %d, want the confirm to run", c)
	}
	// … but not ?x=2, and not the bare path
	if c := present("/api/v1/restore?x=2", issue("/api/v1/restore?x=1")); c != http.StatusConflict {
		t.Errorf("different query: %d, want 409", c)
	}
	if c := present("/api/v1/restore", issue("/api/v1/restore?x=1")); c != http.StatusConflict {
		t.Errorf("no query: %d, want 409", c)
	}
	// the same query keys in another order are the same request (the target is canonicalised)
	if c := present("/api/v1/restore?b=2&a=1", issue("/api/v1/restore?a=1&b=2")); c == http.StatusConflict {
		t.Errorf("sorted query: %d, want the confirm to run", c)
	}
	// every value counts: a confirm for ?a=1 does not run ?a=1&a=2 (the old normalisation
	// dropped repeated values and let one approve the other)
	if c := present("/api/v1/restore?a=1&a=2", issue("/api/v1/restore?a=1")); c != http.StatusConflict {
		t.Errorf("repeated value added: %d, want 409", c)
	}
	if c := present("/api/v1/restore?a=1&a=2", issue("/api/v1/restore?a=1&a=2")); c == http.StatusConflict {
		t.Errorf("repeated value matched: %d, want the confirm to run", c)
	}
}

// TestCanonicalTarget: the fixed vectors every client implements (docs/site/reference/
// client-contract.md carries the same table). The normalisation is idempotent — a client
// may send its own canonical form to the card-raise route and the server's re-normalisation
// lands on the same string — and keeps every value of every key, escaped.
func TestCanonicalTarget(t *testing.T) {
	vectors := [][2]string{
		{"/api/v1/restore", "/api/v1/restore"},                                // no query
		{"/api/v1/restore?", "/api/v1/restore"},                               // empty query
		{"/api/v1/restore?&", "/api/v1/restore"},                              // parses to no pairs: no query
		{"/api/v1/restore?b=2&a=1", "/api/v1/restore?a=1&b=2"},                // keys sorted
		{"/api/v1/machines/m1?force=1", "/api/v1/machines/m1?force=1"},        // a query the handler reads
		{"/api/v1/restore?a=1&a=2", "/api/v1/restore?a=1&a=2"},                // repeated values kept, in order
		{"/api/v1/restore?a=hello%20world", "/api/v1/restore?a=hello+world"},  // %20 and + are one value
		{"/api/v1/restore?a", "/api/v1/restore?a="},                           // a bare key is an empty value
		{"/api/v1/restore?a=%zz", "/api/v1/restore?a=%zz"},                    // unparseable: bound exactly as sent
		{"/api/v1/machines/m1%3Fforce=1", "/api/v1/machines/m1%3Fforce=1"},    // an escaped '?' in the path is not a query
		{"/api/v1/projects/p%2Fsecrets", "/api/v1/projects/p%2Fsecrets"},      // an escaped '/' stays escaped
		{"/api/v1/machines/m1?#&force=1", "/api/v1/machines/m1?%23=&force=1"}, // a raw '#' is part of the query: never cut
	}
	for _, v := range vectors {
		if got := CanonicalTarget(v[0]); got != v[1] {
			t.Errorf("CanonicalTarget(%q) = %q, want %q", v[0], got, v[1])
		}
		if got := CanonicalTarget(v[1]); got != v[1] {
			t.Errorf("CanonicalTarget not idempotent at %q: %q -> %q", v[1], v[1], got)
		}
	}
	// the contract's table is these vectors, row for row (the other clients are built from
	// it): one added or changed on either side alone fails here
	page, err := os.ReadFile("../../docs/site/reference/client-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	_, table, ok := strings.Cut(string(page), "| the request | the canonical target |")
	if !ok {
		t.Fatal("client-contract.md has no canonical target table")
	}
	row := regexp.MustCompile("^\\s*\\| `[A-Z]+ ([^`]+)` \\| `([^`]+)`[^|]*\\|\\s*$")
	var documented [][2]string
	for i, line := range strings.Split(table, "\n")[1:] {
		if i == 0 && strings.Contains(line, "---") {
			continue
		}
		m := row.FindStringSubmatch(line)
		if m == nil {
			break // the table's end
		}
		documented = append(documented, [2]string{m[1], m[2]})
	}
	if !slices.Equal(documented, vectors) {
		t.Errorf("client-contract.md's canonical target table and this test's vectors differ:\n docs: %q\n test: %q", documented, vectors)
	}
	for _, v := range documented {
		if strings.Contains(v[0], "#frag") {
			t.Errorf("client-contract.md still has a #frag vector: %q", v)
		}
	}
}

// TestResolveScopeEscapedSegment: the scope check routes with the mux, not a second matcher
// over the decoded path. An encoded slash (%2F) stays inside one segment, so
// GET /api/v1/projects/abc%2Fdef is the device route GET /api/v1/projects/{id} (id "abc/def")
// — refused 401 on a locked server, not a 404 from a scope that failed to match. A plain
// two-segment path is not that route: the mux 404s it.
func TestResolveScopeEscapedSegment(t *testing.T) {
	_, h, _ := newAuthTestAPI(t, "") // a new install: locked
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/abc%2Fdef", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("escaped segment, unpaired: %d %s, want 401 (the route resolved; locked refuses)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/abc/def", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("two segments: %d, want 404", rec.Code)
	}
}

// TestConfirmGuardUnpairedPassThrough: optional and grace serve old (unpaired) clients on the
// pre-hardening routes — the owner+confirm routes included — warned and audited, not refused
// "needs an Owner". (The hardening's admin surface is refused in every mode; the middleware
// refuses it before the guard, and the guard checks too.)
func TestConfirmGuardUnpairedPassThrough(t *testing.T) {
	_, h, _ := newAuthTestAPI(t, core.AuthModeOptional)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader("{}")))
	if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
		t.Errorf("optional, unpaired, owner+confirm: %d %s, want the handler to run, not a refusal", rec.Code, rec.Body.String())
	}
}

// TestLockedModeClaim: a new install is locked until its first claim; the bootstrap secret
// is on stderr and in the 0600 file, never in the log ring.
func TestLockedModeClaim(t *testing.T) {
	e, h := newTestAPIEngine(t)
	var stderr strings.Builder
	if _, err := e.InitAuth("", "", &stderr); err != nil {
		t.Fatal(err)
	}
	if e.Auth().Mode() != core.AuthModeLocked {
		t.Fatalf("new install: mode %s, want locked", e.Auth().Mode())
	}
	if !strings.Contains(stderr.String(), "SBO-") {
		t.Fatalf("bootstrap secret not printed: %q", stderr.String())
	}
	secret, err := os.ReadFile(filepath.Join(e.DataDir(), "bootstrap-secret"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(e.DataDir(), "bootstrap-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("bootstrap secret file mode %v, want 0600", info.Mode().Perm())
	}
	// the log ring never holds it
	lines, _ := e.Log().Lines(logring.Query{N: logring.MaxLines})
	for _, l := range lines {
		if strings.Contains(l.Text, "SBO-") {
			t.Errorf("the log ring holds the bootstrap secret: %q", l.Text)
		}
	}
	// locked: only the allowlist answers
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/whoami", nil))
	if rec.Code != 200 {
		t.Errorf("locked whoami: %d, want 200", rec.Code)
	}
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	sec, _ := m["security"].(map[string]any)
	if sec == nil || sec["mode"] != core.AuthModeLocked || sec["claimed"] != false || sec["claim_available"] != true {
		t.Errorf("locked whoami security: %v", m["security"])
	}
	// claim: the first Owner, and the server is enforced from then on
	owner := claimOwner(t, e, h, strings.TrimSpace(string(secret)))
	if owner == "" {
		t.Fatal("claim returned no token")
	}
	if e.Auth().Mode() != core.AuthModeEnforced {
		t.Fatalf("after claim: mode %s, want enforced", e.Auth().Mode())
	}
	// and the Owner is in
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("enforced server, Owner: %d, want 200", rec.Code)
	}
}

// TestRestoreResetsAuthToLocked: a restored database starts locked — its devices pair again
// with a bootstrap secret minted at the start, and the old tokens are no tokens. The mode is
// stored as locked rather than deleted: InitAuth infers only when no mode is stored at all,
// and a restored database always has content — inferring would call it an upgraded server and
// serve every unpaired caller.
func TestRestoreResetsAuthToLocked(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, core.AuthModeEnforced)
	owner := claimOwner(t, e, h, secret)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("claimed server, Owner: %d, want 200", rec.Code)
	}
	// the restore prepares the database (what the daemon's restore does before the restart)
	if err := e.Store().PrepareRestored(); err != nil {
		t.Fatal(err)
	}
	// the next start: the stored mode is locked, not inferred optional
	if _, err := e.InitAuth("", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	if e.Auth().Mode() != core.AuthModeLocked {
		t.Errorf("mode after restore: %s, want locked", e.Auth().Mode())
	}
	if ds, err := e.Store().AuthDevices(); err != nil || len(ds) != 0 {
		t.Errorf("devices after restore: %v, %v", ds, err)
	}
	// the old Owner token is no token
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("old Owner token after restore: %d, want 401", rec.Code)
	}
	// whoami says locked and claimable again
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/whoami", nil))
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	sec, _ := m["security"].(map[string]any)
	if sec == nil || sec["mode"] != core.AuthModeLocked || sec["claimed"] != false || sec["claim_available"] != true {
		t.Errorf("restored whoami security: %v", m["security"])
	}
	// a secret minted anew at the start claims the server again
	secret2, err := os.ReadFile(filepath.Join(e.DataDir(), "bootstrap-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(secret2)) == secret {
		t.Error("the bootstrap secret is the same after the restore: the start mints a new one")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/claim",
		strings.NewReader(`{"secret":"`+strings.TrimSpace(string(secret2))+`","name":"owner2","kind":"test"}`)))
	if rec.Code != 201 {
		t.Errorf("claim after restore: %d %s, want 201", rec.Code, rec.Body.String())
	}
}

func TestCancelConfirmationAndEnforce(t *testing.T) {
	e, h, secret := newAuthTestAPI(t, core.AuthModeOptional)
	owner := claimOwner(t, e, h, secret) // an upgraded server: the claim starts the grace
	if e.Auth().Mode() != core.AuthModeGrace {
		t.Fatalf("after claim: mode %s, want grace", e.Auth().Mode())
	}
	owner2 := pairDevice(t, e, h, owner, "owner", secret)
	body := "{}"
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:])
	// owner raises a card for a guarded request
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, func() *http.Request {
		req := httptest.NewRequest("POST", "/api/v1/auth/confirmations", strings.NewReader(
			fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hash)))
		req.Header.Set("Authorization", "Bearer "+owner)
		return req
	}())
	if rec.Code != 201 {
		t.Fatalf("raise card: %d %s", rec.Code, rec.Body.String())
	}
	var card struct {
		ConfirmationID string `json:"confirmation_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	cancel := func(tok string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("DELETE", "/api/v1/auth/confirmations/"+card.ConfirmationID, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		h.ServeHTTP(rec, req)
		return rec
	}
	// another Owner doesn't cancel a card it didn't raise: it answers (denies) instead
	if rec := cancel(owner2); rec.Code == 200 {
		t.Errorf("another Owner cancelled a card it didn't raise: want a refusal, got %d %s", rec.Code, rec.Body.String())
	}
	// the raising device cancels its own card
	if rec := cancel(owner); rec.Code != 200 {
		t.Fatalf("cancel own card: %d %s", rec.Code, rec.Body.String())
	}
	// a second cancel says it's already cancelled
	if rec := cancel(owner); rec.Code == 200 {
		t.Error("cancelling twice: want a refusal")
	}
	// the cancelled card no longer runs the request
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", card.ConfirmationID)
	h.ServeHTTP(rec, req)
	var errOut map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &errOut)
	if rec.Code != http.StatusConflict || errOut["error"] != "this confirmation was cancelled" {
		t.Errorf("cancelled card: %d %s, want 409 this confirmation was cancelled", rec.Code, rec.Body.String())
	}
	// cancelling ends the confirm token issued for the card too: the request the card was
	// shown for can't run on a token already in somebody's hand
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/confirm", strings.NewReader(
		fmt.Sprintf(`{"purpose":"test","method":"POST","path":"/api/v1/restore","body_sha256":%q}`, hash)))
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("issue confirm token: %d %s", rec.Code, rec.Body.String())
	}
	var issued struct {
		ConfirmationID string `json:"confirmation_id"`
		Token          string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	// (the cancel closure above cancels the first card — this is the token's own card)
	crec := httptest.NewRecorder()
	creq := httptest.NewRequest("DELETE", "/api/v1/auth/confirmations/"+issued.ConfirmationID, nil)
	creq.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(crec, creq)
	if crec.Code != 200 {
		t.Fatalf("cancel the token's card: %d %s", crec.Code, crec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/restore", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("X-Switchboard-Confirm", issued.Token)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("a cancelled card's confirm token: %d %s, want 409", rec.Code, rec.Body.String())
	}
	// enforce: the grace ends now — unpaired is refused, paired devices go on
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/enforce", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("enforce: %d %s", rec.Code, rec.Body.String())
	}
	if e.Auth().Mode() != core.AuthModeEnforced {
		t.Fatalf("after enforce: mode %s, want enforced", e.Auth().Mode())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("enforced server, unpaired: %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("enforced server, Owner: %d, want 200", rec.Code)
	}
	// a Device-scope device can't enforce: that's the Owner's own surface
	dev := pairDevice(t, e, h, owner, "device", secret)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/enforce", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+dev)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("device enforcing: %d, want 403", rec.Code)
	}
	// the audit holds the enforce
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/v1/auth/audit", nil)
	req.Header.Set("Authorization", "Bearer "+owner)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "enforce") {
		t.Errorf("audit after enforce: %d %s", rec.Code, rec.Body.String())
	}
}

// A body past the memory window spills to a temp file and comes back to the handler intact:
// the hash covers the exact bytes, and the handler can read them all again.
func TestConfirmBodySpillKeepsTheBytes(t *testing.T) {
	const n = (32 << 20) + 4096
	body := []byte(strings.Repeat("x", n))
	want := sha256.Sum256(body)
	wantHex := hex.EncodeToString(want[:])
	var gotHash string
	var readBack int
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := readBodyForHash(r)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		gotHash = got
		all, _ := io.ReadAll(r.Body)
		readBack = len(all)
		w.Write([]byte(got))
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, err := http.Post(srv.URL, "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(out) != wantHex || gotHash != wantHex {
		t.Errorf("spill hash: %d %s, want 200 %s", resp.StatusCode, out, wantHex)
	}
	if readBack != n {
		t.Errorf("handler read %d of %d bytes back", readBack, n)
	}
}
