package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Device auth on the API (docs/site/concepts/security-model.md): every /api/v1 route answers
// only a paired device's token, at the scope its pairing code carried, except the public
// allowlist (/health, /whoami, /auth/claim, /auth/pair) and the machine routes, which keep
// their own sbm_ tokens. The scopes and the confirm guard are the route map below; the
// contract test (route_scope_test.go) keeps it equal to the routes the API registers.

// routeScope is what a route needs: its scope, and whether a confirm token is required.
type routeScope struct {
	scope   string // "public" | "device" | "owner"
	confirm bool   // owner+confirm: an X-Switchboard-Confirm token bound to this request
}

// publicRoutes are the routes that answer without a token: /health, /whoami (trimmed for
// unpaired callers), the claim and the pair, confirming (an Owner device or the bootstrap
// secret — the handler gates it), and the pages GitHub's browser setup uses.
var publicRoutes = map[string]routeScope{
	"GET /api/v1/health":            {scope: "public"},
	"GET /api/v1/whoami":            {scope: "public"},
	"POST /api/v1/auth/claim":       {scope: "public"},
	"POST /api/v1/auth/pair":        {scope: "public"},
	"POST /api/v1/auth/confirm":     {scope: "public"},
	"GET /connect/github/start":     {scope: "public"},
	"GET /connect/github/callback":  {scope: "public"},
	"GET /connect/github/installed": {scope: "public"},
	"GET /connect/github/icon":      {scope: "public"},
	"GET /connect/github/logo.png":  {scope: "public"},
}

// scopes is every route's scope, filled as routes register and read by the middleware. A
// route that registers without a scope entry is refused by the contract test: nothing new
// ships open by accident.
var scopes struct {
	mu sync.RWMutex
	m  map[string]routeScope
}

func init() {
	scopes.m = map[string]routeScope{}
	for p, s := range publicRoutes {
		scopes.m[p] = s
	}
}

// scopeOf is a route's scope (zero when it has none: a new route the contract test fails on).
func scopeOf(pattern string) routeScope {
	scopes.mu.RLock()
	defer scopes.mu.RUnlock()
	return scopes.m[pattern]
}

// setScope records a route's scope (the contract test reads it back).
func setScope(pattern string, s routeScope) {
	scopes.mu.Lock()
	defer scopes.mu.Unlock()
	scopes.m[pattern] = s
}

// errorStatus is the status a handler's error answers with (the mux's h does this).
func errorStatus(err error) int {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrConflict):
		return http.StatusConflict
	case errors.Is(err, core.ErrOperatorCap):
		return http.StatusTooManyRequests
	case errors.Is(err, errBodyTooLarge):
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

// scoped registers a route at a scope (device or owner; a public route says so in
// publicRoutes). confirm marks an owner route that also needs a confirm token. The scope is
// kept for this build's h closure (the global map outlives a build and can't tell the two
// apart); the handler is wrapped here.
func (a *API) scoped(h func(string, func(http.ResponseWriter, *http.Request) error), pattern, scope string, confirm bool, fn func(http.ResponseWriter, *http.Request) error) {
	if a.pending == nil {
		a.pending = map[string]routeScope{}
	}
	a.pending[pattern] = routeScope{scope: scope, confirm: confirm}
	h(pattern, a.confirmGuard(confirm, pattern, fn))
}

// confirmGuard checks the confirm token an owner+confirm route needs: X-Switchboard-Confirm,
// single use, bound to the method, the canonical target (path and query) and the body hash.
func (a *API) confirmGuard(confirm bool, pattern string, fn func(http.ResponseWriter, *http.Request) error) func(http.ResponseWriter, *http.Request) error {
	if !confirm {
		return fn
	}
	return func(w http.ResponseWriter, r *http.Request) error {
		if a.e.Auth() == nil {
			// auth wasn't initialised (the test engines): nothing is enforced
			return fn(w, r)
		}
		d := deviceFrom(r)
		if d == nil || !d.IsOwner() {
			// optional and unenforced grace keep serving old (unpaired) clients on the
			// pre-hardening routes — this one included — warned and audited, as the
			// middleware does. The hardening's admin surface stays refused in every mode
			// (the middleware refuses unpaired callers on it before here; a paired
			// Device-scope device is refused on it too: the scope map says owner).
			if mode := a.e.Auth().Mode(); d == nil && (mode == core.AuthModeOptional || mode == core.AuthModeGrace) && !isAdminRoute(pattern) {
				a.warnUnpaired(mode, r)
				return fn(w, r)
			}
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this change needs an Owner device"})
			return nil
		}
		// r.Body is read when the guard returns, not now: the confirm hash may swap in a body
		// spilled to a temp file, and its Close deletes the file whether the request ran or not
		defer closeBody(r)
		if !a.consumeConfirm(w, r, a.bodyHash(w, r)) {
			return nil
		}
		return fn(w, r)
	}
}

// closeBody closes the request's body as it is now (a spilled confirm body deletes its temp
// file); deferred as closeBody(r), it reads r.Body when the handler returns.
func closeBody(r *http.Request) {
	if r.Body != nil {
		r.Body.Close()
	}
}

// hashFunc gives the request body's SHA-256 (hex) when the confirm check needs it, or false
// once it wrote the refusal (the body couldn't be read).
type hashFunc func() (string, bool)

// bodyHash reads the request's body for its hash only when it is called: the cheap checks of
// the confirm credential (a missing header, a card still waiting, a token bound to another
// request) answer without reading — or spilling — an upload.
func (a *API) bodyHash(w http.ResponseWriter, r *http.Request) hashFunc {
	return func() (string, bool) {
		h, err := readBodyForHash(r)
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errBodyTooLarge) {
				code = http.StatusRequestEntityTooLarge
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return "", false
		}
		return h, true
	}
}

