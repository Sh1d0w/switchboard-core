package releasetest

import (
	"crypto/ed25519"
	"crypto/rand"
	"os/exec"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// The keys a test sets are trusted only until it ends; the built-in ones come back.
func TestUseKeysRestores(t *testing.T) {
	before := release.Keys()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	t.Run("inner", func(t *testing.T) {
		UseKeys(t, pub)
		if k := release.Keys(); len(k) != 1 || !k[0].Public.Equal(pub) || k[0].Status != release.StatusTest || k[0].ID != release.KeyID(pub) {
			t.Errorf("trusted: %+v", k)
		}
	})
	if after := release.Keys(); len(after) != len(before) {
		t.Errorf("after the test: %+v, before: %+v", after, before)
	}
}

// Review S10: nothing swbctl runs can change the keys it trusts: the binary doesn't link this
// package (nor the testing package).
func TestNotInTheBinary(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/Sh1d0w/switchboard-core/cmd/swbctl").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	deps := strings.Fields(string(out))
	if len(deps) < 50 {
		t.Fatalf("listed %d packages", len(deps))
	}
	for _, d := range deps {
		if d == "github.com/Sh1d0w/switchboard-core/internal/release/releasetest" || d == "testing" {
			t.Errorf("swbctl links %s", d)
		}
	}
}
