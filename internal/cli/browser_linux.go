package cli

import (
	"context"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
)

// browserCmd is agents' browser's own plumbing, never typed by hand: `swbctl browser launch
// <spec>` is a chat's browser unit (the launcher: its proxy, sockets and Chrome;
// internal/chatweb).
func browserCmd(_ context.Context, _ *Env, args []string) error {
	if len(args) != 2 || args[0] != "launch" {
		return usagef("swbctl browser launch <spec> (Switchboard runs it itself)")
	}
	return chatweb.Launch(args[1])
}