// knownHash is a hashFunc for a body the handler already read (it decides from the body
// whether the change needs a confirmation at all).
func knownHash(h string) hashFunc { return func() (string, bool) { return h, true } }

// consumeConfirm checks and consumes the request's confirm credential — a token from another
// Owner device or the bootstrap secret, or a card this device raised and another approved
// (routes that need one only in some cases — revoking or demoting another Owner device,
// promoting one, an Owner-scope pairing code — check it themselves). It writes the answer when
// it is missing or wrong. The header carries either a confirm token (sbd_…) or a confirmation
// card's id (cf…). Everything that can be answered without the body is answered first: the
// body is hashed only for a credential that could run this request.
func (a *API) consumeConfirm(w http.ResponseWriter, r *http.Request, hash hashFunc) bool {
	tok := strings.TrimSpace(r.Header.Get("X-Switchboard-Confirm"))
	if tok == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "confirm_required", "detail": "this change needs a confirmation from another Owner device (or the bootstrap secret)"})
		return false
	}
	if deviceID(r) == "" {
		// a confirm-guarded route is Owner-scope: the middleware always paired a device here
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "confirming needs a paired device"})
		return false
	}
	if !strings.HasPrefix(tok, "sbd_") {
		return a.consumeConfirmation(w, r, tok, hash)
	}
	th := store.AuthTokenHash(tok)
	t, ok, err := a.st.ConfirmTokenInfo(th)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return false
	}
	switch {
	case !ok:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation is not valid"})
		return false
	case t.ExpiresAt < time.Now().UnixMilli():
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation has expired"})
		return false
	case t.DeviceID != "" && t.DeviceID == deviceID(r):
		// A device can't confirm its own change (the approved design): a token issued by a
		// device rides only on another device's request. The bootstrap secret issues no
		// device's token, so its tokens confirm for any Owner device. Checked before the token
		// is consumed, so a refused self-confirm leaves the token usable by the device it was
		// meant for.
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "a device cannot confirm its own change: another Owner device (or the bootstrap secret) must confirm"})
		return false
	case t.Method != r.Method || t.Path != confirmTarget(r):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation is bound to another request"})
		return false
	}
	h, ok := hash()
	if !ok {
		return false
	}
	ct, err := a.st.ConsumeConfirmToken(th, r.Method, confirmTarget(r), h)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return false
	}
	a.emitConfirmation(ct.ConfirmationID, "used")
	return true
}

// emitConfirmation tells the Owner devices' streams a card changed (ids only: they read the
// list), so another Owner's approval modal opens, or closes, at once.
func (a *API) emitConfirmation(id, status string) {
	a.e.Emit("", "", "auth_confirmation", map[string]string{"id": id, "status": status}, true)
}

// confirmTarget is the request's canonical target, as it came on the wire: its escaped path
// (r.URL.EscapedPath — a %3F or %2F in a segment stays escaped, so it can't read as a query
// or a second segment) and its query, with the query's keys sorted and every value kept and
// escaped the way net/url encodes it (the vectors in docs/site/reference/client-contract.md
// are the contract; clients compute this themselves). The query is the request's structural
// one (r.URL.RawQuery, everything after the first '?', a raw '#' included: the handler's
// r.URL.Query() reads it too). A confirm token or card is bound to it: two requests with the
// same path but a different query — DELETE /machines/{id} and DELETE /machines/{id}?force=1 —
// are different requests, and an approval for one doesn't run the other.
func confirmTarget(r *http.Request) string {
	return canonicalTarget(r.URL.EscapedPath(), r.URL.RawQuery)
}

// CanonicalTarget normalises a target ("path" or "path?query", the path escaped as it goes on
// the wire) the way confirmTarget does, so what a client sends when it raises a card and what
// the server computes when the request runs agree. The target is cut at its first '?' only —
// never at a '#': the server receives a raw '#' as part of the query. It is idempotent:
// canonical(canonical(x)) == canonical(x), which is what lets a client send its own canonical
// form to the card-raise route and have the server's re-normalisation land on the same string.
// Every value of every key is kept (?a=1&a=2 is not ?a=1) and values are escaped, so two
// different queries can't normalise to one target. Exported because swbctl (internal/cli)
// binds its confirms with this same function — the vectors in
// docs/site/reference/client-contract.md are the contract for the other clients.
func CanonicalTarget(target string) string {
	path, query, _ := strings.Cut(target, "?")
	return canonicalTarget(path, query)
}

// canonicalTarget is the one rule both sides use: a query that doesn't parse is bound exactly
// as sent; any other is re-encoded with its keys sorted, and one that encodes to nothing (""
// or "&": no pairs) is no query.
func canonicalTarget(path, query string) string {
	if query == "" {
		return path
	}
	vals, err := url.ParseQuery(query)
	if err != nil {
		return path + "?" + query
	}
	if enc := vals.Encode(); enc != "" {
		return path + "?" + enc
	}
	return path
}

// consumeConfirmation runs a guarded request against a confirmation card: raised by this
// device, bound to this method, target and body, and approved on another device. While it
// waits for the answer the request is refused confirm_pending (409) without its body being
// read — the client polls GET /auth/confirmations/{id} and sends the request once it is
// approved; the card runs the request once.
func (a *API) consumeConfirmation(w http.ResponseWriter, r *http.Request, id string, hash hashFunc) bool {
	c, err := a.st.AuthConfirmation(id)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation is not valid"})
		return false
	}
	if c.DeviceID != deviceID(r) || c.Method != r.Method || c.Path != confirmTarget(r) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation is bound to another request"})
		return false
	}
	now := time.Now().UnixMilli()
	switch {
	case c.Status == "used":
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation was already used"})
	case c.Status == "denied":
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "another Owner device denied this change"})
	case c.Status == "cancelled":
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation was cancelled"})
	case c.Status == "issued":
		// a confirm token's issuance: only its token runs the request (on another device)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation runs only with the confirm token it was issued as"})
	case c.Status == "pending" && c.ExpiresAt < now:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation has expired"})
	case c.Status == "pending":
		writeJSON(w, http.StatusConflict, map[string]any{"error": "confirm_pending", "detail": "waiting for another Owner device to approve", "confirmation_id": c.ID})
	case c.Status != "approved" || c.ExpiresAt < now:
		// (an approval is as old as its card: a stale approval runs nothing)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation has expired"})
	default:
		h, ok := hash()
		if !ok {
			return false
		}
		if c.BodySHA256 != h {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation is bound to another request"})
			return false
		}
		used, err := a.st.UseAuthConfirmation(c.ID)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return false
		}
		if !used {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation was already used"})
			return false
		}
		a.emitConfirmation(c.ID, "used")
		return true
	}
	return false
}

