package core

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Device auth (docs/site/concepts/security-model.md): every client device pairs and gets its
// own token; a bootstrap secret (printed once on the server's terminal, kept in a 0600 file)
// claims ownership and stands in for a confirmation when no second Owner device is around.
//
// Token and code shapes:
//
//	device token      sbd_ + 64 hex (32 random bytes), shown once, stored as a SHA-256 hash
//	pairing code      8 Crockford base32 chars (no I, L, O, U), shown XXXX-XXXX, single use,
//	                  10 minutes, stored as a hash; carries the access the device gets
//	bootstrap secret  SBO- + 4 groups of 4 Crockford chars (80 bits); printed to the terminal
//	                  (never the log ring), kept in <data>/bootstrap-secret (0600), stored hashed
//	vault key (.sbvk) sbvk1- + base32 of the 32 key bytes with a 2-byte checksum, 11 groups of 5

// crockford is Crockford's base32 alphabet: no I, L, O or U, so codes can't be misread.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// randomBytes is crypto/rand, panicking only if it fails (it doesn't on the supported systems).
func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// crockfordString encodes n random bytes as n*8/5 Crockford base32 chars (n a multiple of
// 5, so the bits fill whole chars: 5 bytes give a pairing code's 8, 10 a secret's 16).
func crockfordString(n int) string {
	b := randomBytes(n)
	out := make([]byte, 0, n*8/5)
	var acc uint32
	bits := 0
	for _, by := range b {
		acc = acc<<8 | uint32(by)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out = append(out, crockford[(acc>>uint(bits))&31])
		}
	}
	return string(out)
}

// NewDeviceToken makes a device token: sbd_ + 64 hex.
func NewDeviceToken() string { return "sbd_" + hex.EncodeToString(randomBytes(32)) }

// NewPairingCode makes a pairing code's text: 8 Crockford chars as XXXX-XXXX.
func NewPairingCode() string {
	s := crockfordString(5) // 5 bytes -> 8 chars
	return s[:4] + "-" + s[4:]
}

// NormalizePairingCode strips the display formatting (case, dashes, spaces) so a typed or
// pasted code matches the one stored.
func NormalizePairingCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if r == '-' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// PairingCodeHash is the hash a pairing code is stored and looked up by.
func PairingCodeHash(text string) string {
	h := sha256.Sum256([]byte(NormalizePairingCode(text)))
	return hex.EncodeToString(h[:])
}

// NewBootstrapSecret makes the server-console bootstrap secret: SBO- + 4 groups of 4 chars.
func NewBootstrapSecret() string {
	s := crockfordString(10) // 10 bytes -> 16 chars
	var groups []string
	for i := 0; i < 16; i += 4 {
		groups = append(groups, s[i:i+4])
	}
	return "SBO-" + strings.Join(groups, "-")
}

