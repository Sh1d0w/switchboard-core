package release

import (
	"crypto/ed25519"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/release/internal/keyring"
)

// useKeyring is releasetest.UseKeyring for this package's own tests (which can't import
// releasetest: it imports this package).
func useKeyring(t *testing.T, keys ...Key) {
	t.Helper()
	keys = append([]Key(nil), keys...)
	for i := range keys {
		keys[i].ID = KeyID(keys[i].Public)
	}
	old := keyring.Swap(keys)
	t.Cleanup(func() { keyring.Swap(old) })
}

// useKeys is releasetest.UseKeys for this package's own tests.
func useKeys(t *testing.T, pubs ...ed25519.PublicKey) {
	t.Helper()
	keys := make([]Key, len(pubs))
	for i, p := range pubs {
		keys[i] = Key{Status: StatusTest, Public: p}
	}
	useKeyring(t, keys...)
}