// The body a confirm guard hashes: up to hashBodyMem it stays in memory, larger ones (the
// contract's biggest upload is PUT /server/update/{file}) spill to a temp file the handler
// reads back and the guard's own deferred close (closeBody) deletes, and past hashBodyMax the
// request is refused rather than confirmed from truncated bytes.
const (
	hashBodyMem = 32 << 20
	hashBodyMax = 512 << 20
)

var errBodyTooLarge = errors.New("this request's body is too large to confirm")

// tempBody is a spilled request body: the handler reads it back from the file, and its Close
// (the guard's deferred closeBody — the server only closes the body it handed over) deletes
// the file.
type tempBody struct {
	*os.File
	name string
}

func (t *tempBody) Close() error {
	err := t.File.Close()
	os.Remove(t.name)
	return err
}

// readBodyForHash reads the request body and returns the sha256 hex of its exact bytes, and
// leaves a request whose body the handler can read again (from memory or from the temp file).
func readBodyForHash(r *http.Request) (string, error) {
	if r.Body == nil {
		return "", nil
	}
	if r.ContentLength > hashBodyMax {
		// the header says it past the limit before a byte is read (or spilled to a temp
		// file for nothing): refused here
		return "", errBodyTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, hashBodyMem+1))
	if err != nil {
		r.Body.Close()
		return "", err
	}
	if int64(len(body)) <= hashBodyMem {
		sum := sha256.Sum256(body)
		// (the original closes before the handler's replacement: the spill path below still
		// reads the remainder from it, and a closed server body reads as ErrBodyReadAfterClose)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		return hex.EncodeToString(sum[:]), nil
	}
	tmp, err := os.CreateTemp("", "swb-confirm-body-")
	if err != nil {
		return "", err
	}
	drop := func() { tmp.Close(); os.Remove(tmp.Name()) }
	if _, err := tmp.Write(body); err != nil {
		drop()
		return "", err
	}
	h := sha256.New()
	room := hashBodyMax - int64(len(body))
	copied, err := io.CopyN(tmp, r.Body, room+1)
	r.Body.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		drop()
		return "", err
	}
	if copied > room {
		drop()
		return "", errBodyTooLarge
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		drop()
		return "", err
	}
	if _, err := io.Copy(h, tmp); err != nil {
		drop()
		return "", err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		drop()
		return "", err
	}
	r.Body = &tempBody{File: tmp, name: tmp.Name()}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---------- the device ----------

type deviceKey struct{}

// deviceFrom is the device the middleware paired this request with (nil: not paired).
func deviceFrom(r *http.Request) *store.AuthDevice {
	if d, ok := r.Context().Value(deviceKey{}).(*store.AuthDevice); ok {
		return d
	}
	return nil
}

func withDevice(ctx context.Context, d *store.AuthDevice) context.Context {
	return context.WithValue(ctx, deviceKey{}, d)
}

// bearerToken is the Authorization header's Bearer value.
func bearerToken(r *http.Request) string {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return strings.TrimSpace(tok)
}

// deviceAuth: the token check every /api/v1 route goes through (mounted after the CSRF
// guard and gzipJSON, before the mux). It pairs the request with its device, checks the
// route's scope and the mode, and answers 401 pair_required to a request that needs a token
// and hasn't one (the clients open their pairing screen on it), and 401 device_revoked to one
// whose token is a revoked (or unknown) device's, in every mode.
func (a *API) deviceAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.e.Auth() == nil {
			// auth wasn't initialised (the test engines): nothing is enforced
			next.ServeHTTP(w, r)
			return
		}
		pattern, sc := a.resolveScope(r)
		if sc.scope == "" {
			// not a registered route: the mux would 404 it, and nothing runs either way
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if sc.scope == "public" {
			// a public route still reads a presented token: /whoami trims for unpaired callers
			// and names the caller's device for paired ones. A token that doesn't verify is
			// not refused here — claim and pair must work for a device whose old token is
			// gone — it is simply no token (/whoami then carries no device).
			if d, _ := a.e.Auth().VerifyDevice(bearerToken(r)); d != nil {
				r = r.WithContext(withDevice(r.Context(), d))
			}
			next.ServeHTTP(w, r)
			return
		}
		d, code, body := a.authorize(r, pattern, sc)
		if code != 0 {
			writeJSON(w, code, body)
			return
		}
		if d == nil {
			// an unpaired caller optional or grace lets through: warned and audited
			a.warnUnpaired(a.e.Auth().Mode(), r)
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(withDevice(r.Context(), d)))
	})
}