// HashToken is the SHA-256 (hex) tokens and secrets are stored as.
func HashToken(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// EqualToken compares two tokens in constant time.
func EqualToken(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// VaultKeyText formats the vault key for its .sbvk export: sbvk1- + base32 of the key with a
// 2-byte checksum, in 11 groups of 5.
func VaultKeyText(key []byte) string {
	if len(key) != 32 {
		return ""
	}
	sum := sha256.Sum256(key)
	s := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(append(append([]byte{}, key...), sum[:2]...))
	var b strings.Builder
	b.WriteString("sbvk1")
	for i := 0; i < len(s); i += 5 {
		b.WriteByte('-')
		b.WriteString(s[i:min(i+5, len(s))])
	}
	return b.String()
}

// ParseVaultKey reads a key written by VaultKeyText, forgiving case, spaces and dashes.
func ParseVaultKey(s string) ([]byte, error) {
	s = strings.ToUpper(strings.NewReplacer("-", "", " ", "", "\n", "", "\t", "").Replace(strings.TrimSpace(s)))
	s, ok := strings.CutPrefix(s, "SBVK1")
	if !ok {
		return nil, errors.New("a vault key starts with sbvk1-")
	}
	b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil || len(b) != 34 {
		return nil, errors.New("that isn't a whole vault key (check for a missing or extra character)")
	}
	k := b[:32]
	sum := sha256.Sum256(k)
	if subtle.ConstantTimeCompare(sum[:2], b[32:]) != 1 {
		return nil, errors.New("that vault key has a typo (its checksum doesn't match)")
	}
	return k, nil
}

// VaultKeyID is a vault key's public fingerprint (16 hex; it reveals nothing of the key).
func VaultKeyID(key []byte) string { return store.VaultKeyFingerprint(key) }

// ---------- the auth manager ----------

// Auth modes: locked is a new install's (only the public routes and claim work); optional an
// upgraded server's before its first claim (old clients keep working on the device routes);
// grace is after a claim on an upgraded server (a bounded period, ended by the operator, never
// automatically before the Android rollout); enforced is the end state.
const (
	AuthModeLocked   = "locked"
	AuthModeOptional = "optional"
	AuthModeGrace    = "grace"
	AuthModeEnforced = "enforced"
)

// AuthGraceDays is the grace period a claim starts on an upgraded server: 14 days, ended by
// the operator (a date or `swbctl auth enforce`), never automatically before the rollout.
const AuthGraceDays = 14

// ErrClaimed: the server already has its owner device.
var ErrClaimed = errors.New("this server is already claimed: pair with a code instead (Settings → Security on an Owner device)")

// ErrNotClaimed: claim was refused because the secret is not the server's.
var ErrNotClaimed = errors.New("that isn't this server's bootstrap secret")

// AuthManager is the server's device-auth state: the mode, the grace period, the bootstrap
// secret and the devices. The API's middleware asks it per request; the daemon initialises it
// (InitAuth) before the server serves. A server built without it (tests) enforces nothing.
type AuthManager struct {
	e  *Engine
	mu sync.Mutex
	// mode is cached; re-read at most every modeCacheTTL, so `swbctl auth enforce` on the
	// server's shell takes effect without a restart.
	mode string
	at   time.Time
	// vcache holds recent token-hash→device lookups, vat when they were last refreshed, and
	// touched the last time each device was seen (the store throttles last_seen to once a
	// minute itself; the in-memory copy keeps the per-request write off the hot path). All
	// are cleared wholesale on every device change (vgen counts the clearings, so a lookup
	// in flight when one lands doesn't put its stale entry back), so a revocation takes
	// effect at once.
	vcache  map[string]*store.AuthDevice
	vat     time.Time
	vgen    uint64
	touched map[string]time.Time
	// changed is closed (and replaced) on every device or mode change this process makes:
	// the long-lived streams wait on it and re-check their caller at once (Changed)
	changed chan struct{}
	// secretPath is <data>/bootstrap-secret; stderr gets a minted secret (never the log ring).
	secretPath string
	stderr     io.Writer
}

const modeCacheTTL = 2 * time.Second

// verifyCacheTTL bounds how long a token→device lookup is cached without a device change
// clearing it; touchInterval matches the store's own last_seen throttle.
const (
	verifyCacheTTL = 2 * time.Second
	touchInterval  = time.Minute
)

// Auth returns the server's auth manager (nil when auth wasn't initialised: tests).
func (e *Engine) Auth() *AuthManager { return e.auth }

// InitAuth sets up device auth for a server that is about to serve: it works out the mode
// when none is stored yet (a server with content was upgraded; an empty one is new and
// locked), applies the -auth and -grace flags, and makes sure the bootstrap secret exists —
// minted, printed to stderr (the terminal) and written to <data>/bootstrap-secret (0600) the
// first time. mode and graceUntil are the flags' values ("" : no override).
func (e *Engine) InitAuth(mode, graceUntil string, stderr io.Writer) (*AuthManager, error) {
	a := &AuthManager{e: e, secretPath: filepath.Join(e.cfg.DataDir, "bootstrap-secret"), stderr: stderr,
		vcache: map[string]*store.AuthDevice{}, touched: map[string]time.Time{}}
	st := e.st
	// a store that can't be read fails the start: inferring a mode from a failed read would
	// call a claimed server new (locked) or an empty one upgraded (optional)
	stored, err := st.SettingErr(store.AuthModeKey)
	if err != nil {
		return nil, err
	}
	if stored == "" {
		// infer, once: content means an upgraded server (its old clients keep working until
		// claimed); nothing means a new install, locked until its first claim.
		counts, err := st.Counts()
		if err != nil {
			return nil, err
		}
		stored = AuthModeOptional
		if counts.Empty() {
			stored = AuthModeLocked
		}
		if err := st.SetSetting(store.AuthModeKey, stored); err != nil {
			return nil, err
		}
		st.LogAuthAudit("", "auth", "mode", stored+" (inferred)", "")
	}
	if mode != "" {
		switch mode {
		case AuthModeLocked, AuthModeOptional, AuthModeGrace, AuthModeEnforced:
			if err := st.SetSetting(store.AuthModeKey, mode); err != nil {
				return nil, err
			}
			stored = mode
			st.LogAuthAudit("", "auth", "mode", mode+" (flag)", "")
		default:
			return nil, fmt.Errorf("-auth %q is not one of locked, optional, grace, enforced", mode)
		}
	}
	if graceUntil != "" && stored == AuthModeGrace {
		if err := a.SetGrace(graceUntil); err != nil {
			return nil, err
		}
	}
	if _, err := a.EnsureBootstrap(); err != nil {
		return nil, err
	}
	// a rotation's sealed token outlives its window nowhere: blank what expired while the
	// server was down (a running server's housekeeping does every 10 minutes: authHousekeeping)
	st.BlankExpiredMachineTokens()
	e.auth = a
	return a, nil
}

// Mode is the server's auth mode (re-read from the store at most every modeCacheTTL, so a
// `swbctl auth enforce` on the server's shell takes effect without a restart).
func (a *AuthManager) Mode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mode != "" && time.Since(a.at) < modeCacheTTL {
		return a.mode
	}
	m := a.e.st.Setting(store.AuthModeKey)
	if m == "" {
		m = AuthModeLocked // a server that never ran InitAuth: no mode stored, nothing is paired in (fail closed; the engine's own auth checks are what tests run without)
	}
	a.mode, a.at = m, time.Now()
	return m
}

// SetMode changes the mode (the cache follows).
func (a *AuthManager) SetMode(mode string) error {
	if err := a.e.st.SetSetting(store.AuthModeKey, mode); err != nil {
		return err
	}
	a.mu.Lock()
	a.mode, a.at = mode, time.Now()
	a.broadcastLocked() // (enforce: the unpaired streams re-check and end)
	a.mu.Unlock()
	return nil
}

// GraceUntil is when the grace period was planned to end (ms; 0: none).
func (a *AuthManager) GraceUntil() int64 {
	var v int64
	fmt.Sscanf(a.e.st.Setting(store.AuthGraceUntilKey), "%d", &v)
	return v
}

// SetGrace ends or extends the grace period to when (a date "2006-01-02" or ms), recording it.
func (a *AuthManager) SetGrace(when string) error {
	ms, err := parseWhen(when)
	if err != nil {
		return err
	}
	if err := a.e.st.SetSetting(store.AuthGraceUntilKey, fmt.Sprintf("%d", ms)); err != nil {
		return err
	}
	// the mode cache is dropped, not refreshed: the next Mode() reads the store again
	a.mu.Lock()
	a.mode = ""
	a.mu.Unlock()
	return nil
}

func parseWhen(when string) (int64, error) {
	if t, err := time.Parse("2006-01-02", when); err == nil {
		return t.UnixMilli(), nil
	}
	var ms int64
	if _, err := fmt.Sscanf(when, "%d", &ms); err != nil || ms <= 0 {
		return 0, fmt.Errorf("%q is not a date (2006-01-02) or a time in ms", when)
	}
	return ms, nil
}

// GraceExpired says whether the grace period's planned end has passed (the server keeps
// serving until the operator enforces: it never ends grace by itself before the rollout).
func (a *AuthManager) GraceExpired() bool {
	u := a.GraceUntil()
	return u > 0 && u < time.Now().UnixMilli()
}

// EnsureBootstrap makes sure the bootstrap secret exists: the first time it mints one, writes
// it to <data>/bootstrap-secret (0600, atomically) and prints it to stderr — never to the log
// ring. It returns the secret only when it minted it ("" otherwise). A secret whose file is
// gone is reported on stderr (a new one: `swbctl auth bootstrap --rotate` on the server).
func (a *AuthManager) EnsureBootstrap() (string, error) {
	st := a.e.st
	if st.Setting(store.AuthBootstrapHashK) != "" {
		if _, err := os.Stat(a.secretPath); err != nil {
			fmt.Fprintf(a.stderr, "switchboard: the bootstrap secret's file (%s) is gone; the secret still works to claim and confirm, but keep it safe — `swbctl auth bootstrap --rotate` on the server mints a new one\n", a.secretPath)
		}
		return "", nil
	}
	secret := NewBootstrapSecret()
	if err := WriteSecretFile(a.secretPath, secret); err != nil {
		return "", err
	}
	if err := st.SetSetting(store.AuthBootstrapHashK, HashToken(secret)); err != nil {
		return "", err
	}
	if err := st.SetSetting(store.AuthBootstrapKey, fmt.Sprintf("%d", time.Now().UnixMilli())); err != nil {
		return "", err
	}
	st.LogAuthAudit("", "auth", "bootstrap", "minted", "")
	// Straight to the terminal: the log ring (GET /api/v1/log) must never hold it.
	fmt.Fprintf(a.stderr, "Switchboard owner bootstrap secret:\n\n  %s\n\nPrinted once here, never written to the server log, and kept in %s (0600).\n", secret, a.secretPath)
	return secret, nil
}

// CheckBootstrap says whether secret is the server's bootstrap secret.
func (a *AuthManager) CheckBootstrap(secret string) bool {
	want := a.e.st.Setting(store.AuthBootstrapHashK)
	if want == "" {
		return false
	}
	return EqualToken(HashToken(strings.TrimSpace(secret)), want)
}

// WriteSecretFile writes a secret file owner-only, atomically (a temp file, fsync, rename):
// the bootstrap secret's <data>/bootstrap-secret, from both the server's first start and the
// daemon's `swbctl auth bootstrap`/`recover`.
func WriteSecretFile(path, secret string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".bootstrap-secret-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(secret + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// the directory's own sync: without it a power loss can undo the rename (the secret
	// would come back as "never claimed" on a server that was claimed)
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// Claim makes the first Owner device with the bootstrap secret. The server must have no Owner
// device yet (a claimed server pairs with codes instead). locked servers become enforced (no
// old clients exist); upgraded (optional) ones become grace, 14 days until the operator ends
// them. The token is returned once.
func (a *AuthManager) Claim(secret, name, kind, ip string) (*store.AuthDevice, string, error) {
	if !a.CheckBootstrap(secret) {
		a.e.st.LogAuthAudit("", "claim", "", "refused (bad secret)", ip)
		return nil, "", ErrNotClaimed
	}
	token := NewDeviceToken()
	id := store.NewID("dev")
	// the count and the insert are one locked step: two claims arriving together with the
	// secret can't both make an Owner
	inserted, err := a.e.st.ClaimFirstOwner(id, name, kind, []string{"approve"}, store.AuthTokenHash(token))
	if err != nil {
		return nil, "", err
	}
	if !inserted {
		return nil, "", ErrClaimed
	}
	d, err := a.e.st.AuthDevice(id)
	if err != nil {
		return nil, "", err
	}
	before := a.Mode()
	switch before {
	case AuthModeLocked:
		if err := a.SetMode(AuthModeEnforced); err != nil {
			return nil, "", err
		}
	case AuthModeOptional:
		if err := a.SetMode(AuthModeGrace); err != nil {
			return nil, "", err
		}
		if err := a.SetGrace(fmt.Sprintf("%d", time.Now().Add(AuthGraceDays*24*time.Hour).UnixMilli())); err != nil {
			return nil, "", err
		}
	}
	a.e.st.LogAuthAudit(id, "claim", name, "ok", ip)
	return d, token, nil
}

// Pair makes a device with the access its pairing code carries (scope and capabilities come
// from the code alone: a new device can't ask for more). The token is returned once.
func (a *AuthManager) Pair(code, name, kind, ip string) (*store.AuthDevice, string, error) {
	p, err := a.e.st.PairingCodeByHash(PairingCodeHash(code))
	if err != nil {
		// the code text is never stored and never logged: the audit says why it was refused,
		// with a hash prefix to tie the row to a code, not the code itself
		a.e.st.LogAuthAudit("", "pair", "code "+PairingCodeHash(code)[:8], "refused ("+err.Error()+")", ip)
		return nil, "", err
	}
	token := NewDeviceToken()
	id := store.NewID("dev")
	// the code is spent before the device is made: a lost race leaves a spent code, never an
	// active device no pairing code knows about
	if err := a.e.st.UsePairingCode(PairingCodeHash(code), id); err != nil {
		return nil, "", err
	}
	d, err := a.e.st.CreateAuthDevice(id, name, kind, p.Scope, p.Caps, store.AuthTokenHash(token))
	if err != nil {
		return nil, "", err
	}
	a.e.st.LogAuthAudit(id, "pair", name+" ("+p.Scope+")", "ok", ip)
	return d, token, nil
}

// NewPairingCode mints a pairing code (the text is shown once; only its hash is stored).
// createdBy is the device that mints it ("" : the bootstrap secret): revoking that device
// spends the codes it minted, Owner scope included.
func (a *AuthManager) NewPairingCode(scope string, caps []string, ttl time.Duration, createdBy string) (string, error) {
	if scope != "owner" && scope != "device" {
		return "", errors.New("a pairing code grants owner or device access")
	}
	a.e.st.PrunePairingCodes()
	code := NewPairingCode()
	if err := a.e.st.CreatePairingCode(PairingCodeHash(code), scope, caps, ttl, createdBy); err != nil {
		return "", err
	}
	return code, nil
}

// RevokeDevice ends a device: its token stops working, the pairing codes it minted are spent,
// its confirmations die and its streams (the event stream, Operator's and the live screens)
// are closed. Revoking another Owner needs a confirmation (confirmed: the handler consumed
// one) — a stolen Owner token must not be able to end the other Owners; a Device-scope device
// revokes without one, and so does a device signing itself out (the handler passes confirmed
// for it). The last Owner is never revoked: store.ErrLastOwner, checked in the same store
// transaction as the revoke, so two revokes at once can't leave the server without an Owner.
func (a *AuthManager) RevokeDevice(id, byIP string, confirmed bool) error {
	d, err := a.e.st.AuthDevice(id)
	if err != nil {
		return err
	}
	if d.IsOwner() && !confirmed {
		return errors.New("revoking an Owner device needs a confirmation (another Owner device or the bootstrap secret)")
	}
	// what the device left dies with it: its codes would keep pairing new devices (Owner
	// scope included), its approvals would still run requests it never saw
	ending, err := a.e.st.RevokeAuthDeviceAndEndDevice(id)
	if err != nil {
		if errors.Is(err, store.ErrLastOwner) {
			a.e.st.LogAuthAudit(id, "revoke", d.Name, "refused (last Owner)", byIP)
		}
		return err
	}
	a.InvalidateDeviceCache()
	a.e.Hub().CloseDevice(id)
	a.e.OperatorHub().CloseDevice(id)
	for _, cid := range ending {
		a.e.ConfirmationChanged(cid, "denied") // (other Owners' modals for its cards close)
	}
	a.e.st.LogAuthAudit(id, "revoke", d.Name, "ok", byIP)
	return nil
}

// VerifyDevice finds the device a Bearer token belongs to (revoked devices and unknown tokens
// are refused). It records that the device was seen. Successful lookups are cached briefly
// (verifyCacheTTL) and the cache is cleared wholesale on every device change, so a revocation
// takes effect at once; the touch is throttled in memory to the store's own once-a-minute.
func (a *AuthManager) VerifyDevice(token string) (*store.AuthDevice, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("no device token")
	}
	h := store.AuthTokenHash(token)

	a.mu.Lock()
	if a.vcache == nil {
		a.vcache, a.touched = map[string]*store.AuthDevice{}, map[string]time.Time{}
	}
	if time.Since(a.vat) >= verifyCacheTTL {
		// the window passed: start over, so a device change this process didn't make
		// (the server's shell) doesn't ride a stale entry
		a.vcache, a.vat = map[string]*store.AuthDevice{}, time.Time{}
	}
	gen := a.vgen
	d, ok := a.vcache[h]
	a.mu.Unlock()

	if !ok {
		var err error
		d, err = a.e.st.AuthDeviceByToken(h)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		// a device change landed while the lookup was in flight (a revoke mid-read empties
		// the cache): the stale entry doesn't go back into it
		if a.vgen == gen {
			a.vcache[h] = d
			a.vat = time.Now()
		}
		a.mu.Unlock()
	}
	// seen, on a cache hit and a miss alike: a device whose requests come further apart than
	// the cache's window (a phone holding only its stream, a CLI) is still marked seen
	a.mu.Lock()
	touch := false
	if last, seen := a.touched[d.ID]; !seen || time.Since(last) >= touchInterval {
		a.touched[d.ID] = time.Now()
		touch = true
	}
	a.mu.Unlock()
	if touch {
		a.e.st.AuthTouchDevice(d.ID)
	}
	return d, nil
}

// ValidDeviceToken says whether s has a device token's shape (sbd_ + 64 lowercase hex): a
// presented token of that shape that matches no active device is a revoked (or unknown)
// device's, refused device_revoked in every mode.
func ValidDeviceToken(s string) bool {
	rest, ok := strings.CutPrefix(s, "sbd_")
	if !ok || len(rest) != 64 {
		return false
	}
	for _, c := range rest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Changed is closed at the next device or mode change this process makes (a revoke, a
// demotion, a capability change, enforce): a long-lived stream waits on it, and on a timer for
// the changes made elsewhere (the server's shell), and re-checks its caller.
func (a *AuthManager) Changed() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.changed == nil {
		a.changed = make(chan struct{})
	}
	return a.changed
}

// broadcastLocked wakes everything waiting on Changed (a.mu held).
func (a *AuthManager) broadcastLocked() {
	if a.changed != nil {
		close(a.changed)
	}
	a.changed = make(chan struct{})
}

// InvalidateDeviceCache drops the cached token lookups and the touch throttle: every device
// change (revoke, promote, demote, recover) goes through it, so the cache never outlives the
// change that made it wrong.
func (a *AuthManager) InvalidateDeviceCache() {
	a.mu.Lock()
	a.vcache, a.vat = map[string]*store.AuthDevice{}, time.Time{}
	a.touched = map[string]time.Time{}
	a.vgen++ // lookups in flight don't put their (now stale) entries back
	a.broadcastLocked()
	a.mu.Unlock()
}
