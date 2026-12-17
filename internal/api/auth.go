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
				defer r.Body.Close() // (the spilled confirm body goes with the request)
				return fn(w, r)
			}
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this change needs an Owner device"})
			return nil
		}
		ok := a.consumeConfirm(w, r)
		// the body the confirm hash spilled to disk goes whether the request runs or not:
		// the server closes the body it captured before the swap, not this one
		defer r.Body.Close()
		if !ok {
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
	if dev, expired, ok, err := a.st.ConfirmTokenDevice(store.AuthTokenHash(tok)); err == nil && ok && !expired && dev != "" && dev == deviceID(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "a device cannot confirm its own change: another Owner device (or the bootstrap secret) must confirm"})
		return false
	}
	if _, err := a.st.ConsumeConfirmToken(store.AuthTokenHash(tok), r.Method, confirmTarget(r), hash); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return false
	}
	return true
}

// confirmTarget is the request's canonical target: its path and query with the query's keys
// sorted, every value kept and escaped the way net/url encodes it (the vectors in
// docs/site/reference/client-contract.md are the contract; clients compute this themselves).
// A confirm token or card is bound to it: two requests with the same path but a different
// query — DELETE /machines/{id} and DELETE /machines/{id}?force=1 — are different requests,
// and an approval for one doesn't run the other.
func confirmTarget(r *http.Request) string {
	return CanonicalTarget(r.URL.Path + "?" + r.URL.RawQuery)
}

// CanonicalTarget normalises a target ("path", "path?query" or "path?query#fragment" — the
// fragment never reaches the server) the way confirmTarget does, so what a client sends when
// it raises a card and what the server computes when the request runs agree. It is idempotent:
// canonical(canonical(x)) == canonical(x), which is what lets a client send its own canonical
// form to the card-raise route and have the server's re-normalisation land on the same string.
// Every value of every key is kept (?a=1&a=2 is not ?a=1) and values are escaped, so two
// different queries can't normalise to one target. Exported because swbctl (internal/cli)
// binds its confirms with this same function — the vectors in
// docs/site/reference/client-contract.md are the contract for the other clients.
func CanonicalTarget(target string) string {
	path, query, _ := strings.Cut(target, "?")
	query = strings.SplitN(query, "#", 2)[0]
	if query == "" {
		return path
	}
	vals, err := url.ParseQuery(query)
	if err != nil || len(vals) == 0 {
		return target // not parseable (or empty): bind it exactly as sent
	}
	return path + "?" + vals.Encode()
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
	if c.DeviceID != deviceID(r) || c.Method != r.Method || c.Path != confirmTarget(r) || c.BodySHA256 != bodyHash {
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
			if a.unpairedRefused(w, r, pattern, mode) {
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if mode == core.AuthModeLocked {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server is locked until it is claimed: claim it with the bootstrap secret printed on the server's terminal"})
			return
		}
		if sc.scope == "owner" && !d.IsOwner() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this needs an Owner device"})
			return
		}
		next.ServeHTTP(w, r.WithContext(withDevice(r.Context(), d)))
	})
}