// authorize is the middleware's decision for a request to a non-public route: the device it
// pairs with (nil: an unpaired caller the mode lets through), or the status and body that
// refuse it (code 0: let through). The long-lived streams re-run it to end themselves when
// their caller loses access (guardStream).
func (a *API) authorize(r *http.Request, pattern string, sc routeScope) (*store.AuthDevice, int, map[string]string) {
	mode := a.e.Auth().Mode()
	tok := bearerToken(r)
	if tok == "" {
		if refused, body := a.unpairedRefusal(pattern, mode); refused {
			return nil, http.StatusUnauthorized, body
		}
		return nil, 0, nil
	}
	d, err := a.e.Auth().VerifyDevice(tok)
	if d == nil {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			// the store couldn't be read: not a verdict on the token (a client that took a
			// 401 here would drop a token that still works)
			return nil, http.StatusServiceUnavailable, map[string]string{"error": "the server can't check device tokens right now: try again"}
		}
		// A presented token that matches no active device is refused in every mode — never
		// served as an unpaired caller: optional and grace keep old clients, which send no
		// token, and a revoked phone must not get back in by being "unpaired".
		if core.ValidDeviceToken(tok) {
			return nil, http.StatusUnauthorized, map[string]string{"error": "device_revoked", "detail": "this device's token was revoked (or isn't this server's): pair it again"}
		}
		return nil, http.StatusUnauthorized, map[string]string{"error": "pair_required", "detail": "that isn't a device token: pair this device (Settings → Security on an Owner device)"}
	}
	if mode == core.AuthModeLocked {
		return nil, http.StatusForbidden, map[string]string{"error": "this server is locked until it is claimed: claim it with the bootstrap secret printed on the server's terminal"}
	}
	if sc.scope == "owner" && !d.IsOwner() {
		return nil, http.StatusForbidden, map[string]string{"error": "this needs an Owner device"}
	}
	return d, 0, nil
}

// streamRecheck is how often a long-lived stream (the event streams, the live screens)
// re-checks its caller when nothing in this process changed: a revoke from the server's shell
// (swbctl auth recover) or a mode change there lands within it. A change this process makes
// (a revoke, a demotion, enforce) wakes the check at once. Tests shrink it.
var streamRecheck = 15 * time.Second

// maxPendingConfirmations is how many cards one device may have waiting at once: each one
// pops up on every other Owner device.
const maxPendingConfirmations = 3

// guardStream ties a long-lived response to its caller's access: the returned request's
// context ends as soon as the middleware would refuse the caller — its device revoked or
// demoted below the route's scope (in this process or from the server's shell), or an
// unpaired caller once the grace is enforced — and also covers a revoke that landed between
// the middleware's check and the stream's start. stop releases the watcher.
func (a *API) guardStream(r *http.Request) (*http.Request, func()) {
	am := a.e.Auth()
	if am == nil {
		return r, func() {}
	}
	pattern, sc := a.resolveScope(r)
	ctx, cancel := context.WithCancel(r.Context())
	allowed := func() bool {
		_, code, _ := a.authorize(r, pattern, sc)
		// a store that can't be read is not a verdict: the stream goes on until it can say
		return code == 0 || code == http.StatusServiceUnavailable
	}
	go func() {
		t := time.NewTicker(streamRecheck)
		defer t.Stop()
		changed := am.Changed()
		if !allowed() {
			cancel()
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-changed:
			}
			// (the next wake-up is taken before the check: a change during it isn't missed)
			changed = am.Changed()
			if !allowed() {
				cancel()
				return
			}
		}
	}()
	return r.WithContext(ctx), cancel
}

// unpairedRefusal says what an unpaired caller (no token at all) is refused (true: refuse
// with the body, 401). The hardening's own admin surface is refused in every mode — no
// released client calls it, so optional and grace serve old clients on the pre-hardening
// owner routes only. Enforced refuses everything: old clients must pair. Optional and grace
// pass the rest through, warned (once an hour): an upgraded server's old clients keep their
// daily use working until the operator ends it (`swbctl auth enforce`, or the Owner's
// route). The planned end (grace_until, 14 days after the claim) is a banner's date, not a
// cutoff: nothing ends the grace by itself, and nothing serves fewer paired devices after it
// than before.
func (a *API) unpairedRefusal(pattern, mode string) (bool, map[string]string) {
	const detail = "this server needs a paired device: claim it with the bootstrap secret, or pair with a code (Settings → Security on an Owner device)"
	if isAdminRoute(pattern) || (mode != core.AuthModeOptional && mode != core.AuthModeGrace) {
		return true, map[string]string{"error": "pair_required", "detail": detail}
	}
	return false, nil
}

// resolveScope is the request's route's scope and the registered pattern the mux routes it to
// ("" and none when the route has none: a new route the contract test fails on). The mux does
// the matching — its own precedence, escaping (%2F stays inside a segment, so the scope check
// and the handler can't disagree about which route this is), HEAD→GET and trailing-slash rules
// — instead of a second matcher over the decoded path.
func (a *API) resolveScope(r *http.Request) (string, routeScope) {
	_, pattern := a.mux.Handler(r)
	if pattern == "" {
		return "", routeScope{}
	}
	return pattern, scopeOf(pattern)
}

// ---------- claim and pair: the public routes ----------

const (
	claimLimitPerSecret = 5  // tries per bootstrap secret per 10 minutes
	pairLimitPerCode    = 5  // tries per pairing code per 10 minutes
	publicLimitPerIP    = 30 // claim + pair tries per IP per 10 minutes
	publicLimitWindow   = 10 * time.Minute
	// what a claim or pair may store as the device's name and kind (runes): the apps send
	// their model names, and a public route shouldn't bound what the devices table holds
	deviceNameLimit = 128
	deviceKindLimit = 64
)

