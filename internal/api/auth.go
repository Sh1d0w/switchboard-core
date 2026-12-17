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
	"os"
	"strings"
	"sync"
	"time"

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
	h(pattern, a.confirmGuard(confirm, fn))
}

// confirmGuard checks the confirm token an owner+confirm route needs: X-Switchboard-Confirm,
// single use, bound to the method, path and the request's body hash.
func (a *API) confirmGuard(confirm bool, fn func(http.ResponseWriter, *http.Request) error) func(http.ResponseWriter, *http.Request) error {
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
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this change needs an Owner device"})
			return nil
		}
		if !a.consumeConfirm(w, r) {
			return nil
		}
		return fn(w, r)
	}
}

// consumeConfirm checks and consumes the request's confirm credential — a token from another
// Owner device or the bootstrap secret, or a card this device raised and another approved
// (routes that need one only in some cases — revoking or demoting the last Owner device —
// check it themselves). It writes the answer when it is missing or wrong.
func (a *API) consumeConfirm(w http.ResponseWriter, r *http.Request) bool {
	hash, err := readBodyForHash(r)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errBodyTooLarge) {
			code = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return false
	}
	return a.consumeConfirmBytes(w, r, hash)
}

// consumeConfirmBytes is consumeConfirm with the request's body already read (the handler
// decoded it): the credential must match the body's hash, so the body it was read from is
// what gets hashed. The header carries either a confirm token (sbd_…) or a confirmation
// card's id (cf…): the card goes on once another device approved it.
func (a *API) consumeConfirmBytes(w http.ResponseWriter, r *http.Request, hash string) bool {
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
	// A device can't confirm its own change (the approved design): a token issued by a device
	// rides only on another device's request. The bootstrap secret issues no device's token,
	// so its tokens confirm for any Owner device. Checked before the token is consumed, so a
	// refused self-confirm leaves the token usable by the device it was meant for.
	if dev, ok, err := a.st.ConfirmTokenDevice(store.AuthTokenHash(tok)); err == nil && ok && dev != "" && dev == deviceID(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "a device cannot confirm its own change: another Owner device (or the bootstrap secret) must confirm"})
		return false
	}
	if _, err := a.st.ConsumeConfirmToken(store.AuthTokenHash(tok), r.Method, r.URL.Path, hash); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return false
	}
	return true
}

// consumeConfirmation runs a guarded request against a confirmation card: raised by this
// device, bound to this method, path and body, and approved on another device. While it
// waits for the answer the request is refused confirm_pending (409), so the client retries;
// the card runs the request once.
func (a *API) consumeConfirmation(w http.ResponseWriter, r *http.Request, id, bodyHash string) bool {
	c, err := a.st.AuthConfirmation(id)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation is not valid"})
		return false
	}
	if c.DeviceID != deviceID(r) || c.Method != r.Method || c.Path != r.URL.Path || c.BodySHA256 != bodyHash {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation is bound to another request"})
		return false
	}
	switch {
	case c.Status == "used":
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation was already used"})
	case c.Status == "denied":
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "another Owner device denied this change"})
	case c.Status == "cancelled":
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation was cancelled"})
	case c.Status == "pending" && c.ExpiresAt < time.Now().UnixMilli():
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation has expired"})
	case c.Status == "pending":
		writeJSON(w, http.StatusConflict, map[string]any{"error": "confirm_pending", "detail": "waiting for another Owner device to approve", "confirmation_id": c.ID})
	case c.Status == "approved" && c.ExpiresAt < time.Now().UnixMilli():
		// the approval is as old as the card: a stale approval runs nothing
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation has expired"})
	case c.Status != "approved":
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation has expired"})
	default:
		used, err := a.st.UseAuthConfirmation(c.ID)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return false
		}
		if !used {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "this confirmation was already used"})
			return false
		}
		return true
	}
	return false
}

// The body a confirm guard hashes: up to hashBodyMem it stays in memory, larger ones (the
// contract's biggest upload is PUT /server/update/{file}) spill to a temp file the handler
// reads back and the server's close of the body deletes, and past hashBodyMax the request is
// refused rather than confirmed from truncated bytes.
const (
	hashBodyMem = 32 << 20
	hashBodyMax = 512 << 20
)

var errBodyTooLarge = errors.New("this request's body is too large to confirm")

