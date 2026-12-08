//go:build !notui

package cli

import (
	"github.com/Sh1d0w/switchboard-core/internal/ui"
	"github.com/Sh1d0w/switchboard-core/internal/ui/tui"
)

// terminalUI is the setup's and the home menu's terminal UI (Charm, in internal/ui/tui only).
func terminalUI(env *Env, noColor, noOpen bool, cancel func()) ui.Renderer {
	return &tui.Renderer{In: env.Stdin, Out: env.Stdout, NoColor: noColor, NoOpen: noOpen, Cancel: cancel, Open: openURL, Copy: copyText}
}