// rateLimiter counts tries per key in a window (claim and pair only; memory only).
type rateLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func (l *rateLimiter) allow(key string, max int, window time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	var kept []time.Time
	for _, t := range l.hits[key] {
		if now.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	if len(kept) >= max {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	// A flood of keys (one IPv6 prefix spends a 30-try bucket per address) must not wipe the
	// live counters with it: the spent ones go, and only a flood that keeps them all live
	// pushes past the hard cap — then the oldest go, which are the ones closest to spent.
	if len(l.hits) > 1024 {
		l.evict(now, window)
	}
	if len(l.hits) > 16384 {
		l.evictOldest(len(l.hits) - 8192)
	}
	return true
}

// evict drops the keys whose every hit is outside the window (the hits are kept in order, so
// the last is the newest).
func (l *rateLimiter) evict(now time.Time, window time.Duration) {
	cutoff := now.Add(-window)
	for k, ts := range l.hits {
		if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
			delete(l.hits, k)
		}
	}
}

// evictOldest drops the n keys whose newest hit is the oldest.
func (l *rateLimiter) evictOldest(n int) {
	type entry struct {
		key string
		at  time.Time
	}
	all := make([]entry, 0, len(l.hits))
	for k, ts := range l.hits {
		if len(ts) == 0 {
			all = append(all, entry{k, time.Time{}})
			continue
		}
		all = append(all, entry{k, ts[len(ts)-1]})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, e := range all[:n] {
		delete(l.hits, e.key)
	}
}

var publicTries = &rateLimiter{hits: map[string][]time.Time{}}

// authRoutes: claim (the first Owner device, with the bootstrap secret) and pair (a device
// with a pairing code). Both are public, rate-limited per secret, per code and per IP, and
// recorded in the audit.
func (a *API) authRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("POST /api/v1/auth/claim", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Secret string `json:"secret"`
			Name   string `json:"name"`
			Kind   string `json:"kind"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		ip := clientIP(r)
		if !publicTries.allow("ip:"+ip, publicLimitPerIP, publicLimitWindow) ||
			!publicTries.allow("secret:"+core.HashToken(strings.TrimSpace(req.Secret)), claimLimitPerSecret, publicLimitWindow) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts: wait a few minutes and try again"})
			return nil
		}
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server has no device auth"})
			return nil
		}
		// a claim and a pair are public routes: the name and kind are bounded before they're
		// stored, so neither can park a megabyte in the devices table
		name, kind := strings.TrimSpace(req.Name), strings.TrimSpace(req.Kind)
		if utf8.RuneCountInString(name) > deviceNameLimit || utf8.RuneCountInString(kind) > deviceKindLimit {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("the device name is at most %d characters, its kind %d", deviceNameLimit, deviceKindLimit)})
			return nil
		}
		d, token, err := a.e.Auth().Claim(strings.TrimSpace(req.Secret), name, kind, ip)
		if err != nil {
			switch {
			case errors.Is(err, core.ErrClaimed):
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			case errors.Is(err, core.ErrNotClaimed):
				writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return nil
		}
		writeJSON(w, 201, map[string]any{"device": d, "token": token})
		return nil
	})
	h("POST /api/v1/auth/pair", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Code string `json:"code"`
			Name string `json:"name"`
			Kind string `json:"kind"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		ip := clientIP(r)
		if !publicTries.allow("ip:"+ip, publicLimitPerIP, publicLimitWindow) ||
			!publicTries.allow("code:"+core.PairingCodeHash(req.Code), pairLimitPerCode, publicLimitWindow) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts: wait a few minutes and try again"})
			return nil
		}
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server has no device auth"})
			return nil
		}
		name, kind := strings.TrimSpace(req.Name), strings.TrimSpace(req.Kind)
		if utf8.RuneCountInString(name) > deviceNameLimit || utf8.RuneCountInString(kind) > deviceKindLimit {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("the device name is at most %d characters, its kind %d", deviceNameLimit, deviceKindLimit)})
			return nil
		}
		d, token, err := a.e.Auth().Pair(strings.TrimSpace(req.Code), name, kind, ip)
		if err != nil {
			msg := err.Error()
			if errors.Is(err, store.ErrNotFound) {
				// the store's bare "not found" is what the pairing screens show: say so plainly
				msg = "that isn't a valid pairing code"
			}
			writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
			return nil
		}
		writeJSON(w, 201, map[string]any{"device": d, "token": token})
		return nil
	})
}

// ---------- the Owner's device management (owner scope) ----------