// tempBody is a spilled request body: the handler reads it back from the file, and the close
// the server always does after the handler deletes the file.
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
// and hasn't one (the clients open their pairing screen on it).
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
			if d, _ := a.e.Auth().VerifyDevice(bearerToken(r)); d != nil {
				r = r.WithContext(withDevice(r.Context(), d))
			}
			next.ServeHTTP(w, r)
			return
		}
		mode := a.e.Auth().Mode()
		d, _ := a.e.Auth().VerifyDevice(bearerToken(r))
		if d == nil {
			if isAdminRoute(pattern) {
				// the hardening's own admin surface: no released client calls it, so an
				// unpaired caller is refused it in every mode — optional and grace serve old
				// clients on the pre-hardening owner routes only
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "pair_required", "detail": "this server needs a paired device: claim it with the bootstrap secret, or pair with a code (Settings → Security on an Owner device)"})
				return
			}
			switch {
			case mode == core.AuthModeOptional:
				// an upgraded server before its first claim: its old clients keep working
				a.warnUnpaired(mode, r)
				next.ServeHTTP(w, r)
				return
			case mode == core.AuthModeGrace && !a.e.Auth().GraceExpired():
				// the grace period: old clients keep their daily use working until the
				// operator ends it (the plan: never auto-ended before the rollout)
				a.warnUnpaired(mode, r)
				next.ServeHTTP(w, r)
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "pair_required", "detail": "this server needs a paired device: claim it with the bootstrap secret, or pair with a code (Settings → Security on an Owner device)"})
			return
		}
		if mode == core.AuthModeLocked {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server is locked until it is claimed: claim it with the bootstrap secret printed on the server's terminal"})
			return
		}
		if mode == core.AuthModeGrace && !d.IsOwner() && a.e.Auth().GraceExpired() {
			// the grace period's planned end has passed: only Owner devices go on
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "the grace period has ended: pair this device again with an Owner device"})
			return
		}
		if sc.scope == "owner" && !d.IsOwner() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this needs an Owner device"})
			return
		}
		next.ServeHTTP(w, r.WithContext(withDevice(r.Context(), d)))
	})
}

// resolveScope is the request's route's scope and the registered pattern it matched ("" and
// none when the route has no scope: a new route the contract test fails on). The request's
// path carries the values, so the patterns are matched here — the mux sets r.Pattern only
// once it routes, which is after this middleware. A HEAD request answers the GET route (the
// mux routes it that way).
func (a *API) resolveScope(r *http.Request) (string, routeScope) {
	pattern := r.Method + " " + r.URL.Path
	sc := scopeOf(pattern)
	if sc.scope == "" && r.Method == "HEAD" {
		pattern = "GET " + r.URL.Path
		sc = scopeOf(pattern)
	}
	if sc.scope != "" {
		return pattern, sc
	}
	// a parameterised route: find the registered pattern it matches
	scopes.mu.RLock()
	defer scopes.mu.RUnlock()
	for p, s := range scopes.m {
		if m, path, ok := strings.Cut(p, " "); ok && (m == r.Method || (m == "GET" && r.Method == "HEAD")) && patternMatch(path, r.URL.Path) {
			return p, s
		}
	}
	return "", routeScope{}
}

// patternMatch is a registered pattern ("/api/v1/files/{path...}") against a request path,
// with the mux's wildcard rules: {name} matches one segment, a trailing {name...} matches
// zero or more (the mux routes /a/b and /a/b/ to /a/b/{x...} alike).
func patternMatch(pattern, path string) bool {
	ps, pp := strings.Split(pattern, "/"), strings.Split(path, "/")
	for i, seg := range ps {
		if i == len(ps)-1 && len(seg) > 4 && seg[0] == '{' && strings.HasSuffix(seg, "...}") {
			return true // {name...}: zero or more segments
		}
		if i >= len(pp) {
			return false
		}
		if len(seg) > 1 && seg[0] == '{' && seg[len(seg)-1] == '}' {
			continue // {name}: one segment, any value
		}
		if seg != pp[i] {
			return false
		}
	}
	return len(ps) == len(pp)
}

// ---------- claim and pair: the public routes ----------

