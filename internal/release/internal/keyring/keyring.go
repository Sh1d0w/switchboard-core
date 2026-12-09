// Package keyring holds the release keys this process trusts. Only internal/release, which fills
// it from the keys built in, and internal/release/releasetest, which gives tests throwaway keys,
// can import it (Go's internal rule): no other code can change which keys a binary trusts
// (review S10).
package keyring

import (
	"crypto/ed25519"
	"sync/atomic"
)

// Key is a release key this swbctl trusts (internal/release documents the statuses).
type Key struct {
	ID     string `json:"id"`     // the first 16 hex characters of SHA-256 of the raw key
	Status string `json:"status"` // current, next, retired or test
	// MaxVersion: a retired key verifies releases up to this version only
	MaxVersion string `json:"max_version,omitempty"`
	// DryRun: set at build time for a dry run (testKey, testNextKey); never in a release
	DryRun bool              `json:"dry_run,omitempty"`
	Public ed25519.PublicKey `json:"-"`
}

var trusted atomic.Pointer[[]Key]

// Load is the keys trusted now (nil before Store).
func Load() []Key {
	if p := trusted.Load(); p != nil {
		return *p
	}
	return nil
}

// Swap makes keys the trusted ones and returns those trusted before.
func Swap(keys []Key) []Key {
	if p := trusted.Swap(&keys); p != nil {
		return *p
	}
	return nil
}
