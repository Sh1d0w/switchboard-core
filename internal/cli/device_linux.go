package cli

import (
	"context"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
)

// deviceCmd is Android devices' own plumbing, never typed by hand: `swbctl device launch
// <spec>` is a chat's Android device's unit (the launcher: its relay, sockets and the
// emulator; internal/chatdev).
func deviceCmd(_ context.Context, _ *Env, args []string) error {
	if len(args) != 2 || args[0] != "launch" {
		return usagef("swbctl device launch <spec> (Switchboard runs it itself)")
	}
	return chatdev.Launch(args[1])
}