const (
	claimLimitPerSecret = 5  // tries per bootstrap secret per 10 minutes
	pairLimitPerCode    = 5  // tries per pairing code per 10 minutes
	publicLimitPerIP    = 30 // claim + pair tries per IP per 10 minutes
	publicLimitWindow   = 10 * time.Minute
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
	if len(l.hits) > 4096 { // (a flood of keys: keep the window bounded)
		l.hits = map[string][]time.Time{}
	}
	return true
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
		d, token, err := a.e.Auth().Claim(strings.TrimSpace(req.Secret), strings.TrimSpace(req.Name), strings.TrimSpace(req.Kind), ip)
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
		d, token, err := a.e.Auth().Pair(strings.TrimSpace(req.Code), strings.TrimSpace(req.Name), strings.TrimSpace(req.Kind), ip)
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
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Scope == "" {
			req.Scope = "device"
		}
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server has no device auth"})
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
		code, err := a.e.Auth().NewPairingCode(req.Scope, req.Caps, ttl)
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
		// demoting the last Owner device needs a confirmation (consumed here, bound to
		// this method, path and body)
		if req.Scope != nil && *req.Scope == "device" {
			d, err := a.st.AuthDevice(id)
			if err != nil {
				return err
			}
			if d.IsOwner() {
				n, err := a.st.CountAuthOwners()
				if err != nil {
					return err
				}
				if n <= 1 && !a.consumeConfirmBytes(w, r, hash) {
					return nil
				}
			}
		}
		d, err := a.st.UpdateAuthDevice(id, req.Name, req.Scope, req.Caps)
		if err != nil {
			return err
		}
		a.st.LogAuthAudit(deviceID(r), "device_update", id, "ok", clientIP(r))
		writeJSON(w, 200, d)
		return nil
	})
	a.scoped(h, "POST /api/v1/auth/devices/{id}/revoke", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if id == deviceID(r) {
			return errors.New("this device can't revoke itself")
		}
		// revoking the last Owner device needs a confirmation (consumed here, bound to
		// this method, path and body)
		confirmed := false
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server has no device auth"})
			return nil
		}
		if d, err := a.st.AuthDevice(id); err == nil && d.IsOwner() {
			if n, err := a.st.CountAuthOwners(); err == nil && n <= 1 {
				if !a.consumeConfirm(w, r) {
					return nil
				}
				confirmed = true
			}
		}
		if err := a.e.Auth().RevokeDevice(id, clientIP(r), confirmed); err != nil {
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

// deviceID is the requesting device's id ("" for a request the middleware didn't pair).
func deviceID(r *http.Request) string {
	if d := deviceFrom(r); d != nil {
		return d.ID
	}
	return ""
}

// ---------- confirmations: the cards an Owner answers on another device ----------

func (a *API) confirmRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	// POST /auth/confirm: an Owner (or the bootstrap secret) issues a confirm token for a
	// request another device is about to make: bound to its method, path and body hash.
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
		method, path := strings.ToUpper(req.Method), req.Path
		if _, err := a.st.CreateAuthConfirmation(id, device, strings.TrimSpace(req.Purpose), method, path, strings.TrimSpace(req.BodySHA256), 10*time.Minute); err != nil {
			return err
		}
		token := core.NewDeviceToken() // sbd_ + 64 hex: the confirm token's shape
		if err := a.st.IssueConfirmToken(store.AuthTokenHash(token), id, device, method, path, strings.TrimSpace(req.BodySHA256)); err != nil {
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
		cs, err := a.st.AuthConfirmations()
		if err != nil {
			return err
		}
		writeJSON(w, 200, nonNil(cs))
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
		if _, err := a.st.CreateAuthConfirmation(id, deviceID(r), strings.TrimSpace(req.Purpose), strings.ToUpper(req.Method), req.Path, strings.TrimSpace(req.BodySHA256), 10*time.Minute); err != nil {
			return err
		}
		writeJSON(w, 201, map[string]any{"confirmation_id": id})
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
		a.st.LogAuthAudit(deviceID(r), "confirm_answer", id, map[bool]string{true: "approved", false: "denied"}[req.Approve], clientIP(r))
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
// pairing and going straight in (the appendix: /whoami.security routes claim/pair).
func (a *API) securityInfo() map[string]any {
	out := map[string]any{"mode": "none", "claimed": false, "grace_until": int64(0), "grace_expired": false, "claim_available": false}
	am := a.e.Auth()
	if am == nil {
		return out // auth wasn't initialised (the test engines): nothing to pair against
	}
	out["mode"] = am.Mode()
	claimed := false
	if n, err := a.st.CountAuthOwners(); err == nil {
		claimed = n > 0
	}
	out["claimed"] = claimed
	out["claim_available"] = !claimed
	if g := am.GraceUntil(); g > 0 {
		out["grace_until"] = g
	}
	out["grace_expired"] = am.GraceExpired()
	return out
}

// clientIP is the request's address, for the audit.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// warnUnpaired records unpaired activity during the optional and grace periods, at most
// hourly (the grace banner reads the audit; the log ring gets one line an hour).
func (a *API) warnUnpaired(mode string, r *http.Request) {
	a.unpaired.mu.Lock()
	due := time.Since(a.unpaired.at) >= time.Hour
	a.unpaired.at = time.Now()
	a.unpaired.mu.Unlock()
	if !due {
		return
	}
	fmt.Fprintf(a.e.Log(), "switchboard: unpaired %s %s served while the server is %s — pair this device (Settings → Security on an Owner device), or `swbctl auth enforce` to end the period\n", r.Method, r.URL.Path, mode)
	a.st.LogAuthAudit("unpaired", "unpaired_"+mode, r.Method+" "+r.URL.Path, "served", clientIP(r))
}