func (a *API) deviceAdminRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	a.scoped(h, "POST /api/v1/auth/pair/code", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Scope   string   `json:"scope"`
			Caps    []string `json:"caps"`
			Minutes int      `json:"minutes"`
		}
		hash, err := readBodyForHash(r)
		defer closeBody(r) // (read at return: a spilled body deletes its temp file)
		if err != nil {
			return err
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Scope == "" {
			req.Scope = "device"
		}
		if req.Scope != "owner" && req.Scope != "device" {
			return errors.New("a code is device or owner")
		}
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server has no device auth"})
			return nil
		}
		// An Owner-scope code creates a new confirmer: handing one out needs a confirmation
		// like promoting a device does, or a single stolen Owner token walks the four-step
		// takeover (code → second Owner → confirm token → guarded routes). A Device-scope
		// code is a plain Owner action, the approve capability included: approve answers the
		// agents' approvals (POST /inbox/{id}/answer) and confirms nothing — the same rule as
		// PATCH /auth/devices/{id}.
		if req.Scope == "owner" && !a.consumeConfirm(w, r, knownHash(hash)) {
			return nil
		}
		if req.Minutes == 0 {
			req.Minutes = 10
		}
		if req.Minutes < 1 || req.Minutes > 60 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a pairing code lives 1 to 60 minutes"})
			return nil
		}
		ttl := time.Duration(req.Minutes) * time.Minute
		// the minter goes with the code (the store spends it when its device is revoked:
		// the codes it made die with it)
		code, err := a.e.Auth().NewPairingCode(req.Scope, req.Caps, ttl, deviceID(r))
		if err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "pair_code", req.Scope, "ok", clientIP(r))
		writeJSON(w, 201, map[string]any{"code": code, "scope": req.Scope, "caps": nonNil(req.Caps), "expires_at": time.Now().Add(ttl).UnixMilli()})
		return nil
	})
	a.scoped(h, "GET /api/v1/auth/devices", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		ds, err := a.st.AuthDevices()
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(ds))
		return nil
	})
	a.scoped(h, "PATCH /api/v1/auth/devices/{id}", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Name  *string   `json:"name"`
			Scope *string   `json:"scope"`
			Caps  *[]string `json:"caps"`
		}
		hash, err := readBodyForHash(r)
		defer closeBody(r) // (read at return: a spilled body deletes its temp file)
		if err != nil {
			return err
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		id := r.PathValue("id")
		if req.Scope != nil && *req.Scope != "owner" && *req.Scope != "device" {
			return errors.New("a device is owner or device")
		}
		old, err := a.st.AuthDevice(id)
		if err != nil {
			return err
		}
		if old.RevokedAt != 0 {
			return store.ErrNotFound
		}
		self := id == deviceID(r)
		promoted := req.Scope != nil && *req.Scope == "owner" && !old.IsOwner()
		demoted := req.Scope != nil && *req.Scope == "device" && old.IsOwner()
		approveLost := false
		if req.Caps != nil && old.CanApprove() {
			approveLost = !slices.Contains(*req.Caps, "approve")
		}
		// Owner-level power changes hands only with a confirmation (another Owner device or
		// the bootstrap secret): promoting a device creates a new confirmer, and taking an
		// Owner's power away — its scope, or its approve capability with what it approved —
		// from another Owner device must not be one stolen Owner token's to do (it would
		// strip every other Owner and keep the server). A device lowering itself needs none;
		// the last Owner can't lose its Owner scope at all (409 last_owner, checked in the
		// update's own transaction). Gaining approve is a plain Owner action: it answers the
		// agents' approvals and confirms nothing (the same rule as a pairing code's caps).
		if (promoted || (!self && old.IsOwner() && (demoted || approveLost))) && !a.consumeConfirm(w, r, knownHash(hash)) {
			return nil
		}
		// a device that loses power loses what it left behind with it, in the update's own
		// transaction: its codes would keep pairing new devices (Owner scope included), its
		// approvals would still run requests it never saw
		// (old is what the confirmation was decided on: a device changed in between — promoted
		// while this demotion was on its way — is a conflict, not a change without one)
		var ending []string // (its waiting cards end with its power: other Owners' modals close)
		if demoted || approveLost {
			if ending, err = a.st.PendingAuthConfirmationIDs(id); err != nil {
				return err
			}
		}
		d, err := a.st.UpdateAuthDevice(id, old, req.Name, req.Scope, req.Caps, demoted || approveLost)
		if errors.Is(err, store.ErrLastOwner) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "last_owner", "detail": "this is the server's last Owner device: pair or promote another Owner first"})
			return nil
		}
		if err != nil {
			return err
		}
		// the device's cached lookups go with the change: its new scope and caps apply at
		// once, not within the verify cache's window (and its live screens re-check)
		if a.e.Auth() != nil {
			a.e.Auth().InvalidateDeviceCache()
		}
		// a device that lost Owner access stops receiving what only Owners carry: its open
		// streams (the Operator's especially) close, and it reconnects within its new scope
		if old.IsOwner() && !d.IsOwner() {
			a.e.Hub().CloseDeviceDemoted(id)
			a.e.OperatorHub().CloseDeviceDemoted(id)
		}
		if !old.IsOwner() && d.IsOwner() {
			a.e.Hub().SetDeviceOwner(id, true) // (its open streams get Owner events, and it counts as an approver)
		}
		for _, cid := range ending {
			a.emitConfirmation(cid, "denied")
		}
		a.st.LogAuthAudit(deviceID(r), "device_update", id, "ok", clientIP(r))
		writeJSON(w, 200, d)
		return nil
	})
	// Revoke a device. Any paired device may revoke itself (signing out: no confirmation,
	// unless it is the last Owner — 409 last_owner, and its token keeps working). Revoking
	// another device is the Owner's, and revoking another Owner device needs a confirmation
	// (a stolen Owner token alone can't cut the Owner's other devices off).
	a.scoped(h, "POST /api/v1/auth/devices/{id}/revoke", "device", false, func(w http.ResponseWriter, r *http.Request) error {
		defer closeBody(r) // (read at return: the confirm may swap in a spilled body)
		id := r.PathValue("id")
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server has no device auth"})
			return nil
		}
		me := deviceFrom(r)
		if me == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "pair_required"})
			return nil
		}
		lastOwner := func() {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "last_owner", "detail": "this is the server's last Owner device: pair or promote another Owner first (or use `swbctl auth recover` on the server)"})
		}
		ending, err := a.st.PendingAuthConfirmationIDs(id) // (end with the device: other Owners' modals close)
		if err != nil {
			return err
		}
		defer func() {
			if a.revoked(id) {
				for _, cid := range ending {
					a.emitConfirmation(cid, "denied")
				}
			}
		}()
		if id == me.ID {
			// signing out: the device ends its own token (and what it left behind)
			if err := a.e.Auth().RevokeDevice(id, clientIP(r), true); err != nil {
				if errors.Is(err, store.ErrLastOwner) {
					lastOwner()
					return nil
				}
				return err
			}
			writeJSON(w, 200, map[string]any{"ok": true})
			return nil
		}
		if !me.IsOwner() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this needs an Owner device"})
			return nil
		}
		// A device that can't be read is not revoked (fail closed, not on a DB error).
		d, err := a.st.AuthDevice(id)
		if err != nil {
			return err
		}
		if d.RevokedAt != 0 {
			return store.ErrNotFound
		}
		confirmed := false
		if d.IsOwner() {
			if !a.consumeConfirm(w, r, a.bodyHash(w, r)) {
				return nil
			}
			confirmed = true
		}
		if err := a.e.Auth().RevokeDevice(id, clientIP(r), confirmed); err != nil {
			if errors.Is(err, store.ErrLastOwner) {
				lastOwner()
				return nil
			}
			return err
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		return nil
	})
	a.scoped(h, "GET /api/v1/auth/audit", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		entries, err := a.st.AuthAudit(200)
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(entries))
		return nil
	})
}

