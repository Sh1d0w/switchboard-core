package cli

import (
	"context"
	"flag"
	"io"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// vmCmd is Docker for agents' own plumbing, never typed by hand: `swbctl vm launch <spec>`
// is a chat VM's unit (virtiofsd and QEMU), `swbctl vm guest --seed <disk>` the guest agent
// inside the VM (internal/chatvm).
func vmCmd(_ context.Context, _ *Env, args []string) error {
	if len(args) == 0 {
		return usagef("swbctl vm launch <spec> | guest --seed <disk> (Switchboard runs these itself)")
	}
	switch args[0] {
	case "launch":
		if len(args) != 2 {
			return usagef("swbctl vm launch <spec>")
		}
		return chatvm.Launch(args[1])
	case "guest":
		fs := flag.NewFlagSet("vm guest", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		seed := fs.String("seed", "", "")
		if err := fs.Parse(args[1:]); err != nil || *seed == "" {
			return usagef("swbctl vm guest --seed <disk>")
		}
		return chatvm.Guest(*seed)
	}
	return usagef("swbctl vm: unknown %q", args[0])
}
