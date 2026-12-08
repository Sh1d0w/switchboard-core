package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
)

// The release keys this swbctl knows: Ed25519 public keys, raw (32 bytes) in base64, as
// docs/RELEASING.md "Generating the keys" prints them. What a key may do is its status:
//
//   - current: the key in the repository secret SB_RELEASE_KEY. It signs releases, and verifies
//     any release. One, except in a rotation's transition release, which lists the old and the
//     new key both as current (RELEASING.md "Rotating the key").
//   - next: kept offline, the key that takes over when the current one leaks or is rotated out.
//     It verifies any release, so the first release signed with it (by a later swbctl that lists
//     it as current) is accepted by every copy in the field: recovering from a leaked current key
//     needs nothing by hand. It never signs here (Sign refuses it until a build lists it as
//     current). Accepted risk: a stolen next key could sign releases these builds accept; it is
//     kept offline, and exists for exactly this (access-decisions.md).
//   - retired: a former current key, with max, the highest version it signed. It verifies only
//     releases up to max, so `release fetch --version <old>` still works after a rotation, and it
//     can't sign; a release above max signed with it is refused.
//
// A leaked key is deleted, not retired (RELEASING.md "The key leaked"). `swbctl version --json`
// shows each key's status (and a retired key's max_version).
var releaseKeys = []struct{ status, raw, max string }{
	// PLACEHOLDER, not a key. The real release keys don't exist yet: the owner generates them
	// (docs/RELEASING.md, "Generating the keys") and replaces this line with
	//   {"current", "<release-1.pub raw base64>", ""},
	//   {"next", "<release-2.pub raw base64>", ""},
	// Until then this swbctl trusts no key: every verification fails closed (ErrNoKeys), so it
	// downloads nothing, a release-build server installs no update, and the release job stops.
	{"placeholder", "", ""},
}

// testKey is a raw public key (base64) set at build time for a local dry run of the release
// steps, and nowhere else: go build -ldflags "-X <module>/internal/release.testKey=<base64>"
// (docs/RELEASING.md, "A dry run"). Such a build lists it as status "test" in `version --json`.
// testNextKey likewise adds a key of status "next", to rehearse a release signed with the next
// key. Both are marked "dry_run" there, and release.yml refuses a binary that lists either.
var testKey, testNextKey string

// Key is a release key this swbctl trusts.
type Key struct {
	ID     string `json:"id"`     // KeyID: the first 16 hex characters of SHA-256 of the raw key
	Status string `json:"status"` // current, next, retired or test
	// MaxVersion: a retired key verifies releases up to this version only
	MaxVersion string `json:"max_version,omitempty"`
	// DryRun: set at build time for a dry run (testKey, testNextKey); never in a release
	DryRun bool              `json:"dry_run,omitempty"`
	Public ed25519.PublicKey `json:"-"`
}

// The statuses.
const (
	StatusCurrent = "current"
	StatusNext    = "next"
	StatusRetired = "retired"
	StatusTest    = "test" // a dry-run build's key (testKey), or a test's: verifies and signs anything
)

// allows says whether k may vouch for a release of version (its manifest's): the rules above.
func (k Key) allows(version string) error {
	switch k.Status {
	case StatusCurrent, StatusNext, StatusTest:
		return nil
	case StatusRetired:
		if c, ok := Compare(version, k.MaxVersion); ok && c <= 0 {
			return nil
		}
		return fmt.Errorf("release %s is signed with the retired release key %s, which signed releases up to %s only", version, k.ID, k.MaxVersion)
	}
	return fmt.Errorf("release key %s has the unknown status %q", k.ID, k.Status)
}

// ErrNoKeys: this build trusts no release key (the placeholder only), so it verifies nothing.
var ErrNoKeys = errors.New("this swbctl has no release key built in (internal/release/keys.go holds only the placeholder " +
	"until the release keys are generated: docs/RELEASING.md), so it can't verify a release and refuses it")

// KeyID names a public key: the first 16 hex characters of the SHA-256 of its 32 raw bytes
// (the same as RELEASING.md's `openssl pkey … | tail -c 32 | sha256sum | cut -c1-16`).
func KeyID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:])[:16]
}

var trusted atomic.Pointer[[]Key]

// keyErr is what was wrong with a built-in key (a test fails on it; a binary skips the key).
var keyErr error

func init() {
	var keys []Key
	add := func(status, raw, max string, dry bool) {
		b, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || len(b) != ed25519.PublicKeySize || isZero(b) {
			keyErr = errors.Join(keyErr, fmt.Errorf("the %s release key %q isn't a raw Ed25519 public key in base64", status, raw))
			return
		}
		switch {
		case status != StatusCurrent && status != StatusNext && status != StatusRetired && status != StatusTest:
			keyErr = errors.Join(keyErr, fmt.Errorf("release key %s: unknown status %q", KeyID(b), status))
			return
		case status == StatusRetired && !IsRelease(max):
			keyErr = errors.Join(keyErr, fmt.Errorf("the retired release key %s needs the highest version it signed (max), not %q", KeyID(b), max))
			return
		case status != StatusRetired && max != "":
			keyErr = errors.Join(keyErr, fmt.Errorf("release key %s: only a retired key has a max version", KeyID(b)))
			return
		}
		keys = append(keys, Key{ID: KeyID(b), Status: status, MaxVersion: max, DryRun: dry, Public: ed25519.PublicKey(b)})
	}
	for _, k := range releaseKeys {
		if k.status != "placeholder" {
			add(k.status, k.raw, k.max, false)
		}
	}
	if testKey != "" {
		add(StatusTest, testKey, "", true)
	}
	if testNextKey != "" {
		add(StatusNext, testNextKey, "", true)
	}
	trusted.Store(&keys)
}

func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// Keys are the release keys this swbctl trusts (none: the placeholder only).
func Keys() []Key {
	return append([]Key{}, *trusted.Load()...) // (never nil: `version --json` says [])
}

// SetKeysForTest makes this process trust exactly pubs (status "test") until restore is called.
// For tests only: they sign with throwaway keys and never touch the built-in ones.
func SetKeysForTest(pubs ...ed25519.PublicKey) (restore func()) {
	keys := make([]Key, len(pubs))
	for i, p := range pubs {
		keys[i] = Key{ID: KeyID(p), Status: StatusTest, Public: p}
	}
	return SetKeyringForTest(keys...)
}

// SetKeyringForTest makes this process know exactly keys (with their statuses) until restore.
func SetKeyringForTest(keys ...Key) (restore func()) {
	for i := range keys {
		keys[i].ID = KeyID(keys[i].Public)
	}
	old := trusted.Swap(&keys)
	return func() { trusted.Store(old) }
}