// revoked says whether the device's record is revoked now.
func (a *API) revoked(id string) bool {
	d, err := a.st.AuthDevice(id)
	return err == nil && d.RevokedAt != 0
}

// deviceID is the requesting device's id ("" for a request the middleware didn't pair).
func deviceID(r *http.Request) string {
	if d := deviceFrom(r); d != nil {
		return d.ID
	}
	return ""
}

// grantAllowed is the push/PR grant check every route that takes a store.Grant from its body
// runs: a message's grant hands the agent repository access, an Owner's to give — a paired
// Device-scope device is refused it on every such route, not just /messages. An unpaired
// caller is served as the middleware serves it: optional and grace keep old clients on their
// pre-hardening reach, grant included (access-decisions.md records that).
func (a *API) grantAllowed(w http.ResponseWriter, r *http.Request, g store.Grant) bool {
	if d := deviceFrom(r); d != nil && !d.IsOwner() && (g.Push || g.PR) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "a message's push or pull-request grant needs an Owner device"})
		return false
	}
	return true
}

// ---------- confirmations: the cards an Owner answers on another device ----------

func (a *API) confirmRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	// POST /auth/confirm: an Owner (or the bootstrap secret) issues a confirm token for a
	// request another device is about to make: bound to its method, path and body hash. The
	// issuance is recorded as an "issued" card (the audit trail, and its issuer can cancel
	// it): nobody answers it, its id runs nothing, and it expires with the token.
	h("POST /api/v1/auth/confirm", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Purpose    string `json:"purpose"`
			Method     string `json:"method"`
			Path       string `json:"path"`
			BodySHA256 string `json:"body_sha256"`
			Secret     string `json:"secret"` // the bootstrap secret, when no Owner device is around
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		d := deviceFrom(r)
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "confirming needs an Owner device or the bootstrap secret"})
			return nil
		}
		// The bootstrap secret, given explicitly, confirms whatever device is present: the
		// token it issues binds to no device, so any Owner device's request may carry it.
		secret := strings.TrimSpace(req.Secret)
		if secret != "" {
			ip := clientIP(r)
			if !publicTries.allow("confirm-ip:"+ip, publicLimitPerIP, publicLimitWindow) ||
				!publicTries.allow("confirm-secret:"+core.HashToken(secret), claimLimitPerSecret, publicLimitWindow) {
				writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts: wait a few minutes and try again"})
				return nil
			}
			if !a.e.Auth().CheckBootstrap(secret) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "the bootstrap secret is not this server's"})
				return nil
			}
		} else if d == nil || !d.IsOwner() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "confirming needs an Owner device or the bootstrap secret"})
			return nil
		}
		if req.Method == "" || req.Path == "" {
			return errors.New("send the method and path of the request to confirm")
		}
		id := store.NewID("cf")
		device := ""
		if secret == "" && d != nil {
			device = d.ID
		}
		method, path := strings.ToUpper(req.Method), CanonicalTarget(strings.TrimSpace(req.Path))
		token := core.NewDeviceToken() // sbd_ + 64 hex: the confirm token's shape
		if err := a.st.IssueConfirmation(id, device, strings.TrimSpace(req.Purpose), method, path, strings.TrimSpace(req.BodySHA256), store.AuthTokenHash(token)); err != nil {
			return err
		}
		actor := device
		if secret != "" {
			actor = "secret" // the audit shows who raised it: the bootstrap secret, not "no device"
		}
		a.st.LogAuthAudit(actor, "confirm_issue", id, "ok", clientIP(r))
		writeJSON(w, 201, map[string]any{"confirmation_id": id, "token": token, "expires_at": time.Now().Add(2 * time.Minute).UnixMilli()})
		return nil
	})
	a.scoped(h, "GET /api/v1/auth/confirmations", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		cs, err := a.st.AuthConfirmations(r.URL.Query().Get("status") == "pending")
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		for i := range cs {
			if cs[i].Status == "pending" && cs[i].ExpiresAt < now {
				cs[i].Status = "expired" // (as the single card's route: the store marks it lazily)
			}
		}
		if st := r.URL.Query().Get("status"); st != "" {
			kept := cs[:0]
			for _, c := range cs {
				if c.Status == st {
					kept = append(kept, c)
				}
			}
			cs = kept
		}
		writeJSON(w, 200, nonNil(cs))
		return nil
	})
	// One card, for the device that raised it to poll while it waits (instead of sending the
	// guarded request again and again): its status says when to send the request, once.
	a.scoped(h, "GET /api/v1/auth/confirmations/{id}", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		c, err := a.st.AuthConfirmation(r.PathValue("id"))
		if err != nil {
			return err
		}
		if c.Status == "pending" && c.ExpiresAt < time.Now().UnixMilli() {
			c.Status = "expired" // (the store marks it lazily; the poller learns it now)
		}
		writeJSON(w, 200, c)
		return nil
	})
	a.scoped(h, "POST /api/v1/auth/confirmations", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Purpose    string `json:"purpose"`
			Method     string `json:"method"`
			Path       string `json:"path"`
			BodySHA256 string `json:"body_sha256"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		id := store.NewID("cf")
		c, err := a.st.RaiseAuthConfirmation(id, deviceID(r), strings.TrimSpace(req.Purpose), strings.ToUpper(req.Method), CanonicalTarget(strings.TrimSpace(req.Path)), strings.TrimSpace(req.BodySHA256), 10*time.Minute, maxPendingConfirmations)
		if errors.Is(err, store.ErrTooManyPending) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": fmt.Sprintf("this device already has %d changes waiting for approval: answer or cancel one first", maxPendingConfirmations)})
			return nil
		}
		if err != nil {
			return err
		}
		a.emitConfirmation(id, "pending")
		// approvers_online: the other Owner devices with an open stream (an older app among
		// them lists the card without a modal; 0: the raising device says so, and points at
		// the bootstrap secret)
		writeJSON(w, 201, map[string]any{"confirmation_id": id, "expires_at": c.ExpiresAt,
			"approvers_online": a.e.Hub().OwnerDevicesOnline(deviceID(r))})
		return nil
	})
	a.scoped(h, "POST /api/v1/auth/confirmations/{id}/answer", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Approve bool `json:"approve"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		id := r.PathValue("id")
		c, err := a.st.AuthConfirmation(id)
		if err != nil {
			return err
		}
		// answered on a different device than the one that raised it
		if c.DeviceID != "" && c.DeviceID == deviceID(r) {
			return errors.New("a confirmation is answered on another device than the one that raised it")
		}
		if _, err := a.st.AnswerAuthConfirmation(id, deviceID(r), req.Approve); err != nil {
			return err
		}
		answer := map[bool]string{true: "approved", false: "denied"}[req.Approve]
		a.st.LogAuthAudit(deviceID(r), "confirm_answer", id, answer, clientIP(r))
		a.emitConfirmation(id, answer)
		writeJSON(w, 200, map[string]any{"ok": true})
		return nil
	})
	// A pending confirmation, cancelled by the device that raised it (a secret-issued card
	// belongs to no device, so any Owner may cancel it). Another Owner denies instead: the
	// answer route above.
	a.scoped(h, "DELETE /api/v1/auth/confirmations/{id}", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if err := a.st.CancelAuthConfirmation(id, deviceID(r)); err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "confirm_cancel", id, "ok", clientIP(r))
		a.emitConfirmation(id, "cancelled")
		writeJSON(w, 200, map[string]any{"ok": true})
		return nil
	})
	// End the optional or grace period now (the swbctl auth enforce verb's API route: an
	// Owner doesn't wait for the last unpaired device to pair). Unpaired requests are
	// refused from the next one on; paired devices are untouched.
	a.scoped(h, "POST /api/v1/auth/enforce", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		if a.e.Auth() == nil {
			return errors.New("this server has no device auth")
		}
		if err := a.e.Auth().SetMode(core.AuthModeEnforced); err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "auth", "enforce", core.AuthModeEnforced, clientIP(r))
		writeJSON(w, 200, map[string]any{"ok": true, "mode": core.AuthModeEnforced})
		return nil
	})
}

