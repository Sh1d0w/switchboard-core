// Package releasetest gives tests throwaway release keys: the process trusts exactly them until
// the test ends. It is for tests only (it takes a testing.TB), and nothing a binary runs imports
// it, so no binary can change the keys it trusts (review S10).
package releasetest

import (
	"crypto/ed25519"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/release/internal/keyring"
)

// UseKeys makes this process trust exactly pubs (status "test": they verify and sign anything)
// until tb ends. Tests sign with throwaway keys and never touch the built-in ones.
func UseKeys(tb testing.TB, pubs ...ed25519.PublicKey) {
	tb.Helper()
	keys := make([]release.Key, len(pubs))
	for i, p := range pubs {
		keys[i] = release.Key{Status: release.StatusTest, Public: p}
	}
	UseKeyring(tb, keys...)
}

// UseKeyring makes this process know exactly keys, with their statuses (each ID is set from its
// public key), until tb ends.
func UseKeyring(tb testing.TB, keys ...release.Key) {
	tb.Helper()
	keys = append([]release.Key(nil), keys...)
	for i := range keys {
		keys[i].ID = release.KeyID(keys[i].Public)
	}
	old := keyring.Swap(keys)
	tb.Cleanup(func() { keyring.Swap(old) })
}