// unpairedRefused answers what an unpaired caller is refused, reporting whether the request
// was answered (true: written, stop). The hardening's own admin surface is refused in every
// mode — no released client calls it, so optional and grace serve old clients on the
// pre-hardening owner routes only. Enforced refuses everything: old clients must pair.
// Optional and grace pass the rest through, warned (once per window): an upgraded server's
// old clients keep their daily use working until the operator ends it (`swbctl auth enforce`,
// or the Owner's route). The planned end (grace_until, 14 days after the claim) is a banner's
// date, not a cutoff: nothing ends the grace by itself, and nothing serves fewer paired
// devices after it than before.
func (a *API) unpairedRefused(w http.ResponseWriter, r *http.Request, pattern, mode string) bool {
	const detail = "this server needs a paired device: claim it with the bootstrap secret, or pair with a code (Settings → Security on an Owner device)"
	if isAdminRoute(pattern) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "pair_required", "detail": detail})
		return true
	}
	if mode != core.AuthModeOptional && mode != core.AuthModeGrace {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "pair_required", "detail": detail})
		return true
	}
	a.warnUnpaired(mode, r)
	return false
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
		if err != nil {
			return err
		}
		defer r.Body.Close() // (a spilled body goes with the request: the server closes the original)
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
		// code — a phone's, approvals included — is a plain Owner action.
		if req.Scope == "owner" && !a.consumeConfirmBytes(w, r, hash) {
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
		if err != nil {
			return err
		}
		defer r.Body.Close() // (a spilled body goes with the request: the server closes the original)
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
		// Handing out Owner-level access needs a confirmation: promoting a device to Owner
		// or giving it the approve capability creates a new confirmer, and a stolen Owner
		// token alone must not be able to (the four-step takeover). Demoting the last Owner
		// needs one too: the server would be left without an Owner but the one doing it.
		if req.Scope != nil || req.Caps != nil {
			promoted := req.Scope != nil && *req.Scope == "owner" && !old.IsOwner()
			approveGained := false
			if req.Caps != nil && !old.CanApprove() {
				for _, c := range *req.Caps {
					if c == "approve" {
						approveGained = true
					}
				}
			}
			// a device that loses power loses what it left behind with it: its codes would
			// keep pairing new devices (Owner scope included), its approvals would still run
			// requests it never saw. Ended before the update: if the update fails the device
			// keeps its power but no leftovers (fail closed, a retry ends them); the other
			// order would leave a demoted device's codes alive with no retry that spends them.
			approveLost := false
			if req.Caps != nil && old.CanApprove() {
				approveLost = true
				for _, c := range *req.Caps {
					if c == "approve" {
						approveLost = false
						break
					}
				}
			}
			demoted := (req.Scope != nil && *req.Scope == "device" && old.IsOwner()) || approveLost
			lastOwner := false
			if req.Scope != nil && *req.Scope == "device" && old.IsOwner() {
				n, err := a.st.CountAuthOwners()
				if err != nil {
					return err
				}
				lastOwner = n <= 1
			}
			if (promoted || approveGained || lastOwner) && !a.consumeConfirmBytes(w, r, hash) {
				return nil
			}
			if demoted {
				if err := a.st.EndDeviceAccess(id); err != nil {
					return err
				}
			}
		}
		d, err := a.st.UpdateAuthDevice(id, req.Name, req.Scope, req.Caps)
		if err != nil {
			return err
		}
		// the device's cached lookups go with the change: its new scope and caps apply at
		// once, not within the verify cache's window
		if a.e.Auth() != nil {
			a.e.Auth().InvalidateDeviceCache()
		}
		// a device that lost Owner access stops receiving what only Owners carry: its open
		// streams (the Operator's especially) close, and it reconnects within its new scope
		if old.IsOwner() && !d.IsOwner() {
			a.e.Hub().CloseDeviceDemoted(id)
			a.e.OperatorHub().CloseDeviceDemoted(id)
		}
		a.st.LogAuthAudit(deviceID(r), "device_update", id, "ok", clientIP(r))
		writeJSON(w, 200, d)
		return nil
	})
	a.scoped(h, "POST /api/v1/auth/devices/{id}/revoke", "owner", false, func(w http.ResponseWriter, r *http.Request) error {
		defer r.Body.Close() // (a body the caller sent goes with the request)
		id := r.PathValue("id")
		if id == deviceID(r) {
			return errors.New("this device can't revoke itself")
		}
		if a.e.Auth() == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this server has no device auth"})
			return nil
		}
		// revoking an Owner device needs a confirmation (another Owner device or the
		// bootstrap secret): a stolen Owner token alone can't cut the Owner's other
		// devices off. Device-scope revocations need none. A device that can't be read
		// is not revoked (fail closed, not on a DB error).
		d, err := a.st.AuthDevice(id)
		if err != nil {
			return err
		}
		confirmed := false
		if d.IsOwner() {
			if !a.consumeConfirm(w, r) {
				return nil
			}
			confirmed = true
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
		method, path := strings.ToUpper(req.Method), CanonicalTarget(strings.TrimSpace(req.Path))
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
		if _, err := a.st.CreateAuthConfirmation(id, deviceID(r), strings.TrimSpace(req.Purpose), strings.ToUpper(req.Method), CanonicalTarget(strings.TrimSpace(req.Path)), strings.TrimSpace(req.BodySHA256), 10*time.Minute); err != nil {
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
	return out
}

// clientIP is the request's address, for the audit and the claim/pair rate limits. Behind
// the documented tailscale serve front door — a local reverse proxy — every remote device
// arrives as loopback, and the proxy's X-Forwarded-For carries the real client: taken only
// from a loopback connection, so a remote caller's header is ignored (it could spend
// another device's rate-limit budget or poison the audit).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if fwd := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); fwd != "" {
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
	a.unpaired.at = time.Now()
	a.unpaired.mu.Unlock()
	if !due {
		return
	}
	fmt.Fprintf(a.e.Log(), "switchboard: unpaired %s %s served while the server is %s — pair this device (Settings → Security on an Owner device), or `swbctl auth enforce` to end the period\n", r.Method, r.URL.Path, mode)
	a.st.LogAuthAudit("unpaired", "unpaired_"+mode, r.Method+" "+r.URL.Path, "served", clientIP(r))
}
