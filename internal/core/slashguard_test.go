package core

import (
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A user's message that starts with a slash never reaches OpenCode as one of its commands.
func TestMessageNeverRunsAsAnOpenCodeCommand(t *testing.T) {
	e := newTestEngine(t)
	for _, c := range []struct {
		body    string
		guarded bool
	}{
		{"/init", true},
		{" \n\t/init", true},
		{"\uFEFF/init", true},
		{"\u00A0\uFEFF /init", true},
		{"look at /init", false},
		{"\uFEFFhello", false},
	} {
		out := e.formatMailOnly([]store.Mail{{Kind: "user", Body: c.body}}, map[string]bool{})
		if got := strings.HasPrefix(out, "[Switchboard] The user's message:\n"); got != c.guarded {
			t.Errorf("%q: guarded %v, want %v: %q", c.body, got, c.guarded, out)
		}
	}
}
