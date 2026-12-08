//go:build notui

package cli

import (
	"github.com/Sh1d0w/switchboard-core/internal/ui"
	plainui "github.com/Sh1d0w/switchboard-core/internal/ui/plain"
)

// Built without the terminal UI (-tags notui: no Charm in the binary, to measure what it adds):
// line prompts instead.
func terminalUI(env *Env, _, noOpen bool, _ func()) ui.Renderer {
	return &plainui.Renderer{Out: env.Stdout, Err: env.Stderr, In: env.Stdin, Prompts: true, NoOpen: noOpen, Open: openURL}
}