// securityInfo is /whoami's security object: what a client needs to decide between claiming,
// pairing and going straight in (the appendix: /whoami.security routes claim/pair), and for a
// paired caller its own device — id, name, scope and caps as the server has them now (the
// clients take their scope from here on every /whoami, not from what pairing returned: a
// promotion or demotion since shows at once). An unpaired caller gets no "device".
func (a *API) securityInfo(r *http.Request) map[string]any {
	out := map[string]any{"mode": "none", "claimed": false, "grace_until": int64(0), "grace_expired": false, "claim_available": false}
	am := a.e.Auth()
	if am == nil {
		return out // auth wasn't initialised (the test engines): nothing to pair against
	}
	out["mode"] = am.Mode()
	// fail closed: a store that can't be read doesn't advertise a claim path (the claim
	// route itself still checks the secret; this only hides the affordance)
	claimed := true
	if n, err := a.st.CountAuthOwners(); err == nil {
		claimed = n > 0
	}
	out["claimed"] = claimed
	out["claim_available"] = !claimed
	if g := am.GraceUntil(); g > 0 {
		out["grace_until"] = g
	}
	out["grace_expired"] = am.GraceExpired()
	if d := deviceFrom(r); d != nil {
		caps := d.Caps
		if caps == nil {
			caps = []string{}
		}
		out["device"] = map[string]any{"id": d.ID, "name": d.Name, "scope": d.Scope, "caps": caps}
	}
	return out
}

// clientIP is the request's address, for the audit and the claim/pair rate limits. Behind
// the documented tailscale serve front door — a local reverse proxy — every remote device
// arrives as loopback, and the proxy's X-Forwarded-For carries the real client. It is read
// only from a loopback connection (a remote caller's header is ignored), and only its last
// entry counts: the one the local proxy appended. The entries before it are whatever the
// client sent — a proxy that appends (nginx's $proxy_add_x_forwarded_for, Go's ReverseProxy)
// keeps them — so trusting the first would let any caller pick its own address, spending
// another's rate-limit budget or writing what it likes into the audit.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		vals := r.Header.Values("X-Forwarded-For")
		last := ""
		if len(vals) > 0 {
			parts := strings.Split(vals[len(vals)-1], ",")
			last = parts[len(parts)-1]
		}
		if fwd := strings.TrimSpace(last); fwd != "" {
			if h, _, err := net.SplitHostPort(fwd); err == nil {
				fwd = h
			}
			if net.ParseIP(fwd) != nil {
				return fwd
			}
		}
	}
	return host
}

// warnUnpaired records unpaired activity during the optional and grace periods, at most
// hourly (the grace banner reads the audit; the log ring gets one line an hour).
func (a *API) warnUnpaired(mode string, r *http.Request) {
	a.unpaired.mu.Lock()
	due := time.Since(a.unpaired.at) >= time.Hour
	if due {
		// (moved only when it fires: steady traffic must not push the hourly line away)
		a.unpaired.at = time.Now()
	}
	a.unpaired.mu.Unlock()
	if !due {
		return
	}
	fmt.Fprintf(a.e.Log(), "switchboard: unpaired %s %s served while the server is %s — pair this device (Settings → Security on an Owner device), or `swbctl auth enforce` to end the period\n", r.Method, r.URL.Path, mode)
	a.st.LogAuthAudit("unpaired", "unpaired_"+mode, r.Method+" "+r.URL.Path, "served", clientIP(r))
}
