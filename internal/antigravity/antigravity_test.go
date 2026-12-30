package antigravity

import (
	"strings"
	"testing"
)

// The compiled-in pin is whole: both CPUs, sizes and sums, from the one address allowed.
func TestThePin(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		a, ok := Pin().Archives[arch]
		if !ok || a.Size <= 0 || len(a.SHA256) != 64 || !strings.Contains(a.URL, Version()) || !program.Allowed(a.URL) {
			t.Errorf("%s: %+v", arch, a)
		}
	}
}
